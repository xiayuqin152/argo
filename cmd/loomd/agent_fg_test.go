package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"net"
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

	"golang.org/x/sys/unix"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/procid"
	"loom/internal/testisolate"
)

func TestShellHandoffFallbackWithoutRunFiles(t *testing.T) {
	if isolate(t) {
		return
	}
	setupTestHome(t)
	t.Setenv("LOOM_CONTEXT", "root:fixture")
	t.Setenv("LOOM_RUN_ID", "run-1")
	t.Setenv("LOOM_OTEL_RUN", "run-1")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "session-header")
	t.Setenv("FIXTURE_CREDENTIAL", "kept-in-memory")

	// No ptyd socket and no run directory. The wrapper still has its own env.
	argv, env, err := releaseAgentShell("term-123")
	if err != nil || len(argv) == 0 || argv[0] == "" {
		t.Fatalf("fallback shell: %q, %v", argv, err)
	}
	for _, want := range []string{"LOOM_TERMINAL_ID=term-123", "LOOM_CONTEXT=root:fixture", "FIXTURE_CREDENTIAL=kept-in-memory"} {
		if !slices.Contains(env, want) {
			t.Errorf("fallback shell missing %q", want)
		}
	}
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "LOOM_RUN_ID", "LOOM_OTEL_RUN", "OTEL_EXPORTER_OTLP_HEADERS":
			t.Errorf("fallback shell inherited %s", key)
		}
	}
}

func TestShellHandoffFallbackKeepsNewerScripts(t *testing.T) {
	if isolate(t) {
		return
	}
	setupTestHome(t)
	// A newer ptyd refreshed these while the CLI was running. Leave some
	// zsh files missing so repairing them must also preserve their siblings.
	dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "shell")
	files := []string{"bash/rc.bash", "zsh/.zshrc", "auto-aliases.sh"}
	const newer = "# installed by a newer ptyd\n"
	for _, file := range files {
		writeFile(t, filepath.Join(dir, file), newer, 0600)
	}
	argv, env, err := releaseAgentShell("term-123")
	if err != nil || len(argv) == 0 {
		t.Fatalf("fallback shell: %q, %v", argv, err)
	}
	for _, file := range files {
		if readTestFile(t, filepath.Join(dir, file)) != newer {
			t.Errorf("fallback replaced %s", file)
		}
	}
	switch filepath.Base(argv[0]) {
	case "bash":
		if !slices.Equal(argv[1:], []string{"--init-file", filepath.Join(dir, "bash", "rc.bash"), "-i"}) {
			t.Errorf("fallback bash: %q", argv)
		}
	case "zsh":
		if !slices.Contains(env, "ZDOTDIR="+filepath.Join(dir, "zsh")) {
			t.Error("fallback zsh lost integration")
		}
	}
}

func prepareTestForeground(t *testing.T, engine string) *foregroundShim {
	t.Helper()
	const run = "run-shim"
	dir, err := store.Dir(run)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	fg := &foregroundShim{}
	t.Cleanup(fg.close)
	env, err := fg.prepare(run, engine, []string{"PATH=/tools"})
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(fg.dir.Name()) != dir || env[0] != "PATH="+filepath.Join(fg.dir.Name(), fgBinSubdir)+":/tools" {
		t.Fatalf("foreground path for %s: %v", dir, env)
	}
	return fg
}

