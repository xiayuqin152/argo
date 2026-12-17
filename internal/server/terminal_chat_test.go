package server

import (
	"context"
	"encoding/json"
	"net/http"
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

func TestTerminalChatManagedBindingAndGuard(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	term, m := notificationAgent(t, e, ws, root)
	path := providers.ClaudeTranscriptPath(providers.NativeHome(m), root, m.RootSessionID)
	write(t, path, `{"type":"user","uuid":"u","message":{"content":"native user"}}`+"\n"+`{"type":"assistant","uuid":"a","message":{"content":[{"type":"thinking","thinking":"check"},{"type":"text","text":"## native answer"}]}}`+"\n")
	var page struct {
		Identity terminalAgentIdentity
		Items    []providers.ChatItem
		End      int64
	}
	e.api("GET", "/api/terminals/"+term.ID+"/chat", nil, &page)
	if !page.Identity.Valid() || page.Identity.Session != m.RootSessionID || len(page.Items) != 3 {
		t.Fatalf("bound page: %+v", page)
	}
	if strings.Contains(e.do("GET", "/api/terminals/"+term.ID+"/chat", nil, bearer).Body.String(), e.home) {
		t.Fatal("native path leaked")
	}
	old := page.Identity
	old.Session = "old-session"
	w := e.do("POST", "/api/agents/"+m.ID+"/queue", map[string]any{"text": "must not send", "target": old, "source": "chat", "submit": true}, bearer)
	if w.Code != http.StatusConflict {
		t.Fatalf("stale queue accepted: %d %s", w.Code, w.Body)
	}
	assertNotSent(t, w, true)
	w = e.do("POST", "/api/terminals/"+term.ID+"/input", map[string]any{"data": "must not send", "target": old, "submit": true, "guard": true}, bearer)
	if w.Code != http.StatusConflict {
		t.Fatalf("stale input accepted: %d %s", w.Code, w.Body)
	}
	assertNotSent(t, w, true)
	w = e.do("GET", "/api/terminals/"+term.ID+"/chat?session=old-session", nil, bearer)
	if w.Code != http.StatusConflict {
		t.Fatal("stale read not rejected", w.Code)
	}
	// A queued chat message uses the existing session-constrained store, so a
	// later /clear cannot turn it into input to a different conversation.
	notificationHook(t, m, "UserPromptSubmit", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "working" })
	e.api("POST", "/api/agents/"+m.ID+"/queue", map[string]any{"text": "queued chat", "source": "chat", "submit": true, "target": page.Identity}, nil)
	q := getQueue(t, e, m.ID)
	if len(q.Items) != 1 || q.Items[0].Target == nil || !q.Items[0].Target.Matches(page.Identity) {
		t.Fatalf("chat target not retained: %+v", q)
	}
	dir, _ := store.Dir(m.ID)
	raw, err := os.ReadFile(filepath.Join(dir, "queue-session.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil {
		t.Fatal("invalid constrained queue")
	}
	if _, err := store.Manifest(m.ID); err != nil {
		t.Fatal(err)
	}
}

func TestTerminalChatManualInterrupt(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	sid := "82111111-2222-4333-8444-555555555555"
	cli := filepath.Join(e.home, "bin", "claude")
	writeExec(t, cli, "#!/bin/sh\nwhile :; do sleep 1; done\n")
	write(t, providers.ClaudeTranscriptPath(filepath.Join(e.home, ".claude"), root, sid), `{"type":"user","sessionId":"`+sid+`","cwd":"`+root+`","message":{"content":"hello"}}`+"\n")
	var term terminalView
	e.api("POST", "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &term)
	e.api("POST", "/api/terminals/"+term.ID+"/input", map[string]any{"data": cli + " --session-id " + sid + "\n"}, nil)
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Session != nil })
	info, _ := e.s.PTY.Get(term.ID)
	u := e.s.unmanagedOf(info)
	originalScreen, originalInput := resumeScreen, interruptInput
	defer func() { resumeScreen, interruptInput = originalScreen, originalInput }()
	var writes int
	interruptInput = func(s *Server, _ context.Context, info ptyd.Info, data []byte, check func() error) error {
		if err := check(); err != nil {
			return err
		}
		if info.ID != term.ID || string(data) != "\x1b" {
			t.Errorf("wrong interrupt: %s %q", info.ID, data)
		}
		writes++
		return nil
	}
	post := func(target terminalAgentIdentity) int {
		return e.do("POST", "/api/terminals/"+term.ID+"/interrupt", map[string]any{"target": target}, bearer).Code
	}
	resumeScreen = func(*Server, string) (ptyd.Screen, error) { return busyScreen, nil }
	stale := u.identity
	stale.Session = "another-session"
	if post(stale) != http.StatusConflict || writes != 0 {
		t.Fatal("stale target received interrupt")
	}
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		return ptyd.Screen{Lines: []string{"❯ "}, CursorY: 0, CursorX: 2}, nil
	}
	if post(u.identity) != http.StatusOK || writes != 0 {
		t.Fatal("Esc sent to idle prompt")
	}
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		if writes > 0 {
			return ptyd.Screen{Lines: []string{"❯ "}, CursorY: 0, CursorX: 2}, nil
		}
		return busyScreen, nil
	}
	if post(u.identity) != http.StatusOK || writes != 1 {
		t.Fatal("working native target not interrupted")
	}
	if post(u.identity) != http.StatusOK || writes != 1 {
		t.Fatal("repeated interrupt reached the idle CLI menu")
	}
}

