package supervise

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/logrotate"
)

func TestSupervisorReportErrorDeduplication(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "loomd.log")
	lw, err := logrotate.Open(logPath, logrotate.Options{MaxSize: 1 << 20, Files: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer lw.Close()

	var (
		mu         sync.Mutex
		reportErr  error
		reportHits int
	)
	s := &supervisor{
		o: Options{
			Log: lw,
			Report: func(context.Context, Status) error {
				mu.Lock()
				defer mu.Unlock()
				reportHits++
				return reportErr
			},
		},
		healthy: true,
	}

	readLog := func() string {
		t.Helper()
		b, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	// Identical repeated errors are logged only once.
	mu.Lock()
	reportErr = errors.New("err-A")
	mu.Unlock()
	for range 3 {
		s.flush(context.Background())
	}
	if got := strings.Count(readLog(), "向 serve 报告状态失败：err-A"); got != 1 {
		t.Fatalf("err-A logged %d times, want 1\n%s", got, readLog())
	}

	// A distinct error message is logged once, then deduplicated.
	mu.Lock()
	reportErr = errors.New("err-B")
	mu.Unlock()
	for range 2 {
		s.flush(context.Background())
	}
	if got := strings.Count(readLog(), "向 serve 报告状态失败：err-B"); got != 1 {
		t.Fatalf("err-B logged %d times, want 1\n%s", got, readLog())
	}

	// A successful report clears lastReportErr so a subsequent recurrence logs once.
	mu.Lock()
	reportErr = nil
	mu.Unlock()
	s.flush(context.Background())

	mu.Lock()
	reportErr = errors.New("err-B")
	mu.Unlock()
	for range 2 {
		s.flush(context.Background())
	}
	if got := strings.Count(readLog(), "向 serve 报告状态失败：err-B"); got != 2 {
		t.Fatalf("err-B after recovery logged %d times, want 2\n%s", got, readLog())
	}
	if reportHits != 8 {
		t.Fatalf("reportHits = %d, want 8", reportHits)
	}
}

func TestSupervisorReportErrorClearsOnNewChildStart(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "supervise")
	logPath := filepath.Join(dir, "loomd.log")
	lw, err := logrotate.Open(logPath, logrotate.Options{MaxSize: 1 << 20, Files: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer lw.Close()

	var (
		child1Reports atomic.Int32
		child2Reports atomic.Int32
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Child 1 answers health then panics ("panic"); Child 2 answers health and
	// stays alive ("ok"). Both fail Report with the same error message.
	// Each child must log that error once (total 2), never every NotifyEvery tick.
	var healthMu sync.Mutex
	seenPIDs := map[int]bool{}
	o := Options{
		Exe:         os.Args[0],
		Args:        []string{"-test.run=^TestHelperServe$"},
		Env:         append(os.Environ(), "FAKE_PLAN=panic,ok", "FAKE_DIR="+dir, "FAKE_STATE="+stateDir),
		StateDir:    stateDir,
		Log:         lw,
		BackoffMin:  20 * time.Millisecond,
		BackoffMax:  40 * time.Millisecond,
		HealthEvery: 20 * time.Millisecond,
		NotifyEvery: 25 * time.Millisecond,
		Health: func(_ context.Context, pid int) error {
			ready := probeReadyFile(dir, pid)
			if _, err := os.Stat(ready); err != nil {
				return err
			}
			healthMu.Lock()
			first := !seenPIDs[pid]
			seenPIDs[pid] = true
			count := len(seenPIDs)
			healthMu.Unlock()
			if first && count == 1 {
				// Let child 1 flush at least twice before panicking.
				go func() {
					deadline := time.Now().Add(3 * time.Second)
					for child1Reports.Load() < 2 && time.Now().Before(deadline) {
						time.Sleep(10 * time.Millisecond)
					}
					_ = os.WriteFile(ready+".checked", nil, 0600)
				}()
			}
			return nil
		},
		Report: func(context.Context, Status) error {
			healthMu.Lock()
			children := len(seenPIDs)
			healthMu.Unlock()
			if children < 2 {
				child1Reports.Add(1)
			} else if child2Reports.Add(1) >= 3 {
				// Cancel only on the 3rd report of child 2, after reports 1 and 2
				// already ran with ctx live (1 logged, 2 deduplicated).
				cancel()
			}
			return errors.New("repeat-report-err")
		},
	}

	if err := Run(ctx, o); err != nil {
		t.Fatalf("Run: %v", err)
	}
	b, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(b), "向 serve 报告状态失败：repeat-report-err"); got != 2 {
		t.Fatalf("repeat-report-err logged %d times across 2 children (child1=%d child2=%d), want 2\n%s", got, child1Reports.Load(), child2Reports.Load(), string(b))
	}
}
