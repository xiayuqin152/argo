package supervise

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"loom/internal/install"
	"loom/internal/logrotate"
	"loom/internal/statefile"
	"loom/internal/statefile/statefiletest"
)

// TestHelperServe is the fake serve: the supervisor runs this test binary.
// FAKE_PLAN lists what each start does (by start number, the last entry
// repeats): ok (answer health until SIGTERM), panic (answer health, then
// panic), late (answer health, panic after 1.5 s), upgrade (answer
// health, then hand over FAKE_UPGRADE_EXE), staged (wait for the test to
// publish upgrade.json), drain / drain-upgrade (withdraw
// health before exiting cleanly or handing over), killed / term (answer health,
// then SIGKILL / SIGTERM itself), silent (never answer), fail (exit 1 at
// once). Each start appends the path it was run as to FAKE_DIR/exes. A
// panic with FAKE_WRITE set first writes state there as a new loomd would.
func TestHelperServe(t *testing.T) {
	plan := os.Getenv("FAKE_PLAN")
	if plan == "" {
		t.Skip("helper process")
	}
	dir := os.Getenv("FAKE_DIR")
	starts := filepath.Join(dir, "starts")
	f, _ := os.OpenFile(starts, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	fmt.Fprintf(f, "%d\n", os.Getpid())
	f.Close()
	f, _ = os.OpenFile(filepath.Join(dir, "exes"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	fmt.Fprintln(f, os.Args[0])
	f.Close()
	b, _ := os.ReadFile(starts)
	n := strings.Count(string(b), "\n")
	steps := strings.Split(plan, ",")
	step := steps[min(n, len(steps))-1]
	fmt.Printf("fake serve %d start %d: %s\n", os.Getpid(), n, step)
	if os.Getenv(EnvSupervised) == "" || os.Getenv(EnvStageUpdate) != os.Getenv(EnvSupervised) {
		fmt.Println("not supervised")
		os.Exit(9)
	}
	switch step {
	case "fail":
		fmt.Println("fake serve: cannot start")
		os.Exit(1)
	case "silent":
		select {}
	}
	// Options.Health and this process exchange per-PID files so a test can
	// withdraw readiness while leaving the very same child running.
	ready := probeReadyFile(dir, os.Getpid())
	if err := os.WriteFile(ready, nil, 0600); err != nil {
		t.Fatal(err)
	}
	switch step {
	case "panic", "late", "upgrade", "staged", "drain", "drain-upgrade", "killed", "term":
		wait := ready + ".checked"
		if step == "staged" {
			wait = UpgradeFile(os.Getenv("FAKE_STATE"))
		}
		for {
			if _, err := os.Stat(wait); err == nil {
				break
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	switch step {
	case "staged":
		os.Exit(ExitUpgrade)
	case "panic":
		if w := os.Getenv("FAKE_WRITE"); w != "" {
			os.MkdirAll(filepath.Join(w, "new"), 0700)
			os.WriteFile(filepath.Join(w, "new", "pin*?[1].json"), []byte(`{"pinned":true}`), 0600)
			os.WriteFile(filepath.Join(w, "locked.json"), []byte("x"), 0)
			os.WriteFile(filepath.Join(w, "new", "helper"), []byte("#!/bin/sh\n"), 0700) // unpacked, not state
		}
		time.Sleep(300 * time.Millisecond)
		panic("fake serve boom")
	case "killed", "term":
		time.Sleep(300 * time.Millisecond)
		sig := syscall.SIGKILL
		if step == "term" {
			sig = syscall.SIGTERM
		}
		syscall.Kill(os.Getpid(), sig)
		select {}
	case "late":
		time.Sleep(1500 * time.Millisecond)
		panic("fake serve late boom")
	case "drain", "drain-upgrade":
		if err := os.Remove(ready); err != nil {
			t.Fatal(err)
		}
		fallthrough
	case "upgrade":
		time.Sleep(300 * time.Millisecond)
		if step == "drain" {
			os.Exit(0)
		}
		if err := WriteUpgrade(os.Getenv("FAKE_STATE"), Upgrade{Exe: os.Getenv("FAKE_UPGRADE_EXE"), Confirm: os.Getenv("FAKE_UPGRADE_CONFIRM")}); err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		os.Exit(ExitUpgrade)
	}
	select {} // ok: until SIGTERM
}

type fixture struct {
	t      *testing.T
	dir    string
	state  string
	o      Options
	cancel context.CancelFunc
	done   chan error

	mu       sync.Mutex
	notified []Event
	reports  []Status
}

func probeReadyFile(dir string, pid int) string {
	return filepath.Join(dir, "health-"+strconv.Itoa(pid))
}

func openTestLog(t *testing.T, dir string) *logrotate.Writer {
	t.Helper()
	log, err := logrotate.Open(filepath.Join(dir, "loomd.log"), logrotate.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { log.Close() })
	return log
}

func newRecordingSupervisor(t *testing.T) *supervisor {
	t.Helper()
	dir := t.TempDir()
	return &supervisor{o: Options{StateDir: dir, Log: openTestLog(t, dir)}}
}

func newFixture(t *testing.T, plan string, extra ...string) *fixture {
	t.Helper()
	dir := t.TempDir()
	f := &fixture{t: t, dir: dir, state: filepath.Join(dir, "state")}
	env := append(os.Environ(), "FAKE_PLAN="+plan, "FAKE_DIR="+dir, "FAKE_STATE="+f.state)
	f.o = Options{
		Exe:      os.Args[0],
		Args:     []string{"-test.run=^TestHelperServe$"},
		Env:      append(env, extra...),
		StateDir: f.state,
		Log:      openTestLog(t, dir),
		Health: func(_ context.Context, pid int) error {
			if !alive(pid) {
				return errors.New("fake serve is not running")
			}
			ready := probeReadyFile(dir, pid)
			if _, err := os.Stat(ready); err != nil {
				return err
			}
			return os.WriteFile(ready+".checked", nil, 0600)
		},
		Report: func(_ context.Context, s Status) error {
			f.mu.Lock()
			f.reports = append(f.reports, s)
			f.mu.Unlock()
			return nil
		},
		Notify: func(_ context.Context, e Event) error {
			f.mu.Lock()
			f.notified = append(f.notified, e)
			f.mu.Unlock()
			return nil
		},
		StartTimeout:  10 * time.Second,
		UpgradeGrace:  2 * time.Second,
		UpgradeWatch:  10 * time.Second,
		BackoffMin:    100 * time.Millisecond,
		BackoffMax:    400 * time.Millisecond,
		StopGrace:     2 * time.Second,
		HealthEvery:   50 * time.Millisecond,
		PTYDEvery:     50 * time.Millisecond,
		NotifyEvery:   100 * time.Millisecond,
		HealthyUptime: time.Minute,
	}
	return f
}

func (f *fixture) start() {
	ctx, cancel := context.WithCancel(context.Background())
	f.cancel, f.done = cancel, make(chan error, 1)
	go func() { f.done <- Run(ctx, f.o) }()
	f.t.Cleanup(func() { f.stop() })
}

func (f *fixture) stop() (err error) {
	if f.cancel == nil {
		return nil
	}
	f.cancel()
	select {
	case err = <-f.done:
	case <-time.After(10 * time.Second):
		f.t.Error("supervisor did not stop")
	}
	f.cancel = nil
	return err
}

func (f *fixture) starts() []int {
	b, _ := os.ReadFile(filepath.Join(f.dir, "starts"))
	var out []int
	for _, l := range strings.Fields(string(b)) {
		n, _ := strconv.Atoi(l)
		out = append(out, n)
	}
	return out
}

func (f *fixture) events(t *testing.T) []Event {
	t.Helper()
	ev, err := ReadEvents(f.state, 100)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return ev
}

func (f *fixture) waitFor(what string, timeout time.Duration, ok func() bool) {
	f.t.Helper()
	deadline := time.Now().Add(timeout)
	for !ok() {
		if time.Now().After(deadline) {
			log, _ := os.ReadFile(filepath.Join(f.dir, "loomd.log"))
			f.t.Fatalf("timed out waiting for %s; log:\n%s", what, log)
		}
		time.Sleep(30 * time.Millisecond)
	}
}

// up reports whether the supervisor saw the latest serve pass its health
// check (it reports to serve then).
func (f *fixture) up(n int) bool {
	s := f.starts()
	if len(s) != n {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reports) > 0 && f.reports[len(f.reports)-1].Serve == s[n-1]
}

func (f *fixture) exes() []string {
	b, _ := os.ReadFile(filepath.Join(f.dir, "exes"))
	return strings.Fields(string(b))
}

func kinds(ev []Event) []string {
	var out []string
	for _, e := range ev {
		out = append(out, e.Kind)
	}
	return out
}

func alive(pid int) bool { return pid > 0 && syscall.Kill(pid, 0) == nil }

// sleeper stands in for ptyd: a separate process the supervisor must
// never stop.
func sleeper(t *testing.T) (*os.Process, <-chan struct{}) {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() { cmd.Process.Kill(); <-exited })
	return cmd.Process, exited
}

func TestPanicRestartsAndPTYDIsLeftAlone(t *testing.T) {
	f := newFixture(t, "panic,ok")
	ptyd, exited := sleeper(t)
	f.o.PTYDPing = func() (int, error) {
		select {
		case <-exited:
			return 0, errors.New("no ptyd")
		default:
			return ptyd.Pid, nil
		}
	}
	f.start()
	f.waitFor("restart after the panic", 10*time.Second, func() bool {
		return f.up(2)
	})
	ev := f.events(t)
	if len(ev) != 1 || ev[0].Kind != KindCrash || ev[0].ExitCode == nil || *ev[0].ExitCode != 2 || !strings.Contains(ev[0].Tail, "panic: fake serve boom") {
		t.Fatalf("crash record: %+v", ev)
	}
	// ptyd ran through the crash and the restart; no alert for it.
	if !alive(ptyd.Pid) {
		t.Fatal("ptyd stand-in died")
	}
	// The crash reaches the Mac once serve answers again.
	f.waitFor("crash notification", 5*time.Second, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.notified) == 1 && f.notified[0].Kind == KindCrash && len(f.reports) > 0
	})
	// ptyd going away is its own alert; serve keeps running.
	ptyd.Kill()
	f.waitFor("ptyd alert", 5*time.Second, func() bool {
		k := kinds(f.events(t))
		return len(k) == 2 && k[1] == KindPTYDExit
	})
	serve := f.starts()[1]
	if !alive(serve) || len(f.starts()) != 2 {
		t.Fatalf("serve was touched for a ptyd exit: starts %v", f.starts())
	}
	f.stop()
	if alive(serve) {
		t.Fatal("serve still runs after the supervisor stopped")
	}
}

func TestKilledServeRestartsWithBackoff(t *testing.T) {
	f := newFixture(t, "ok")
	f.start()
	f.waitFor("first start", 10*time.Second, func() bool { return f.up(1) })
	for i := 0; i < 2; i++ {
		pid := f.starts()[i]
		syscall.Kill(pid, syscall.SIGKILL)
		f.waitFor("restart", 10*time.Second, func() bool {
			return f.up(i + 2)
		})
	}
	ev := f.events(t)
	if len(ev) != 2 || ev[0].Signal != "killed" || !strings.Contains(ev[0].Message, "100ms 后重启") || !strings.Contains(ev[1].Message, "200ms 后重启") {
		t.Fatalf("events: %+v", ev)
	}
}

// A serve that never comes up ends the supervisor with the reason instead
// of a restart loop.
func TestFirstStartFailureIsReturned(t *testing.T) {
	f := newFixture(t, "fail")
	err := Run(context.Background(), f.o)
	if err == nil || !strings.Contains(err.Error(), "退出（代码 1）") {
		t.Fatalf("Run: %v", err)
	}
	if len(f.starts()) != StartAttempts {
		t.Fatalf("starts %v, want %d", f.starts(), StartAttempts)
	}
	ev := f.events(t)
	if k := kinds(ev); strings.Join(k, ",") != "crash,crash,start_failed" || !strings.Contains(ev[2].Tail, "cannot start") {
		t.Fatalf("events: %+v", ev)
	}
}

func writeScript(t *testing.T, path, body string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0755)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
}

func testUpgradeRollback(t *testing.T, script string, within time.Duration) string {
	t.Helper()
	dir := t.TempDir()
	bad := filepath.Join(dir, "bin", "9.9-bad", "argo")
	writeScript(t, bad, script)
	sum := sha256.Sum256(statefiletest.Read(t, bad))
	f := newFixture(t, "upgrade,ok", "FAKE_UPGRADE_EXE="+bad)
	// The link as the gateway leaves it after an upgrade: at the new binary.
	link := filepath.Join(dir, "argo")
	if err := os.Symlink(bad, link); err != nil {
		t.Fatal(err)
	}
	f.o.Link = link
	f.start()
	f.waitFor("upgrade record", 10*time.Second, func() bool {
		for _, e := range f.events(t) {
			if e.Kind == KindUpgrade {
				return true
			}
		}
		return false
	})
	upgraded := time.Now()
	f.waitFor("rollback", within+5*time.Second, func() bool {
		return f.up(2)
	})
	if d := time.Since(upgraded); d > within+3*time.Second {
		t.Fatalf("rollback took %s", d)
	}
	if target, _ := os.Readlink(link); target != os.Args[0] {
		t.Fatalf("link → %s, want the previous binary %s", target, os.Args[0])
	}
	k := kinds(f.events(t))
	if strings.Join(k, ",") != "upgrade,rollback" {
		t.Fatalf("events %v", k)
	}
	f.waitFor("rollback notification", 5*time.Second, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.notified) == 1 && f.notified[0].Kind == KindRollback
	})
	f.mu.Lock()
	last := f.reports[len(f.reports)-1]
	f.mu.Unlock()
	if last.Rollbacks != 1 || last.Exe != os.Args[0] {
		t.Fatalf("status %+v", last)
	}
	if _, err := os.Stat(UpgradeFile(f.state)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("upgrade.json left behind: %v", err)
	}
	// IN-06: the failed binary is remembered by content, with the reason.
	rb := mustReadRollbacks(t, f.state)
	if len(rb) != 1 || rb[0].SHA256 != hex.EncodeToString(sum[:]) || rb[0].Exe != bad || rb[0].Reason == "" {
		t.Errorf("rolled-back record %+v, want digest %x", rb, sum)
	}
	return bad
}

