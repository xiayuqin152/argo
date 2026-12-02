package server

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/control"
	"loom/internal/ptyd"
	"loom/internal/workspace"
)

// Get can still say alive just before attach observes the terminal's exit.
// All output and metadata come from the in-process protocol fixture, no PTY.
func TestReadReplayExitDuringAttachOffline(t *testing.T) {
	code := 3
	before := ptyd.Info{ID: "term", Alive: true}
	after := ptyd.Info{ID: "term", Alive: false, ExitCode: &code}
	const output = "finished 中文🙂"
	fake := newFakeSignalPTYD(t, after, before, []byte(output))
	s := &Server{PTY: &ptyd.Client{Socket: fake.ln.Addr().String()}}
	r, _, err := s.readReplay(context.Background(), before.ID, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if r.text() != output || r.mark != int64(len(output)) {
		t.Fatalf("exit before attach: text %q mark %d, want %q mark %d", r.text(), r.mark, output, len(output))
	}
}

func TestTerminalWaitExitDuringAttachOffline(t *testing.T) {
	code := 3
	before := ptyd.Info{ID: "term", Alive: true}
	after := ptyd.Info{ID: "term", Alive: false, ExitCode: &code}
	for _, tc := range []struct {
		pattern string
		met     bool
		reason  string
	}{
		{"finished", true, "text"},
		{"missing", false, "exited"},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			fake := newFakeSignalPTYD(t, after, before, []byte("finished 中文🙂"))
			s := &Server{PTY: &ptyd.Client{Socket: fake.ln.Addr().String()}}
			w := &textWatch{re: regexp.MustCompile(tc.pattern)}
			res, done, err := s.waitCheck(context.Background(), before.ID, "text", w)
			if err != nil {
				t.Fatal(err)
			}
			if !done || res.Met != tc.met || res.Reason != tc.reason || res.State != "exited" || res.ExitCode == nil || *res.ExitCode != code {
				t.Fatalf("exit before attach: done %v result %+v, want met %v reason %s state exited code %d", done, res, tc.met, tc.reason, code)
			}
		})
	}
}

func TestReplayNormalUnicodeSplitsOffline(t *testing.T) {
	const output = "one\n中文🙂\nend\n"
	whole := newReplay(0, []byte(output), false).text()
	for cut := 0; cut <= len(output); cut++ {
		first := newReplay(0, []byte(output[:cut]), true)
		rest := newReplay(first.mark, []byte(output[first.mark:]), false)
		if !utf8.Valid(first.done()) || !utf8.Valid(rest.done()) {
			t.Fatalf("cut %d: mark splits a Unicode character", cut)
		}
		if got := strings.Trim(first.text()+"\n"+rest.text(), "\n"); got != whole {
			t.Fatalf("cut %d: %q, want %q", cut, got, whole)
		}
	}
}

func TestReadReplayLiveAndSinceOffline(t *testing.T) {
	info := ptyd.Info{ID: "term", Alive: true}
	const output = "complete\npartial 中文🙂"
	fake := newFakeSignalPTYD(t, info, info, []byte(output))
	s := &Server{PTY: &ptyd.Client{Socket: fake.ln.Addr().String()}}
	r, _, err := s.readReplay(context.Background(), info.ID, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if r.text() != "complete" || r.mark != int64(len("complete\n")) || string(r.pending()) != "partial 中文🙂" {
		t.Fatalf("live replay: %+v text %q", r, r.text())
	}
	rest, _, err := s.readReplay(context.Background(), info.ID, &r.mark, false)
	if err != nil {
		t.Fatal(err)
	}
	if rest.text() != "partial 中文🙂" || rest.mark != int64(len(output)) {
		t.Fatalf("since replay: %+v text %q", rest, rest.text())
	}
	if got := s.terminalTail(info.ID); got != strings.TrimSuffix(output, "\n") {
		t.Fatalf("handoff lost live unfinished output: %q", got)
	}
}

func TestTerminalIdleStateOffline(t *testing.T) {
	for _, tc := range []struct {
		name  string
		view  terminalView
		state string
		idle  bool
		agent bool
	}{
		{"plain", terminalView{Alive: true}, "running", false, false},
		{"active agent", terminalView{Alive: true, Agent: &terminalAgent{Status: model.Active}}, "active", false, true},
		{"waiting agent", terminalView{Alive: true, Agent: &terminalAgent{Status: model.Waiting}}, "waiting", true, true},
		{"done agent", terminalView{Alive: true, Agent: &terminalAgent{Status: model.Done}}, "done", true, true},
		{"exited overrides idle", terminalView{Agent: &terminalAgent{Status: model.Done}}, "exited", false, true},
		{"manual waiting", terminalView{Alive: true, Unmanaged: &terminalUnmanaged{State: "waiting"}}, "waiting", true, true},
		{"manual working", terminalView{Alive: true, Unmanaged: &terminalUnmanaged{State: "working"}}, "working", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, idle, agent := terminalIdle(tc.view)
			if state != tc.state || idle != tc.idle || agent != tc.agent {
				t.Fatalf("got %s idle=%v agent=%v, want %s idle=%v agent=%v", state, idle, agent, tc.state, tc.idle, tc.agent)
			}
		})
	}
}

