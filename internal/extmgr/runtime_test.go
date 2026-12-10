package extmgr

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/auth"
	"loom/internal/paths"
	"loom/internal/peercred"
)

// TestExtMgrRuntimeEchoDaemon is invoked as a subprocess by runtime_test.go
// when ARGO_EXT_RUNTIME_ECHO=1 is set.
func TestExtMgrRuntimeEchoDaemon(t *testing.T) {
	if os.Getenv("ARGO_EXT_RUNTIME_ECHO") != "1" {
		return
	}
	sock := os.Getenv("ARGO_EXT_SOCKET")
	if sock == "" {
		t.Fatal("ARGO_EXT_SOCKET missing")
	}
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ln.Close()
		_ = os.Remove(sock)
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /_ext/health", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		if os.Getenv("ARGO_EXT_RUNTIME_EARLY_EXIT") == "1" {
			go func() {
				os.Exit(0)
			}()
		}
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"path":           r.URL.Path,
			"query":          r.URL.RawQuery,
			"authorization":  r.Header.Get("Authorization"),
			"cookie":         r.Header.Get("Cookie"),
			"pageKey":        r.Header.Get(auth.PageKeyHeader),
			"xForwardedFor":  r.Header.Get("X-Forwarded-For"),
			"forwarded":      r.Header.Get("Forwarded"),
			"customHeader":   r.Header.Get("X-Custom-Header"),
		})
	})
	srv := &http.Server{Handler: mux}
	_ = srv.Serve(ln)
}

func writeRuntimeEchoExtension(t *testing.T, root, id string) {
	t.Helper()
	extDir := filepath.Join(root, id)
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nexport ARGO_EXT_RUNTIME_ECHO=1\nexec \"" + os.Args[0] + "\" -test.run=^TestExtMgrRuntimeEchoDaemon$\n"
	helperPath := filepath.Join(extDir, "run-echo.sh")
	if err := os.WriteFile(helperPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := Manifest{
		ID:      id,
		Name:    id,
		Version: "1.0.0",
		Runtime: RuntimeSpec{
			Commands: map[string][]string{"default": {helperPath}},
		},
	}
	mb, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, ManifestFile), mb, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestExtensionSocketLongIDLongStateDirPrivateAndStripsCredentials(t *testing.T) {
	if os.Getenv("ARGO_EXT_RUNTIME_ECHO") == "1" {
		return
	}
	// Make XDG_STATE_HOME intentionally longer than SocketPathLimit() so
	// EnsureSocketPath must create its private alias symlink, and ignore a bogus
	// XDG_RUNTIME_DIR completely.
	deepState := filepath.Join(t.TempDir(), strings.Repeat("s", 40), strings.Repeat("d", 40), strings.Repeat("p", 40))
	t.Setenv("XDG_STATE_HOME", deepState)
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(t.TempDir(), "ignored-runtime-dir"))

	// 64-character valid manifest ID (maximum allowed by manifest.go, previously
	// overflowing paths.maxSocketName=48 and falling back to /tmp/ae-<id>-<pid>.sock).
	longID := "ext-" + strings.Repeat("a1b2c3d4", 7) + "zzzz"
	if len(longID) != 64 {
		t.Fatalf("fixture ID len = %d, want 64", len(longID))
	}
	root := t.TempDir()
	writeRuntimeEchoExtension(t, root, longID)

	mgr, err := NewFromDir(root)
	if err != nil {
		t.Fatalf("NewFromDir: %v", err)
	}
	defer mgr.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	exts := mgr.Extensions()
	if len(exts) != 1 {
		t.Fatalf("got %d extensions, want 1", len(exts))
	}
	ext := exts[0]
	ext.mu.Lock()
	sockPath := ext.sockPath
	cmdPID := 0
	if ext.cmd != nil && ext.cmd.Process != nil {
		cmdPID = ext.cmd.Process.Pid
	}
	doneCh := ext.done
	ext.mu.Unlock()
	if sockPath == "" {
		t.Fatal("extension failed to start and bind socket")
	}
	if strings.Contains(sockPath, "ae-"+longID) || strings.Contains(sockPath, "ignored-runtime-dir") {
		t.Fatalf("socket fell back to unsafe /tmp or XDG_RUNTIME_DIR path: %s", sockPath)
	}
	stateDir, err := paths.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	extSockDir := filepath.Join(stateDir, "ext-sockets")
	info, err := os.Stat(extSockDir)
	if err != nil {
		t.Fatalf("private ext-sockets dir missing: %v", err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("ext-sockets mode = %o, want 0700", info.Mode().Perm())
	}

	// Verify ReverseProxy strips Loom auth headers, cookies, forwarding headers,
	// and token/page-key query params while preserving legitimate query/headers.
	mux := http.NewServeMux()
	mgr.Register(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/ext/"+longID+"/echo?keep=yes&t=secret-token&"+auth.PageKeyQuery+"=secret-pk&"+auth.MediaKeyQuery+"=secret-mk", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer super-secret-loom-token")
	req.Header.Set("Cookie", "loom_3430=session-cookie; other=1")
	req.Header.Set(auth.PageKeyHeader, "secret-page-key")
	req.Header.Set("X-Forwarded-For", "198.51.100.1")
	req.Header.Set("Forwarded", "for=198.51.100.1")
	req.Header.Set("X-Custom-Header", "allowed-value")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("proxied GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("proxied status = %d, want 200", resp.StatusCode)
	}
	var echoed map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&echoed); err != nil {
		t.Fatalf("decode echo: %v", err)
	}
	for _, key := range []string{"authorization", "cookie", "pageKey", "xForwardedFor", "forwarded"} {
		if echoed[key] != "" {
			t.Errorf("proxied request leaked %s = %q", key, echoed[key])
		}
	}
	if strings.Contains(echoed["query"], "secret-token") || strings.Contains(echoed["query"], "secret-pk") ||
		strings.Contains(echoed["query"], "secret-mk") || strings.Contains(echoed["query"], auth.MediaKeyQuery+"=") ||
		!strings.Contains(echoed["query"], "keep=yes") {
		t.Errorf("unexpected forwarded query %q", echoed["query"])
	}
	if echoed["customHeader"] != "allowed-value" {
		t.Errorf("custom header lost: %q", echoed["customHeader"])
	}

	// Verify that once the supervised extension process exits, proxy routes
	// immediately return 503 instead of keeping a stale proxy mounted.
	if cmdPID <= 0 {
		t.Fatal("missing extension process PID")
	}
	_ = syscall.Kill(-cmdPID, syscall.SIGKILL)
	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for killed extension process to exit")
	}
	resp2, err := http.Get(ts.URL + "/api/ext/" + longID + "/echo")
	if err != nil {
		t.Fatalf("GET after crash: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status after extension exit = %d, want 503", resp2.StatusCode)
	}
}