func TestUpgradeRecordsLeaveExistingTempNamesAlone(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "argo")
	if err := os.WriteFile(exe, []byte("previous"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{UpgradeFile(dir), RolledBackFile(dir)} {
		if err := os.Symlink(exe, path+".tmp"); err != nil {
			t.Fatal(err)
		}
	}
	if err := WriteUpgrade(dir, Upgrade{Exe: exe}); err != nil {
		t.Fatal(err)
	}
	if u, err := takeUpgrade(dir); err != nil || u.Exe != exe {
		t.Fatalf("handover: %+v, %v", u, err)
	}
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte("previous")))
	if err := recordRolledBack(dir, RolledBack{Exe: exe, SHA256: sum, Reason: "failed"}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(exe); err != nil || string(b) != "previous" {
		t.Fatalf("record write changed the binary: %q, %v", b, err)
	}
	if err := os.Mkdir(UpgradeFile(dir), 0700); err != nil {
		t.Fatal(err)
	}
	if err := WriteUpgrade(dir, Upgrade{Exe: exe}); err == nil {
		t.Fatal("upgrade record failure ignored")
	}
	if leftovers, err := filepath.Glob(filepath.Join(dir, ".upgrade.json.tmp-*")); err != nil || len(leftovers) != 0 {
		t.Fatalf("temporary files after write failure: %v, %v", leftovers, err)
	}
}

// The record keeps one entry per sha (newest reason last) and at most
// MaxRolledBack entries; clear forgets all of them.
func TestRolledBackRecordIsBoundedAndClearable(t *testing.T) {
	state, dir := t.TempDir(), t.TempDir()
	record := func(i int, reason string) {
		t.Helper()
		p := filepath.Join(dir, fmt.Sprintf("Argo-%d", i))
		if err := recordRolledBack(state, RolledBack{Exe: p, SHA256: fmt.Sprintf("%064x", i), Reason: reason}); err != nil {
			t.Fatal(err)
		}
	}
	record(0, "退出（代码 1）")
	record(0, "没有在时限内通过健康检查")
	if rb := mustReadRollbacks(t, state); len(rb) != 1 || rb[0].Reason != "没有在时限内通过健康检查" {
		t.Fatalf("same sha twice: %+v", rb)
	}
	for i := 1; i <= MaxRolledBack; i++ {
		record(i, "退出")
	}
	rb := mustReadRollbacks(t, state)
	if len(rb) != MaxRolledBack || rb[0].Exe != filepath.Join(dir, "Argo-1") {
		t.Fatalf("bounded list: %d, oldest %s", len(rb), rb[0].Exe)
	}
	if info, err := os.Stat(RolledBackFile(state)); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("mode %v %v", info, err)
	}
	if err := ClearRolledBack(state); err != nil || mustReadRollbacks(t, state) != nil {
		t.Fatalf("clear: %v %+v", err, mustReadRollbacks(t, state))
	}
	if err := ClearRolledBack(state); err != nil {
		t.Fatalf("clear twice: %v", err)
	}
}

// A new binary that exits at once is rolled back right away.
func TestUpgradeToCrashingBinaryRollsBack(t *testing.T) {
	testUpgradeRollback(t, `echo "new argo: bad config" >&2; exit 1`, 0)
}

func TestRollbackRemembersMovedBinary(t *testing.T) {
	bad := testUpgradeRollback(t, `mv "$0" "$0.failed"; exit 1`, 0)
	if _, err := os.Stat(bad + ".failed"); err != nil {
		t.Fatal(err)
	}
}

// A clean exit before the first health check still fails startup.
func TestUpgradeCleanExitBeforeHealthRollsBack(t *testing.T) {
	testUpgradeRollback(t, "exit 0", 0)
}

