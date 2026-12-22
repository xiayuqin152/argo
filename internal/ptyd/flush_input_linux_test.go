package ptyd

import (
	"os/exec"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"loom/internal/procid"
)

func TestFlushUsesControllingPTY(t *testing.T) {
	other, stdin := openTestTerminal(t)
	current, tty := openTestTerminal(t)
	cmd := exec.Command("/bin/sleep", "30")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, tty, tty
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 1}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()

	for term, slave := range map[*terminal]int{other: int(stdin.Fd()), current: int(tty.Fd())} {
		if err := term.input([]byte("draft\n")); err != nil {
			t.Fatal(err)
		}
		if n, err := unix.Poll([]unix.PollFd{{Fd: int32(slave), Events: unix.POLLIN}}, 1000); err != nil || n != 1 {
			t.Fatalf("waiting for PTY input: n=%d err=%v", n, err)
		}
	}
	pid := cmd.Process.Pid
	if err := flushSlaveInputByPID(pid, procid.Start(pid)); err != nil {
		t.Fatal(err)
	}
	for fd, want := range map[int]int{int(stdin.Fd()): len("draft\n"), int(tty.Fd()): 0} {
		if n, err := unix.IoctlGetInt(fd, unix.TIOCINQ); err != nil || n != want {
			t.Errorf("unread bytes on fd %d = %d, want %d (err=%v)", fd, n, want, err)
		}
	}
}
