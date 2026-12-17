package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/state"
	"loom/internal/ptyd"
)

// Tie screen changes to the acknowledged paste. Draft and dialog checks
// can share a frame and do not have a fixed number of reads.
func screenAfterPaste(t *testing.T, before, after ptyd.Screen) func() {
	t.Helper()
	var pasted atomic.Bool
	oldScreen, write := resumeScreen, queueWriteAgentInput
	queueWriteAgentInput = func(s *Server, ctx context.Context, info ptyd.Info, data []byte, user bool, check func() error) error {
		err := write(s, ctx, info, data, user, check)
		if err == nil && strings.HasPrefix(string(data), pasteStart) {
			pasted.Store(true)
		}
		return err
	}
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		if pasted.Load() {
			return after, nil
		}
		return before, nil
	}
	t.Cleanup(func() { resumeScreen, queueWriteAgentInput = oldScreen, write })
	return func() { pasted.Store(false) }
}

// Screens of Claude Code 2.1.289 (composer report r7, bottom rows).
var (
	permissionScreen = ptyd.Screen{Lines: []string{" sleep 5; rm -rf build", " Do you want to proceed?", "   1. Yes", " ❯ 2. Yes, and always allow access to /tmp/repo/build from this", "      project", "   4. No", "", " Esc to cancel"}}
	promptScreen     = ptyd.Screen{Lines: []string{"────", "❯", "────", "  ⏸ manual mode on · ? for shortcuts"}, CursorX: 2, CursorY: 1}
)

// showScreen makes resumeScreen return screen for the rest of the test.
func showScreen(t *testing.T, screen ptyd.Screen) {
	t.Helper()
	old := resumeScreen
	t.Cleanup(func() { resumeScreen = old })
	resumeScreen = func(*Server, string) (ptyd.Screen, error) { return screen, nil }
}

// BG86-01 / BG1-03: an arrow key on Claude's permission dialog answers
// nothing; the prompt counts as answered only once the dialog left the
// screen.
func TestPermissionKeysAnswerOnlyWhenTheDialogIsGone(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	term, m := notificationAgent(t, e, ws, a)
	old := resumeScreen
	t.Cleanup(func() { resumeScreen = old })
	var current atomic.Value
	current.Store(permissionScreen)
	var unreadable atomic.Bool
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		if unreadable.Load() {
			return ptyd.Screen{}, errors.New("ptyd without screen")
		}
		return current.Load().(ptyd.Screen), nil
	}
	permissionQuestion(t, m, "p1")
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.Ask != nil && c.Ask.Kind == "permission" })
	if err := e.s.PTY.Input(term.ID, []byte("\x1b[B")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if c := cardOf(t, e, ws, m.ID); c.State != state.Waiting || c.Ask == nil || c.Ask.Kind != "permission" {
		t.Fatalf("a highlight move answered the prompt: %+v", c.Ask)
	}
	// A screen loomd cannot read is no evidence the dialog went away.
	unreadable.Store(true)
	if err := e.s.PTY.Input(term.ID, []byte("\x1b[A")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1200 * time.Millisecond) // past the cached check
	if c := cardOf(t, e, ws, m.ID); c.State != state.Waiting {
		t.Fatalf("an unreadable screen answered the prompt: %+v", c.Ask)
	}
	unreadable.Store(false)
	current.Store(promptScreen) // the user pressed 1
	if err := e.s.PTY.Input(term.ID, []byte("1")); err != nil {
		t.Fatal(err)
	}
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working && c.Ask == nil })
}

// BG86-01: no Enter of loomd's lands on a permission dialog that loomd has
// not heard of yet (the hook is still on its way): 插话 queues, 「立即发送」
// and when "now" are refused, 「打断并发送」 sends no Esc. A dialog that pops
// up between the paste and its Enter gets no Enter; the message stays queued
// (the dialog swallows the paste, report r7).
func TestNoEnterOntoAPermissionDialog(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: 20 * time.Millisecond, EnterDelay: 5 * time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	run, launch, session, log := queueAgent(t, e, ws, a)
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", launch)
	for _, name := range []string{"SessionStart", "UserPromptSubmit"} {
		sendHook(t, map[string]any{"hook_event_name": name, "session_id": session, "source": "startup"})
	}
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	post := func(body map[string]any) (int, DeliverResult, string) {
		t.Helper()
		var res DeliverResult
		w := e.do(http.MethodPost, "/api/agents/"+run+"/queue", body, bearer)
		if w.Code == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
				t.Fatal(err)
			}
		}
		return w.Code, res, w.Body.String()
	}

	showScreen(t, permissionScreen)
	if code, res, _ := post(map[string]any{"text": "先别删", "submit": true, "when": "steer"}); code != http.StatusOK || res.Delivered || !strings.Contains(res.Note, "权限框") {
		t.Fatalf("steer onto a dialog: %d %+v", code, res)
	}
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/agents/" + run + "/queue/flush"},
	} {
		if w := e.do(tc.method, tc.path, nil, bearer); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "权限框") {
			t.Fatalf("%s: %d %s", tc.path, w.Code, w.Body)
		}
	}
	for _, when := range []string{"now", "interrupt"} {
		if code, _, body := post(map[string]any{"text": "插一句", "submit": true, "when": when}); code != http.StatusConflict || !strings.Contains(body, "权限框") {
			t.Fatalf("when %s onto a dialog: %d %s", when, code, body)
		}
	}
	stayLog(t, log, "", 100*time.Millisecond)
	e.api(http.MethodDelete, "/api/agents/"+run+"/queue", map[string]any{"ids": queueIDs(t, e, run)}, nil)

	// The dialog pops up right after the paste. The paste is then in the
	// CLI's input box and stays there after the dialog (measured, report
	// r9): no Enter, and the message is never pasted again — a second paste
	// would double it (BG103-04); it stays first, marked pasted (BG129-01).
	reset := screenAfterPaste(t, promptScreen, permissionScreen)
	for _, when := range []string{"steer", "now"} {
		reset()
		typed, _ := os.ReadFile(log)
		code, res, _ := post(map[string]any{"text": "先别删" + when, "submit": true, "when": when})
		if code != http.StatusOK || res.Delivered || !res.Pasted || len(res.Queue.Items) != 1 || res.Queue.Items[0].Pasted == nil || !strings.Contains(res.Note, "已写进 Agent 的输入框") {
			t.Fatalf("%s: dialog between paste and Enter: %d %+v", when, code, res)
		}
		stayLog(t, log, string(typed)+ps+"先别删"+when+pe, 100*time.Millisecond)
		e.api(http.MethodDelete, "/api/agents/"+run+"/queue", map[string]any{"ids": queueIDs(t, e, run)}, nil)
	}
	if b, _ := os.ReadFile(log); strings.Contains(string(b), "\r") {
		t.Fatalf("an Enter reached the terminal: %q", b)
	}
}

func queueIDs(t *testing.T, e *env, run string) []string {
	t.Helper()
	var ids []string
	v := getQueue(t, e, run)
	for _, it := range append(v.Items, v.Later...) {
		ids = append(ids, it.ID)
	}
	return ids
}
