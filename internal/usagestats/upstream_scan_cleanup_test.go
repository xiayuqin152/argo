package usagestats

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/procid"
)

// A real testing.T.Fatal runs Cleanup. The child deliberately fails while a
// scan is blocked; its last cleanup reports whether the fixture joined it.
func TestGateScanHarnessFailureCleanup(t *testing.T) {
	if receipt := os.Getenv("LOOM_SCAN_CLEANUP_RECEIPT"); receipt != "" {
		if _, err := io.ReadFull(os.Stdin, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		var scanDone, gateDone <-chan error
		t.Cleanup(func() {
			joined, gateJoined := false, false
			select {
			case <-scanDone:
				joined = true
			default:
			}
			select {
			case <-gateDone:
				gateJoined = true
			default:
			}
			b, err := json.Marshal(map[string]any{"joined": joined, "gateJoined": gateJoined, "home": os.Getenv("HOME")})
			if err != nil {
				t.Error(err)
				return
			}
			if err := os.WriteFile(receipt, b, 0600); err != nil {
				t.Error(err)
			}
		})
		h := newGateScanHarness(t, optInGateConfig)
		scanDone = h.startScan(context.Background())
		h.waitEntered()
		gateDone = h.startGate(context.Background())
		h.next(scanWaiting)
		if os.Getenv("LOOM_SCAN_CLEANUP_MODE") == "timeout" {
			h.waitSignal(make(chan struct{}), "controlled fixture timeout before release")
		}
		t.Fatal("controlled fixture failure before release")
	}
	for _, mode := range []string{"fatal", "timeout"} {
		t.Run(mode, func(t *testing.T) { checkScanHarnessFailureCleanup(t, mode) })
	}
}

func checkScanHarnessFailureCleanup(t *testing.T, mode string) {
	t.Helper()
	base := t.TempDir()
	receipt := filepath.Join(base, "cleanup.json")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestGateScanHarnessFailureCleanup$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), "LOOM_SCAN_CLEANUP_RECEIPT="+receipt, "LOOM_SCAN_CLEANUP_MODE="+mode)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	var start string
	var startMu sync.Mutex
	waited := false
	cmd.Cancel = func() error {
		startMu.Lock()
		defer startMu.Unlock()
		if start == "" || procid.Start(cmd.Process.Pid) != start {
			return os.ErrProcessDone
		}
		return cmd.Process.Kill()
	}
	// Register before Start; even a failed assertion below closes and waits the
	// one child owned by this test. No name/path-wide process cleanup.
	t.Cleanup(func() {
		_ = stdin.Close()
		cancel()
		if cmd.Process != nil && !waited {
			if start != "" && procid.Start(cmd.Process.Pid) == start {
				if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
					t.Error(err)
				}
			}
			_ = cmd.Wait()
		}
	})
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	startMu.Lock()
	start = procid.Start(cmd.Process.Pid)
	startMu.Unlock()
	if start == "" {
		t.Fatal("private test child has no kernel start identity")
	}
	t.Logf("private cleanup child uid=%d pid=%d start=%s directory=%s socket=none", os.Getuid(), cmd.Process.Pid, start, base)
	if _, err := stdin.Write([]byte{'s'}); err != nil {
		t.Fatal(err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	waited = true
	var exit *exec.ExitError
	message := "controlled fixture failure before release"
	if mode == "timeout" {
		message = "controlled fixture timeout before release"
	}
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(output.String(), message) {
		t.Fatalf("child must hit its controlled assertion: %v\n%s", err, &output)
	}
	b, err := os.ReadFile(receipt)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Joined, GateJoined bool
		Home               string
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if !got.Joined || !got.GateJoined {
		t.Fatalf("Fatal cleanup left its scan goroutine blocked: %s\n%s", b, &output)
	}
	if procid.Start(cmd.Process.Pid) != "" {
		t.Fatal("private child was not reaped")
	}
	t.Logf("cleanup child waited uid=%d pid=%d start=%s home=%s remaining=[]", os.Getuid(), cmd.Process.Pid, start, got.Home)
}
