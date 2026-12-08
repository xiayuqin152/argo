package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/ptyd"
	"loom/internal/redact"
)

// readTerm starts a terminal in ws running a shell script; echo is off so
// the test's own input never shows up in the output.
func readTerm(t *testing.T, e *env, ws, script string) string {
	t.Helper()
	info, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: e.home, Command: []string{"/bin/sh", "-c", "stty -echo; " + script}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.s.PTY.Kill(info.ID) })
	return info.ID
}

// readUntil reads id as caller until the text contains want.
func readUntil(t *testing.T, e *env, caller control.Request, p TerminalReadParams, want string) TerminalReadText {
	t.Helper()
	var res TerminalReadText
	var err error
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if res, err = e.s.terminalRead(context.Background(), caller, p); err == nil && strings.Contains(res.Text, want) {
			return res
		}
	}
	t.Fatalf("read %+v never showed %q: %+v %v", p, want, res, err)
	return res
}

func refusalOf(err error) string {
	var ce *control.Error
	if errors.As(err, &ce) {
		return ce.Msg
	}
	return ""
}

// Only the caller's workspace is readable: the caller is its run (manifest
// workspace) or its terminal, both must agree, and an unknown id gets the
// same refusal as another workspace's terminal.
func TestTerminalReadScope(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	wsA, wsB := e.workspace(a), e.workspace(b)
	self := readTerm(t, e, wsA, "exec sleep 60")
	peer := readTerm(t, e, wsA, "echo peer-out; exec sleep 60")
	other := readTerm(t, e, wsB, "echo other-out; exec sleep 60")
	run := model.Manifest{Version: 1, ID: "read-scope-run", Created: time.Now(), CWD: e.home, WorkspaceID: wsA, Profile: model.Profile{Name: "Fake", Command: "fake", Engine: "claude"}}
	if err := store.Create(run); err != nil {
		t.Fatal(err)
	}
	readUntil(t, e, control.Request{Terminal: self}, TerminalReadParams{ID: peer}, "peer-out")

	cases := []struct {
		name   string
		caller control.Request
		target string
		ok     bool
	}{
		{"terminal caller, same workspace", control.Request{Terminal: self}, peer, true},
		{"run caller, same workspace", control.Request{Run: run.ID}, peer, true},
		{"other workspace", control.Request{Terminal: self}, other, false},
		{"unknown id", control.Request{Terminal: self}, "t-nobody", false},
		{"no caller", control.Request{}, peer, false},
		{"run and terminal disagree", control.Request{Run: run.ID, Terminal: other}, other, false},
		{"unknown run", control.Request{Run: "20990101-000000-deadbeef"}, peer, false},
	}
	for _, c := range cases {
		res, err := e.s.terminalRead(context.Background(), c.caller, TerminalReadParams{ID: c.target})
		if c.ok {
			if err != nil || !strings.Contains(res.Text, "peer-out") {
				t.Errorf("%s: %+v %v", c.name, res, err)
			}
			continue
		}
		if msg := refusalOf(err); !strings.HasPrefix(msg, "拒绝访问") || strings.Contains(res.Text, "out") {
			t.Errorf("%s: want a refusal, got %+v %v", c.name, res, err)
		}
		// The same refusals guard wait.
		if _, err := e.s.terminalWait(context.Background(), c.caller, TerminalWaitParams{ID: c.target, For: "exit", TimeoutMs: 1}); !strings.HasPrefix(refusalOf(err), "拒绝访问") {
			t.Errorf("%s: wait not refused: %v", c.name, err)
		}
	}
	_, errOther := e.s.terminalRead(context.Background(), control.Request{Terminal: self}, TerminalReadParams{ID: other})
	_, errNone := e.s.terminalRead(context.Background(), control.Request{Terminal: self}, TerminalReadParams{ID: "t-nobody"})
	if strings.ReplaceAll(refusalOf(errOther), other, "X") != strings.ReplaceAll(refusalOf(errNone), "t-nobody", "X") {
		t.Errorf("another workspace's terminal is distinguishable: %q vs %q", refusalOf(errOther), refusalOf(errNone))
	}

	list, err := e.s.terminalReadList(context.Background(), control.Request{Terminal: self})
	if err != nil || list.WS != wsA || len(list.Terminals) != 2 {
		t.Fatalf("list: %+v %v", list, err)
	}
	for _, row := range list.Terminals {
		if row.ID == other || row.Self != (row.ID == self) || row.Status != "running" || !row.Alive {
			t.Errorf("list row %+v", row)
		}
	}
	// Outside a terminal the refusal says where to run it; this command has
	// no --workspace to pass (the shared rule's hint).
	if _, err := e.s.terminalReadList(context.Background(), control.Request{}); !strings.Contains(refusalOf(err), "LOOM_TERMINAL_ID") {
		t.Errorf("list without a caller: %v", err)
	}
}

