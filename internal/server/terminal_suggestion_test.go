package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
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

	focusedScreen := renderClaudeSuggestionScreen(t, "❯ \x1b[7m推\x1b[27m\x1b[2m送并合并 PR\x1b[22m")
	defer swapResumeScreen(func(*Server, string) (ptyd.Screen, error) { return focusedScreen, nil })()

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
	swapResumeScreen(func(*Server, string) (ptyd.Screen, error) { return draftScreen, nil })
	view = struct {
		Suggestion string `json:"suggestion"`
		Engine     string `json:"engine"`
	}{}
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/suggestion", nil, &view)
	if view.Suggestion != "" || view.Engine != "" {
		t.Fatalf("unmanaged user draft = %+v, want empty", view)
	}
}

type suggestionResponse struct {
	Suggestion string `json:"suggestion"`
	Engine     string `json:"engine"`
	Source     string `json:"source"`
}

func getSuggestionFull(t *testing.T, mux *http.ServeMux, termID string) (int, suggestionResponse) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/terminals/"+termID+"/suggestion", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	var body suggestionResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode suggestion response (%d %s): %v", w.Code, w.Body, err)
	}
	return w.Code, body
}

func clearServerSuggestionEnv(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("LOOM_DISABLE_REPLY_SUGGESTION", "")
	for _, k := range []string{
		"ANTHROPIC_BASE_URL",
		"ANTHROPIC_API_KEY",
		"ANTHROPIC_AUTH_TOKEN",
		"ANTHROPIC_SMALL_FAST_MODEL",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL",
		"ANTHROPIC_MODEL",
		"OPENAI_API_KEY",
		"OPENAI_BASE_URL",
		"OPENAI_MODEL",
	} {
		t.Setenv(k, "")
	}
}

