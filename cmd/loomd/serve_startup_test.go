package main

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/hostenv"
	"loom/internal/paths"
	"loom/internal/statefile/statefiletest"
	"loom/internal/supervise"
)

// The fixture supplies a live kernel identity and a PID lock without a listener.
func holdStartingServe(t *testing.T, flags ...string) localStatus {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	port := strconv.Itoa(fakeLocalPort)
	args := append([]string{"serve", "--port", port}, flags...)
	proc := startFakeLoomd(t, fakeLoomdBinary(t), args...)
	s := fakeLocalStatus(proc, nil, fakeLocalPort)
	writeFakeServeIdentity(t, s)
	return s
}

func TestRunningServeTargetAfterLocalExit(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	old := exitedLocalStatus(t)
	port := old.Port + 1
	token := filepath.Join(t.TempDir(), "new token")
	proc := startFakeLoomd(t, old.Exec, "serve", "--port", strconv.Itoa(port), "--token-file", token)
	current := fakeLocalStatus(proc, nil, port)
	writeFakeServeIdentity(t, current)
	if v := buildServeStatus(); !v.Verified || !v.Running || v.Mode != "default" || v.PID != current.PID {
		t.Fatalf("replacement status: %+v", v)
	}
	if got, path, err := runningServeTarget(); err != nil || got != port || path != token {
		t.Fatalf("replacement target: port=%d path=%q err=%v", got, path, err)
	}
	if err := stopCLI([]string{"--if-local", strconv.Itoa(old.Port), strconv.Itoa(old.PID), old.Start}); err == nil || processGone(current.PID, current.Start) {
		t.Fatalf("guarded stop affected the replacement: %v", err)
	}

	// A local record that contradicts a live process's mode is not stale.
	if err := writeLocalStatus(current); err != nil {
		t.Fatal(err)
	}
	if got, path, err := runningServeTarget(); !errors.Is(err, errLocalIdentity) || got != 0 || path != "" {
		t.Fatalf("conflicting live record: port=%d path=%q err=%v", got, path, err)
	}
	if err := stopCommand(); !errors.Is(err, errLocalIdentity) || processGone(current.PID, current.Start) {
		t.Fatalf("stop with conflicting live record: %v", err)
	}
	if err := writeLocalStatus(old); err != nil {
		t.Fatal(err)
	}
	t.Run("unrelated supervisor", func(t *testing.T) {
		sup := startFakeLoomd(t, old.Exec, "_supervise", "--port", strconv.Itoa(port))
		s := fakeLocalStatus(proc, sup, port)
		dir, err := superviseDir()
		if err != nil {
			t.Fatal(err)
		}
		statefiletest.Write(t, supervise.PIDFile(dir), []byte(strconv.Itoa(s.Supervisor)))
		statefiletest.Write(t, filepath.Join(dir, "supervisor.start"), []byte(s.SupervisorStart))
		statefiletest.Write(t, filepath.Join(dir, "supervisor.exec"), []byte(s.SupervisorExec))
		if err := stopCommand(); !errors.Is(err, errLocalIdentity) || processGone(s.Supervisor, s.SupervisorStart) || processGone(s.PID, s.Start) {
			t.Fatalf("stop with a different parent: %v", err)
		}
	})
	if err := stopCommand(); err != nil {
		t.Fatalf("manual stop after default serve took over: %v", err)
	}
	waitGoneForTest(t, current.PID, current.Start)
	if _, err := readLocalStatus(); !os.IsNotExist(err) {
		t.Fatalf("stale local status after stop: %v", err)
	}
	stubLocalPort(t, true)
	if start, err := resolveLocalRecordForStart(serveOptions{local: true, port: old.Port}, "fixture"); err != nil || !start {
		t.Fatalf("local restart after stop: start=%v err=%v", start, err)
	}
}

