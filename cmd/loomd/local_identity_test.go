package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/procid"
	"loom/internal/statefile/statefiletest"
)

// A non-loomd executable that forges argv `.../loomd serve` must never be
// accepted or signalled. The positive case is the real built loomd in
// TestLocalDaemonLifecycle.
func TestIsServeRejectsForgedArgvOnForeignExecutable(t *testing.T) {
	t.Parallel()
	bin := fakeLoomdBinary(t)
	foreign := filepath.Join(filepath.Dir(bin), "foreign")
	if err := os.Rename(bin, foreign); err != nil {
		t.Fatal(err)
	}
	port := fakeLocalPort
	cmd := exec.Command(foreign, "serve", "--local", "--port", strconv.Itoa(port))
	cmd.Args[0] = bin
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	s := fakeLocalStatus(cmd, nil, port)
	if s.Start == "" || filepath.Base(s.Exec) != "foreign" {
		t.Fatalf("expected a live foreign executable: start=%q path=%q", s.Start, s.Exec)
	}
	if args := procid.Args(pid); len(args) == 0 || args[0] != cmd.Args[0] {
		t.Fatalf("the fixture did not forge argv[0]: %q", args)
	}
	if isServe(pid) {
		t.Fatal("isServe accepted a forged argo argv on a foreign executable")
	}
	if err := stopLocal(s); !errors.Is(err, errLocalIdentity) {
		t.Fatalf("expected stopLocal to reject the foreign executable, got %v", err)
	}
	if processGone(pid, s.Start) {
		t.Fatal("stopLocal signalled the foreign process")
	}
}

func TestStopRefusesUnverifiedLocalStatus(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	e.token = strings.TrimSpace(mustLocalLoomd(t, e, "token"))
	statusPath := filepath.Join(e.base, "state", "loom", "serve-local.json")
	fake := fmt.Sprintf(`{"schema":1,"pid":%d,"start":%q,"port":%d,"bound":%q,"mode":"local"}`,
		os.Getpid(), procid.Start(os.Getpid()), fakeLocalPort, fmt.Sprintf("127.0.0.1:%d", fakeLocalPort))
	if err := os.WriteFile(statusPath, []byte(fake), 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(statusPath) })
	out, err := e.loomd("stop")
	if err == nil {
		t.Fatalf("stop accepted a status whose argv is not argo serve: %s", out)
	}
	if !strings.Contains(out, "拒绝停止") && !strings.Contains(out, "身份") {
		t.Fatalf("stop error was not explicit: %s", out)
	}
	if err := syscall.Kill(os.Getpid(), 0); err != nil {
		t.Fatalf("stop signalled the unverified process: %v", err)
	}
}

func recordLocalProbes(t *testing.T) func() int {
	t.Helper()
	original := probeHTTPClient
	t.Cleanup(func() { probeHTTPClient = original })
	probes := 0
	probeHTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		probes++
		if r.Header.Get("Authorization") != "Bearer fixture" || r.URL.Path != "/api/health" {
			t.Errorf("unexpected health request: %s", r.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})}
	return func() int { return probes }
}