func TestTerminalChatInputRechecksIdentityBeforeEnter(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: 150 * time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	term, m := notificationAgent(t, e, ws, root)
	expected := managedOrigin(m)
	original := resumeScreen
	before, err := e.s.PTY.Get(term.ID)
	if err != nil {
		t.Fatal(err)
	}
	var switchOnce sync.Once
	// Switch only after the paste, during the guard for Enter.
	resumeScreen = func(s *Server, id string) (ptyd.Screen, error) {
		if info, err := s.PTY.Get(id); err == nil && info.InputAt.After(before.InputAt) {
			switchOnce.Do(func() {
				if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: "replacement-native"}); err != nil {
					t.Error(err)
				}
			})
		}
		return ptyd.Screen{Lines: []string{"❯ "}, CursorY: 0, CursorX: 2}, nil
	}
	defer func() { resumeScreen = original }()
	data := "CHAT-PASTE"
	err = e.s.writeTerminalInput(term.ID, terminalInput{Data: &data, Submit: true, Guard: true, Target: &expected})
	if err == nil {
		t.Fatal("identity change before Enter was accepted")
	}
	capture := filepath.Join(e.home, "input-"+m.ID)
	waitNotificationInput(t, e, m.ID, "CHAT-PASTE")
	b, _ := os.ReadFile(capture)
	if strings.ContainsAny(string(b), "\r\n") {
		t.Fatalf("Enter reached replacement session: %q", b)
	}
	// A pre-existing terminal draft must survive a chat send unchanged.
	if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: expected.Session}); err != nil {
		t.Fatal(err)
	}
	resumeScreen = func(s *Server, id string) (ptyd.Screen, error) {
		return ptyd.Screen{Lines: []string{"❯ unsent-user-draft"}, CursorY: 0, CursorX: 19}, nil
	}
	data = "DO-NOT-APPEND"
	if err := e.s.writeTerminalInput(term.ID, terminalInput{Data: &data, Submit: true, Guard: true, Target: &expected}); err == nil {
		t.Fatal("terminal draft guard was bypassed")
	}
	after, _ := os.ReadFile(capture)
	if string(after) != string(b) {
		t.Fatal("draft guard wrote into PTY")
	}
}

func TestManualAgentPasteOnlyAppendsIntoTerminalDraft(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	sid := "82111111-2222-4333-8444-666666666666"
	log := filepath.Join(e.home, "manual-paste.log")
	cli := filepath.Join(e.home, "bin", "claude")
	writeExec(t, cli, "#!/bin/sh\nstty raw -echo\ncat > \""+log+"\"\n")
	write(t, providers.ClaudeTranscriptPath(filepath.Join(e.home, ".claude"), root, sid), `{"type":"user","sessionId":"`+sid+`","cwd":"`+root+`","message":{"content":"hello"}}`+"\n")
	var term terminalView
	e.api("POST", "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &term)
	e.api("POST", "/api/terminals/"+term.ID+"/input", map[string]any{"data": cli + " --session-id " + sid + "\n"}, nil)
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Session != nil })
	info, _ := e.s.PTY.Get(term.ID)
	target := e.s.unmanagedOf(info).identity

	singleDraft := ptyd.Screen{Lines: []string{"", "❯ 先修复下这个吧"}, CursorX: 18, CursorY: 1}
	dialog := ptyd.Screen{Lines: []string{"Do you want to proceed?", "❯ 1. Yes", "  2. No"}, CursorX: 4, CursorY: 1}

	stubScreen(t, singleDraft, nil)
	paste1 := ps + "/tmp/uploads/one.png " + pe
	if w := e.do("POST", "/api/terminals/"+term.ID+"/input", map[string]any{
		"data": paste1, "submit": false, "guard": true, "target": target,
	}, bearer); w.Code != http.StatusOK {
		t.Fatalf("paste-only into active draft failed: %d %s", w.Code, w.Body)
	}
	waitLog(t, log, paste1)

	// Submit=true still refuses when the terminal holds an unsent draft.
	if w := e.do("POST", "/api/terminals/"+term.ID+"/input", map[string]any{
		"data": ps + "complete message" + pe, "submit": true, "guard": true, "target": target,
	}, bearer); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "还没发出") {
		t.Fatalf("submit=true into draft was not refused: %d %s", w.Code, w.Body)
	}

	// A dialog on screen still refuses even submit=false pastes.
	stubScreen(t, dialog, nil)
	if w := e.do("POST", "/api/terminals/"+term.ID+"/input", map[string]any{
		"data": ps + "/tmp/uploads/blocked.png " + pe, "submit": false, "guard": true, "target": target,
	}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("paste-only into dialog was not refused: %d %s", w.Code, w.Body)
	}
	stayLog(t, log, paste1, 150*time.Millisecond)
}

