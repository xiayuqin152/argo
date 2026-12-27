package server

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

func waitAgentArgsFile(t *testing.T, run string) string {
	t.Helper()
	dir, err := store.Dir(run)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "args.log")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if b, err := os.ReadFile(path); err == nil {
			return string(b)
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent %s never wrote its launch args", run)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestAgentModelLaunchDefaultModelAndProfiles(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	bin := filepath.Join(filepath.Dir(e.home), "bin")
	writeExec(t, filepath.Join(bin, "argo"), "#!/bin/sh\n[ \"$1\" = _agent ] || exit 9\nshift 3\nexec \"$@\"\n")
	e.s.Exe = filepath.Join(bin, "argo")
	fakeCLI := "#!/bin/sh\nline=$(printf '%s' \"$*\" | tr '\\n' ' ')\nprintf '%s\\n' \"$line\" >> \"$LOOM_RUN_DIR/args.log\"\nprintf '› '\nexec /bin/sleep 60\n"
	writeExec(t, filepath.Join(bin, "fakecc"), fakeCLI)
	writeExec(t, filepath.Join(bin, "fakecodex"), fakeCLI)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	claudeHome := filepath.Join(e.home, ".claude")
	codexHome := filepath.Join(e.home, ".codex")
	unsafeHome := filepath.Join(e.home, ".claude-unsafe")
	write(t, filepath.Join(claudeHome, "settings.json"), `{"model":"claude-home-default"}`)
	write(t, filepath.Join(codexHome, "config.toml"), "model = \"codex-home-default\"\n")
	cfgDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom")
	write(t, filepath.Join(cfgDir, "config.json"), fmt.Sprintf(`{"profiles":[
		{"name":"Fake CC","engine":"claude","command":"fakecc","native_home":%q},
		{"name":"Selected CC","engine":"claude","command":"fakecc","args":["--model","profile-default-model"],"native_home":%q},
		{"name":"Unsafe CC","engine":"claude","command":"fakecc","args":["--model","/tmp/secret-model"],"native_home":%q},
		{"name":"Other Engine","engine":"other","command":"fakecc","args":["--model","other-model"],"native_home":%q},
		{"name":"Fake Codex","engine":"codex","command":"fakecodex","native_home":%q}
	]}`, claudeHome, claudeHome, unsafeHome, unsafeHome, codexHome))
	root, _ := e.repos()
	ws := e.workspace(root)

	var profiles []profileView
	e.api(http.MethodGet, "/api/agents/profiles", nil, &profiles)
	byName := map[string]profileView{}
	for _, p := range profiles {
		byName[p.Name] = p
	}
	for name, want := range map[string]string{
		"Fake CC":      "claude-home-default",
		"Selected CC":  "profile-default-model",
		"Unsafe CC":    "",
		"Other Engine": "",
		"Fake Codex":   "codex-home-default",
	} {
		if got := byName[name].DefaultModel; got != want {
			t.Fatalf("profile %q defaultModel = %q, want %q (all=%+v)", name, got, want, profiles)
		}
	}

	// New Claude session launched with an explicit model.
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": "Fake CC", "model": "chosen-claude"}, &term)
	if term.Agent == nil || term.Agent.Run == "" {
		t.Fatalf("launch response lacks agent: %+v", term)
	}
	if term.Agent.ModelSelection != "chosen-claude" || term.Agent.DefaultModel != "chosen-claude" {
		t.Fatalf("launch terminalAgent model fields = %+v", term.Agent)
	}
	run := term.Agent.Run
	if args := waitAgentArgsFile(t, run); !strings.Contains(args, "--model chosen-claude") {
		t.Fatalf("claude launch argv = %q, want --model chosen-claude", args)
	}
	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	if got := providers.ProfileModel(m.Profile); got != "chosen-claude" {
		t.Fatalf("manifest model selection = %q, want chosen-claude", got)
	}
	var team teamView
	e.api(http.MethodGet, "/api/agents/"+run, nil, &team)
	if team.ModelSelection != "chosen-claude" || team.DefaultModel != "chosen-claude" {
		t.Fatalf("teamView model fields = selection %q default %q", team.ModelSelection, team.DefaultModel)
	}
	var cards []agentCard
	e.api(http.MethodGet, "/api/agents", nil, &cards)
	found := false
	for _, card := range cards {
		if card.Run != run {
			continue
		}
		found = true
		if card.ModelSelection != "chosen-claude" || card.DefaultModel != "chosen-claude" {
			t.Fatalf("agentCard model fields = selection %q default %q", card.ModelSelection, card.DefaultModel)
		}
	}
	if !found {
		t.Fatalf("agentCard for %s missing: %+v", run, cards)
	}
	var models chatModelsResponse
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat/models", nil, &models)
	if models.Engine != "claude" || !models.Managed || models.Current.Selection != "chosen-claude" || models.Current.Default != "chosen-claude" {
		t.Fatalf("managed claude /chat/models = %+v", models)
	}
	var chat map[string]any
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat", nil, &chat)
	if chat["defaultModel"] != "chosen-claude" || chat["modelSelection"] != "chosen-claude" {
		t.Fatalf("managed claude 0-turn /chat = %+v", chat)
	}
	var bounded map[string]any
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat?bounded=1", nil, &bounded)
	if bounded["defaultModel"] != "chosen-claude" || bounded["modelSelection"] != "chosen-claude" {
		t.Fatalf("managed claude 0-turn bounded /chat = %+v", bounded)
	}

	// New Codex session launched with an explicit model.
	var cterm terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": "Fake Codex", "model": "chosen-codex"}, &cterm)
	if cterm.Agent == nil || cterm.Agent.Run == "" {
		t.Fatalf("codex launch response lacks agent: %+v", cterm)
	}
	if cterm.Agent.ModelSelection != "chosen-codex" || cterm.Agent.DefaultModel != "chosen-codex" {
		t.Fatalf("codex launch terminalAgent model fields = %+v", cterm.Agent)
	}
	crun := cterm.Agent.Run
	if args := waitAgentArgsFile(t, crun); !strings.Contains(args, "-m chosen-codex") {
		t.Fatalf("codex launch argv = %q, want -m chosen-codex", args)
	}
	var cchat map[string]any
	e.api(http.MethodGet, "/api/terminals/"+cterm.ID+"/chat", nil, &cchat)
	if cchat["defaultModel"] != "chosen-codex" || cchat["modelSelection"] != "chosen-codex" {
		t.Fatalf("managed codex 0-turn /chat = %+v", cchat)
	}
	var cbounded map[string]any
	e.api(http.MethodGet, "/api/terminals/"+cterm.ID+"/chat?bounded=1", nil, &cbounded)
	if cbounded["defaultModel"] != "chosen-codex" || cbounded["modelSelection"] != "chosen-codex" {
		t.Fatalf("managed codex 0-turn bounded /chat = %+v", cbounded)
	}
	var cmodels chatModelsResponse
	e.api(http.MethodGet, "/api/terminals/"+cterm.ID+"/chat/models", nil, &cmodels)
	if cmodels.Current.Default != "chosen-codex" || cmodels.Current.Selection != "chosen-codex" {
		t.Fatalf("managed codex /chat/models = %+v", cmodels)
	}

	// New Claude session without an explicit model exposes the home default.
	var nterm terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": "Fake CC"}, &nterm)
	if nterm.Agent == nil || nterm.Agent.Run == "" {
		t.Fatalf("default launch response lacks agent: %+v", nterm)
	}
	if nterm.Agent.ModelSelection != "" || nterm.Agent.DefaultModel != "claude-home-default" {
		t.Fatalf("default launch terminalAgent model fields = %+v", nterm.Agent)
	}
	if args := waitAgentArgsFile(t, nterm.Agent.Run); strings.Contains(args, "--model") {
		t.Fatalf("default launch injected a model: %q", args)
	}
	var nmodels chatModelsResponse
	e.api(http.MethodGet, "/api/terminals/"+nterm.ID+"/chat/models", nil, &nmodels)
	if nmodels.Current.Selection != "" || nmodels.Current.Default != "claude-home-default" {
		t.Fatalf("default launch /chat/models = %+v", nmodels.Current)
	}
	var nchat map[string]any
	e.api(http.MethodGet, "/api/terminals/"+nterm.ID+"/chat", nil, &nchat)
	if nchat["defaultModel"] != "claude-home-default" {
		t.Fatalf("default launch 0-turn /chat = %+v", nchat)
	}
	if _, ok := nchat["modelSelection"]; ok {
		t.Fatalf("default launch exposed modelSelection: %+v", nchat)
	}

	// Invalid models are rejected before any launch or profile lookup.
	for _, bad := range []string{"-leading", "--dangerously-skip-permissions", "has space", "wild*card", "ctrl\nchar", strings.Repeat("m", 201), "secret$var", " model ", "/tmp/secret"} {
		w := e.do(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": "Fake CC", "model": bad}, bearer)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("model %q status = %d, want 400: %s", bad, w.Code, w.Body)
		}
	}
	// The model check runs before profile resolution.
	if w := e.do(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": "NoSuchProfile", "model": "--dangerously-skip-permissions"}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("early model check status = %d, want 400: %s", w.Code, w.Body)
	}
}

