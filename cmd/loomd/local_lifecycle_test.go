package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/procid"
)

// fakeLoomdBinary is a real owned long-running executable whose kernel path
// is named loomd. It ignores argv, so tests can exercise the ownership
// lifecycle without starting a real daemon or model CLI. (yes(1) rejects
// unknown --options; this helper does not.)
func fakeLoomdBinary(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module fakeloomd\n\ngo 1.24\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nimport \"time\"\n\nfunc main() { time.Sleep(24 * time.Hour) }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "argo")
	cmd := exec.Command(goTool(t), "build", "-buildvcs=false", "-o", bin, ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake argo: %v %s", err, out)
	}
	return bin
}

func startFakeLoomd(t *testing.T, bin string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(bin, args...)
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

func fakeLocalStatus(bin string, serve, supervisor *exec.Cmd, port int) localStatus {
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
	port := freePortAvoiding(t, 0)
	tokenPath := filepath.Join(t.TempDir(), "token")
	sup := startFakeLoomd(t, bin, "_supervise", "--port", strconv.Itoa(port), "--token-file", tokenPath, "--local")
	serve := startFakeLoomd(t, bin, "serve", "--local", "--port", strconv.Itoa(port), "--token-file", tokenPath)
	s := fakeLocalStatus(bin, serve, sup, port)
	if err := writeLocalStatus(s); err != nil {
		t.Fatal(err)
	}
	// The serve process died, but the owned supervisor is still alive and may
	// restart it. stop must stop that supervisor, not delete the record and
	// claim success from a dead serve alone.
	if err := syscall.Kill(serve.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitGoneForTest(t, serve.Process.Pid, s.Start)
	if err := stopLocal(s); err != nil {
		t.Fatal(err)
	}
	waitGoneForTest(t, sup.Process.Pid, s.SupervisorStart)
	if _, err := readLocalStatus(); !os.IsNotExist(err) {
		t.Fatalf("record remained after stop: %v", err)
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
	port := freePortAvoiding(t, 0)
	tokenPath := filepath.Join(t.TempDir(), "token")
	sup := startFakeLoomd(t, bin, "_supervise", "--port", strconv.Itoa(port), "--token-file", tokenPath, "--local")
	serve := startFakeLoomd(t, bin, "serve", "--local", "--port", strconv.Itoa(port), "--token-file", tokenPath)
	s := fakeLocalStatus(bin, serve, sup, port)
	if err := writeLocalStatus(s); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(serve.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitGoneForTest(t, serve.Process.Pid, s.Start)
	out, err := func() (string, error) {
		return "", startLocalDaemon(serveOptions{local: true, port: port, tokenFile: tokenPath}, "token")
	}()
	if err == nil || !strings.Contains(err.Error(), "第二个 daemon") {
		t.Fatalf("start with a live owned supervisor: %v %s", err, out)
	}
	if err := syscall.Kill(sup.Process.Pid, 0); err != nil {
		t.Fatalf("start killed the owned supervisor: %v", err)
	}
	cur, err := readLocalStatus()
	if err != nil || cur.PID != s.PID || cur.Supervisor != s.Supervisor {
		t.Fatalf("start deleted/changed the owned record: %+v %v", cur, err)
	}
}

func TestResolveRemovesOnlyGoneOwnedRecord(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	bin := fakeLoomdBinary(t)
	port := freePortAvoiding(t, 0)
	serve := startFakeLoomd(t, bin, "serve", "--local", "--port", strconv.Itoa(port), "--token-file", filepath.Join(t.TempDir(), "token"))
	s := fakeLocalStatus(bin, serve, nil, port)
	if err := writeLocalStatus(s); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(serve.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitGoneForTest(t, serve.Process.Pid, s.Start)
	need, err := resolveLocalRecordForStart(serveOptions{local: true, port: port}, "token")
	if err != nil || !need {
		t.Fatalf("gone owned record: need=%v err=%v", need, err)
	}
	if _, err := readLocalStatus(); !os.IsNotExist(err) {
		t.Fatalf("gone record not removed: %v", err)
	}
}

func TestStopRefusesUnverifiedSupervisorIdentity(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	bin := fakeLoomdBinary(t)
	port := freePortAvoiding(t, 0)
	serve := startFakeLoomd(t, bin, "serve", "--local", "--port", strconv.Itoa(port), "--token-file", filepath.Join(t.TempDir(), "token"))
	s := fakeLocalStatus(bin, serve, nil, port)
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
	port := freePortAvoiding(t, 0)
	tokenPath := filepath.Join(t.TempDir(), "token")

	off := startFakeLoomd(t, bin, "serve", "--local=false", "--port", strconv.Itoa(port), "--token-file", tokenPath)
	s := fakeLocalStatus(bin, off, nil, port)
	if err := verifyLocalServe(s); err == nil {
		t.Fatal("accepted --local=false as local mode")
	}

	lastWins := startFakeLoomd(t, bin, "serve", "--local", "--port", "1", "--port", strconv.Itoa(port), "--token-file", tokenPath)
	s = fakeLocalStatus(bin, lastWins, nil, port)
	if err := verifyLocalServe(s); err != nil {
		t.Fatalf("last --port should win: %v", err)
	}
	// The same live process cannot be accepted under the first port.
	s.Port = 1
	s.Bound = "127.0.0.1:1"
	if err := verifyLocalServe(s); err == nil {
		t.Fatal("accepted a port other than the parsed last value")
	}

	afterDash := startFakeLoomd(t, bin, "serve", "--local", "--port", strconv.Itoa(port), "--", "--port", "1")
	s = fakeLocalStatus(bin, afterDash, nil, port)
	if err := verifyLocalServe(s); err == nil {
		t.Fatal("accepted flags after -- as parsed flags")
	}
}
