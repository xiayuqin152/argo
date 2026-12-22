package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/argocli"
	"loom/internal/configfile"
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
	return getSuggestionFullWithQuery(t, mux, termID, "")
}

func getSuggestionFullWithQuery(t *testing.T, mux *http.ServeMux, termID, rawQuery string) (int, suggestionResponse) {
	t.Helper()
	target := "/api/terminals/" + termID + "/suggestion"
	if rawQuery != "" {
		target += "?" + rawQuery
	}
	req := httptest.NewRequest(http.MethodGet, target, nil)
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

	// 4. User draft in input box must block Tier 2 on terminal surface (both when
	//    older ptyd has cursor inside the box and when newer ptyd populates DimRows).
	draftScreen := renderClaudeSuggestionScreen(t, "❯ my draft message")
	draftScreen.DimRows = nil
	draftScreen.CursorX = 20
	draftScreen.CursorY = 2
	setScreen(draftScreen)
	code, resp = getSuggestionFull(t, mux, term.ID)
	if code != http.StatusOK || resp.Suggestion != "" || resp.Source != "" {
		t.Fatalf("draft screen = (%d, %+v), want empty", code, resp)
	}
	draftScreenWithDim := renderClaudeSuggestionScreen(t, "❯ my draft message")
	draftScreenWithDim.DimRows = []int{4}
	setScreen(draftScreenWithDim)
	code, resp = getSuggestionFull(t, mux, term.ID)
	if code != http.StatusOK || resp.Suggestion != "" || resp.Source != "" {
		t.Fatalf("draft screen with DimRows = (%d, %+v), want empty", code, resp)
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
		calls            atomic.Int32
		upstreamCanceled atomic.Bool
		firstStarted     = make(chan struct{})
		releaseFirst     = make(chan struct{})
		firstFinished    = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		n := calls.Add(1)
		if n == 1 {
			close(firstStarted)
			select {
			case <-releaseFirst:
			case <-r.Context().Done():
				upstreamCanceled.Store(true)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"部署到测试环境验证"}]}`))
			close(firstFinished)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"部署到测试环境验证"}]}`))
	}))
	defer func() {
		select {
		case <-releaseFirst:
		default:
			close(releaseFirst)
		}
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

	// 1. Aborting the HTTP request returns promptly WITHOUT canceling the bounded
	//    background singleflight so the work still populates the LRU cache.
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
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ServeHTTP did not return promptly when client aborted GET /suggestion")
	}

	// 2. Releasing upstream completes the background singleflight; subsequent GET
	//    on the same unmanaged terminal hits the LRU cache with 1 total upstream call.
	close(releaseFirst)
	select {
	case <-firstFinished:
	case <-time.After(2 * time.Second):
		t.Fatal("background singleflight did not complete after client abort")
	}
	if upstreamCanceled.Load() {
		t.Fatal("cached upstream HTTP request was canceled on transient client abort")
	}
	code, resp := getSuggestionFull(t, mux, term.ID)
	if code != http.StatusOK || resp.Suggestion != "部署到测试环境验证" || resp.Engine != "claude" || resp.Source != "model" {
		t.Fatalf("unmanaged Tier 2 after cancel = (%d, %+v)", code, resp)
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1 (cached from background singleflight)", calls.Load())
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

func doJSONReq(t *testing.T, mux *http.ServeMux, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = strings.NewReader(string(raw))
	}
	req := httptest.NewRequest(method, path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

func TestReplySuggestionSettingsCRUDMaskingSSRFAndConcurrency(t *testing.T) {
	clearServerSuggestionEnv(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	s := &Server{}
	mux := http.NewServeMux()
	s.registerReplySuggestionSettings(mux)
	s.registerConfigTransfer(mux)

	// 1. Default GET when config.json is absent.
	w := doJSONReq(t, mux, http.MethodGet, "/api/settings/reply-suggestion", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("default GET = %d %s", w.Code, w.Body)
	}
	var view replySuggestionView
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if !view.Enabled || view.Mode != "auto" || view.Protocol != "anthropic" || view.HasAPIKey || view.APIKeyHint != "" {
		t.Fatalf("default view = %+v", view)
	}

	// 2. Legacy replySuggestionEnabled=false fallback when replySuggestion key is absent.
	cfgPath, err := configfile.Path()
	if err != nil {
		t.Fatal(err)
	}
	write(t, cfgPath, `{"version":1,"replySuggestionEnabled":false,"gateway":{"listen":"127.0.0.1:3430"}}`)
	w = doJSONReq(t, mux, http.MethodGet, "/api/settings/reply-suggestion", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("legacy GET = %d %s", w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Enabled || view.Mode != "auto" || view.Protocol != "anthropic" {
		t.Fatalf("legacy view = %+v, want enabled=false mode=auto", view)
	}

	// 3. PUT custom settings: masks long key (>=8 -> ••••last4), never echoes plaintext, syncs replySuggestionEnabled, preserves other keys, 0600 perms.
	secretKey := "sk-custom-secret-9f2a"
	w = doJSONReq(t, mux, http.MethodPut, "/api/settings/reply-suggestion", map[string]any{
		"enabled":  true,
		"mode":     "custom",
		"protocol": "anthropic",
		"baseURL":  "https://gateway.example.test",
		"model":    "acme-flash-v1",
		"apiKey":   secretKey,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("PUT custom = %d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), secretKey) {
		t.Fatalf("PUT response leaked plaintext key: %s", w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if !view.Enabled || view.Mode != "custom" || view.Protocol != "anthropic" || view.BaseURL != "https://gateway.example.test" || view.Model != "acme-flash-v1" || !view.HasAPIKey || view.APIKeyHint != "••••9f2a" {
		t.Fatalf("PUT custom view = %+v", view)
	}
	rawCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawCfg), "127.0.0.1:3430") || !strings.Contains(string(rawCfg), `"replySuggestionEnabled": true`) {
		t.Fatalf("config.json did not preserve other keys or sync replySuggestionEnabled:\n%s", rawCfg)
	}
	if info, err := os.Stat(cfgPath); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("config.json mode = %v, err = %v", info.Mode(), err)
	}

	// GET also never leaks plaintext key.
	w = doJSONReq(t, mux, http.MethodGet, "/api/settings/reply-suggestion", nil)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), secretKey) || !strings.Contains(w.Body.String(), "••••9f2a") {
		t.Fatalf("GET after PUT = %d %s", w.Code, w.Body)
	}

	// Short key (0 < len < 8) masks to 8 bullets with no trailing characters revealed.
	w = doJSONReq(t, mux, http.MethodPut, "/api/settings/reply-suggestion", map[string]any{
		"enabled":  true,
		"mode":     "custom",
		"protocol": "anthropic",
		"baseURL":  "https://gateway.example.test",
		"model":    "acme-flash-v1",
		"apiKey":   "short77",
	})
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "short77") {
		t.Fatalf("short key PUT = %d %s", w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if !view.HasAPIKey || view.APIKeyHint != "••••••••" {
		t.Fatalf("short key hint = %q, want ••••••••", view.APIKeyHint)
	}

	// 4. keepAPIKey on normalized equivalent origin+path preserves saved key, and concurrent rotation under configfile.Update lock never loses rotated key.
	w = doJSONReq(t, mux, http.MethodPut, "/api/settings/reply-suggestion", map[string]any{
		"enabled":  true,
		"mode":     "custom",
		"protocol": "anthropic",
		"baseURL":  "https://gateway.example.test",
		"model":    "acme-flash-v1",
		"apiKey":   "sk-before-rotate-1111",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("seed key PUT = %d %s", w.Code, w.Body)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	err = configfile.Update(func(cfg map[string]json.RawMessage) error {
		next := replySuggestionConfig{
			Enabled:  true,
			Mode:     "custom",
			Protocol: "anthropic",
			BaseURL:  "https://gateway.example.test",
			APIKey:   "sk-after-rotate-8888",
			Model:    "acme-flash-v1",
		}
		if err := writeReplySuggestionConfigToMap(cfg, next); err != nil {
			return err
		}
		reqBody, _ := json.Marshal(map[string]any{
			"enabled":    true,
			"mode":       "custom",
			"protocol":   "anthropic",
			"baseURL":    "https://GATEWAY.EXAMPLE.TEST:443/",
			"model":      "acme-mini-v1",
			"apiKey":     "",
			"keepAPIKey": true,
		})
		putReq := httptest.NewRequest(http.MethodPut, "/api/settings/reply-suggestion", strings.NewReader(string(reqBody)))
		go func() {
			rec := httptest.NewRecorder()
			s.putReplySuggestionSettings(rec, putReq)
			done <- rec
		}()
		eventually(t, "reply-suggestion PUT waiting for config lock", func() bool {
			buf := make([]byte, 1<<20)
			for {
				n := runtime.Stack(buf, true)
				if n < len(buf) {
					buf = buf[:n]
					break
				}
				buf = make([]byte, len(buf)*2)
			}
			for _, stack := range strings.Split(string(buf), "\n\n") {
				if strings.Contains(stack, "(*Server).putReplySuggestionSettings(") && strings.Contains(stack, "configfile.WithLock(") {
					return true
				}
			}
			return false
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	w = <-done
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "sk-after-rotate-8888") || strings.Contains(w.Body.String(), "sk-before-rotate-1111") {
		t.Fatalf("concurrent keepAPIKey PUT = %d %s", w.Code, w.Body)
	}
	stored, err := loadReplySuggestionConfig()
	if err != nil || stored.APIKey != "sk-after-rotate-8888" || stored.Model != "acme-mini-v1" {
		t.Fatalf("rotated key not preserved under lock: %+v err=%v", stored, err)
	}

	// 5. SSRF protection: changing host, port, scheme, path, query, or protocol with keepAPIKey=true & empty apiKey must return 400!
	for _, tc := range []struct {
		name     string
		protocol string
		baseURL  string
	}{
		{"different host", "anthropic", "https://evil.example.test"},
		{"scheme downgrade", "anthropic", "http://gateway.example.test"},
		{"different port", "anthropic", "https://gateway.example.test:8443"},
		{"different path", "anthropic", "https://gateway.example.test/evil"},
		{"different query", "anthropic", "https://gateway.example.test?tenant=evil"},
		{"different protocol", "openai", "https://gateway.example.test"},
	} {
		t.Run("ssrf_"+tc.name, func(t *testing.T) {
			w := doJSONReq(t, mux, http.MethodPut, "/api/settings/reply-suggestion", map[string]any{
				"enabled":    true,
				"mode":       "custom",
				"protocol":   tc.protocol,
				"baseURL":    tc.baseURL,
				"model":      "acme-flash-v1",
				"apiKey":     "",
				"keepAPIKey": true,
			})
			if w.Code != http.StatusBadRequest {
				t.Fatalf("PUT %s = %d %s, want 400", tc.name, w.Code, w.Body)
			}
		})
	}

	// 6. Validation errors (invalid mode, protocol, URL, custom missing fields even when enabled=false, invalid model).
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"bad mode", map[string]any{"enabled": true, "mode": "hybrid"}},
		{"bad protocol", map[string]any{"enabled": true, "mode": "auto", "protocol": "grpc"}},
		{"bad scheme", map[string]any{"enabled": true, "mode": "custom", "protocol": "anthropic", "baseURL": "ftp://gateway.example.test", "model": "acme-flash-v1", "apiKey": "sk-12345678"}},
		{"userinfo url", map[string]any{"enabled": true, "mode": "custom", "protocol": "anthropic", "baseURL": "https://user:pass@gateway.example.test", "model": "acme-flash-v1", "apiKey": "sk-12345678"}},
		{"custom disabled missing baseURL", map[string]any{"enabled": false, "mode": "custom", "protocol": "anthropic", "baseURL": "", "model": "acme-flash-v1", "apiKey": "sk-12345678"}},
		{"custom disabled missing model", map[string]any{"enabled": false, "mode": "custom", "protocol": "anthropic", "baseURL": "https://gateway.example.test", "model": "", "apiKey": "sk-12345678"}},
		{"custom disabled missing key", map[string]any{"enabled": false, "mode": "custom", "protocol": "anthropic", "baseURL": "https://gateway.example.test", "model": "acme-flash-v1", "apiKey": ""}},
		{"multiline model", map[string]any{"enabled": true, "mode": "custom", "protocol": "anthropic", "baseURL": "https://gateway.example.test", "model": "acme-flash\nv1", "apiKey": "sk-12345678"}},
		{"overlong model", map[string]any{"enabled": true, "mode": "custom", "protocol": "anthropic", "baseURL": "https://gateway.example.test", "model": strings.Repeat("a", 201), "apiKey": "sk-12345678"}},
	} {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			w := doJSONReq(t, mux, http.MethodPut, "/api/settings/reply-suggestion", tc.body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("PUT %s = %d %s, want 400", tc.name, w.Code, w.Body)
			}
		})
	}

	// 7. GET /api/config/export NEVER exports replySuggestion.apiKey in plaintext!
	// Use a transfer fixture server so all config sections run cleanly.
	e := newHandlerEnv(t, New)
	if err := configfile.Update(func(cfg map[string]json.RawMessage) error {
		return writeReplySuggestionConfigToMap(cfg, replySuggestionConfig{
			Enabled:  true,
			Mode:     "custom",
			Protocol: "anthropic",
			BaseURL:  "https://gateway.example.test",
			APIKey:   "sk-export-must-never-leak-7777",
			Model:    "acme-flash-v1",
		})
	}); err != nil {
		t.Fatal(err)
	}
	exportResp := e.do(http.MethodGet, "/api/config/export", nil, bearer, host(e.host))
	if exportResp.Code != http.StatusOK {
		t.Fatalf("GET /api/config/export = %d %s", exportResp.Code, exportResp.Body)
	}
	if strings.Contains(exportResp.Body.String(), "sk-export-must-never-leak-7777") || strings.Contains(exportResp.Body.String(), "replySuggestion") {
		t.Fatalf("GET /api/config/export leaked replySuggestion secret: %s", exportResp.Body)
	}

	// 8. clearAPIKey clears the saved secret when switching to auto mode.
	w = doJSONReq(t, mux, http.MethodPut, "/api/settings/reply-suggestion", map[string]any{
		"enabled":     true,
		"mode":        "auto",
		"protocol":    "anthropic",
		"clearAPIKey": true,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("clearAPIKey PUT = %d %s", w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.HasAPIKey || view.APIKeyHint != "" {
		t.Fatalf("after clearAPIKey view = %+v", view)
	}
}

func TestReplySuggestionSettingsModelsTestAndImportLocal(t *testing.T) {
	clearServerSuggestionEnv(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	var attackerHits atomic.Int32
	attackerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attackerHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer attackerSrv.Close()

	var (
		mu             sync.Mutex
		seenTestAuth   string
		seenTestXKey   string
		modelsStatus   = http.StatusOK
		modelsResponse = `{"data":[{"id":"flagship-pro-v1"},{"id":"acme-mini-v1"},{"id":"acme-flash-v1"}]}`
	)
	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			mu.Lock()
			st := modelsStatus
			body := modelsResponse
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(st)
			_, _ = w.Write([]byte(body))
		case "/v1/messages":
			mu.Lock()
			seenTestAuth = r.Header.Get("Authorization")
			seenTestXKey = r.Header.Get("x-api-key")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"先运行全部测试再提交"}]}`))
		case "/v1/chat/completions":
			mu.Lock()
			seenTestAuth = r.Header.Get("Authorization")
			seenTestXKey = r.Header.Get("x-api-key")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Run all tests now"}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer gwSrv.Close()

	s := &Server{replySuggestions: providers.NewPredictor(gwSrv.Client())}
	mux := http.NewServeMux()
	s.registerReplySuggestionSettings(mux)

	// 1. import-local returns 400 when nothing is configured on host.
	w := doJSONReq(t, mux, http.MethodPost, "/api/settings/reply-suggestion/import-local", map[string]any{})
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "未在当前主机找到已配置网关与密钥的本地 CLI") {
		t.Fatalf("empty import-local = %d %s", w.Code, w.Body)
	}

	// 2. import-local prioritizes active foreground Claude --settings <file> over ~/.claude/settings.json & ~/.codex/config.toml.
	home := os.Getenv("HOME")
	write(t, filepath.Join(home, ".claude", "settings.json"),
		`{"env":{"ANTHROPIC_BASE_URL":"https://other.example.test","ANTHROPIC_API_KEY":"sk-other-default-0000"}}`)
	liveSettingsFile := filepath.Join(t.TempDir(), "live-claude.json")
	write(t, liveSettingsFile,
		`{"model":"flagship-pro-v1","env":{"ANTHROPIC_BASE_URL":"`+gwSrv.URL+`","ANTHROPIC_AUTH_TOKEN":"tok-live-import-9f2a"}}`)

	liveTerm := ptyd.Info{ID: "term-live-claude", Alive: true, PID: os.Getpid(), CWD: filepath.Dir(liveSettingsFile)}
	s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
		if req.Op == "list" {
			return ptyd.Response{OK: true, Terminals: []ptyd.Info{liveTerm}}
		}
		return ptyd.Response{OK: false, Error: "unsupported op"}
	})
	origFG := chatForegroundProcesses
	chatForegroundProcesses = func(int) []providers.ForegroundProcess {
		return []providers.ForegroundProcess{{
			PID:  os.Getpid(),
			Name: "claude",
			Argv: []string{"claude", "--settings", liveSettingsFile},
			CWD:  filepath.Dir(liveSettingsFile),
		}}
	}
	t.Cleanup(func() { chatForegroundProcesses = origFG })

	w = doJSONReq(t, mux, http.MethodPost, "/api/settings/reply-suggestion/import-local", map[string]any{})
	if w.Code != http.StatusOK {
		t.Fatalf("import-local live --settings = %d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "tok-live-import-9f2a") {
		t.Fatalf("import-local leaked raw key: %s", w.Body)
	}
	var importResp struct {
		Settings    replySuggestionView `json:"settings"`
		Models      []string            `json:"models"`
		Recommended string              `json:"recommended"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &importResp); err != nil {
		t.Fatal(err)
	}
	if !importResp.Settings.Enabled || importResp.Settings.Mode != "custom" || importResp.Settings.Protocol != "anthropic" ||
		importResp.Settings.BaseURL != gwSrv.URL || importResp.Settings.Model != "acme-flash-v1" ||
		!importResp.Settings.HasAPIKey || importResp.Settings.APIKeyHint != "••••9f2a" ||
		importResp.Recommended != "acme-flash-v1" || len(importResp.Models) != 3 || importResp.Models[0] != "acme-flash-v1" {
		t.Fatalf("import-local resp = %+v", importResp)
	}

	// 3. POST /models using keepAPIKey=true (same origin, with full frontend draftPayload shape) succeeds!
	w = doJSONReq(t, mux, http.MethodPost, "/api/settings/reply-suggestion/models", map[string]any{
		"enabled":    true,
		"mode":       "custom",
		"protocol":   "anthropic",
		"baseURL":    gwSrv.URL + "/",
		"model":      "acme-flash-v1",
		"apiKey":     "",
		"keepAPIKey": true,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("POST /models keepAPIKey = %d %s", w.Code, w.Body)
	}
	var modelsResp struct {
		Models      []string `json:"models"`
		Recommended string   `json:"recommended"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &modelsResp); err != nil {
		t.Fatal(err)
	}
	if modelsResp.Recommended != "acme-flash-v1" || len(modelsResp.Models) != 3 || modelsResp.Models[0] != "acme-flash-v1" || modelsResp.Models[1] != "acme-mini-v1" || modelsResp.Models[2] != "flagship-pro-v1" {
		t.Fatalf("POST /models = %+v", modelsResp)
	}

	// 4. POST /models with keepAPIKey=true and attacker baseURL returns 400 and NEVER contacts attacker!
	w = doJSONReq(t, mux, http.MethodPost, "/api/settings/reply-suggestion/models", map[string]any{
		"protocol":   "anthropic",
		"baseURL":    attackerSrv.URL,
		"apiKey":     "",
		"keepAPIKey": true,
	})
	if w.Code != http.StatusBadRequest || attackerHits.Load() != 0 {
		t.Fatalf("POST /models SSRF = %d (attackerHits=%d) %s", w.Code, attackerHits.Load(), w.Body)
	}

	// 5. POST /test using keepAPIKey=true on same origin sends BOTH x-api-key and Authorization: Bearer for Anthropic!
	w = doJSONReq(t, mux, http.MethodPost, "/api/settings/reply-suggestion/test", map[string]any{
		"enabled":    true,
		"mode":       "custom",
		"protocol":   "anthropic",
		"baseURL":    gwSrv.URL,
		"model":      "acme-flash-v1",
		"apiKey":     "",
		"keepAPIKey": true,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("POST /test anthropic = %d %s", w.Code, w.Body)
	}
	var testResp struct {
		OK         bool   `json:"ok"`
		LatencyMs  int64  `json:"latencyMs"`
		Model      string `json:"model"`
		Suggestion string `json:"suggestion"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &testResp); err != nil {
		t.Fatal(err)
	}
	if !testResp.OK || testResp.Model != "acme-flash-v1" || testResp.Suggestion != "先运行全部测试再提交" || testResp.LatencyMs < 0 {
		t.Fatalf("POST /test anthropic resp = %+v", testResp)
	}
	mu.Lock()
	if seenTestXKey != "tok-live-import-9f2a" || seenTestAuth != "Bearer tok-live-import-9f2a" {
		t.Fatalf("anthropic test auth headers = (x-api-key=%q, auth=%q)", seenTestXKey, seenTestAuth)
	}
	mu.Unlock()

	// 6. POST /test with keepAPIKey=true and attacker baseURL returns 400 and NEVER contacts attacker!
	w = doJSONReq(t, mux, http.MethodPost, "/api/settings/reply-suggestion/test", map[string]any{
		"protocol":   "anthropic",
		"baseURL":    attackerSrv.URL,
		"model":      "acme-flash-v1",
		"apiKey":     "",
		"keepAPIKey": true,
	})
	if w.Code != http.StatusBadRequest || attackerHits.Load() != 0 {
		t.Fatalf("POST /test SSRF = %d (attackerHits=%d) %s", w.Code, attackerHits.Load(), w.Body)
	}

	// 7. POST /test with explicit OpenAI key works too.
	w = doJSONReq(t, mux, http.MethodPost, "/api/settings/reply-suggestion/test", map[string]any{
		"protocol": "openai",
		"baseURL":  gwSrv.URL,
		"model":    "acme-mini-v1",
		"apiKey":   "sk-oai-direct-1234",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("POST /test openai = %d %s", w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &testResp); err != nil {
		t.Fatal(err)
	}
	if !testResp.OK || testResp.Suggestion != "Run all tests now" {
		t.Fatalf("POST /test openai resp = %+v", testResp)
	}
	mu.Lock()
	if seenTestAuth != "Bearer sk-oai-direct-1234" || seenTestXKey != "" {
		t.Fatalf("openai test auth headers = (x-api-key=%q, auth=%q)", seenTestXKey, seenTestAuth)
	}
	mu.Unlock()

	// 8. import-local best-effort /models fallback: when /models fails (404), falls back to ep.Model cleanly; also works for Codex fallback when no Claude exists.
	mu.Lock()
	modelsStatus = http.StatusNotFound
	mu.Unlock()
	_ = os.Remove(filepath.Join(home, ".claude", "settings.json"))
	s.PTY = nil
	write(t, filepath.Join(home, ".codex", "config.toml"),
		"model = \"flagship-pro-v1\"\nmodel_provider = \"gw\"\n\n[model_providers.gw]\nbase_url = \""+gwSrv.URL+"/v1\"\nenv_key = \"CODEX_IMPORT_KEY\"\n")
	t.Setenv("CODEX_IMPORT_KEY", "sk-codex-import-4321")

	w = doJSONReq(t, mux, http.MethodPost, "/api/settings/reply-suggestion/import-local", map[string]any{})
	if w.Code != http.StatusOK {
		t.Fatalf("import-local codex fallback = %d %s", w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &importResp); err != nil {
		t.Fatal(err)
	}
	if importResp.Settings.Protocol != "openai" || importResp.Settings.BaseURL != gwSrv.URL || importResp.Settings.Model != "flagship-pro-v1" || importResp.Settings.APIKeyHint != "••••4321" || importResp.Recommended != "flagship-pro-v1" || len(importResp.Models) != 0 {
		t.Fatalf("import-local codex resp = %+v", importResp)
	}

	// 9. POST /models surfaces 502 when upstream /models returns 404.
	w = doJSONReq(t, mux, http.MethodPost, "/api/settings/reply-suggestion/models", map[string]any{
		"protocol":   "openai",
		"baseURL":    gwSrv.URL,
		"keepAPIKey": true,
	})
	if w.Code != http.StatusBadGateway {
		t.Fatalf("POST /models upstream 404 = %d %s, want 502", w.Code, w.Body)
	}

	// 10. keepAPIKey endpoint-binding rejects escaped-query collisions, dot segments, and raw '#' URLs.
	uuidKey := "550e8400-e29b-41d4-a716-446655440000"
	var leakedHits atomic.Int32
	leakSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakedHits.Add(1)
		switch r.URL.Path {
		case "/api/v1/models":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"unauthorized: ` + uuidKey + `"}}`))
		case "/api/v1/messages":
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("echo") == "1" {
				_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"Use ` + uuidKey + ` here"}]}`))
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"unauthorized: ` + uuidKey + `"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer leakSrv.Close()

	s.replySuggestions = providers.NewPredictor(leakSrv.Client())
	w = doJSONReq(t, mux, http.MethodPut, "/api/settings/reply-suggestion", map[string]any{
		"enabled":  true,
		"mode":     "custom",
		"protocol": "anthropic",
		"baseURL":  leakSrv.URL + "/api?tenant=good",
		"model":    "acme-flash-v1",
		"apiKey":   uuidKey,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("PUT saved query URL = %d %s", w.Code, w.Body)
	}

	for _, badURL := range []string{
		leakSrv.URL + "/api%3Ftenant=good",
		leakSrv.URL + "/api/.?tenant=good",
		leakSrv.URL + "/api?tenant=good#",
	} {
		w = doJSONReq(t, mux, http.MethodPost, "/api/settings/reply-suggestion/test", map[string]any{
			"protocol":   "anthropic",
			"baseURL":    badURL,
			"model":      "acme-flash-v1",
			"keepAPIKey": true,
		})
		if w.Code != http.StatusBadRequest {
			t.Fatalf("POST /test keepAPIKey(%q) = %d %s, want 400", badURL, w.Code, w.Body)
		}
	}
	if leakedHits.Load() != 0 {
		t.Fatalf("rejected keepAPIKey bypasses must never hit upstream, got %d hits", leakedHits.Load())
	}

	// 11. Upstream 401 echoing UUID API key must be redacted in HTTP 502 responses for /models and /test.
	w = doJSONReq(t, mux, http.MethodPost, "/api/settings/reply-suggestion/models", map[string]any{
		"protocol":   "anthropic",
		"baseURL":    leakSrv.URL + "/api?tenant=good",
		"keepAPIKey": true,
	})
	if w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), uuidKey) || !strings.Contains(w.Body.String(), "[REDACTED]") {
		t.Fatalf("POST /models 502 leaked UUID key: code=%d body=%s", w.Code, w.Body)
	}
	w = doJSONReq(t, mux, http.MethodPost, "/api/settings/reply-suggestion/test", map[string]any{
		"protocol":   "anthropic",
		"baseURL":    leakSrv.URL + "/api?tenant=good",
		"model":      "acme-flash-v1",
		"keepAPIKey": true,
	})
	if w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), uuidKey) || !strings.Contains(w.Body.String(), "[REDACTED]") {
		t.Fatalf("POST /test 502 leaked UUID key: code=%d body=%s", w.Code, w.Body)
	}

	// 12. Upstream 200 echoing UUID API key in suggestion output must be stripped from /test response.
	w = doJSONReq(t, mux, http.MethodPut, "/api/settings/reply-suggestion", map[string]any{
		"enabled":  true,
		"mode":     "custom",
		"protocol": "anthropic",
		"baseURL":  leakSrv.URL + "/api?echo=1",
		"model":    "acme-flash-v1",
		"apiKey":   uuidKey,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("PUT echo URL = %d %s", w.Code, w.Body)
	}
	w = doJSONReq(t, mux, http.MethodPost, "/api/settings/reply-suggestion/test", map[string]any{
		"protocol":   "anthropic",
		"baseURL":    leakSrv.URL + "/api?echo=1",
		"model":      "acme-flash-v1",
		"keepAPIKey": true,
	})
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), uuidKey) {
		t.Fatalf("POST /test 200 leaked UUID key: code=%d body=%s", w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &testResp); err != nil {
		t.Fatal(err)
	}
	if testResp.Suggestion != "" {
		t.Fatalf("POST /test 200 echoing key suggestion = %q, want empty", testResp.Suggestion)
	}
}

func TestReplySuggestionCustomGlobalRoutesAllSessionsAndInvalidatesCache(t *testing.T) {
	if isolate(t) {
		return
	}
	clearServerSuggestionEnv(t)

	var (
		localClaudeHits atomic.Int32
		localCodexHits  atomic.Int32
		customHits      atomic.Int32
		mu              sync.Mutex
		seenModels      []string
	)
	localClaudeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		localClaudeHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer localClaudeSrv.Close()

	localCodexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		localCodexHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer localCodexSrv.Close()

	customSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		customHits.Add(1)
		var payload struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		seenModels = append(seenModels, payload.Model)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if payload.Model == "acme-mini-v1" {
			_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"切到 mini 后的新建议"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"统一快模型生成的建议"}]}`))
	}))
	defer customSrv.Close()

	// Set up both a managed Claude session AND a managed Codex session with their own separate local gateways.
	s, mClaude, termClaude := managedInputFixture(t)
	s.loadEvery.Store(int64(time.Nanosecond))
	s.replySuggestions = providers.NewPredictor(customSrv.Client())

	write(t, filepath.Join(mClaude.NativeHome, "settings.json"),
		`{"env":{"ANTHROPIC_BASE_URL":"`+localClaudeSrv.URL+`","ANTHROPIC_API_KEY":"sk-local-claude-1111"}}`)
	claudeTranscript := filepath.Join(mClaude.NativeHome, "projects", providers.ClaudeProjectPath(mClaude.CWD), mClaude.RootSessionID+".jsonl")
	write(t, claudeTranscript,
		`{"type":"user","timestamp":"2026-12-20T12:00:01Z","uuid":"u1","message":{"role":"user","content":"fix bug"}}`+"\n"+
			`{"type":"assistant","timestamp":"2026-12-20T12:00:05Z","uuid":"a1","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Fixed. Run tests now?"}]}}`+"\n")
	notificationHook(t, mClaude, "SessionStart", map[string]any{"source": "startup", "transcript_path": claudeTranscript})
	notificationHook(t, mClaude, "Stop", nil)

	codexHome := filepath.Join(t.TempDir(), ".codex")
	codexID := "01a191b3-fd10-7ea1-8ee9-e6ed61760055"
	codexRollout := filepath.Join(codexHome, "sessions", "2026", "12", "20", "rollout-"+codexID+".jsonl")
	write(t, codexRollout,
		`{"type":"session_meta","timestamp":"2026-12-20T12:00:00Z","payload":{"id":"`+codexID+`","cwd":"`+codexHome+`"}}`+"\n"+
			`{"type":"response_item","timestamp":"2026-12-20T12:00:01Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"fix tests"}]}}`+"\n"+
			`{"type":"response_item","timestamp":"2026-12-20T12:00:02Z","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Tests fixed. Push branch?"}]}}`+"\n"+
			`{"type":"event_msg","timestamp":"2026-12-20T12:00:03Z","payload":{"type":"task_complete"}}`+"\n")
	write(t, filepath.Join(codexHome, "config.toml"),
		"model = \"gpt-5-mini\"\nmodel_provider = \"gw\"\n\n[model_providers.gw]\nbase_url = \""+localCodexSrv.URL+"/v1\"\nenv_key = \"CODEX_LOCAL_KEY\"\n")
	t.Setenv("CODEX_LOCAL_KEY", "sk-local-codex-2222")

	mCodex := model.Manifest{
		ID:            store.NewID(),
		LaunchID:      store.NewID(),
		CWD:           codexHome,
		NativeHome:    codexHome,
		Transcript:    codexRollout,
		WorkspaceID:   "ws",
		RootSessionID: codexID,
		Profile:       model.Profile{Engine: "codex"},
	}
	if err := store.Create(mCodex); err != nil {
		t.Fatal(err)
	}
	metaCodex, _ := json.Marshal(agentMeta{Run: mCodex.ID, Launch: mCodex.LaunchID, Engine: "codex"})
	termCodex := ptyd.Info{ID: "term-codex-global", WS: mCodex.WorkspaceID, Alive: true, PID: 2002, Cols: 80, Rows: 10, OutputAt: time.Now().UTC(), Agent: metaCodex}

	claudeNoDim := renderClaudeSuggestionScreen(t, "❯ ")
	claudeNoDim.DimRows = nil
	codexNoDim := ptyd.RenderScreen([]byte(strings.Join([]string{"• Tests fixed.", "› ", "", "  ? for shortcuts"}, "\r\n")), 80, 10)
	codexNoDim.DimRows = nil

	termClaude.PID = 2001
	termClaude.Cols = 80
	termClaude.Rows = 12
	termClaude.OutputAt = time.Now().UTC()

	s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
		switch req.Op {
		case "get":
			if req.ID == termClaude.ID {
				return ptyd.Response{OK: true, Terminal: &termClaude}
			}
			return ptyd.Response{OK: true, Terminal: &termCodex}
		case "screen":
			if req.ID == termClaude.ID {
				return ptyd.Response{OK: true, Screen: &claudeNoDim}
			}
			return ptyd.Response{OK: true, Screen: &codexNoDim}
		default:
			return ptyd.Response{OK: false, Error: "unsupported op"}
		}
	})

	mux := http.NewServeMux()
	s.registerTerminalRoutes(mux)
	s.registerReplySuggestionSettings(mux)

	// 1. Configure custom global fast model via PUT.
	w := doJSONReq(t, mux, http.MethodPut, "/api/settings/reply-suggestion", map[string]any{
		"enabled":  true,
		"mode":     "custom",
		"protocol": "anthropic",
		"baseURL":  customSrv.URL,
		"model":    "acme-flash-v1",
		"apiKey":   "sk-global-fast-9999",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("PUT global custom = %d %s", w.Code, w.Body)
	}

	// 2. BOTH Claude and Codex sessions route through customSrv, NEVER their local gateways.
	code, resp := getSuggestionFull(t, mux, termClaude.ID)
	if code != http.StatusOK || resp.Suggestion != "统一快模型生成的建议" || resp.Engine != "claude" || resp.Source != "model" {
		t.Fatalf("claude global suggestion = (%d, %+v)", code, resp)
	}
	code, resp = getSuggestionFull(t, mux, termCodex.ID)
	if code != http.StatusOK || resp.Suggestion != "统一快模型生成的建议" || resp.Engine != "codex" || resp.Source != "model" {
		t.Fatalf("codex global suggestion = (%d, %+v)", code, resp)
	}
	if localClaudeHits.Load() != 0 || localCodexHits.Load() != 0 || customHits.Load() != 2 {
		t.Fatalf("hits = (localClaude=%d, localCodex=%d, custom=%d), want (0, 0, 2)", localClaudeHits.Load(), localCodexHits.Load(), customHits.Load())
	}

	// 3. Switching custom model via PUT invalidates cache immediately so next GET uses acme-mini-v1!
	w = doJSONReq(t, mux, http.MethodPut, "/api/settings/reply-suggestion", map[string]any{
		"enabled":    true,
		"mode":       "custom",
		"protocol":   "anthropic",
		"baseURL":    customSrv.URL,
		"model":      "acme-mini-v1",
		"keepAPIKey": true,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("PUT switch model = %d %s", w.Code, w.Body)
	}
	code, resp = getSuggestionFull(t, mux, termClaude.ID)
	if code != http.StatusOK || resp.Suggestion != "切到 mini 后的新建议" || resp.Source != "model" {
		t.Fatalf("after model switch = (%d, %+v)", code, resp)
	}
	mu.Lock()
	gotModels := append([]string(nil), seenModels...)
	mu.Unlock()
	if len(gotModels) != 3 || gotModels[0] != "acme-flash-v1" || gotModels[1] != "acme-flash-v1" || gotModels[2] != "acme-mini-v1" {
		t.Fatalf("seenModels = %v, want [acme-flash-v1 acme-flash-v1 acme-mini-v1]", gotModels)
	}

	// 4. Disabling via PUT suppresses Tier 2 on all sessions immediately.
	w = doJSONReq(t, mux, http.MethodPut, "/api/settings/reply-suggestion", map[string]any{
		"enabled":    false,
		"mode":       "custom",
		"protocol":   "anthropic",
		"baseURL":    customSrv.URL,
		"model":      "acme-mini-v1",
		"keepAPIKey": true,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("PUT disable = %d %s", w.Code, w.Body)
	}
	code, resp = getSuggestionFull(t, mux, termCodex.ID)
	if code != http.StatusOK || resp.Suggestion != "" {
		t.Fatalf("disabled suggestion = (%d, %+v), want empty", code, resp)
	}
}

func TestReplySuggestionSettingsRejectedForAgentCLI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	e.s.Handler()

	cases := []struct {
		method string
		path   string
		body   json.RawMessage
	}{
		{http.MethodGet, "/api/settings/reply-suggestion", nil},
		{http.MethodPut, "/api/settings/reply-suggestion", json.RawMessage(`{"enabled":true,"mode":"auto"}`)},
		{http.MethodPost, "/api/settings/reply-suggestion/import-local", json.RawMessage(`{}`)},
		{http.MethodPost, "/api/settings/reply-suggestion/models", json.RawMessage(`{"protocol":"anthropic","baseURL":"https://gateway.example.test","apiKey":"sk-12345678"}`)},
		{http.MethodPost, "/api/settings/reply-suggestion/test", json.RawMessage(`{"protocol":"anthropic","baseURL":"https://gateway.example.test","model":"acme-flash-v1","apiKey":"sk-12345678"}`)},
	}
	for _, tc := range cases {
		pattern := tc.method + " " + tc.path
		if _, ok := argocli.LookupRoute(pattern); ok {
			t.Fatalf("UI-only route %s must NOT be in argocli.JSONRoutes", pattern)
		}
		_, err := e.s.cliRequest(context.Background(), e.s.apiMux, argocli.Request{
			Method: tc.method,
			Path:   tc.path,
			Body:   tc.body,
		}, cliCaller{Run: "agent-probe", Workspace: "ws1", Agent: true})
		if err == nil {
			t.Fatalf("cliRequest(%s) succeeded for Agent caller, want rejection", pattern)
		}
	}
}

func TestTerminalSuggestionOlderPtydHintsNewerCodexFooterAndUserVoice(t *testing.T) {
	if isolate(t) {
		return
	}
	clearServerSuggestionEnv(t)

	var (
		upstreamCalls atomic.Int32
		replyMu       sync.Mutex
		replyText     = "好的，我们按方案 A 推进"
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		upstreamCalls.Add(1)
		replyMu.Lock()
		rt := replyText
		replyMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/messages":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"content": []map[string]any{{"type": "text", "text": rt}},
			})
		case "/v1/chat/completions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": rt}}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	s, mClaude, termClaude := managedInputFixture(t)
	s.loadEvery.Store(int64(time.Nanosecond))
	s.replySuggestions = providers.NewPredictor(srv.Client())

	write(t, filepath.Join(mClaude.NativeHome, "settings.json"),
		`{"env":{"ANTHROPIC_BASE_URL":"`+srv.URL+`","ANTHROPIC_AUTH_TOKEN":"tok-claude-s47-123456","ANTHROPIC_SMALL_FAST_MODEL":"haiku-s47"}}`)
	claudeTranscript := filepath.Join(mClaude.NativeHome, "projects", providers.ClaudeProjectPath(mClaude.CWD), mClaude.RootSessionID+".jsonl")
	write(t, claudeTranscript,
		`{"type":"user","timestamp":"2026-12-20T12:00:01Z","uuid":"u1","message":{"role":"user","content":"比较方案 A 和 B"}}`+"\n"+
			`{"type":"assistant","timestamp":"2026-12-20T12:00:05Z","uuid":"a1","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"建议选方案 A，改动最小且向后兼容，要按方案 A 推进吗？"}]}}`+"\n")
	notificationHook(t, mClaude, "SessionStart", map[string]any{"source": "startup", "transcript_path": claudeTranscript})
	notificationHook(t, mClaude, "Stop", nil)

	codexHome := filepath.Join(t.TempDir(), ".codex")
	codexID := "01a191b3-fd10-7ea1-8ee9-e6ed61760066"
	codexRollout := filepath.Join(codexHome, "sessions", "2026", "12", "20", "rollout-"+codexID+".jsonl")
	write(t, codexRollout,
		`{"type":"session_meta","timestamp":"2026-12-20T12:00:00Z","payload":{"id":"`+codexID+`","cwd":"`+codexHome+`"}}`+"\n"+
			`{"type":"response_item","timestamp":"2026-12-20T12:00:01Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"fix parser"}]}}`+"\n"+
			`{"type":"response_item","timestamp":"2026-12-20T12:00:02Z","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Parser fixed. Want to inspect logs or run tests?"}]}}`+"\n"+
			`{"type":"event_msg","timestamp":"2026-12-20T12:00:03Z","payload":{"type":"task_complete"}}`+"\n")
	write(t, filepath.Join(codexHome, "config.toml"),
		"model = \"gpt-5-mini\"\nmodel_provider = \"gw\"\n\n[model_providers.gw]\nbase_url = \""+srv.URL+"/v1\"\nenv_key = \"CODEX_S47_KEY\"\n")
	t.Setenv("CODEX_S47_KEY", "sk-codex-s47-123456")

	mCodex := model.Manifest{
		ID:            store.NewID(),
		LaunchID:      store.NewID(),
		CWD:           codexHome,
		NativeHome:    codexHome,
		Transcript:    codexRollout,
		WorkspaceID:   "ws",
		RootSessionID: codexID,
		Profile:       model.Profile{Engine: "codex"},
	}
	if err := store.Create(mCodex); err != nil {
		t.Fatal(err)
	}
	metaCodex, _ := json.Marshal(agentMeta{Run: mCodex.ID, Launch: mCodex.LaunchID, Engine: "codex"})

	var mu sync.Mutex
	curClaudeTerm := termClaude
	curClaudeTerm.PID = 3001
	curClaudeTerm.Cols = 80
	curClaudeTerm.Rows = 12
	curClaudeTerm.OutputAt = time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	curCodexTerm := ptyd.Info{
		ID: "term-codex-s47", WS: mCodex.WorkspaceID, Alive: true, PID: 3002,
		Cols: 80, Rows: 10, OutputAt: time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC), Agent: metaCodex,
	}

	rule := strings.Repeat("─", 60)
	curClaudeScreen := ptyd.Screen{
		Cols: 80, Rows: 12,
		Lines:   []string{"● Done.", rule, "❯ new task? /clear to save 831.3k tokens", rule, "  ? for shortcuts"},
		CursorX: 0, CursorY: 4,
	}
	curCodexScreen := ptyd.Screen{
		Cols: 80, Rows: 10,
		Lines:   []string{"• Parser fixed.", "› ", "", "  GPT-6.2-Sol max · 475K window · Context 51% used · 718K used · Standard ·"},
		CursorX: 2, CursorY: 1,
	}

	s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
		mu.Lock()
		cInfo, cSc := curClaudeTerm, curClaudeScreen
		xInfo, xSc := curCodexTerm, curCodexScreen
		mu.Unlock()
		switch req.Op {
		case "get":
			if req.ID == cInfo.ID {
				return ptyd.Response{OK: true, Terminal: &cInfo}
			}
			return ptyd.Response{OK: true, Terminal: &xInfo}
		case "screen":
			if req.ID == cInfo.ID {
				return ptyd.Response{OK: true, Screen: &cSc}
			}
			return ptyd.Response{OK: true, Screen: &xSc}
		default:
			return ptyd.Response{OK: false, Error: "unsupported op"}
		}
	})
	setClaudeScreen := func(sc ptyd.Screen) {
		mu.Lock()
		curClaudeScreen = sc
		curClaudeTerm.OutputAt = curClaudeTerm.OutputAt.Add(time.Second)
		mu.Unlock()
	}
	setCodexScreen := func(sc ptyd.Screen) {
		mu.Lock()
		curCodexScreen = sc
		curCodexTerm.OutputAt = curCodexTerm.OutputAt.Add(time.Second)
		mu.Unlock()
	}

	mux := http.NewServeMux()
	s.registerTerminalRoutes(mux)

	// 1. Claude with DimRows == nil and "/clear to save 831.3k tokens" context hint falls through to Tier 2,
	//    and user-voice "好的，我们按方案 A 推进" is accepted (not falsely rejected as assistant voice).
	code, resp := getSuggestionFull(t, mux, termClaude.ID)
	if code != http.StatusOK || resp.Suggestion != "好的，我们按方案 A 推进" || resp.Engine != "claude" || resp.Source != "model" {
		t.Fatalf("claude clear-tokens hint = (%d, %+v), want model user-voice suggestion", code, resp)
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1", upstreamCalls.Load())
	}

	// 2. Claude with DimRows == nil and trailing "tab to accept · ↵ send" surfaces Tier 1 native suggestion (0 extra upstream calls).
	setClaudeScreen(ptyd.Screen{
		Cols: 80, Rows: 12,
		Lines:   []string{"● Done.", rule, "❯ 推送并合并 PR            tab to accept · ↵ send", rule, "  status"},
		CursorX: 0, CursorY: 4,
	})
	code, resp = getSuggestionFull(t, mux, termClaude.ID)
	if code != http.StatusOK || resp.Suggestion != "推送并合并 PR" || resp.Engine != "claude" || resp.Source != "native" {
		t.Fatalf("claude accept-hint without dim = (%d, %+v), want native suggestion", code, resp)
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("native accept-hint should not hit upstream, got %d calls", upstreamCalls.Load())
	}

	// 3. Claude with DimRows == nil, dim ghost text (no tab hint), and cursor parked right after "❯ " (x=2, y=prompt) succeeds via Tier 2.
	setClaudeScreen(ptyd.Screen{
		Cols: 80, Rows: 12,
		Lines:   []string{"● Done.", rule, "❯ Run unit tests", rule, "  status"},
		CursorX: 2, CursorY: 2,
	})
	code, resp = getSuggestionFull(t, mux, termClaude.ID)
	if code != http.StatusOK || resp.Suggestion != "好的，我们按方案 A 推进" || resp.Engine != "claude" || resp.Source != "model" {
		t.Fatalf("claude cursor-at-prompt without dim = (%d, %+v), want model suggestion", code, resp)
	}

	// 4. Claude real user draft with cursor past promptCol+2 (x=12) MUST still return "".
	setClaudeScreen(ptyd.Screen{
		Cols: 80, Rows: 12,
		Lines:   []string{"● Done.", rule, "❯ my real draft", rule, "  status"},
		CursorX: 12, CursorY: 2,
	})
	code, resp = getSuggestionFull(t, mux, termClaude.ID)
	if code != http.StatusOK || resp.Suggestion != "" {
		t.Fatalf("claude real draft = (%d, %+v), want empty", code, resp)
	}

	// 5. Newer ptyd (DimRows non-empty elsewhere, prompt row NOT dim) must NOT treat non-dim prompt as idle even at x=2.
	setClaudeScreen(ptyd.Screen{
		Cols: 80, Rows: 12,
		Lines:   []string{"● Done.", rule, "❯ my real draft", rule, "  status"},
		CursorX: 2, CursorY: 2,
		DimRows: []int{4},
	})
	code, resp = getSuggestionFull(t, mux, termClaude.ID)
	if code != http.StatusOK || resp.Suggestion != "" {
		t.Fatalf("claude non-dim prompt with DimRows populated = (%d, %+v), want empty", code, resp)
	}

	// 6. Codex with newer status-bar footer ("GPT-6.2-Sol max · 475K window · Context 51% used ...") and DimRows == nil succeeds via Tier 2.
	replyMu.Lock()
	replyText = "好的，我想先看下日志"
	replyMu.Unlock()
	code, resp = getSuggestionFull(t, mux, curCodexTerm.ID)
	if code != http.StatusOK || resp.Suggestion != "好的，我想先看下日志" || resp.Engine != "codex" || resp.Source != "model" {
		t.Fatalf("codex newer footer empty box = (%d, %+v), want model user-voice suggestion", code, resp)
	}

	// 7. Codex with newer footer, ghost text, DimRows == nil, and cursor at promptCol+2 succeeds via Tier 2.
	setCodexScreen(ptyd.Screen{
		Cols: 80, Rows: 10,
		Lines:   []string{"• Parser fixed.", "› Inspect server logs", "", "  GPT-6.2-Sol max · 475K window · Context 51% used · 718K used · Standard ·"},
		CursorX: 2, CursorY: 1,
	})
	code, resp = getSuggestionFull(t, mux, curCodexTerm.ID)
	if code != http.StatusOK || resp.Suggestion != "好的，我想先看下日志" || resp.Engine != "codex" || resp.Source != "model" {
		t.Fatalf("codex newer footer ghost text cursor at start = (%d, %+v), want model suggestion", code, resp)
	}

	// 8. Codex real user draft with cursor past promptCol+2 returns "".
	setCodexScreen(ptyd.Screen{
		Cols: 80, Rows: 10,
		Lines:   []string{"• Parser fixed.", "› my real draft", "", "  GPT-6.2-Sol max · 475K window · Context 51% used · 718K used · Standard ·"},
		CursorX: 15, CursorY: 1,
	})
	code, resp = getSuggestionFull(t, mux, curCodexTerm.ID)
	if code != http.StatusOK || resp.Suggestion != "" {
		t.Fatalf("codex real draft = (%d, %+v), want empty", code, resp)
	}

	// 9. Older ptyd (DimRows == nil) with Claude Code Ink parked cursor on status line
	//    (cursorY > end) or origin (0, 0) on a 1–2 row box falls through to Tier 2.
	setClaudeScreen(ptyd.Screen{
		Cols: 80, Rows: 12,
		Lines:   []string{"● Done.", rule, "❯ Run unit tests", rule, "  status"},
		CursorX: 0, CursorY: 4,
	})
	code, resp = getSuggestionFull(t, mux, termClaude.ID)
	if code != http.StatusOK || resp.Suggestion != "好的，我们按方案 A 推进" || resp.Source != "model" {
		t.Fatalf("claude ink parked footer 1-row = (%d, %+v), want model suggestion", code, resp)
	}
	setClaudeScreen(ptyd.Screen{
		Cols: 80, Rows: 12,
		Lines:   []string{"● Done.", rule, "❯ Run unit tests in", "  internal/server", rule, "  status"},
		CursorX: 0, CursorY: 0,
	})
	code, resp = getSuggestionFull(t, mux, termClaude.ID)
	if code != http.StatusOK || resp.Suggestion != "好的，我们按方案 A 推进" || resp.Source != "model" {
		t.Fatalf("claude ink parked origin 2-row = (%d, %+v), want model suggestion", code, resp)
	}

	// 10. 3-row multi-line terminal draft with Ink parked cursor blocks non-chat surface,
	//     while ?surface=chat bypasses !empty and returns Tier 2 without scraping Tier 1.
	setClaudeScreen(ptyd.Screen{
		Cols: 80, Rows: 12,
		Lines:   []string{"● Done.", rule, "❯ line 1", "  line 2", "  line 3", rule, "  status"},
		CursorX: 0, CursorY: 6,
	})
	code, resp = getSuggestionFull(t, mux, termClaude.ID)
	if code != http.StatusOK || resp.Suggestion != "" {
		t.Fatalf("claude 3-row draft on terminal surface = (%d, %+v), want empty", code, resp)
	}
	code, resp = getSuggestionFullWithQuery(t, mux, termClaude.ID, "surface=chat")
	if code != http.StatusOK || resp.Suggestion != "好的，我们按方案 A 推进" || resp.Source != "model" {
		t.Fatalf("claude 3-row draft on surface=chat = (%d, %+v), want model suggestion", code, resp)
	}

	// 11. Newer ptyd non-dim terminal draft (even containing "tab to accept") blocks terminal surface,
	//     and on ?surface=chat must NEVER be scraped as Tier 1 native suggestion (must use Tier 2).
	setClaudeScreen(ptyd.Screen{
		Cols: 80, Rows: 12,
		Lines:   []string{"● Done.", rule, "❯ my real terminal draft      tab to accept", rule, "  status"},
		CursorX: 0, CursorY: 4,
		DimRows: []int{4},
	})
	code, resp = getSuggestionFull(t, mux, termClaude.ID)
	if code != http.StatusOK || resp.Suggestion != "" {
		t.Fatalf("newer ptyd non-dim draft on terminal surface = (%d, %+v), want empty", code, resp)
	}
	code, resp = getSuggestionFullWithQuery(t, mux, termClaude.ID, "surface=chat")
	if code != http.StatusOK || resp.Suggestion != "好的，我们按方案 A 推进" || resp.Source != "model" {
		t.Fatalf("newer ptyd non-dim draft on surface=chat = (%d, %+v), want model suggestion (never scraped as native)", code, resp)
	}

	// 12. Dialog open and ComposerBusy MUST still return "" even on ?surface=chat.
	setClaudeScreen(ptyd.Screen{
		Cols: 80, Rows: 12,
		Lines:   []string{"✻ Thinking… (esc to interrupt)", rule, "❯ ", rule, "  status"},
		CursorX: 0, CursorY: 4,
	})
	code, resp = getSuggestionFullWithQuery(t, mux, termClaude.ID, "surface=chat")
	if code != http.StatusOK || resp.Suggestion != "" {
		t.Fatalf("busy screen on surface=chat = (%d, %+v), want empty", code, resp)
	}
	setClaudeScreen(ptyd.Screen{
		Cols: 80, Rows: 12,
		Lines:   []string{" Do you want to proceed?", " ❯ 1. Yes", "   2. No", " Esc to cancel"},
		CursorX: 0, CursorY: 3,
	})
	code, resp = getSuggestionFullWithQuery(t, mux, termClaude.ID, "surface=chat")
	if code != http.StatusOK || resp.Suggestion != "" {
		t.Fatalf("dialog screen on surface=chat = (%d, %+v), want empty", code, resp)
	}
}