// Text is masked as a whole before its tail is kept: a --lines cut inside a
// PEM block must not leave the key body behind its (cut-off) header. The
// screen read is masked too.
func TestTerminalReadMasksBeforeClipping(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	caller := control.Request{Terminal: readTerm(t, e, ws, "exec sleep 60")}
	id := readTerm(t, e, ws, `printf 'api_key=sk-AAAAAAAAAAAAAAAAAAAAAAAA\n-----BEGIN RSA PRIVATE KEY-----\nMIIEbodyone\nMIIEbodytwo\n-----END RSA PRIVATE KEY-----\ntail\n'; exec sleep 60`)
	readUntil(t, e, caller, TerminalReadParams{ID: id}, "tail")
	for _, p := range []TerminalReadParams{{ID: id, Lines: 3}, {ID: id}, {ID: id, Screen: true}} {
		res, err := e.s.terminalRead(context.Background(), caller, p)
		if err != nil || !strings.Contains(res.Text, "tail") || !strings.Contains(res.Text, "***") {
			t.Fatalf("%+v: %+v %v", p, res, err)
		}
		for _, secret := range []string{"sk-AAAA", "MIIEbody"} {
			if strings.Contains(res.Text, secret) {
				t.Errorf("%+v leaked %q: %q", p, secret, res.Text)
			}
		}
	}
	if res, _ := e.s.terminalRead(context.Background(), caller, TerminalReadParams{ID: id, Lines: 2}); res.Lines != 2 || !res.Truncated {
		t.Errorf("--lines 2: %+v", res)
	}
}

// A mark never splits a line the program is still writing (BG223-01): the
// token cut below by the program's pause comes back whole, and masked, in
// the next --since read. A mark that left the buffer is reported as a gap.
func TestTerminalReadSinceMark(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	caller := control.Request{Terminal: readTerm(t, e, ws, "exec sleep 60")}
	id := readTerm(t, e, ws, `printf 'one\nGITHUB_TOKEN=ghp_abcdefghij'; read x; printf 'klmnopqrstuvwxyz0123456789 中\ntwo\n'; exec sleep 60`)
	first := readUntil(t, e, caller, TerminalReadParams{ID: id}, "one")
	if first.Mark == nil || first.Text != "one" || first.Gap {
		t.Fatalf("first read: %+v", first)
	}
	if err := e.s.PTY.Input(id, []byte("\n")); err != nil {
		t.Fatal(err)
	}
	next := readUntil(t, e, caller, TerminalReadParams{ID: id, Since: first.Mark}, "two")
	if next.Text != "GITHUB_TOKEN=*** 中\ntwo" || *next.Mark <= *first.Mark {
		t.Fatalf("since read: %q mark %v (first %v)", next.Text, *next.Mark, *first.Mark)
	}

	big := readTerm(t, e, ws, fmt.Sprintf(`head -c %d /dev/zero | tr '\0' a; echo; echo big-end; exec sleep 60`, ptyd.ReplaySize+256<<10))
	zero := int64(0)
	if res := readUntil(t, e, caller, TerminalReadParams{ID: big, Since: &zero}, "big-end"); !res.Gap {
		t.Errorf("mark 0 after >ReplaySize: no gap: %+v", res.Gap)
	}
}

// A lone BEGIN line from a live terminal (BG263-01) does not hold the lines
// after it back, and the masked BEGIN line does not hide them.
func TestTerminalReadLonePEMBegin(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	caller := control.Request{Terminal: readTerm(t, e, ws, "exec sleep 60")}
	id := readTerm(t, e, ws, `printf 'x.go:28: -----BEGIN RSA PRIVATE KEY-----\nPASS\n'; exec sleep 60`)
	zero := int64(0)
	if res := readUntil(t, e, caller, TerminalReadParams{ID: id, Since: &zero}, "PASS"); res.Text != "x.go:28: -----BEGIN PRIVATE KEY----- ***\nPASS" {
		t.Errorf("read: %q", res.Text)
	}
}

