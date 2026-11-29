package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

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
	w = e.do("POST", "/api/terminals/"+term.ID+"/input", map[string]any{"data": "must not send", "target": old, "submit": true, "guard": true}, bearer)
	if w.Code != http.StatusConflict {
		t.Fatalf("stale input accepted: %d %s", w.Code, w.Body)
	}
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
	interruptInput = func(s *Server, info ptyd.Info, data []byte) error {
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
	var switchOnce sync.Once
	var bindErr error
	// Switch the native binding inside the first paste's read-screen guard.
	// This precedes Enter deterministically, even on a heavily loaded host.
	resumeScreen = func(s *Server, id string) (ptyd.Screen, error) {
		switchOnce.Do(func() {
			bindErr = store.Write(m.ID, "binding.json", providers.Binding{SessionID: "replacement-native"})
		})
		return ptyd.Screen{Lines: []string{"❯ "}, CursorY: 0, CursorX: 2}, bindErr
	}
	defer func() { resumeScreen = original }()
	data := "CHAT-PASTE"
	err := e.s.writeTerminalInput(term.ID, terminalInput{Data: &data, Submit: true, Guard: true, Target: &expected})
	if bindErr != nil {
		t.Fatal(bindErr)
	}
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