func TestForegroundShimIsolatesLaunches(t *testing.T) {
	if isolate(t) {
		return
	}
	setupTestHome(t)
	first := prepareTestForeground(t, "claude")
	// An old wrapper writes its claim and shims at the run root.
	run := filepath.Dir(first.dir.Name())
	if !claimForeground(run, 42) {
		t.Fatal("legacy claim failed")
	}
	other := t.TempDir()
	if err := os.Symlink(other, filepath.Join(run, fgBinSubdir)); err != nil {
		t.Fatal(err)
	}
	keep := []string{filepath.Join(other, "claude"), filepath.Join(run, fgSessionFile)}
	for _, path := range keep {
		writeFile(t, path, "original", 0600)
	}

	next := prepareTestForeground(t, "other")
	if first.dir.Name() == next.dir.Name() || !claimForeground(next.dir.Name(), 123) || readClaimedFGPGID(first.dir.Name()) != 0 {
		t.Fatal("foreground claim not isolated")
	}
	if err := first.cleanup(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(first.dir.Name()); !os.IsNotExist(err) {
		t.Fatalf("unclaimed launch directory still present: %v", err)
	}
	if readClaimedFGPGID(next.dir.Name()) != 123 || readClaimedFGPGID(run) != 42 {
		t.Fatal("earlier cleanup changed a live claim")
	}
	bin := filepath.Join(next.dir.Name(), fgBinSubdir)
	for _, name := range append([]string{"node"}, knownFGAgentNames...) {
		st, err := os.Lstat(filepath.Join(bin, name))
		if err != nil {
			t.Fatal(err)
		}
		if !st.Mode().IsRegular() || st.Mode().Perm() != 0700 {
			t.Fatalf("%s mode: %v", name, st.Mode())
		}
	}
	// Claims from other launches are not accepted via links.
	unclaimed := prepareTestForeground(t, "claude")
	if err := os.Link(filepath.Join(next.dir.Name(), fgClaimedFile), filepath.Join(unclaimed.dir.Name(), fgClaimedFile)); err != nil {
		t.Fatal(err)
	}
	if got := foregroundClaimPID(unclaimed.dir); got != 0 {
		t.Fatalf("signal forwarding followed another launch's hard link: %d", got)
	}
	if err := os.Remove(filepath.Join(unclaimed.dir.Name(), fgClaimedFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(unclaimed.dir.Name(), unclaimed.dir.Name()+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(run, unclaimed.dir.Name()); err != nil {
		t.Fatal(err)
	}
	if got := foregroundClaimPID(unclaimed.dir); got != 0 {
		t.Fatalf("signal forwarding followed a replaced launch directory: %d", got)
	}

	extra := filepath.Join(bin, "user-file")
	writeFile(t, extra, "original", 0600)
	if err := next.cleanup(); err == nil {
		t.Fatal("expected a nonempty foreground directory")
	}
	for _, path := range append(keep, extra) {
		if readTestFile(t, path) != "original" {
			t.Fatalf("changed %s", path)
		}
	}
}

func TestForegroundShimKeepsReplacements(t *testing.T) {
	if isolate(t) {
		return
	}
	setupTestHome(t)
	for _, tt := range []struct{ name, child string }{
		{".", filepath.Join(fgBinSubdir, "node")},
		{fgBinSubdir, "node"},
		{filepath.Join(fgBinSubdir, "node"), ""},
		{fgClaimedFile, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fg := prepareTestForeground(t, "codex")
			path := filepath.Join(fg.dir.Name(), tt.name)
			var target, keep string
			if tt.child != "" {
				target = path + ".moved"
				if err := os.Rename(path, target); err != nil {
					t.Fatal(err)
				}
				keep = filepath.Join(target, tt.child)
			} else {
				if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				target = filepath.Join(t.TempDir(), "unrelated")
				writeFile(t, target, "untouched", 0600)
				keep = target
			}
			before := readTestFile(t, keep)
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
			if err := fg.cleanup(); err == nil || !strings.Contains(err.Error(), path) {
				t.Fatalf("cleanup accepted replaced path %s: %v", path, err)
			}
			if got, err := os.Readlink(path); err != nil || got != target {
				t.Fatalf("changed replacement %s: %q, %v", path, got, err)
			}
			if readTestFile(t, keep) != before {
				t.Fatalf("changed %s through replacement", keep)
			}
		})
	}
}

func TestForegroundShimSingleClaim(t *testing.T) {
	if isolate(t) {
		return
	}
	setupTestHome(t)
	fg := prepareTestForeground(t, "claude")
	start := make(chan struct{})
	results := make(chan int, 16)
	for pid := 1; pid <= cap(results); pid++ {
		go func() {
			<-start
			if claimForeground(fg.dir.Name(), pid) {
				results <- pid
			} else {
				results <- 0
			}
		}()
	}
	close(start)
	var winners []int
	for range cap(results) {
		if pid := <-results; pid != 0 {
			winners = append(winners, pid)
		}
	}
	if got := readClaimedFGPGID(fg.dir.Name()); len(winners) != 1 || got != winners[0] {
		t.Fatalf("claimed %d, winners %v", got, winners)
	}
}

func TestAgentForegroundExit(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the binary")
	}
	if isolate(t) {
		return
	}
	bin := sharedLoomd(t)
	home := setupTestHome(t)
	m := model.Manifest{ID: "run-exit"}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	runDir, _ := store.Dir(m.ID)
	// Reach the real _fg through PATH and check its claim before exiting.
	const fake = `#!/bin/sh
dir=${1%/*}
read -r pid < "$dir/fg.claimed" && [ "$pid" = "$$" ] && [ -s "$dir/fg.sid" ] || exit 97
[ "${0##*/}" = "$3" ] || exit 98
echo "$dir"
exit "$2"
`
	launch := func(id, engine, name string, code int) string {
		t.Helper()
		writeFile(t, filepath.Join(home, name), fake, 0700)
		m.LaunchID, m.Profile.Engine = id, engine
		if err := store.Write(m.ID, "manifest.json", m); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bin, "_agent", m.ID, "--", "/bin/sh", "-c",
			`exec "$1" "${PATH%%:*}" "$2" "$1"`, "wrapper", name, strconv.Itoa(code))
		cmd.Env = append(os.Environ(), "PATH="+testisolate.Path(home), "LOOM_TERMINAL_ID=", "HC_TERMINAL_ID=")
		out, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != code {
			t.Fatalf("%s: %v, %s", id, err, out)
		}
		rt, err := store.ReadLaunchRuntime(m)
		if err != nil || rt.Exited == nil || rt.ExitCode == nil || *rt.ExitCode != code || rt.EndReason != model.EndExit {
			t.Fatalf("%s: runtime %+v, %v", id, rt, err)
		}
		dir, _, _ := strings.Cut(string(out), "\n")
		if filepath.Dir(dir) != runDir {
			t.Fatalf("%s: unexpected foreground directory: %s", id, out)
		}
		if code == 0 {
			if _, err := os.Lstat(dir); !os.IsNotExist(err) {
				t.Fatalf("%s: foreground directory %q: %v", id, dir, err)
			}
		}
		return dir
	}
	launch("clean", "claude", "claude", 0)
	lock := filepath.Join(runDir, "events.lock")
	writeFile(t, lock, "", 0600)
	before, err := os.Stat(lock)
	if err != nil {
		t.Fatal(err)
	}
	launch("normal", "codex", "codex", 0)
	failed := launch("err", "claude", "claude", 9)
	claim := readClaimedFGPGID(failed)
	m.InPlace = true
	launch("restart", "other", "traex", 0)
	if after, err := os.Stat(lock); err != nil || !os.SameFile(before, after) {
		t.Fatalf("run lock changed: %v", err)
	}
	if claim == 0 || readClaimedFGPGID(failed) != claim {
		t.Fatal("lost failed launch's foreground claim")
	}
	if _, err := os.Stat(filepath.Join(failed, fgBinSubdir, "claude")); err != nil {
		t.Fatal(err)
	}
}

func TestAgentFGStartClearHCLabels(t *testing.T) {
	// Empty or whitespace-only env vars must return nil without spawning work.
	t.Setenv("HC_TERMINAL_SOCKET", "")
	t.Setenv("HC_TERMINAL_ID", "")
	if ch := startClearHCTerminalAgentLabels(); ch != nil {
		t.Fatal("expected nil channel when HC env vars are empty")
	}
	t.Setenv("HC_TERMINAL_SOCKET", "   ")
	t.Setenv("HC_TERMINAL_ID", "term-1")
	if ch := startClearHCTerminalAgentLabels(); ch != nil {
		t.Fatal("expected nil channel when HC_TERMINAL_SOCKET is whitespace")
	}
	t.Setenv("HC_TERMINAL_SOCKET", "/tmp/unused.sock")
	t.Setenv("HC_TERMINAL_ID", "  ")
	if ch := startClearHCTerminalAgentLabels(); ch != nil {
		t.Fatal("expected nil channel when HC_TERMINAL_ID is whitespace")
	}

	// Fake herdr-core Unix socket verifying concurrent async execution and payload.
	dir, err := os.MkdirTemp("/tmp", "agentfg-hc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "hc.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	type labelCall struct {
		Terminal string            `json:"terminal"`
		Labels   map[string]string `json:"labels"`
	}
	gotCall := make(chan labelCall, 1)
	release := make(chan struct{})
	srvErr := make(chan error, 1)

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			srvErr <- err
			return
		}
		defer conn.Close()
		br := bufio.NewReader(conn)

		// 1. hello handshake
		helloLine, err := br.ReadBytes('\n')
		if err != nil {
			srvErr <- err
			return
		}
		var helloReq struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.Unmarshal(helloLine, &helloReq); err != nil {
			srvErr <- err
			return
		}
		helloReply := `{"jsonrpc":"2.0","id":` + string(bytes.TrimSpace(helloReq.ID)) +
			`,"result":{"generation":1,"version":"0.1.22","core":{"id":"c1","name":"mock"},"framed":false,"methods":["hello","terminal.label"],"features":[]}}` + "\n"
		if _, err := conn.Write([]byte(helloReply)); err != nil {
			srvErr <- err
			return
		}

		// 2. terminal.label request
		reqLine, err := br.ReadBytes('\n')
		if err != nil {
			srvErr <- err
			return
		}
		var rpcReq struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params labelCall       `json:"params"`
		}
		if err := json.Unmarshal(reqLine, &rpcReq); err != nil {
			srvErr <- err
			return
		}
		gotCall <- rpcReq.Params
		<-release

		reply := `{"jsonrpc":"2.0","id":` + string(bytes.TrimSpace(rpcReq.ID)) + `,"result":{"id":"term-1"}}` + "\n"
		_, err = conn.Write([]byte(reply))
		srvErr <- err
	}()

	t.Setenv("HC_TERMINAL_SOCKET", sock)
	t.Setenv("HC_TERMINAL_ID", "term-1")

	done := startClearHCTerminalAgentLabels()
	if done == nil {
		t.Fatal("expected non-nil channel when HC env vars are set")
	}

	var call labelCall
	select {
	case call = <-gotCall:
	case err := <-srvErr:
		t.Fatalf("fake herdr-core failed before label call: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for terminal.label RPC")
	}

	// Must still be waiting on the fake server reply (proves async overlap).
	select {
	case <-done:
		t.Fatal("done channel closed before server responded")
	default:
	}

	close(release)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for startClearHCTerminalAgentLabels to finish")
	}
	if err := <-srvErr; err != nil {
		t.Fatalf("fake herdr-core server error: %v", err)
	}
	if call.Terminal != "term-1" {
		t.Fatalf("terminal = %q, want term-1", call.Terminal)
	}
	if v, ok := call.Labels["argo.run"]; !ok || v != "" {
		t.Fatalf("argo.run label = (%q, %v), want empty clear", v, ok)
	}
	if v, ok := call.Labels["argo.launch"]; !ok || v != "" {
		t.Fatalf("argo.launch label = (%q, %v), want empty clear", v, ok)
	}
}

