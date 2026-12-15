package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/store"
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

func TestShimPrepareForegroundReuseAndRewrite(t *testing.T) {
	if isolate(t) {
		return
	}
	setupTestHome(t)
	run := "run-shim-reuse"
	runDir, err := store.Dir(run)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(runDir, 0700); err != nil {
		t.Fatal(err)
	}

	inodeOf := func(t *testing.T, p string) uint64 {
		t.Helper()
		st, err := os.Lstat(p)
		if err != nil {
			t.Fatalf("lstat %s: %v", p, err)
		}
		sys, ok := st.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatalf("unexpected stat sys type for %s", p)
		}
		return sys.Ino
	}

	// First call creates fg-bin and shim.
	outEnv, gotDir, err := prepareForegroundShim(run, "claude", "", []string{"PATH=/usr/bin"})
	if err != nil {
		t.Fatalf("first prepareForegroundShim: %v", err)
	}
	if gotDir != runDir {
		t.Fatalf("runDir = %q, want %q", gotDir, runDir)
	}
	shimPath := filepath.Join(runDir, fgBinSubdir, "claude")
	if !strings.HasPrefix(outEnv[0], "PATH="+filepath.Join(runDir, fgBinSubdir)+string(os.PathListSeparator)) {
		t.Fatalf("PATH not prepended: %v", outEnv)
	}
	wantBody, err := os.ReadFile(shimPath)
	if err != nil {
		t.Fatal(err)
	}
	st1, err := os.Lstat(shimPath)
	if err != nil {
		t.Fatal(err)
	}
	if !st1.Mode().IsRegular() || st1.Mode().Perm() != 0700 {
		t.Fatalf("initial shim mode = %v, want regular 0700", st1.Mode())
	}
	ino1 := inodeOf(t, shimPath)

	// Second call with identical inputs must skip rewrite and keep the same inode.
	if _, _, err := prepareForegroundShim(run, "claude", "", []string{"PATH=/usr/bin"}); err != nil {
		t.Fatalf("second prepareForegroundShim: %v", err)
	}
	if ino2 := inodeOf(t, shimPath); ino2 != ino1 {
		t.Fatalf("unchanged shim was rewritten: inode %d -> %d", ino1, ino2)
	}

	// Same-size altered content must trigger rewrite.
	altered := append([]byte(nil), wantBody...)
	altered[len(altered)-2] ^= 0x01
	if err := os.WriteFile(shimPath, altered, 0700); err != nil {
		t.Fatal(err)
	}
	inoBeforeContent := inodeOf(t, shimPath)
	if _, _, err := prepareForegroundShim(run, "claude", "", []string{"PATH=/usr/bin"}); err != nil {
		t.Fatalf("rewrite after content change: %v", err)
	}
	gotBody, err := os.ReadFile(shimPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBody, wantBody) {
		t.Fatalf("shim content not restored: got %q, want %q", gotBody, wantBody)
	}
	if inoAfterContent := inodeOf(t, shimPath); inoAfterContent == inoBeforeContent {
		t.Fatalf("content change should replace shim via atomic rename (same inode %d)", inoAfterContent)
	}

	// Mode change (wrong perms despite matching content/size) must trigger rewrite back to 0700.
	if err := os.Chmod(shimPath, 0755); err != nil {
		t.Fatal(err)
	}
	inoBeforeMode := inodeOf(t, shimPath)
	if _, _, err := prepareForegroundShim(run, "claude", "", []string{"PATH=/usr/bin"}); err != nil {
		t.Fatalf("rewrite after mode change: %v", err)
	}
	stMode, err := os.Lstat(shimPath)
	if err != nil {
		t.Fatal(err)
	}
	if !stMode.Mode().IsRegular() || stMode.Mode().Perm() != 0700 {
		t.Fatalf("shim mode after chmod fix = %v, want regular 0700", stMode.Mode())
	}
	if inoAfterMode := inodeOf(t, shimPath); inoAfterMode == inoBeforeMode {
		t.Fatalf("mode change should replace shim via atomic rename (same inode %d)", inoAfterMode)
	}

	// Symlink pointing to a regular 0700 file with identical body must be rejected (Lstat) and replaced.
	target := filepath.Join(t.TempDir(), "external-target")
	if err := os.WriteFile(target, wantBody, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(shimPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, shimPath); err != nil {
		t.Fatal(err)
	}
	if _, _, err := prepareForegroundShim(run, "claude", "", []string{"PATH=/usr/bin"}); err != nil {
		t.Fatalf("rewrite over symlink: %v", err)
	}
	stLink, err := os.Lstat(shimPath)
	if err != nil {
		t.Fatal(err)
	}
	if stLink.Mode()&os.ModeSymlink != 0 || !stLink.Mode().IsRegular() || stLink.Mode().Perm() != 0700 {
		t.Fatalf("symlink was not replaced with regular 0700 file: mode=%v", stLink.Mode())
	}
	gotBody, err = os.ReadFile(shimPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBody, wantBody) {
		t.Fatalf("shim content after symlink replacement mismatch")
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
