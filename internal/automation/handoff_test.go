package automation

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// D80 / FT126-01: a command failure reaches an Agent only from that Agent's
// own terminal, or from a block / terminal the user handed off.
func commandEvent(term string, seq int64, run string) Failure {
	ev := failureEvent(Command, fmt.Sprintf("%s:%d", term, seq))
	ev.Terminal, ev.Seq, ev.Run = term, seq, run
	ev.Signature = fmt.Sprintf("sig-%s-%d", term, seq)
	return ev
}

func TestCommandFailuresNeedTheAgentsTerminalOrAHandoff(t *testing.T) {
	f := newFixture(t)
	f.enable(false, true)
	handle := func(ev Failure) {
		t.Helper()
		if err := f.s.HandleFailure(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
	}
	handle(commandEvent("shell", 1, "")) // the user's own shell: nothing
	bad := commandEvent("shell", 2, "")
	bad.Error = errors.New("命令块 shell:2 退出码 1，缓冲中没有输出片段")
	handle(bad)
	if len(f.texts) != 0 || len(f.s.Status().Notices) != 0 {
		t.Fatalf("user shell failure sent %d / noticed %d", len(f.texts), len(f.s.Status().Notices))
	}
	handle(commandEvent("agent-term", 1, "agent-run")) // the Agent's own terminal: to that Agent
	if len(f.runs) != 1 || f.runs[0] != "agent-run" {
		t.Fatalf("agent terminal went to %v", f.runs)
	}
	if _, err := f.s.SetHandoff("shell", 3, true); err != nil {
		t.Fatal(err)
	}
	handle(commandEvent("shell", 3, "")) // the block the user handed off
	handle(commandEvent("shell", 4, "")) // a later block: not handed off
	if len(f.runs) != 2 || f.runs[1] != "owner" {
		t.Fatalf("handed-off block went to %v", f.runs)
	}
	if st := f.s.Handoff("shell"); st.All || len(st.Blocks) != 0 {
		t.Fatalf("one-shot block handoff kept: %+v", st)
	}
	if _, err := f.s.SetHandoff("shell", 0, true); err != nil { // every failure of this terminal
		t.Fatal(err)
	}
	handle(commandEvent("shell", 5, ""))
	handle(commandEvent("shell", 6, ""))
	if len(f.runs) != 4 {
		t.Fatalf("terminal handoff sent %d", len(f.runs))
	}
	if _, err := f.s.SetHandoff("shell", 0, false); err != nil {
		t.Fatal(err)
	}
	handle(commandEvent("shell", 7, ""))
	if len(f.runs) != 4 {
		t.Fatal("handoff off still sends")
	}
	// A handed-off block whose output could not be read: logged, no notice.
	if _, err := f.s.SetHandoff("shell", 8, true); err != nil {
		t.Fatal(err)
	}
	unreadable := commandEvent("shell", 8, "")
	unreadable.Error = errors.New("命令块 shell:8 退出码 1，缓冲中没有输出片段")
	handle(unreadable)
	if len(f.runs) != 4 || len(f.s.Status().Notices) != 0 {
		t.Fatalf("handed-off block error: sent %d, notices %d", len(f.runs), len(f.s.Status().Notices))
	}
	f.restart()
	if _, err := f.s.SetHandoff("shell", 0, true); err != nil {
		t.Fatal(err)
	}
	f.restart()
	if !f.s.Handoff("shell").All {
		t.Fatal("terminal handoff lost across restart")
	}
}

func TestCommandFailureWithoutOneOwnerIsQuiet(t *testing.T) {
	f := newFixture(t)
	f.o.Owners = ownerFunc(func(context.Context, Branch) (string, error) {
		return "", errors.New("分支 feature 有多个负责 Agent")
	})
	f.restart()
	f.enable(false, true)
	if _, err := f.s.SetHandoff("shell", 0, true); err != nil {
		t.Fatal(err)
	}
	if err := f.s.HandleFailure(context.Background(), commandEvent("shell", 1, "")); err != nil {
		t.Fatalf("command owner error must not become a notice: %v", err)
	}
	if len(f.texts) != 0 || len(f.s.doc.Failures) != 0 {
		t.Fatal("missing owner consumed an attempt")
	}
	// The Agent's own terminal does not need the worktree lookup at all.
	if err := f.s.HandleFailure(context.Background(), commandEvent("agent-term", 1, "agent-run")); err != nil {
		t.Fatal(err)
	}
	if len(f.runs) != 1 || f.runs[0] != "agent-run" {
		t.Fatalf("the Agent's own failure was lost to an ambiguous worktree: %v", f.runs)
	}
	// MR checks and SCM keep their explicit error.
	if err := f.s.HandleFailure(context.Background(), failureEvent(MRCheck, "1")); err == nil || !strings.Contains(err.Error(), "多个") {
		t.Fatal(err)
	}
}

func TestHandoffValidationAndBounds(t *testing.T) {
	f := newFixture(t)
	for _, id := range []string{"", "a b", "../x", strings.Repeat("x", 65), "t\x00"} {
		if _, err := f.s.SetHandoff(id, 0, true); err == nil {
			t.Fatalf("accepted terminal %q", id)
		}
	}
	if _, err := f.s.SetHandoff("t", -1, true); err == nil {
		t.Fatal("accepted negative seq")
	}
	for i := range maxHandoffBlocks + 5 {
		if _, err := f.s.SetHandoff("t", int64(i+1), true); err != nil {
			t.Fatal(err)
		}
	}
	if st := f.s.Handoff("t"); len(st.Blocks) != maxHandoffBlocks || st.Blocks[0] != 6 {
		t.Fatalf("blocks not bounded to the newest %d: %v", maxHandoffBlocks, st.Blocks)
	}
	for i := range maxHandoffTerminals + 3 {
		if _, err := f.s.SetHandoff(fmt.Sprintf("term-%d", i), 0, true); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.s.doc.Handoffs) != maxHandoffTerminals || f.s.Handoff("term-0").All || !f.s.Handoff(fmt.Sprintf("term-%d", maxHandoffTerminals+2)).All {
		t.Fatalf("terminals not bounded to the newest %d: %d", maxHandoffTerminals, len(f.s.doc.Handoffs))
	}
}

func TestHandoffHTTP(t *testing.T) {
	f := newFixture(t)
	srv := serveTest(t, f.s)
	do := func(method, query, body string, authed bool, origin string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+"/api/automation/handoff"+query, strings.NewReader(body))
		if authed {
			req.Header.Set("Authorization", "Bearer "+strings.Repeat("a", 64))
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	if code, _ := do("GET", "?terminal=t", "", false, ""); code != 401 {
		t.Fatal(code)
	}
	if code, _ := do("PUT", "", `{"terminal":"t","on":true}`, true, "http://foreign.invalid"); code != 403 {
		t.Fatal(code)
	}
	for _, body := range []string{`{}`, `{"terminal":"t"}`, `{"terminal":"t","on":"yes"}`, `{"terminal":"t","on":true,"x":1}`, `{"terminal":"a b","on":true}`, `{"terminal":"t","seq":-2,"on":true}`, strings.Repeat("x", 2000)} {
		if code, _ := do("PUT", "", body, true, srv.URL); code != 400 {
			t.Fatalf("%.60s: %d", body, code)
		}
	}
	f.enable(false, true)
	if err := f.s.HandleFailure(context.Background(), commandEvent("t", 7, "")); err != nil {
		t.Fatal(err)
	}
	if code, body := do("PUT", "", `{"terminal":"t","seq":7,"on":true}`, true, srv.URL); code != 200 || !strings.Contains(body, `"forwarded":"sent"`) {
		t.Fatalf("already failed: %d %s", code, body)
	}
	if code, body := do("PUT", "", `{"terminal":"t","seq":9,"on":true}`, true, srv.URL); code != 200 || !strings.Contains(body, `"blocks":[9]`) || strings.Contains(body, "forwarded") {
		t.Fatalf("%d %s", code, body)
	}
	if code, body := do("GET", "?terminal=t", "", true, ""); code != 200 || !strings.Contains(body, `"all":false`) || !strings.Contains(body, `"blocks":[9]`) {
		t.Fatalf("%d %s", code, body)
	}
	if code, _ := do("GET", "?terminal=a%20b", "", true, ""); code != 400 {
		t.Fatal(code)
	}
}

// BG184-01: the block failed while its menu was open (or before the PUT came
// in), so its failure was already dropped as not handed off. Handing it off
// then sends that failure at once instead of waiting for one that never comes.
func TestHandoffOfAnAlreadyFailedBlockSendsItNow(t *testing.T) {
	f := newFixture(t)
	f.enable(false, true)
	if err := f.s.HandleFailure(context.Background(), commandEvent("shell", 3, "")); err != nil {
		t.Fatal(err)
	}
	if len(f.texts) != 0 {
		t.Fatal("not handed off yet")
	}
	st, err := f.s.SetHandoff("shell", 3, true)
	if err != nil || st.Forwarded != "sent" || len(st.Blocks) != 0 {
		t.Fatalf("handing off a failed block: %+v %v", st, err)
	}
	if len(f.runs) != 1 || f.runs[0] != "owner" {
		t.Fatalf("sent to %v", f.runs)
	}
	if st, _ := f.s.SetHandoff("shell", 3, true); st.Forwarded != "" || len(f.runs) != 1 {
		t.Fatalf("sent twice: %+v %v", st, f.runs)
	}
	f.s.SetHandoff("shell", 3, false)
	// Without one owner the failure stays on its block, and the page is told.
	f.o.Owners = ownerFunc(func(context.Context, Branch) (string, error) { return "", errors.New("没有负责 Agent") })
	f.restart()
	f.enable(false, true)
	if err := f.s.HandleFailure(context.Background(), commandEvent("shell", 4, "")); err != nil {
		t.Fatal(err)
	}
	if st, _ := f.s.SetHandoff("shell", 4, true); st.Forwarded != "no-owner" || len(st.Blocks) != 0 {
		t.Fatalf("no owner: %+v", st)
	}
	// A block still running is only recorded; whole-terminal handoffs never send old failures.
	if err := f.s.HandleFailure(context.Background(), commandEvent("shell", 5, "")); err != nil {
		t.Fatal(err)
	}
	if st, _ := f.s.SetHandoff("shell", 0, true); st.Forwarded != "" {
		t.Fatalf("terminal handoff sent an old failure: %+v", st)
	}
	if st, _ := f.s.SetHandoff("shell", 9, true); st.Forwarded != "" || len(st.Blocks) != 1 {
		t.Fatalf("running block: %+v", st)
	}
}

func TestDroppedFailuresAreBounded(t *testing.T) {
	f := newFixture(t)
	f.enable(false, true)
	for i := range maxDropped + 5 {
		if err := f.s.HandleFailure(context.Background(), commandEvent("shell", int64(i+1), "")); err != nil {
			t.Fatal(err)
		}
	}
	if st, _ := f.s.SetHandoff("shell", 1, true); st.Forwarded != "" {
		t.Fatal("the oldest dropped failure was kept beyond the bound")
	}
	if st, _ := f.s.SetHandoff("shell", int64(maxDropped+5), true); st.Forwarded != "sent" {
		t.Fatalf("the newest dropped failure: %+v", st)
	}
}

// BG208-01: a failure with nothing to send (no output, no command text, no
// branch) is kept like any dropped one, so a late handoff says so instead of
// recording a seq that can never be sent.
func TestHandoffOfAFailureWithNothingToSendSaysWhy(t *testing.T) {
	f := newFixture(t)
	f.enable(false, true)
	ev := commandEvent("shell", 3, "")
	ev.Error = errors.New("命令块 shell:3 退出码 1，缓冲中没有输出片段")
	if err := f.s.HandleFailure(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	st, err := f.s.SetHandoff("shell", 3, true)
	if err != nil || st.Forwarded != "error" || !strings.Contains(st.Reason, "没有输出片段") || len(st.Blocks) != 0 {
		t.Fatalf("handing off a failure with nothing to send: %+v %v", st, err)
	}
	if len(f.texts) != 0 || len(f.s.Status().Notices) != 0 {
		t.Fatal("sent or noticed")
	}
}

// Through the subscription (round-7 gap): a command source's observation
// error for the user's own shell is not a notice either (D80), and is kept
// for a late handoff (BG208-01).
func TestCommandObservationErrorsFromTheSourceAreQuiet(t *testing.T) {
	f := newFixture(t)
	f.enable(false, true)
	ev := commandEvent("shell", 6, "")
	ev.Error = errors.New("命令块 shell:6 退出码 1，缓冲中没有输出片段")
	var src *failureSource
	for _, s := range f.failures {
		if s.kind == Command {
			src = s
		}
	}
	src.ch <- ev
	dk := droppedKey("shell", 6)
	dropped := false
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		f.s.mu.Lock()
		_, dropped = f.s.dropped.evs[dk]
		f.s.mu.Unlock()
		if dropped {
			break
		}
	}
	if !dropped {
		t.Fatalf("the source's error never reached dropped failures (notices %+v)", f.s.Status().Notices)
	}
	st, err := f.s.SetHandoff("shell", 6, true)
	if err != nil || st.Forwarded != "error" {
		t.Fatalf("late handoff: %+v %v (notices %+v)", st, err, f.s.Status().Notices)
	}
	if len(f.s.Status().Notices) != 0 {
		t.Fatalf("noticed: %+v", f.s.Status().Notices)
	}
}
