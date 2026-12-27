package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/argocli"
	"loom/internal/paths"
	"loom/internal/sessions"
	"loom/internal/testisolate"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

// This fixture calls preparation only: no Server loops, PTY, shell or CLI.
func savedLaunchFixture(t *testing.T, engine string) (*Server, sessionAction, string, model.Manifest, model.Profile) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	// Where XDG is supported this disables the detector before scheduling probes.
	// The nonexistent shell and empty CLI directory also keep discovery inert
	// on platforms whose cache directory does not follow XDG.
	t.Setenv("XDG_CACHE_HOME", "relative-test-cache")
	t.Setenv("LOOM_CLI_PATH", t.TempDir())
	t.Setenv("SHELL", filepath.Join(t.TempDir(), "no-shell"))
	root, home := t.TempDir(), t.TempDir()
	wsStore := workspace.OpenAt(filepath.Join(t.TempDir(), "workspaces.json"))
	ws, err := workspacetest.Create(wsStore, "saved launch", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	writeFile := func(path string, data []byte, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, mode); err != nil {
			t.Fatal(err)
		}
	}
	cli := filepath.Join(t.TempDir(), engine)
	writeFile(cli, []byte("fixture: never executed\n"), 0700)
	saved := model.Profile{Name: "Saved " + engine, Engine: engine, Command: engine, Path: cli, NativeHome: home,
		Args: []string{"--model", "saved-model"}}
	current := saved
	current.Command, current.Args = cli, []string{"--model", "current-model"}
	if engine == "claude" {
		saved.FallbackModels, current.FallbackModels = []string{"saved-fallback"}, []string{"current-fallback"}
	}
	configured := current
	configured.Path = "" // config stores command; Catalog resolves its path
	config, _ := json.Marshal(map[string]any{"profiles": []model.Profile{configured}})
	writeFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), config, 0600)
	id := store.UUID()
	var transcript string
	if engine == "codex" {
		transcript = filepath.Join(home, "sessions", "2026", "11", "15", "rollout-"+id+".jsonl")
		meta, _ := json.Marshal(map[string]any{"type": "session_meta", "timestamp": "2026-11-15T10:00:00Z", "payload": map[string]any{"id": id, "cwd": root}})
		user := []byte("\n" + `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"saved launch"}]}}` + "\n")
		writeFile(transcript, append(meta, user...), 0600)
	} else {
		transcript = providers.ClaudeTranscriptPath(home, root, id)
		meta, _ := json.Marshal(map[string]any{"type": "user", "sessionId": id, "cwd": root, "timestamp": "2026-11-15T10:00:00Z", "message": map[string]any{"role": "user", "content": "saved launch"}})
		writeFile(transcript, append(meta, '\n'), 0600)
	}
	previous := model.Manifest{Version: 2, ID: store.NewID(), Created: time.Now().UTC().Add(-time.Hour), CWD: root, WorkspaceID: ws.ID,
		Profile: saved, NativeHome: home, RootSessionID: id, Transcript: transcript, Leader: true, LeadPromptHash: "saved-template", LaunchID: "saved-launch",
		LeadPrompt: &model.LeadPromptSnapshot{Text: "private saved LD template", Source: providers.LeadCustom}}
	if engine == "codex" {
		window, compact := int64(1200), int64(900)
		previous.CodexContext = &model.CodexContext{WindowTokens: &window, AutoCompactTokens: &compact}
	}
	if err := store.Create(previous); err != nil {
		t.Fatal(err)
	}
	// A newer run on the same native ID in another workspace is not a source
	// of launch settings or authority for this workspace.
	foreign := previous
	foreign.ID, foreign.WorkspaceID, foreign.Created = store.NewID(), "foreign-workspace", previous.Created.Add(time.Minute)
	foreign.Profile.Args = []string{"--model", "foreign-model"}
	foreign.LeadPrompt = &model.LeadPromptSnapshot{Text: "foreign LD template", Source: providers.LeadCustom}
	if err := store.Create(foreign); err != nil {
		t.Fatal(err)
	}
	ix := sessions.New(sessions.Options{ClaudeHomes: []string{home}, CodexHomes: []string{home}, CacheDir: t.TempDir()})
	s := &Server{WS: wsStore, sessions: ix}
	return s, sessionAction{WS: ws.ID, Engine: engine}, id, previous, current
}

func TestColdLaunchWaitsForLoginPath(t *testing.T) {
	s, body, _, _, current := savedLaunchFixture(t, "codex")
	daemon, login := t.TempDir(), t.TempDir()
	for _, dir := range []string{daemon, login} {
		writeExec(t, filepath.Join(dir, "persona"), "#!/bin/sh\nexit 1\n")
	}
	t.Setenv("PATH", daemon)
	current.Command = "persona"
	writeAdoptProfiles(t, current)
	ready := make(chan struct{})
	s.LoginPathReady = ready
	wait := &completionWaitPoint{Context: t.Context(), entered: make(chan struct{})}
	result := make(chan string, 1)
	go func() {
		launch, err := s.resolveAgent(wait, &agentRequest{WS: body.WS, Profile: current.Name})
		if err != nil {
			t.Error(err)
		}
		result <- launch.cli
	}()
	receiveCompletion(t, wait.entered)
	t.Setenv("PATH", login+":"+daemon)
	close(ready)
	if cli := receiveCompletion(t, result); cli != filepath.Join(login, "persona") {
		t.Fatalf("wrong login executable: %q", cli)
	}
}

