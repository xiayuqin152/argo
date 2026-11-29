package main

import (
	"os"
	"testing"

	"github.com/creack/pty"

	"loom/internal/agent/model"
)

// A hangup decides the reason before the CLI's own way out: Codex exits 0 and
// a crash handler aborts (134) after SIGHUP, and neither is why it ended. A
// SIGKILL under memory pressure is oom (FT47-04); without pressure, or with
// no PSI reading at all, it stays signal:9.
func TestWrapperEndReason(t *testing.T) {
	pct := func(v float64) *float64 { return &v }
	pressured := &model.EndMemory{FullAvg60: pct(model.OOMFullAvg60), AvailablePercent: pct(2)}
	calm := &model.EndMemory{FullAvg60: pct(0.99), AvailablePercent: pct(2)}
	noPSI := &model.EndMemory{AvailablePercent: pct(2)}
	for _, c := range []struct {
		hungUp, ptydGone bool
		signal           int
		mem              *model.EndMemory
		want             string
	}{
		{false, false, 0, nil, model.EndExit},
		{false, false, 11, nil, "signal:11"},
		{true, false, 0, nil, model.EndHangup},
		{true, false, 6, nil, model.EndHangup},
		{true, true, 0, nil, model.EndPTYDRestart},
		{true, true, 1, nil, model.EndPTYDRestart},
		{false, true, 0, nil, model.EndExit}, // reparented without a hangup: the CLI's own exit
		{false, false, 9, pressured, model.EndOOM},
		{false, false, 9, calm, "signal:9"},
		{false, false, 9, noPSI, "signal:9"},
		{false, false, 9, nil, "signal:9"},
		{false, false, 15, pressured, "signal:15"},   // only SIGKILL is the OOM killer's
		{true, false, 9, pressured, model.EndHangup}, // the wrapper's own kill after a hangup
	} {
		if got := wrapperEndReason(c.hungUp, c.ptydGone, c.signal, c.mem); got != c.want {
			t.Errorf("wrapperEndReason(%v, %v, %d, %+v) = %q, want %q", c.hungUp, c.ptydGone, c.signal, c.mem, got, c.want)
		}
	}
}

// The wrapper tells ptyd going away (its PTY master closed) from ptyd's own
// kill (the master stays open) by asking its terminal.
func TestTTYHungUpAfterTheMasterCloses(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Skip("no pty:", err)
	}
	defer slave.Close()
	if ttyHungUp(int(slave.Fd())) {
		t.Fatal("hung up while the master is open")
	}
	master.Close()
	if !ttyHungUp(int(slave.Fd())) {
		t.Fatal("not hung up after the master closed")
	}
	f, err := os.CreateTemp(t.TempDir(), "plain")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if ttyHungUp(int(f.Fd())) {
		t.Fatal("a plain file is not a hung-up terminal")
	}
}
