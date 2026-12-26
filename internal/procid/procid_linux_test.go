//go:build linux

package procid

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// SnapshotProcesses keeps returning a non-nil error for a same-user
// non-dumpable process, and the error carries the structured process identity
// so callers can exclude their own process tree without losing the refusal for
// truly external unreadable processes.
func TestMergeCwdsReturnsStructuredUnreadableProcesses(t *testing.T) {
	snap := Snapshot{Processes: []Info{
		{PID: 10, Start: "s10", Name: "readable"},
		{PID: 11, Start: "s11", Name: "protected"},
		{PID: 12, Start: "s12", Name: "reused"},
	}}
	starts := map[int]string{10: "s10", 11: "s11", 12: "new"}
	err := mergeCwds(&snap, map[int]string{10: "/tmp/wt"}, func(pid int) string { return starts[pid] }, nil)
	if err == nil {
		t.Fatal("缺少 cwd 时必须返回错误")
	}
	if got := snap.Cwds[10]; got != "/tmp/wt" {
		t.Fatalf("可读 cwd = %q", got)
	}
	var up *UnreadableProcess
	if !errors.As(err, &up) {
		t.Fatalf("errors.As 没有提取到 *UnreadableProcess：%v", err)
	}
	list := UnreadableProcesses(err)
	if len(list) != 1 || list[0].PID != 11 || list[0].Comm != "protected" || list[0].Err == nil {
		t.Fatalf("不可读进程列表 = %+v，err=%v", list, err)
	}
	if !strings.Contains(err.Error(), "11(protected)") {
		t.Fatalf("错误文案没有 pid(comm)：%v", err)
	}
}

func TestSnapshotProcessesUnreadableCarriesStructuredProcess(t *testing.T) {
	if os.Getenv("ARGO_SNAPSHOT_STRUCT_HELPER") == "1" {
		if _, _, errno := syscall.Syscall6(syscall.SYS_PRCTL, 4, 0, 0, 0, 0, 0); errno != 0 {
			os.Exit(2)
		}
		fmt.Println("ready")
		_, _ = bufio.NewReader(os.Stdin).ReadByte()
		os.Exit(0)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestSnapshotProcessesUnreadableCarriesStructuredProcess$")
	cmd.Env = append(os.Environ(), "ARGO_SNAPSHOT_STRUCT_HELPER=1")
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
		t.Fatal("同用户存活进程的 cwd 读不到时必须报告错误")
	}
	var first *UnreadableProcess
	if !errors.As(err, &first) {
		t.Fatalf("errors.As 没有提取到 *UnreadableProcess：%v", err)
	}
	found := false
	for _, p := range UnreadableProcesses(err) {
		if p.PID != cmd.Process.Pid {
			continue
		}
		found = true
		if p.Comm == "" || p.Err == nil {
			t.Fatalf("不可读进程缺少身份或原因：%+v", p)
		}
		if want := fmt.Sprintf("%d(%s)", p.PID, p.Comm); !strings.Contains(err.Error(), want) {
			t.Fatalf("错误文案没有包含 %q：%v", want, err)
		}
	}
	if !found {
		t.Fatalf("UnreadableProcesses 没有包含子进程 %d：%v", cmd.Process.Pid, err)
	}
	seen := false
	for _, p := range snap.Processes {
		if p.PID == cmd.Process.Pid {
			seen = true
		}
	}
	if !seen || snap.Cwds[cmd.Process.Pid] != "" {
		t.Fatalf("应保留父链 metadata，cwd 仍未知：found=%v cwd=%q", seen, snap.Cwds[cmd.Process.Pid])
	}
}