func TestColdHiddenAliasResume(t *testing.T) {
	s, body, id, previous, _ := savedLaunchFixture(t, "codex")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	shell := filepath.Join(t.TempDir(), "fixture-shell")
	writeExec(t, shell, `#!/bin/sh
if [ "$PATH" = "$DAEMON_PATH" ]; then echo "alias codex='claude'"
else echo "alias codex='codex --fixture'"; fi
`)
	t.Setenv("SHELL", shell)
	t.Cleanup(providers.WaitDetectedCLIs)
	body.Profile = "Local"
	writeAdoptProfiles(t, model.Profile{Name: body.Profile, Command: "codex", Alias: true, Hidden: true, NativeHome: previous.NativeHome})
	// The first snapshot predates discovery of the alias's engine and home.
	s.sessions = sessions.New(sessions.Options{CodexHomes: []string{t.TempDir()}, ClaudeHomes: []string{t.TempDir()}, CacheDir: t.TempDir()})
	s.addProfileHomes()
	// A list can start discovery before the login shell publishes PATH.
	t.Setenv("DAEMON_PATH", os.Getenv("PATH"))
	providers.DetectCLIsNow()
	t.Setenv("PATH", t.TempDir()+":"+os.Getenv("PATH"))
	plan, refused := s.prepareSession(t.Context(), body, id, false)
	if refused != nil {
		t.Fatalf("cold resume refused: %+v", refused)
	}
	if !plan.m.Profile.Alias || !plan.m.Profile.Hidden || plan.cli != "codex" || plan.m.NativeHome != previous.NativeHome || plan.m.CWD != previous.CWD {
		t.Fatalf("wrong resumed profile or directory: %+v", plan.m)
	}
}

func TestColdDiscoveryDisconnect(t *testing.T) {
	s, body, _, _, _ := savedLaunchFixture(t, "codex")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	shell := filepath.Join(t.TempDir(), "fixture-shell")
	writeExec(t, shell, `#!/bin/sh
while [ ! -f "$0.ready" ]; do sleep 0.02; done
echo "alias persona='claude'"
echo "alias codex='codex --fixture'"
`)
	t.Setenv("SHELL", shell)
	defer providers.WaitDetectedCLIs()
	defer func() { write(t, shell+".ready", "") }()
	writeAdoptProfiles(t, model.Profile{Command: "codex", Alias: true, Hidden: true})
	s.Token, s.ctx = testToken, t.Context()
	s.agents = newAgentHub(s)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/agents/profiles", s.agentProfiles)
	mux.HandleFunc("POST /api/agents/profiles", s.editAgentProfile)
	const path = "/api/agents/profiles"
	// A plain local CLI list returns before the shared shell scan finishes.
	out, err := s.cliRequest(t.Context(), mux, argocli.Request{Method: "GET", Path: path}, cliCaller{})
	if err != nil || out.Status != http.StatusOK || strings.TrimSpace(string(out.Body)) != "[]" {
		t.Fatalf("cold list: %+v, %v", out, err)
	}
	s.StartAutoAliases()
	show := argocli.Request{Method: "POST", Path: path, Body: json.RawMessage(`{"action":"show","command":"codex"}`)}
	for _, action := range []string{"rescan", "launch", "show", "models", "fallback"} {
		ctx, cancel := context.WithCancel(t.Context())
		wait := &completionWaitPoint{Context: ctx, entered: make(chan struct{})}
		done := make(chan error, 1)
		go func() {
			var err error
			switch action {
			case "rescan":
				_, err = s.cliRequest(wait, mux, argocli.Request{Method: "GET", Path: path + "?rescan=1"}, cliCaller{})
			case "show":
				_, err = s.cliRequest(wait, mux, show, cliCaller{})
			case "models", "fallback":
				edit := argocli.Request{Method: "POST", Path: path, Body: json.RawMessage(`{"action":"` + action + `","command":"persona"}`)}
				_, err = s.cliRequest(wait, mux, edit, cliCaller{})
			case "launch":
				_, err = s.resolveAgent(wait, &agentRequest{WS: body.WS, Profile: "persona"})
			}
			done <- err
		}()
		receiveCompletion(t, wait.entered)
		cancel()
		if err := receiveCompletion(t, done); !errors.Is(err, context.Canceled) {
			t.Fatalf("%s after disconnect: %v", action, err)
		}
	}
	write(t, shell+".ready", "")
	s.bg.Wait()
	dir, err := paths.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile(filepath.Join(dir, "shell", "auto-aliases.sh"))
	if err != nil || strings.Contains(string(script), "__argo_install_auto_alias 'codex'") || !strings.Contains(string(script), "__argo_install_auto_alias 'persona' 1") {
		t.Fatalf("registration after disconnect lost visible or hidden shell aliases: %v", err)
	}
	out, err = s.cliRequest(t.Context(), mux, show, cliCaller{})
	s.bg.Wait()
	if err != nil || out.Status != http.StatusOK || !strings.Contains(string(out.Body), `"command":"codex"`) || strings.Contains(string(out.Body), `"hidden":true`) {
		t.Fatalf("explicit show: %+v, %v", out, err)
	}
}