// A staging copy and a user's other standalone install can run the same
// binary with the same flags. Copying a record must not confer ownership.
func TestLocalStagingStatusAndStop(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newE2E(t)
	root := filepath.Join(e.base, "home", "staging runtime")
	e.setStateDir(filepath.Join(root, "state"))
	e.env = append(e.env, "XDG_DATA_HOME="+filepath.Join(root, "data"), "XDG_CONFIG_HOME="+filepath.Join(root, "config"))
	link := filepath.Join(root, "bin", "argo")
	mustLocalLoomd(t, e, "install", "--link", link, "--json")
	e.bin = link

	bin := fakeLoomdBinary(t)
	args := []string{"serve", "--local", "--port", strconv.Itoa(fakeLocalPort)}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	other := startFakeLoomd(t, bin, args...)
	otherSup := startFakeLoomd(t, bin, "_supervise", "--local", "--port", strconv.Itoa(fakeLocalPort))
	foreign := fakeLocalStatus(other, nil, fakeLocalPort)
	t.Setenv("XDG_STATE_HOME", e.state)
	probes := recordLocalProbes(t)
	opts := serveOptions{local: true, port: fakeLocalPort}
	if err := writeLocalStatus(foreign); err != nil {
		t.Fatal(err)
	}
	if err := startLocalDaemon(opts, "fixture"); !errors.Is(err, errLocalIdentity) || probes() != 0 {
		t.Errorf("staging start probed another runtime: %v probes=%d", err, probes())
	}
	if v := readLocalStatusCLI(t, e).Serve; v.Verified || v.Running || v.Reason != "identity_mismatch" {
		t.Errorf("staging accepted another runtime: %+v", v)
	}
	if out, err := e.loomd("stop"); err == nil || !strings.Contains(out, "拒绝停止") {
		t.Fatalf("staging stop accepted another runtime: %v %s", err, out)
	}
	if got, err := readLocalStatus(); err != nil || got != foreign {
		t.Fatalf("refusal changed the record: %+v %v", got, err)
	}

	own := startFakeLoomd(t, bin, args...)
	ownSup := startFakeLoomd(t, bin, "_supervise", "--local", "--port", strconv.Itoa(fakeLocalPort))
	restarting := fakeLocalStatus(own, ownSup, fakeLocalPort)
	mixed := fakeLocalStatus(own, otherSup, fakeLocalPort)
	if err := writeLocalStatus(mixed); err != nil {
		t.Fatal(err)
	}
	// The Mac starter may probe directly after a verified JSON status.
	if v := readLocalStatusCLI(t, e).Serve; v.Verified || v.Reason != "identity_mismatch" {
		t.Errorf("status authorized a mixed local record: %+v", v)
	}
	if err := startLocalDaemon(opts, "fixture"); !errors.Is(err, errLocalIdentity) || probes() != 0 {
		t.Errorf("staging accepted another supervisor: %v probes=%d", err, probes())
	}
	oldWait := localRestartWait
	t.Cleanup(func() { localRestartWait = oldWait })
	localRestartWait = 50 * time.Millisecond
	if waitLocalReady(opts, "fixture", restarting.Supervisor, restarting.SupervisorStart) || probes() != 0 {
		t.Errorf("restart probed a record with another supervisor: probes=%d", probes())
	}
	if out, err := e.loomd("stop"); err == nil || !strings.Contains(out, "看护进程身份无法验证") {
		t.Fatalf("staging stop accepted another supervisor: %v %s", err, out)
	}
	if err := writeLocalStatus(restarting); err != nil {
		t.Fatal(err)
	}
	if v := readLocalStatusCLI(t, e).Serve; !v.Verified || v.PID != restarting.PID {
		t.Fatalf("status refused the owned supervisor: %+v", v)
	}
	if !waitLocalReady(opts, "fixture", restarting.Supervisor, restarting.SupervisorStart) || probes() != 1 {
		t.Fatalf("verified restart: probes=%d", probes())
	}
	// A healthy serve may outlive its supervisor. Reuse the serve without
	// authorizing stop to signal the new occupant of the supervisor PID.
	orphan := restarting
	orphan.SupervisorStart = "previous"
	if err := writeLocalStatus(orphan); err != nil {
		t.Fatal(err)
	}
	if err := startLocalDaemon(opts, "fixture"); err != nil || probes() != 2 {
		t.Fatalf("orphaned serve reuse: %v probes=%d", err, probes())
	}
	if err := stopCommand(); !errors.Is(err, errLocalIdentity) || processGone(restarting.Supervisor, restarting.SupervisorStart) {
		t.Fatalf("stop with a reused supervisor PID: %v", err)
	}
	if err := ownSup.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitGoneForTest(t, restarting.Supervisor, restarting.SupervisorStart)
	s := fakeLocalStatus(own, nil, fakeLocalPort)
	if err := writeLocalStatus(s); err != nil {
		t.Fatal(err)
	}
	v := readLocalStatusCLI(t, e)
	if !v.Serve.Verified || !v.Serve.Running || v.Serve.PID != s.PID || v.Serve.Mode != "local" || v.Gateway != "disabled" || v.Tailcat != "disabled" {
		t.Fatalf("staging status: %+v", v)
	}
	if err := startLocalDaemon(opts, "fixture"); err != nil || probes() != 3 {
		t.Fatalf("verified staging reuse: %v probes=%d", err, probes())
	}
	// A new serve takes over after the Mac read status, before it calls stop.
	pidPath, err := pidFile()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(pidPath, pidPath+".old"); err != nil {
		t.Fatal(err)
	}
	next := fakeLocalStatus(startFakeLoomd(t, bin, args...), nil, fakeLocalPort)
	if err := writeLocalStatus(next); err != nil {
		t.Fatal(err)
	}
	out, err := e.loomd("stop", "--if-local", strconv.Itoa(v.Serve.Port), strconv.Itoa(v.Serve.PID), v.Serve.Start)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.HasPrefix(out, "local_changed\n") {
		t.Fatalf("stop did not report the replacement: %v %s", err, out)
	}
	if got, err := readLocalStatus(); err != nil || got != next || processGone(next.PID, next.Start) {
		t.Fatalf("stop changed the replacement: %+v %v", got, err)
	}
	mustLocalLoomd(t, e, "stop", "--if-local", strconv.Itoa(next.Port), strconv.Itoa(next.PID), next.Start)
	if !processGone(next.PID, next.Start) || processGone(s.PID, s.Start) {
		t.Fatal("conditional stop must terminate only the matching serve")
	}
	if err := os.Rename(pidPath+".old", pidPath); err != nil {
		t.Fatal(err)
	}
	if err := writeLocalStatus(s); err != nil {
		t.Fatal(err)
	}
	mustLocalLoomd(t, e, "stop")
	if !processGone(s.PID, s.Start) || processGone(foreign.PID, foreign.Start) || processGone(mixed.Supervisor, mixed.SupervisorStart) {
		t.Fatal("stop must terminate only the staging process")
	}
	if _, err := readLocalStatus(); !os.IsNotExist(err) {
		t.Fatalf("staging status still present: %v", err)
	}
}

