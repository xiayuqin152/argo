package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func renderClaudeSuggestionScreen(t *testing.T, bodyRows ...string) ptyd.Screen {
	t.Helper()
	rule := strings.Repeat("─", 60)
	rows := append([]string{"● Done.", rule}, bodyRows...)
	rows = append(rows, rule, "  ? for shortcuts")
	return ptyd.RenderScreen([]byte(strings.Join(rows, "\r\n")), 80, 12)
}

func getSuggestion(t *testing.T, mux *http.ServeMux, termID string) (status int, suggestion, engine string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/terminals/"+termID+"/suggestion", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	var body struct {
		Suggestion string `json:"suggestion"`
		Engine     string `json:"engine"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode suggestion response (%d %s): %v", w.Code, w.Body, err)
	}
	return w.Code, body.Suggestion, body.Engine
}

func TestTerminalSuggestionManagedClaudeLifecycleAndCache(t *testing.T) {
	s, m, term := managedInputFixture(t)
	s.loadEvery.Store(int64(time.Nanosecond))

	transcript := filepath.Join(m.NativeHome, "projects", "p", m.RootSessionID+".jsonl")
	write(t, transcript, "")
	notificationHook(t, m, "SessionStart", map[string]any{"source": "startup", "transcript_path": transcript})

	var mu sync.Mutex
	curTerm := term
	curTerm.PID = 4242
	curTerm.Cols = 80
	curTerm.Rows = 12
	curTerm.OutputAt = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	curScreen := renderClaudeSuggestionScreen(t, "❯ \x1b[7m推\x1b[27m\x1b[2m送并合并 PR\x1b[22m")
	var screenCalls atomic.Int32

	s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
		mu.Lock()
		info := curTerm
		sc := curScreen
		mu.Unlock()
		switch req.Op {
		case "get":
			return ptyd.Response{OK: true, Terminal: &info}
		case "screen":
			screenCalls.Add(1)
			return ptyd.Response{OK: true, Screen: &sc}
		default:
			return ptyd.Response{OK: false, Error: "unsupported op"}
		}
	})

	mux := http.NewServeMux()
	s.registerTerminalRoutes(mux)

	// 1. 0-turn startup managed run must suppress even non-"Try" localized ghost text.
	if code, got, eng := getSuggestion(t, mux, term.ID); code != http.StatusOK || got != "" || eng != "" {
		t.Fatalf("0-turn startup = (%d, %q, %q), want empty suggestion", code, got, eng)
	}

	// 2. Working turn (UserPromptSubmit without Stop) must return "".
	write(t, transcript,
		`{"type":"user","timestamp":"2026-12-20T12:00:01Z","uuid":"u1","message":{"role":"user","content":"fix the bug"}}`+"\n",
	)
	notificationHook(t, m, "UserPromptSubmit", nil)
	if code, got, eng := getSuggestion(t, mux, term.ID); code != http.StatusOK || got != "" || eng != "" {
		t.Fatalf("working turn = (%d, %q, %q), want empty suggestion", code, got, eng)
	}

	// 3. Waiting with an active Ask (PermissionRequest) must return "".
	notificationHook(t, m, "PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "git status"}})
	if code, got, eng := getSuggestion(t, mux, term.ID); code != http.StatusOK || got != "" || eng != "" {
		t.Fatalf("waiting permission = (%d, %q, %q), want empty suggestion", code, got, eng)
	}

	// 4. Completed post-turn idle with focused software-cursor ghost text returns suggestion.
	write(t, transcript,
		`{"type":"user","timestamp":"2026-12-20T12:00:01Z","uuid":"u1","message":{"role":"user","content":"fix the bug"}}`+"\n"+
			`{"type":"assistant","timestamp":"2026-12-20T12:00:05Z","uuid":"a1","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Done."}]}}`+"\n",
	)
	notificationHook(t, m, "Stop", nil)

	screenCalls.Store(0)
	if code, got, eng := getSuggestion(t, mux, term.ID); code != http.StatusOK || got != "推送并合并 PR" || eng != "claude" {
		t.Fatalf("focused CJK post-turn = (%d, %q, %q), want (200, %q, %q)", code, got, eng, "推送并合并 PR", "claude")
	}
	// Repeated poll with unchanged OutputAt must reuse terminalObservations cache (0 extra screen RPCs).
	if code, got, eng := getSuggestion(t, mux, term.ID); code != http.StatusOK || got != "推送并合并 PR" || eng != "claude" {
		t.Fatalf("cached repeat poll = (%d, %q, %q)", code, got, eng)
	}
	if calls := screenCalls.Load(); calls != 1 {
		t.Fatalf("screen RPC calls = %d, want 1 (cached by OutputAt)", calls)
	}

	setScreen := func(sc ptyd.Screen) {
		mu.Lock()
		curScreen = sc
		curTerm.OutputAt = curTerm.OutputAt.Add(time.Second)
		mu.Unlock()
	}

	// 5. Unfocused SGR 2 ghost text returns suggestion.
	setScreen(renderClaudeSuggestionScreen(t, "❯ \x1b[2m推送并合并 PR\x1b[22m"))
	if code, got, eng := getSuggestion(t, mux, term.ID); code != http.StatusOK || got != "推送并合并 PR" || eng != "claude" {
		t.Fatalf("unfocused CJK post-turn = (%d, %q, %q)", code, got, eng)
	}

	// 6. Focused ASCII software-cursor ghost text returns suggestion.
	setScreen(renderClaudeSuggestionScreen(t, "❯ \x1b[7mR\x1b[27m\x1b[2mun tests\x1b[22m"))
	if code, got, eng := getSuggestion(t, mux, term.ID); code != http.StatusOK || got != "Run tests" || eng != "claude" {
		t.Fatalf("focused ASCII post-turn = (%d, %q, %q)", code, got, eng)
	}

	// 7. Static Try "..." placeholder returns "".
	setScreen(renderClaudeSuggestionScreen(t, "❯ \x1b[2mTry \"fix lint errors\"\x1b[22m"))
	if code, got, eng := getSuggestion(t, mux, term.ID); code != http.StatusOK || got != "" || eng != "" {
		t.Fatalf("static Try placeholder = (%d, %q, %q), want empty", code, got, eng)
	}

	// 8. Real user draft with block cursor (not faint) returns "".
	setScreen(renderClaudeSuggestionScreen(t, "❯ \x1b[7mR\x1b[27mun tests"))
	if code, got, eng := getSuggestion(t, mux, term.ID); code != http.StatusOK || got != "" || eng != "" {
		t.Fatalf("real user draft = (%d, %q, %q), want empty", code, got, eng)
	}

	// 9. Busy spinner on screen returns "" even if snapshot says Done.
	rule := strings.Repeat("─", 60)
	busyScreen := ptyd.RenderScreen([]byte(strings.Join([]string{
		"✻ Thinking… (esc to interrupt)",
		rule,
		"❯ \x1b[2mRun tests\x1b[22m",
		rule,
	}, "\r\n")), 80, 12)
	setScreen(busyScreen)
	if code, got, eng := getSuggestion(t, mux, term.ID); code != http.StatusOK || got != "" || eng != "" {
		t.Fatalf("busy screen = (%d, %q, %q), want empty", code, got, eng)
	}

	// 10. Dialog screen returns "".
	dialogScreen := ptyd.RenderScreen([]byte(strings.Join([]string{
		" Do you want to proceed?",
		" ❯ 1. Yes",
		"   2. No",
		" Esc to cancel",
	}, "\r\n")), 80, 12)
	setScreen(dialogScreen)
	if code, got, eng := getSuggestion(t, mux, term.ID); code != http.StatusOK || got != "" || eng != "" {
		t.Fatalf("dialog screen = (%d, %q, %q), want empty", code, got, eng)
	}

	// 11. Exited terminal returns "".
	mu.Lock()
	curTerm.Alive = false
	mu.Unlock()
	setScreen(renderClaudeSuggestionScreen(t, "❯ \x1b[2mRun tests\x1b[22m"))
	if code, got, eng := getSuggestion(t, mux, term.ID); code != http.StatusOK || got != "" || eng != "" {
		t.Fatalf("exited terminal = (%d, %q, %q), want empty", code, got, eng)
	}
}

func TestTerminalSuggestionCodexAndUnsupportedEngine(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	home := t.TempDir()
	codexID := "01a191b3-fd10-7ea1-8ee9-e6ed61760099"
	rollout := filepath.Join(home, "sessions", "2026", "12", "20", "rollout-"+codexID+".jsonl")
	write(t, rollout,
		`{"type":"session_meta","timestamp":"2026-12-20T12:00:00Z","payload":{"id":"`+codexID+`","cwd":"`+home+`"}}`+"\n"+
			`{"type":"response_item","timestamp":"2026-12-20T12:00:01Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"fix tests"}]}}`+"\n"+
			`{"type":"response_item","timestamp":"2026-12-20T12:00:02Z","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done."}]}}`+"\n"+
			`{"type":"event_msg","timestamp":"2026-12-20T12:00:03Z","payload":{"type":"task_complete"}}`+"\n",
	)
	m := model.Manifest{
		ID:            store.NewID(),
		LaunchID:      store.NewID(),
		CWD:           home,
		NativeHome:    home,
		Transcript:    rollout,
		WorkspaceID:   "ws",
		RootSessionID: codexID,
		Profile:       model.Profile{Engine: "codex"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	s := agentEventStreamFixture(t)
	s.loadEvery.Store(int64(time.Nanosecond))

	metaCodex, _ := json.Marshal(agentMeta{Run: m.ID, Launch: m.LaunchID, Engine: "codex"})
	metaOther, _ := json.Marshal(agentMeta{Run: m.ID, Launch: m.LaunchID, Engine: "other"})
	codexScreen := ptyd.RenderScreen([]byte(strings.Join([]string{
		"• Done.",
		"› \x1b[7mR\x1b[27m\x1b[2mun go test ./...\x1b[22m",
		"",
		"  ? for shortcuts",
	}, "\r\n")), 80, 10)

	termCodex := ptyd.Info{ID: "term-codex", WS: m.WorkspaceID, Alive: true, PID: 1001, Cols: 80, Rows: 10, OutputAt: time.Now().UTC(), Agent: metaCodex}
	termOther := ptyd.Info{ID: "term-other", WS: m.WorkspaceID, Alive: true, PID: 1002, Cols: 80, Rows: 10, OutputAt: time.Now().UTC(), Agent: metaOther}

	s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
		switch req.Op {
		case "get":
			if req.ID == "term-codex" {
				return ptyd.Response{OK: true, Terminal: &termCodex}
			}
			return ptyd.Response{OK: true, Terminal: &termOther}
		case "screen":
			return ptyd.Response{OK: true, Screen: &codexScreen}
		default:
			return ptyd.Response{OK: false, Error: "unsupported op"}
		}
	})

	mux := http.NewServeMux()
	s.registerTerminalRoutes(mux)

	if code, got, eng := getSuggestion(t, mux, "term-codex"); code != http.StatusOK || got != "Run go test ./..." || eng != "codex" {
		t.Fatalf("codex suggestion = (%d, %q, %q), want (200, %q, %q)", code, got, eng, "Run go test ./...", "codex")
	}
	if code, got, eng := getSuggestion(t, mux, "term-other"); code != http.StatusOK || got != "" || eng != "" {
		t.Fatalf("other engine = (%d, %q, %q), want empty", code, got, eng)
	}
}