func TestColdLaunchDisconnectDuringLogin(t *testing.T) {
	s, body, _, _, current := savedLaunchFixture(t, "codex")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.LoginEnv = func() ([]string, error) { cancel(); return nil, ctx.Err() }
	s.AgentEnv = func(model.Manifest) ([]string, error) { return nil, errors.New("unexpected launch") }
	data, err := json.Marshal(agentRequest{WS: body.WS, Profile: current.Name})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/agents", strings.NewReader(string(data)))
	s.createAgent(httptest.NewRecorder(), r)
	if runs, err := store.List(); ctx.Err() == nil || err != nil || len(runs) != 2 {
		t.Fatalf("disconnect during login left %d runs, want just the two saved fixtures: %v", len(runs), err)
	}
}

func TestSessionResumeSavedLaunchDefaults(t *testing.T) {
	for _, engine := range []string{"codex", "claude"} {
		t.Run(engine, func(t *testing.T) {
			s, body, id, previous, _ := savedLaunchFixture(t, engine)
			for _, newTab := range []bool{false, true} {
				body.NewTab = newTab
				p, refused := s.prepareSession(context.Background(), body, id, false)
				if refused != nil {
					t.Fatalf("resume refused: %+v", refused)
				}
				if !reflect.DeepEqual(p.m.Profile, previous.Profile) {
					t.Fatalf("saved launch profile replaced: got %+v, want %+v", p.m.Profile, previous.Profile)
				}
				if !p.m.Leader || p.m.LeadPromptHash != previous.LeadPromptHash || !reflect.DeepEqual(p.m.LeadPrompt, previous.LeadPrompt) || !reflect.DeepEqual(p.m.CodexContext, previous.CodexContext) || p.m.Autonomy != previous.Autonomy {
					t.Fatalf("lost saved LD settings: %+v", p.m)
				}
				if p.m.TeamID != previous.ID || p.carryLedger != previous.ID || !p.m.Resume || p.m.RootSessionID != id || p.m.ID == previous.ID {
					t.Fatalf("lost resume identity: %+v, ledger %q", p.m, p.carryLedger)
				}
			}
			// Preparing never persists a new run or mutates the predecessor.
			if saved, err := store.Manifest(previous.ID); err != nil || !reflect.DeepEqual(saved, previous) {
				t.Fatalf("preparation changed saved launch: %+v %v", saved, err)
			}
			if runs, err := store.List(); err != nil || len(runs) != 2 {
				t.Fatalf("preparation wrote a run: %d %v", len(runs), err)
			}
		})
	}
}

func TestSessionResumeKnownSourceUsesSavedCommand(t *testing.T) {
	s, body, id, previous, _ := savedLaunchFixture(t, "codex")
	body.Source = sessions.SessionSource(sessions.Session{
		ID: id, Engine: body.Engine, Home: previous.NativeHome, Transcript: previous.Transcript,
	})
	// A broken new profile must not prevent a known transcript from
	// reopening with its trusted, saved executable and arguments.
	cfg, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	plan, refused := s.prepareSession(t.Context(), body, id, false)
	if refused != nil {
		t.Fatalf("saved launch unavailable: %v", refused.err)
	}
	if !reflect.DeepEqual(plan.m.Profile, previous.Profile) {
		t.Fatalf("changed saved profile: %+v", plan.m.Profile)
	}
	body.Profile = previous.Profile.Name
	if _, refused = s.prepareSession(t.Context(), body, id, false); refused == nil {
		t.Fatal("an explicit selection must read the current configuration")
	}
}

func savedAliasFixture(t *testing.T) (*Server, sessionAction, string, model.Manifest, func(string)) {
	t.Helper()
	s, body, id, previous, _ := savedLaunchFixture(t, "codex")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	bin := os.Getenv("LOOM_CLI_PATH")
	t.Setenv("PATH", bin)
	shell := filepath.Join(t.TempDir(), "fixture-shell")
	t.Setenv("SHELL", shell)
	t.Cleanup(providers.WaitDetectedCLIs)
	previous.Profile = model.Profile{Name: "Local", Command: "projectcli", Engine: "codex", Alias: true, NativeHome: previous.NativeHome}
	if err := store.Write(previous.ID, "manifest.json", previous); err != nil {
		t.Fatal(err)
	}
	// Only discovery supplies the engine for this hidden override.
	override := previous.Profile
	override.Engine, override.Hidden = "", true
	writeAdoptProfiles(t, override)
	discover := func(engine string) {
		t.Helper()
		writeExec(t, filepath.Join(bin, engine), "#!/bin/sh\necho "+engine+"\n")
		writeExec(t, shell, "#!/bin/sh\necho \"alias projectcli='"+engine+"'\"\n")
		providers.DetectCLIsNow()
		list, err := providers.SnapshotProfiles()
		if p, ok := providers.MatchProfile(override.Name, list); err != nil || !ok || !p.Alias || p.Engine != engine {
			t.Fatalf("alias discovery failed: %+v, %v", p, err)
		}
	}
	return s, body, id, previous, discover
}

