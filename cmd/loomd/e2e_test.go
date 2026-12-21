package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/agent/model"
	"loom/internal/herdrcore"
	"loom/internal/paths"
	"loom/internal/procid"
	"loom/internal/testisolate"
)

// e2e drives the real binary: serve --daemon, ptyd, terminals and agents,
// in a private HOME on leased daemon and gateway ports.
type e2e struct {
	t           *testing.T
	base        string
	state       string
	bin         string
	daemonPort  int
	portOnce    sync.Once
	gatewayMu   sync.Mutex
	gatewayPort int
	cleanupOnce sync.Once
	token       string
	resources   *testisolate.Scope
	env         []string
}

func newE2E(t *testing.T, buildFlags ...string) *e2e {
	if testing.Short() {
		t.Skip("builds and runs the binary")
	}
	base, err := os.MkdirTemp("", "loom-e2e-")
	if err != nil {
		t.Fatal(err)
	}
	e := &e2e{t: t, base: base, bin: filepath.Join(base, "bin", "argo")}
	t.Cleanup(e.cleanup)
	home := filepath.Join(base, "home")
	testisolate.CreateNativeHomes(t, home)
	// serve merges its login shell's PATH in front of its own (loginpath.go),
	// and that shell reads HOME's startup files. A private rc keeps the test
	// daemon independent of the developer's real rc and keeps this test's bin
	// first: without it the machine's own /usr/local/bin (a real CLI) would
	// come before the fakes, because the login shell's PATH goes in front.
	if err := os.WriteFile(filepath.Join(home, ".profile"), []byte("export PATH="+shellQuote(filepath.Join(base, "bin"))+":\"$PATH\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// A daemon that finds no ripgrep downloads one (serve's dependency
	// install). The test PATH has none (testisolate keeps it to system tools),
	// so hand the daemon the developer's rg where it looks after PATH: a stub
	// in the private home, never a link, so a test that writes its own rg
	// there cannot reach the real binary.
	if rg := testisolate.RipgrepPath(); rg != "" {
		stub := filepath.Join(home, ".local", "bin", "rg")
		if err := os.MkdirAll(filepath.Dir(stub), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(stub, []byte("#!/bin/sh\nexec "+shellQuote(rg)+" \"$@\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, value := range os.Environ() {
		key, _, _ := strings.Cut(value, "=")
		if strings.HasPrefix(key, "LOOM_") || key == "CLAUDE_CONFIG_DIR" || key == "CODEX_HOME" {
			continue
		}
		e.env = append(e.env, value)
	}
	e.state = filepath.Join(base, "state")
	e.env = append(e.env, "HOME="+home, "XDG_STATE_HOME="+e.state, "XDG_CONFIG_HOME="+filepath.Join(base, "config"),
		"XDG_DATA_HOME="+filepath.Join(home, ".local", "share"), "XDG_CACHE_HOME="+filepath.Join(base, "cache"), "XDG_RUNTIME_DIR="+filepath.Join(base, "runtime"),
		"LOOM_CLI_PATH="+filepath.Join(base, "bin"), "PATH="+filepath.Join(base, "bin")+":"+os.Getenv("PATH"))
	var scopeErr error
	e.env, e.resources, scopeErr = testisolate.TrackEnv(e.env, base)
	if scopeErr != nil {
		t.Fatal(scopeErr)
	}
	if err := os.MkdirAll(filepath.Join(base, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if len(buildFlags) == 0 {
		// One default build is shared by every test; each test still gets its
		// own hard link so process command lines carry its private directory.
		if err := os.Link(sharedLoomd(t), e.bin); err != nil {
			t.Fatalf("link shared argo: %v", err)
		}
	} else {
		buildArgs := append([]string{"build", "-tags=argo_test_bin"}, buildFlags...)
		buildArgs = append(buildArgs, "-o", e.bin, ".")
		build := exec.Command(goTool(t), buildArgs...)
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build: %v %s", err, out)
		}
	}
	// File preparation can precede t.Parallel. No port is leased until the
	// test resumes and uses it; paused fixtures must not consume the pool.
	os.MkdirAll(filepath.Join(base, "config", "loom"), 0700)
	if err := os.WriteFile(filepath.Join(base, "config", "loom", "config.json"), []byte(e2eGatewayConfig), 0600); err != nil {
		t.Fatal(err)
	}

	return e
}

func (e *e2e) cleanup() {
	e.cleanupOnce.Do(func() {
		if e.resources != nil {
			if err := e.resources.Close(); err != nil {
				e.t.Error("private e2e resource cleanup:", err)
			}
		} else if err := os.RemoveAll(e.base); err != nil {
			e.t.Error(err)
		}
	})
}

func (e *e2e) reservePort(avoid int) int {
	// Cleanup is LIFO: close the Scope before releasing this lease. Defer
	// registration so this also holds when port allocation calls t.Fatal.
	defer e.t.Cleanup(e.cleanup)
	return testPort(e.t, avoid)
}

func (e *e2e) port() int {
	e.portOnce.Do(func() {
		// A local identity test supplies a listener it already owns.
		if e.daemonPort == 0 {
			e.daemonPort = e.reservePort(0)
		}
	})
	return e.daemonPort
}

// Configure the gateway immediately before serve, after callers have written
// their profiles and dispatch overrides. Keep explicit listener/conflict
// fixtures; replace unspecified or ephemeral addresses with a retained lease.
func (e *e2e) prepareGateway() {
	e.gatewayMu.Lock()
	defer e.gatewayMu.Unlock()
	path := filepath.Join(e.base, "config", "loom", "config.json")
	data, err := os.ReadFile(path)
	if err != nil {
		e.t.Fatal(err)
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal(data, &config); err != nil {
		e.t.Fatal(err)
	}
	var gateway map[string]json.RawMessage
	if data := config["gateway"]; len(data) != 0 {
		if err := json.Unmarshal(data, &gateway); err != nil {
			e.t.Fatal(err)
		}
	}
	var listen string
	if data := gateway["listen"]; len(data) != 0 {
		if err := json.Unmarshal(data, &listen); err != nil {
			e.t.Fatal(err)
		}
	}
	if listen != "" && listen != "127.0.0.1:0" {
		return
	}
	if e.gatewayPort == 0 {
		e.gatewayPort = e.reservePort(e.port())
	}
	if gateway == nil {
		gateway = make(map[string]json.RawMessage)
	}
	gateway["listen"], err = json.Marshal(fmt.Sprintf("127.0.0.1:%d", e.gatewayPort))
	if err != nil {
		e.t.Fatal(err)
	}
	config["gateway"], err = json.Marshal(gateway)
	if err != nil {
		e.t.Fatal(err)
	}
	data, err = json.Marshal(config)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		e.t.Fatal(err)
	}
}

// fakeCLI pins a fake CLI shell script to this test's loomd: LOOMD is set to
// e.bin right after the shebang and the script exits 97 unless that file is
// executable. Fakes call "$LOOMD" hook, never a `loomd` found on PATH, which
// outside the sandbox is the user's live install.
func (e *e2e) fakeCLI(script string) string {
	shebang, rest, ok := strings.Cut(script, "\n")
	if !ok || !strings.HasPrefix(shebang, "#!") {
		e.t.Fatal("fake CLI script must start with #!")
	}
	quoted := "'" + strings.ReplaceAll(e.bin, "'", `'\''`) + "'"
	return shebang + "\nLOOMD=" + quoted + "\n[ -x \"$LOOMD\" ] || { echo \"fake CLI: Argo 不可执行: $LOOMD\" >&2; exit 97; }\n" + rest
}

// e2eGatewayConfig is the config every e2e test starts from; prepareGateway
// fills its leased listen address before serve. The CPU/memory
// dispatch limits (FT20-02) are at 100 % so whatever this shared machine is
// doing cannot queue a task the test expects to start; a test of the limits
// writes its own values.
const e2eGatewayConfig = `{"tasks":{"maxCPU":1,"maxMem":1}}`

func goTool(t *testing.T) string {
	path, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go is not on PATH")
	}
	return path
}

var (
	sharedBinOnce  sync.Once
	sharedBinDir   string
	sharedBinPath  string
	sharedBinOwned bool
	sharedBinErr   error
)

// sharedBinEnv hands the parent's build to isolated child test processes.
const sharedBinEnv = "LOOM_TEST_SHARED_LOOMD"

// sharedLoomd builds the default loomd binary once per test process. Every
// newE2E test previously spawned its own `go build`, which dominated the
// package: the build is identical for all of them. An isolated child test
// process inherits the parent's build through LOOM_TEST_SHARED_LOOMD, so the
// same binary is not rebuilt once per child.
func sharedLoomd(t *testing.T) string {
	t.Helper()
	err := ensureSharedBuild()
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			t.Skip("go is not on PATH")
		}
		t.Fatal(err)
	}
	return sharedBinPath
}

// prepareSharedBuild builds once without failing a test that does not need
// the binary; the child reports any real build error.
func prepareSharedBuild() {
	if _, err := exec.LookPath("go"); err == nil {
		_ = ensureSharedBuild()
	}
}

func ensureSharedBuild() error {
	sharedBinOnce.Do(func() {
		if inherited := os.Getenv(sharedBinEnv); inherited != "" {
			if info, err := os.Stat(inherited); err == nil && !info.IsDir() {
				sharedBinPath = inherited
				return
			}
		}
		if _, err := exec.LookPath("go"); err != nil {
			sharedBinErr = err
			return
		}
		dir, err := os.MkdirTemp("", "loom-e2e-shared-")
		if err != nil {
			sharedBinErr = err
			return
		}
		sharedBinDir = dir
		sharedBinPath = filepath.Join(dir, "argo")
		out, err := exec.Command("go", "build", "-tags=argo_test_bin", "-o", sharedBinPath, ".").CombinedOutput()
		if err != nil {
			sharedBinErr = fmt.Errorf("build: %v %s", err, out)
			return
		}
		sharedBinOwned = true
		os.Setenv(sharedBinEnv, sharedBinPath)
	})
	return sharedBinErr
}

// Share the second build used by real supervised update tests. Never
// write to an inherited test binary's directory.
var buildNext = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "argo-e2e-update-")
	if err != nil {
		return "", err
	}
	nextBuildDir = dir
	next := filepath.Join(dir, "argo-linux")
	build := exec.Command("go", "build", "-tags=argo_test_bin", "-ldflags", "-X loom/internal/server.Version=1.0.90 -X loom/internal/server.Commit=0123456789ab -X loom/internal/server.buildText=90", "-o", next, ".")
	if out, err := build.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build update: %s, %w", out, err)
	}
	return next, nil
})

