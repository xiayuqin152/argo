package loginenv

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"loom/internal/testisolate"
)

// The test binary stands in for `loomd _env`.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "_env" {
		Dump(os.Stdout)
		os.Exit(0)
	}
	os.Exit(testisolate.Main(m.Run))
}

func snapshot(t *testing.T, profile string) (*Snapshot, string) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	os.WriteFile(filepath.Join(home, ".profile"), []byte(profile), 0600)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return &Snapshot{Shell: "/bin/bash", Exe: exe, Timeout: 3 * time.Second}, home
}

func value(env []string, key string) (string, bool) {
	for _, e := range env {
		if k, v, _ := strings.Cut(e, "="); k == key {
			return v, true
		}
	}
	return "", false
}

// What a new terminal's login shell exports, its rc noise and a value with
// a newline included; the shell's own per-process variables left out; and
// nothing from this process's environment.
func TestSnapshotIsAFreshLoginShell(t *testing.T) {
	t.Setenv("ONLY_IN_LOOMD", "1")
	s, home := snapshot(t, `printf 'FT64_NOISE=printed\0'
echo "welcome to the box"
. "$HOME/.bashrc"
`)
	os.WriteFile(filepath.Join(home, ".bashrc"), []byte(`case $- in *i*) ;; *) return ;; esac
export FT64_VAR=one PATH="$HOME/go/bin:$PATH"
export MULTI='a
b'
`), 0600)
	env, err := s.Get()
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := value(env, "FT64_VAR"); v != "one" {
		t.Fatalf("FT64_VAR = %q in %q", v, env)
	}
	if v, _ := value(env, "MULTI"); v != "a\nb" {
		t.Fatalf("MULTI = %q", v)
	}
	if v, _ := value(env, "PATH"); !strings.HasPrefix(v, filepath.Join(home, "go/bin")+":") {
		t.Fatalf("PATH = %q", v)
	}
	if v, _ := value(env, "HOME"); v != home {
		t.Fatalf("HOME = %q", v)
	}
	for _, k := range []string{"ONLY_IN_LOOMD", "PWD", "SHLVL", "_", "TERM", "FT64_NOISE"} {
		if _, ok := value(env, k); ok {
			t.Errorf("%s in the snapshot", k)
		}
	}
}

// An rc change is seen by the next Agent; a file the rc sources is seen once
// the snapshot is older than MaxAge.
func TestSnapshotFollowsTheRcFiles(t *testing.T) {
	s, home := snapshot(t, "export FT64_VAR=one\n. \"$HOME/proxy\"\n")
	os.WriteFile(filepath.Join(home, "proxy"), []byte("export PROXY=a\n"), 0600)
	clock := time.Now()
	s.now = func() time.Time { return clock }
	s.MaxAge = time.Minute
	get := func(key string) string {
		t.Helper()
		env, err := s.Get()
		if err != nil {
			t.Fatal(err)
		}
		v, _ := value(env, key)
		return v
	}
	if get("FT64_VAR") != "one" {
		t.Fatal("first snapshot")
	}
	os.WriteFile(filepath.Join(home, ".profile"), []byte("export FT64_VAR=two\n. \"$HOME/proxy\"\n"), 0600)
	if v := get("FT64_VAR"); v != "two" {
		t.Fatalf("after editing .profile: %q", v)
	}
	os.WriteFile(filepath.Join(home, "proxy"), []byte("export PROXY=b\n"), 0600)
	if v := get("PROXY"); v != "a" {
		t.Fatalf("within MaxAge the snapshot is reused: %q", v)
	}
	clock = clock.Add(time.Minute)
	if v := get("PROXY"); v != "b" {
		t.Fatalf("after MaxAge: %q", v)
	}
}