func TestSessionResumeSavedAliasAfterColdHomeScan(t *testing.T) {
	s, body, id, previous, discover := savedAliasFixture(t)
	// WarmSessions reads the empty catalog before the login shell responds.
	s.sessions = sessions.New(sessions.Options{CacheDir: t.TempDir()})
	s.addProfileHomes()
	discover("codex")

	plan, refused := s.prepareSession(t.Context(), body, id, false)
	if refused != nil {
		t.Fatalf("saved alias resume refused after discovery: %+v", refused)
	}
	if plan.trustedRunID != previous.ID || !plan.m.Profile.Alias || plan.m.NativeHome != previous.NativeHome {
		t.Fatalf("wrong saved launch: %+v", plan.m)
	}
}

func TestSessionResumeRejectsRetargetedAlias(t *testing.T) {
	s, body, id, _, discover := savedAliasFixture(t)
	discover("codex")
	if _, refused := s.prepareSession(t.Context(), body, id, false); refused != nil {
		t.Fatalf("unchanged alias refused: %+v", refused)
	}
	discover("claude")
	if plan, refused := s.prepareSession(t.Context(), body, id, false); refused == nil {
		t.Fatalf("accepted %s resume through alias now targeting claude", plan.m.Profile.Engine)
	}
}

func TestSessionResumeNewTabUsesExplicitRootWithMissingDefault(t *testing.T) {
	s, body, id, _, _ := savedLaunchFixture(t, "codex")
	primary, selected := t.TempDir(), t.TempDir()
	project, ws, err := s.WS.CreateProject("resume destination", primary)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.WS.AddProjectRoot(project.ID, selected); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(primary); err != nil {
		t.Fatal(err)
	}
	body.NewTab, body.WS, body.Context = true, ws.ID, "root:"+selected
	p, refused := s.prepareSession(context.Background(), body, id, false)
	if refused != nil {
		t.Fatalf("explicit resume destination refused: %v", refused.err)
	}
	if p.m.CWD != selected || p.context != body.Context {
		t.Fatalf("new-tab resume cwd/context = %q/%q", p.m.CWD, p.context)
	}
}

func TestSessionResumeLaunchChoicesAndForkIdentity(t *testing.T) {
	s, body, id, previous, current := savedLaunchFixture(t, "codex")
	explicit := body
	explicit.Profile = current.Name // an explicit API choice, even the same name
	p, refused := s.prepareSession(context.Background(), explicit, id, false)
	if refused != nil || !reflect.DeepEqual(p.m.Profile, current) || !p.m.Leader || !reflect.DeepEqual(p.m.LeadPrompt, previous.LeadPrompt) {
		t.Fatalf("explicit profile lost priority: %+v %+v", p, refused)
	}
	for _, value := range []*model.CodexContext{nil, {WindowTokens: previous.CodexContext.WindowTokens}} {
		updated := body
		updated.CodexContext = model.CodexContextUpdate{Present: true, Value: value}
		p, refused := s.prepareSession(context.Background(), updated, id, false)
		if refused != nil || !reflect.DeepEqual(p.m.CodexContext, value) || !reflect.DeepEqual(p.m.Profile, previous.Profile) {
			t.Fatalf("explicit context update/clear lost priority: %+v %+v", p, refused)
		}
	}
	p, refused = s.prepareSession(context.Background(), body, id, true)
	if refused != nil || !reflect.DeepEqual(p.m.Profile, current) || p.m.Leader || p.m.LeadPrompt != nil || p.m.CodexContext != nil || p.m.TeamID != "" || p.carryLedger != "" || p.m.Resume || p.m.ForkSourceID != id {
		t.Fatalf("fork inherited old launch/team: %+v %+v", p, refused)
	}
	// A reduced launch never widens to LD/full on resume.
	previous.Leader, previous.CodexContext, previous.Autonomy = false, nil, providers.AutonomyReadonly
	if err := store.Write(previous.ID, "manifest.json", previous); err != nil {
		t.Fatal(err)
	}
	p, refused = s.prepareSession(context.Background(), body, id, false)
	if refused != nil || p.m.Leader || p.m.Autonomy != providers.AutonomyReadonly {
		t.Fatalf("resume widened saved autonomy: %+v %+v", p, refused)
	}
	body.Leader = true
	if _, refused := s.prepareSession(context.Background(), body, id, false); refused == nil || refused.err == nil || !strings.Contains(refused.err.Error(), "完全自主") {
		t.Fatalf("LD choice bypassed saved autonomy: %+v", refused)
	}
}

