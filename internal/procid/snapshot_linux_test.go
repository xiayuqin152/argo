//go:build linux

package procid

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// SnapshotProcesses is the bounded read the worktree occupancy scan uses: it
// must include this same-user process together with its working directory.
func TestSnapshotProcessesIncludesSelf(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if real, err := filepath.EvalSymlinks(wd); err == nil {
		wd = real
	}
	snap, err := SnapshotProcesses(context.Background())
	if err != nil {
		// Another same-user process can deny cwd access. The snapshot must
		// retain readable identities, including this process, with that error.
		t.Logf("部分进程无法读取：%v", err)
	}
	self := -1
	for i, p := range snap.Processes {
		if p.PID == os.Getpid() {
			self = i
			if p.UID != uint32(os.Getuid()) {
				t.Fatalf("自己的进程 uid = %d", p.UID)
			}
			if p.Start == "" || p.Name == "" {
				t.Fatalf("自己的进程缺少身份：%+v", p)
			}
		}
	}
	if self < 0 {
		t.Fatal("快照里没有当前进程")
	}
	cwd := snap.Cwds[os.Getpid()]
	if cwd == "" {
		t.Fatal("快照里没有当前进程的工作目录")
	}
	if cwd != wd {
		t.Fatalf("cwd = %q，测试进程在 %q", cwd, wd)
	}
}

func TestSnapshotProcessesUnreadableCwd(t *testing.T) {
	if os.Getenv("ARGO_SNAPSHOT_HELPER") == "1" {
		// A same-uid process may deliberately deny ptrace-derived reads, as
		// sandboxed applications do. Metadata remains visible; cwd does not.
		if _, _, errno := syscall.Syscall6(syscall.SYS_PRCTL, 4, 0, 0, 0, 0, 0); errno != 0 {
			os.Exit(2)
		}
		fmt.Println("ready")
		_, _ = bufio.NewReader(os.Stdin).ReadByte()
		os.Exit(0)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestSnapshotProcessesUnreadableCwd$")
	cmd.Env = append(os.Environ(), "ARGO_SNAPSHOT_HELPER=1")
	cmd.Dir = t.TempDir()
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = input.Close(); _ = cmd.Wait() })
	if ready, err := bufio.NewReader(output).ReadString('\n'); err != nil || ready != "ready\n" {
		t.Fatalf("子进程启动失败：%q, %v", ready, err)
	}
	if _, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", cmd.Process.Pid)); err == nil {
		t.Skip("当前用户可读取受保护进程（例如 CAP_SYS_PTRACE），无法构造权限失败")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	snap, err := SnapshotProcesses(ctx)
	if err == nil {
		t.Fatal("同用户存活进程的 cwd 读不到时必须报告占用未知")
	}
	found := false
	for _, p := range snap.Processes {
		if p.PID == cmd.Process.Pid {
			found = true
		}
	}
	if !found || snap.Cwds[cmd.Process.Pid] != "" {
		t.Fatalf("应保留父链 metadata，cwd 仍未知：found=%v cwd=%q", found, snap.Cwds[cmd.Process.Pid])
	}
}