func TestTerminalSuggestionTier2ClaudeManagedPriorityCacheRedactionAndGuards(t *testing.T) {
	if isolate(t) {
		return
	}
	clearServerSuggestionEnv(t)

	var (
		upstreamCalls atomic.Int32
		lastPromptMu  sync.Mutex
		lastPrompt    string
		replyMu       sync.Mutex
		replyText     = "运行单元测试验证修复"
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		upstreamCalls.Add(1)
		var payload struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err == nil && len(payload.Messages) > 0 {
			lastPromptMu.Lock()
			lastPrompt = payload.Messages[0].Content
			lastPromptMu.Unlock()
		}
		replyMu.Lock()
		rt := replyText
		replyMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content": []map[string]any{{"type": "text", "text": rt}},
		})
	}))
	defer srv.Close()

	s, m, term := managedInputFixture(t)
	s.loadEvery.Store(int64(time.Nanosecond))
	s.replySuggestions = providers.NewPredictor(srv.Client())

	// Configure Anthropic gateway in the run's NativeHome settings.json.
	settings := `{"env":{"ANTHROPIC_BASE_URL":"` + srv.URL + `","ANTHROPIC_AUTH_TOKEN":"tok-claude-tier2-123456","ANTHROPIC_SMALL_FAST_MODEL":"haiku-tier2"}}`
	write(t, filepath.Join(m.NativeHome, "settings.json"), settings)

	transcript := filepath.Join(m.NativeHome, "projects", providers.ClaudeProjectPath(m.CWD), m.RootSessionID+".jsonl")
	write(t, transcript,
		`{"type":"user","timestamp":"2026-12-20T12:00:01Z","uuid":"u1","message":{"role":"user","content":"Check token sk-proj-secretvalue123456 and fix bug"}}`+"\n"+
			`{"type":"assistant","timestamp":"2026-12-20T12:00:05Z","uuid":"a1","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Fixed the bug. Want me to run tests?"}]}}`+"\n",
	)
	notificationHook(t, m, "SessionStart", map[string]any{"source": "startup", "transcript_path": transcript})
	notificationHook(t, m, "Stop", nil)

	var mu sync.Mutex
	curTerm := term
	curTerm.PID = 4242
	curTerm.Cols = 80
	curTerm.Rows = 12
	curTerm.OutputAt = time.Date(2026, 12, 20, 12, 0, 10, 0, time.UTC)
	// Tier 1 screen with native dim ghost suggestion.
	curScreen := renderClaudeSuggestionScreen(t, "❯ \x1b[7m推\x1b[27m\x1b[2m送分支\x1b[22m")

	s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
		mu.Lock()
		info := curTerm
		sc := curScreen
		mu.Unlock()
		switch req.Op {
		case "get":
			return ptyd.Response{OK: true, Terminal: &info}
		case "screen":
			return ptyd.Response{OK: true, Screen: &sc}
		default:
			return ptyd.Response{OK: false, Error: "unsupported op"}
		}
	})
	setScreen := func(sc ptyd.Screen) {
		mu.Lock()
		curScreen = sc
		curTerm.OutputAt = curTerm.OutputAt.Add(time.Second)
		mu.Unlock()
	}

	mux := http.NewServeMux()
	s.registerTerminalRoutes(mux)

	// 1. Tier 1 priority over Tier 2: native dim ghost text returns source="native" with 0 upstream calls.
	code, resp := getSuggestionFull(t, mux, term.ID)
	if code != http.StatusOK || resp.Suggestion != "推送分支" || resp.Engine != "claude" || resp.Source != "native" {
		t.Fatalf("Tier 1 response = (%d, %+v), want native suggestion", code, resp)
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("Tier 1 must not hit upstream, got %d calls", upstreamCalls.Load())
	}

	// 2. DimRows == nil (older ptyd) with empty input box falls back to Tier 2 (source="model").
	noDimScreen := renderClaudeSuggestionScreen(t, "❯ ")
	noDimScreen.DimRows = nil
	setScreen(noDimScreen)

	// Repeated GETs must hit LRU cache (exactly 1 upstream call).
	for i := range 3 {
		code, resp = getSuggestionFull(t, mux, term.ID)
		if code != http.StatusOK || resp.Suggestion != "运行单元测试验证修复" || resp.Engine != "claude" || resp.Source != "model" {
			t.Fatalf("Tier 2 call %d = (%d, %+v), want model suggestion", i, code, resp)
		}
	}
	if got := upstreamCalls.Load(); got != 1 {
		t.Fatalf("upstream calls across 3 repeated GETs = %d, want 1", got)
	}
	lastPromptMu.Lock()
	sent := lastPrompt
	lastPromptMu.Unlock()
	if strings.Contains(sent, "sk-proj-secretvalue123456") || !strings.Contains(sent, "[REDACTED]") {
		t.Fatalf("secret redaction failed in Tier 2 prompt: %q", sent)
	}

	// 3. Open dialog menu must block Tier 2 (even with new transcript offset).
	dialogScreen := ptyd.RenderScreen([]byte(strings.Join([]string{
		" Do you want to proceed?",
		" ❯ 1. Yes",
		"   2. No",
		" Esc to cancel",
	}, "\r\n")), 80, 12)
	dialogScreen.DimRows = nil
	setScreen(dialogScreen)
	code, resp = getSuggestionFull(t, mux, term.ID)
	if code != http.StatusOK || resp.Suggestion != "" || resp.Source != "" {
		t.Fatalf("dialog screen = (%d, %+v), want empty", code, resp)
	}

	// 4. User draft in input box must block Tier 2.
	draftScreen := renderClaudeSuggestionScreen(t, "❯ my draft message")
	draftScreen.DimRows = nil
	setScreen(draftScreen)
	code, resp = getSuggestionFull(t, mux, term.ID)
	if code != http.StatusOK || resp.Suggestion != "" || resp.Source != "" {
		t.Fatalf("draft screen = (%d, %+v), want empty", code, resp)
	}

	// 5. Assistant-voice rejection returns empty suggestion on a new turn offset.
	setScreen(noDimScreen)
	replyMu.Lock()
	replyText = "让我帮你运行测试"
	replyMu.Unlock()
	write(t, transcript,
		`{"type":"user","timestamp":"2026-12-20T12:00:01Z","uuid":"u1","message":{"role":"user","content":"fix bug"}}`+"\n"+
			`{"type":"assistant","timestamp":"2026-12-20T12:00:05Z","uuid":"a1","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Fixed. Ready for next step?"}]}}`+"\n"+
			`{"type":"user","timestamp":"2026-12-20T12:00:10Z","uuid":"u2","message":{"role":"user","content":"check logs"}}`+"\n"+
			`{"type":"assistant","timestamp":"2026-12-20T12:00:15Z","uuid":"a2","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Logs look clean."}]}}`+"\n",
	)
	code, resp = getSuggestionFull(t, mux, term.ID)
	if code != http.StatusOK || resp.Suggestion != "" || resp.Source != "" {
		t.Fatalf("assistant-voice reply = (%d, %+v), want empty", code, resp)
	}
	if got := upstreamCalls.Load(); got != 2 {
		t.Fatalf("upstream calls = %d, want 2", got)
	}

	// 6. replySuggestionEnabled=false in config.json suppresses Tier 2.
	cfgPath, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	write(t, cfgPath, `{"version":1,"replySuggestionEnabled":false}`)
	code, resp = getSuggestionFull(t, mux, term.ID)
	if code != http.StatusOK || resp.Suggestion != "" {
		t.Fatalf("settings disabled = (%d, %+v), want empty", code, resp)
	}
	if got := upstreamCalls.Load(); got != 2 {
		t.Fatalf("settings disabled should not hit upstream, got %d", got)
	}
	_ = os.Remove(cfgPath)
}