var nextBuildDir string

func nextLoomd(t *testing.T) string {
	t.Helper()
	// Package checks supply both releases so a historical binary upgrades
	// to the exact candidate instead of the synthetic second build.
	if path := os.Getenv("LOOM_TEST_UPDATE_BINARY"); path != "" {
		return path
	}
	path, err := buildNext()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func (e *e2e) update() string {
	e.t.Helper()
	out, err := e.loomd("update", "--binary", nextLoomd(e.t), "--json")
	var result updateResult
	if err != nil || json.Unmarshal([]byte(out), &result) != nil || !result.Restarted || result.Path == "" {
		e.t.Fatalf("update: %v %s", err, out)
	}
	return result.Path
}

// removeSharedBuild discards the binary after the test process ends. A child
// that inherited its parent's build leaves that binary alone.
func removeSharedBuild() {
	if nextBuildDir != "" {
		os.RemoveAll(nextBuildDir)
	}
	if sharedBinOwned && sharedBinDir != "" {
		os.RemoveAll(sharedBinDir)
	}
}

// sameCanonicalPath compares two existing test paths by filesystem identity,
// so a kernel cwd such as /private/var/... matches the fixture spelling
// /var/... without changing production cwd reporting. A path that cannot be
// canonicalized is an explicit test failure, never a lexical fallback.
func sameCanonicalPath(t *testing.T, got, want string) bool {
	t.Helper()
	gotReal, err := filepath.EvalSymlinks(got)
	if err != nil {
		t.Fatalf("canonicalize %q: %v", got, err)
	}
	wantReal, err := filepath.EvalSymlinks(want)
	if err != nil {
		t.Fatalf("canonicalize %q: %v", want, err)
	}
	return gotReal == wantReal
}

// socketPath resolves a production short socket path using the same state
// root as the test daemon environment. The path functions take the root
// explicitly, so no process-wide environment changes are needed.
func (e *e2e) socketPath(name string) string {
	e.t.Helper()
	p, err := paths.EnsureSocketPath(filepath.Join(e.state, "loom", name))
	if err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e *e2e) channelSocket(name string) string {
	original := filepath.Join(e.state, "loom", "channels", name+".sock")
	p, err := paths.EnsureSocketPath(original)
	if err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e *e2e) setStateDir(dir string) {
	e.state = dir
	for i, value := range e.env {
		if strings.HasPrefix(value, "XDG_STATE_HOME=") {
			e.env[i] = "XDG_STATE_HOME=" + dir
		}
	}
}

func (e *e2e) loomd(args ...string) (string, error) {
	if len(args) > 0 && args[0] == "serve" {
		e.prepareGateway()
	}
	cmd := exec.Command(e.bin, args...)
	cmd.Env = e.env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (e *e2e) ptydPID() int {
	out, _ := e.loomd("status")
	if _, rest, ok := strings.Cut(out, "ptyd:"); ok {
		if _, after, ok := strings.Cut(rest, "pid "); ok {
			end := strings.IndexFunc(after, func(r rune) bool { return r < '0' || r > '9' })
			n, _ := strconv.Atoi(after[:max(end, 0)])
			return n
		}
	}
	return 0
}

func (e *e2e) servePID() int {
	b, _ := os.ReadFile(filepath.Join(e.state, "loom", "loomd.pid"))
	n, _ := strconv.Atoi(strings.Fields(string(b) + " 0")[0])
	return n
}

func (e *e2e) hcSocket() string {
	var sock string
	for _, kv := range e.env {
		if v, ok := strings.CutPrefix(kv, "ARGO_HC_SOCKET="); ok {
			sock = v
		}
	}
	return sock
}

// terminalLeaderPIDs returns the live terminal leader PIDs hosted in this e2e
// fixture's isolated herdr-core instance.
func (e *e2e) terminalLeaderPIDs() []int {
	sock := e.hcSocket()
	if sock == "" {
		return nil
	}
	owned := true
	cl, err := herdrcore.NewClient(herdrcore.ClientOptions{Socket: sock, Owned: &owned, AutoStart: false})
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res, err := cl.TerminalList(ctx, herdrcore.ListParams{All: false})
	if err != nil || res == nil {
		return nil
	}
	var pids []int
	for _, ht := range res.Terminals {
		if ht.State == "live" && ht.PID != nil && *ht.PID > 0 {
			pids = append(pids, *ht.PID)
		}
	}
	return pids
}

// hcDaemonPIDs returns the isolated herdr-core serve PID and holder PIDs for
// simulated power-cut / crash tests.
func (e *e2e) hcDaemonPIDs() (corePID int, holderPIDs []int) {
	sock := e.hcSocket()
	if sock == "" {
		return 0, nil
	}
	owned := true
	cl, err := herdrcore.NewClient(herdrcore.ClientOptions{Socket: sock, Owned: &owned, AutoStart: false})
	if err != nil {
		return 0, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	st, err := cl.ServerStatus(ctx)
	if err != nil || st == nil {
		return 0, nil
	}
	corePID = int(st.PID)
	for _, h := range st.Holders {
		if h.PID > 0 {
			holderPIDs = append(holderPIDs, int(h.PID))
		}
	}
	if len(holderPIDs) == 0 && st.Holder != nil && st.Holder.PID > 0 {
		holderPIDs = append(holderPIDs, int(st.Holder.PID))
	}
	return corePID, holderPIDs
}

// killSimulatedPowerCut terminates supervisor, serve, ptyd, the isolated test
// herdr-core serve+hold processes, and all live terminal process groups.
func (e *e2e) killSimulatedPowerCut(t *testing.T, supPID, servePID, ptydPID int, kids []int) {
	t.Helper()
	corePID, holderPIDs := e.hcDaemonPIDs()
	if supPID > 0 {
		_ = syscall.Kill(supPID, syscall.SIGKILL)
		waitGone(t, supPID)
	}
	if servePID > 0 {
		_ = syscall.Kill(servePID, syscall.SIGKILL)
	}
	if ptydPID > 0 {
		_ = syscall.Kill(ptydPID, syscall.SIGKILL)
	}
	for _, hp := range holderPIDs {
		for _, desc := range procid.Tree(hp) {
			if desc != hp {
				_ = syscall.Kill(-desc, syscall.SIGKILL)
			}
		}
		_ = syscall.Kill(hp, syscall.SIGKILL)
	}
	if corePID > 0 {
		_ = syscall.Kill(corePID, syscall.SIGKILL)
	}
	for _, k := range kids {
		_ = syscall.Kill(-k, syscall.SIGKILL)
		_ = syscall.Kill(k, syscall.SIGKILL)
	}
	for _, p := range append(append([]int{}, kids...), servePID, ptydPID, corePID) {
		if p > 0 {
			waitGone(t, p)
		}
	}
	for _, hp := range holderPIDs {
		if hp > 0 {
			waitGone(t, hp)
		}
	}
}

// waitServe waits until a serve whose pid satisfies ok answers.
func (e *e2e) waitServe(timeout time.Duration, ok func(pid int) bool) {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if pid := e.servePID(); pid > 0 && ok(pid) && e.api(http.MethodGet, "/api/health", nil, nil) == http.StatusOK {
			return
		}
		if time.Now().After(deadline) {
			log, _ := os.ReadFile(filepath.Join(e.base, "state", "loom", "loomd.log"))
			e.t.Fatalf("serve did not come back:\n%s", log)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (e *e2e) startDaemon() time.Duration {
	start := time.Now()
	if out, err := e.loomd("serve", "--daemon", "--port", strconv.Itoa(e.port())); err != nil {
		e.t.Fatalf("serve --daemon: %v %s", err, out)
	}
	return time.Since(start)
}

// The whole suite runs in parallel, and slow endpoints (agent launch runs CLI
// detection first) can queue behind the CLI probes of other tests; the bound
// is still finite, it just does not treat a loaded machine as a failure.
var client = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{Proxy: nil}}

func (e *e2e) api(method, path string, body, out any) int {
	e.t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", e.port(), path), r)
	req.Header.Set("Authorization", "Bearer "+e.token)
	resp, err := client.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode == http.StatusOK {
		if err != nil {
			e.t.Fatalf("%s %s: read response: %v", method, path, err)
		}
		if err := json.Unmarshal(b, out); err != nil {
			e.t.Fatalf("%s %s: %v %s", method, path, err, b)
		}
	}
	if resp.StatusCode != http.StatusOK {
		e.t.Logf("%s %s: %d %s", method, path, resp.StatusCode, b)
	}
	return resp.StatusCode
}

func (e *e2e) attach(id string) *websocket.Conn {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Every upgrade carries the page's own Origin, as a browser sends it.
	header := http.Header{"Origin": {fmt.Sprintf("http://127.0.0.1:%d", e.port())}, "Authorization": {"Bearer " + e.token}}
	conn, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/api/terminals/%s/io", e.port(), id), &websocket.DialOptions{HTTPClient: client, HTTPHeader: header})
	if err != nil {
		e.t.Fatal(err)
	}
	return conn
}

func screenUntil(t *testing.T, conn *websocket.Conn, want string) string {
	t.Helper()
	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	for !strings.Contains(out.String(), want) {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for %q: %v; got %q", want, err, out.String())
		}
		if kind == websocket.MessageBinary {
			out.Write(data)
		}
	}
	return out.String()
}

type term struct {
	ID       string `json:"id"`
	Alive    bool   `json:"alive"`
	ExitCode *int   `json:"exitCode"`
	Agent    *struct {
		Run    string `json:"run"`
		Leader bool   `json:"leader"`
	} `json:"agent"`
}

func TestTerminalsSurviveServeRestart(t *testing.T) {
	e := newE2E(t)
	// The fake CLI must exist before any parallel test can fork: writing an
	// executable while another fork is in flight exposes its write fd until
	// that child execs (golang/go#22315), and the later exec fails ETXTBSY.
	write := func(path, content string, mode os.FileMode) {
		os.MkdirAll(filepath.Dir(path), 0755)
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(e.base, "bin", "fakecc"), "#!/bin/sh\necho \"fake run=$LOOM_RUN_ID\"\nread line\nexit 5\n", 0755)
	t.Parallel()
	if d := e.startDaemon(); d > 10*time.Second {
		t.Fatalf("serve --daemon took %v", d)
	}
	// Already running: returns at once (allow race-instrumented subprocess startup headroom under parallel load).
	if d := e.startDaemon(); d > 5*time.Second {
		t.Fatalf("second serve --daemon took %v", d)
	}
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	info, err := os.Stat(filepath.Join(e.base, "state", "loom", "token"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("token file: %v %v", info, err)
	}
	if info, err := os.Stat(e.socketPath("ptyd-v1.sock")); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("socket: %v %v", info, err)
	}
	proj := filepath.Join(e.base, "home", "proj")
	os.MkdirAll(proj, 0755)
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("e2e", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	var tm term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": proj, "command": []string{"/bin/sh"}}, &tm); c != http.StatusOK {
		t.Fatalf("terminal: %d", c)
	}
	// Without the page's Origin the upgrade is refused.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if _, resp, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/api/terminals/%s/io", e.port(), tm.ID), &websocket.DialOptions{HTTPClient: client, HTTPHeader: http.Header{"Authorization": {"Bearer " + e.token}}}); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("upgrade without Origin: %v %v", err, resp)
	}
	cancel()
	conn := e.attach(tm.ID)
	os.MkdirAll(filepath.Join(proj, "sub"), 0755)
	conn.Write(context.Background(), websocket.MessageBinary, []byte("echo marker-$((6*7)); echo $$ > shell.pid; cd sub\n"))
	screenUntil(t, conn, "marker-42")
	conn.CloseNow()

	// The serve process dies hard; the terminal lives in ptyd, and the
	// supervisor starts serve again (api.md v1.22 #9).
	serve, ptydPID := e.servePID(), e.ptydPID()
	if serve <= 0 || ptydPID <= 0 {
		t.Fatal("no serve or ptyd pid")
	}
	syscall.Kill(serve, syscall.SIGKILL)
	for i := 0; i < 50 && syscall.Kill(serve, 0) == nil; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	// The marker output arrives before the shell writes shell.pid; wait for
	// the file rather than assuming the next command already ran.
	var b []byte
	var shellErr error
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		b, shellErr = os.ReadFile(filepath.Join(proj, "shell.pid"))
		if shellErr == nil && len(strings.TrimSpace(string(b))) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("shell.pid: %v", shellErr)
		}
	}
	shell, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if shell <= 0 || syscall.Kill(shell, 0) != nil {
		t.Fatalf("shell %d died with serve", shell)
	}
	e.waitServe(10*time.Second, func(pid int) bool { return pid != serve })
	if e.ptydPID() != ptydPID {
		t.Fatalf("ptyd restarted with serve: %d → %d", ptydPID, e.ptydPID())
	}
	type superviseEvent struct {
		Kind   string `json:"kind"`
		Signal string `json:"signal"`
	}
	type superviseView struct {
		Supervised bool `json:"supervised"`
		Status     *struct {
			Events []superviseEvent `json:"events"`
		} `json:"status"`
		Events []superviseEvent `json:"events"`
	}
	// The crash is reported either from the events file (before the
	// supervisor's first report reaches the restarted serve) or inside the
	// report; both carry the same record, and the report can win the race.
	deadline := time.Now().Add(5 * time.Second)
	for {
		var sv superviseView
		c := e.api(http.MethodGet, "/api/supervise", nil, &sv)
		events := sv.Events
		if sv.Status != nil {
			events = sv.Status.Events
		}
		if c == http.StatusOK && sv.Supervised && len(events) == 1 && events[0].Kind == "crash" && events[0].Signal == "killed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("supervise after the kill: %d %+v", c, sv)
		}
		time.Sleep(20 * time.Millisecond)
	}

	e.startDaemon() // already running again: returns at once
	var list []term
	e.api(http.MethodGet, "/api/terminals?ws="+ws.ID, nil, &list)
	if len(list) != 1 || list[0].ID != tm.ID || !list[0].Alive {
		t.Fatalf("after restart: %+v", list)
	}
	// The shell's cd survives too: cwdNow comes from ptyd.
	var one struct {
		CWD    string `json:"cwd"`
		CwdNow string `json:"cwdNow"`
	}
	if c := e.api(http.MethodGet, "/api/terminals/"+tm.ID, nil, &one); c != http.StatusOK || one.CWD != proj || !sameCanonicalPath(t, one.CwdNow, filepath.Join(proj, "sub")) {
		t.Fatalf("terminal after restart: %d %+v", c, one)
	}
	conn = e.attach(tm.ID)
	defer conn.CloseNow()
	screen := screenUntil(t, conn, "marker-42") // replayed
	if !strings.Contains(screen, "echo marker-") {
		t.Fatalf("replay lacks the command line: %q", screen)
	}
	conn.Write(context.Background(), websocket.MessageBinary, []byte("echo after-$((1+1))\n"))
	screenUntil(t, conn, "after-2")

	// A real agent launch through the _agent wrapper records its process
	// and exit for the team parser.
	write(filepath.Join(e.base, "config", "loom", "config.json"), `{"gateway":{"listen":"127.0.0.1:0"},"profiles":[{"name":"Fake","engine":"claude","command":"fakecc"}]}`, 0600)
	// The serve that is running read PATH at start; fakecc is on it.
	var agent term
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": "Fake"}, &agent); c != http.StatusOK || agent.Agent == nil {
		t.Fatalf("agent: %d %+v", c, agent)
	}
	ac := e.attach(agent.ID)
	defer ac.CloseNow()
	screenUntil(t, ac, "fake run="+agent.Agent.Run)
	runtimeFile := filepath.Join(e.base, "state", "loom", "sessions", agent.Agent.Run, "runtime.json")
	var rt model.Runtime
	if b, err := os.ReadFile(runtimeFile); err != nil || json.Unmarshal(b, &rt) != nil || rt.PID <= 0 || rt.Exited != nil {
		t.Fatalf("runtime while running: %s %v", b, err)
	}
	var launch model.Manifest
	manifestData, err := os.ReadFile(filepath.Join(filepath.Dir(runtimeFile), "manifest.json"))
	if err != nil || json.Unmarshal(manifestData, &launch) != nil || rt.LaunchID == "" || rt.LaunchID != launch.LaunchID {
		t.Fatalf("runtime did not capture its launch: %+v, manifest %s: %v", rt, manifestData, err)
	}
	e.api(http.MethodPost, "/api/terminals/"+agent.ID+"/input", map[string]any{"data": "\n"}, nil)
	screenUntil(t, ac, "Agent 已退出（代码 5）")
	// The CLI's output and exit record stay, but the same tab is now a shell.
	e.api(http.MethodPost, "/api/terminals/"+agent.ID+"/input", map[string]any{"data": "printf 'agent-shell-ok cwd=%s run=%s\\n' \"$PWD\" \"${LOOM_RUN_ID-unset}\"\n"}, nil)
	screenUntil(t, ac, "agent-shell-ok cwd="+proj+" run=unset")
	var released term
	if c := e.api(http.MethodGet, "/api/terminals/"+agent.ID, nil, &released); c != http.StatusOK || !released.Alive || released.Agent != nil {
		t.Fatalf("released terminal: %d %+v", c, released)
	}
	b, _ = os.ReadFile(runtimeFile)
	if json.Unmarshal(b, &rt) != nil || rt.Exited == nil || rt.ExitCode == nil || *rt.ExitCode != 5 || rt.LaunchID != launch.LaunchID {
		t.Fatalf("runtime after exit: %s", b)
	}
	var team struct {
		Status string `json:"status"`
	}
	time.Sleep(1100 * time.Millisecond)
	e.api(http.MethodGet, "/api/agents/"+agent.Agent.Run, nil, &team)
	if team.Status != string(model.Failed) {
		t.Fatalf("team status after exit 5: %+v", team)
	}

	// stop ends serve only.
	if out, err := e.loomd("stop"); err != nil {
		t.Fatalf("stop: %v %s", err, out)
	}
	out, _ = e.loomd("status")
	if !strings.Contains(out, "argo serve: 未运行") || !strings.Contains(out, "看护进程:    未运行") || !strings.Contains(out, "终端 2 个，其中 2 个仍在运行") {
		t.Fatalf("status: %s", out)
	}
	if syscall.Kill(shell, 0) != nil {
		t.Fatal("stop ended a terminal")
	}
}

