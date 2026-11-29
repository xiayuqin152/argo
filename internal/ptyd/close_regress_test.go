package ptyd

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"loom/internal/procid"
)

// Closing ptyd ends an interactive shell's foreground job too, even when
// that job ignores HUP and uses a different process group from the shell.
func TestCloseEndsForegroundProcessGroup(t *testing.T) {
	dir := shortTemp(t)
	jobFile := filepath.Join(dir, "job.sh")
	pidFile := filepath.Join(dir, "job.pid")
	if err := os.WriteFile(jobFile, []byte("#!/bin/sh\ntrap '' HUP\nsleep 600 &\nprintf '%s %s\\n' \"$$\" \"$!\" > \"$1\"\nwait\n"), 0700); err != nil {
		t.Fatal(err)
	}
	s := NewServer()
	t.Cleanup(s.Close)
	term, err := s.create(CreateSpec{CWD: dir, Command: []string{"/bin/bash", "--noprofile", "--norc", "-i"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := term.input([]byte(fmt.Sprintf("%q %q\n", jobFile, pidFile))); err != nil {
		t.Fatal(err)
	}
	var job, child int
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if b, err := os.ReadFile(pidFile); err == nil {
			if n, _ := fmt.Sscan(string(b), &job, &child); n == 2 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("foreground job did not start")
		}
	}
	var owned []procid.Info
	for _, pid := range []int{job, child} {
		p, ok := procid.Stat(pid)
		if !ok || p.Start == "" || p.Zombie {
			t.Fatalf("cannot identify foreground job process %d", pid)
		}
		owned = append(owned, p)
	}
	t.Cleanup(func() {
		for _, p := range owned {
			if current, ok := procid.Stat(p.PID); ok && current.Start == p.Start && current.PGID == p.PGID {
				syscall.Kill(-p.PGID, syscall.SIGKILL)
			}
		}
	})
	if pgid := term.foregroundGroup(); pgid != job || pgid == term.meta.PID {
		t.Fatalf("foreground=%d job=%d shell=%d", pgid, job, term.meta.PID)
	}
	s.Close()
	for _, p := range owned {
		for deadline := time.Now().Add(time.Second); procid.Start(p.PID) == p.Start; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Errorf("foreground process survived ptyd.Close: pid=%d pgid=%d", p.PID, p.PGID)
				break
			}
		}
	}
}
