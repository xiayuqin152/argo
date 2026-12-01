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

func TestParseProcStatAndHelpers(t *testing.T) {
	line := []byte("1234 (my (weird) proc) S 100 200 300 34816 -1 4194304 1 2 3 4 55 45 0 0 20 0 1 0 987654321 1024 10\n")
	ps, ok := parseProcStat(line)
	if !ok || ps.fields != 20 {
		t.Fatalf("parseProcStat = %+v %v", ps, ok)
	}
	if string(ps.comm) != "my (weird) proc" || ps.zombie ||
		ps.ppid != 100 || ps.pgid != 200 || ps.session != 300 ||
		ps.tty != 34816 || ps.tpgid != -1 || ps.cpuTicks != 100 ||
		string(ps.start) != "987654321" {
		t.Fatalf("unexpected procStat: %+v", ps)
	}

	zline := []byte("42 (defunct) Z 1 2 3 0 -1 0 0 0 0 0 0 0 0 0 0 0 1 0 111\n")
	zps, ok := parseProcStat(zline)
	if !ok || !zps.zombie || string(zps.comm) != "defunct" || zps.tpgid != -1 {
		t.Fatalf("zombie parseProcStat = %+v %v", zps, ok)
	}

	if parseIntBytes([]byte("-1")) != -1 || parseIntBytes([]byte("42")) != 42 ||
		parseIntBytes([]byte("99999999999999999999999")) != 0 || parseIntBytes([]byte("12a")) != 0 {
		t.Fatal("parseIntBytes edge cases failed")
	}
	if parseUintBytes([]byte("12345")) != 12345 || parseUintBytes([]byte("99999999999999999999999")) != 0 ||
		parseUintBytes([]byte("-1")) != 0 {
		t.Fatal("parseUintBytes edge cases failed")
	}

	if pid, ok := parsePositivePIDBytes([]byte("12345\x00\x00")); !ok || pid != 12345 {
		t.Fatalf("parsePositivePIDBytes(12345) = %d %v", pid, ok)
	}
	for _, bad := range [][]byte{[]byte(""), []byte("self\x00"), []byte(".\x00"), []byte("0\x00"), []byte("12a\x00"), []byte("99999999999999999999999\x00")} {
		if pid, ok := parsePositivePIDBytes(bad); ok {
			t.Fatalf("parsePositivePIDBytes(%q) = %d, want false", bad, pid)
		}
	}

	status := []byte("Name:\tbash\nState:\tS (sleeping)\nUid:\t1000\t1000\t1000\t1000\nGid:\t1000\t1000\t1000\t1000\n")
	if uid, ok := parseUIDFromStatus(status); !ok || uid != 1000 {
		t.Fatalf("parseUIDFromStatus = %d %v", uid, ok)
	}
	if _, ok := parseUIDFromStatus([]byte("Name:\tbash\nState:\tS\n")); ok {
		t.Fatal("parseUIDFromStatus matched absent Uid")
	}
	if _, ok := parseUIDFromStatus([]byte("Uid:1000\n")); ok {
		t.Fatal("parseUIDFromStatus matched malformed Uid line without separator")
	}
}

func TestStatZombieDoesNotStall(t *testing.T) {
	z := exec.Command("true")
	if err := z.Start(); err != nil {
		t.Fatal(err)
	}
	defer z.Wait()
	pid := z.Process.Pid
	waitFor(t, 5*time.Second, "zombie", func() bool { return Zombie(pid) })

	start := time.Now()
	st, ok := Stat(pid)
	elapsed := time.Since(start)
	if ok {
		t.Fatalf("Stat(zombie) ok = true, want false: %+v", st)
	}
	if !st.Zombie || st.PID != pid || st.PPID != os.Getpid() || st.Start != "" || st.UID != uint32(os.Getuid()) {
		t.Fatalf("Stat(zombie) metadata = %+v", st)
	}
	if elapsed >= 40*time.Millisecond {
		t.Fatalf("Stat(zombie) stalled for %v (want < 40ms)", elapsed)
	}
	if _, _, _, ok := Observe(pid); ok {
		t.Fatal("Observe(zombie) returned ok = true")
	}
}

func TestStartMatchesLinuxAndObserve(t *testing.T) {
	pid := os.Getpid()
	s := Start(pid)
	if s == "" {
		t.Fatal("Start(self) is empty")
	}
	if !startMatchesLinux(pid, s) {
		t.Fatalf("startMatchesLinux(self, %q) = false", s)
	}
	if startMatchesLinux(pid, s+"0") {
		t.Fatal("startMatchesLinux matched wrong token")
	}
	gotStart, cwd, fds, ok := Observe(pid)
	if !ok || gotStart != s || cwd == "" || len(fds) == 0 {
		t.Fatalf("Observe(self) = start=%q cwd=%q fds=%d ok=%v", gotStart, cwd, len(fds), ok)
	}
}