func TestTerminalSuggestionTier2CodexOpenAIAndClaudeFallback(t *testing.T) {
	if isolate(t) {
		return
	}
	clearServerSuggestionEnv(t)

	var openaiCalls, anthropicCalls atomic.Int32
	openaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		openaiCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Run go test ./internal/server"}}]}`))
	}))
	defer openaiSrv.Close()

	anthropicSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		anthropicCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"继续检查剩余的边界用例"}]}`))
	}))
	defer anthropicSrv.Close()

	t.Setenv("XDG_STATE_HOME", t.TempDir())
	codexHome := filepath.Join(t.TempDir(), ".codex")
	codexID := "01a191b3-fd10-7ea1-8ee9-e6ed61760088"
	rollout := filepath.Join(codexHome, "sessions", "2026", "12", "20", "rollout-"+codexID+".jsonl")
	write(t, rollout,
		`{"type":"session_meta","timestamp":"2026-12-20T12:00:00Z","payload":{"id":"`+codexID+`","cwd":"`+codexHome+`"}}`+"\n"+
			`{"type":"response_item","timestamp":"2026-12-20T12:00:01Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"fix tests"}]}}`+"\n"+
			`{"type":"response_item","timestamp":"2026-12-20T12:00:02Z","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Updated the handler. Should I run tests now?"}]}}`+"\n"+
			`{"type":"event_msg","timestamp":"2026-12-20T12:00:03Z","payload":{"type":"task_complete"}}`+"\n",
	)
	write(t, filepath.Join(codexHome, "config.toml"), "model = \"gpt-5-mini\"\nmodel_provider = \"gw\"\n\n[model_providers.gw]\nbase_url = \""+openaiSrv.URL+"/v1\"\nenv_key = \"CODEX_GW_KEY\"\n")
	t.Setenv("CODEX_GW_KEY", "sk-codex-tier2-123456")

	m := model.Manifest{
		ID:            store.NewID(),
		LaunchID:      store.NewID(),
		CWD:           codexHome,
		NativeHome:    codexHome,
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
	s.replySuggestions = providers.NewPredictor(openaiSrv.Client())

	metaCodex, _ := json.Marshal(agentMeta{Run: m.ID, Launch: m.LaunchID, Engine: "codex"})
	codexNoDimScreen := ptyd.RenderScreen([]byte(strings.Join([]string{
		"• Updated the handler.",
		"› ",
		"",
		"  ? for shortcuts",
	}, "\r\n")), 80, 10)
	codexNoDimScreen.DimRows = nil

	termCodex := ptyd.Info{ID: "term-codex-t2", WS: m.WorkspaceID, Alive: true, PID: 1001, Cols: 80, Rows: 10, OutputAt: time.Now().UTC(), Agent: metaCodex}
	s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
		switch req.Op {
		case "get":
			return ptyd.Response{OK: true, Terminal: &termCodex}
		case "screen":
			return ptyd.Response{OK: true, Screen: &codexNoDimScreen}
		default:
			return ptyd.Response{OK: false, Error: "unsupported op"}
		}
	})

	mux := http.NewServeMux()
	s.registerTerminalRoutes(mux)

	// 1. Codex with DimRows==nil uses OpenAI-compatible gateway.
	code, resp := getSuggestionFull(t, mux, termCodex.ID)
	if code != http.StatusOK || resp.Suggestion != "Run go test ./internal/server" || resp.Engine != "codex" || resp.Source != "model" {
		t.Fatalf("codex OpenAI Tier 2 = (%d, %+v)", code, resp)
	}
	if openaiCalls.Load() != 1 || anthropicCalls.Load() != 0 {
		t.Fatalf("calls = (openai=%d, anthropic=%d), want (1, 0)", openaiCalls.Load(), anthropicCalls.Load())
	}

	// 2. OAuth-only Codex (no gateway key) falls back to host ~/.claude/settings.json!
	t.Setenv("CODEX_GW_KEY", "")
	write(t, filepath.Join(codexHome, "auth.json"), `{"OPENAI_API_KEY":null,"tokens":{"access_token":"oauth-only"}}`)
	write(t, filepath.Join(os.Getenv("HOME"), ".claude", "settings.json"),
		`{"env":{"ANTHROPIC_BASE_URL":"`+anthropicSrv.URL+`","ANTHROPIC_AUTH_TOKEN":"tok-claude-fb-123456","ANTHROPIC_DEFAULT_HAIKU_MODEL":"haiku-fb"}}`,
	)
	// Use a fresh Predictor so cache does not serve the earlier OpenAI response.
	s.replySuggestions = providers.NewPredictor(anthropicSrv.Client())

	code, resp = getSuggestionFull(t, mux, termCodex.ID)
	if code != http.StatusOK || resp.Suggestion != "继续检查剩余的边界用例" || resp.Engine != "codex" || resp.Source != "model" {
		t.Fatalf("codex fallback to claude = (%d, %+v)", code, resp)
	}
	if anthropicCalls.Load() != 1 {
		t.Fatalf("anthropic fallback calls = %d, want 1", anthropicCalls.Load())
	}
}