func TestServeLauncherPreservesOwnersBrowser(t *testing.T) {
	if isolate(t) {
		return
	}
	s := holdStartingServe(t, "--local")
	if err := writeLocalStatus(s); err != nil {
		t.Fatal(err)
	}
	dir, err := paths.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	helper, err := hostenv.WriteBrowser(filepath.Join(dir, "bin"), s.Exec)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(helper)
	if err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(t.TempDir(), "token")
	token := strings.Repeat("1", 64)
	if err := os.WriteFile(tokenFile, []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
	client := probeHTTPClient
	t.Cleanup(func() { probeHTTPClient = client })
	probes := 0
	probeHTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		probes++
		if r.Header.Get("Authorization") != "Bearer "+token || r.URL.Port() != strconv.Itoa(s.Port) {
			t.Errorf("unexpected probe to %s", r.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})}
	base := []string{"serve", "--local", "--token-file", tokenFile, "--port"}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"help", []string{"serve", "--help"}, ""},
		{"invalid port", append(base, "0"), "invalid port"},
		{"conflicting port", append(base, strconv.Itoa(s.Port+1), "--daemon"), "请求"},
		{"foreground lock conflict", append(base, strconv.Itoa(s.Port)), "已在运行"},
		{"daemon reuse", append(base, strconv.Itoa(s.Port), "--daemon"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			captureStdout(t, func() { err = run(tc.args) })
			if tc.want == "" && commandExitCode(err) != 0 || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("serve %v: %v (want %q)", tc.args[1:], err, tc.want)
			}
			if after, err := os.ReadFile(helper); err != nil || string(after) != string(before) {
				t.Fatalf("owner's %d-byte opener changed: %v", len(before), err)
			}
		})
	}
	if probes != 1 {
		t.Fatalf("health requests = %d, want one for reuse", probes)
	}
	t.Logf("five launch paths preserved the %d-byte opener; only reuse probed health", len(before))
}

func TestLocalStartWaitsForPublishedStatus(t *testing.T) {
	s := holdStartingServe(t, "--local")
	probes := recordLocalProbes(t)
	opts := serveOptions{local: true, port: s.Port}
	before := buildStatus().Serve
	if before.Mode != "local" || !before.Verified || before.Running || before.Reason != "starting" || before.PID != s.PID || before.Port != s.Port || before.Bound != "" {
		t.Fatalf("unpublished status = %+v", before)
	}
	text := captureStdout(t, func() {
		if err := statusCommand(nil); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(text, "启动中（本地模式") {
		t.Fatalf("unexpected status text: %q", text)
	}
	wrong := serveOptions{local: true, port: s.Port + 1}
	if err := startLocalDaemon(wrong, "fixture"); err == nil || !strings.Contains(err.Error(), "请求") {
		t.Fatalf("different port was not refused: %v", err)
	}
	oldWait := localRestartWait
	t.Cleanup(func() { localRestartWait = oldWait })
	localRestartWait = 50 * time.Millisecond
	start := time.Now()
	if err := startLocalDaemon(opts, "fixture"); err == nil || !strings.Contains(err.Error(), "没有通过启动检查") || probes() != 0 {
		t.Fatalf("withheld publication: %v, probes=%d", err, probes())
	}
	t.Logf("publication withheld: returned in %s with zero probes", time.Since(start).Round(time.Millisecond))

	localRestartWait = time.Second
	publication := make(chan error, 1)
	go func() {
		time.Sleep(60 * time.Millisecond)
		publication <- writeLocalStatus(s)
	}()
	err := startLocalDaemon(opts, "fixture")
	if err := <-publication; err != nil {
		t.Fatal(err)
	}
	if err != nil || probes() != 1 {
		t.Fatalf("delayed publication: %v, probes=%d", err, probes())
	}
	if after := buildStatus().Serve; !after.Verified || !after.Running || after.Mode != "local" || after.PID != before.PID || after.Bound != s.Bound {
		t.Fatalf("published status = %+v", after)
	}
	t.Log("60 ms delayed publication reused the same PID with one verified probe")
}