// Stage C while A is healthy. The helper exits 75 once the handover is ready.
func (f *fixture) stageUpgrade(l install.Layout, body string) string {
	t := f.t
	t.Helper()
	f.o.Link = l.Link
	f.start()
	f.waitFor("A ready", 5*time.Second, func() bool { return f.up(1) })
	src := filepath.Join(f.dir, "C")
	if err := os.WriteFile(src, []byte(body), 0755); err != nil {
		t.Fatal(err)
	}
	p := &PendingUpdate{PID: f.starts()[0], Version: "C", SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(body)))}
	dir, err := l.StageChecked(src, p.Version, p.SHA256, func(string) error {
		var err error
		p.Link, err = l.LinkIdentity()
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	c := filepath.Join(dir, "argo")
	if err := WriteUpgrade(f.state, Upgrade{Exe: c, Previous: f.o.Exe, Pending: p}); err != nil {
		t.Fatal(err)
	}
	return c
}

// A is running while the installation names B. A plain B moves at publication.
func newStagedFixture(t *testing.T, plain bool) (*fixture, install.Layout, string) {
	t.Helper()
	f := newFixture(t, "staged,ok")
	t.Setenv("XDG_DATA_HOME", f.dir)
	l, err := install.DefaultLayout()
	if err != nil {
		t.Fatal(err)
	}
	l.Link = filepath.Join(f.dir, "argo")
	if plain {
		writeScript(t, l.Link, "exit 0")
		sha, err := install.FileSHA(l.Link)
		if err != nil {
			t.Fatal(err)
		}
		return f, l, filepath.Join(l.Base, "previous-"+sha[:8], "argo")
	}
	b := filepath.Join(f.dir, "B")
	writeScript(t, b, "exit 0")
	if err := os.Symlink(b, l.Link); err != nil {
		t.Fatal(err)
	}
	return f, l, b
}

func TestStagedRollbackRecordsOriginalDigest(t *testing.T) {
	f, l, previous := newStagedFixture(t, false)
	writeScript(t, filepath.Join(f.dir, "replacement"), "exit 0")
	const candidate = "#!/bin/sh\nmv \"$FAKE_DIR/replacement\" \"$0\"\nexit 1\n"
	path := f.stageUpgrade(l, candidate)
	f.waitFor("rollback", 5*time.Second, func() bool { return f.up(2) })
	if got, err := os.Readlink(l.Link); err != nil || got != previous {
		t.Fatalf("rollback link = %q, %v", got, err)
	}
	if got := statefiletest.Read(t, path); string(got) != "#!/bin/sh\nexit 0\n" {
		t.Fatalf("replacement failed: %q", got)
	}
	want := fmt.Sprintf("%x", sha256.Sum256([]byte(candidate)))
	if rb := mustReadRollbacks(t, f.state); len(rb) != 1 || rb[0].SHA256 != want {
		t.Fatalf("rolled-back record %+v, want staged digest %s", rb, want)
	}
}

// If C cannot even exec, restart A. Only the original, usable B can be relinked.
func TestStagedRollback(t *testing.T) {
	chmod := func(path string) error { return os.Chmod(path, 0600) }
	replace := func(path string) error {
		// Preserve the bytes, size and mtime to isolate the inode check.
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		tmp := path + ".new"
		if err := os.WriteFile(tmp, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
			return err
		}
		if err := os.Chtimes(tmp, info.ModTime(), info.ModTime()); err != nil {
			return err
		}
		return os.Rename(tmp, path)
	}
	for _, tc := range []struct {
		name          string
		before, after func(string) error
		plain         bool
		reason        string
	}{
		{name: "intact"},
		{name: "plain", plain: true},
		{name: "chmod before", before: chmod, reason: "不可执行"},
		{name: "replace before", before: replace, reason: "安装已改变"},
		{name: "chmod after", after: chmod, reason: "不可执行"},
		{name: "replace after", after: replace, reason: "已不是升级前的程序"},
		{name: "replace plain", after: replace, plain: true, reason: "已不是升级前的程序"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, l, b := newStagedFixture(t, tc.plain)
			if tc.before != nil {
				f.o.Preflight = func(string, string) error { return tc.before(b) }
			}
			f.o.BeforeRollback = func(prev string, _ os.FileInfo) (string, error) {
				if prev != f.o.Exe {
					return "", fmt.Errorf("state rollback used %s instead of A", prev)
				}
				if tc.after != nil {
					return "", tc.after(b)
				}
				return "", nil
			}
			c := f.stageUpgrade(l, "bad executable format")
			f.waitFor("A restarted", 5*time.Second, func() bool { return f.up(2) })
			ev := f.events(t)
			want, wantEvents := b, "upgrade,rollback"
			if tc.before != nil {
				wantEvents = KindUpgradeRefused
			} else if tc.after != nil {
				want = c
			}
			if got := strings.Join(kinds(ev), ","); got != wantEvents {
				t.Fatalf("events %s, want %s: %+v", got, wantEvents, ev)
			}
			msg := ev[len(ev)-1].Message
			if !strings.Contains(msg, tc.reason) {
				t.Errorf("missing %q in %q", tc.reason, msg)
			}
			if tc.before == nil && (!strings.Contains(msg, "无法启动") || !strings.Contains(msg, "已回滚到 "+f.o.Exe) ||
				strings.Contains(msg, "切回 "+l.Link+" 失败") != (tc.after != nil)) {
				t.Errorf("wrong rollback event: %s", msg)
			}
			if target, err := os.Readlink(l.Link); err != nil || target != want {
				t.Errorf("unsafe rollback link: got %q, want %q, err=%v", target, want, err)
			}
		})
	}
}

var rollbackConfig = statefile.Register(statefile.Kind{
	Name: "rollback-test", Label: "test config", Class: "test", Root: statefile.ConfigRoot,
	Glob: "config.json", Current: 9, Legacy: 3, Text: statefile.NoText,
})