func TestSessionResumeRequiresTrustedSavedLaunch(t *testing.T) {
	for _, scope := range []string{"workspace", "home", "session"} {
		t.Run(scope, func(t *testing.T) {
			s, body, id, previous, current := savedLaunchFixture(t, "codex")
			switch scope {
			case "workspace":
				previous.WorkspaceID = "other-workspace"
			case "home":
				previous.NativeHome = t.TempDir()
				previous.Transcript = filepath.Join(previous.NativeHome, "sessions", "rollout-"+id+".jsonl")
			case "session":
				previous.RootSessionID = store.UUID()
				previous.Transcript = filepath.Join(previous.NativeHome, "sessions", "rollout-"+previous.RootSessionID+".jsonl")
			}
			if err := store.Write(previous.ID, "manifest.json", previous); err != nil {
				t.Fatal(err)
			}
			body.Profile = current.Name
			p, refused := s.prepareSession(context.Background(), body, id, false)
			if refused != nil || p.m.Leader || p.m.LeadPrompt != nil || p.m.CodexContext != nil || p.carryLedger != "" || p.m.TeamID == previous.ID || !reflect.DeepEqual(p.m.Profile, current) {
				t.Fatalf("restored untrusted launch across %s: %+v %+v", scope, p, refused)
			}
		})
	}
}

func TestSessionLeadSnapshotHistoryAndForks(t *testing.T) {
	for _, engine := range []string{"codex", "claude"} {
		t.Run(engine, func(t *testing.T) {
			s, body, id, previous, _ := savedLaunchFixture(t, engine)
			path, _ := providers.LeadPromptPath()
			if err := os.WriteFile(path, []byte("current handoff LD template"), 0600); err != nil {
				t.Fatal(err)
			}
			body.Leader = true
			p, refused := s.prepareSession(context.Background(), body, id, true)
			if refused != nil || !reflect.DeepEqual(p.m.LeadPrompt, previous.LeadPrompt) || p.m.TeamID != "" {
				t.Fatalf("native fork lost its trusted snapshot or inherited a team: %+v", refused)
			}
			fresh, err := handoffManifest(previous.Profile, previous.CWD, previous.WorkspaceID, true)
			if err != nil || fresh.LeadPrompt == nil || fresh.LeadPrompt.Text != "current handoff LD template" || fresh.LeadPromptHash == previous.LeadPromptHash {
				t.Fatalf("new handoff did not capture today's template: %v", err)
			}
			// Native legacy sessions cannot recover original text from a hash.
			previous.LeadPrompt = nil
			if err := store.Write(previous.ID, "manifest.json", previous); err != nil {
				t.Fatal(err)
			}
			for _, fork := range []bool{false, true} {
				p, refused = s.prepareSession(context.Background(), body, id, fork)
				if refused != nil || p.m.LeadPrompt != nil || p.m.LeadPromptHash != previous.LeadPromptHash {
					t.Fatalf("fabricated a historical snapshot: %+v", refused)
				}
			}
		})
	}
}

func TestStartAgentCapturesLeadBeforeLaunch(t *testing.T) {
	s, body, _, previous, _ := savedLaunchFixture(t, "codex")
	path, _ := providers.LeadPromptPath()
	if err := os.WriteFile(path, []byte("private original template"), 0600); err != nil {
		t.Fatal(err)
	}
	// Force a bounded failure during argv construction, before any PTY/CLI.
	if err := os.WriteFile(filepath.Join(previous.NativeHome, "config.toml"), []byte("invalid=["), 0600); err != nil {
		t.Fatal(err)
	}
	s.Exe = "/example/argo"
	for _, pending := range []bool{false, true} {
		id := store.NewID()
		if pending {
			if err := store.CreatePending(id); err != nil {
				t.Fatal(err)
			}
		}
		_, err := s.startAgent(t.Context(), id, pending, agentRequest{Leader: true, CWD: previous.CWD, WS: body.WS}, s.fixtureLaunch(previous.CWD, previous.Profile, previous.Profile.Path))
		if err == nil || !strings.Contains(err.Error(), "Codex 启动指令配置失败") {
			t.Fatalf("expected launch-argument refusal before native CLI: %v", err)
		}
		m, err := store.Manifest(id)
		if err != nil || m.Version != 2 || m.LeadPrompt == nil || m.LeadPrompt.Text != "private original template" {
			t.Fatalf("new/pending LD launch did not persist the snapshot: %v", err)
		}
		// Existing public views expose only metadata, never the saved body.
		view := buildTeam(m, "", model.Snapshot{}, time.Now(), "")
		data, err := json.Marshal(view)
		if err != nil || strings.Contains(string(data), "private original template") || strings.Contains(string(data), "lead_prompt") {
			t.Fatalf("team view exposed the private snapshot: %v", err)
		}
	}
}