// Two --since reads joined, each masked, are the whole output masked
// (BG223-01), wherever the program paused when the first read was taken.
func TestReplaySplitMasksWhole(t *testing.T) {
	for name, out := range map[string]string{
		"github token":   "one\nexport GITHUB_TOKEN=ghp_abcdefghijklmnopqrstuvwxyz0123456789\nend\n",
		"jwt":            "one\nid eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4fwpM\nend\n",
		"pem block":      "one\n-----BEGIN RSA PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7VJTUt9Us8cKj\nMzEmHjm4gKlbBkO6Zo1qyRrTvNlpAzwEoq8WrPiTXqHkWxW9Sg2sEMWbGfZRtCnD\nAB==\n-----END RSA PRIVATE KEY-----\nend\n",
		"lone pem begin": "one\n-----BEGIN RSA PRIVATE KEY-----\nPASS\nend\n",
	} {
		whole := redact.Text(newReplay(0, []byte(out), false).text())
		for k := range len(out) + 1 {
			first := newReplay(0, []byte(out[:k]), true)
			rest := newReplay(first.mark, []byte(out[first.mark:]), false)
			if got := strings.Trim(redact.Text(first.text())+"\n"+redact.Text(rest.text()), "\n"); got != whole {
				t.Fatalf("%s cut at %d (mark %d): %q, want %q", name, k, first.mark, got, whole)
			}
		}
	}
	// A line that never ends does not hold the mark forever.
	long := strings.Repeat("a", maxPendingLine+1)
	if r := newReplay(0, []byte(long), true); r.mark != int64(len(long)) {
		t.Errorf("unended %d-byte line: mark %d", len(long), r.mark)
	}
}

// Where a live terminal's mark stays (BG263-01): before a key block whose
// end has not come yet, not before a lone BEGIN line. cut drops the last
// bytes of a multibyte character, as a chunk boundary does.
func TestReplayHoldsPEM(t *testing.T) {
	const hdr, key = "-----BEGIN RSA PRIVATE KEY-----\r\n", "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7VJTUt9Us8cKj\r\n"
	for _, c := range []struct {
		name, in string
		cut      int
		done     string
	}{
		{"lone BEGIN then a short line", "x\r\n" + hdr + "PASS\r\n", 0, "x\r\n" + hdr + "PASS\r\n"},
		{"lone BEGIN then a prompt", "x\r\n" + hdr + "$ ", 0, "x\r\n" + hdr},
		{"BEGIN is the last line", "x\r\n" + hdr, 0, "x\r\n"},
		{"body still coming", "x\r\n" + hdr + key + "MIIEv", 0, "x\r\n"},
		{"body then its short last line", "x\r\n" + hdr + key + "AB==\r\n", 0, "x\r\n"},
		{"short last line, then other output", "x\r\n" + hdr + key + "AB==\r\n$ ", 0, "x\r\n" + hdr + key + "AB==\r\n"},
		{"multibyte character cut after BEGIN", "x\r\n" + hdr + "中", 1, "x\r\n"},
		{"multibyte character cut after the body", "x\r\n" + hdr + key + "中", 2, "x\r\n"},
		{"multibyte line after BEGIN", "x\r\n" + hdr + "中文\r\n", 0, "x\r\n" + hdr + "中文\r\n"},
		{"END line still being written", "x\r\n" + hdr + key + "AB==\r\n-----END RSA PRIVATE KEY-----\r", 0, "x\r\n"},
		{"ended block", "x\r\n" + hdr + key + "-----END RSA PRIVATE KEY-----\r\n", 0, "x\r\n" + hdr + key + "-----END RSA PRIVATE KEY-----\r\n"},
	} {
		in := []byte(c.in)
		if got := string(newReplay(0, in[:len(in)-c.cut], true).done()); got != c.done {
			t.Errorf("%s: done %q, want %q", c.name, got, c.done)
		}
	}
	// An unended block holds the mark for a key's size, not more.
	begin, line := "-----BEGIN PRIVATE KEY-----\n", strings.Repeat("A", 64)+"\n"
	block := begin + strings.Repeat(line, (maxPendingBlock-len(begin))/len(line))
	if r := newReplay(0, []byte(block), true); r.mark != 0 {
		t.Errorf("%d-byte block: mark %d, want 0", len(block), r.mark)
	}
	block += line
	if r := newReplay(0, []byte(block), true); r.mark != int64(len(block)) {
		t.Errorf("%d-byte block: mark %d, want %d", len(block), r.mark, len(block))
	}
}