func TestTerminalSuggestionTier2UnmanagedAndContextCancel(t *testing.T) {
	if isolate(t) {
		return
	}
	clearServerSuggestionEnv(t)

	var (
		calls         atomic.Int32
		blockFirst    atomic.Bool
		firstStarted  = make(chan struct{})
		firstCanceled = make(chan struct{})
	)
	blockFirst.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		n := calls.Add(1)
		if n == 1 && blockFirst.Load() {
			close(firstStarted)
			<-r.Context().Done()
			close(firstCanceled)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"部署到测试环境验证"}]}`))
	}))
	defer func() {
		srv.CloseClientConnections()
		srv.Close()
	}()

	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-unmanaged-123456")

	home := os.Getenv("HOME")
	sessionID := "unmanaged-session-1"
	transcript := filepath.Join(home, ".claude", "projects", "p", sessionID+".jsonl")
	write(t, transcript,
		`{"type":"user","timestamp":"2026-12-20T12:00:01Z","uuid":"u1","message":{"role":"user","content":"重构缓存模块"}}`+"\n"+
			`{"type":"assistant","timestamp":"2026-12-20T12:00:05Z","uuid":"a1","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"重构完成且单测通过，接下来要部署验证吗？"}]}}`+"\n",
	)

	s := agentEventStreamFixture(t)
	s.replySuggestions = providers.NewPredictor(srv.Client())

	noDimScreen := renderClaudeSuggestionScreen(t, "❯ ")
	noDimScreen.DimRows = nil
	term := ptyd.Info{ID: "term-unmanaged-1", WS: "ws", Alive: true, PID: os.Getpid(), Cols: 80, Rows: 12, OutputAt: time.Now().UTC()}
	s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
		switch req.Op {
		case "get":
			return ptyd.Response{OK: true, Terminal: &term}
		case "screen":
			return ptyd.Response{OK: true, Screen: &noDimScreen}
		default:
			return ptyd.Response{OK: false, Error: "unsupported op"}
		}
	})

	origFG := chatForegroundProcesses
	origBind := chatBindManualSession
	origLive := chatLiveUnmanagedIdentity
	chatForegroundProcesses = func(int) []providers.ForegroundProcess {
		return []providers.ForegroundProcess{{PID: os.Getpid(), Name: "claude", Argv: []string{"claude"}}}
	}
	chatBindManualSession = func(*Server, context.Context, string, []providers.ForegroundProcess, string) (providers.ManualSession, bool, bool) {
		return providers.ManualSession{}, false, false
	}
	chatLiveUnmanagedIdentity = func(*Server, ptyd.Info) (string, string, string, terminalAgentIdentity, string) {
		return "claude", "claude", "Claude Code", terminalAgentIdentity{
			Engine: "claude", PID: os.Getpid(), Start: providers.ProcessStart(os.Getpid()), Started: time.Now().UTC(), Session: sessionID,
		}, transcript
	}
	t.Cleanup(func() {
		chatForegroundProcesses = origFG
		chatBindManualSession = origBind
		chatLiveUnmanagedIdentity = origLive
	})

	mux := http.NewServeMux()
	s.registerTerminalRoutes(mux)

	// 1. Aborting the HTTP request cancels upstream immediately and does not cache empty.
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/api/terminals/"+term.ID+"/suggestion", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		mux.ServeHTTP(w, req)
	}()
	select {
	case <-firstStarted:
	case <-done:
		t.Fatalf("ServeHTTP exited before hitting upstream: status=%d body=%q", w.Code, w.Body.String())
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for upstream request to start")
	}
	cancel()
	select {
	case <-firstCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream HTTP request was not canceled when client aborted GET /suggestion")
	}
	<-done

	// 2. Subsequent GET on the same unmanaged terminal succeeds with Tier 2 model suggestion.
	blockFirst.Store(false)
	code, resp := getSuggestionFull(t, mux, term.ID)
	if code != http.StatusOK || resp.Suggestion != "部署到测试环境验证" || resp.Engine != "claude" || resp.Source != "model" {
		t.Fatalf("unmanaged Tier 2 after cancel = (%d, %+v)", code, resp)
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want 2", calls.Load())
	}

	// 3. Unmanaged Codex terminal with DimRows==nil falls back to host Claude gateway cleanly.
	codexID := "01a191b3-fd10-7ea1-8ee9-e6ed61760077"
	codexRollout := filepath.Join(home, ".codex", "sessions", "2026", "12", "20", "rollout-"+codexID+".jsonl")
	write(t, codexRollout,
		`{"type":"session_meta","timestamp":"2026-12-20T12:00:00Z","payload":{"id":"`+codexID+`","cwd":"`+home+`"}}`+"\n"+
			`{"type":"response_item","timestamp":"2026-12-20T12:00:01Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"build release"}]}}`+"\n"+
			`{"type":"response_item","timestamp":"2026-12-20T12:00:02Z","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Build succeeded. Deploy to staging?"}]}}`+"\n"+
			`{"type":"event_msg","timestamp":"2026-12-20T12:00:03Z","payload":{"type":"task_complete"}}`+"\n",
	)
	codexTerm := ptyd.Info{ID: "term-unmanaged-codex", WS: "ws", Alive: true, PID: os.Getpid(), Cols: 80, Rows: 10, OutputAt: time.Now().UTC()}
	codexNoDim := ptyd.RenderScreen([]byte(strings.Join([]string{
		"• Build succeeded.",
		"› ",
		"",
		"  ? for shortcuts",
	}, "\r\n")), 80, 10)
	codexNoDim.DimRows = nil
	s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
		switch req.Op {
		case "get":
			return ptyd.Response{OK: true, Terminal: &codexTerm}
		case "screen":
			return ptyd.Response{OK: true, Screen: &codexNoDim}
		default:
			return ptyd.Response{OK: false, Error: "unsupported op"}
		}
	})
	chatForegroundProcesses = func(int) []providers.ForegroundProcess {
		return []providers.ForegroundProcess{{PID: os.Getpid(), Name: "codex", Argv: []string{"codex"}}}
	}
	chatLiveUnmanagedIdentity = func(*Server, ptyd.Info) (string, string, string, terminalAgentIdentity, string) {
		return "codex", "codex", "Codex", terminalAgentIdentity{
			Engine: "codex", PID: os.Getpid(), Start: providers.ProcessStart(os.Getpid()), Started: time.Now().UTC(), Session: codexID,
		}, codexRollout
	}
	code, resp = getSuggestionFull(t, mux, codexTerm.ID)
	if code != http.StatusOK || resp.Suggestion != "部署到测试环境验证" || resp.Engine != "codex" || resp.Source != "model" {
		t.Fatalf("unmanaged codex Tier 2 = (%d, %+v)", code, resp)
	}
}