func TestExtensionSocketPeerCredFailureRefusesDial(t *testing.T) {
	if os.Getenv("ARGO_EXT_RUNTIME_ECHO") == "1" {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	writeRuntimeEchoExtension(t, root, "peer-check-ext")

	origCheck := checkExtPeerCred
	checkExtPeerCred = func(*net.UnixConn, int) error { return peercred.ErrForeign }
	t.Cleanup(func() { checkExtPeerCred = origCheck })

	mgr, err := NewFromDir(root)
	if err != nil {
		t.Fatalf("NewFromDir: %v", err)
	}
	defer mgr.Close()

	ext := mgr.Extensions()[0]
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := ext.start(ctx); err == nil {
		t.Fatal("extension unexpectedly became healthy despite peercred.ErrForeign")
	}
	if _, ok := ext.runningClient(); ok {
		t.Fatal("extension published client despite peercred failure")
	}
}

// Regression test for R03: closing done inside e.mu guarantees that an early
// extension exit right after waitHealthy succeeds never leaves stale non-nil
// e.client/e.proxy published for a dead extension.
func TestExtensionEarlyExitAfterHealthCheckNeverLeavesStaleProxy(t *testing.T) {
	if os.Getenv("ARGO_EXT_RUNTIME_ECHO") == "1" {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("ARGO_EXT_RUNTIME_EARLY_EXIT", "1")
	root := t.TempDir()
	const extID = "early-exit-ext"
	writeRuntimeEchoExtension(t, root, extID)

	for i := 0; i < 6; i++ {
		mgr, err := NewFromDir(root)
		if err != nil {
			t.Fatalf("iter %d NewFromDir: %v", i, err)
		}
		mux := http.NewServeMux()
		mgr.Register(mux)
		ts := httptest.NewServer(mux)

		ext := mgr.Extensions()[0]
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = ext.start(ctx)
		cancel()

		ext.mu.Lock()
		doneCh := ext.done
		ext.mu.Unlock()
		if doneCh != nil {
			select {
			case <-doneCh:
			case <-time.After(3 * time.Second):
				ts.Close()
				mgr.Close()
				t.Fatalf("iter %d: timed out waiting for early-exit extension to terminate", i)
			}
		}

		ext.mu.Lock()
		staleClient, staleProxy := ext.client, ext.proxy
		ext.mu.Unlock()
		if staleClient != nil || staleProxy != nil {
			ts.Close()
			mgr.Close()
			t.Fatalf("iter %d: stale client=%v proxy=%v left published after extension exit", i, staleClient != nil, staleProxy != nil)
		}
		resp, err := http.Get(ts.URL + "/api/ext/" + extID + "/echo")
		if err != nil {
			ts.Close()
			mgr.Close()
			t.Fatalf("iter %d GET after early exit: %v", i, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			ts.Close()
			mgr.Close()
			t.Fatalf("iter %d status after early exit = %d, want 503", i, resp.StatusCode)
		}
		ts.Close()
		mgr.Close()
	}
}
