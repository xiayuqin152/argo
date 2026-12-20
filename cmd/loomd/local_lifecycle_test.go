package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/paths"
	"loom/internal/procid"
	"loom/internal/statefile/statefiletest"
	"loom/internal/supervise"
)

// The fake processes only carry this port in argv. They never listen.
const fakeLocalPort = 23456

func stubLocalPort(t *testing.T, free bool) {
	t.Helper()
	original := portFree
	t.Cleanup(func() { portFree = original })
	portFree = func(port int) bool {
		if port != fakeLocalPort {
			t.Fatalf("checked port %d, want %d", port, fakeLocalPort)
		}
		return free
	}
}

// fakeLoomdBinary supplies a live Argo process image and an old version
// report without opening a listener. Startup flags are left for callers
// to verify through the process's argv.
func fakeLoomdBinary(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	statefiletest.Write(t, src, []byte(`package main

import (
	"os"
	"time"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "version" && os.Args[2] == "--json" {
		os.Stdout.WriteString("{\"version\":\"1.0.9\",\"commit\":\"old\",\"build\":109,\"ptyd\":1}")
		return
	}
	time.Sleep(24 * time.Hour)
}
`))
	bin := filepath.Join(dir, "argo")
	if out, err := exec.Command(goTool(t), "build", "-o", bin, src).CombinedOutput(); err != nil {
		t.Fatalf("build fake argo: %v %s", err, out)
	}
	return bin
}

func startFakeLoomd(t *testing.T, bin string, args ...string) *exec.Cmd {
	t.Helper()
	// Hand the lifetime lock to the sleeping process. Only the fixture
	// child retains the descriptor when this function returns.
	var lock *os.File
	var err error
	if args[0] == "_supervise" {
		dir, e := paths.State("supervise")
		if e != nil {
			t.Fatal(e)
		}
		lock, err = supervise.LockIdle(dir)
	} else {
		lock, err = lockServePID(syscall.LOCK_EX)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	cmd := exec.Command(bin, args...)
	cmd.ExtraFiles = []*os.File{lock}
	devnull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = devnull, devnull
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
		devnull.Close()
	})
	return cmd
}

func fakeLocalStatus(serve, supervisor *exec.Cmd, port int) localStatus {
	s := localStatus{
		Schema: localStatusSchema, PID: serve.Process.Pid, Start: procid.Start(serve.Process.Pid),
		Exec: procid.Executable(serve.Process.Pid), Port: port,
		Bound: fmt.Sprintf("127.0.0.1:%d", port), Mode: "local", Version: "test", Commit: "test",
	}
	if supervisor != nil {
		s.Supervisor = supervisor.Process.Pid
		s.SupervisorStart = procid.Start(supervisor.Process.Pid)
		s.SupervisorExec = procid.Executable(supervisor.Process.Pid)
	}
	return s
}

// Record the identity of a fixture that already holds the serve PID lock.
func writeFakeServeIdentity(t *testing.T, s localStatus) string {
	t.Helper()
	path, err := pidFile()
	if err != nil {
		t.Fatal(err)
	}
	statefiletest.Write(t, filepath.Join(filepath.Dir(path), "loomd.exec"), []byte(s.Exec+"\n"))
	statefiletest.Write(t, path, []byte(fmt.Sprintln(s.PID, s.Port, s.Start)))
	return path
}

