package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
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