func TestTerminalReadWaitBoundsOffline(t *testing.T) {
	s := new(Server)
	for _, lines := range []int{-1, readMaxLines + 1} {
		_, err := s.terminalRead(context.Background(), control.Request{}, TerminalReadParams{Lines: lines})
		if control.ExitCode(err) != control.CodeUsage || !strings.Contains(err.Error(), "--lines") {
			t.Errorf("lines %d: %v", lines, err)
		}
	}
	for _, lines := range []int{1, readDefaultLines, readMaxLines} {
		text, n, truncated := lastLines("one\ntwo", lines, readMaxBytes)
		if lines == 1 {
			if text != "two" || n != 1 || !truncated {
				t.Errorf("lines 1: %q %d %v", text, n, truncated)
			}
		} else if text != "one\ntwo" || n != 2 || truncated {
			t.Errorf("lines %d: %q %d %v", lines, text, n, truncated)
		}
	}
	for _, ms := range []int64{-1, waitMax.Milliseconds() + 1} {
		_, err := s.terminalWait(context.Background(), control.Request{}, TerminalWaitParams{For: "exit", TimeoutMs: ms})
		if control.ExitCode(err) != control.CodeUsage || !strings.Contains(err.Error(), "--timeout") {
			t.Errorf("timeoutMs %d: %v", ms, err)
		}
	}
}

func TestTerminalReadLastLinesEdgeCasesOffline(t *testing.T) {
	for _, tc := range []struct {
		name      string
		text      string
		n, max    int
		wantText  string
		wantLines int
		wantCut   bool
	}{
		{"empty", "", 10, 100, "", 0, false},
		{"empty-n0", "", 0, 100, "", 0, false},
		{"n0-nonempty", "a\nb", 0, 100, "", 0, true},
		{"n-neg-nonempty", "a\nb", -2, 100, "", 0, true},
		{"trailing-newline-n1", "a\n", 1, 100, "", 1, true},
		{"trailing-newline-n2", "a\n", 2, 100, "a\n", 2, false},
		{"only-newline-n1", "\n", 1, 100, "", 1, true},
		{"only-newline-n2", "\n", 2, 100, "\n", 2, false},
		{"leading-newline-n1", "\na", 1, 100, "a", 1, true},
		{"leading-newline-n2", "\na", 2, 100, "\na", 2, false},
		{"single-oversized", "abcdef", 10, 3, "", 0, true},
		{"exact-max-fit", "abc", 1, 4, "abc", 1, false},
		{"one-over-max", "abc", 1, 3, "", 0, true},
		{"multi-line-max-cut", "a\nb\nc", 3, 4, "b\nc", 2, true},
		{"multi-line-both-n-and-max", "a\nb\nc", 2, 4, "b\nc", 2, true},
		{"multi-line-exact-fit", "a\nb\nc", 3, 6, "a\nb\nc", 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotText, gotLines, gotCut := lastLines(tc.text, tc.n, tc.max)
			if gotText != tc.wantText || gotLines != tc.wantLines || gotCut != tc.wantCut {
				t.Fatalf("lastLines(%q, %d, %d) = (%q, %d, %v), want (%q, %d, %v)",
					tc.text, tc.n, tc.max, gotText, gotLines, gotCut, tc.wantText, tc.wantLines, tc.wantCut)
			}
		})
	}
}

