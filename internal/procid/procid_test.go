//go:build linux || darwin

package procid

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func waitFor(t *testing.T, timeout time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func canonical(t *testing.T, path string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return real
}

func contains(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

func TestOwnedProcessIdentityCwdAndFDs(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "held.txt")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", `exec 3<"$1"; sleep 30`, "sh", file)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	start := Start(pid)
	if start == "" {
		t.Fatal("no start identity for an owned process")
	}
	// Between fork and the end of exec, /proc/<pid>/cmdline is empty (or the
	// parent's): argv is only meaningful once the shell has been exec'd, and
	// on a loaded machine that takes longer than the first Stat after Start.
	var st Info
	waitFor(t, 5*time.Second, "argv of the exec'd shell", func() bool {
		var ok bool
		st, ok = Stat(pid)
		return ok && contains(st.Argv, "sh")
	})
	if st.PPID != os.Getpid() || !sameUser(st.UID) {
		t.Fatalf("stat: %+v", st)
	}
	wantDir := canonical(t, dir)
	waitFor(t, 5*time.Second, "cwd", func() bool { return Cwd(pid) == wantDir })
	wantFile := canonical(t, file)
	waitFor(t, 5*time.Second, "open file", func() bool {
		for _, path := range FDs(pid) {
			if real, err := filepath.EvalSymlinks(path); err == nil && real == wantFile {
				return true
			}
		}
		return false
	})
	if tree := Tree(os.Getpid()); !containsInt(tree, pid) {
		t.Fatalf("descendant %d missing from tree %v", pid, tree)
	}
	if Zombie(pid) {
		t.Fatal("running process reported as zombie")
	}
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	waitFor(t, 3*time.Second, "exit", func() bool { return Start(pid) == "" })
}

func containsInt(values []int, want int) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

func TestZombieIsNotAlive(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "exit 7")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() { _ = cmd.Wait() })
	waitFor(t, 5*time.Second, "zombie", func() bool { return Zombie(pid) })
	_ = cmd.Wait()
	if Start(pid) != "" {
		t.Fatalf("reaped pid %d still has an identity", pid)
	}
}

func TestObserveReturnsAndRechecksStart(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "sleep 30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	start, cwd, _, ok := Observe(pid)
	if !ok || start == "" || start != Start(pid) || cwd == "" {
		t.Fatalf("observation: start=%q cwd=%q ok=%v identity=%q", start, cwd, ok, Start(pid))
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = cmd.Wait()
	waitFor(t, 3*time.Second, "observation gone", func() bool {
		_, _, _, ok := Observe(pid)
		return !ok
	})
}

func TestStartedAtIsWhenTheProcessStarted(t *testing.T) {
	if !Supported() {
		t.Skip("no process table")
	}
	// The start is cut to a 10 ms tick, so it may be a little early; it is
	// never the second early that whole-second boot time put it.
	before := time.Now().Add(-20 * time.Millisecond)
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	after := time.Now()
	at, ok := StartedAt(cmd.Process.Pid)
	if !ok || at.Before(before) || at.After(after) {
		t.Fatalf("StartedAt = %v %v, started between %v and %v", at, ok, before, after)
	}
	if _, ok := StartedAt(0); ok {
		t.Fatal("pid 0 has a start time")
	}
}

// BG60-03: ImagePath names the file a process runs even when it was started
// through a symlink (Argo's ~/.local/bin/loomd) that was switched to another
// build afterwards; Executable keeps the spelling identity records use.
func TestImagePathIsTheFileNotTheLink(t *testing.T) {
	dir := canonical(t, t.TempDir()) // macOS /tmp is itself a link
	old := filepath.Join(dir, "0.1.0-aaaaaaaa", "sleep")
	b, err := os.ReadFile(canonical(t, "/bin/sleep"))
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Dir(old), 0700)
	if err := os.WriteFile(old, b, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "argo")
	if err := os.Symlink(old, link); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(link, "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	other := filepath.Join(dir, "0.2.0-bbbbbbbb")
	os.MkdirAll(other, 0700)
	os.WriteFile(filepath.Join(other, "sleep"), b, 0700)
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(other, "sleep"), link); err != nil { // the upgrade switches the link
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "image path", func() bool { return ImagePath(cmd.Process.Pid) != "" })
	if got := ImagePath(cmd.Process.Pid); got != old {
		t.Fatalf("ImagePath = %q, want the file it runs %q", got, old)
	}
}

func TestStatMetaStartedAtTokenAndTreeSnapshot(t *testing.T) {
	pid := os.Getpid()
	meta, ok := StatMeta(pid)
	if !ok || meta.PID != pid || meta.Start == "" || meta.Argv != nil || !sameUser(meta.UID) {
		t.Fatalf("StatMeta(self) = %+v ok=%v", meta, ok)
	}
	if at, ok := StartedAtToken(meta.Start); !ok || at.IsZero() {
		t.Fatalf("StartedAtToken(%q) = %v %v", meta.Start, at, ok)
	}
	snap := TakeTreeSnapshot()
	if tree := snap.Tree(pid); !containsInt(tree, pid) {
		t.Fatalf("TakeTreeSnapshot().Tree(self) = %v, missing %d", tree, pid)
	}
	if pids, ok := snap.PIDs(); !ok || !containsInt(pids, pid) {
		t.Fatalf("TakeTreeSnapshot().PIDs() = (%d pids, %v), missing self %d", len(pids), ok, pid)
	}
	var zero TreeSnapshot
	if pids, ok := zero.PIDs(); ok || pids != nil {
		t.Fatalf("zero TreeSnapshot.PIDs() = (%v, %v), want (nil, false)", pids, ok)
	}
	if got := snap.Tree(0); got != nil {
		t.Fatalf("TakeTreeSnapshot().Tree(0) = %v, want nil", got)
	}
}