// Changed is the watcher's cheap question: true only when a startup file
// differs from the last successful snapshot (or none was taken yet). A
// snapshot merely older than MaxAge is not a change, so asking cannot start
// another login shell by itself.
func TestChangedFollowsTheStartupFilesOnly(t *testing.T) {
	s, home := snapshot(t, "export FT64_VAR=one\n")
	if !s.Changed() {
		t.Fatal("before the first snapshot")
	}
	if _, err := s.Get(); err != nil {
		t.Fatal(err)
	}
	if s.Changed() {
		t.Fatal("an unchanged rc")
	}
	clock := time.Now()
	s.now = func() time.Time { return clock }
	s.MaxAge = time.Minute
	clock = clock.Add(time.Hour)
	if s.Changed() {
		t.Fatal("MaxAge is not a change")
	}
	os.WriteFile(filepath.Join(home, ".profile"), []byte("export FT64_VAR=two\n"), 0600)
	if !s.Changed() {
		t.Fatal("the edited rc")
	}
	if _, err := s.Get(); err != nil {
		t.Fatal(err)
	}
	if s.Changed() {
		t.Fatal("after the refresh")
	}
	// An rc that prints no environment is not tried again by the watcher
	// until it is edited: a broken rc must not cost a shell run per period.
	s2, home2 := snapshot(t, "exec /bin/true\n")
	if _, err := s2.Get(); err == nil {
		t.Fatal("no environment")
	}
	if s2.Changed() {
		t.Fatal("a failed capture with an unchanged rc")
	}
	os.WriteFile(filepath.Join(home2, ".profile"), []byte("export FT64_VAR=fixed\n"), 0600)
	if !s2.Changed() {
		t.Fatal("the fixed rc")
	}
}

// A hanging rc file: an error within the timeout, its foreground jobs gone,
// and the next call tries again (nothing cached from the failure).
func TestSnapshotTimeoutLeavesNothing(t *testing.T) {
	s, home := snapshot(t, "sleep 30 & echo $! > \"$HOME/bg.pid\"\nsleep 30\n")
	normalTimeout := s.Timeout
	s.Timeout = 500 * time.Millisecond
	start := time.Now()
	if _, err := s.Get(); err == nil || !strings.Contains(err.Error(), "没有结束") {
		t.Fatalf("err %v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("took %v", d)
	}
	b, _ := os.ReadFile(filepath.Join(home, "bg.pid"))
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	for deadline := time.Now().Add(2 * time.Second); pid > 0 && syscall.Kill(pid, 0) == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("background job %d of the rc file survived", pid)
		}
	}
	os.WriteFile(filepath.Join(home, ".profile"), []byte("export FT64_VAR=ok\n"), 0600)
	// The successful _env helper is the test binary. Under -race it
	// spends a second in the race runtime at exit.
	s.Timeout = normalTimeout
	env, err := s.Get()
	if err != nil || !slices.Contains(env, "FT64_VAR=ok") {
		t.Fatalf("retry: %v %v", env, err)
	}
}

// An rc file that replaces the shell (exec tmux) or prints no environment.
func TestSnapshotWithoutADumpIsAnError(t *testing.T) {
	s, _ := snapshot(t, "exec /bin/true\n")
	if _, err := s.Get(); err == nil {
		t.Fatal("no error")
	}
}

// BG146-01: a shell that does not finish is not run again for every Agent,
// and concurrent launches (a task fan-out) share one run instead of queueing
// one timeout each.
func TestFailureIsCachedAndShared(t *testing.T) {
	s, home := snapshot(t, "echo run >> \"$HOME/runs\"\nsleep 30\n")
	s.Timeout = 400 * time.Millisecond
	start := time.Now()
	errs := make(chan error, 6)
	for range 6 {
		go func() { _, err := s.Get(); errs <- err }()
	}
	for range 6 {
		if err := <-errs; err == nil {
			t.Fatal("a hanging shell gave an environment")
		}
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("6 launches waited %v together", d)
	}
	if _, err := s.Get(); err == nil {
		t.Fatal("cached failure lost")
	}
	if b, _ := os.ReadFile(filepath.Join(home, "runs")); strings.Count(string(b), "run") != 1 {
		t.Fatalf("the shell ran %d times", strings.Count(string(b), "run"))
	}
}