func TestStartAgentRecordsHomeFromLaunchEnvironment(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			s, body, sid, previous, current := savedLaunchFixture(t, engine)
			key := "CLAUDE_CONFIG_DIR"
			if engine == "codex" {
				key = "CODEX_HOME"
			}
			t.Setenv(key, t.TempDir())
			loginHome := t.TempDir()
			s.LoginEnv = func() ([]string, error) { return []string{key + "=" + loginHome}, nil }
			stop := errors.New("stop before creating a PTY")
			s.AgentEnv = func(model.Manifest) ([]string, error) { return nil, stop }
			s.Exe = "/bin/false"
			p := previous.Profile
			p.NativeHome = ""
			id := store.NewID()
			_, err := s.startAgent(t.Context(), id, false, agentRequest{CWD: previous.CWD, WS: body.WS}, s.fixtureLaunch(previous.CWD, p, p.Path))
			if !errors.Is(err, stop) {
				t.Fatalf("launch did not reach the environment hook: %v", err)
			}
			m, err := store.Manifest(id)
			if err != nil || m.NativeHome != paths.Canonical(loginHome) {
				t.Fatalf("recorded home %q, want %q: %v", m.NativeHome, loginHome, err)
			}

			current.NativeHome, current.Path = "", ""
			config, err := json.Marshal(map[string]any{"profiles": []model.Profile{current}})
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), string(config))
			body.Profile, body.Mode = current.Name, "handoff"
			plan, refused := s.prepareSession(context.Background(), body, sid, true)
			if refused != nil {
				t.Fatalf("handoff preparation: %v", refused.err)
			}
			if plan.m.NativeHome != m.NativeHome {
				t.Fatalf("handoff home %q, want %q", plan.m.NativeHome, m.NativeHome)
			}
		})
	}
}

func TestSameIDResumeAndNativeForkLaunchInSelectedHome(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			s, body, sid, previous, target := savedLaunchFixture(t, engine)
			home, other := paths.Canonical(previous.NativeHome), t.TempDir()
			alias := filepath.Join(t.TempDir(), "selected home")
			if err := os.Symlink(home, alias); err != nil {
				t.Fatal(err)
			}
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			t.Setenv("LOOM_CLI_PATH", filepath.Dir(target.Command))
			t.Cleanup(providers.WaitDetectedCLIs)
			link := filepath.Join(t.TempDir(), "account cli")
			if err := os.Symlink(target.Command, link); err != nil {
				t.Fatal(err)
			}
			target.Command, target.NativeHome, target.Path = link, alias, ""
			if err := providers.ImportProfiles([]model.Profile{target}); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(previous.Transcript)
			if err != nil {
				t.Fatal(err)
			}
			rel, err := filepath.Rel(previous.NativeHome, previous.Transcript)
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(other, rel), string(data))
			write(t, filepath.Join(other, "source-"+sid), "other")
			write(t, filepath.Join(home, "source-"+sid), "selected")
			s.sessions = sessions.New(sessions.Options{CacheDir: t.TempDir()})
			key := "CLAUDE_CONFIG_DIR"
			if engine == "codex" {
				key = "CODEX_HOME"
			}
			s.LoginEnv = func() ([]string, error) { return []string{key + "=" + other}, nil }
			write(t, target.Command, `#!/bin/sh
set -eu
while [ "$#" -gt 0 ]; do
  case "$1" in
    --version) echo fixture; exit 0;;
    --model) model=$2; shift;;
    --resume|resume) mode=resume; session=$2; shift;;
    fork) mode=fork; session=$2; shift;;
    --fork-session) mode=fork;;
  esac
  shift
done
printf '%s\n' "$0" "$model" "$`+key+`" "$mode"
exec /bin/cat "$`+key+`/source-$session"
`)
			body.Profile = "Renamed " + engine
			if err := providers.EditProfile("set", engine, providers.ProfileEdit{Name: &body.Profile}); err != nil {
				t.Fatal(err)
			}
			plan, refused := s.prepareSession(t.Context(), body, sid, false)
			if refused != nil {
				t.Fatalf("resume preparation: %v", refused.err)
			}
			if rows, _ := s.sessions.Snapshot(); len(rows) != 2 {
				t.Fatalf("want both profile and login copies, got %+v", rows)
			}
			body.Mode = "native"
			historyFork, refused := s.prepareSession(t.Context(), body, sid, true)
			if refused != nil {
				t.Fatalf("native fork preparation: %v", refused.err)
			}
			// Claude can bind a transcript in another home. A Codex
			// binding must stay within the original rollout's home.
			if engine == "claude" {
				previous.NativeHome = other
			} else {
				conflict := previous
				conflict.NativeHome = other
				if _, err := providers.ForkManifest(conflict); err == nil {
					t.Fatal("Codex fork followed a binding outside the recorded home")
				}
			}
			if err := providers.CheckForkHome(previous, plan.m.Profile, plan.env); err != nil {
				t.Fatal(err)
			}
			fork, err := providers.ForkManifest(previous)
			if err != nil {
				t.Fatal(err)
			}
			fork.Profile = plan.m.Profile
			forkCLI, err := profileExecutable(fork.Profile)
			if err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				mode, cli string
				m         model.Manifest
			}{{"resume", plan.cli, plan.m}, {"fork", historyFork.cli, historyFork.m}, {"fork", forkCLI, fork}} {
				if tc.m.NativeHome != home {
					t.Fatalf("%s recorded home %q, want %q", tc.mode, tc.m.NativeHome, home)
				}
				if err := store.Create(tc.m); err != nil {
					t.Fatal(err)
				}
				env := providers.AgentHomeEnvironment(plan.env, tc.m)
				args, err := providers.LaunchArgs(tc.m, "/bin/false", env)
				if err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command(tc.cli, args...)
				cmd.Env = env
				out, err := cmd.CombinedOutput()
				if want := link + "\ncurrent-model\n" + home + "\n" + tc.mode + "\nselected"; err != nil || string(out) != want {
					t.Fatalf("%s fake CLI: got %q, want %q, err %v", tc.mode, out, want, err)
				}
			}
		})
	}
}

