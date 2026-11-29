// Package testisolate lets a test that mutates process-wide state run in its
// own test process.
//
// t.Setenv and os.Setenv change the whole process, so Go forbids t.Setenv in a
// parallel test and two concurrent env-mutating tests would see each other's
// HOME/XDG/PATH. Production code reads the environment at call time and keeps
// doing so; the isolation boundary is therefore the process: one child test
// binary per test, while the parent only schedules it and is parallel.
package testisolate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"
	"testing"
	"time"
)

const childEnv = "LOOM_TEST_ISOLATED_CHILD"

// Run reports true when t's body already ran in an isolated child process and
// the caller must return. Short runs and the child report false and continue
// in-process; the child is not parallel, so t.Setenv works there.
func Run(t *testing.T) bool {
	t.Helper()
	if os.Getenv(childEnv) == "1" {
		return false
	}
	if testing.Short() {
		return false
	}
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.count=1")
	// The child has its own resource watcher. Cancel only its captured
	// identity; the watcher also reaps daemon descendants that used Setsid.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var identity processIdentity
	var identityMu sync.Mutex
	cmd.Cancel = func() error {
		identityMu.Lock()
		defer identityMu.Unlock()
		return signalProcess(identity, syscall.SIGKILL)
	}
	cmd.WaitDelay = 10 * time.Second
	receipt := filepath.Join(t.TempDir(), "resource-exit.json")
	cmd.Env = append(os.Environ(), childEnv+"=1", resourceReceiptEnv+"="+receipt)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Start()
	if err == nil {
		identityMu.Lock()
		identity = identify(cmd.Process.Pid)
		identityMu.Unlock()
		err = cmd.Wait()
		if reportErr := waitResourceReport(receipt, identity); reportErr != nil {
			err = fmt.Errorf("%v; resource cleanup: %w", err, reportErr)
		}
	}
	if err != nil {
		t.Fatalf("%s in an isolated test process: %v\n%s", t.Name(), err, out.String())
	}
	return true
}

func waitResourceReport(file string, owner processIdentity) error {
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(25 * time.Millisecond) {
		if b, err := os.ReadFile(file); err == nil {
			var report resourceReport
			if err := json.Unmarshal(b, &report); err != nil {
				return err
			}
			if report.Owner != owner {
				return fmt.Errorf("resource receipt owner changed: %+v", report.Owner)
			}
			if len(report.Errors) > 0 {
				return fmt.Errorf("resource cleanup failed: %v", report.Errors)
			}
			for report.Watcher.Start != "" && identify(report.Watcher.PID) == report.Watcher {
				if time.Now().After(deadline) {
					return fmt.Errorf("resource watcher did not exit: %d", report.Watcher.PID)
				}
				time.Sleep(25 * time.Millisecond)
			}
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("resource watcher did not finish for pid %d", owner.PID)
		}
	}
}