func TestVersionJSON(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("builds the binary")
	}
	bin := filepath.Join(t.TempDir(), "argo")
	build := exec.Command(goTool(t), "build", "-tags=argo_test_bin", "-ldflags", "-X loom/internal/server.Version=1.2.3 -X loom/internal/server.Commit=abc1234 -X loom/internal/server.buildText=1264", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	out, err := exec.Command(bin, "version", "--json").Output()
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Version, Commit string
		PTYD            int `json:"ptyd"`
		Build           int
		Attachable      []int          `json:"ptydAttachable"`
		State           map[string]any `json:"state"`
	}
	if err := json.Unmarshal(out, &v); err != nil || v.Version != "1.2.3" || v.Commit != "abc1234" || v.PTYD != 1 || v.Build != 1264 || len(v.Attachable) != 1 || v.State["workspaces"] == nil {
		t.Fatalf("version --json: %s", out)
	}
	if out, _ := exec.Command(bin, "version").Output(); !strings.HasPrefix(string(out), "argo 1.2.3 ") {
		t.Fatalf("version: %s", out)
	}
}

func TestMakeInstallReplacesByRename(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("runs make")
	}
	dir, data, state := t.TempDir(), t.TempDir(), t.TempDir()
	// Two `go test ./...` processes in one worktree share bin/ (loomd, the
	// tailcat notices); the Makefile build+install must not run twice at once.
	unlock := makeInstallLock(t)
	defer unlock()
	cmd := exec.Command("make", "-C", "../..", "install", "INSTALL_DIR="+dir, "GO="+goTool(t))
	// The versioned copy goes to $XDG_DATA_HOME/loom/bin, never the real home.
	// Filter outer LOOM_*/ARGO_* runtime variables and isolate XDG_STATE_HOME so
	// `bin/argo install` cannot inherit ambient Argo terminal/agent claims.
	env := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(key, "LOOM_") ||
			(strings.HasPrefix(key, "ARGO_") && key != "ARGO_BUILD_HOME") ||
			key == "XDG_DATA_HOME" || key == "XDG_STATE_HOME" {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env, "XDG_DATA_HOME="+data, "XDG_STATE_HOME="+state)
	runOutsideInheritedTermScopeForTest(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make install: %v %s", err, out)
	}
	if target, err := os.Readlink(filepath.Join(dir, "argo")); err != nil || !strings.HasPrefix(target, filepath.Join(data, "loom", "bin")+"/") {
		t.Fatalf("link: %s %v", target, err)
	}
	info, err := os.Stat(filepath.Join(dir, "argo"))
	if err != nil || info.Mode().Perm() != 0755 {
		t.Fatalf("installed: %v %v", info, err)
	}
	out, err := exec.Command(filepath.Join(dir, "argo"), "version").CombinedOutput()
	if err != nil || !strings.HasPrefix(string(out), "argo ") {
		t.Fatalf("version: %v %s", err, out)
	}
	// Besides loomd only the relative argo-cli alias may sit in INSTALL_DIR.
	if target, err := os.Readlink(filepath.Join(dir, "argo-cli")); err != nil || target != "argo" {
		t.Fatalf("argo-cli alias: %q %v", target, err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Fatalf("leftovers: %v", entries)
	}
}