func TestManualAgentPasteOnlyMultiLineAndShiftEnterDrafts(t *testing.T) {
	if isolate(t) {
		return
	}
	rule := "────────────────────────────────────────────────────────────────────────────────"
	please := "please please please please please please please please please please please"
	for _, tc := range []struct {
		engine  string
		screens []struct {
			name   string
			screen ptyd.Screen
		}
		working ptyd.Screen
	}{
		{
			engine: "claude",
			screens: []struct {
				name   string
				screen ptyd.Screen
			}{
				{"wrapped draft", ptyd.Screen{Lines: []string{rule, "❯ " + please, "  please please", rule}, CursorX: 15, CursorY: 2}},
				{"multi-line draft", ptyd.Screen{Lines: []string{rule, "❯ first line", "  second line", rule}, CursorX: 13, CursorY: 2}},
				{"Shift+Enter blank row", ptyd.Screen{Lines: []string{rule, "❯ first line", "  ", rule}, CursorX: 2, CursorY: 2}},
			},
			working: ptyd.Screen{Lines: []string{"", "❯ ", "  working…"}, CursorX: 10, CursorY: 2},
		},
		{
			engine: "codex",
			screens: []struct {
				name   string
				screen ptyd.Screen
			}{
				{"wrapped draft", ptyd.Screen{Lines: []string{"› " + please, "  please please", ""}, CursorX: 15, CursorY: 1}},
				{"multi-line draft", ptyd.Screen{Lines: []string{"› first line", "  second line", "", "  gpt-5.1-codex-mini default"}, CursorX: 13, CursorY: 1}},
				{"Shift+Enter blank row", ptyd.Screen{Lines: []string{"› first line", "  "}, CursorX: 2, CursorY: 1}},
			},
			working: ptyd.Screen{Lines: []string{"", "› ", "  working…"}, CursorX: 10, CursorY: 2},
		},
	} {
		t.Run(tc.engine, func(t *testing.T) {
			e := newEnv(t)
			root, _ := e.repos()
			ws := e.workspace(root)
			log := filepath.Join(e.home, tc.engine+"-multi.log")
			cli := filepath.Join(e.home, "bin", tc.engine)
			writeExec(t, cli, "#!/bin/sh\nstty raw -echo\ncat > \""+log+"\"\n")
			var term terminalView
			e.api("POST", "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &term)
			e.api("POST", "/api/terminals/"+term.ID+"/input", map[string]any{"data": cli + "\n"}, nil)
			waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Engine == tc.engine })
			waitFile(t, log)

			wantLog := ""
			for i, sc := range tc.screens {
				stubScreen(t, sc.screen, nil)
				paste := ps + "/tmp/uploads/" + tc.engine + "-" + string(rune('a'+i)) + ".png " + pe
				if w := e.do("POST", "/api/terminals/"+term.ID+"/input", map[string]any{
					"data": paste, "submit": false, "guard": true,
				}, bearer); w.Code != http.StatusOK {
					t.Fatalf("%s paste-only failed: %d %s", sc.name, w.Code, w.Body)
				}
				wantLog += paste
				waitLog(t, log, wantLog)

				// submit=true must still be refused on continuation rows.
				if w := e.do("POST", "/api/terminals/"+term.ID+"/input", map[string]any{
					"data": ps + "should not submit" + pe, "submit": true, "guard": true,
				}, bearer); w.Code != http.StatusConflict {
					t.Fatalf("%s submit=true was not refused: %d %s", sc.name, w.Code, w.Body)
				}
			}

			// "  working…" below an empty prompt must be refused for both submit=false and submit=true.
			stubScreen(t, tc.working, nil)
			for _, submit := range []bool{false, true} {
				if w := e.do("POST", "/api/terminals/"+term.ID+"/input", map[string]any{
					"data": ps + "blocked" + pe, "submit": submit, "guard": true,
				}, bearer); w.Code != http.StatusConflict {
					t.Fatalf("working status submit=%v was not refused: %d %s", submit, w.Code, w.Body)
				}
			}
			stayLog(t, log, wantLog, 150*time.Millisecond)
		})
	}
}

