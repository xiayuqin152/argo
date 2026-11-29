//go:build linux

package worktrees

// The reproduction from the review, against real processes: an Agent CLI or a
// script started outside Argo works in a worktree, and a delete used to remove
// the directory under it. The fixture starts the process as an orphan (the
// shell exits), so it is not a descendant of this test process — exactly like
// a CLI typed into another terminal.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/procid"
)

// startDetached runs exe in dir from a shell that exits immediately, so the
// process is reparented and never looks like one of the scanner's own helpers.
func startDetached(t *testing.T, dir, exe string, args ...string) int {
	t.Helper()
	cmdArgs := append([]string{"-c", `cd "$1" || exit 1; shift; exec "$@" </dev/null >/dev/null 2>&1 & echo $!`, "sh", dir, exe}, args...)
	out, err := exec.Command("/bin/sh", cmdArgs...).Output()
	if err != nil {
		t.Fatalf("启动外部进程失败：%v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 0 {
		t.Fatalf("外部进程的 pid = %q", out)
	}
	return pid
}

// stopDetached kills the process on cleanup, but only while the pid still has
// the start identity we observed (a reused pid is somebody else's).
func stopDetached(t *testing.T, pid int) {
	t.Helper()
	start := procid.Start(pid)
	if start == "" {
		t.Fatalf("刚启动的进程 %d 已经没有启动标识", pid)
	}
	t.Cleanup(func() {
		if procid.Start(pid) == start {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
}

// waitOutsideTestTree waits until the process is no longer a descendant of
// the test binary, so the scanner's "own helpers" exclusion does not hide it.
func waitOutsideTestTree(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := procid.Read(pid, nil); ok {
			descendant := false
			for _, child := range procid.Tree(os.Getpid()) {
				if child == pid {
					descendant = true
					break
				}
			}
			if !descendant {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("进程 %d 仍是测试进程的后代，无法模拟 Argo 之外的进程", pid)
}

func TestRemoveRefusesExternalLiveProcess(t *testing.T) {
	f := newFixture(t)
	path := f.add("external")
	f.occupants = func(ctx context.Context, roots []string, exclude []int) (map[string][]Occupant, error) {
		return NewOccupantScanner().Scan(ctx, roots, exclude)
	}
	pid := startDetached(t, path, "/bin/sleep", "300")
	stopDetached(t, pid)
	waitOutsideTestTree(t, pid)

	e := entryOf(t, f.listed(t), path)
	if e.Running {
		t.Fatalf("非 Agent 的外部进程不应标为运行中：%+v", e)
	}
	if e.Safe || e.GitSafe {
		t.Fatalf("工作树里有外部进程时不应安全：%+v", e)
	}
	if len(e.Occupants) != 1 || e.Occupants[0].PID != pid {
		t.Fatalf("占用者 = %+v，应为 pid %d", e.Occupants, pid)
	}
	if e.Occupants[0].Command != "sleep" || e.Occupants[0].Host == "" {
		t.Fatalf("占用者的命令/宿主没有读到：%+v", e.Occupants[0])
	}

	// The reproduced bug: this used to return nil and delete the directory
	// under the live process.
	_, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: path})
	var force *ForceRequired
	if !errors.As(err, &force) {
		t.Fatalf("删除有外部进程的工作树 err = %v，应为 ForceRequired", err)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("被拒绝后工作树不应消失：%v", statErr)
	}
}

func TestRemoveRefusesExternalAgentEvenWithForce(t *testing.T) {
	f := newFixture(t)
	path := f.add("external-agent")
	// A binary named claude is what the CLI catalog recognises; sleep keeps it
	// alive without touching the checkout.
	bin := filepath.Join(t.TempDir(), "claude")
	body, err := os.ReadFile("/bin/sleep")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, body, 0o755); err != nil {
		t.Fatal(err)
	}
	f.occupants = func(ctx context.Context, roots []string, exclude []int) (map[string][]Occupant, error) {
		return NewOccupantScanner().Scan(ctx, roots, exclude)
	}
	pid := startDetached(t, path, bin, "300")
	stopDetached(t, pid)
	waitOutsideTestTree(t, pid)

	e := entryOf(t, f.listed(t), path)
	if !e.Running {
		t.Fatalf("外部 Agent 应让条目运行中：%+v", e)
	}
	if len(e.Occupants) != 1 || !e.Occupants[0].Agent || e.Occupants[0].Engine != "claude" {
		t.Fatalf("占用者 = %+v，应识别为 claude", e.Occupants)
	}
	_, err = f.service().Remove(context.Background(), RemoveRequest{
		Project: f.project.ID, Path: path, Force: true, Fingerprint: e.Fingerprint,
	})
	if !errors.Is(err, ErrRunning) {
		t.Fatalf("强制删除外部 Agent 的 err = %v，应为 ErrRunning", err)
	}
	if !strings.Contains(err.Error(), "claude") || !strings.Contains(err.Error(), strconv.Itoa(pid)) {
		t.Fatalf("拒绝信息没有列出 Agent 与 pid：%v", err)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("被拒绝后工作树不应消失：%v", statErr)
	}
}
