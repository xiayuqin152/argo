package supervise

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/logrotate"
)

func TestStage62StripCallerEnvKeepsDaemonVars(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		"HOME=/home/user",
		"LOOM_SUPERVISED=123",
		"LOOM_SUPERVISE_STAGE_UPDATE=123",
	}
	for _, key := range CallerEnv {
		in = append(in, key+"=stale")
	}
	got := StripCallerEnv(in)
	want := []string{"PATH=/usr/bin", "HOME=/home/user", "LOOM_SUPERVISED=123", "LOOM_SUPERVISE_STAGE_UPDATE=123"}
	if len(got) != len(want) {
		t.Fatalf("StripCallerEnv = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("StripCallerEnv[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}
}

func TestStage62SupervisorChildEnvStripsCallerVars(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "dump-env.sh")
	writeScript(t, script, `env > "$FAKE_ENV_FILE"; exec sleep 10`)
	envFile := filepath.Join(dir, "child.env")
	env := append([]string(nil), StripCallerEnv(os.Environ())...)
	env = append(env, "FAKE_ENV_FILE="+envFile)
	for _, key := range CallerEnv {
		env = append(env, key+"=stale")
	}
	stateDir := filepath.Join(dir, "supervise")
	o := Options{
		Exe:          script,
		Args:         []string{"serve"},
		Env:          env,
		StateDir:     stateDir,
		Log:          openTestLog(t, dir),
		Health:       func(context.Context, int) error { return errors.New("not ready") },
		StartTimeout: 100 * time.Millisecond,
		BackoffMin:   10 * time.Millisecond,
		BackoffMax:   20 * time.Millisecond,
		StopGrace:    100 * time.Millisecond,
	}
	if err := Run(context.Background(), o); err == nil {
		t.Fatal("Run succeeded with a child that never became healthy")
	}
	b, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("child env file: %v", err)
	}
	childEnv := string(b)
	for _, key := range CallerEnv {
		if strings.Contains(childEnv, key+"=") {
			t.Fatalf("child inherited caller variable %s:\n%s", key, childEnv)
		}
	}
	for _, key := range []string{EnvSupervised, EnvStageUpdate} {
		if !strings.Contains(childEnv, key+"="+strconv.Itoa(os.Getpid())) {
			t.Fatalf("child env missing %s=%d:\n%s", key, os.Getpid(), childEnv)
		}
	}
}

func TestStage62ReportErrorAlternatingRateLimited(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "loomd.log")
	lw, err := logrotate.Open(logPath, logrotate.Options{MaxSize: 1 << 20, Files: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer lw.Close()

	var (
		mu        sync.Mutex
		reportErr error
	)
	s := &supervisor{
		o: Options{
			Log: lw,
			Report: func(context.Context, Status) error {
				mu.Lock()
				defer mu.Unlock()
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

	// Alternating errors within one window log each message once.
	for i := range 4 {
		mu.Lock()
		if i%2 == 0 {
			reportErr = errors.New("err-A")
		} else {
			reportErr = errors.New("err-B")
		}
		mu.Unlock()
		s.flush(context.Background())
	}
	log := readLog()
	if got := strings.Count(log, "向 serve 报告状态失败：err-A"); got != 1 {
		t.Fatalf("err-A logged %d times, want 1\n%s", got, log)
	}
	if got := strings.Count(log, "向 serve 报告状态失败：err-B"); got != 1 {
		t.Fatalf("err-B logged %d times, want 1\n%s", got, log)
	}

	// Recovery summarizes the suppressed repeats and clears the windows.
	mu.Lock()
	reportErr = nil
	mu.Unlock()
	s.flush(context.Background())
	log = readLog()
	if !strings.Contains(log, "此前 1 次重复已抑制") {
		t.Fatalf("recovery did not summarize suppressed repeats:\n%s", log)
	}
	if got := strings.Count(log, "向 serve 报告状态失败（此前"); got != 2 {
		t.Fatalf("suppressed summaries = %d, want 2\n%s", got, log)
	}

	// The same error can be logged again after recovery.
	mu.Lock()
	reportErr = errors.New("err-A")
	mu.Unlock()
	s.flush(context.Background())
	if got := strings.Count(readLog(), "向 serve 报告状态失败：err-A"); got != 2 {
		t.Fatalf("err-A after recovery logged %d times, want 2\n%s", got, readLog())
	}
}

func TestStage62ReportErrorWindowRollover(t *testing.T) {
	old := reportErrorWindow
	reportErrorWindow = 60 * time.Second
	t.Cleanup(func() { reportErrorWindow = old })

	s := &supervisor{}
	now := time.Unix(1000, 0)
	log, summaries := s.noteReportError("err-A", now)
	if !log || len(summaries) != 0 {
		t.Fatalf("first err-A: log=%v summaries=%v", log, summaries)
	}
	for i := 1; i <= 3; i++ {
		log, summaries = s.noteReportError("err-A", now.Add(time.Duration(i)*time.Second))
		if log || len(summaries) != 0 {
			t.Fatalf("repeat err-A %d: log=%v summaries=%v", i, log, summaries)
		}
	}
	log, summaries = s.noteReportError("err-A", now.Add(61*time.Second))
	if !log || len(summaries) != 1 || !strings.Contains(summaries[0], "此前 3 次重复已抑制") {
		t.Fatalf("rollover err-A: log=%v summaries=%v", log, summaries)
	}
	log, summaries = s.noteReportError("err-A", now.Add(62*time.Second))
	if log || len(summaries) != 0 {
		t.Fatalf("repeat in new window: log=%v summaries=%v", log, summaries)
	}
	s.mu.Lock()
	summaries = s.resetReportErrorsLocked()
	s.mu.Unlock()
	if len(summaries) != 1 || !strings.Contains(summaries[0], "此前 1 次重复已抑制") {
		t.Fatalf("reset summaries = %v, want one summary of 1", summaries)
	}
}
