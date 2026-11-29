//go:build linux

package procid

import (
	"os"
	"os/exec"
	"slices"
	"testing"
	"time"
)

// PIDs lists every process; Read reads argv only for the comms it is asked
// for, and its identity fields match what Stat reads.
func TestPIDsAndRead(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	pid := cmd.Process.Pid
	waitFor(t, 5*time.Second, "sleep's argv", func() bool { return len(Args(pid)) == 2 })

	l, ok := PIDs()
	if !ok || !slices.Contains(l.PIDs, pid) || !slices.Contains(l.PIDs, os.Getpid()) || slices.Contains(l.PIDs, 0) {
		t.Fatalf("PIDs = %v %v", len(l.PIDs), ok)
	}
	if l.Step <= 0 {
		t.Fatalf("no uniform directory step on this kernel: %+v", l.Step)
	}
	// A range read starts at the low end's position and stops past the high
	// end: the pid itself and nothing outside (pid-1, pid].
	got, ok := PIDsBetween(pid-1, pid, l.Step)
	if !ok || !slices.Equal(got, []int{pid}) {
		t.Fatalf("PIDsBetween(%d, %d) = %v %v", pid-1, pid, got, ok)
	}
	if got, _ := PIDsBetween(pid, pid+1, l.Step); slices.Contains(got, pid) {
		t.Fatalf("PIDsBetween(%d, %d) includes %d: %v", pid, pid+1, pid, got)
	}
	// The same as the full listing over a range that spans many entries.
	lo, hi := slices.Min(l.PIDs), slices.Max(l.PIDs)
	inRange := 0
	for _, p := range l.PIDs {
		if p > lo && p <= hi {
			inRange++
		}
	}
	// Processes come and go between the two reads; most stay.
	if got, _ := PIDsBetween(lo, hi, l.Step); len(got) < inRange*9/10 {
		t.Fatalf("PIDsBetween(%d, %d) = %d pids, full listing %d", lo, hi, len(got), inRange)
	}
	if _, ok := PIDsBetween(0, 1, 0); ok {
		t.Fatal("PIDsBetween without a step")
	}
	if last, ok := LastPID(); !ok || last <= 0 {
		t.Fatalf("LastPID = %d %v", last, ok)
	}
	// Started is the persistent kernel-epoch identity. StartedAt's precision
	// for file comparisons is covered separately; the two need not be equal.
	if started, ok := Started(Start(pid)); !ok {
		t.Fatal("Started failed")
	} else if time.Since(started) > time.Minute {
		t.Fatalf("Started = %v, want the current process incarnation", started)
	}
	sleep := func(p Info) bool { return p.Name == "sleep" }
	child, ok := Read(pid, sleep)
	want, _ := Stat(pid)
	if !ok || child.Start != want.Start || child.PPID != os.Getpid() || child.PGID != want.PGID ||
		child.Session != want.Session || child.Name != "sleep" || !slices.Equal(child.Argv, []string{"sleep", "30"}) {
		t.Fatalf("child = %+v, Stat = %+v", child, want)
	}
	self, ok := Read(os.Getpid(), sleep)
	if !ok || self.Argv != nil || self.Start != Start(os.Getpid()) || self.UID != uint32(os.Getuid()) {
		t.Fatalf("self = %+v: argv must be read only for accepted comms", self)
	}
	// Another user's process: its pid and uid, nothing else.
	if init, ok := Read(1, sleep); ok && init.UID != uint32(os.Getuid()) && (init.Name != "" || init.Start != "" || init.PPID != 0) {
		t.Fatalf("another user's process read: %+v", init)
	}
	// A zombie is not alive.
	z := exec.Command("true")
	if err := z.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "zombie", func() bool { return Zombie(z.Process.Pid) })
	if p, ok := Read(z.Process.Pid, nil); ok {
		t.Fatalf("zombie read as alive: %+v", p)
	}
	z.Wait()
	if _, ok := Read(z.Process.Pid, nil); ok {
		t.Fatal("reaped process read as alive")
	}
}
