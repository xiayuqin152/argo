package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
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
	u := func(st state.State) *terminalUnmanaged {
		return &terminalUnmanaged{Engine: "claude", State: string(st), Session: &unmanagedSession{Engine: "claude", ID: "s"}}
	}
	for _, st := range []state.State{state.Working, state.Waiting} {
		if adoptBusy(u(st), &idleScreen) == "" {
			t.Errorf("%s: not busy", st)
		}
	}
	if why := adoptBusy(u(state.Done), &idleScreen); why != "" {
		t.Errorf("done at its prompt: %s", why)
	}
}

// A learned wrapper can identify the engine while its child owns the session.
// Change the in-memory foreground during the submit wait, screen read or delay.
func TestAdoptRechecksForeground(t *testing.T) {
	for _, tc := range []struct {
		name, stage, code string
		change            func(*takeoverForeground)
	}{
		{"plain wrapper", "", "", nil},
		{"direct Codex", "", "", nil},
		{"replacement", "lock", "no_session", func(f *takeoverForeground) {
			f.pid++
			f.agent.identity.PID = f.pid
		}},
		{"PID reused", "lock", "no_session", func(f *takeoverForeground) {
			f.start = "new"
			f.agent.identity.Start = f.start
		}},
		{"new wrapper", "lock", "no_session", func(f *takeoverForeground) { f.agent.ownerStart = "new" }},
		{"unproven binding", "lock", "no_session", func(f *takeoverForeground) { f.agent.identity = terminalAgentIdentity{} }},
		{"session-bearing wrapper", "lock", "wrapper", func(f *takeoverForeground) {
			f.wrapper = providers.ForegroundProcess{PID: 2, Name: "cc-loop"}
			f.agent.identity.PID = f.wrapper.PID // learned during the preflight
		}},
		{"working", "lock", "busy", func(f *takeoverForeground) { f.agent.State = "working" }},
		{"shell during hello", "hello", "no_session", func(f *takeoverForeground) { f.agent = nil }},
		{"shell during screen", "screen", "no_session", func(f *takeoverForeground) { f.agent = nil }},
		{"shell before Enter", "enter", "no_session", func(f *takeoverForeground) { f.agent = nil }},
		{"same CLI new session", "enter", "no_session", func(f *takeoverForeground) {
			f.agent.identity.Session, f.agent.Session.ID = "other", "other"
		}},
		{"same ID new source", "enter", "no_session", func(f *takeoverForeground) { f.agent.Session.Source = "other" }},
		{"same source new file", "enter", "no_session", func(f *takeoverForeground) { f.record.file.Ino++ }},
		{"same file new path", "enter", "no_session", func(f *takeoverForeground) { f.record.path = "other" }},
		{"working before Enter", "enter", "busy", func(f *takeoverForeground) { f.agent.State = "working" }},
		{"waiting before Enter", "enter", "busy", func(f *takeoverForeground) { f.agent.State = "waiting" }},
		{"new inner CLI", "enter", "no_session", func(f *takeoverForeground) { f.pid++ }},
		{"canceled while waiting", "lock", "canceled", nil},
		{"canceled before Enter", "paste", "canceled", nil},
		{"canceled after Enter", "submitted", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := ptyd.Info{ID: "term", PID: 1, Alive: true}
			s := &Server{ctx: t.Context(), submitLocks: map[string]*submitLock{info.ID: {}}}
			engine, prompt, cmd := "claude", "❯ ", "/exit"
			if tc.name == "direct Codex" {
				engine, prompt, cmd = "codex", "› ", "/quit"
			}
			origin := terminalAgentIdentity{Engine: engine, PID: 3, Start: "cli", Started: time.Unix(100, 0), Session: "original"}
			before := terminalUnmanaged{Engine: engine, ownerPID: 2, ownerStart: "wrapper", identity: origin,
				Session: &unmanagedSession{Engine: engine, ID: origin.Session, Source: "source"}}
			if engine == "codex" {
				before.ownerPID, before.ownerStart = origin.PID, origin.Start
			}
			current, session := before, *before.Session
			current.Session = &session
			original := takeoverForeground{agent: &before, record: takeoverRecord{path: "record", file: transcriptID{Ino: 1}}}
			fg := takeoverForeground{agent: &current, record: original.record, pid: origin.PID, start: origin.Start}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			change := func(stage string) {
				if stage != tc.stage {
					return
				}
				if tc.change == nil {
					cancel()
				} else {
					tc.change(&fg)
				}
			}
			old := resumeScreen
			t.Cleanup(func() { resumeScreen = old })
			resumeScreen = func(*Server, string) (ptyd.Screen, error) {
				change("screen")
				return ptyd.Screen{Lines: []string{"", prompt}, CursorX: 2, CursorY: 1}, nil
			}
			read := func(context.Context, ptyd.Info) (takeoverForeground, error) { return fg, nil }
			var keys []string
			write := func(_ context.Context, id string, data []byte, check func() error) (bool, error) {
				if id != info.ID || !s.isAdopting(id) {
					t.Errorf("unguarded write to %q: %q", id, data)
				}
				hello, ack := "hello", "paste"
				if string(data) == "\r" {
					hello, ack = "enter", "submitted"
				}
				change(hello)
				if err := check(); err != nil {
					return false, err
				}
				keys = append(keys, string(data))
				change(ack)
				return true, nil
			}
			w := httptest.NewRecorder()
			r := httptest.NewRequestWithContext(ctx, "POST", "/api/terminals/term/adopt", nil)
			submit := func() bool { return s.submitTakeover(w, r, info, original, exitCommand[engine], read, write) }
			var ok bool
			if tc.stage == "lock" {
				release := s.lockSubmit(info.ID)
				done := make(chan bool, 1)
				go func() { done <- submit() }()
				eventually(t, "takeover waiting for submit", func() bool {
					s.submitMu.Lock()
					defer s.submitMu.Unlock()
					return s.submitLocks[info.ID].waiters == 2
				})
				change("lock")
				release()
				ok = <-done
			} else {
				ok = submit()
			}
			var want []string
			if tc.code == "" {
				want = []string{cmd, "\r"}
			} else if tc.stage == "enter" || tc.stage == "paste" {
				want = []string{cmd}
			}
			if ok != (tc.code == "") || s.isAdopting(info.ID) != ok || !slices.Equal(keys, want) || s.submitLocks[info.ID].waiters != 0 {
				t.Fatalf("ok=%v keys=%q adopting=%v: %s", ok, keys, s.isAdopting(info.ID), w.Body)
			}
			if !ok && tc.code != "canceled" && (w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"`+tc.code+`"`)) {
				t.Fatalf("refusal: %d %s", w.Code, w.Body)
			}
			if len(keys) == 1 && strings.Contains(w.Body.String(), `"notSent":true`) {
				t.Fatalf("lost partial input receipt: %s", w.Body)
			}
		})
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
	holder, _ := cliProcess(otherInfo, "claude", providers.ForegroundProcesses(otherInfo.PID))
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
		wrapper := filepath.Join(r.bin, strings.Fields(line)[0])
		if err := providers.LearnStartupCommand("claude", line, providers.ForegroundProcess{Argv: []string{"/bin/sh", wrapper}}); err != nil {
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

func TestAdoptExternalTerminalHonorsRequestedWS(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, fastTiming())
	fakeAgent(t, e)
	old := adoptExitWait
	adoptExitWait = 2 * time.Second
	t.Cleanup(func() { adoptExitWait = old })

	dirShared := sessionRoot(t, e, "adopt-shared")
	dirDeep := filepath.Join(dirShared, "sub")
	dirOther := sessionRoot(t, e, "adopt-other")
	dirOut := filepath.Join(e.home, "adopt-outside")
	for _, d := range []string{dirDeep, dirOut} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	ws1, err := workspacetest.Create(e.s.WS, "ws1", []workspace.Root{{Path: dirShared, Name: "shared", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	ws2, err := e.s.WS.Create("ws2", ws1.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	wsDeep, err := workspacetest.Create(e.s.WS, "ws-deep", []workspace.Root{{Path: dirDeep, Name: "sub", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	wsOther, err := workspacetest.Create(e.s.WS, "ws-other", []workspace.Root{{Path: dirOther, Name: "other", Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	_ = wsDeep

	idSum := sha256.Sum256([]byte(t.Name()))
	sid := fmt.Sprintf("6a0c6a7e-4444-4000-8000-%012x", idSum[:6])
	transcript := filepath.Join(e.home, ".claude", "projects", providersProjectPath(dirShared), sid+".jsonl")
	write(t, transcript, `{"type":"user","sessionId":"`+sid+`","cwd":"`+dirShared+`","timestamp":"2026-10-31T09:00:00Z","message":{"role":"user","content":"排查问题"}}`+"\n"+
		`{"type":"assistant","sessionId":"`+sid+`","cwd":"`+dirShared+`","timestamp":"2026-10-31T09:00:01Z","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"好"}]}}`+"\n")

	bin := filepath.Join(filepath.Dir(e.home), "bin")
	inLog := filepath.Join(t.TempDir(), "in.log")
	fakeHandClaude(t, filepath.Join(bin, "claude"), inLog)

	var realTerm terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws1.ID, "cwd": dirShared}, &realTerm)
	e.api(http.MethodPost, "/api/terminals/"+realTerm.ID+"/input", map[string]any{
		"data": filepath.Join(bin, "claude") + " --session-id " + sid + "\n",
	}, nil)
	waitUnmanaged(t, e, realTerm.ID, func(u *terminalUnmanaged) bool {
		return u.Engine == "claude" && u.Session != nil
	})
	waitScreen(t, e, realTerm.ID, "❯")
	realInfo, err := e.s.PTY.Get(realTerm.ID)
	if err != nil {
		t.Fatal(err)
	}

	makeExternal := func(id, cwd string) ptyd.Info {
		info := realInfo
		info.ID = id
		info.External = true
		info.WS = ""
		info.Context = ""
		info.CWD = cwd
		info.CwdNow = cwd
		return info
	}
	extTerms := map[string]ptyd.Info{
		"ext-shared": makeExternal("ext-shared", dirShared),
		"ext-deep":   makeExternal("ext-deep", dirDeep),
		"ext-out":    makeExternal("ext-out", dirOut),
	}

	realPTY := e.s.PTY
	t.Cleanup(func() { e.s.PTY = realPTY })
	e.s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
		return &ptyd.Response{OK: true, Version: ptyd.Version, KeyboardGuard: true}
	}, func(req ptyd.Request) ptyd.Response {
		switch req.Op {
		case "get":
			if info, ok := extTerms[req.ID]; ok {
				return ptyd.Response{OK: true, Terminal: &info}
			}
			info, err := realPTY.Get(req.ID)
			if err != nil {
				return ptyd.Response{Error: err.Error()}
			}
			return ptyd.Response{OK: true, Terminal: &info}
		case "screen":
			id := req.ID
			if _, ok := extTerms[id]; ok {
				id = realTerm.ID
			}
			sc, err := realPTY.Screen(id)
			if err != nil {
				return ptyd.Response{Error: err.Error()}
			}
			return ptyd.Response{OK: true, Screen: &sc}
		case "input":
			id := req.ID
			if _, ok := extTerms[id]; ok {
				id = realTerm.ID
			}
			var err error
			if req.Delivery {
				_, err = realPTY.InputDeliveryContext(context.Background(), id, req.Data, nil)
			} else {
				err = realPTY.Input(id, req.Data)
			}
			if err != nil {
				return ptyd.Response{Error: err.Error()}
			}
			return ptyd.Response{OK: true}
		case "create":
			if req.Spec == nil {
				return ptyd.Response{Error: "missing create spec"}
			}
			info, err := realPTY.Create(*req.Spec)
			if err != nil {
				return ptyd.Response{Error: err.Error()}
			}
			return ptyd.Response{OK: true, Terminal: &info}
		case "list":
			list, err := realPTY.List()
			if err != nil {
				return ptyd.Response{Error: err.Error()}
			}
			return ptyd.Response{OK: true, Terminals: list}
		case "attach":
			return ptyd.Response{Error: "attach unsupported in fake pty"}
		default:
			return ptyd.Response{OK: true}
		}
	})

	// Mismatched workspace requests must fail closed before sending any key to the CLI.
	for _, tc := range []struct {
		name   string
		termID string
		wsID   string
	}{
		{"cross-project", "ext-shared", wsOther.ID},
		{"deeper-root-mismatch", "ext-deep", ws2.ID},
		{"outside-all-workspaces", "ext-out", ws2.ID},
		{"owned-terminal-wrong-ws", realTerm.ID, ws2.ID},
	} {
		t.Run("refuse/"+tc.name, func(t *testing.T) {
			w := e.do(http.MethodPost, "/api/terminals/"+tc.termID+"/adopt", map[string]any{
				"ws":      tc.wsID,
				"context": "root:" + dirShared,
			}, bearer)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("%s: status = %d %s, want 400", tc.name, w.Code, w.Body)
			}
			if got, _ := os.ReadFile(inLog); len(got) != 0 {
				t.Fatalf("%s: sent keys to live CLI before rejecting workspace mismatch: %q", tc.name, got)
			}
		})
	}

	// Adopting ext-shared from non-first shared-Project workspace ws2 must bind to ws2, not ws1.
	w := e.do(http.MethodPost, "/api/terminals/ext-shared/adopt", map[string]any{
		"ws":      ws2.ID,
		"context": "root:" + dirShared,
	}, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("adopt ext-shared into ws2: %d %s", w.Code, w.Body)
	}
	var got adoptView
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.WS != ws2.ID || got.Agent == nil || got.Agent.Session != sid {
		t.Fatalf("adopted view = %+v, want WS=%s Session=%s", got, ws2.ID, sid)
	}
	if got.OldTerminalFree {
		t.Fatalf("external terminal reported OldTerminalFree=true: %s", w.Body)
	}
	m, err := store.Manifest(got.Agent.Run)
	if err != nil || m.WorkspaceID != ws2.ID {
		t.Fatalf("adopted manifest = %+v, %v; want WorkspaceID=%s", m, err, ws2.ID)
	}

	// Managed adopted terminal must appear in ws2's listing and NOT in ws1's listing.
	e.s.PTY = realPTY
	var ws1Terms, ws2Terms []terminalView
	e.api(http.MethodGet, "/api/terminals?ws="+ws1.ID, nil, &ws1Terms)
	e.api(http.MethodGet, "/api/terminals?ws="+ws2.ID, nil, &ws2Terms)
	if slices.ContainsFunc(ws1Terms, func(v terminalView) bool { return v.ID == got.ID }) {
		t.Fatalf("adopted managed terminal %s leaked into ws1: %+v", got.ID, ws1Terms)
	}
	if !slices.ContainsFunc(ws2Terms, func(v terminalView) bool { return v.ID == got.ID && v.WS == ws2.ID }) {
		t.Fatalf("adopted managed terminal %s missing from ws2: %+v", got.ID, ws2Terms)
	}
}
