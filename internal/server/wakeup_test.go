package server

import (
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
)

// FT99-02: a done turn that agreed to come back is still complete, but until
// the agreed time it is neither 「完成」 to look at nor something that needs
// the user; 5 minutes past it with nothing new it is suspected stuck.
func TestWakeupKeepsADoneTurnOutOfTheCounts(t *testing.T) {
	at := time.Date(2026, 11, 6, 5, 42, 0, 0, time.UTC)
	w := &model.Wakeup{At: at, Prompt: "检查 go test 和 e2e 的结果。然后继续写报告，token=sk-abcdefghijklmnopqrstuv"}
	done := func() teamView {
		return teamView{View: state.View{State: state.Done, Unread: true, Attention: 2}, lastWake: w}
	}
	for _, c := range []struct {
		name     string
		v        teamView
		now      time.Time
		shown    bool
		overdue  bool
		attn     int
		unread   bool
		stuckSet bool
	}{
		{"before the time", done(), at.Add(-28 * time.Minute), true, false, 1, false, false},
		{"just past it", done(), at.Add(4 * time.Minute), true, false, 1, false, false},
		{"5 minutes past, nothing new", done(), at.Add(wakeupGrace + time.Second), true, true, state.AttentionStuck, true, true},
		{"working again", func() teamView { v := done(); v.State = state.Working; v.Attention = 1; return v }(), at.Add(-time.Minute), false, false, 1, true, false},
		{"interrupted", func() teamView { v := done(); v.Interrupted = true; return v }(), at.Add(-time.Minute), false, false, 2, true, false},
		{"no wakeup", func() teamView { v := done(); v.lastWake = nil; return v }(), at.Add(-time.Minute), false, false, 2, true, false},
		// BG118-01: a -p worker that scheduled a wakeup and then exited will
		// never wake up; its turn is an ordinary completion.
		{"the CLI exited", func() teamView { v := done(); v.processExited = true; return v }(), at.Add(-time.Minute), false, false, 2, true, false},
		{"the launch ended", func() teamView { v := done(); v.endedAt = at.Add(-time.Hour); return v }(), at.Add(-time.Minute), false, false, 2, true, false},
	} {
		v := c.v
		applyWakeup(&v, c.now)
		if (v.Wakeup != nil) != c.shown || v.Attention != c.attn || v.Unread != c.unread || (v.Stuck != nil) != c.stuckSet {
			t.Errorf("%s: wakeup %+v attention %d unread %v stuck %+v", c.name, v.Wakeup, v.Attention, v.Unread, v.Stuck)
			continue
		}
		if v.Wakeup == nil {
			continue
		}
		if !v.Wakeup.At.Equal(at) || v.Wakeup.Overdue != c.overdue || v.Wakeup.Prompt != "检查 go test 和 e2e 的结果" {
			t.Errorf("%s: %+v", c.name, v.Wakeup)
		}
		if c.stuckSet && (v.Stuck.Reason != "wakeup" || !v.Stuck.Since.Equal(at) || !v.Stuck.Suspected) {
			t.Errorf("%s: stuck %+v", c.name, v.Stuck)
		}
	}
	// The quoted sentence is masked and cut like every quoted reply.
	long := &model.Wakeup{At: at, Prompt: "token=sk-abcdefghijklmnopqrstuvwxyz " + strings.Repeat("查", 100)}
	v := teamView{View: state.View{State: state.Done}, lastWake: long}
	applyWakeup(&v, at.Add(-time.Minute))
	if strings.Contains(v.Wakeup.Prompt, "sk-abcdefghijklmnopqrstuvwxyz") || len([]rune(v.Wakeup.Prompt)) > wakeupPromptMax {
		t.Fatalf("prompt %q", v.Wakeup.Prompt)
	}
}