func TestTerminalWaitTextWatchCheckedPendingAndGapOffline(t *testing.T) {
	t.Run("initial-ignored-and-checkedPending-fastpath", func(t *testing.T) {
		w := &textWatch{
			re:      regexp.MustCompile(`READY`),
			pos:     10,
			initial: []byte("READY? "),
		}
		// Initial prompt must never match even when unchanged across looks.
		r0 := replay{raw: []byte("READY? "), from: 10, mark: 10}
		if m := w.look(r0); m != "" {
			t.Fatalf("first look matched initial pending: %q", m)
		}
		if m := w.look(r0); m != "" {
			t.Fatalf("second look matched initial pending: %q", m)
		}
		if w.checkedPending {
			t.Fatal("initial pending should not set checkedPending")
		}

		// Non-matching new pending line: look 1 records pending, look 2 checks it and sets checkedPending=true,
		// look 3 takes fast path with checkedPending remaining true.
		r1 := replay{raw: []byte("waiting..."), from: 10, mark: 10}
		if m := w.look(r1); m != "" || w.checkedPending {
			t.Fatalf("look1 on changing pending: m=%q checkedPending=%v", m, w.checkedPending)
		}
		if m := w.look(r1); m != "" || !w.checkedPending {
			t.Fatalf("look2 on stabilized pending: m=%q checkedPending=%v", m, w.checkedPending)
		}
		// Third look with unchanged pending must take fast path without disturbing state.
		if m := w.look(r1); m != "" || !w.checkedPending {
			t.Fatalf("look3 fast path: m=%q checkedPending=%v", m, w.checkedPending)
		}

		// Changing to a matching pending line: look 1 records it, look 2 matches.
		r2 := replay{raw: []byte("READY now"), from: 10, mark: 10}
		if m := w.look(r2); m != "" || w.checkedPending {
			t.Fatalf("look1 on new matching pending should wait for stabilize: m=%q checkedPending=%v", m, w.checkedPending)
		}
		if m := w.look(r2); m != "READY" || !w.checkedPending {
			t.Fatalf("look2 on stabilized matching pending = %q (checkedPending=%v), want READY (true)", m, w.checkedPending)
		}
	})

	t.Run("gap-clears-context", func(t *testing.T) {
		w := &textWatch{re: regexp.MustCompile(`first\nsecond`)}
		// First line populates w.context.
		r1 := newReplay(0, []byte("first\n"), true)
		if m := w.look(r1); m != "" {
			t.Fatalf("unexpected early match: %q", m)
		}
		if string(w.context) != "first\n" {
			t.Fatalf("context = %q, want %q", w.context, "first\n")
		}
		// A gap (r.from != w.pos) must clear w.context so "first\nsecond" does not spuriously match.
		r2 := newReplay(w.pos+100, []byte("second\n"), true)
		if m := w.look(r2); m != "" {
			t.Fatalf("gap failed to clear context, got spurious match %q", m)
		}
		if string(w.context) != "second\n" || w.pos != r2.mark {
			t.Fatalf("after gap: context=%q pos=%d, want %q %d", w.context, w.pos, "second\n", r2.mark)
		}
	})
}

func TestTerminalWaitSkipsGetOffline(t *testing.T) {
	t.Run("skips-get", func(t *testing.T) {
		info := ptyd.Info{ID: "term", Alive: true}
		fake := newFakeSignalPTYD(t, info, info, []byte("hello world\n"))
		s := &Server{PTY: &ptyd.Client{Socket: fake.ln.Addr().String()}}
		w := &textWatch{re: regexp.MustCompile(`world`)}
		res, done, err := s.waitCheck(context.Background(), info.ID, "text", w)
		if err != nil {
			t.Fatal(err)
		}
		if !done || !res.Met || res.Reason != "text" || res.Match != "world" || res.State != "running" {
			t.Fatalf("waitCheck = (%+v, %v), want met text world running", res, done)
		}
		if len(fake.gets) != 0 {
			t.Fatalf("waitCheck with w!=nil called PTY.GetContext %d times, want 0", len(fake.gets))
		}
	})

	t.Run("not-found", func(t *testing.T) {
		dir, err := os.MkdirTemp("", "tw-nf-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		sock := filepath.Join(dir, "nf.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			if _, _, err := ptyd.ReadFrame(conn); err != nil {
				return
			}
			_ = ptyd.WriteJSON(conn, ptyd.Response{OK: true, Version: ptyd.Version, PID: 1})
			_, b, err := ptyd.ReadFrame(conn)
			if err != nil {
				return
			}
			var req ptyd.Request
			_ = json.Unmarshal(b, &req)
			_ = ptyd.WriteJSON(conn, ptyd.Response{OK: false, Error: "terminal not found"})
		}()
		s := &Server{PTY: &ptyd.Client{Socket: sock}}
		w := &textWatch{re: regexp.MustCompile(`anything`)}
		_, _, err = s.waitCheck(context.Background(), "gone-term", "text", w)
		if control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "gone-term") {
			t.Fatalf("terminal_not_found mapped to %v, want errNoTerminal CodeFailed", err)
		}
	})
}

func TestTerminalWaitTimeoutStateOffline(t *testing.T) {
	wsStore := workspace.OpenAt(filepath.Join(t.TempDir(), "ws.json"))
	_, ws, err := wsStore.CreateProject("demo", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	info := ptyd.Info{ID: "term", WS: ws.ID, Alive: true}
	fake := newFakeSignalPTYD(t, info, info, []byte("still running\n"))
	s := &Server{WS: wsStore, PTY: &ptyd.Client{Socket: fake.ln.Addr().String()}}
	for _, tc := range []struct {
		name   string
		params TerminalWaitParams
	}{
		{"exit", TerminalWaitParams{ID: "term", For: "exit", TimeoutMs: 30}},
		{"text", TerminalWaitParams{ID: "term", For: "text", Pattern: "never-matches", TimeoutMs: 30}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := s.terminalWait(context.Background(), control.Request{Terminal: "term"}, tc.params)
			if err != nil {
				t.Fatal(err)
			}
			if res.Met || res.Reason != "timeout" || res.State != "running" {
				t.Fatalf("timeout result = %+v, want met=false reason=timeout state=running", res)
			}
		})
	}
}
