//go:build linux

package procid

import (
	"os"
	"os/exec"
	"runtime"
	"slices"
	"syscall"
	"testing"
	"time"
)

func TestStatMetaMatchesStatAndFailsClosed(t *testing.T) {
	pid := os.Getpid()
	full, ok := Stat(pid)
	if !ok {
		t.Fatal("Stat(self) failed")
	}
	meta, ok := StatMeta(pid)
	if !ok {
		t.Fatal("StatMeta(self) failed")
	}
	if meta.Argv != nil {
		t.Fatalf("StatMeta unexpectedly populated Argv: %q", meta.Argv)
	}
	if meta.PID != full.PID || meta.PPID != full.PPID || meta.PGID != full.PGID ||
		meta.TPGID != full.TPGID || meta.Session != full.Session || meta.UID != full.UID ||
		meta.Start != full.Start || meta.Name != full.Name || meta.TTY != full.TTY || meta.Zombie != full.Zombie {
		t.Fatalf("StatMeta mismatch:\nmeta=%+v\nfull=%+v", meta, full)
	}

	if _, ok := StatMeta(0); ok {
		t.Fatal("StatMeta(0) returned ok=true")
	}
	if _, ok := StatMeta(-1); ok {
		t.Fatal("StatMeta(-1) returned ok=true")
	}
	// In a user-owned PID namespace, PID 1 can have the test's UID.
	var init syscall.Stat_t
	if syscall.Stat("/proc/1", &init) == nil && init.Uid != uint32(os.Getuid()) {
		if got, ok := StatMeta(1); ok || got.Start != "" || got.Name != "" {
			t.Fatalf("StatMeta(1) leaked another user's process: %+v ok=%v", got, ok)
		}
	}

	// Zombie returns (st, false) with Zombie=true, Start="", zero stall.
	z := exec.Command("true")
	if err := z.Start(); err != nil {
		t.Fatal(err)
	}
	defer z.Wait()
	zpid := z.Process.Pid
	waitFor(t, 5*time.Second, "zombie", func() bool { return Zombie(zpid) })

	t0 := time.Now()
	zmeta, zok := StatMeta(zpid)
	if zok || !zmeta.Zombie || zmeta.Start != "" || zmeta.PID != zpid || zmeta.PPID != os.Getpid() {
		t.Fatalf("StatMeta(zombie) = %+v ok=%v", zmeta, zok)
	}
	if elapsed := time.Since(t0); elapsed >= 20*time.Millisecond {
		t.Fatalf("StatMeta(zombie) stalled for %v", elapsed)
	}
}

func TestStartedAtTokenUsesSubSecondBootInstant(t *testing.T) {
	before := time.Now().Add(-30 * time.Millisecond)
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	after := time.Now().Add(30 * time.Millisecond)

	meta, ok := StatMeta(cmd.Process.Pid)
	if !ok || meta.Start == "" {
		t.Fatalf("StatMeta(child) = %+v ok=%v", meta, ok)
	}
	fromToken, ok := StartedAtToken(meta.Start)
	if !ok {
		t.Fatalf("StartedAtToken(%q) failed", meta.Start)
	}
	fromPID, ok := StartedAt(cmd.Process.Pid)
	if !ok {
		t.Fatal("StartedAt(child) failed")
	}
	if !fromToken.Equal(fromPID) {
		t.Fatalf("StartedAtToken = %v != StartedAt = %v", fromToken, fromPID)
	}
	if fromToken.Before(before) || fromToken.After(after) {
		t.Fatalf("StartedAtToken = %v outside [%v, %v] (coarse btime regression)", fromToken, before, after)
	}
	if _, ok := StartedAtToken(""); ok {
		t.Fatal("StartedAtToken(\"\") returned ok=true")
	}
	if _, ok := StartedAtToken("not-a-number"); ok {
		t.Fatal("StartedAtToken(\"not-a-number\") returned ok=true")
	}
}

func TestTreeAndTakeTreeSnapshotImmediateNonLeaderVisibility(t *testing.T) {
	// Fork a shell + child from a dedicated non-leader OS thread so Linux's
	// do_task_stat() ppid=TGID mapping is exercised directly without /proc/<p>/task walks.
	type spawned struct {
		cmd *exec.Cmd
		err error
	}
	ch := make(chan spawned, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		cmd := exec.Command("/bin/sh", "-c", "sleep 30 & wait")
		err := cmd.Start()
		ch <- spawned{cmd: cmd, err: err}
	}()
	res := <-ch
	if res.err != nil {
		t.Fatal(res.err)
	}
	childPID := res.cmd.Process.Pid
	t.Cleanup(func() {
		for _, p := range Tree(childPID) {
			if p > 0 {
				if proc, err := os.FindProcess(p); err == nil {
					_ = proc.Kill()
				}
			}
		}
		_ = res.cmd.Wait()
	})

	// Immediate visibility on the very next call (no blind TTL cache).
	if tree := Tree(os.Getpid()); !slices.Contains(tree, childPID) {
		t.Fatalf("Tree(self) missed immediately forked child %d: %v", childPID, tree)
	}

	// Wait for the grandchild sleep to be forked, then verify one TakeTreeSnapshot
	// resolves both self and child subtrees consistently.
	var grandchild int
	waitFor(t, 5*time.Second, "grandchild sleep", func() bool {
		snap := TakeTreeSnapshot()
		selfTree := snap.Tree(os.Getpid())
		childTree := snap.Tree(childPID)
		if !slices.Contains(selfTree, childPID) {
			return false
		}
		for _, p := range childTree {
			if p != childPID {
				grandchild = p
				return slices.Contains(selfTree, grandchild)
			}
		}
		return false
	})
	if grandchild <= 0 {
		t.Fatal("failed to observe grandchild via TakeTreeSnapshot")
	}

	// Killing and reaping removes childPID immediately on the next Tree call.
	for _, p := range Tree(childPID) {
		if proc, err := os.FindProcess(p); err == nil {
			_ = proc.Kill()
		}
	}
	_ = res.cmd.Wait()
	if tree := Tree(os.Getpid()); slices.Contains(tree, childPID) {
		t.Fatalf("Tree(self) still contained reaped child %d: %v", childPID, tree)
	}
}

func TestArgsOwnedStopsImmediatelyOnGoneAndZombie(t *testing.T) {
	// Non-existent PID: must return immediately on ENOENT, never sleep 40ms.
	t0 := time.Now()
	if args := argsOwned(1<<22 - 1); args != nil {
		t.Fatalf("argsOwned(nonexistent) = %q, want nil", args)
	}
	if elapsed := time.Since(t0); elapsed >= 15*time.Millisecond {
		t.Fatalf("argsOwned(nonexistent) stalled for %v (want < 15ms)", elapsed)
	}

	// Zombie PID: empty cmdline + state Z must return immediately on attempt 0.
	z := exec.Command("true")
	if err := z.Start(); err != nil {
		t.Fatal(err)
	}
	defer z.Wait()
	zpid := z.Process.Pid
	waitFor(t, 5*time.Second, "zombie", func() bool { return Zombie(zpid) })

	t1 := time.Now()
	if args := argsOwned(zpid); args != nil {
		t.Fatalf("argsOwned(zombie) = %q, want nil", args)
	}
	if elapsed := time.Since(t1); elapsed >= 15*time.Millisecond {
		t.Fatalf("argsOwned(zombie) stalled for %v (want < 15ms)", elapsed)
	}
}