// What OnEnv updates (the process PATH) already follows the environment by the
// time any Get hands that environment back: a caller that shares the running
// capture, or reads its fresh result, must not outrun OnEnv.
func TestGetReturnsOnlyAfterOnEnv(t *testing.T) {
	s, _ := snapshot(t, "export FT64_VAR=one\n")
	entered, release := make(chan struct{}), make(chan struct{})
	s.OnEnv = func([]string) {
		close(entered)
		<-release
	}
	first := make(chan error, 1)
	go func() { _, err := s.Get(); first <- err }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("OnEnv never ran")
	}
	second := make(chan error, 1)
	go func() { _, err := s.Get(); second <- err }()
	select {
	case <-second:
		t.Fatal("a Get returned the environment while OnEnv was still applying it")
	case <-first:
		t.Fatal("the capturing Get returned before OnEnv finished")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	for range 2 {
		select {
		case err := <-first:
			if err != nil {
				t.Fatal(err)
			}
		case err := <-second:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a Get never returned after OnEnv finished")
		}
	}
}

// BG146-02: the session's agent/display/bus values stay ptyd's (the rc may
// start a fresh, empty ssh-agent), and jobs the rc left behind are reaped.
func TestSessionValuesAndJobsOfTheRc(t *testing.T) {
	s, home := snapshot(t, `export SSH_AUTH_SOCK=/tmp/new-agent.sock SSH_AGENT_PID=1 DISPLAY=:9 XDG_RUNTIME_DIR=/run/x DBUS_SESSION_BUS_ADDRESS=unix:x FT64_VAR=kept
sleep 30 & echo $! > "$HOME/bg.pid"
`)
	env, err := s.Get()
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"SSH_AUTH_SOCK", "SSH_AGENT_PID", "DISPLAY", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"} {
		if _, ok := value(env, k); ok {
			t.Errorf("%s from the snapshot would override ptyd's", k)
		}
	}
	if !slices.Contains(env, "FT64_VAR=kept") {
		t.Fatal("the rc's own export lost")
	}
	b, _ := os.ReadFile(filepath.Join(home, "bg.pid"))
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	for deadline := time.Now().Add(2 * time.Second); pid > 0 && syscall.Kill(pid, 0) == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("background job %d of the rc file survived the snapshot", pid)
		}
	}
}

// Last never runs the shell on the caller's path; a missing or old result
// starts a refresh the next reader sees.
func TestLastRefreshesInTheBackground(t *testing.T) {
	s, _ := snapshot(t, "export FT64_VAR=one\n")
	if env, ok := s.Last(); ok || env != nil {
		t.Fatal("a result before any run")
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if env, ok := s.Last(); ok && slices.Contains(env, "FT64_VAR=one") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no background refresh")
		}
	}
}

// A run that fails after a good one (the rc hangs once) leaves Last with the
// good one; Get reports the failure.
func TestLastKeepsTheLastGoodSnapshot(t *testing.T) {
	s, home := snapshot(t, "export FT64_VAR=one\n")
	if _, err := s.Get(); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(home, ".profile"), []byte("sleep 30\n"), 0600)
	s.Timeout = 400 * time.Millisecond
	if _, err := s.Get(); err == nil {
		t.Fatal("hanging rc gave an environment")
	}
	if env, ok := s.Last(); !ok || !slices.Contains(env, "FT64_VAR=one") {
		t.Fatalf("Last after a failure: %v %v", env, ok)
	}
}