func waitGoneForTest(t *testing.T, pid int, start string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cur := procid.Start(pid); cur == "" || cur != start {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("process %d did not exit", pid)
}

func TestStopStopsOwnedSupervisorAfterServeDied(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	bin := fakeLoomdBinary(t)
	port := fakeLocalPort
	tokenPath := filepath.Join(t.TempDir(), "token")
	sup := startFakeLoomd(t, bin, "_supervise", "--port", strconv.Itoa(port), "--token-file", tokenPath, "--local")
	serve := startFakeLoomd(t, bin, "serve", "--local", "--port", strconv.Itoa(port), "--token-file", tokenPath)
	s := fakeLocalStatus(serve, sup, port)
	if err := writeLocalStatus(s); err != nil {
		t.Fatal(err)
	}
	args := []string{"stop", "--if-local", strconv.Itoa(port), strconv.Itoa(s.PID), s.Start, strconv.Itoa(s.Supervisor), s.SupervisorStart}
	// PID reuse, a different supervisor, and absence of a supervisor are
	// distinct expectations even on the same port in the same state root.
	for i, stale := range map[int]string{2: "12345", 3: "1", 4: "old", 5: "1", 6: "old"} {
		previous := append([]string(nil), args...)
		previous[i] = stale
		if err := run(previous); commandExitCode(err) != 1 {
			t.Fatalf("stale argument %d: %v", i, err)
		}
	}
	if err := run(args[:5]); commandExitCode(err) != 1 {
		t.Fatalf("unexpected supervisor: %v", err)
	}
	if err := run(args[:6]); commandExitCode(err) != 2 {
		t.Fatalf("incomplete supervisor: %v", err)
	}
	if got, err := readLocalStatus(); err != nil || got != s || processGone(s.PID, s.Start) || processGone(s.Supervisor, s.SupervisorStart) {
		t.Fatalf("conditional stop changed the replacement: %+v %v", got, err)
	}

	// A conditional upgrade must leave a restarting supervisor alone.
	// Manual stop still stops that verified supervisor and removes its record.
	if err := syscall.Kill(serve.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitGoneForTest(t, serve.Process.Pid, s.Start)
	if err := run(args); commandExitCode(err) != 1 || processGone(s.Supervisor, s.SupervisorStart) {
		t.Fatalf("conditional stop during supervisor recovery: %v", err)
	}
	if err := run([]string{"stop"}); err != nil {
		t.Fatal(err)
	}
	waitGoneForTest(t, sup.Process.Pid, s.SupervisorStart)
	if _, err := readLocalStatus(); !os.IsNotExist(err) {
		t.Fatalf("record remained after stop: %v", err)
	}
	if err := run(args); commandExitCode(err) != 1 {
		t.Fatalf("missing local record fell through to manual stop: %v", err)
	}
}

func TestStartDoesNotDeleteRecordOfRestartingOwner(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	oldWait := localRestartWait
	localRestartWait = 200 * time.Millisecond
	defer func() { localRestartWait = oldWait }()
	bin := fakeLoomdBinary(t)
	port := fakeLocalPort
	tokenPath := filepath.Join(t.TempDir(), "token")
	sup := startFakeLoomd(t, bin, "_supervise", "--port", strconv.Itoa(port), "--token-file", tokenPath, "--local")
	serve := startFakeLoomd(t, bin, "serve", "--local", "--port", strconv.Itoa(port), "--token-file", tokenPath)
	s := fakeLocalStatus(serve, sup, port)
	if err := writeLocalStatus(s); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(serve.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitGoneForTest(t, serve.Process.Pid, s.Start)
	err := startLocalDaemon(serveOptions{local: true, port: port, tokenFile: tokenPath}, "token")
	if err == nil || !strings.Contains(err.Error(), "第二个 daemon") {
		t.Fatalf("start with a live owned supervisor: %v", err)
	}
	if err := syscall.Kill(sup.Process.Pid, 0); err != nil {
		t.Fatalf("start killed the owned supervisor: %v", err)
	}
	cur, err := readLocalStatus()
	if err != nil || cur.PID != s.PID || cur.Supervisor != s.Supervisor {
		t.Fatalf("start deleted/changed the owned record: %+v %v", cur, err)
	}
}

func exitedLocalStatus(t *testing.T) localStatus {
	t.Helper()
	bin := fakeLoomdBinary(t)
	port := fakeLocalPort
	serve := startFakeLoomd(t, bin, "serve", "--local", "--port", strconv.Itoa(port), "--token-file", filepath.Join(t.TempDir(), "token"))
	s := fakeLocalStatus(serve, nil, port)
	if err := writeLocalStatus(s); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(serve.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitGoneForTest(t, serve.Process.Pid, s.Start)
	return s
}

func TestResolveRemovesOnlyGoneOwnedRecord(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	stubLocalPort(t, true)
	s := exitedLocalStatus(t)
	need, err := resolveLocalRecordForStart(serveOptions{local: true, port: s.Port}, "token")
	if err != nil || !need {
		t.Fatalf("gone owned record: need=%v err=%v", need, err)
	}
	if _, err := readLocalStatus(); !os.IsNotExist(err) {
		t.Fatalf("gone record not removed: %v", err)
	}
}

func TestStopGoneLocalAfterReplacement(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	old := exitedLocalStatus(t)
	// Another window published a different incarnation after stop read old.
	// Even if its lock has since been released, stop must notice the change.
	next := old
	next.PID = os.Getpid()
	next.Start = procid.Start(os.Getpid())
	if err := writeLocalStatus(next); err != nil {
		t.Fatal(err)
	}
	if err := stopLocal(old); err == nil {
		t.Fatal("stop reported success for a different incarnation")
	}
	if got, err := readLocalStatus(); err != nil || got != next {
		t.Fatalf("stop changed the replacement record: %+v %v", got, err)
	}
}

func TestIdleLocksDoNotPublishOldPIDs(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	serve, err := lockPID(fakeLocalPort)
	if err != nil {
		t.Fatal(err)
	}
	serve.Close()
	dir, err := superviseDir()
	if err != nil {
		t.Fatal(err)
	}
	sup, err := supervise.Lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	sup.Close()

	unlock, err := lockIdleServe()
	if err != nil {
		t.Fatal(err)
	}
	if running, err := serveRunning(); running || err != nil {
		t.Errorf("idle serve lock: running=%t err=%v", running, err)
	}
	if pid, _, _, err := readServeRecord(); pid != 0 || err != nil {
		t.Errorf("idle serve record: pid=%d err=%v", pid, err)
	}
	if pid, err := supervise.RunningPID(dir); pid != 0 || err != nil {
		t.Errorf("idle supervisor lock: pid=%d err=%v", pid, err)
	}
	unlock()
	// An exclusive owner that has yet to publish is different from idle.
	sup, err = supervise.LockIdle(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer sup.Close()
	if pid, err := supervise.RunningPID(dir); pid != 0 || err == nil {
		t.Fatalf("unpublished supervisor: pid=%d err=%v", pid, err)
	}
	if c := doctorSupervise(dir, time.Now()); c.Status != "unknown" || !strings.Contains(c.Detail, "PID 尚未就绪") {
		t.Fatalf("doctor on unpublished supervisor: %+v", c)
	}
	if _, err := planUninstall(); err == nil || !strings.Contains(err.Error(), "PID 尚未就绪") {
		t.Fatalf("uninstall on unpublished supervisor: %v", err)
	}
	if err := stopCommand(); err == nil {
		t.Fatal("stop overlooked an unpublished supervisor")
	}
}

func TestStopGoneLocalRefusesRedirectedLocks(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	old := exitedLocalStatus(t)
	for _, name := range []string{"supervise", "supervise/supervisor.pid", "loomd.pid", "loomd.launch.lock"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			if err := writeLocalStatus(old); err != nil {
				t.Fatal(err)
			}
			link, err := paths.State(name)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
				t.Fatal(err)
			}
			outside := t.TempDir()
			target := outside
			if name != "supervise" {
				target = filepath.Join(outside, "lock")
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			if err := stopCommand(); err == nil {
				t.Fatal("stop accepted a redirected lock")
			}
			if got, err := readLocalStatus(); err != nil || got != old {
				t.Fatalf("lost the record for retry: %+v %v", got, err)
			}
			if files, err := os.ReadDir(outside); err != nil || len(files) != 0 {
				t.Fatalf("wrote outside state: %v %v", files, err)
			}
		})
	}
}

func TestStopGoneLocalDoesNotReportFailedCleanupAsSuccess(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	old := exitedLocalStatus(t)
	sdir, err := superviseDir()
	if err != nil {
		t.Fatal(err)
	}
	lock, err := supervise.LockIdle(sdir) // still publishing its PID
	if err != nil {
		t.Fatal(err)
	}
	err = stopCommand()
	lock.Close()
	if err == nil || !strings.Contains(err.Error(), "看护进程") {
		t.Fatalf("stop during supervisor startup: %v", err)
	}
	remove := removeLocalStatusFile
	t.Cleanup(func() { removeLocalStatusFile = remove })
	removeLocalStatusFile = func(string) error { return os.ErrPermission }
	if err := stopCommand(); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("stop swallowed cleanup failure: %v", err)
	}
	stubLocalPort(t, true)
	if need, err := resolveLocalRecordForStart(serveOptions{local: true, port: old.Port}, "token"); need || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("start ignored cleanup failure: need=%v err=%v", need, err)
	}
	if got, err := readLocalStatus(); err != nil || got != old {
		t.Fatalf("failed cleanup changed the record: %+v %v", got, err)
	}
}

func TestStopGoneLocalDuringStart(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	old := exitedLocalStatus(t)
	path, err := paths.State("loomd.launch.lock")
	if err != nil {
		t.Fatal(err)
	}
	launcher, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer launcher.Close()
	sdir, err := superviseDir()
	if err != nil {
		t.Fatal(err)
	}

	// A foreground serve can publish as soon as it gets the PID lock.
	publish := func() bool {
		lock, err := lockPID(old.Port)
		if err != nil {
			return false
		}
		t.Cleanup(func() { lock.Close() })
		if err := publishLocalStatus(old.Port, old.Bound, 0); err != nil {
			t.Fatal(err)
		}
		return true
	}
	// Race both kinds of start precisely between the last read and unlink.
	remove := removeLocalStatusFile
	t.Cleanup(func() { removeLocalStatusFile = remove })
	var attempted, published bool
	removeLocalStatusFile = func(path string) error {
		attempted = true
		if err := syscall.Flock(int(launcher.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Errorf("daemon launcher not excluded during cleanup: %v", err)
		}
		if f, err := supervise.Lock(sdir); err == nil {
			f.Close()
			t.Error("supervisor not excluded during cleanup")
		}
		published = publish()
		return remove(path)
	}
	if err := stopCommand(); err != nil {
		t.Fatal(err)
	}
	if !attempted {
		t.Fatal("stop did not clean up the exited instance")
	}
	if !published {
		if err := syscall.Flock(int(launcher.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		if !publish() {
			t.Fatal("start could not publish after stop")
		}
	}
	if got, err := readLocalStatus(); err != nil || got.PID != os.Getpid() || got.Start != procid.Start(os.Getpid()) {
		t.Fatalf("stop deleted the replacement record: got %+v, err %v", got, err)
	}
}

func TestLocalStartAfterPIDReuse(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	stubLocalPort(t, true)
	old := exitedLocalStatus(t)
	for _, role := range []string{"serve", "supervisor"} {
		t.Run(role, func(t *testing.T) {
			s := old
			if role == "serve" {
				s.PID = os.Getpid()
			} else {
				s.Supervisor, s.SupervisorStart, s.SupervisorExec = os.Getpid(), old.Start, old.Exec
			}
			if err := writeLocalStatus(s); err != nil {
				t.Fatal(err)
			}
			// The standalone app asks status before requesting a fresh start.
			if v := buildStatus().Serve; v.Running || v.Verified || v.Reason != "process_gone" {
				t.Errorf("stale %s PID prevented recovery through status: %+v", role, v)
			}
			if err := stopCommand(); !errors.Is(err, errLocalIdentity) {
				t.Fatalf("stop should refuse the reused %s PID: %v", role, err)
			}
			if got, err := readLocalStatus(); err != nil || got != s {
				t.Fatalf("stop changed the record: %+v %v", got, err)
			}
			need, err := resolveLocalRecordForStart(serveOptions{local: true, port: s.Port}, "token")
			if err != nil || !need {
				t.Fatalf("reused %s PID stranded local start: need=%v err=%v", role, need, err)
			}
			if _, err := readLocalStatus(); !os.IsNotExist(err) {
				t.Fatalf("stale record remained: %v", err)
			}
		})
	}
}

func TestLocalStartAfterPIDReuseStillChecksOwnership(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	stale := exitedLocalStatus(t)
	stale.PID = os.Getpid()
	for _, scenario := range []string{"serve lock", "supervisor lock", "supervisor publishing pid", "busy port", "same start", "missing exec"} {
		t.Run(scenario, func(t *testing.T) {
			s := stale
			stubLocalPort(t, scenario != "busy port")
			switch scenario {
			case "serve lock":
				lock, err := lockPID(s.Port)
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Close()
			case "supervisor lock", "supervisor publishing pid":
				dir, err := superviseDir()
				if err != nil {
					t.Fatal(err)
				}
				lock, err := supervise.Lock(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Close()
				if scenario == "supervisor publishing pid" {
					// Lock is already held between Truncate and WriteAt.
					if err := lock.Truncate(0); err != nil {
						t.Fatal(err)
					}
				}
			case "same start":
				s.Start = procid.Start(s.PID)
			case "missing exec":
				s.Exec = ""
			}
			if err := writeLocalStatus(s); err != nil {
				t.Fatal(err)
			}
			if need, err := resolveLocalRecordForStart(serveOptions{local: true, port: s.Port}, "token"); err == nil || need {
				t.Fatalf("unsafe start: need=%v err=%v", need, err)
			}
			if got, err := readLocalStatus(); err != nil || got != s {
				t.Fatalf("start changed the record: %+v %v", got, err)
			}
		})
	}
}

func TestStopRefusesUnverifiedSupervisorIdentity(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	bin := fakeLoomdBinary(t)
	port := fakeLocalPort
	serve := startFakeLoomd(t, bin, "serve", "--local", "--port", strconv.Itoa(port), "--token-file", filepath.Join(t.TempDir(), "token"))
	s := fakeLocalStatus(serve, nil, port)
	// The supervisor slot points at this test process, not a loomd
	// _supervise. Stop must refuse and must not signal the test process.
	s.Supervisor = os.Getpid()
	s.SupervisorStart = procid.Start(os.Getpid())
	s.SupervisorExec = procid.Executable(os.Getpid())
	if err := writeLocalStatus(s); err != nil {
		t.Fatal(err)
	}
	if err := stopLocal(s); err == nil {
		t.Fatal("stop accepted an unverified supervisor identity")
	}
	if err := syscall.Kill(os.Getpid(), 0); err != nil {
		t.Fatalf("stop signalled the unverified supervisor: %v", err)
	}
}

func TestLocalRecordUsesRealFlagSemantics(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	bin := fakeLoomdBinary(t)
	port := fakeLocalPort
	tokenPath := filepath.Join(t.TempDir(), "token")

	off := startFakeLoomd(t, bin, "serve", "--local=false", "--port", strconv.Itoa(port), "--token-file", tokenPath)
	s := fakeLocalStatus(off, nil, port)
	if err := verifyLocalServe(s); err == nil {
		t.Fatal("accepted --local=false as local mode")
	}

	t.Setenv("XDG_STATE_HOME", t.TempDir())
	lastWins := startFakeLoomd(t, bin, "serve", "--local", "--port", "1", "--port", strconv.Itoa(port), "--token-file", tokenPath)
	s = fakeLocalStatus(lastWins, nil, port)
	if err := verifyLocalServe(s); err != nil {
		t.Fatalf("last --port should win: %v", err)
	}
	// The same live process cannot be accepted under the first port.
	s.Port = 1
	s.Bound = "127.0.0.1:1"
	if err := verifyLocalServe(s); err == nil {
		t.Fatal("accepted a port other than the parsed last value")
	}

	t.Setenv("XDG_STATE_HOME", t.TempDir())
	afterDash := startFakeLoomd(t, bin, "serve", "--local", "--port", strconv.Itoa(port), "--", "--port", "1")
	s = fakeLocalStatus(afterDash, nil, port)
	if err := verifyLocalServe(s); err == nil {
		t.Fatal("accepted flags after -- as parsed flags")
	}
}

func TestCleanupStoppedLocalRetriesTransientFlockRelease(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir, err := superviseDir()
	if err != nil {
		t.Fatal(err)
	}
	s := localStatus{
		Schema: localStatusSchema, PID: 999991, Start: "dead-start",
		Port: fakeLocalPort, Bound: fmt.Sprintf("127.0.0.1:%d", fakeLocalPort), Mode: "local",
	}
	if err := writeLocalStatus(s); err != nil {
		t.Fatal(err)
	}

	// Simulate kernel flock release lagging ~60ms behind zombie transition (no live owner).
	supLock, err := supervise.LockIdle(dir)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(60 * time.Millisecond)
		supLock.Close()
	}()
	if err := cleanupStoppedLocal(s); err != nil {
		t.Fatalf("cleanupStoppedLocal failed on transient flock release: %v", err)
	}
	if _, err := readLocalStatus(); !os.IsNotExist(err) {
		t.Fatalf("local status remained after cleanupStoppedLocal: %v", err)
	}

	// When a genuine live supervisor holds the lock, cleanupStoppedLocal must fail fast.
	if err := writeLocalStatus(s); err != nil {
		t.Fatal(err)
	}
	liveLock, err := supervise.Lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer liveLock.Close()
	start := time.Now()
	if err := cleanupStoppedLocal(s); err == nil {
		t.Fatal("cleanupStoppedLocal succeeded while a live supervisor held the lock")
	}
	if elapsed := time.Since(start); elapsed >= stopLockReleaseWait/2 {
		t.Fatalf("cleanupStoppedLocal waited %v despite live supervisor owner, want fast fail", elapsed)
	}
	if _, err := readLocalStatus(); err != nil {
		t.Fatalf("local status removed despite live supervisor lock: %v", err)
	}
}