func TestTeamViewDefaultModelUsesCurrentCwd(t *testing.T) {
	launchDir := t.TempDir()
	currentDir := t.TempDir()
	write(t, filepath.Join(launchDir, ".claude", "settings.json"), `{"model":"launch-dir-model"}`)
	write(t, filepath.Join(currentDir, ".claude", "settings.json"), `{"model":"current-dir-model"}`)
	m := model.Manifest{
		ID:      "cwd-default-model",
		CWD:     launchDir,
		Profile: model.Profile{Engine: "claude", Command: "claude", NativeHome: filepath.Join(t.TempDir(), ".claude")},
	}
	snap := model.Snapshot{Agents: []model.Agent{{ID: "lead", Cwd: currentDir}}}
	v := buildTeam(m, "term", snap, time.Now(), "")
	if v.DefaultModel != "current-dir-model" {
		t.Fatalf("teamView defaultModel = %q, want current-dir-model", v.DefaultModel)
	}
	if card := summarize(v); card.DefaultModel != "current-dir-model" {
		t.Fatalf("agentCard defaultModel = %q, want current-dir-model", card.DefaultModel)
	}
}

func TestUnmanagedBoundTranscriptHomeDefaultModel(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 100 * time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	write(t, filepath.Join(e.home, ".claude", "settings.json"), `{"model":"default-home-model"}`)
	customHome := filepath.Join(e.home, "custom-claude")
	write(t, filepath.Join(customHome, "settings.json"), `{"model":"custom-home-model"}`)
	const sid = "81111111-2222-4333-8444-555555555509"
	transcript := providers.ClaudeTranscriptPath(customHome, root, sid)
	write(t, transcript,
		`{"type":"file-history-snapshot","sessionId":"`+sid+`","cwd":"`+root+`"}`+"\n"+
			`{"type":"assistant","uuid":"a1","timestamp":"2026-12-08T00:00:00Z","message":{"role":"assistant","model":"observed-model","content":[{"type":"text","text":"hi"}]}}`+"\n")
	cli := filepath.Join(e.home, "bin", "claude")
	writeExec(t, cli, "#!/bin/sh\nexec 3>>\"$1\"\nprintf 'fixture ready\\n'\nwhile IFS= read -r line; do [ \"$line\" = quit ] && exit 0; done\n")
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": fmt.Sprintf("%q %q\n", cli, transcript)}, nil)
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool {
		return u.Session != nil && u.Session.ID == sid
	})
	var models chatModelsResponse
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat/models", nil, &models)
	if models.Current.Selection != "" || models.Current.Default != "custom-home-model" {
		t.Fatalf("bound transcript unmanaged /chat/models = %+v, want custom-home-model default", models.Current)
	}
}

