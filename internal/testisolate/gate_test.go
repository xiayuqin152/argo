package testisolate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/procid"
)

type gateTestProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
	out  bytes.Buffer
}

func startGateTestProcess(t *testing.T, cmd *exec.Cmd) *gateTestProcess {
	t.Helper()
	p := &gateTestProcess{cmd: cmd, done: make(chan struct{})}
	cmd.Stdout, cmd.Stderr = &p.out, &p.out
	cmd.WaitDelay = 5 * time.Second
	// Register before Start: no assertion or later spawn can bypass Wait.
	t.Cleanup(func() {
		if cmd.Process == nil {
			return
		}
		_ = cmd.Process.Kill()
		select {
		case <-p.done:
		case <-time.After(10 * time.Second):
			t.Error("gate regression process was not reaped")
		}
	})
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.err = cmd.Wait(); close(p.done) }()
	return p
}

func (p *gateTestProcess) wait(t *testing.T, code int, message string) {
	t.Helper()
	select {
	case <-p.done:
	case <-time.After(10 * time.Second):
		t.Fatal("gate process did not return")
	}
	if got := p.cmd.ProcessState.ExitCode(); got != code || !strings.Contains(p.out.String(), message) {
		t.Fatalf("gate exit=%d want=%d err=%v output=%s", got, code, p.err, p.out.String())
	}
	if err := syscall.Kill(p.cmd.Process.Pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("Wait did not reap fixture pid=%d: %v", p.cmd.Process.Pid, err)
	}
	t.Logf("reaped fixture pid=%d exit=%d err=%v", p.cmd.Process.Pid, code, p.err)
	if code != 0 {
		t.Logf("expected failure output:\n%s", p.out.String())
	}
}

// The reader in TestGate is this process's sibling, owned and Waited by the
// outer test. Killing this gate owner can therefore never orphan a test child.
func TestGateOwnerProcess(t *testing.T) {
	mode := os.Getenv("ARGO_GATE_OWNER_CASE")
	if mode == "" {
		t.Skip("subprocess fixture")
	}
	dir := os.Getenv("ARGO_GATE_CASE_DIR")
	// Helper mode shares the outer test's directory and starts no watcher.
	// Both this process and its sibling reader have a direct outer Wait.
	g := newGate(t, dir, nil)
	if err := writeJSON(filepath.Join(dir, "ready.json"), g.listener.Addr().String()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-g.accepted:
	case <-time.After(10 * time.Second):
		t.Fatal("gate reader never connected")
	}
	if err := writeJSON(filepath.Join(dir, "accepted.json"), true); err != nil {
		t.Fatal(err)
	}
	if mode == "fatal" {
		t.Fatal("injected gate-owner failure before release")
	}
	select {} // cancelled, killed, or stopped by -test.timeout
}

func TestGate(t *testing.T) {
	for _, mode := range []string{"release", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			g := NewGate(t)
			reader := startGateTestProcess(t, exec.Command("/bin/sh", "-c", "exec "+g.Command()))
			select {
			case <-g.accepted:
			case <-time.After(5 * time.Second):
				t.Fatal("gate reader never connected")
			}
			select {
			case <-reader.done:
				t.Fatal("unreleased gate did not hold the reader")
			case <-time.After(100 * time.Millisecond):
			}
			// The held command is a Go blocking read, with no shell/sleep child.
			tree := procid.Tree(reader.cmd.Process.Pid)
			if len(tree) != 1 {
				t.Fatalf("gate forked descendants: %v", tree)
			}
			t.Logf("held blocking reader pid=%d process tree=%v; no descendants", reader.cmd.Process.Pid, tree)
			if mode == "release" {
				g.Release()
				reader.wait(t, 0, "")
				late := startGateTestProcess(t, exec.Command("/bin/sh", "-c", "exec "+g.Command()))
				late.wait(t, 0, "")
			} else {
				if err := g.Close(); err != nil {
					t.Fatal(err)
				}
				reader.wait(t, 125, "fixture gate cancelled: EOF")
				late := startGateTestProcess(t, exec.Command("/bin/sh", "-c", "exec "+g.Command()))
				late.wait(t, 125, "fixture gate cancelled:")
			}
		})
	}
	for _, mode := range []string{"fatal", "timeout", "kill", "cancel-owner"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			timeout := "15s"
			if mode == "timeout" {
				timeout = "5s"
			}
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestGateOwnerProcess$", "-test.count=1", "-test.timeout="+timeout)
			cmd.Env = append(os.Environ(), "ARGO_GATE_OWNER_CASE="+mode, "ARGO_GATE_CASE_DIR="+dir)
			owner := startGateTestProcess(t, cmd)
			readReceipt := func(name string, dst any) {
				t.Helper()
				for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
					if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
						if err := json.Unmarshal(b, dst); err != nil {
							t.Fatal(err)
						}
						return
					}
					if time.Now().After(deadline) {
						t.Fatalf("gate owner did not publish %s", name)
					}
				}
			}
			var socket string
			readReceipt("ready.json", &socket)
			// Only EOF on its accepted socket can produce this exit message.
			reader := startGateTestProcess(t, exec.Command(os.Args[0], gateArgument, socket))
			var accepted bool
			readReceipt("accepted.json", &accepted)
			if !accepted {
				t.Fatal("gate reader was not accepted")
			}
			switch mode {
			case "kill":
				if err := cmd.Process.Kill(); err != nil {
					t.Fatal(err)
				}
			case "cancel-owner":
				cancel()
			}
			reader.wait(t, 125, "fixture gate cancelled: EOF")
			code, message := -1, ""
			if mode == "fatal" {
				code, message = 1, "injected gate-owner failure before release"
			} else if mode == "timeout" {
				code, message = 2, "test timed out"
			}
			owner.wait(t, code, message)
		})
	}
}