func TestLocalStateAcceptsDefaultAndAlias(t *testing.T) {
	if isolate(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", "")
	bin := fakeLoomdBinary(t)
	serve := startFakeLoomd(t, bin, "serve", "--local", "--port", strconv.Itoa(fakeLocalPort))
	s := fakeLocalStatus(serve, nil, fakeLocalPort)
	if err := verifyLocalServe(s); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink(home, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(alias, ".local", "state"))
	if err := verifyLocalServe(s); err != nil {
		t.Fatalf("refused the same state directory via a symlink: %v", err)
	}
}

func TestStateRetargetedAlias(t *testing.T) {
	if isolate(t) {
		return
	}
	bin := fakeLoomdBinary(t)
	for _, mode := range []string{"--local", "--local=false"} {
		t.Run(mode, func(t *testing.T) {
			a, b, alias := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "current")
			if err := os.Symlink(a, alias); err != nil {
				t.Fatal(err)
			}
			t.Setenv("XDG_STATE_HOME", alias)
			args := []string{mode, "--port", strconv.Itoa(fakeLocalPort)}
			child := startFakeLoomd(t, bin, append([]string{"serve"}, args...)...)
			s := fakeLocalStatus(child, nil, fakeLocalPort)
			o, err := parseServe(args)
			if err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(a, "loom")
			if o.local {
				if err := writeLocalStatus(s); err != nil {
					t.Fatal(err)
				}
			} else {
				statefiletest.Write(t, filepath.Join(root, "loomd.pid"), []byte(fmt.Sprintln(s.PID, s.Port, s.Start)))
				statefiletest.Write(t, filepath.Join(root, "loomd.exec"), []byte(s.Exec))
			}
			if err := os.CopyFS(filepath.Join(b, "loom"), os.DirFS(root)); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(b, alias+".next"); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(alias+".next", alias); err != nil {
				t.Fatal(err)
			}

			stubLocalPort(t, false)
			probes := recordLocalProbes(t)
			if err := startDaemon(o, "fixture"); err != nil || probes() != 1 {
				t.Fatalf("lost the original: %v probes=%d", err, probes())
			}
			// A fresh invocation follows the retargeted alias. A different
			// process holding the copied lock cannot confer ownership.
			t.Setenv("XDG_STATE_HOME", alias)
			copyLock, err := lockServePID(syscall.LOCK_EX)
			if err != nil {
				t.Fatal(err)
			}
			defer copyLock.Close()
			if err := startDaemon(o, "fixture"); err == nil || probes() != 1 {
				t.Fatalf("probed the copy: %v probes=%d", err, probes())
			}
			if err := stopCommand(); err == nil || processGone(s.PID, s.Start) {
				t.Fatalf("stopped the original via its copy: %v", err)
			}
		})
	}
}

func TestLocalSupervisorChecksChildBeforeProbe(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	bin := fakeLoomdBinary(t)
	child := startFakeLoomd(t, bin, "serve", "--local", "--port", strconv.Itoa(fakeLocalPort))
	s := fakeLocalStatus(child, nil, fakeLocalPort)
	probes := recordLocalProbes(t)
	check := func(name string, local bool, pid, port, wantProbes int) {
		t.Helper()
		before := probes()
		health := supervisorHealth(serveOptions{local: local, port: port}, "fixture")
		err := health(t.Context(), pid)
		if n := probes() - before; n != wantProbes || (err == nil) != (wantProbes == 1) {
			t.Errorf("%s: health error=%v probes=%d, want %d probes", name, err, n, wantProbes)
		}
	}
	check("no local record", true, s.PID, s.Port, 0)
	check("default mode", false, s.PID, s.Port, 1)
	if err := writeLocalStatus(s); err != nil {
		t.Fatal(err)
	}
	check("another child", true, os.Getpid(), s.Port, 0)
	check("another port", true, s.PID, s.Port+1, 0)
	check("verified child", true, s.PID, s.Port, 1)
	s.Start = "previous"
	if err := writeLocalStatus(s); err != nil {
		t.Fatal(err)
	}
	check("reused pid", true, s.PID, s.Port, 0)
}
