package extmgr

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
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

	var (
		capHits   atomic.Int64
		swEnabled atomic.Bool
	)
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
	mux.HandleFunc("GET /_ext/capabilities", func(w http.ResponseWriter, r *http.Request) {
		capHits.Add(1)
		if delayMs, _ := strconv.Atoi(os.Getenv("ARGO_EXT_CAP_DELAY_MS")); delayMs > 0 {
			timer := time.NewTimer(time.Duration(delayMs) * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-r.Context().Done():
				return
			}
		}
		if os.Getenv("ARGO_EXT_CAP_FAIL") == "1" {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		caps := []string{"cap.v1"}
		if swEnabled.Load() {
			caps = []string{"cap.v2"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"capabilities": caps})
	})
	mux.HandleFunc("GET /_ext/cap-hits", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"hits": capHits.Load()})
	})
	mux.HandleFunc("POST /_ext/config/switch", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Key   string `json:"key"`
			Value bool   `json:"value"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		swEnabled.Store(body.Value)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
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
			case <-time.After(10 * time.Second):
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

func writeCapabilitiesEchoExtension(t *testing.T, root, id string) {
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
	rules := providers.CLIRuleSet{
		SCMBuilds: []providers.SCMBuildRule{{
			Binary:      "acme-cli",
			ValueFlags:  []string{"--site"},
			Path:        []string{"build", "submit"},
			RepoPos:     2,
			BranchFlags: []string{"--branch", "-b"},
			TypeFlags:   []string{"--type", "-t"},
			SiteFlags:   []string{"--site"},
			DefaultType: "test",
		}},
	}
	rb, err := json.Marshal(rules)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "cli_rules.json"), rb, 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := Manifest{
		ID:      id,
		Name:    id,
		Version: "1.0.0",
		Runtime: RuntimeSpec{
			Commands: map[string][]string{"default": {helperPath}},
		},
		Contributes: Contributes{
			CapabilitiesEndpoint: "/_ext/capabilities",
			CLIRules:             "cli_rules.json",
			ConfigSwitches:       []ConfigSwitchDef{{Key: "test.sw", Label: "Test Switch"}},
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

func readCapHits(t *testing.T, ext *Extension) int64 {
	t.Helper()
	var resp struct {
		Hits int64 `json:"hits"`
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := ext.callJSON(ctx, http.MethodGet, "/_ext/cap-hits", nil, &resp); err != nil {
		t.Fatalf("read cap-hits: %v", err)
	}
	return resp.Hits
}

func TestManagerCapabilitiesCacheSingleflightInvalidationAndCommandReader(t *testing.T) {
	if os.Getenv("ARGO_EXT_RUNTIME_ECHO") == "1" {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	providers.ClearCLIRules()
	providers.SetCommandReader(nil)
	t.Cleanup(func() {
		providers.ClearCLIRules()
		providers.SetCommandReader(nil)
	})

	root := t.TempDir()
	writeCapabilitiesEchoExtension(t, root, "cap-cache-ext")

	mgr, err := NewFromDir(root)
	if err != nil {
		t.Fatalf("NewFromDir: %v", err)
	}
	defer mgr.Close()

	// Populate negative cache before extension starts, then verify Start invalidates it.
	if got := mgr.Capabilities(); len(got) != 0 {
		t.Fatalf("Capabilities before Start = %v, want empty", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ext := mgr.Extensions()[0]

	// 50 unrelated commands through RuleCommandReader must not trigger Capabilities RPCs at all.
	reader := providers.RuleCommandReader{Enabled: func() bool { return len(mgr.Capabilities()) > 0 }}
	var agent model.Agent
	now := time.Date(2026, 10, 14, 6, 0, 0, 0, time.UTC)
	for i := 0; i < 50; i++ {
		reader.Started(&agent, "noop", "git status", now)
	}
	if hits := readCapHits(t, ext); hits != 0 {
		t.Fatalf("unrelated commands triggered %d capabilities RPCs, want 0", hits)
	}

	// Concurrent burst + 50 matching commands deduplicate into a single RPC.
	var wg sync.WaitGroup
	startGate := make(chan struct{})
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startGate
			caps := mgr.Capabilities()
			if !slices.Equal(caps, []string{"cap.v1"}) {
				t.Errorf("concurrent Capabilities = %v, want [cap.v1]", caps)
			}
			// Mutate returned slice to confirm cache returns defensive clones.
			if len(caps) > 0 {
				caps[0] = "mutated"
			}
		}()
	}
	close(startGate)
	wg.Wait()

	for i := 0; i < 50; i++ {
		reader.Started(&agent, "build", "acme-cli --site us build submit org/svc -b feat/x", now)
	}
	if hits := readCapHits(t, ext); hits != 1 {
		t.Fatalf("cached + singleflight capabilities RPC count = %d, want 1", hits)
	}
	if got := mgr.Capabilities(); !slices.Equal(got, []string{"cap.v1"}) {
		t.Fatalf("cache was mutated by caller: got %v, want [cap.v1]", got)
	}

	// SetConfigSwitch invalidates the cache so the updated capability is immediately visible.
	if err := mgr.SetConfigSwitch("test.sw", true); err != nil {
		t.Fatalf("SetConfigSwitch: %v", err)
	}
	if got := mgr.Capabilities(); !slices.Equal(got, []string{"cap.v2"}) {
		t.Fatalf("Capabilities after SetConfigSwitch = %v, want [cap.v2]", got)
	}
	if hits := readCapHits(t, ext); hits != 2 {
		t.Fatalf("capabilities RPC count after switch = %d, want 2", hits)
	}

	// Daemon exit invalidates the cache immediately.
	ext.mu.Lock()
	pid := ext.cmd.Process.Pid
	doneCh := ext.done
	ext.mu.Unlock()
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for killed extension")
	}
	if got := mgr.Capabilities(); len(got) != 0 {
		t.Fatalf("Capabilities after daemon exit = %v, want empty", got)
	}
}

func TestManagerCapabilitiesCachesTimeoutErrorsWithoutMultiplyingLatency(t *testing.T) {
	if os.Getenv("ARGO_EXT_RUNTIME_ECHO") == "1" {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("ARGO_EXT_CAP_DELAY_MS", "250")
	origTimeout := capCallTimeout
	origErrTTL := capCacheErrorTTL
	capCallTimeout = 80 * time.Millisecond
	capCacheErrorTTL = 5 * time.Second
	t.Cleanup(func() {
		capCallTimeout = origTimeout
		capCacheErrorTTL = origErrTTL
	})

	root := t.TempDir()
	writeCapabilitiesEchoExtension(t, root, "cap-slow-ext")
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
	ext := mgr.Extensions()[0]

	start := time.Now()
	for i := 0; i < 20; i++ {
		if got := mgr.Capabilities(); len(got) != 0 {
			t.Fatalf("iter %d Capabilities = %v, want empty on timeout", i, got)
		}
	}
	elapsed := time.Since(start)
	if elapsed > 600*time.Millisecond {
		t.Fatalf("20 timed-out Capabilities calls took %v, expected error-TTL caching (~80ms)", elapsed)
	}
	if hits := readCapHits(t, ext); hits != 1 {
		t.Fatalf("slow capabilities RPC hits = %d, want 1", hits)
	}
}

func TestExtensionStopNeverSignalsReapedPID(t *testing.T) {
	if os.Getenv("ARGO_EXT_RUNTIME_ECHO") == "1" {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	writeRuntimeEchoExtension(t, root, "reaped-pid-ext")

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
	ext := mgr.Extensions()[0]
	ext.mu.Lock()
	if ext.cmd == nil || ext.cmd.Process == nil || ext.cmd.Process.Pid <= 0 {
		ext.mu.Unlock()
		t.Fatal("missing running extension PID")
	}
	pid := ext.cmd.Process.Pid
	doneCh := ext.done
	ext.mu.Unlock()

	_ = syscall.Kill(-pid, syscall.SIGKILL)
	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for extension exit")
	}

	ext.mu.Lock()
	remainingCmd := ext.cmd
	ext.mu.Unlock()
	if remainingCmd != nil {
		t.Fatalf("ext.cmd still populated after cmd.Wait() reaped PID %d", pid)
	}

	var (
		mu       sync.Mutex
		signaled []int
	)
	origKill := killExtProcessGroup
	killExtProcessGroup = func(p int, sig syscall.Signal) error {
		mu.Lock()
		signaled = append(signaled, p)
		mu.Unlock()
		return origKill(p, sig)
	}
	t.Cleanup(func() { killExtProcessGroup = origKill })

	mgr.Close()

	mu.Lock()
	got := append([]int(nil), signaled...)
	mu.Unlock()
	if len(got) != 0 {
		t.Fatalf("Manager.Close signaled already-reaped PID(s): %v", got)
	}

	// Narrow race window: cmd.Wait() has already reaped the process before the reaper
	// acquires e.mu and closes done. stop() must see os.ErrProcessDone and skip signaling.
	shortCmd := exec.Command("/bin/sh", "-c", "exit 0")
	if err := shortCmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := shortCmd.Wait(); err != nil {
		t.Fatal(err)
	}
	pendingDone := make(chan struct{})
	fakeExt := &Extension{cmd: shortCmd, done: pendingDone}
	go func() {
		time.Sleep(10 * time.Millisecond)
		close(pendingDone)
	}()
	fakeExt.stop()

	mu.Lock()
	got = append([]int(nil), signaled...)
	mu.Unlock()
	if len(got) != 0 {
		t.Fatalf("stop() signaled reaped cmd during pre-close window: %v", got)
	}
}