func TestResumePreservesProfileReadonly(t *testing.T) {
	f := newResumeOriginFixture(t, "codex")
	m := f.old
	m.Leader = false
	m.Profile.Args = []string{"--sandbox", "read-only"}
	if err := store.Write(m.ID, "manifest.json", m); err != nil {
		t.Fatal(err)
	}
	f.request.Profile = ""
	plan := f.prepare(t, false)
	if !reflect.DeepEqual(plan.m.Profile.Args, m.Profile.Args) {
		t.Fatalf("native sandbox lost on saved launch: %v", plan.m.Profile.Args)
	}
	f.request.Profile = "chosen"
	for _, fork := range []bool{false, true} {
		_, denied := f.server.prepareSession(t.Context(), f.request, m.RootSessionID, fork)
		if denied == nil || !strings.Contains(denied.err.Error(), "只读权限") {
			t.Errorf("switching history profile widened a readonly session (fork=%v): %+v", fork, denied)
		}
	}
}

func TestResumeRequiresInPlacePermissionEvidence(t *testing.T) {
	f := newResumeOriginFixture(t, "claude")
	m := f.old
	m.Leader, m.InPlace = false, true
	for _, full := range []bool{false, true} {
		if full {
			m.Profile.Args = []string{"--dangerously-skip-permissions"}
		}
		if err := store.Write(m.ID, "manifest.json", m); err != nil {
			t.Fatal(err)
		}
		if _, err := switchTarget(m, "", nil); full && err != nil || !full && (err == nil || !strings.Contains(err.Error(), "原位托管")) {
			t.Errorf("restart did not check in-place permission before ending the terminal (full=%v): %v", full, err)
		}
		for _, fork := range []bool{false, true} {
			_, denied := f.server.prepareSession(t.Context(), f.request, m.RootSessionID, fork)
			if full && denied != nil || !full && (denied == nil || !strings.Contains(denied.err.Error(), "原位托管")) {
				t.Errorf("history lost the in-place permission check (full=%v, fork=%v): %v", full, fork, denied)
			}
		}
	}
}

func TestResumeChecksHomeBeforeRestartAndLaunch(t *testing.T) {
	f := newResumeOriginFixture(t, "codex")
	s, m := f.server, f.old
	s.Exe = "/bin/false"
	m.Resume, m.Profile.NativeHome = true, ""
	env := []string{"CODEX_HOME=" + t.TempDir()}
	s.LoginEnv = func() ([]string, error) { return env, nil }
	reachedLaunch := errors.New("reached launch")
	s.AgentEnv = func(model.Manifest) ([]string, error) { return nil, reachedLaunch }
	for _, name := range []string{"", m.Profile.Name} {
		if _, err := switchTarget(m, name, env); err == nil || !strings.Contains(err.Error(), "会话目录") {
			t.Errorf("restart of %q missed the wrapper home change: %v", name, err)
		}
	}
	launch := func() error {
		_, err := s.LaunchAgent(m, m.Profile.Command, m.WorkspaceID, m.CWD, "", 80, 24)
		return err
	}
	if err := launch(); err == nil || !strings.Contains(err.Error(), "会话目录") {
		t.Fatalf("restore missed the wrapper home change: %v", err)
	}
	m.Profile.Command = "codex"
	if to, err := switchTarget(m, "", env); err != nil || to != nil {
		t.Fatalf("original native command should stay on its recorded home: %v, %v", to, err)
	}
	if err := launch(); !errors.Is(err, reachedLaunch) {
		t.Errorf("recorded native launch stopped early: %v", err)
	}
	m.Profile.Args = []string{"--sandbox", "read-only"}
	if _, err := switchTarget(m, "chosen", env); err == nil || !strings.Contains(err.Error(), "权限") {
		t.Errorf("restart would raise the session's permissions: %v", err)
	}
}