// A text wait looks only at the output after its last look (BG223-02) and
// still matches a line, or lines, that came in two looks; an unfinished line
// counts once it stops changing, except the one there when the wait started.
func TestTextWatch(t *testing.T) {
	type look struct {
		from  int64 // where ptyd's replay starts: w.pos, or later after a gap
		raw   string
		match string
		pos   int64 // where the next look reads from
	}
	for _, c := range []struct {
		name    string
		pattern string
		initial string
		looks   []look
	}{
		{"line split over two looks", `RESULT: \w+ ok`, "", []look{
			{0, "build\nRESULT: pa", "", 6},
			{6, "RESULT: pass ok\n", "RESULT: pass ok", 22},
		}},
		{"lines in two looks", `step1\nstep2`, "", []look{
			{0, "step1\n", "", 6},
			{6, "step2\n", "step1\nstep2", 12},
		}},
		{"a gap drops the lines before", `step1\nstep2`, "", []look{
			{0, "step1\n", "", 6},
			{50, "step2\n", "", 56},
		}},
		{"prompt that stopped changing", `Continue\?`, "", []look{
			{0, "Continue? ", "", 0},
			{0, "Continue? ", "Continue?", 0},
		}},
		{"prompt there when the wait started", `Continue\?`, "Continue? ", []look{
			{0, "Continue? ", "", 0},
			{0, "Continue? ", "", 0},
			{0, "Continue? y\nContinue? ", "Continue?", 12},
		}},
		{"secret matched masked only", `ghp_\w+`, "", []look{
			{0, "t ghp_abcdefghij", "", 0},
			{0, "t ghp_abcdefghijklmnopqrstuvwxyz\n", "", 33},
		}},
	} {
		w := &textWatch{re: regexp.MustCompile(c.pattern), initial: []byte(c.initial)}
		for i, l := range c.looks {
			if m := w.look(newReplay(l.from, []byte(l.raw), true)); m != l.match || w.pos != l.pos {
				t.Errorf("%s, look %d: match %q pos %d, want %q %d", c.name, i, m, w.pos, l.match, l.pos)
			}
		}
	}
}

