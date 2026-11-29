package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// fakeHandClaude is a Claude Code stand-in typed by hand into a plain
// terminal: it draws Claude's prompt ("❯ ", cursor after it) or, with
// busy, a running turn; it records its raw input and exits on "/exit"
// followed by a separate Enter, as Claude Code 2.1.289 does (measured,
// cli_more r8), unless ignore names a file that exists.
func fakeHandClaude(t *testing.T, path, log string) {
	t.Helper()
	writeExec(t, path, `#!/usr/bin/python3
import os, sys, tty
tty.setraw(0)
busy = os.path.exists(os.environ.get('HAND_BUSY', '/nonexistent'))
sys.stdout.write('\x1b[2J\x1b[H' + ('* Working… (esc to interrupt)\r\n' if busy else 'ready\r\n') + '❯ ')
sys.stdout.flush()
log = open('`+log+`', 'a')
seen = ''
while True:
    b = os.read(0, 4096)
    if not b: break
    s = b.decode('utf-8', 'replace')
    log.write(s); log.flush()
    seen += s
    if seen.endswith('/exit\r') and not os.path.exists(os.environ.get('HAND_IGNORE', '/nonexistent')):
        sys.exit(0)
`)
}

// handRig is a workspace with session id's transcript under root and a
// claude typed by hand into plain terminals (fakeHandClaude); the resumed
// run is the Fake CC profile.
type handRig struct {
	t                    *testing.T
	e                    *env
	ws, root, bin, id    string
	busyFlag, ignoreFlag string
}

func newHandRig(t *testing.T, timing Timing) *handRig {
	e := newEnvWith(t, timing)
	fakeAgent(t, e)
	old := adoptExitWait
	adoptExitWait = 2 * time.Second
	t.Cleanup(func() { adoptExitWait = old })
	root := sessionRoot(t, e, "api")
	idSum := sha256.Sum256([]byte(t.Name()))
	r := &handRig{t: t, e: e, ws: e.workspace(root), root: root, bin: filepath.Join(filepath.Dir(e.home), "bin"), id: fmt.Sprintf("6a0c6a7e-3333-4000-8000-%012x", idSum[:6])}
	transcript := filepath.Join(e.home, ".claude", "projects", providersProjectPath(root), r.id+".jsonl")
	write(t, transcript, `{"type":"user","sessionId":"`+r.id+`","cwd":"`+root+`","timestamp":"2026-10-31T09:00:00Z","message":{"role":"user","content":"排查登录失败"}}`+"\n"+
		`{"type":"assistant","sessionId":"`+r.id+`","cwd":"`+root+`","timestamp":"2026-10-31T09:00:01Z","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"好"}]}}`+"\n")
	r.busyFlag, r.ignoreFlag = filepath.Join(e.home, "busy"), filepath.Join(e.home, "ignore")
	return r
}

// start types the hand claude with args into a new plain terminal and
// waits for its prompt; it returns the terminal and the CLI's input log.
func (r *handRig) start(args string) (string, string) {
	return r.startAs(filepath.Join(r.bin, "claude"), args)
}

// startAs is start with command typed instead of the claude itself (a
// wrapper script around it).
func (r *handRig) startAs(command, args string) (string, string) {
	t, e := r.t, r.e
	log := filepath.Join(t.TempDir(), "in.log")
	fakeHandClaude(t, filepath.Join(r.bin, "claude"), log)
	var v terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": r.ws, "cwd": r.root}, &v)
	e.api(http.MethodPost, "/api/terminals/"+v.ID+"/input", map[string]any{"data": "HAND_BUSY=" + r.busyFlag + " HAND_IGNORE=" + r.ignoreFlag + " " + command + args + "\n"}, nil)
	waitUnmanaged(t, e, v.ID, func(u *terminalUnmanaged) bool {
		return u.Engine == "claude" && (args == "" || u.Session != nil)
	})
	waitScreen(t, e, v.ID, "❯")
	return v.ID, log
}