// C migrates the config immediately and saves one more file on TERM. A
// stop before readiness must leave the installation B usable, without a
// restart of A or a failure record for C.
func TestCancelStagedRollback(t *testing.T) {
	const original, migrated = `{"version":3}`, `{"version":9}`
	for _, name := range []string{"intact", "chmod", "probe failed", "superseded", "healthy"} {
		t.Run(name, func(t *testing.T) {
			f, l, b := newStagedFixture(t, false)
			d := statefile.Dirs{Config: filepath.Join(f.dir, "config"), State: filepath.Dir(f.state)}
			config := filepath.Join(d.Config, rollbackConfig.Glob)
			statefiletest.Write(t, config, []byte(original))
			statefiletest.Write(t, filepath.Join(d.Config, "untouched"), []byte("old"))
			if _, err := statefile.TakeSnapshot(d, statefile.ReasonPreUpgrade, "A", false); err != nil {
				t.Fatal(err)
			}
			f.o.Backup = map[string]string{"config": d.Config}
			prepare := name == "intact" || name == "probe failed"
			f.o.BeforeRollback = func(prev string, image os.FileInfo) (string, error) {
				if !prepare {
					t.Errorf("unexpected state restore for %s", prev)
				}
				if prev != b || CheckRollbackBinary(prev, image) != nil {
					return "", fmt.Errorf("preparing %s, want %s", prev, b)
				}
				if name == "probe failed" {
					return "", errors.New("probe failed")
				}
				_, failed, err := statefile.PutBack(d, nil)
				if len(failed) != 0 {
					t.Errorf("put back: %v", failed)
				}
				return "", err
			}
			marker := "starting"
			if name == "healthy" {
				marker = "health-$$"
			}
			// Both writes retain the original mtime.
			c := f.stageUpgrade(l, `#!/bin/sh
set -e
cd "$FAKE_DIR/config"
touch -r config.json ../stamp
printf '%s' '`+migrated+`' > config.json
touch -r ../stamp config.json
trap 'cp -p config.json new; exit 0' TERM
: > "../`+marker+`"
while :; do sleep 0.02; done
`)
			f.waitFor("C started", 5*time.Second, func() bool {
				if name == "healthy" {
					return len(f.events(t)) == 2
				}
				_, err := os.Stat(filepath.Join(f.dir, "starting"))
				return err == nil
			})
			want, wantState, reason := b, migrated, ""
			switch name {
			case "intact":
				wantState = original
			case "chmod":
				if err := os.Chmod(b, 0600); err != nil {
					t.Fatal(err)
				}
				want, reason = c, "不可执行"
			case "probe failed":
				want, reason = c, "probe failed"
			case "superseded":
				want = filepath.Join(f.dir, "later")
				writeScript(t, want, "exit 0")
				if _, err := l.Switch(want); err != nil {
					t.Fatal(err)
				}
			case "healthy":
				want = c
			}
			err := f.stop()
			if reason != "" {
				if err == nil || !strings.Contains(err.Error(), "取消升级时恢复链接失败") || !strings.Contains(err.Error(), reason) {
					t.Errorf("cancel: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if target, err := os.Readlink(l.Link); err != nil || target != want {
				t.Errorf("link after cancel: got %q, want %q, err=%v", target, want, err)
			}
			if got := string(statefiletest.Read(t, config)); got != wantState {
				t.Errorf("config = %s, want %s", got, wantState)
			}
			if len(mustReadRollbacks(t, f.state)) != 0 || len(f.starts()) != 1 {
				t.Error("stop counted as a failed upgrade or restarted A")
			}
			files, err := filepath.Glob(filepath.Join(f.state, "rollback-backups", "*", "config", "*"))
			if !prepare {
				if err != nil || len(files) != 0 {
					t.Errorf("unexpected rollback backup: %v, %v", files, err)
				}
				return
			}
			if err != nil || len(files) != 2 || filepath.Base(files[0]) != rollbackConfig.Glob || filepath.Base(files[1]) != "new" {
				t.Fatalf("unexpected rollback backup: %v, %v", files, err)
			}
			for _, file := range files {
				if got := string(statefiletest.Read(t, file)); got != migrated {
					t.Errorf("backup %s = %s, want %s", file, got, migrated)
				}
			}
		})
	}
}

// A new binary that runs but never answers is rolled back after
// UpgradeGrace (30 s in loomd; 2 s here).
func TestUpgradeToSilentBinaryRollsBackAfterGrace(t *testing.T) {
	testUpgradeRollback(t, `exec sleep 60`, 2*time.Second)
}

// The final Wait can still deliver a valid handover after TERM.
func TestUpgradeExitWhileStopping(t *testing.T) {
	candidate := filepath.Join(t.TempDir(), "candidate")
	writeScript(t, candidate, `trap 'exit 75' TERM
printf '{"exe":"%s"}' "$NEXT" > "$FAKE_STATE/upgrade.json"
sleep 1
exit 1`)
	f := newFixture(t, "upgrade,ok", "FAKE_UPGRADE_EXE="+candidate, "NEXT="+os.Args[0])
	f.o.UpgradeGrace = 400 * time.Millisecond
	f.start()
	f.waitFor("handover on TERM", 5*time.Second, func() bool { return f.up(2) })
	if got := strings.Join(kinds(f.events(t)), ","); got != "upgrade,upgrade,upgraded" || len(mustReadRollbacks(t, f.state)) != 0 {
		t.Fatalf("handover lost during stop: %s", got)
	}
}

func TestStopInBackoffDiscardsAbandonedUpgrade(t *testing.T) {
	f := newFixture(t, "fail")
	f.o.Exe = filepath.Join(f.dir, "serve")
	writeScript(t, f.o.Exe, `echo '{}' > "$FAKE_STATE/upgrade.json"; exit 1`)
	f.o.BackoffMin = time.Minute
	f.start()
	f.waitFor("backoff", 5*time.Second, func() bool {
		ev := f.events(t)
		return len(ev) == 1 && ev[0].Kind == KindCrash
	})
	f.stop()
	if _, err := os.Stat(UpgradeFile(f.state)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("abandoned handover survived stop: %v", err)
	}
}

// A new binary that passes its health check but keeps crashing inside
// UpgradeWatch is rolled back too (BG6-01); ptyd is never touched.
func TestUpgradeWatchRollsBackACrashingBinary(t *testing.T) {
	for _, c := range []struct {
		name, plan string
		watch      time.Duration
		exes       string // which binary each start ran
		kinds      string
		rollback   string // in the rollback message
	}{
		{"two crashes", "upgrade,panic,panic,ok", 0, "old,new,new,old", "upgrade,upgraded,crash,rollback", "第 2 次退出"},
		{"crash, then silent", "upgrade,panic,silent,ok", 0, "old,new,new,old", "upgrade,upgraded,crash,rollback", "没有在时限内通过健康检查"},
		{"one crash", "upgrade,panic,ok", 0, "old,new,new", "upgrade,upgraded,crash", ""},
		{"crashes after the watch", "upgrade,late,late,ok", 500 * time.Millisecond, "old,new,new,new", "upgrade,upgraded,crash,crash", ""},
		{"upgrade again", "upgrade,upgrade,ok", 0, "old,new,new", "upgrade,upgraded,upgrade,upgraded", ""},
		{"draining upgrade", "upgrade,drain-upgrade,ok", 0, "old,new,new", "upgrade,upgraded,upgrade,upgraded", ""},
		{"draining stop", "upgrade,drain,ok", 0, "old,new,new", "upgrade,upgraded,crash", ""},
		// The OOM killer, pkill or a stop: not the new binary's fault.
		{"external kills", "upgrade,killed,term,ok", 0, "old,new,new,new", "upgrade,upgraded,crash,crash", ""},
		// After an outside kill, a restart that is slow to answer counts once
		// (BG48-02); after a crash of its own it is the second failure.
		{"kill, then slow restart", "upgrade,killed,silent,ok", 0, "old,new,new,new", "upgrade,upgraded,crash,crash", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			newExe := filepath.Join(dir, "bin", "9.9-new", "argo")
			os.MkdirAll(filepath.Dir(newExe), 0700)
			if err := os.Symlink(os.Args[0], newExe); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(dir, "argo")
			if err := os.Symlink(newExe, link); err != nil {
				t.Fatal(err)
			}
			f := newFixture(t, c.plan, "FAKE_UPGRADE_EXE="+newExe)
			f.o.Link = link
			if c.watch > 0 {
				f.o.UpgradeWatch = c.watch
			}
			ptyd, _ := sleeper(t)
			f.o.PTYDPing = func() (int, error) { return ptyd.Pid, nil }
			want := strings.Split(c.exes, ",")
			f.start()
			f.waitFor("the last start up", 20*time.Second, func() bool { return f.up(len(want)) })
			got := f.exes()
			for i, e := range got {
				if e == os.Args[0] {
					got[i] = "old"
				} else if e == newExe {
					got[i] = "new"
				}
			}
			if strings.Join(got, ",") != c.exes {
				t.Fatalf("starts ran %v, want %s", got, c.exes)
			}
			ev := f.events(t)
			if k := strings.Join(kinds(ev), ","); k != c.kinds {
				t.Fatalf("events %s, want %s", k, c.kinds)
			}
			wantLink := newExe
			if c.rollback != "" {
				wantLink = os.Args[0]
				if m := ev[len(ev)-1].Message; !strings.Contains(m, c.rollback) || !strings.Contains(m, "已回滚到 "+os.Args[0]) {
					t.Fatalf("rollback message %q", m)
				}
			}
			if target, _ := os.Readlink(link); target != wantLink {
				t.Fatalf("link → %s, want %s", target, wantLink)
			}
			if left, _ := filepath.Glob(link + ".rollback-*"); len(left) > 0 || !alive(ptyd.Pid) {
				t.Fatalf("left behind %v, ptyd alive %v", left, alive(ptyd.Pid))
			}
		})
	}
}

func newUpgradeProbeFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "upgrade,ok")
	newExe := filepath.Join(f.dir, "candidate")
	if err := os.Symlink(os.Args[0], newExe); err != nil {
		t.Fatal(err)
	}
	f.o.Env = append(f.o.Env, "FAKE_UPGRADE_EXE="+newExe)
	f.o.Link = filepath.Join(f.dir, "argo")
	if err := os.Symlink(newExe, f.o.Link); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) startProbeUpgrade() {
	f.t.Helper()
	f.start()
	f.waitFor("healthy candidate", 10*time.Second, func() bool { return f.up(2) })
}

func TestUpgradeWatchBackoffOutlivesWatch(t *testing.T) {
	f := newUpgradeProbeFixture(t)
	f.o.Env = append(f.o.Env, "FAKE_PLAN=upgrade,panic,silent,silent,ok")
	f.o.UpgradeWatch = 750 * time.Millisecond
	f.o.BackoffMin, f.o.BackoffMax = 800*time.Millisecond, 800*time.Millisecond
	f.o.UpgradeGrace = 400 * time.Millisecond
	f.start()
	f.waitFor("healthy restart after two silent attempts", 8*time.Second, func() bool { return f.up(5) })
	ev := f.events(t)
	if got := strings.Join(kinds(ev), ","); got != "upgrade,upgraded,crash,crash,crash" || !strings.Contains(ev[2].Message, "第 1 次退出") {
		t.Fatalf("expected one crash inside the watch and two timeouts outside it: %+v", ev)
	}
	for _, e := range ev[3:] {
		if e.Exe != ev[1].Exe || !strings.Contains(e.Message, "没有在时限内通过健康检查") || e.Uptime < f.o.UpgradeGrace.Seconds() {
			t.Fatalf("restart lost its startup grace: %+v", e)
		}
	}
}

func TestUpgradeWatchRollsBackHealthLoss(t *testing.T) {
	f := newUpgradeProbeFixture(t)
	f.startProbeUpgrade()
	pid := f.starts()[1]
	if !alive(pid) {
		t.Fatalf("candidate %d exited before its health was withdrawn", pid)
	}
	if err := os.Remove(probeReadyFile(f.dir, pid)); err != nil {
		t.Fatal(err)
	}
	f.waitFor("rollback after health loss", 4*time.Second, func() bool { return f.up(3) })
	if exes := f.exes(); len(exes) != 3 || exes[2] != os.Args[0] {
		t.Fatalf("starts ran %v, want the previous binary after rollback", exes)
	}
	if target, err := os.Readlink(f.o.Link); err != nil || target != os.Args[0] {
		t.Fatalf("link → %q (%v), want %s", target, err, os.Args[0])
	}
	events := f.events(t)
	if got := strings.Join(kinds(events), ","); got != "upgrade,upgraded,rollback" {
		t.Fatalf("events %s", got)
	}
	last := events[len(events)-1]
	if last.PID != pid || !strings.Contains(last.Message, "连续 2 次健康检查失败") || alive(pid) {
		t.Fatalf("rollback event %+v, candidate alive %v", last, alive(pid))
	}
	if last.Signal == "" && last.ExitCode == nil {
		t.Fatal("rollback lost the child's exit status")
	}
}