func TestCompletePrefix(t *testing.T) {
	for _, c := range []struct {
		in   string
		want int
	}{
		{"abc", 3},
		{"a\xe4\xb8\xad", 4},           // whole 中
		{"a\xe4\xb8", 1},               // 中 still being written
		{"a\xe4", 1},                   // its first byte only
		{"a\x1b[31", 1},                // CSI without its final byte
		{"a\x1b[31mb", 7},              // whole CSI
		{"a\x1b]0;title", 1},           // OSC without BEL / ST
		{"a\x1b]0;title\x07b", 12},     // whole OSC
		{"a\x1b]0;t\x1b\\b", 9},        // OSC ended by ST
		{"a\x1b", 1},                   // lone ESC
		{"a\x1b(", 1},                  // charset designator without its byte
		{"a\x1b(Bb", 5},                // whole designator
		{"\x1b[1m\xe4\xb8\xad\xe6", 7}, // CSI kept, trailing partial rune cut
	} {
		if got := completePrefix([]byte(c.in)); got != c.want {
			t.Errorf("completePrefix(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

// wait returns on the first look that meets its condition; the condition can
// change after the wait started (the input below makes the script go on).
func TestTerminalWait(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	caller := control.Request{Terminal: readTerm(t, e, ws, "exec sleep 60")}
	cases := []struct {
		name, script string
		before       string // output there before the wait starts
		p            TerminalWaitParams
		met          bool
		reason       string
		match        string
		exit         int
	}{
		{"exit after input", "echo started; read x; exit 3", "started", TerminalWaitParams{For: "exit"}, true, "exit", "", 3},
		{"text after the wait starts", "echo READY old; read x; echo READY new; exec sleep 60", "READY old", TerminalWaitParams{For: "text", Pattern: `READY \w+`}, true, "text", "READY new", -1},
		{"text matched after masking only", "echo ok; read x; echo token=abcdef123456; exec sleep 60", "ok", TerminalWaitParams{For: "text", Pattern: "abcdef123456", TimeoutMs: 1500}, false, "timeout", "", -1},
		{"terminal ends before the text", "echo ok; read x; exit 0", "ok", TerminalWaitParams{For: "text", Pattern: "never"}, false, "exited", "", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			id := readTerm(t, e, ws, c.script)
			readUntil(t, e, caller, TerminalReadParams{ID: id}, c.before)
			c.p.ID = id
			done := make(chan TerminalWaitResult, 1)
			go func() {
				res, err := e.s.terminalWait(context.Background(), caller, c.p)
				if err != nil {
					t.Error(err)
				}
				done <- res
			}()
			time.Sleep(3 * waitPoll / 2) // at least one look before the change
			select {
			case res := <-done:
				t.Fatalf("returned before the change: %+v", res)
			default:
			}
			if err := e.s.PTY.Input(id, []byte("\n")); err != nil {
				t.Fatal(err)
			}
			var res TerminalWaitResult
			select {
			case res = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("wait did not return")
			}
			if res.Met != c.met || res.Reason != c.reason || res.Match != c.match {
				t.Fatalf("result %+v", res)
			}
			if c.exit >= 0 && (res.ExitCode == nil || *res.ExitCode != c.exit) {
				t.Fatalf("exit code %+v", res)
			}
		})
	}
}

// A wait ends with an error, not a hang, when the terminal is closed or the
// CLI goes away mid-wait; bad arguments are usage errors before any wait.
func TestTerminalWaitFailures(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	caller := control.Request{Terminal: readTerm(t, e, ws, "exec sleep 60")}
	plain := readTerm(t, e, ws, "exec sleep 60")
	five := int64(5)
	for _, p := range []TerminalWaitParams{
		{ID: plain, For: "idle"}, // no Agent in it
		{ID: plain, For: "bogus"},
		{ID: plain, For: "text"},
		{ID: plain, For: "text", Pattern: "("},
		{ID: plain, For: "exit", Since: &five},
		{ID: plain, For: "exit", TimeoutMs: int64(waitMax/time.Millisecond) + 1},
	} {
		var ce *control.Error
		if _, err := e.s.terminalWait(context.Background(), caller, p); !errors.As(err, &ce) || ce.Code != control.CodeUsage {
			t.Errorf("%+v: want a usage error, got %v", p, err)
		}
	}

	closed := readTerm(t, e, ws, "exec sleep 60")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errs := make(chan error, 2)
	go func() {
		_, err := e.s.terminalWait(context.Background(), caller, TerminalWaitParams{ID: closed, For: "exit"})
		errs <- err
	}()
	go func() {
		_, err := e.s.terminalWait(ctx, caller, TerminalWaitParams{ID: plain, For: "text", Pattern: "x"})
		errs <- err
	}()
	time.Sleep(waitPoll)
	e.s.PTY.Kill(closed)
	cancel()
	for range 2 {
		select {
		case err := <-errs:
			if err == nil {
				t.Error("wait ended without an error")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("wait hung")
		}
	}
}

// --for idle follows the Agent state machine: an Agent that is working is
// not idle whatever its screen shows; its Stop (turn done) ends the wait.
func TestTerminalWaitIdleFollowsAgentState(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, fastTiming())
	a, _ := e.repos()
	ws := e.workspace(a)
	m := model.Manifest{Version: 1, ID: "read-idle-run", Created: time.Now(), CWD: e.home, WorkspaceID: ws, RootSessionID: "root", Profile: model.Profile{Name: "Fake", Command: "fake", Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	var events []byte
	hook := func(event string) {
		t.Helper()
		line, _ := json.Marshal(providers.HookEvent{Event: event, Received: time.Now().UTC(), SessionID: "root"})
		events = append(events, append(line, '\n')...)
		if err := store.WriteFile(m.ID, "events.jsonl", events); err != nil {
			t.Fatal(err)
		}
	}
	hook("UserPromptSubmit")
	meta, _ := json.Marshal(agentMeta{Run: m.ID, Profile: "Fake", Engine: "claude"})
	info, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: e.home, Command: []string{"/bin/sh", "-c", "echo '> ready for input'; exec sleep 60"}, Agent: meta, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.s.PTY.Kill(info.ID) })
	caller := control.Request{Run: m.ID}
	done := make(chan TerminalWaitResult, 1)
	go func() {
		res, err := e.s.terminalWait(context.Background(), caller, TerminalWaitParams{ID: info.ID, For: "idle"})
		if err != nil {
			t.Error(err)
		}
		done <- res
	}()
	select {
	case res := <-done:
		t.Fatalf("a working Agent counted as idle: %+v", res)
	case <-time.After(2 * time.Second):
	}
	hook("Stop")
	select {
	case res := <-done:
		if !res.Met || res.Reason != "idle" || res.State != string(model.Done) {
			t.Fatalf("result %+v", res)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not end the wait")
	}
	list, err := e.s.terminalReadList(context.Background(), caller)
	if err != nil || len(list.Terminals) != 1 || list.Terminals[0].CLI != "Fake" || list.Terminals[0].Status != "done" {
		t.Fatalf("list: %+v %v", list, err)
	}
}