func TestTerminalChatIdentityOnlyEndpoint(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	term, m := notificationAgent(t, e, ws, root)
	path := providers.ClaudeTranscriptPath(providers.NativeHome(m), root, m.RootSessionID)

	// Plain shell without an agent returns waiting on ?identity=1.
	var shell terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root, "command": []string{"/bin/sh", "-c", "sleep 60"}}, &shell)
	var shellWaiting map[string]any
	e.api(http.MethodGet, "/api/terminals/"+shell.ID+"/chat?identity=1", nil, &shellWaiting)
	if shellWaiting["waiting"] != "正在等待当前 CLI 的原生会话记录" {
		t.Fatalf("plain shell identity=1 response = %+v", shellWaiting)
	}

	// Brand-new managed session (before binding or transcript exists on disk)
	// resolves {"identity": origin} immediately on ?identity=1 and returns a
	// fresh empty page on ordinary /chat so Chat UI is writable immediately.
	var got map[string]any
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat?identity=1", nil, &got)
	if _, hasItems := got["items"]; hasItems {
		t.Fatalf("identity=1 unexpectedly returned items: %+v", got)
	}
	rawID, _ := json.Marshal(got["identity"])
	var id terminalAgentIdentity
	if err := json.Unmarshal(rawID, &id); err != nil || !id.Valid() || id.Session != m.RootSessionID {
		t.Fatalf("brand-new managed identity=1 returned %+v", got)
	}
	var ordinaryFresh map[string]any
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat", nil, &ordinaryFresh)
	if ordinaryFresh["waiting"] != nil || ordinaryFresh["fresh"] != true {
		t.Fatalf("ordinary /chat for live fresh managed run should return fresh empty page: %+v", ordinaryFresh)
	}
	if start, ok := ordinaryFresh["start"].(float64); !ok || start != 0 {
		t.Fatalf("fresh ordinary /chat start = %#v, want 0", ordinaryFresh["start"])
	}
	if end, ok := ordinaryFresh["end"].(float64); !ok || end != 0 {
		t.Fatalf("fresh ordinary /chat end = %#v, want 0", ordinaryFresh["end"])
	}
	if items, ok := ordinaryFresh["items"].([]any); !ok || len(items) != 0 {
		t.Fatalf("fresh ordinary /chat items = %#v, want []", ordinaryFresh["items"])
	}
	rawFreshID, _ := json.Marshal(ordinaryFresh["identity"])
	var freshID terminalAgentIdentity
	if err := json.Unmarshal(rawFreshID, &freshID); err != nil || !freshID.Valid() || freshID.Session != m.RootSessionID {
		t.Fatalf("fresh ordinary /chat identity = %+v", ordinaryFresh["identity"])
	}

	// When binding names a transcript path that does not exist yet on disk,
	// ?identity=1 still resolves immediately without gating on os.Stat(path).
	if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: m.RootSessionID, Transcript: path}); err != nil {
		t.Fatal(err)
	}
	got = map[string]any{}
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat?identity=1&session="+m.RootSessionID, nil, &got)
	rawID, _ = json.Marshal(got["identity"])
	id = terminalAgentIdentity{}
	if err := json.Unmarshal(rawID, &id); err != nil || !id.Valid() || id.Session != m.RootSessionID {
		t.Fatalf("missing transcript file identity=1 returned %+v", got)
	}

	// Session mismatch returns 409 with code="session_changed" on ?identity=1.
	w := e.do(http.MethodGet, "/api/terminals/"+term.ID+"/chat?identity=1&session=other-session", nil, bearer)
	if w.Code != http.StatusConflict {
		t.Fatalf("session mismatch status = %d %s, want 409", w.Code, w.Body)
	}
	var mismatch map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &mismatch); err != nil || mismatch["code"] != "session_changed" {
		t.Fatalf("session mismatch body = %s, want code=session_changed", w.Body)
	}

	// Once transcript exists, ?identity=1 still returns only {"identity": ...}.
	write(t, path, `{"type":"user","uuid":"u","message":{"content":"native user"}}`+"\n")
	got = map[string]any{}
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat?identity=1&session="+m.RootSessionID, nil, &got)
	if _, hasItems := got["items"]; hasItems {
		t.Fatalf("identity=1 unexpectedly returned items: %+v", got)
	}
	rawID, _ = json.Marshal(got["identity"])
	id = terminalAgentIdentity{}
	if err := json.Unmarshal(rawID, &id); err != nil || !id.Valid() || id.Session != m.RootSessionID {
		t.Fatalf("identity=1 returned %+v", got)
	}

	// Invalid identity parameters, cursors, bounded, or navigation endpoint return 400.
	for _, bad := range []string{
		"/api/terminals/" + term.ID + "/chat?identity=2",
		"/api/terminals/" + term.ID + "/chat?identity=1&bounded=1",
		"/api/terminals/" + term.ID + "/chat?identity=1&before=0",
		"/api/terminals/" + term.ID + "/chat?identity=1&after=0",
		"/api/terminals/" + term.ID + "/chat?identity=1&around=0",
		"/api/terminals/" + term.ID + "/chat/navigation?identity=1",
	} {
		if w := e.do(http.MethodGet, bad, nil, bearer); w.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d %s, want 400", bad, w.Code, w.Body)
		}
	}
}