func TestUpgradeWatchContinuesAfterExternalRestart(t *testing.T) {
	f := newUpgradeProbeFixture(t)
	f.startProbeUpgrade()
	if err := syscall.Kill(f.starts()[1], syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	f.waitFor("restarted candidate", 5*time.Second, func() bool { return f.up(3) })
	if err := os.Remove(probeReadyFile(f.dir, f.starts()[2])); err != nil {
		t.Fatal(err)
	}
	f.waitFor("rollback after restart", 5*time.Second, func() bool { return f.up(4) })
	if got := strings.Join(kinds(f.events(t)), ","); got != "upgrade,upgraded,crash,rollback" {
		t.Fatalf("events %s", got)
	}
	if exes := f.exes(); len(exes) != 4 || exes[1] != exes[2] || exes[3] != os.Args[0] {
		t.Fatalf("unexpected start sequence: %v", exes)
	}
}

func TestUpgradeWatchEndCancelsInFlightCheck(t *testing.T) {
	for _, end := range []string{"expiry", "stop"} {
		t.Run(end, func(t *testing.T) {
			f := newUpgradeProbeFixture(t)
			f.o.UpgradeWatch = time.Second
			health := f.o.Health
			var watching atomic.Bool
			var checks atomic.Int32
			inFlight := make(chan struct{})
			ended := make(chan error, 1)
			f.o.Health = func(ctx context.Context, pid int) error {
				if !watching.Load() {
					return health(ctx, pid)
				}
				switch checks.Add(1) {
				case 1:
					return errors.New("transient health failure")
				case 2:
					close(inFlight)
					<-ctx.Done()
					ended <- ctx.Err()
					return ctx.Err()
				}
				return health(ctx, pid)
			}
			f.startProbeUpgrade()
			watching.Store(true)
			select {
			case <-inFlight:
			case <-time.After(f.o.UpgradeWatch):
				t.Fatal("second health check did not start")
			}
			want := context.DeadlineExceeded
			if end == "stop" {
				f.stop()
				want = context.Canceled
			}
			select {
			case err := <-ended:
				if !errors.Is(err, want) {
					t.Fatalf("health check returned %v, want %v", err, want)
				}
			case <-time.After(1500 * time.Millisecond):
				t.Fatal("in-flight check outlived the watch")
			}
			time.Sleep(2 * f.o.HealthEvery)
			if checks.Load() != 2 || len(f.starts()) != 2 || alive(f.starts()[1]) != (end == "expiry") {
				t.Fatalf("unexpected child lifetime: checks=%d starts=%v", checks.Load(), f.starts())
			}
			if got := strings.Join(kinds(f.events(t)), ","); got != "upgrade,upgraded" {
				t.Fatalf("cancellation triggered rollback: %s", got)
			}
		})
	}
}

func TestUpgradeWatchIgnoresFailureAtDeadline(t *testing.T) {
	s := supervisor{o: Options{HealthEvery: 5 * time.Millisecond, UpgradeWatch: 150 * time.Millisecond}}
	checks := 0
	s.o.Health = func(ctx context.Context, _ int) error {
		checks++
		switch checks {
		case 1:
			return nil
		case 3:
			// Finish at the deadline without waiting for the context timer.
			until, _ := ctx.Deadline()
			time.Sleep(time.Until(until))
		}
		return errors.New("health failed")
	}
	lost := make(chan time.Time, 1)
	s.probeChild(t.Context(), 0, modeUpgrade, time.Time{}, make(chan time.Time, 1), lost)
	if checks != 3 || len(lost) != 0 {
		t.Fatalf("want readiness and two checks without rollback, got %d probes, %d losses", checks, len(lost))
	}
}

func TestUpgradeWatchToleratesIntermittentHealthFailures(t *testing.T) {
	f := newUpgradeProbeFixture(t)
	f.o.UpgradeWatch = time.Second
	var watching atomic.Bool
	var checks atomic.Int32
	health := f.o.Health
	f.o.Health = func(ctx context.Context, pid int) error {
		if watching.Load() {
			switch checks.Add(1) {
			case 1, 3:
				return errors.New("transient health failure")
			}
		}
		return health(ctx, pid)
	}
	f.startProbeUpgrade()
	watching.Store(true)
	f.waitFor("four health checks during the watch", f.o.UpgradeWatch, func() bool { return checks.Load() >= 4 })
	events := f.events(t)
	if got := strings.Join(kinds(events), ","); got != "upgrade,upgraded" {
		t.Fatalf("events %s", got)
	}
	time.Sleep(time.Until(events[1].Time.Add(f.o.UpgradeWatch + 2*f.o.HealthEvery)))
	atEnd := checks.Load()
	time.Sleep(3 * f.o.HealthEvery)
	if n := checks.Load(); n != atEnd || !f.up(2) || !alive(f.starts()[1]) {
		t.Fatalf("after the watch: checks %d → %d, starts %v", atEnd, n, f.starts())
	}
}

// Before the previous binary runs again, what the new one wrote under the
// backup roots is copied aside (BG21-03): the previous binary may drop
// fields it does not know when it rewrites them.
func TestRollbackBacksUpWhatTheNewBinaryWrote(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "state")
	link := filepath.Join(dir, "state-link") // the roots may be reached by a symlink
	os.MkdirAll(root, 0700)
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(root, "old.json")
	os.WriteFile(old, []byte("{}"), 0600)
	hour := time.Now().Add(-time.Hour)
	os.Chtimes(old, hour, hour)
	newExe := filepath.Join(dir, "bin", "9.9-new", "argo")
	os.MkdirAll(filepath.Dir(newExe), 0700)
	if err := os.Symlink(os.Args[0], newExe); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(link, "supervise") // inside a root: never copied
	f := newFixture(t, "upgrade,panic,panic,ok", "FAKE_UPGRADE_EXE="+newExe, "FAKE_WRITE="+root, "FAKE_STATE="+state)
	f.state, f.o.StateDir = state, state
	f.o.Backup = map[string]string{"state": link}
	// BG213-01: user files under the state root (uploads) are no state: a
	// rollback does not copy them, however new.
	uploads := filepath.Join(root, "uploads")
	os.MkdirAll(uploads, 0700)
	os.WriteFile(filepath.Join(uploads, "screenshot.png"), []byte("png"), 0600)
	later := time.Now().Add(time.Hour)
	os.Chtimes(filepath.Join(uploads, "screenshot.png"), later, later)
	f.o.Skip = []string{filepath.Join(link, "uploads")}
	backups := filepath.Join(root, "supervise", "rollback-backups")
	for i := 0; i < 5; i++ {
		os.MkdirAll(filepath.Join(backups, fmt.Sprintf("20200101T00000%dZ", i)), 0700)
	}
	f.start()
	f.waitFor("rollback", 20*time.Second, func() bool { return f.up(4) })
	ev := f.events(t)
	msg := ev[len(ev)-1].Message
	entries, _ := os.ReadDir(backups)
	if len(entries) != 5 || entries[0].Name() != "20200101T000001Z" {
		t.Fatalf("backups %v, want the newest 5", entries)
	}
	got := filepath.Join(state, "rollback-backups", entries[4].Name())
	var files []string
	filepath.WalkDir(got, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(got, p)
			files = append(files, rel)
		}
		return nil
	})
	if strings.Join(files, ",") != "state/new/pin*?[1].json" {
		t.Fatalf("backed up %v", files)
	}
	if b, _ := os.ReadFile(filepath.Join(got, "state", "new", "pin*?[1].json")); string(b) != `{"pinned":true}` {
		t.Fatalf("copy %q", b)
	}
	if ev[len(ev)-1].Kind != KindRollback || !strings.Contains(msg, "1 个文件已备份到 "+got) || !strings.Contains(msg, "locked.json") {
		t.Fatalf("rollback message %q", msg)
	}
}

// A rollback leaves a link alone that no longer names the failed binary.
func TestRollbackKeepsAMovedLink(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad")
	writeScript(t, bad, "exit 1")
	f := newFixture(t, "upgrade,ok", "FAKE_UPGRADE_EXE="+bad)
	link := filepath.Join(dir, "argo")
	os.Symlink("/somewhere/else", link)
	f.o.Link = link
	f.start()
	f.waitFor("rollback", 10*time.Second, func() bool { return f.up(2) })
	if target, _ := os.Readlink(link); target != "/somewhere/else" {
		t.Fatalf("link moved to %s", target)
	}
	ev := f.events(t)
	if !strings.Contains(ev[len(ev)-1].Message, "已不指向新版本，未改动") {
		t.Fatalf("rollback message %q", ev[len(ev)-1].Message)
	}
}