func TestAliasHomeSource(t *testing.T) {
	f := newResumeOriginFixture(t, "codex")
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[
		{"name":"Shell","command":"codex","engine":"codex","alias":true},
		{"name":"File","command":"codex","engine":"codex"}
	]}`)
	w := httptest.NewRecorder()
	f.server.sessionSources(w, httptest.NewRequest(http.MethodGet, "/api/sessions/sources?ws="+f.old.WorkspaceID, nil))
	var sources sessionSourcesView
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &sources) != nil ||
		len(sources.Undeclared) != 1 || sources.Undeclared[0].Profile != "Shell" {
		t.Fatalf("wrong undeclared profile for same-name alias: %d %s", w.Code, w.Body.String())
	}
}

func TestNativeResumeCommandPreservesAlias(t *testing.T) {
	f := newResumeOriginFixture(t, "codex")
	bin := t.TempDir()
	// The command may be pasted into a shell with a different PATH.
	shadow := t.TempDir()
	writeExec(t, filepath.Join(shadow, "chosen"), "#!/bin/sh\necho wrong-file\n")
	t.Setenv("PATH", testisolate.Path(bin))
	shell := filepath.Join(bin, "login shell")
	t.Setenv("SHELL", shell)
	for name, script := range map[string]string{
		"login shell": `[ "$CODEX_HOME" = "$EXPECTED_HOME" ] || exit 2
export CODEX_HOME="$HOME/rc"
cd "$HOME" || exit 3
chosen() { printf '%s\n' alias "$CODEX_HOME" "$PWD" "$@"; }
eval "$2"`,
		"chosen": `printf '%s\n' file "$CODEX_HOME" "$PWD" "$@"`,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	home := filepath.Join(bin, "user's home")
	t.Setenv("EXPECTED_HOME", home)
	sess := sessions.Session{Engine: "codex", ID: f.old.RootSessionID, CWD: f.old.CWD, Home: home}
	for _, alias := range []bool{false, true} {
		p := model.Profile{Name: "Test CLI", Engine: "codex", Command: "chosen", Alias: alias, NativeHome: home,
			Args: []string{"--model", "a'b $(echo unsafe)"}}
		config, err := json.Marshal(map[string]any{"profiles": []model.Profile{p}})
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), string(config))
		command, err := f.server.nativeResumeCommand(sess, p.Name)
		if err != nil {
			t.Fatal(err)
		}
		kind := "file"
		if alias {
			kind = "alias"
		}
		want := strings.Join([]string{kind, home, sess.CWD, "--model", p.Args[1], "resume", sess.ID, ""}, "\n")
		cmd := exec.Command("/bin/sh", "-c", command)
		cmd.Env = append(os.Environ(), "PATH="+testisolate.Path(shadow))
		if got, err := cmd.CombinedOutput(); err != nil || string(got) != want {
			t.Errorf("copied %s command ran %q, want %q: %v", kind, got, want, err)
		}
	}
}

func TestHistoryUsesLaunchHomeForSameIDAndPreview(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			f := newResumeOriginFixture(t, engine)
			s, old := f.server, f.old
			key := "CLAUDE_CONFIG_DIR"
			if engine == "codex" {
				key = "CODEX_HOME"
			}
			wrapper := old.Profile
			wrapper.NativeHome = ""
			config, err := json.Marshal(map[string]any{"profiles": []model.Profile{wrapper}})
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), string(config))
			other := t.TempDir()
			data, err := os.ReadFile(old.Transcript)
			if err != nil {
				t.Fatal(err)
			}
			rel, err := filepath.Rel(old.NativeHome, old.Transcript)
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(other, rel), string(data))
			if err := s.sessions.Scan(context.Background()); err != nil {
				t.Fatal(err)
			}
			rows, _ := s.sessions.Snapshot()
			var original string
			for _, row := range rows {
				if row.ID == old.RootSessionID && paths.SameDir(row.Home, old.NativeHome) {
					original = sessions.SessionSource(row)
				}
			}
			if original == "" {
				t.Fatal("missing original session")
			}
			calls := 0
			login := []string{"PATH=" + os.Getenv("PATH"), key + "=" + old.NativeHome, key + "=" + other}
			s.LoginEnv = func() ([]string, error) { calls++; return login, nil }
			s.LoginEnvPeek = func() ([]string, bool) { return login, true }
			ctx := context.Background()
			// The daemon indexed only its own home. A new login environment
			// introduces the second home without a manual index registration.
			initial, denied := s.prepareSession(ctx, f.request, old.RootSessionID, false)
			if denied != nil || !paths.SameDir(initial.m.NativeHome, other) {
				t.Fatalf("launch did not find the login home: %v", denied)
			}
			calls = 0
			preview, refusal := s.prepareSessionPreview(ctx, f.request, old.RootSessionID)
			if refusal != nil || calls != 0 || !paths.SameDir(preview.m.NativeHome, other) || preview.m.Leader {
				t.Errorf("preview selected daemon home or spawned a shell: %v (calls %d)", refusal, calls)
			}
			for _, fork := range []bool{false, true} {
				calls = 0
				p, denied := s.prepareSession(ctx, f.request, old.RootSessionID, fork)
				if denied != nil || !paths.SameDir(p.m.NativeHome, other) || p.m.Leader || calls != 1 {
					t.Errorf("history ignored launch home (fork=%v): %v (calls %d)", fork, denied, calls)
				}
				req := f.request
				req.Source = original
				if _, denied := s.prepareSession(ctx, req, old.RootSessionID, fork); denied == nil || !strings.Contains(denied.err.Error(), "会话目录") {
					t.Errorf("explicit source allowed an unpinned wrapper across homes (fork=%v): %v", fork, denied)
				}
			}
		})
	}
}