// quit ends a CLI typed by hand and waits until its shell is back: the next
// case's CLI holds the same session.
func (r *handRig) quit(term string) {
	r.e.api(http.MethodPost, "/api/terminals/"+term+"/input", map[string]any{"data": "/exit\r"}, nil)
	deadline := time.Now().Add(10 * time.Second)
	for {
		var v terminalView
		r.e.api(http.MethodGet, "/api/terminals/"+term, nil, &v)
		if v.Unmanaged == nil {
			return
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("CLI in %s did not exit: %+v", term, v.Unmanaged)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (r *handRig) adopt(term string, body map[string]any) (int, string) {
	if body == nil {
		body = map[string]any{}
	}
	w := r.e.do(http.MethodPost, "/api/terminals/"+term+"/adopt", body, bearer)
	return w.Code, w.Body.String()
}

func (r *handRig) read(log string) string { b, _ := os.ReadFile(log); return string(b) }

// FT81-01: a claude typed by hand whose session is bound is taken over in
// place — Argo types /exit only at its empty prompt, waits for it to exit,
// and resumes the same session as a managed Agent; busy, unbound or a CLI
// that does not exit are refused without a forced kill.
func TestAdoptHandStartedClaude(t *testing.T) {
	if isolate(t) {
		return
	}
	r := newHandRig(t, fastTiming())
	e, id, root, busyFlag, ignoreFlag := r.e, r.id, r.root, r.busyFlag, r.ignoreFlag
	start, quit, read := r.start, r.quit, r.read
	adopt := func(term string) (int, string) { return r.adopt(term, nil) }

	// No bound session: nothing to resume.
	term, log := start("")
	if code, body := adopt(term); code != http.StatusConflict || !strings.Contains(body, "没认出它的会话") {
		t.Fatalf("unbound: %d %s", code, body)
	}
	quit(term)

	// Confirmed in the page, but by the time Argo looks it works: no key.
	write(t, busyFlag, "")
	term, log = start(" --session-id " + id)
	if code, body := adopt(term); code != http.StatusConflict || !strings.Contains(body, `"code":"busy"`) {
		t.Fatalf("busy: %d %s", code, body)
	}
	stayLog(t, log, "", 200*time.Millisecond)
	quit(term)
	os.Remove(busyFlag)

	// It does not exit: Argo gives up and kills nothing.
	write(t, ignoreFlag, "")
	term, log = start(" --session-id " + id)
	if code, body := adopt(term); code != http.StatusConflict || !strings.Contains(body, `"code":"timeout"`) {
		t.Fatalf("no exit: %d %s", code, body)
	}
	if got := read(log); got != "/exit\r" {
		t.Fatalf("exit keys: %q", got)
	}
	if v := waitUnmanaged(t, e, term, func(*terminalUnmanaged) bool { return true }); v.Engine != "claude" {
		t.Fatalf("the CLI was ended: %+v", v)
	}
	os.Remove(ignoreFlag)
	quit(term)

	// At its empty prompt: /exit, then the same session resumed as a run.
	term, log = start(" --session-id " + id)
	var got terminalView
	w := e.do(http.MethodPost, "/api/terminals/"+term+"/adopt", map[string]any{}, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("adopt: %d %s", w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Agent == nil || got.Agent.Engine != "claude" || got.Agent.Session != id || got.ID == term {
		t.Fatalf("adopted terminal: %+v", got)
	}
	m, err := store.Manifest(got.Agent.Run)
	if err != nil || !m.Resume || m.RootSessionID != id || m.CWD != root {
		t.Fatalf("adopted manifest: %+v %v", m, err)
	}
	if !strings.Contains(strings.Join(got.Command, " "), "--resume "+id) {
		t.Fatalf("adopted argv: %v", got.Command)
	}
	if got := read(log); got != "/exit\r" {
		t.Fatalf("exit keys: %q", got)
	}
	// BG133-02: the claude was the shell's own command: its terminal is free.
	var free adoptView
	json.Unmarshal(w.Body.Bytes(), &free)
	if !free.OldTerminalFree {
		t.Fatalf("old terminal of a plain claude: %s", w.Body)
	}
}

// Its own records say a turn runs or it waits on the user: no key, whatever
// the screen shows (the busy screen above covers a draft or a dialog).
func TestAdoptBusyFollowsTheCLIRecords(t *testing.T) {
	e := newEnv(t)
	idle := ptyd.Screen{Lines: []string{"ready", "❯ "}, CursorX: 2, CursorY: 1}
	old := resumeScreen
	resumeScreen = func(*Server, string) (ptyd.Screen, error) { return idle, nil }
	t.Cleanup(func() { resumeScreen = old })
	u := func(st state.State) *terminalUnmanaged {
		return &terminalUnmanaged{Engine: "claude", State: string(st), Session: &unmanagedSession{Engine: "claude", ID: "s"}}
	}
	for _, st := range []state.State{state.Working, state.Waiting} {
		if e.s.adoptBusy(ptyd.Info{}, u(st)) == "" {
			t.Errorf("%s: not busy", st)
		}
	}
	if why := e.s.adoptBusy(ptyd.Info{}, u(state.Done)); why != "" {
		t.Errorf("done at its prompt: %s", why)
	}
}

// BG133-01: everything the resume needs is checked before the CLI gets a
// key: a context the session is not in, a resume CLI loomd cannot find, a
// request gone meanwhile, a CLI in another terminal or an Argo Agent running
// the session. Each refuses and the user's CLI keeps running.
func TestAdoptChecksTheResumeBeforeAnyKey(t *testing.T) {
	if isolate(t) {
		return
	}
	r := newHandRig(t, fastTiming())
	term, log := r.start(" --session-id " + r.id)
	for _, tc := range []struct {
		name  string
		body  map[string]any
		setup func() func()
	}{
		{name: "context of another root", body: map[string]any{"context": "root:/elsewhere"}},
		{name: "resume CLI not in Argo's PATH", setup: func() func() {
			cc := filepath.Join(r.bin, "fakecc")
			os.Rename(cc, cc+".off")
			return func() { os.Rename(cc+".off", cc) }
		}},
	} {
		undo := func() {}
		if tc.setup != nil {
			undo = tc.setup()
		}
		var code int
		var body string
		code, body = r.adopt(term, tc.body)
		undo()
		if code == http.StatusOK {
			t.Fatalf("%s: adopted: %s", tc.name, body)
		}
		if got := r.read(log); got != "" {
			t.Fatalf("%s: keys before the check (%d %s): %q", tc.name, code, body, got)
		}
	}
	// The request goes away while it waits for the terminal's submit lock
	// (another submit's paste-to-Enter): no key after that.
	release := r.e.s.lockSubmit(term)
	gone, cancel := context.WithCancel(context.Background())
	done := make(chan int)
	go func() {
		done <- r.e.do(http.MethodPost, "/api/terminals/"+term+"/adopt", map[string]any{}, bearer, func(req *http.Request) { *req = *req.WithContext(gone) }).Code
	}()
	time.Sleep(300 * time.Millisecond) // past the checks, at the lock
	cancel()
	release()
	if code := <-done; code == http.StatusOK {
		t.Fatal("request gone: adopted")
	}
	stayLog(t, log, "", 200*time.Millisecond)
	if v := waitUnmanaged(t, r.e, term, func(*terminalUnmanaged) bool { return true }); v.Engine != "claude" {
		t.Fatalf("the CLI was ended: %+v", v)
	}
	r.quit(term)

	// BG186-01: a CLI in another terminal runs the same session too (an Orca
	// pane, another plain terminal): no key, the user's CLI keeps running.
	term, log = r.start(" --session-id " + r.id)
	other, _ := r.start(" --session-id " + r.id)
	otherInfo, err := r.e.s.PTY.Get(other)
	if err != nil {
		t.Fatal(err)
	}
	// The holder named is that CLI itself (BG199-01), also when both
	// terminals' CLIs sit under one claude (the test run inside Claude Code).
	holder, _ := cliProcess(otherInfo, "claude")
	if code, body := r.adopt(term, nil); code != http.StatusConflict || holder == 0 || !strings.Contains(body, "进程 "+strconv.Itoa(holder)) {
		t.Fatalf("held in another terminal (pid %d): %d %s", holder, code, body)
	}
	stayLog(t, log, "", 200*time.Millisecond)
	r.quit(other)
	r.quit(term)

	// An Argo Agent already runs the session: no key, the page is sent there.
	var run terminalView
	r.e.api(http.MethodPost, "/api/sessions/"+r.id+"/resume", map[string]any{"ws": r.ws, "engine": "claude"}, &run)
	term, log = r.start(" --session-id " + r.id)
	if code, body := r.adopt(term, nil); code != http.StatusConflict || !strings.Contains(body, run.ID) {
		t.Fatalf("held by an Argo Agent: %d %s", code, body)
	}
	stayLog(t, log, "", 200*time.Millisecond)
}

// BG138-01: a page submit that arrives while the takeover waits between
// /exit and its Enter does not get in between: the CLI sees "/exit\r", the
// submit is refused (its terminal is about to become an Agent).
func TestAdoptHoldsOffSubmits(t *testing.T) {
	if isolate(t) {
		return
	}
	timing := fastTiming()
	timing.KnownEnterDelay = 500 * time.Millisecond // claude's /exit-to-Enter window
	r := newHandRig(t, timing)
	term, log := r.start(" --session-id " + r.id)
	done := make(chan int)
	go func() { code, _ := r.adopt(term, nil); done <- code }()
	waitLog(t, log, "/exit")
	w := r.e.do(http.MethodPost, "/api/terminals/"+term+"/input", map[string]any{"data": ps + "跑测试" + pe, "submit": true}, bearer)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "正在转为托管") {
		t.Fatalf("submit during the takeover: %d %s", w.Code, w.Body)
	}
	if code := <-done; code != http.StatusOK {
		t.Fatalf("adopt: %d", code)
	}
	if got := r.read(log); got != "/exit\r" {
		t.Fatalf("CLI input: %q", got)
	}
}

// BG133-02: a wrapper typed by hand still runs after its claude exited (its
// next steps): the old terminal is not free to end. BG133-01: a wrapper that
// carries the session's own arguments still holds the session after the CLI
// exited, so the takeover is refused before any key.
func TestAdoptUnderAWrapper(t *testing.T) {
	if isolate(t) {
		return
	}
	r := newHandRig(t, fastTiming())
	claude := filepath.Join(r.bin, "claude")
	plain := filepath.Join(r.bin, "mycc")
	writeExec(t, plain, "#!/bin/sh\n\""+claude+"\" --session-id "+r.id+"\nsleep 30\n")
	carrying := filepath.Join(r.bin, "cc-loop")
	writeExec(t, carrying, "#!/bin/sh\n\""+claude+"\" \"$@\"\nsleep 30\n")
	// The shell reports the typed command, so both are learnt as ways to
	// start claude (unmanagedOf): the wrapper reads as claude too.
	for _, line := range []string{"mycc", "cc-loop --session-id " + r.id} {
		if err := providers.LearnStartupCommand("claude", line); err != nil {
			t.Fatal(err)
		}
	}

	term, log := r.startAs(carrying, " --session-id "+r.id)
	if code, body := r.adopt(term, nil); code != http.StatusConflict || !strings.Contains(body, `"code":"wrapper"`) || !strings.Contains(body, "cc-loop") {
		t.Fatalf("wrapper with the session's arguments: %d %s", code, body)
	}
	stayLog(t, log, "", 200*time.Millisecond)
	r.e.api(http.MethodDelete, "/api/terminals/"+term, nil, nil) // cc-loop would hold the session on

	term, _ = r.startAs(plain, "")
	code, body := r.adopt(term, nil)
	var v adoptView
	if err := json.Unmarshal([]byte(body), &v); code != http.StatusOK || err != nil || v.Agent == nil || v.OldTerminalFree {
		t.Fatalf("adopt under a wrapper: %d %s", code, body)
	}
}