func TestUnmanagedChatDefaultModelAndSelection(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	claudeHome := filepath.Join(e.home, ".claude")
	write(t, filepath.Join(claudeHome, "settings.json"), `{"model":"claude-settings-default"}`)
	uBin := filepath.Join(e.home, "bin", "claude")
	writeExec(t, uBin, "#!/bin/sh\nwhile :; do sleep 1; done\n")

	startCLI := func(args string) (terminalView, int) {
		var term terminalView
		e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &term)
		line := fmt.Sprintf("%q", uBin)
		if args != "" {
			line += " " + args
		}
		e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": line + "\n"}, nil)
		deadline := time.Now().Add(10 * time.Second)
		for {
			info, err := e.s.PTY.Get(term.ID)
			if err == nil && info.Alive {
				for _, p := range providers.ForegroundProcesses(info.PID) {
					if eng, _ := providers.UnmanagedProcessEngine([]providers.ForegroundProcess{p}); eng == "claude" {
						return term, p.PID
					}
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("unmanaged claude did not start for terminal %s", term.ID)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	// Explicit argv model becomes both the selection and the effective default.
	term, _ := startCLI("--model=unmanaged-argv-model")
	var models chatModelsResponse
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat/models", nil, &models)
	if models.Managed || models.Engine != "claude" || models.Current.Selection != "unmanaged-argv-model" || models.Current.Default != "unmanaged-argv-model" {
		t.Fatalf("unmanaged argv /chat/models = %+v", models)
	}
	var chat map[string]any
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat", nil, &chat)
	if chat["defaultModel"] != "unmanaged-argv-model" || chat["modelSelection"] != "unmanaged-argv-model" {
		t.Fatalf("unmanaged argv 0-turn /chat = %+v", chat)
	}
	var bounded map[string]any
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat?bounded=1", nil, &bounded)
	if bounded["defaultModel"] != "unmanaged-argv-model" || bounded["modelSelection"] != "unmanaged-argv-model" {
		t.Fatalf("unmanaged argv 0-turn bounded /chat = %+v", bounded)
	}

	// Without argv model the home settings default is exposed, with no selection.
	bare, _ := startCLI("")
	var bareModels chatModelsResponse
	e.api(http.MethodGet, "/api/terminals/"+bare.ID+"/chat/models", nil, &bareModels)
	if bareModels.Current.Selection != "" || bareModels.Current.Default != "claude-settings-default" {
		t.Fatalf("unmanaged default /chat/models = %+v", bareModels.Current)
	}
	var bareChat map[string]any
	e.api(http.MethodGet, "/api/terminals/"+bare.ID+"/chat", nil, &bareChat)
	if bareChat["defaultModel"] != "claude-settings-default" {
		t.Fatalf("unmanaged default 0-turn /chat = %+v", bareChat)
	}
	if _, ok := bareChat["modelSelection"]; ok {
		t.Fatalf("unmanaged default exposed modelSelection: %+v", bareChat)
	}
}