func waitTestPIDGone(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(15 * time.Millisecond) {
		if syscall.Kill(pid, 0) != nil || procid.Zombie(pid) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %d still alive", pid)
		}
	}
}

func readTestPIDFile(t *testing.T, path string) int {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if b, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for pid file %s", path)
		}
	}
}

func TestWaitChildExitNoReapReportsSIGHUPWithoutReaping(t *testing.T) {
	if !hasWaitChildExitNoReap {
		t.Skip("non-reaping child wait unsupported on this platform")
	}

	waitZombie := func(t *testing.T, pid int) {
		t.Helper()
		deadline := time.Now().Add(time.Second)
		for !procid.Zombie(pid) {
			if time.Now().After(deadline) {
				t.Fatalf("pid %d was reaped or did not reach zombie state before cmd.Wait", pid)
			}
			time.Sleep(time.Millisecond)
		}
	}

	t.Run("sighup", func(t *testing.T) {
		cmd := exec.Command("/bin/sleep", "30")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pid := cmd.Process.Pid
		t.Cleanup(func() {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			_ = cmd.Wait()
		})
		if err := syscall.Kill(-pid, syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		sighup, err := waitChildExitNoReap(pid)
		if err != nil {
			t.Fatalf("waitChildExitNoReap: %v", err)
		}
		if !sighup {
			t.Fatalf("waitChildExitNoReap sighup = false, want true")
		}
		waitZombie(t, pid)
		waitErr := cmd.Wait()
		var exit *exec.ExitError
		if !errors.As(waitErr, &exit) {
			t.Fatalf("cmd.Wait = %v, want ExitError", waitErr)
		}
		if ws, ok := exit.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGHUP {
			t.Fatalf("wait status = %v, want SIGHUP", exit.Sys())
		}
	})

	t.Run("normal-exit", func(t *testing.T) {
		cmd := exec.Command("/bin/sh", "-c", "exit 0")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pid := cmd.Process.Pid
		sighup, err := waitChildExitNoReap(pid)
		if err != nil || sighup {
			t.Fatalf("waitChildExitNoReap = (%v, %v), want (false, nil)", sighup, err)
		}
		waitZombie(t, pid)
		if err := cmd.Wait(); err != nil {
			t.Fatalf("cmd.Wait: %v", err)
		}
	})
}

func TestWaitAgentChildNeverSignalsReapedPIDAndStopsHangupTimer(t *testing.T) {
	if isolate(t) {
		return
	}
	setupTestHome(t)

	origKill := killAgentProcessGroup
	origWait := waitAgentCmd
	origGrace := agentHangupGrace

	type killEvent struct {
		pid int
		sig syscall.Signal
	}
	var (
		mu       sync.Mutex
		reaped   = map[int]bool{}
		waitCnt  int
		kills    []killEvent
		postKill []killEvent
	)
	killAgentProcessGroup = func(pid int, sig syscall.Signal) error {
		mu.Lock()
		ev := killEvent{pid: pid, sig: sig}
		kills = append(kills, ev)
		if reaped[pid] {
			postKill = append(postKill, ev)
		}
		mu.Unlock()
		return origKill(pid, sig)
	}
	waitAgentCmd = func(cmd *exec.Cmd) error {
		mu.Lock()
		waitCnt++
		if cmd.Process != nil {
			reaped[cmd.Process.Pid] = true
		}
		mu.Unlock()
		return origWait(cmd)
	}
	t.Cleanup(func() {
		killAgentProcessGroup = origKill
		waitAgentCmd = origWait
		agentHangupGrace = origGrace
	})

	snapshot := func() (waits int, killLen int, bad []killEvent) {
		mu.Lock()
		defer mu.Unlock()
		return waitCnt, len(kills), append([]killEvent(nil), postKill...)
	}
	killsSince := func(offset int) []killEvent {
		mu.Lock()
		defer mu.Unlock()
		return append([]killEvent(nil), kills[offset:]...)
	}

	t.Run("sighup-fast-exit-stops-timer-and-cleans-group-pre-reap", func(t *testing.T) {
		agentHangupGrace = 60 * time.Millisecond
		subPIDFile := filepath.Join(t.TempDir(), "sub.pid")
		cmd := exec.Command("/bin/sh", "-c",
			`trap '' HUP; /bin/sleep 60 & printf '%s' "$!" > "$1"; trap 'exit 0' HUP; while :; do /bin/sleep 0.05; done`,
			"child", subPIDFile)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		childPID := cmd.Process.Pid
		subPID := readTestPIDFile(t, subPIDFile)
		t.Cleanup(func() { _ = syscall.Kill(subPID, syscall.SIGKILL) })

		_, beforeKills, _ := snapshot()
		sigs := make(chan os.Signal, 4)
		sigs <- syscall.SIGHUP
		_, hungUp, _ := waitAgentChild(cmd, nil, sigs)
		if !hungUp {
			t.Fatal("expected hungUp=true after SIGHUP")
		}
		waitTestPIDGone(t, subPID)

		_, afterReturnKills, bad := snapshot()
		if len(bad) != 0 {
			t.Fatalf("post-reap signals observed: %+v", bad)
		}
		got := killsSince(beforeKills)
		if !slices.Contains(got, killEvent{pid: childPID, sig: syscall.SIGHUP}) ||
			!slices.Contains(got, killEvent{pid: childPID, sig: syscall.SIGKILL}) {
			t.Fatalf("expected pre-reap SIGHUP and SIGKILL for child %d, got %+v", childPID, got)
		}

		// Wait well past agentHangupGrace: the stopped timer must never fire.
		time.Sleep(150 * time.Millisecond)
		_, afterGraceKills, badAfter := snapshot()
		if afterGraceKills != afterReturnKills || len(badAfter) != 0 {
			t.Fatalf("hangupGrace timer fired after child exited: before=%d after=%d bad=%+v", afterReturnKills, afterGraceKills, badAfter)
		}
	})

	t.Run("sighup-ignored-escalates-to-sigkill-pre-reap", func(t *testing.T) {
		agentHangupGrace = 60 * time.Millisecond
		readyFile := filepath.Join(t.TempDir(), "ready")
		cmd := exec.Command("/bin/sh", "-c", `trap '' HUP; : > "$1"; exec /bin/sleep 30`, "child", readyFile)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		childPID := cmd.Process.Pid
		for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(readyFile); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("child did not become ready")
			}
		}

		_, beforeKills, _ := snapshot()
		sigs := make(chan os.Signal, 4)
		sigs <- syscall.SIGHUP
		err, hungUp, _ := waitAgentChild(cmd, nil, sigs)
		if !hungUp {
			t.Fatal("expected hungUp=true")
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatalf("waitAgentChild err = %v, want ExitError", err)
		}
		if ws, ok := exit.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
			t.Fatalf("wait status = %v, want SIGKILL", exit.Sys())
		}
		_, _, bad := snapshot()
		if len(bad) != 0 {
			t.Fatalf("post-reap signals observed: %+v", bad)
		}
		if !slices.Contains(killsSince(beforeKills), killEvent{pid: childPID, sig: syscall.SIGKILL}) {
			t.Fatalf("expected pre-reap SIGKILL for %d", childPID)
		}
	})

	t.Run("direct-child-sighup-cleans-group-pre-reap", func(t *testing.T) {
		if !hasWaitChildExitNoReap {
			t.Skip("non-reaping child wait unsupported on this platform")
		}
		agentHangupGrace = time.Second
		subPIDFile := filepath.Join(t.TempDir(), "sub.pid")
		cmd := exec.Command("/bin/sh", "-c",
			`trap '' HUP; /bin/sleep 60 & printf '%s' "$!" > "$1"; trap - HUP; exec /bin/sleep 60`,
			"child", subPIDFile)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		childPID := cmd.Process.Pid
		subPID := readTestPIDFile(t, subPIDFile)
		t.Cleanup(func() { _ = syscall.Kill(subPID, syscall.SIGKILL) })

		_, beforeKills, _ := snapshot()
		sigs := make(chan os.Signal, 4) // wrapper does not receive its own SIGHUP
		if err := syscall.Kill(childPID, syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		_, hungUp, _ := waitAgentChild(cmd, nil, sigs)
		if !hungUp {
			t.Fatal("expected hungUp=true from direct child SIGHUP exit")
		}
		waitTestPIDGone(t, subPID)
		_, _, bad := snapshot()
		if len(bad) != 0 {
			t.Fatalf("post-reap signals observed: %+v", bad)
		}
		if !slices.Contains(killsSince(beforeKills), killEvent{pid: childPID, sig: syscall.SIGKILL}) {
			t.Fatalf("expected pre-reap SIGKILL cleanup for %d", childPID)
		}
	})

	t.Run("unverified-fgpgid-never-signaled-while-owned-fgpgid-is-signaled", func(t *testing.T) {
		agentHangupGrace = 60 * time.Millisecond

		// 1. Unrelated process in another session (Setsid: true): must never be signaled.
		otherSess := exec.Command("/bin/sleep", "30")
		otherSess.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := otherSess.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = syscall.Kill(-otherSess.Process.Pid, syscall.SIGKILL)
			_ = otherSess.Wait()
		})

		fg1 := prepareTestForeground(t, "claude")
		if !claimForeground(fg1.dir.Name(), otherSess.Process.Pid) {
			t.Fatal("claim otherSess failed")
		}
		cmd1 := exec.Command("/bin/sleep", "30")
		cmd1.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd1.Start(); err != nil {
			t.Fatal(err)
		}
		_, before1, _ := snapshot()
		sigs1 := make(chan os.Signal, 4)
		sigs1 <- syscall.SIGTERM
		sigs1 <- syscall.SIGHUP
		_, _, _ = waitAgentChild(cmd1, fg1.dir, sigs1)
		for _, ev := range killsSince(before1) {
			if ev.pid == otherSess.Process.Pid {
				t.Fatalf("signaled unrelated cross-session fgPGID %d: %+v", otherSess.Process.Pid, ev)
			}
		}
		if syscall.Kill(otherSess.Process.Pid, 0) != nil {
			t.Fatalf("unrelated cross-session process %d was killed", otherSess.Process.Pid)
		}

		// 2. Unrelated sibling process in the SAME session (Setpgid: true): must never be signaled.
		sameSess := exec.Command("/bin/sleep", "30")
		sameSess.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := sameSess.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = syscall.Kill(-sameSess.Process.Pid, syscall.SIGKILL)
			_ = sameSess.Wait()
		})

		fg2 := prepareTestForeground(t, "claude")
		if !claimForeground(fg2.dir.Name(), sameSess.Process.Pid) {
			t.Fatal("claim sameSess failed")
		}
		cmd2 := exec.Command("/bin/sleep", "30")
		cmd2.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd2.Start(); err != nil {
			t.Fatal(err)
		}
		_, before2, _ := snapshot()
		sigs2 := make(chan os.Signal, 4)
		sigs2 <- syscall.SIGTERM
		sigs2 <- syscall.SIGHUP
		_, _, _ = waitAgentChild(cmd2, fg2.dir, sigs2)
		for _, ev := range killsSince(before2) {
			if ev.pid == sameSess.Process.Pid {
				t.Fatalf("signaled unrelated same-session fgPGID %d: %+v", sameSess.Process.Pid, ev)
			}
		}
		if syscall.Kill(sameSess.Process.Pid, 0) != nil {
			t.Fatalf("unrelated same-session process %d was killed", sameSess.Process.Pid)
		}

		// 2b. Dead/reaped PID in fg.claimed: must never be signaled.
		deadCmd := exec.Command("/bin/sh", "-c", "exit 0")
		deadCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := deadCmd.Start(); err != nil {
			t.Fatal(err)
		}
		deadPID := deadCmd.Process.Pid
		if err := deadCmd.Wait(); err != nil {
			t.Fatal(err)
		}
		fgDead := prepareTestForeground(t, "claude")
		if !claimForeground(fgDead.dir.Name(), deadPID) {
			t.Fatal("claim deadPID failed")
		}
		cmdDead := exec.Command("/bin/sleep", "30")
		cmdDead.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmdDead.Start(); err != nil {
			t.Fatal(err)
		}
		_, beforeDead, _ := snapshot()
		sigsDead := make(chan os.Signal, 4)
		sigsDead <- syscall.SIGHUP
		_, _, _ = waitAgentChild(cmdDead, fgDead.dir, sigsDead)
		for _, ev := range killsSince(beforeDead) {
			if ev.pid == deadPID {
				t.Fatalf("signaled already-reaped fgPGID %d: %+v", deadPID, ev)
			}
		}

		// 3. Real owned grandchild in its own PGID inside wrapper's session: MUST be signaled.
		fg3 := prepareTestForeground(t, "codex")
		claimedPath := filepath.Join(fg3.dir.Name(), fgClaimedFile)
		cmd3 := exec.Command("/usr/bin/env", "bash", "-c",
			`set -m; /bin/sleep 60 & printf '%s\n' "$!" > "$1"; wait`,
			"wrapper", claimedPath)
		cmd3.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd3.Start(); err != nil {
			t.Fatal(err)
		}
		grandPID := readTestPIDFile(t, claimedPath)
		t.Cleanup(func() { _ = syscall.Kill(-grandPID, syscall.SIGKILL) })
		// Wait until bash has put the background job into its own PGID == grandPID.
		for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if pgid, err := unix.Getpgid(grandPID); err == nil && pgid == grandPID {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("grandchild %d did not move to its own PGID", grandPID)
			}
		}
		_, before3, _ := snapshot()
		sigs3 := make(chan os.Signal, 4)
		sigs3 <- syscall.SIGHUP
		_, hungUp, _ := waitAgentChild(cmd3, fg3.dir, sigs3)
		if !hungUp {
			t.Fatal("expected hungUp=true for owned fgPGID case")
		}
		waitTestPIDGone(t, grandPID)
		signaledGrand := false
		for _, ev := range killsSince(before3) {
			if ev.pid == grandPID {
				signaledGrand = true
				break
			}
		}
		if !signaledGrand {
			t.Fatalf("owned grandchild fgPGID %d was not signaled; kills=%+v", grandPID, killsSince(before3))
		}
		_, _, bad := snapshot()
		if len(bad) != 0 {
			t.Fatalf("post-reap signals observed: %+v", bad)
		}
	})

	t.Run("signals-racing-immediate-exit-never-signal-post-reap", func(t *testing.T) {
		agentHangupGrace = 10 * time.Millisecond
		beforeWaits, _, _ := snapshot()
		for i := range 10 {
			cmd := exec.Command("/bin/sh", "-c", "exit 0")
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			sigs := make(chan os.Signal, 4)
			go func(delay time.Duration) {
				time.Sleep(delay)
				sigs <- syscall.SIGTERM
				sigs <- syscall.SIGHUP
			}(time.Duration(i%4) * time.Millisecond)
			_, _, _ = waitAgentChild(cmd, nil, sigs)
		}
		time.Sleep(40 * time.Millisecond)
		waits, _, bad := snapshot()
		if waits < beforeWaits+10 {
			t.Fatalf("expected at least %d waits, got %d", beforeWaits+10, waits)
		}
		if len(bad) != 0 {
			t.Fatalf("post-reap signals during race: %+v", bad)
		}
	})
}
