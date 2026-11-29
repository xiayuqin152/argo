package server

import (
	"testing"
	"time"

	"loom/internal/agent/state"
	"loom/internal/ptyd"
)

func TestGenericTerminalState(t *testing.T) {
	t.Parallel()
	now := time.Now()
	// Notification without newer input means "needs you".
	if s := genericTerminalState(ptyd.Info{OutputAt: now.Add(-time.Second), NotifyAt: now}, termSignals{}, now); s.State != state.Waiting || s.Attention != 5 {
		t.Fatalf("notify: %+v", s)
	}
	// The user typed afterwards: the request was answered.
	if s := genericTerminalState(ptyd.Info{OutputAt: now.Add(-time.Minute), NotifyAt: now.Add(-time.Minute), InputAt: now}, termSignals{}, now); s.State != state.Done || s.StateText != "空闲" {
		t.Fatalf("after input: %+v", s)
	}
	// Recent output or a title change is activity.
	if s := genericTerminalState(ptyd.Info{OutputAt: now.Add(-time.Second)}, termSignals{}, now); s.State != state.Working || s.Attention != 1 {
		t.Fatalf("output: %+v", s)
	}
	if s := genericTerminalState(ptyd.Info{OutputAt: now.Add(-time.Minute), TitleAt: now.Add(-time.Second)}, termSignals{}, now); s.State != state.Working {
		t.Fatalf("title: %+v", s)
	}
	// Silence is idle, not a completion.
	if s := genericTerminalState(ptyd.Info{OutputAt: now.Add(-time.Minute)}, termSignals{}, now); s.State != state.Done || s.StateText != "空闲" {
		t.Fatalf("silence: %+v", s)
	}
	// BEL is a completion signal.
	if s := genericTerminalState(ptyd.Info{OutputAt: now.Add(-time.Minute), BellAt: now}, termSignals{}, now); s.State != state.Done || s.StateText != "已完成" {
		t.Fatalf("bell: %+v", s)
	}
	// No signal yet stays unknown, never a fake idle.
	if s := genericTerminalState(ptyd.Info{}, termSignals{}, now); s.State != "" || s.StateText != "" {
		t.Fatalf("empty: %+v", s)
	}
}

// UX-C01: the CLI's own OSC 7501 report wins over the generic guesses, and
// what loomd read from the stream replaces ptyd's notifyAt (an older ptyd
// records OSC 9;4 progress there).
func TestGenericTerminalStateProgramStatus(t *testing.T) {
	t.Parallel()
	now := time.Now()
	at := now.Add(-2 * time.Second)
	// Output a moment ago would say 运行中; a BEL would say 已完成.
	busy := ptyd.Info{OutputAt: now.Add(-time.Second), BellAt: now.Add(-time.Second)}
	for _, tc := range []struct {
		state, text string
		want        state.State
		attention   int
	}{
		{"working", "运行中", state.Working, 1},
		{"blocked", "等你回答", state.Waiting, 5},
		{"done", "已完成", state.Done, 0},
		{"idle", "空闲", state.Done, 0},
	} {
		s := genericTerminalState(busy, termSignals{ok: true, status: termStatus{State: tc.state, At: at}}, now)
		if s.State != tc.want || s.StateText != tc.text || s.Attention != tc.attention || !s.StateAt.Equal(at) {
			t.Fatalf("%s: %+v", tc.state, s)
		}
	}
	// A report while the user just typed still holds: the CLI knows best.
	if s := genericTerminalState(ptyd.Info{InputAt: now}, termSignals{ok: true, status: termStatus{State: "blocked", At: at}}, now); s.State != state.Waiting {
		t.Fatalf("blocked after input: %+v", s)
	}

	// Old ptyd: notifyAt was set by `OSC 9;4;3` (a turn started). The stream
	// reader saw no notification, so this is 运行中, not 等你回答.
	progress := ptyd.Info{OutputAt: now.Add(-time.Second), NotifyAt: now.Add(-time.Second)}
	if s := genericTerminalState(progress, termSignals{ok: true}, now); s.State != state.Working {
		t.Fatalf("progress counted as notification: %+v", s)
	}
	// A real notification the reader saw still means 等你回答.
	if s := genericTerminalState(progress, termSignals{ok: true, notifyAt: now.Add(-time.Second)}, now); s.State != state.Waiting || s.StateText != "等你回答" {
		t.Fatalf("notification: %+v", s)
	}
	// No reader yet: ptyd's fields apply unchanged.
	if s := genericTerminalState(progress, termSignals{}, now); s.State != state.Waiting {
		t.Fatalf("without a reader: %+v", s)
	}
	// A cleared or unknown report falls back to the generic signals.
	if s := genericTerminalState(ptyd.Info{OutputAt: now.Add(-time.Minute)}, termSignals{ok: true, status: termStatus{State: "rebooting"}}, now); s.StateText != "空闲" {
		t.Fatalf("unknown report: %+v", s)
	}
}
