package server

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/control"
	"loom/internal/ptyd"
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