func TestTerminalChatIdentitySourceMatchesOrdinaryPage(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	term, m := notificationAgent(t, e, ws, root)
	path := providers.ClaudeTranscriptPath(providers.NativeHome(m), root, m.RootSessionID)
	base := "/api/terminals/" + term.ID + "/chat"

	assertSource := func(requireSource bool, wantEnd int64) {
		t.Helper()
		var ordinary struct {
			Source string `json:"source"`
		}
		e.api(http.MethodGet, base+"?session="+m.RootSessionID, nil, &ordinary)
		w := e.do(http.MethodGet, base+"?identity=1&session="+m.RootSessionID, nil, bearer)
		if w.Code != http.StatusOK {
			t.Fatalf("identity=1 status = %d %s", w.Code, w.Body)
		}
		var identity struct {
			Identity terminalAgentIdentity `json:"identity"`
			Source   string                `json:"source"`
			End      int64                 `json:"end"`
			Items    json.RawMessage       `json:"items"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &identity); err != nil {
			t.Fatal(err)
		}
		if !identity.Identity.Valid() || identity.Identity.Session != m.RootSessionID {
			t.Fatalf("identity=1 identity = %+v", identity.Identity)
		}
		if identity.Source != ordinary.Source || requireSource && ordinary.Source == "" {
			t.Fatalf("identity source = %q, ordinary page source = %q", identity.Source, ordinary.Source)
		}
		if len(identity.Items) != 0 {
			t.Fatalf("identity=1 returned items: %s", identity.Items)
		}
		if identity.End != wantEnd {
			t.Fatalf("identity=1 end = %d, want %d", identity.End, wantEnd)
		}
		body := w.Body.String()
		if strings.Contains(body, path) || strings.Contains(body, root) || strings.Contains(body, e.home) {
			t.Fatalf("identity=1 leaked an absolute path: %s", body)
		}
	}

	// A missing transcript keeps the same source semantics as the ordinary
	// fresh page; identity=1 must not infer a different source.
	assertSource(false, 0)
	line := `{"type":"user","uuid":"u","message":{"content":"native user"}}` + "\n"
	write(t, path, line)
	assertSource(true, int64(len(line)))
}

func TestTerminalChatUnmanagedClaudePasteOnlyAndNotSent(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	sid := "82111111-2222-4333-8444-777777777777"
	logPath := filepath.Join(e.home, "claude-paste-open.log")
	cli := filepath.Join(e.home, "bin", "claude")
	writeExec(t, cli, "#!/bin/sh\nstty raw -echo\ncat > \""+logPath+"\"\n")
	write(t, providers.ClaudeTranscriptPath(filepath.Join(e.home, ".claude"), root, sid), `{"type":"user","sessionId":"`+sid+`","cwd":"`+root+`","message":{"content":"hello"}}`+"\n")
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": cli + " --session-id " + sid + "\n"}, nil)
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Session != nil })
	waitFile(t, logPath)

	var identResp struct {
		Identity terminalAgentIdentity `json:"identity"`
	}
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat?identity=1&session="+sid, nil, &identResp)
	target := identResp.Identity
	if !target.Valid() || target.Session != sid {
		t.Fatalf("unmanaged identity=1: %+v", identResp)
	}

	rule := "────────────────────────────────────────────────────────────────────────────────"
	boxedNBSP := []string{rule, "❯ draft line", "  wrapped nbsp", "│ quoted row", rule, "  ⏵⏵ auto mode on"}
	wantLog := ""
	for i, sc := range []struct {
		name   string
		screen ptyd.Screen
	}{
		{"cursor parked on footer", ptyd.Screen{Lines: boxedNBSP, CursorX: 0, CursorY: 5, CursorHidden: true}},
		{"cursor parked at origin (0,0)", ptyd.Screen{Lines: boxedNBSP, CursorX: 0, CursorY: 0}},
		{"cursor parked on bottom border", ptyd.Screen{Lines: boxedNBSP, CursorX: 10, CursorY: 4, CursorHidden: true}},
	} {
		stubScreen(t, sc.screen, nil)
		paste := ps + "/tmp/uploads/img-" + string(rune('a'+i)) + ".png " + pe
		if w := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
			"data": paste, "submit": false, "guard": true, "target": target,
		}, bearer); w.Code != http.StatusOK {
			t.Fatalf("%s paste-only failed: %d %s", sc.name, w.Code, w.Body)
		}
		wantLog += paste
		waitLog(t, logPath, wantLog)
	}

	// submit=true on draft refuses with 409 and notSent: true.
	stubScreen(t, ptyd.Screen{Lines: []string{rule, "❯ unsent draft", rule}, CursorX: 14, CursorY: 1}, nil)
	w := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data": ps + "should refuse" + pe, "submit": true, "guard": true, "target": target,
	}, bearer)
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if w.Code != http.StatusConflict || resp["notSent"] != true {
		t.Fatalf("pre-write draft refusal = %d %s, want 409 with notSent:true", w.Code, w.Body)
	}

	// Pre-write stale target refusal returns structured session_changed with notSent: true.
	stale := target
	stale.Session = "stale-session"
	w = e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data": ps + "stale" + pe, "submit": false, "guard": true, "target": stale,
	}, bearer)
	resp = map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if w.Code != http.StatusConflict || resp["code"] != "session_changed" || resp["notSent"] != true {
		t.Fatalf("stale target refusal = %d %s, want 409 code=session_changed notSent:true", w.Code, w.Body)
	}

	// Pre-write permission dialog refuses even paste-only with code="dialog" and notSent: true.
	stubScreen(t, ptyd.Screen{Lines: []string{rule, "Do you want to proceed?", "❯ 1. Yes", "  2. No", rule}, CursorX: 0, CursorY: 0}, nil)
	w = e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data": ps + "blocked" + pe, "submit": false, "guard": true, "target": target,
	}, bearer)
	resp = map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if w.Code != http.StatusConflict || resp["code"] != "dialog" || resp["notSent"] != true {
		t.Fatalf("pre-write dialog refusal = %d %s, want 409 code=dialog notSent:true", w.Code, w.Body)
	}
	stayLog(t, logPath, wantLog, 150*time.Millisecond)
}

func TestTerminalChatStructuredConflictCodes(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	term, m := notificationAgent(t, e, ws, root)
	path := providers.ClaudeTranscriptPath(providers.NativeHome(m), root, m.RootSessionID)

	// Session mismatch MUST return 409 code="session_changed" BEFORE waiting
	// even when the transcript path is missing on disk.
	for _, endpoint := range []string{
		"/api/terminals/" + term.ID + "/chat?session=wrong-session",
		"/api/terminals/" + term.ID + "/chat?bounded=1&session=wrong-session",
	} {
		w := e.do(http.MethodGet, endpoint, nil, bearer)
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if w.Code != http.StatusConflict || body["code"] != "session_changed" {
			t.Fatalf("%s = %d %s, want 409 code=session_changed", endpoint, w.Code, w.Body.String())
		}
	}

	// Bad cursor on an existing transcript returns 409 code="bad_cursor"
	// on both ordinary and bounded endpoints.
	if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: m.RootSessionID, Transcript: path}); err != nil {
		t.Fatal(err)
	}
	write(t, path, `{"type":"user","uuid":"u1","message":{"content":"hello"}}`+"\n")
	for _, endpoint := range []string{
		"/api/terminals/" + term.ID + "/chat?after=999999",
		"/api/terminals/" + term.ID + "/chat?bounded=1&after=999999:0",
	} {
		w := e.do(http.MethodGet, endpoint, nil, bearer)
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if w.Code != http.StatusConflict || body["code"] != "bad_cursor" {
			t.Fatalf("%s = %d %s, want 409 code=bad_cursor", endpoint, w.Code, w.Body.String())
		}
	}
}

func TestTerminalChatScreenTakesInputAndWaitDraftParity(t *testing.T) {
	rule := strings.Repeat("─", 40)
	s := new(Server)
	orig := resumeScreen
	t.Cleanup(func() { resumeScreen = orig })

	// 1. Claude parked cursor with EMPTY box: allowed for submit=true Stage 1 (allowParkedEmptyBox).
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		return ptyd.Screen{Lines: []string{rule, "❯ ", rule, "status line"}, CursorX: 0, CursorY: 0}, nil
	}
	if err := s.screenTakesInputFor("t1", "claude", errAgentWaiting, false, true); err != nil {
		t.Fatalf("Claude empty parked box rejected for allowParkedEmptyBox: %v", err)
	}
	// Automatic (both flags false) must still reject parked cursor.
	if err := s.screenTakesInputFor("t1", "claude", errAgentWaiting, false, false); err == nil {
		t.Fatal("automatic send accepted parked cursor")
	}

	// 2. Claude parked cursor with NON-EMPTY box: allowed for paste-only (allowMultiLineDraft)
	// and Stage 2 Enter, but REJECTED for submit=true Stage 1 (allowParkedEmptyBox).
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		return ptyd.Screen{Lines: []string{rule, "❯ existing draft", rule, "status line"}, CursorX: 0, CursorY: 0}, nil
	}
	if err := s.screenTakesInputFor("t1", "claude", errAgentWaiting, false, true); err == nil {
		t.Fatal("submit=true Stage 1 accepted non-empty parked box")
	}
	if err := s.screenTakesInputFor("t1", "claude", errAgentWaiting, true, false); err != nil {
		t.Fatalf("paste-only rejected non-empty parked box: %v", err)
	}
	if err := s.screenTakesInputFor("t1", "claude", errAgentWaitingEnter, false, true); err != nil {
		t.Fatalf("Stage 2 Enter rejected open Claude box: %v", err)
	}

	// 3. Codex parked cursor with EMPTY box: allowed for submit=true Stage 1 (allowParkedEmptyBox),
	// rejected for automatic (both flags false).
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		return ptyd.Screen{Lines: []string{"", "› Ask Codex to do anything", "", "  ? for shortcuts"}, CursorX: 0, CursorY: 0}, nil
	}
	if err := s.screenTakesInputFor("t1", "codex", errAgentWaiting, false, true); err != nil {
		t.Fatalf("Codex empty parked box rejected for allowParkedEmptyBox: %v", err)
	}
	if err := s.screenTakesInputFor("t1", "codex", errAgentWaiting, false, false); err == nil {
		t.Fatal("automatic Codex send accepted parked cursor")
	}

	// 4. Codex borderless open NON-EMPTY box: allowed for paste-only Stage 1 and Stage 2 Enter
	// (matching Claude parity so a paste into a parked Codex box is not stranded without Enter),
	// but REJECTED for submit=true Stage 1 (allowParkedEmptyBox).
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		return ptyd.Screen{Lines: []string{"", "› draft text", "  second line", "gpt-5.4 high · 95% left · ~/repo"}, CursorX: 0, CursorY: 0}, nil
	}
	if err := s.screenTakesInputFor("t1", "codex", errAgentWaiting, true, false); err != nil {
		t.Fatalf("Codex paste-only rejected borderless open box: %v", err)
	}
	if err := s.screenTakesInputFor("t1", "codex", errAgentWaiting, false, true); err == nil {
		t.Fatal("Codex submit=true Stage 1 accepted non-empty parked box")
	}
	if err := s.screenTakesInputFor("t1", "codex", errAgentWaitingEnter, false, true); err != nil {
		t.Fatalf("Codex Stage 2 Enter rejected open Codex box: %v", err)
	}
	// Stage 2 Enter still rejects a parked Codex screen when no open input box exists.
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		return ptyd.Screen{Lines: []string{"• Working...", "  running checks"}, CursorX: 0, CursorY: 0}, nil
	}
	if err := s.screenTakesInputFor("t1", "codex", errAgentWaitingEnter, false, true); err == nil {
		t.Fatal("Codex Stage 2 Enter accepted screen without open box")
	}
}

func TestTerminalChatCachesUnmanagedResolutionAndRefreshesOnFallback(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	sid := "82111111-2222-4333-8444-888888888888"
	cli := filepath.Join(e.home, "bin", "claude")
	writeExec(t, cli, "#!/bin/sh\nwhile :; do sleep 1; done\n")
	transcriptPath := providers.ClaudeTranscriptPath(filepath.Join(e.home, ".claude"), root, sid)
	write(t, transcriptPath, `{"type":"user","sessionId":"`+sid+`","cwd":"`+root+`","message":{"content":"hello cached"}}`+"\n")

	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": cli + " --session-id " + sid + "\n"}, nil)
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Session != nil })

	// Reset observations so we measure from a cold cache deterministically.
	e.s.terminalObservations.remove(term.ID)

	origFG, origBind, origLive := chatForegroundProcesses, chatBindManualSession, chatLiveUnmanagedIdentity
	t.Cleanup(func() {
		chatForegroundProcesses, chatBindManualSession, chatLiveUnmanagedIdentity = origFG, origBind, origLive
	})
	var fgCalls, bindCalls, liveCalls atomic.Int32
	chatForegroundProcesses = func(pid int) []providers.ForegroundProcess {
		fgCalls.Add(1)
		return origFG(pid)
	}
	chatBindManualSession = func(s *Server, ctx context.Context, engine string, procs []providers.ForegroundProcess, cwd string) (providers.ManualSession, bool, bool) {
		bindCalls.Add(1)
		return origBind(s, ctx, engine, procs, cwd)
	}
	chatLiveUnmanagedIdentity = func(s *Server, info ptyd.Info) (string, string, string, terminalAgentIdentity, string) {
		liveCalls.Add(1)
		return origLive(s, info)
	}

	// 5 steady chat polls (ordinary + bounded) must resolve foreground & manual
	// session once and reuse terminalObservations thereafter with 0 live fallbacks.
	var page struct {
		Identity terminalAgentIdentity
		Items    []providers.ChatItem
	}
	for i := range 5 {
		url := "/api/terminals/" + term.ID + "/chat?session=" + sid
		if i%2 == 1 {
			url += "&bounded=1"
		}
		page.Identity = terminalAgentIdentity{}
		page.Items = nil
		e.api(http.MethodGet, url, nil, &page)
		if !page.Identity.Valid() || page.Identity.Session != sid || len(page.Items) == 0 {
			t.Fatalf("poll %d: %+v", i, page)
		}
	}
	if fgCalls.Load() != 1 || bindCalls.Load() != 1 || liveCalls.Load() != 0 {
		t.Fatalf("steady polls did not reuse cache: fg=%d bind=%d live=%d, want 1/1/0", fgCalls.Load(), bindCalls.Load(), liveCalls.Load())
	}

	// Session mismatch triggers live refresh once via unmanagedIdentity and returns 409.
	w := e.do(http.MethodGet, "/api/terminals/"+term.ID+"/chat?session=wrong-session", nil, bearer)
	if w.Code != http.StatusConflict || liveCalls.Load() != 1 {
		t.Fatalf("session mismatch: code=%d live=%d body=%s", w.Code, liveCalls.Load(), w.Body)
	}

	// chatOrigin (?identity=1) remains uncached and calls unmanagedIdentity directly.
	var identResp struct {
		Identity terminalAgentIdentity `json:"identity"`
	}
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat?identity=1&session="+sid, nil, &identResp)
	if !identResp.Identity.Valid() || liveCalls.Load() != 2 {
		t.Fatalf("chatOrigin was cached: resp=%+v live=%d", identResp, liveCalls.Load())
	}

	// verifyChatTarget remains uncached and calls unmanagedIdentity directly.
	if err := e.s.verifyChatTarget(term.ID, identResp.Identity); err != nil || liveCalls.Load() != 3 {
		t.Fatalf("verifyChatTarget was cached: err=%v live=%d", err, liveCalls.Load())
	}

	// Missing transcript on disk triggers live refresh once via unmanagedIdentity.
	if err := os.Remove(transcriptPath); err != nil {
		t.Fatal(err)
	}
	var waitingResp map[string]any
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat", nil, &waitingResp)
	if waitingResp["waiting"] == nil || liveCalls.Load() != 4 {
		t.Fatalf("missing transcript did not refresh live: resp=%+v live=%d", waitingResp, liveCalls.Load())
	}

	// Unbound plain shell terminal refreshes live via unmanagedIdentity.
	var shell terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root, "command": []string{"/bin/sh", "-c", "sleep 60"}}, &shell)
	waitingResp = map[string]any{}
	e.api(http.MethodGet, "/api/terminals/"+shell.ID+"/chat", nil, &waitingResp)
	if waitingResp["waiting"] == nil || liveCalls.Load() != 5 {
		t.Fatalf("unbound terminal did not refresh live: resp=%+v live=%d", waitingResp, liveCalls.Load())
	}
}

func TestTerminalChatCodexTranscriptFallbackOrdering(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))

	codexHome := filepath.Join(tmp, "codex-home")
	session := "synthetic-thread-fallback-01"
	m := model.Manifest{
		ID:            "run-synthetic-codex-fallback",
		CWD:           filepath.Join(tmp, "repo"),
		NativeHome:    codexHome,
		RootSessionID: session,
		Profile:       model.Profile{Engine: "codex"},
	}
	binding := providers.Binding{SessionID: session}

	touch := func(path string, at time.Time) {
		t.Helper()
		write(t, path, `{"type":"session_meta","payload":{"id":"`+session+`"}}`+"\n")
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}

	baseTime := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	// 1. Only archived rollouts: highest mtime wins; equal mtime picks later sorted filename.
	archOld := filepath.Join(codexHome, "archived_sessions", "rollout-2026-12-08T10-00-00-"+session+".jsonl")
	archNew := filepath.Join(codexHome, "archived_sessions", "rollout-2026-12-09T10-00-00-"+session+".jsonl")
	touch(archOld, baseTime)
	touch(archNew, baseTime)
	if got := managedChatTranscriptPath(m, binding); got != archNew {
		t.Fatalf("archived equal-mtime fallback = %q, want %q", got, archNew)
	}
	touch(archOld, baseTime.Add(time.Minute))
	if got := managedChatTranscriptPath(m, binding); got != archOld {
		t.Fatalf("archived higher-mtime fallback = %q, want %q", got, archOld)
	}

	// 2. Active sessions/ always beat archived_sessions/, even when archived has a newer mtime.
	activeOld := filepath.Join(codexHome, "sessions", "2026", "12", "08", "rollout-2026-12-08T10-00-00-"+session+".jsonl")
	touch(activeOld, baseTime.Add(-time.Hour))
	touch(archNew, baseTime.Add(2*time.Hour))
	if got := managedChatTranscriptPath(m, binding); got != activeOld {
		t.Fatalf("active vs newer archived fallback = %q, want active %q", got, activeOld)
	}

	// 3. Multiple active sessions/: equal mtime picks last sorted entry (not files[0]).
	activeNew := filepath.Join(codexHome, "sessions", "2026", "12", "10", "rollout-2026-12-10T10-00-00-"+session+".jsonl")
	touch(activeOld, baseTime)
	touch(activeNew, baseTime)
	if got := managedChatTranscriptPath(m, binding); got != activeNew {
		t.Fatalf("active equal-mtime fallback = %q, want %q", got, activeNew)
	}

	// 4. Multiple active sessions/: strictly newer mtime wins even on an earlier-dated path.
	touch(activeOld, baseTime.Add(5*time.Minute))
	if got := managedChatTranscriptPath(m, binding); got != activeOld {
		t.Fatalf("active higher-mtime fallback = %q, want %q", got, activeOld)
	}

	// Older manifests may only carry the home on the profile. The
	// daemon's CODEX_HOME can contain another copy of the same thread.
	otherHome := t.TempDir()
	t.Setenv("CODEX_HOME", otherHome)
	touch(filepath.Join(otherHome, "sessions", "2026", "12", "08", filepath.Base(activeOld)), baseTime)
	m.NativeHome, m.Profile.NativeHome = "", codexHome
	if got := managedChatTranscriptPath(m, binding); got != activeOld {
		t.Fatalf("Codex chat fallback left the profile home: got %q, want %q", got, activeOld)
	}

	// 5. Claude fallback still selects the main transcript (files[0]), never a newer subagent file.
	claudeHome := filepath.Join(tmp, "claude-home")
	claudeCWD := filepath.Join(tmp, "claude-repo")
	claudeSession := "synthetic-claude-fallback-01"
	claudeMain := providers.ClaudeTranscriptPath(claudeHome, claudeCWD, claudeSession)
	claudeSub := filepath.Join(strings.TrimSuffix(claudeMain, ".jsonl"), "subagents", "agent-01.jsonl")
	write(t, claudeMain, `{"type":"user","uuid":"u1","message":{"content":"synthetic main"}}`+"\n")
	write(t, claudeSub, `{"type":"user","uuid":"u2","message":{"content":"synthetic subagent"}}`+"\n")
	if err := os.Chtimes(claudeMain, baseTime, baseTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(claudeSub, baseTime.Add(time.Hour), baseTime.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	cm := model.Manifest{
		ID:            "run-synthetic-claude-fallback",
		CWD:           claudeCWD,
		NativeHome:    claudeHome,
		RootSessionID: "other-session-to-force-fallback",
		Profile:       model.Profile{Engine: "claude"},
	}
	if got := managedChatTranscriptPath(cm, providers.Binding{SessionID: claudeSession}); got != claudeMain {
		t.Fatalf("claude fallback = %q, want main transcript %q", got, claudeMain)
	}
}

func TestTerminalChatCodexFallbackChecksRootIdentity(t *testing.T) {
	_, _, id, m, _ := savedLaunchFixture(t, "codex")
	original := m.Transcript
	m.Transcript = ""
	for day, meta := range map[string]map[string]any{
		"16": {"id": id + "-copy", "cwd": m.CWD},
		"17": {"id": id, "cwd": t.TempDir()},
		"18": {"id": id, "cwd": m.CWD, "source": map[string]any{"subagent": map[string]any{"thread_spawn": map[string]any{}}}},
	} {
		path := filepath.Join(m.NativeHome, "sessions", "2026", "11", day, filepath.Base(original))
		data, err := json.Marshal(map[string]any{"type": "session_meta", "payload": meta})
		if err != nil {
			t.Fatal(err)
		}
		write(t, path, string(data)+"\n")
	}
	if _, got := managedChatSource(m); got != original {
		t.Fatalf("recovered %q, want original root %q", got, original)
	}
	if err := os.Rename(original, original+".moved"); err != nil {
		t.Fatal(err)
	}
	if _, got := managedChatSource(m); got != "" {
		t.Fatalf("unrelated rollout selected after the original moved: %q", got)
	}
}