func newRemovablePrevious(t *testing.T) *fixture {
	t.Helper()
	f := newUpgradeProbeFixture(t)
	f.o.Exe = filepath.Join(f.dir, "old")
	writeScript(t, f.o.Exe, `exec "$FAKE_TEST_EXE" "$@"`)
	f.o.Env = append(f.o.Env, "FAKE_TEST_EXE="+os.Args[0])
	return f
}

// A later install has switched the link to C and removed A while B is
// under observation. Restart B without restoring state for A or starting C.
func TestRollbackMissingPreviousRestartsCurrent(t *testing.T) {
	f := newRemovablePrevious(t)
	old := f.o.Exe
	f.o.BeforeRollback = func(string, os.FileInfo) (string, error) {
		t.Error("attempted to restore state for a missing binary")
		return "", nil
	}
	f.startProbeUpgrade()
	later := filepath.Join(f.dir, "later")
	writeScript(t, later, "exit 1")
	if err := os.Symlink(later, f.o.Link+".next"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f.o.Link+".next", f.o.Link); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(probeReadyFile(f.dir, f.starts()[1])); err != nil {
		t.Fatal(err)
	}
	f.waitFor("current version restarted", 5*time.Second, func() bool { return f.up(3) })
	if exes := f.exes(); exes[2] != exes[1] {
		t.Fatalf("starts: %v", exes)
	}
	if target, err := os.Readlink(f.o.Link); err != nil || target != later {
		t.Fatalf("link → %q, %v", target, err)
	}
	events := f.events(t)
	if strings.Join(kinds(events), ",") != "upgrade,upgraded,crash" || !strings.Contains(events[2].Message, old) ||
		!strings.Contains(events[2].Message, "回滚失败") || len(mustReadRollbacks(t, f.state)) != 0 {
		t.Fatalf("failed rollback: %+v", events)
	}
}