func TestTerminalSuggestionUnmanagedClaudeEndToEnd(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	cli := filepath.Join(e.home, "bin", "claude")
	writeExec(t, cli, "#!/bin/sh\nwhile :; do sleep 1; done\n")

	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": cli + "\n"}, nil)
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Engine == "claude" })

	origScreen := resumeScreen
	defer func() { resumeScreen = origScreen }()

	focusedScreen := renderClaudeSuggestionScreen(t, "❯ \x1b[7m推\x1b[27m\x1b[2m送并合并 PR\x1b[22m")
	resumeScreen = func(*Server, string) (ptyd.Screen, error) { return focusedScreen, nil }

	var view struct {
		Suggestion string `json:"suggestion"`
		Engine     string `json:"engine"`
	}
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/suggestion", nil, &view)
	if view.Suggestion != "推送并合并 PR" || view.Engine != "claude" {
		t.Fatalf("unmanaged focused suggestion = %+v, want suggestion=%q engine=claude", view, "推送并合并 PR")
	}

	// Non-dim user draft must return empty suggestion.
	draftScreen := renderClaudeSuggestionScreen(t, "❯ \x1b[7m推\x1b[27m送并合并 PR")
	resumeScreen = func(*Server, string) (ptyd.Screen, error) { return draftScreen, nil }
	view = struct {
		Suggestion string `json:"suggestion"`
		Engine     string `json:"engine"`
	}{}
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/suggestion", nil, &view)
	if view.Suggestion != "" || view.Engine != "" {
		t.Fatalf("unmanaged user draft = %+v, want empty", view)
	}
}