// Regression test for loginenv-capture-signals-reaped-pgid:
// verifies that capture() never signals -pid concurrently with or after
// cmd.Wait() reaps the session leader PID on normal exit (with or without
// rc background jobs) or timeout.
func TestCaptureNeverSignalsAfterWaitReaps(t *testing.T) {
	type signalRec struct {
		pid          int
		sig          syscall.Signal
		waitStarted  bool
		waitFinished bool
	}

	runCase := func(t *testing.T, rc string, timeout time.Duration, wantTimeout bool, wantSig syscall.Signal) {
		t.Helper()
		var (
			mu           sync.Mutex
			waitStarted  bool
			waitFinished bool
			waitedPID    int
			signals      []signalRec
		)
		origKill, origWait := killLoginEnvProcessGroup, waitLoginEnvCmd
		t.Cleanup(func() {
			killLoginEnvProcessGroup = origKill
			waitLoginEnvCmd = origWait
		})
		killLoginEnvProcessGroup = func(pid int, sig syscall.Signal) error {
			mu.Lock()
			signals = append(signals, signalRec{
				pid:          pid,
				sig:          sig,
				waitStarted:  waitStarted,
				waitFinished: waitFinished,
			})
			mu.Unlock()
			return origKill(pid, sig)
		}
		waitLoginEnvCmd = func(cmd *exec.Cmd) error {
			mu.Lock()
			waitStarted = true
			if cmd.Process != nil {
				waitedPID = cmd.Process.Pid
			}
			mu.Unlock()
			err := origWait(cmd)
			mu.Lock()
			waitFinished = true
			mu.Unlock()
			return err
		}

		s, home := snapshot(t, rc)
		if timeout > 0 {
			s.Timeout = timeout
		}
		env, err := s.Get()
		if wantTimeout {
			if err == nil || !strings.Contains(err.Error(), "没有结束") {
				t.Fatalf("expected timeout error, got env=%v err=%v", env, err)
			}
		} else {
			if err != nil || !slices.Contains(env, "FT64_REAP=ok") {
				t.Fatalf("capture failed: env=%v err=%v", env, err)
			}
		}

		mu.Lock()
		gotSignals := append([]signalRec(nil), signals...)
		pid := waitedPID
		finished := waitFinished
		mu.Unlock()

		if !finished || pid <= 0 {
			t.Fatalf("cmd.Wait did not finish reaping pid=%d (finished=%v)", pid, finished)
		}
		if hasWaitLoginEnvChildExitNoReap {
			sawWant := false
			for _, rec := range gotSignals {
				if rec.waitStarted || rec.waitFinished {
					t.Fatalf("signaled -pid=%d with sig=%v during/after cmd.Wait (started=%v finished=%v)", rec.pid, rec.sig, rec.waitStarted, rec.waitFinished)
				}
				if rec.pid != pid {
					t.Fatalf("signaled unexpected pid %d, want %d", rec.pid, pid)
				}
				if rec.sig == wantSig {
					sawWant = true
				}
			}
			if !sawWant {
				t.Fatalf("expected pre-reap signal %v, got %+v", wantSig, gotSignals)
			}
		}

		if b, rerr := os.ReadFile(filepath.Join(home, "bg.pid")); rerr == nil {
			bgPID, _ := strconv.Atoi(strings.TrimSpace(string(b)))
			for deadline := time.Now().Add(2 * time.Second); bgPID > 0 && syscall.Kill(bgPID, 0) == nil; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("background job %d survived capture", bgPID)
				}
			}
		}
	}

	t.Run("normal exit without background job", func(t *testing.T) {
		runCase(t, "export FT64_REAP=ok\n", 0, false, syscall.SIGTERM)
	})
	t.Run("normal exit with rc background job", func(t *testing.T) {
		runCase(t, "export FT64_REAP=ok\nsleep 30 & echo $! > \"$HOME/bg.pid\"\n", 0, false, syscall.SIGTERM)
	})
	t.Run("timeout with rc background job", func(t *testing.T) {
		runCase(t, "sleep 30 & echo $! > \"$HOME/bg.pid\"\nsleep 30\n", 400*time.Millisecond, true, syscall.SIGKILL)
	})
}
