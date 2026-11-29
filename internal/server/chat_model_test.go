package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/ptyd/ptydtest"
	"loom/internal/restore"
	"loom/internal/testisolate"
	"loom/internal/workspace"
)

// No TCP listener or real CLI: HTTP goes through env.do and PTYs use a private
// Unix socket. ptydtest owns, kills and waits for every fake process it starts.
func chatModelFixture(t *testing.T, engine string) *restartAgent {
	t.Helper()
	base, err := os.MkdirTemp("/tmp", "chat-model-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	home := filepath.Join(base, "home")
	for _, dir := range []string{home, filepath.Join(base, "bin")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	for _, item := range []struct{ key, dir string }{{"XDG_STATE_HOME", "state"}, {"XDG_CONFIG_HOME", "config"}, {"XDG_CACHE_HOME", "cache"}} {
		t.Setenv(item.key, filepath.Join(base, item.dir))
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("SHELL", "/bin/false")
	bin := filepath.Join(base, "bin")
	t.Setenv("PATH", testisolate.Path(bin))
	t.Setenv("LOOM_CLI_PATH", bin)
	client := ptydtest.Start(t, filepath.Join(base, "pty.sock"))
	ws := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
	s, err := newServer(Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour}, testToken, ws, client,
		fstest.MapFS{"index.html": {Data: []byte(testPage)}, "css/app.css": {Data: []byte("body{}")}, "favicon.svg": {Data: []byte("<svg/>")}, "js/app.js": {Data: []byte("export {}")}}, filepath.Join(bin, "argo"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	s.RG = func() string { return "" }
	e := &env{t: t, home: home, s: s, host: "127.0.0.1:24410"}
	write(t, filepath.Join(bin, "argo"), "#!/bin/sh\n[ \"$1\" = _agent ] || exit 9\nshift 3\nexec \"$@\"\n")
	write(t, filepath.Join(bin, "fake-model-cli"), "#!/bin/sh\nline=$(printf '%s' \"$*\" | tr '\\n' ' ')\nprintf '%s\\n' \"$line\" >> \"$LOOM_RUN_DIR/args.log\"\nprintf '› '\nexec /bin/sleep 60\n")
	for _, name := range []string{"argo", "fake-model-cli"} {
		if err := os.Chmod(filepath.Join(bin, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"--model=fixture-old"}
	if engine == "codex" {
		args = []string{"-c", `model="fixture-old"`, "-c", `model_reasoning_effort="high"`}
	}
	p := model.Profile{Name: "Fixture", Engine: engine, Command: "fake-model-cli", NativeHome: filepath.Join(home, "."+engine), Args: args}
	if engine == "claude" {
		p.FallbackModels = []string{"fixture-fallback"}
	}
	config, _ := json.Marshal(map[string]any{"profiles": []model.Profile{p}})
	write(t, filepath.Join(base, "config", "loom", "config.json"), string(config))
	rs := restore.New(restore.Options{PTY: func() *ptyd.Client { return client }, WS: ws, Launch: s.LaunchAgent, WithManifest: s.WithManifest})
	s.ReopenAgent, s.AgentResumable = rs.Reopen, restore.Resumable
	s.ReopenAgentWithContext = rs.ReopenWithContext
	s.ReopenAgentModel = rs.ReopenWithContextSession
	a := &restartAgent{e: e}
	dir, _ := e.repos()
	a.ws = e.workspace(dir)
	request := map[string]any{"ws": a.ws, "cwd": dir, "profile": p.Name, "context": "root:" + dir, "leader": true}
	if engine == "codex" {
		request["codexContext"] = map[string]int{"windowTokens": 1200, "autoCompactTokens": 900}
	}
	e.api(http.MethodPost, "/api/agents", request, &a.term)
	a.run = a.term.Agent.Run
	a.launched(t, 1)
	m, _ := store.Manifest(a.run)
	if engine == "claude" {
		a.resumable(t)
	} else {
		m.RootSessionID = store.UUID()
		m.Transcript = filepath.Join(p.NativeHome, "sessions", "fixture.jsonl")
		meta, _ := json.Marshal(map[string]any{"type": "session_meta", "timestamp": m.Created.Format(time.RFC3339Nano), "payload": map[string]any{"id": m.RootSessionID, "cwd": dir}})
		write(t, m.Transcript, string(meta)+"\n")
		if err := s.WithManifest(m.ID, func() error { return store.Write(m.ID, "manifest.json", m) }); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("LOOM_RUN_ID", a.run)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	a.hook = func(event string) { notificationHook(t, m, event, nil) }
	return a
}

func testChatModelRestart(t *testing.T, engine string) {
	a := chatModelFixture(t, engine)
	m, _ := store.Manifest(a.run)
	origin := managedOrigin(m)
	if !origin.Valid() {
		t.Fatal("fixture has no native session")
	}
	// A later global edit must not replace the run's saved arguments.
	configPath, _ := providers.ConfigPath()
	config, _ := os.ReadFile(configPath)
	write(t, configPath, strings.ReplaceAll(string(config), "fixture-old", "fixture-global-edit"))
	config, _ = os.ReadFile(configPath)
	want, err := providers.WithModel(m.Profile, "fixture-new")
	if err != nil {
		t.Fatal(err)
	}
	code, result, body := a.restart(t, map[string]any{"model": "fixture-new", "target": origin})
	if code != http.StatusOK || !result.Resumed || result.Terminal.Agent.Run != a.run || result.Old != a.term.ID || result.Terminal.WS != a.ws || result.Terminal.Context != a.term.Context {
		t.Fatalf("restart: %d %s", code, body)
	}
	lines := a.launched(t, 2)
	flag := "--model fixture-new"
	resume := "--resume " + origin.Session
	if engine == "codex" {
		flag, resume = "-m fixture-new", "resume "+origin.Session
		for _, value := range []string{"model_context_window=1200", "model_auto_compact_token_limit=900", `model_reasoning_effort="high"`} {
			if !strings.Contains(lines[1], value) {
				t.Fatalf("lost Codex LD option %s: %s", value, lines[1])
			}
		}
	}
	if !strings.Contains(lines[1], flag) || !strings.Contains(lines[1], resume) || strings.Contains(lines[1], "fixture-old") {
		t.Fatalf("native argv: %q", lines)
	}
	after, _ := store.Manifest(a.run)
	if !reflect.DeepEqual(after.Profile, want) || after.ID != m.ID || after.WorkspaceID != m.WorkspaceID || after.NativeHome != m.NativeHome || after.RootSessionID != origin.Session || after.Leader != m.Leader || !reflect.DeepEqual(after.CodexContext, m.CodexContext) || after.Autonomy != m.Autonomy || after.TeamID != m.TeamID {
		t.Fatalf("saved launch not preserved: before %+v, after %+v", m, after)
	}
	if current, _ := os.ReadFile(configPath); string(current) != string(config) {
		t.Fatal("session switch edited global config")
	}
	var detail teamView
	a.e.api(http.MethodGet, "/api/agents/"+a.run, nil, &detail)
	if detail.ModelSelection != "fixture-new" {
		t.Fatalf("selection not exposed: %+v", detail)
	}
	// A subsequent ordinary restart keeps the chosen model from the snapshot.
	if code, _, body = a.restart(t, nil); code != http.StatusOK {
		t.Fatalf("restart again: %d %s", code, body)
	}
	if lines = a.launched(t, 3); !strings.Contains(lines[2], flag) {
		t.Fatalf("selection lost: %q", lines)
	}
	// A second explicit choice continues the same native session from the
	// latest saved profile, rather than reusing the first choice or its pane.
	const third = "fixture-third"
	thirdWant, err := providers.WithModel(want, third)
	if err != nil {
		t.Fatal(err)
	}
	if code, _, body = a.restart(t, map[string]any{"model": third, "target": origin}); code != http.StatusOK {
		t.Fatalf("third model restart: %d %s", code, body)
	}
	thirdFlag := "--model " + third
	if engine == "codex" {
		thirdFlag = "-m " + third
	}
	lines = a.launched(t, 4)
	if !strings.Contains(lines[3], thirdFlag) || !strings.Contains(lines[3], resume) || strings.Contains(lines[3], "fixture-new") {
		t.Fatalf("A→B→C lost the latest model/session: %q", lines)
	}
	after, _ = store.Manifest(a.run)
	if !reflect.DeepEqual(after.Profile, thirdWant) || !origin.Matches(managedOrigin(after)) {
		t.Fatalf("third choice changed the launch/session ownership: %+v", after)
	}
}

func TestChatModelRestartClaude(t *testing.T) {
	if !isolate(t) {
		testChatModelRestart(t, "claude")
	}
}

func TestChatModelTierResolvesProfileIdentity(t *testing.T) {
	cli := filepath.Join(t.TempDir(), "wrapper")
	if err := os.WriteFile(cli, []byte("fixture: never executed\n"), 0700); err != nil {
		t.Fatal(err)
	}
	p := model.Profile{Name: "Display Name", Command: "wrapper", Engine: "claude", Path: cli}
	view := modelTiersResponse([]providers.ModelTier{{CLI: "wrapper", Model: "configured"}, {CLI: "missing", Model: "unresolved"}}, true, []model.Profile{p})
	if view.Tiers[0].Profile != p.Name || view.Tiers[0].CLI != "wrapper" || view.Tiers[1].Profile != "" || view.Tiers[1].Problem == "" {
		t.Fatalf("profile identity guessed or lost: %+v", view.Tiers)
	}
}
func TestChatModelRestartCodex(t *testing.T) {
	if !isolate(t) {
		testChatModelRestart(t, "codex")
	}
}

func TestChatModelSwitchRefusals(t *testing.T) {
	if isolate(t) {
		return
	}
	a := chatModelFixture(t, "claude")
	m, _ := store.Manifest(a.run)
	origin := managedOrigin(m)
	stale := origin
	stale.Session = "different-session"
	for _, request := range []struct {
		body map[string]any
		code int
	}{
		{map[string]any{"model": "-bad", "target": origin}, http.StatusBadRequest},
		{map[string]any{"model": "fixture-new"}, http.StatusBadRequest},
		{map[string]any{"model": "fixture-new", "target": stale}, http.StatusConflict},
		{map[string]any{"model": "fixture-new", "target": origin, "force": true}, http.StatusBadRequest},
	} {
		if code, _, body := a.restart(t, request.body); code != request.code {
			t.Fatalf("refusal: %d %s", code, body)
		}
	}
	q, err := a.e.s.queue.get(a.run)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.doc.Items = []queueItem{{ID: "keep", Text: "unsent", Parked: true}}
	q.later = []queueItem{{ID: "later", Text: "scheduled", NotBefore: time.Now().Add(time.Hour)}}
	q.mu.Unlock()
	if code, _, body := a.restart(t, map[string]any{"model": "fixture-new", "target": origin}); code != http.StatusConflict || !strings.Contains(body, "待发") {
		t.Fatalf("pending queue: %d %s", code, body)
	}
	q.mu.Lock()
	if len(q.doc.Items) != 1 || q.doc.Items[0].Text != "unsent" || len(q.later) != 1 || q.later[0].Text != "scheduled" {
		t.Fatal("refusal lost queue")
	}
	q.doc.Items, q.later = nil, nil
	q.mu.Unlock()
	terms, _ := a.e.s.agentTerminals()
	target, err := a.e.s.queue.targetOf(a.run, terms)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.submitted(target)
	q.mu.Unlock()
	if code, _, body := a.restart(t, map[string]any{"model": "fixture-new", "target": origin}); code != http.StatusConflict || !strings.Contains(body, "刚送出") {
		t.Fatalf("submitted message: %d %s", code, body)
	}
	q.mu.Lock()
	q.doc.SubmittedAt, q.doc.SubmittedRev = time.Time{}, ""
	q.mu.Unlock()
	a.e.s.queue.release(a.run, q)
	stubScreen(t, ptyd.Screen{Lines: []string{"", "❯ private native draft"}, CursorX: 22, CursorY: 1}, nil)
	if code, _, body := a.restart(t, map[string]any{"model": "fixture-new", "target": origin}); code != http.StatusConflict || !strings.Contains(body, "还没发出") {
		t.Fatalf("native draft: %d %s", code, body)
	}
	stubScreen(t, idleScreen, nil)
	a.hook("UserPromptSubmit")
	waitCard(t, a.e, a.ws, a.run, func(card agentCard) bool { return card.State == state.Working })
	if code, _, body := a.restart(t, map[string]any{"model": "fixture-new", "target": origin}); code != http.StatusConflict || !strings.Contains(body, `"code":"busy"`) {
		t.Fatalf("busy: %d %s", code, body)
	}
	notificationHook(t, m, "PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "echo fixture"}})
	waitCard(t, a.e, a.ws, a.run, func(card agentCard) bool { return card.State == state.Waiting })
	if code, _, body := a.restart(t, map[string]any{"model": "fixture-new", "target": origin}); code != http.StatusConflict || !strings.Contains(body, `"code":"busy"`) {
		t.Fatalf("waiting: %d %s", code, body)
	}
	if !a.alive(a.term.ID) {
		t.Fatal("refusal ended the existing process")
	}
	if after, _ := store.Manifest(a.run); after.LaunchID != m.LaunchID || !reflect.DeepEqual(after.Profile, m.Profile) {
		t.Fatal("refusal changed the saved launch")
	}
}

func TestChatModelMissingSessionNeverStartsFresh(t *testing.T) {
	if isolate(t) {
		return
	}
	a := chatModelFixture(t, "claude")
	m, _ := store.Manifest(a.run)
	origin := managedOrigin(m)
	reopen := a.e.s.ReopenAgentModel
	a.e.s.ReopenAgentModel = func(ws, run, context, title string, cols, rows int, to *model.Profile, update model.CodexContextUpdate, expectedSession string, viewer ...bool) (ptyd.Info, bool, error) {
		// Simulate loss after the idle/resumable check and old process exit.
		if err := os.Remove(providers.ClaudeTranscriptPath(providers.NativeHome(m), m.CWD, origin.Session)); err != nil {
			t.Fatal(err)
		}
		return reopen(ws, run, context, title, cols, rows, to, update, expectedSession, viewer...)
	}
	code, _, body := a.restart(t, map[string]any{"model": "fixture-new", "target": origin})
	if code != http.StatusInternalServerError || !strings.Contains(body, "没有新建会话") {
		t.Fatalf("missing session: %d %s", code, body)
	}
	if after, _ := store.Manifest(a.run); after.LaunchID != m.LaunchID || !reflect.DeepEqual(after.Profile, m.Profile) {
		t.Fatal("failed model restart changed the launch snapshot")
	}
	dir, _ := store.Dir(a.run)
	args, _ := os.ReadFile(filepath.Join(dir, "args.log"))
	if len(strings.FieldsFunc(string(args), func(r rune) bool { return r == '\n' })) != 1 {
		t.Fatalf("started a replacement without history: %s", args)
	}
}