func TestRollbackUsesRelocatedOriginalOnly(t *testing.T) {
	dir := t.TempDir()
	old, saved := filepath.Join(dir, "argo"), filepath.Join(dir, "previous")
	// The candidate and the saved original have the same cleaned spelling.
	if err := os.MkdirAll(filepath.Join(dir, "new", "child"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("new/child", filepath.Join(dir, "step")); err != nil {
		t.Fatal(err)
	}
	newExe := dir + "/step/../previous"
	writeScript(t, old, "exit 0")
	writeScript(t, newExe, "exit 1")
	image, err := os.Stat(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(old, saved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(newExe, old); err != nil {
		t.Fatal(err)
	}
	prev := previousBinary{exe: old, saved: saved, image: image}
	if got, err := prev.executable(newExe); err != nil || got.Path != saved || !os.SameFile(got.Image, image) {
		t.Fatalf("relocated binary: %q %v", got.Path, err)
	}
	if err := os.Rename(saved, saved+".moved"); err != nil {
		t.Fatal(err)
	}
	writeScript(t, saved, "exit 0")
	if got, err := prev.executable(newExe); err == nil {
		t.Fatalf("accepted replacement %q", got.Path)
	}
}

func TestRollbackProbeErrorKeepsCandidate(t *testing.T) {
	f := newUpgradeProbeFixture(t)
	f.o.BeforeRollback = func(string, os.FileInfo) (string, error) {
		return "", errors.New("version --json failed")
	}
	checkFailedRollback(t, f, "version --json failed")
}

func TestRollbackLosesPreviousDuringStateRestore(t *testing.T) {
	f := newRemovablePrevious(t)
	f.o.BeforeRollback = func(string, os.FileInfo) (string, error) {
		return "", os.Remove(f.o.Exe)
	}
	checkFailedRollback(t, f, f.o.Exe)
	if _, err := os.Stat(f.o.Exe); !os.IsNotExist(err) {
		t.Fatalf("old executable was not removed: %v", err)
	}
}

func checkFailedRollback(t *testing.T, f *fixture, reason string) {
	t.Helper()
	f.o.Env = append(f.o.Env, "FAKE_PLAN=upgrade,fail,ok")
	f.start()
	f.waitFor("retry after failed rollback", 5*time.Second, func() bool {
		return f.up(3) || len(mustReadRollbacks(t, f.state)) != 0
	})
	if history := mustReadRollbacks(t, f.state); len(history) != 0 {
		t.Fatalf("recorded a failed rollback: %+v", history)
	}
	exes := f.exes()
	if target, err := os.Readlink(f.o.Link); err != nil || target != exes[1] || exes[2] != target {
		t.Fatalf("starts %v, link → %q, %v", exes, target, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.reports[len(f.reports)-1]
	if st.Rollbacks != 0 || strings.Join(kinds(st.Events), ",") != "upgrade,crash" ||
		!strings.Contains(st.Events[1].Message, reason) {
		t.Fatalf("failed rollback: %+v", st)
	}
}

// upgrade.json must name an absolute executable; anything else is a plain
// crash and serve restarts on the same binary.
func TestUpgradeFileIsValidated(t *testing.T) {
	dir := t.TempDir()
	notExec := filepath.Join(dir, "data")
	os.WriteFile(notExec, []byte("x"), 0644)
	cwd, _ := os.Getwd()
	relExec, err := filepath.Rel(cwd, os.Args[0]) // exists and runs, but relative
	if err != nil {
		t.Fatal(err)
	}
	for _, exe := range []string{relExec, notExec, filepath.Join(dir, "missing")} {
		os.MkdirAll(dir, 0700)
		if err := WriteUpgrade(dir, Upgrade{Exe: exe}); err != nil {
			t.Fatal(err)
		}
		if _, err := takeUpgrade(dir); err == nil {
			t.Fatalf("accepted %s", exe)
		}
		if _, err := os.Stat(UpgradeFile(dir)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("upgrade.json not consumed")
		}
	}
	f := newFixture(t, "upgrade,ok", "FAKE_UPGRADE_EXE=relative/argo")
	f.start()
	f.waitFor("restart on the same binary", 10*time.Second, func() bool {
		return f.up(2)
	})
	if k := kinds(f.events(t)); strings.Join(k, ",") != "crash" {
		t.Fatalf("events %v", k)
	}
}

// A full disk under events.jsonl is reported as such, not swallowed.
func TestEventWriteNoSpaceIsReported(t *testing.T) {
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip("no /dev/full")
	}
	s := newRecordingSupervisor(t)
	if err := os.Symlink("/dev/full", EventsFile(s.o.StateDir)); err != nil {
		t.Fatal(err)
	}
	s.record(Event{Kind: KindCrash, Message: "x"})
	k := kinds(s.status.Events)
	if strings.Join(k, ",") != "crash,log_error" || !strings.Contains(s.status.Events[1].Message, "ENOSPC") {
		t.Fatalf("events %+v", s.status.Events)
	}
	if len(s.pending) != 2 {
		t.Fatalf("alerts pending %v", s.pending)
	}
}

// A local/private rollback link must never touch the user's CLI link.
func TestRollbackUsesOnlyConfiguredPrivateLink(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad")
	writeScript(t, bad, "exit 1")
	f := newFixture(t, "upgrade,ok", "FAKE_UPGRADE_EXE="+bad)
	private := filepath.Join(dir, "private", "bin", "argo")
	child := filepath.Join(filepath.Dir(private), "child")
	if err := os.MkdirAll(child, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bad, private); err != nil {
		t.Fatal(err)
	}
	userLink := filepath.Join(dir, "home", ".local", "bin", "argo")
	if err := os.MkdirAll(filepath.Dir(userLink), 0755); err != nil {
		t.Fatal(err)
	}
	// Both links name the same candidate. Only the private one was upgraded.
	if err := os.Symlink(bad, userLink); err != nil {
		t.Fatal(err)
	}
	f.o.Dir = filepath.Dir(userLink)
	if err := os.Symlink(child, filepath.Join(f.o.Dir, "step")); err != nil {
		t.Fatal(err)
	}
	f.o.Link = "step/../argo"
	f.start()
	f.waitFor("rollback", 10*time.Second, func() bool { return f.up(2) })
	if target, err := os.Readlink(private); err != nil || target != os.Args[0] {
		t.Errorf("private link → %q %v, want %q", target, err, os.Args[0])
	}
	if target, err := os.Readlink(userLink); err != nil || target != bad {
		t.Fatalf("user link changed → %q %v", target, err)
	}
}

// D68: the handover is an upgrade entry. A binary the preflight refuses is
// never started; the current one comes back, and the refusal is recorded.
func TestHandoverPreflightRefusalKeepsTheCurrentBinary(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bin", "9.9-new", "argo")
	writeScript(t, bad, `echo "must not start" >&2; exit 1`)
	f := newFixture(t, "upgrade,ok", "FAKE_UPGRADE_EXE="+bad, "FAKE_UPGRADE_CONFIRM=abc123")
	// An older child already moved the link. Never remove an unrelated
	// file at the deterministic temporary name formerly used for rollback.
	f.o.Link = filepath.Join(dir, "argo")
	if err := os.Symlink(bad, f.o.Link); err != nil {
		t.Fatal(err)
	}
	other := fmt.Sprintf("%s.rollback-%d", f.o.Link, os.Getpid())
	if err := os.WriteFile(other, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	var got []string
	var mu sync.Mutex
	f.o.Preflight = func(exe, confirm string) error {
		mu.Lock()
		got = append(got, exe, confirm)
		mu.Unlock()
		return errors.New("读不了这台机器上的状态")
	}
	f.start()
	f.waitFor("current binary back", 10*time.Second, func() bool { return f.up(2) })
	if target, err := os.Readlink(f.o.Link); err != nil || target != f.o.Exe {
		t.Fatalf("refused upgrade link → %s, %v", target, err)
	}
	if body, err := os.ReadFile(other); err != nil || string(body) != "keep" {
		t.Fatalf("rollback changed an unrelated file: %q %v", body, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 || got[0] != bad || got[1] != "abc123" {
		t.Fatalf("preflight saw %v", got)
	}
	ev := f.events(t)
	if k := kinds(ev); strings.Join(k, ",") != KindUpgradeRefused {
		t.Fatalf("events %v", k)
	}
	if !strings.Contains(ev[0].Message, "读不了这台机器上的状态") {
		t.Fatalf("message %q", ev[0].Message)
	}
}

// BG53-01: a rollback makes the state readable by the previous binary before
// that binary starts again, and the rollback event says what was put back.
func TestRollbackPreparesTheStateBeforeThePreviousBinaryStarts(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bin", "9.9-bad", "argo")
	writeScript(t, bad, `exit 1`)
	f := newFixture(t, "upgrade,ok", "FAKE_UPGRADE_EXE="+bad)
	var calls []string
	var startsAtCall int
	f.o.BeforeRollback = func(prev string, _ os.FileInfo) (string, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		calls = append(calls, prev)
		startsAtCall = len(f.starts())
		return "；换回 1 个文件", nil
	}
	f.start()
	f.waitFor("rollback", 10*time.Second, func() bool { return f.up(2) })
	f.mu.Lock()
	got, at := append([]string{}, calls...), startsAtCall
	f.mu.Unlock()
	if len(got) != 1 || got[0] != os.Args[0] || at != 1 {
		t.Fatalf("BeforeRollback calls %v with %d earlier starts of the previous binary, want once with 1", got, at)
	}
	ev := f.events(t)
	if last := ev[len(ev)-1]; last.Kind != KindRollback || !strings.Contains(last.Message, "换回 1 个文件") {
		t.Fatalf("rollback event %+v", last)
	}
}

func TestWatchPTYDTransientTimeoutWhileAliveNoFalseAlert(t *testing.T) {
	ptyd, exited := sleeper(t)

	var timedOut atomic.Bool
	var pings atomic.Int32
	s := newRecordingSupervisor(t)
	s.o.PTYDEvery = 5 * time.Millisecond
	s.o.PTYDPing = func() (int, error) {
		pings.Add(1)
		if timedOut.Load() {
			return 0, errors.New("i/o timeout")
		}
		select {
		case <-exited:
			return 0, errors.New("connection refused")
		default:
			return ptyd.Pid, nil
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.watchPTYD(ctx)
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()

	waitUntil := func(desc string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", desc)
	}

	waitUntil("initial ptyd pid", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.status.PTYD == ptyd.Pid
	})

	// Simulate several transient health-check timeouts while ptyd stays alive.
	timedOut.Store(true)
	before := pings.Load()
	waitUntil("multiple timeout ticks", func() bool { return pings.Load() >= before+5 })

	s.mu.Lock()
	if len(s.status.Events) != 0 || s.status.PTYD != ptyd.Pid {
		s.mu.Unlock()
		t.Fatalf("transient timeout fired alert or cleared PTYD: pid=%d events=%+v", s.status.PTYD, s.status.Events)
	}
	s.mu.Unlock()

	// Recover from transient timeout: still 0 alerts.
	timedOut.Store(false)
	before = pings.Load()
	waitUntil("recovery ticks", func() bool { return pings.Load() >= before+3 })
	s.mu.Lock()
	if len(s.status.Events) != 0 || s.status.PTYD != ptyd.Pid {
		s.mu.Unlock()
		t.Fatalf("recovery fired alert or changed PTYD: pid=%d events=%+v", s.status.PTYD, s.status.Events)
	}
	s.mu.Unlock()

	// Real exit: emits exactly 1 KindPTYDExit and clears Status.PTYD.
	ptyd.Kill()
	waitUntil("real ptyd exit alert", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.status.Events) == 1 && s.status.Events[0].Kind == KindPTYDExit && s.status.PTYD == 0
	})
}

func TestWatchPTYDEdgeCases(t *testing.T) {
	type ping struct {
		pid      int
		err      error
		start    map[int]string
		alivePID int
	}
	timeout := errors.New("timeout")
	runSteps := func(t *testing.T, steps []ping) []Event {
		t.Helper()
		s := newRecordingSupervisor(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var current ping
		next := 0
		s.o.PTYDEvery = time.Millisecond
		s.o.PTYDPing = func() (int, error) {
			if next == len(steps) {
				// The final failed ping sees the last process snapshot.
				cancel()
				return 0, timeout
			}
			current = steps[next]
			next++
			return current.pid, current.err
		}
		s.procStart = func(pid int) string { return current.start[pid] }
		s.procAlive = func(pid int) bool { return pid == current.alivePID }
		s.watchPTYD(ctx)
		return s.status.Events
	}

	t.Run("timeout then replacement fires one alert", func(t *testing.T) {
		ev := runSteps(t, []ping{
			{pid: 100, start: map[int]string{100: "s1"}},
			{err: timeout, start: map[int]string{100: "s1"}},
			{pid: 200, start: map[int]string{200: "s2"}},
		})
		if len(ev) != 1 || ev[0].Kind != KindPTYDExit || ev[0].PID != 100 || !strings.Contains(ev[0].Message, "新的 ptyd 200") {
			t.Fatalf("timeout+replacement events: %+v", ev)
		}
	})

	t.Run("empty procStart still alerts on timeout", func(t *testing.T) {
		ev := runSteps(t, []ping{{pid: 100}, {err: timeout}})
		if len(ev) != 1 || ev[0].Kind != KindPTYDExit || ev[0].PID != 100 {
			t.Fatalf("empty procStart suppressed alert: %+v", ev)
		}
	})

	t.Run("same PID reused with different start token alerts", func(t *testing.T) {
		ev := runSteps(t, []ping{
			{pid: 100, start: map[int]string{100: "s1"}},
			{pid: 100, start: map[int]string{100: "s2"}},
		})
		if len(ev) != 1 || ev[0].Kind != KindPTYDExit || ev[0].PID != 100 || !strings.Contains(ev[0].Message, "新的 ptyd 100") {
			t.Fatalf("same-PID reuse events: %+v", ev)
		}
	})

	t.Run("empty start does not wipe existing start and late start populates", func(t *testing.T) {
		ev := runSteps(t, []ping{
			{pid: 100},
			{pid: 100, start: map[int]string{100: "s1"}},
			{pid: 100},
			{err: timeout, start: map[int]string{100: "s1"}},
		})
		if len(ev) != 0 {
			t.Fatalf("unexpected alert after late start population: %+v", ev)
		}
	})

	t.Run("transient empty procStart while PID still alive does not alert", func(t *testing.T) {
		ev := runSteps(t, []ping{
			{pid: 100, start: map[int]string{100: "s1"}, alivePID: 100},
			{err: timeout, alivePID: 100},
			{pid: 100, start: map[int]string{100: "s1"}, alivePID: 100},
		})
		if len(ev) != 0 {
			t.Fatalf("transient /proc read error emitted false alert: %+v", ev)
		}
	})

	t.Run("empty procStart with dead PID alerts", func(t *testing.T) {
		ev := runSteps(t, []ping{
			{pid: 100, start: map[int]string{100: "s1"}, alivePID: 100},
			{err: timeout},
		})
		if len(ev) != 1 || ev[0].Kind != KindPTYDExit || ev[0].PID != 100 {
			t.Fatalf("dead PID did not emit KindPTYDExit: %+v", ev)
		}
	})

	t.Run("reused PID start mismatch during timeout alerts even if PID alive", func(t *testing.T) {
		ev := runSteps(t, []ping{
			{pid: 100, start: map[int]string{100: "s1"}, alivePID: 100},
			{err: timeout, start: map[int]string{100: "s2"}, alivePID: 100},
		})
		if len(ev) != 1 || ev[0].Kind != KindPTYDExit || ev[0].PID != 100 {
			t.Fatalf("PID reuse during timeout did not alert: %+v", ev)
		}
	})
}

func TestRunChildDoesNotBlockExitBehindSlowFlushAndSingleFlight(t *testing.T) {
	f := newFixture(t, "ok")
	f.o.NotifyEvery = 20 * time.Millisecond
	f.o.BackoffMin = 50 * time.Millisecond

	reportEntered := make(chan struct{})
	reportCanceled := make(chan struct{})
	var firstReportOnce sync.Once
	var active atomic.Int32
	var maxActive atomic.Int32

	f.o.Report = func(ctx context.Context, st Status) error {
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer active.Add(-1)

		first := false
		firstReportOnce.Do(func() { first = true })
		if first {
			close(reportEntered)
			// Simulate a stalled control.sock that only unblocks when childCtx
			// cancels (or after 5s timeout).
			select {
			case <-ctx.Done():
				close(reportCanceled)
				return ctx.Err()
			case <-time.After(5 * time.Second):
				return context.DeadlineExceeded
			}
		}
		f.mu.Lock()
		f.reports = append(f.reports, st)
		f.mu.Unlock()
		return nil
	}

	f.start()
	select {
	case <-reportEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("first Report did not start")
	}

	// Let several NotifyEvery ticks fire while first Report is blocked to prove
	// the background flush worker stays single-flight.
	time.Sleep(100 * time.Millisecond)
	if m := maxActive.Load(); m != 1 {
		t.Fatalf("concurrent Report calls = %d, want 1 (single-flight)", m)
	}

	// Kill serve #1 while first Report is still blocked: runChild must observe
	// <-done and restart serve #2 promptly instead of waiting 5s.
	pid1 := f.starts()[0]
	killAt := time.Now()
	_ = syscall.Kill(pid1, syscall.SIGKILL)

	select {
	case <-reportCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight Report context was not canceled when serve exited")
	}

	f.waitFor("fast restart after kill during slow flush", 3*time.Second, func() bool {
		return f.up(2)
	})
	if elapsed := time.Since(killAt); elapsed > 3*time.Second {
		t.Fatalf("restart blocked behind slow flush: elapsed=%v", elapsed)
	}
	if m := maxActive.Load(); m != 1 {
		t.Fatalf("concurrent Report calls after restart = %d, want 1 (single-flight)", m)
	}
	f.stop()
}

func TestRecordPrunesEvictedPendingAlertIDs(t *testing.T) {
	s := newRecordingSupervisor(t)

	// Record more alerts than MaxEvents: s.pending must stay bounded to
	// retained events only.
	totalAlerts := MaxEvents + 25
	for i := 0; i < totalAlerts; i++ {
		s.record(Event{Kind: KindCrash, Message: fmt.Sprintf("crash-%d", i)})
	}

	if len(s.status.Events) != MaxEvents {
		t.Fatalf("len(Events) = %d, want %d", len(s.status.Events), MaxEvents)
	}
	if len(s.pending) != MaxEvents {
		t.Fatalf("len(pending) = %d, want %d (evicted alert IDs leaked)", len(s.pending), MaxEvents)
	}
	retained := make(map[string]bool, len(s.status.Events))
	for _, ev := range s.status.Events {
		retained[ev.ID] = true
	}
	for _, id := range s.pending {
		if !retained[id] {
			t.Fatalf("pending retained evicted alert ID %q", id)
		}
	}

	// Now push MaxEvents non-alert events so every prior alert is evicted:
	// s.pending must drain to 0.
	for i := 0; i < MaxEvents; i++ {
		s.record(Event{Kind: KindUpgrade, Message: fmt.Sprintf("upgrade-%d", i)})
	}
	if len(s.pending) != 0 {
		t.Fatalf("len(pending) after evicting all alerts = %d, want 0 (%v)", len(s.pending), s.pending)
	}
}

func mustReadRollbacks(t *testing.T, dir string) []RolledBack {
	t.Helper()
	list, err := LoadRolledBack(dir)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func TestRecordRolledBackPreservesUnreadableHistory(t *testing.T) {
	dir := t.TempDir()
	file := RolledBackFile(dir)
	if err := os.WriteFile(file, []byte("truncated"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := recordRolledBack(dir, RolledBack{Exe: os.Args[0], SHA256: strings.Repeat("a", 64), Reason: "failed"}); err == nil {
		t.Fatal("discarded unreadable history")
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != "truncated" {
		t.Fatalf("history changed: %q, %v", got, err)
	}
}

func TestRunWatchPTYDContextCancelsAndDrainsBeforeLogClose(t *testing.T) {
	ptydProc, _ := sleeper(t)

	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	logPath := filepath.Join(dir, "loomd.log")
	logWriter, err := logrotate.Open(logPath, logrotate.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logWriter.Close() })

	var pingCalls atomic.Int32
	pingBlocked := make(chan struct{})
	var pingExited atomic.Bool

	f := newFixture(t, "ok")
	f.state = stateDir
	f.o.StateDir = stateDir
	f.o.Log = logWriter
	f.o.PTYDEvery = 5 * time.Millisecond
	f.o.PTYDPing = nil
	f.o.PTYDPingContext = func(ctx context.Context) (int, error) {
		n := pingCalls.Add(1)
		if n == 1 {
			// Record a live PID first so any unguarded post-cancel error would
			// attempt to log/record a ptyd timeout or exit event.
			return ptydProc.Pid, nil
		}
		if n == 2 {
			close(pingBlocked)
		}
		<-ctx.Done()
		pingExited.Store(true)
		return 0, ctx.Err()
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() {
		runDone <- Run(ctx, f.o)
	}()

	select {
	case <-pingBlocked:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("watchPTYD did not enter blocking PTYDPingContext")
	}

	cancel()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Run returned error on shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not exit promptly after context cancel")
	}

	// watchPTYD must have already exited before Run returned.
	if !pingExited.Load() {
		t.Fatal("Run returned before watchPTYD goroutine exited (goroutine leak)")
	}

	// Immediately closing o.Log (as cmd/loomd/supervise.go defer log.Close() does)
	// must not race with any stray watchPTYD write or emit KindLogError / KindPTYDExit.
	if err := logWriter.Close(); err != nil {
		t.Fatalf("log close: %v", err)
	}
	time.Sleep(30 * time.Millisecond)

	events, err := ReadEvents(stateDir, 50)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadEvents: %v", err)
	}
	for _, ev := range events {
		if ev.Kind == KindLogError || ev.Kind == KindPTYDExit {
			t.Fatalf("unexpected post-shutdown event: %+v", ev)
		}
	}
	if logBytes, err := os.ReadFile(logPath); err == nil {
		text := string(logBytes)
		if strings.Contains(text, "暂未响应") || strings.Contains(text, "已退出") {
			t.Fatalf("unexpected watchPTYD shutdown log line:\n%s", text)
		}
	}
}

func TestWatchPTYDConsumesHandoffMarkerWithoutFalseAlert(t *testing.T) {
	type ping struct {
		pid      int
		err      error
		start    map[int]string
		alivePID int
	}
	timeout := errors.New("timeout")
	run := func(steps []ping, handoff func(int) bool) []Event {
		s := newRecordingSupervisor(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var current ping
		next := 0
		s.o.PTYDEvery = time.Millisecond
		s.o.PTYDConsumeHandoff = handoff
		s.o.PTYDPing = func() (int, error) {
			if next == len(steps) {
				cancel()
				return 0, timeout
			}
			current = steps[next]
			next++
			return current.pid, current.err
		}
		s.procStart = func(pid int) string { return current.start[pid] }
		s.procAlive = func(pid int) bool { return pid == current.alivePID }
		s.watchPTYD(ctx)
		return s.status.Events
	}
	t.Run("replacement with marker logs handoff and emits no alert", func(t *testing.T) {
		var consumed []int
		ev := run([]ping{
			{pid: 100, start: map[int]string{100: "s1"}},
			{pid: 200, start: map[int]string{200: "s2"}},
		}, func(pid int) bool { consumed = append(consumed, pid); return pid == 100 })
		if len(ev) != 0 || len(consumed) != 1 || consumed[0] != 100 {
			t.Fatalf("events=%+v consumed=%v", ev, consumed)
		}
	})
	t.Run("replacement without marker still emits ptyd_exit", func(t *testing.T) {
		ev := run([]ping{
			{pid: 100, start: map[int]string{100: "s1"}},
			{pid: 200, start: map[int]string{200: "s2"}},
		}, func(int) bool { return false })
		if len(ev) != 1 || ev[0].Kind != KindPTYDExit || ev[0].PID != 100 {
			t.Fatalf("events=%+v", ev)
		}
	})
	t.Run("exit with marker emits no alert", func(t *testing.T) {
		var consumed []int
		ev := run([]ping{
			{pid: 100, start: map[int]string{100: "s1"}, alivePID: 100},
			{err: timeout},
		}, func(pid int) bool { consumed = append(consumed, pid); return pid == 100 })
		if len(ev) != 0 || len(consumed) != 1 || consumed[0] != 100 {
			t.Fatalf("events=%+v consumed=%v", ev, consumed)
		}
	})
	t.Run("exit without marker emits ptyd_exit", func(t *testing.T) {
		ev := run([]ping{
			{pid: 100, start: map[int]string{100: "s1"}, alivePID: 100},
			{err: timeout},
		}, func(int) bool { return false })
		if len(ev) != 1 || ev[0].Kind != KindPTYDExit || ev[0].PID != 100 {
			t.Fatalf("events=%+v", ev)
		}
	})
}