// project builds explicit shared directories through the public Project API.
func (e *e2e) project(name string, roots []string, out any) int {
	e.t.Helper()
	var created struct {
		Project   struct{ ID string }
		Workspace struct{ ID string }
	}
	if status := e.api(http.MethodPost, "/api/projects", map[string]any{"name": name, "path": roots[0]}, &created); status != http.StatusOK {
		return status
	}
	for _, root := range roots[1:] {
		if status := e.api(http.MethodPost, "/api/projects/"+created.Project.ID+"/roots", map[string]any{"path": root}, nil); status != http.StatusOK {
			return status
		}
	}
	return e.api(http.MethodPut, "/api/workspaces/"+created.Workspace.ID, map[string]any{"name": name}, out)
}

// makeInstallLock serializes `make install` across test processes sharing a
// worktree. The Makefile writes bin/loomd and bin/tailcat-licenses in place;
// concurrent builds overwrite each other (tailcat-notices.py even unlinks
// entries it just listed).
func makeInstallLockPath() string {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		root = "."
	}
	sum := sha256.Sum256([]byte(root))
	return filepath.Join(os.TempDir(), fmt.Sprintf("loom-make-install-%d-%x.lock", os.Getuid(), sum[:8]))
}

func makeInstallLock(t *testing.T) func() {
	t.Helper()
	f, err := os.OpenFile(makeInstallLockPath(), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		t.Fatal(err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}
}

// A second `go test ./...` process in the same worktree must wait for the
// Makefile build lock rather than write bin/ under the first one.
func TestMakeInstallLockBlocksAnotherProcess(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("runs a subprocess")
	}
	unlock := makeInstallLock(t)
	defer unlock()
	cmd := exec.Command(os.Args[0], "-test.run=^TestMakeInstallLockProbe$")
	cmd.Env = append(os.Environ(), "LOOM_MAKE_LOCK_PROBE=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("lock probe: %v %s", err, out)
	}
}

// TestMakeInstallLockProbe is the child half of the test above; it is skipped
// in a normal run.
func TestMakeInstallLockProbe(t *testing.T) {
	if os.Getenv("LOOM_MAKE_LOCK_PROBE") != "1" {
		t.Skip("probe")
	}
	f, err := os.OpenFile(makeInstallLockPath(), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		t.Fatal("acquired the Makefile build lock while the parent process held it")
	}
}
