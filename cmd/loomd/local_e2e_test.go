package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/procid"
)

type localStatusView struct {
	Schema int `json:"schema"`
	Serve  struct {
		Running  bool   `json:"running"`
		Verified bool   `json:"verified"`
		PID      int    `json:"pid"`
		Port     int    `json:"port"`
		Mode     string `json:"mode"`
		Version  string `json:"version"`
		Commit   string `json:"commit"`
		Build    int    `json:"build"`
		Start    string `json:"start"`
		Bound    string `json:"bound"`
		Reason   string `json:"reason"`
	} `json:"serve"`
	Supervisor struct {
		Running  bool `json:"running"`
		Verified bool `json:"verified"`
		PID      int  `json:"pid"`
	} `json:"supervisor"`
	PTYD struct {
		Running  bool `json:"running"`
		Verified bool `json:"verified"`
		PID      int  `json:"pid"`
	} `json:"ptyd"`
	Gateway string `json:"gateway"`
	Tailcat string `json:"tailcat"`
}

func freePortAvoiding(t *testing.T, avoid int) int {
	t.Helper()
	return testPort(t, avoid)
}

func readLocalStatusCLI(t *testing.T, e *e2e) localStatusView {
	t.Helper()
	out, err := e.loomd("status", "--json")
	if err != nil {
		t.Fatalf("status --json: %v %s", err, out)
	}
	var v localStatusView
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("status --json: %v %q", err, out)
	}
	if strings.Contains(out, e.token) && e.token != "" {
		t.Fatal("status --json printed the access token")
	}
	return v
}

func startLocal(t *testing.T, e *e2e) {
	t.Helper()
	e.token = strings.TrimSpace(mustLocalLoomd(t, e, "token"))
	if out, err := e.loomd("serve", "--local", "--daemon", "--port", strconv.Itoa(e.port())); err != nil {
		t.Fatalf("serve --local --daemon: %v %s", err, out)
	}
}

func mustLocalLoomd(t *testing.T, e *e2e, args ...string) string {
	t.Helper()
	out, err := e.loomd(args...)
	if err != nil {
		t.Fatalf("argo %v: %v %s", args, err, out)
	}
	return out
}

func waitLocal(t *testing.T, e *e2e, want bool) localStatusView {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		v := readLocalStatusCLI(t, e)
		if v.Serve.Running == want && (!want || v.Serve.Mode == "local") {
			return v
		}
		if time.Now().After(deadline) {
			t.Fatalf("status running=%v, want %v: %+v", v.Serve.Running, want, v)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestLocalStatusReportsRunningBuild(t *testing.T) {
	e := newE2E(t, "-ldflags", "-X loom/internal/server.buildText=3702")
	startLocal(t, e)
	v := waitLocal(t, e, true)
	if v.Serve.Build != 3702 {
		t.Fatalf("running local build = %d, want 3702", v.Serve.Build)
	}
	b, err := os.ReadFile(filepath.Join(e.state, "loom", "serve-local.json"))
	if err != nil {
		t.Fatal(err)
	}
	var persisted struct {
		Build int `json:"build"`
	}
	if err := json.Unmarshal(b, &persisted); err != nil || persisted.Build != 3702 {
		t.Fatalf("persisted local build = %d, err %v", persisted.Build, err)
	}
}

func TestLocalDaemonLifecycle(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	// Keep the configured gateway port bound for the whole test. If local
	// mode read the config and tried to open it, serve would fail with the
	// port in use. Binding the chosen port before serve starts closes the
	// check-then-bind window that a concurrent allocation could win.
	busy, gatewayPort := testListener(t, e.port())
	t.Cleanup(func() { busy.Close() })
	// Local mode must never read or open this config's gateway.
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(fmt.Sprintf(`{"gateway":{"listen":"127.0.0.1:%d"}}`, gatewayPort)), 0600); err != nil {
		t.Fatal(err)
	}
	startLocal(t, e)

	v := waitLocal(t, e, true)
	if !v.Serve.Verified || v.Serve.Port != e.port() || v.Serve.Mode != "local" || v.Serve.Start == "" || v.Serve.Version == "" {
		t.Fatalf("local status: %+v", v)
	}
	if !isServe(v.Serve.PID) {
		t.Fatalf("real owned argo serve was not recognized: pid %d argv %v", v.Serve.PID, procid.Args(v.Serve.PID))
	}
	if execPath := procid.Executable(v.Serve.PID); filepath.Base(execPath) != "argo" {
		t.Fatalf("serve kernel executable = %q", execPath)
	}
	// The gateway port stayed bound by this test since before serve started,
	// so the successful local start above is the proof that local mode never
	// tried to open it (a bind would have failed with the port in use).
	if v.Gateway != "disabled" || v.Tailcat != "disabled" {
		t.Fatalf("local mode opened remote transports: %+v", v)
	}
	if !v.Supervisor.Running || !v.Supervisor.Verified {
		t.Fatalf("supervisor status: %+v", v.Supervisor)
	}
	if v.PTYD.PID <= 0 || !v.PTYD.Verified {
		t.Fatalf("ptyd status: %+v", v.PTYD)
	}
	var health struct {
		Capabilities []string `json:"capabilities"`
	}
	if c := e.api(http.MethodGet, "/api/health", nil, &health); c != http.StatusOK {
		t.Fatalf("health: %d", c)
	}
	foundLocal := false
	for _, cap := range health.Capabilities {
		if cap == "serve.local" {
			foundLocal = true
		}
	}
	if !foundLocal {
		t.Fatalf("local capability missing: %+v", health.Capabilities)
	}

	// Authentication remains mandatory.
	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/api/health", e.port()), nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated health: %d", resp.StatusCode)
	}
	if c := e.api(http.MethodGet, "/api/health", nil, nil); c != http.StatusOK {
		t.Fatalf("authenticated health: %d", c)
	}

	proj := filepath.Join(e.base, "home", "local-project")
	if err := os.MkdirAll(proj, 0755); err != nil {
		t.Fatal(err)
	}
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("local", []string{proj}, &ws); c != http.StatusOK || ws.ID == "" {
		t.Fatalf("project: %d %+v", c, ws)
	}
	var browse struct {
		Path    string `json:"path"`
		Entries []struct {
			Name string `json:"name"`
			Dir  bool   `json:"dir"`
		} `json:"entries"`
	}
	if c := e.api(http.MethodGet, "/api/browse?path="+proj, nil, &browse); c != http.StatusOK || browse.Path == "" {
		t.Fatalf("browse: %d %+v", c, browse)
	}

	var tm term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": proj, "command": []string{"/bin/sh"}}, &tm); c != http.StatusOK || tm.ID == "" {
		t.Fatalf("terminal: %d %+v", c, tm)
	}
	conn := e.attach(tm.ID)
	conn.Write(context.Background(), websocket.MessageBinary, []byte("echo local-marker-$((6*7)); echo $$ > local-shell.pid\n"))
	screenUntil(t, conn, "local-marker-42")
	conn.CloseNow()
	readShellPID := func() int {
		// The marker output can arrive before the following command writes
		// the file; wait for the file itself.
		var b []byte
		var err error
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			b, err = os.ReadFile(filepath.Join(proj, "local-shell.pid"))
			if err == nil && len(strings.TrimSpace(string(b))) > 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("read shell pid: %v", err)
			}
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || n <= 0 {
			t.Fatalf("shell pid %q: %v", b, err)
		}
		return n
	}
	wantPID := readShellPID()
	if err := syscall.Kill(wantPID, 0); err != nil {
		t.Fatalf("terminal process %d: %v", wantPID, err)
	}
	// Closing the viewer must not end the PTY; reattaching replays it.
	conn = e.attach(tm.ID)
	screenUntil(t, conn, "local-marker-42")
	conn.CloseNow()
	if readShellPID() != wantPID {
		t.Fatalf("terminal pid changed after detach: %d → %d", wantPID, readShellPID())
	}

	// Serve crashing must not take ptyd/terminal with it, and the supervisor
	// must restart serve in local mode.
	servePID, ptydPID := e.servePID(), e.ptydPID()
	if servePID <= 0 || ptydPID <= 0 {
		t.Fatalf("pids: serve %d ptyd %d", servePID, ptydPID)
	}
	if err := syscall.Kill(servePID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	e.waitServe(10*time.Second, func(pid int) bool { return pid != servePID })
	waitLocal(t, e, true)
	if e.ptydPID() != ptydPID {
		t.Fatalf("ptyd restarted with serve: %d → %d", ptydPID, e.ptydPID())
	}
	if readShellPID() != wantPID {
		t.Fatalf("terminal pid changed after serve restart: %d → %d", wantPID, readShellPID())
	}
	var alive term
	if c := e.api(http.MethodGet, "/api/terminals/"+tm.ID, nil, &alive); c != http.StatusOK || alive.ID != tm.ID || !alive.Alive {
		t.Fatalf("terminal after serve restart: %d %+v", c, alive)
	}
	conn = e.attach(tm.ID)
	screenUntil(t, conn, "local-marker-42")
	conn.CloseNow()

	// An explicit stop stops serve/supervisor but keeps ptyd and the terminal.
	mustLocalLoomd(t, e, "stop")
	waitLocal(t, e, false)
	if e.ptydPID() != ptydPID {
		t.Fatalf("stop killed ptyd: %d → %d", ptydPID, e.ptydPID())
	}
	if err := syscall.Kill(wantPID, 0); err != nil {
		t.Fatalf("stop killed terminal %d: %v", wantPID, err)
	}
	// Starting again reuses the same PTY id/pid and remains local.
	startLocal(t, e)
	waitLocal(t, e, true)
	if readShellPID() != wantPID {
		t.Fatalf("terminal pid changed after stop/start: %d → %d", wantPID, readShellPID())
	}
	if c := e.api(http.MethodGet, "/api/terminals/"+tm.ID, nil, &alive); c != http.StatusOK || alive.ID != tm.ID || !alive.Alive {
		t.Fatalf("terminal after stop/start: %d %+v", c, alive)
	}
}

func TestLocalRefusesUnknownPortAndMode(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	e.token = strings.TrimSpace(mustLocalLoomd(t, e, "token"))
	// A listener we own, not Argo: start must fail without probing/killing it.
	// The test binds it in the same step that picks the port; re-binding the
	// port newE2E probed left a window in which any other process on the host
	// could take it (int33: "bind: address already in use").
	ln, port := testListener(t, 0)
	e.daemonPort = port
	defer ln.Close()
	if out, err := e.loomd("serve", "--local", "--daemon", "--port", strconv.Itoa(e.port())); err == nil {
		t.Fatalf("started over an unknown listener: %s", out)
	} else if !strings.Contains(out, "未知进程") && !strings.Contains(out, "占用") {
		t.Fatalf("unknown-listener error was not explicit: %s", out)
	}
	conn, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
	if err != nil {
		t.Fatalf("unknown listener was disturbed: %v", err)
	}
	conn.Close()
	ln.Close()

	// A status record that names another mode/start must fail closed and must
	// not signal this test process.
	statusPath := filepath.Join(e.base, "state", "loom", "serve-local.json")
	fake := fmt.Sprintf(`{"schema":1,"pid":%d,"start":"not-this-process","port":%d,"bound":"127.0.0.1:%d","mode":"local"}`, os.Getpid(), e.port(), e.port())
	if err := os.WriteFile(statusPath, []byte(fake), 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(statusPath) })
	if out, err := e.loomd("serve", "--local", "--daemon", "--port", strconv.Itoa(e.port())); err == nil {
		t.Fatalf("reused a fake status: %s", out)
	} else if !strings.Contains(out, "身份") && !strings.Contains(out, "拒绝") {
		t.Fatalf("fake-status error was not explicit: %s", out)
	}
	if err := syscall.Kill(os.Getpid(), 0); err != nil {
		t.Fatalf("test process was signalled: %v", err)
	}
}

func TestLocalStatusWithoutServe(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	e.token = strings.TrimSpace(mustLocalLoomd(t, e, "token"))
	v := readLocalStatusCLI(t, e)
	if v.Serve.Running || v.Serve.Verified || v.Gateway != "unknown" {
		t.Fatalf("status without serve: %+v", v)
	}
}

func TestLocalDaemonLongStateRoot(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	long := filepath.Join(e.base, "home", strings.Repeat("long-state-segment-", 10))
	if err := os.MkdirAll(long, 0700); err != nil {
		t.Fatal(err)
	}
	e.setStateDir(long)
	startLocal(t, e)
	waitLocal(t, e, true)
	// Control socket, ptyd socket and auth all use the same long state root.
	if out := mustLocalLoomd(t, e, "channel", "list"); !strings.Contains(out, "没有打开的通道") {
		t.Fatalf("control call over long state root: %s", out)
	}
	proj := filepath.Join(long, "project")
	if err := os.MkdirAll(proj, 0755); err != nil {
		t.Fatal(err)
	}
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("long", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("project: %d", c)
	}
	var tm term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": proj, "command": []string{"/bin/sh"}}, &tm); c != http.StatusOK {
		t.Fatalf("terminal: %d", c)
	}
	conn := e.attach(tm.ID)
	conn.Write(context.Background(), websocket.MessageBinary, []byte("echo long-$((7*6)); echo $$ > long-shell.pid\n"))
	screenUntil(t, conn, "long-42")
	conn.CloseNow()
	readPID := func() int {
		// "long-42" arrives before the following command writes the file;
		// wait for the file instead of assuming both ran back to back.
		var b []byte
		var err error
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			b, err = os.ReadFile(filepath.Join(proj, "long-shell.pid"))
			if err == nil && len(strings.TrimSpace(string(b))) > 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("long-shell.pid: %v", err)
			}
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || n <= 0 {
			t.Fatalf("shell pid %q %v", b, err)
		}
		return n
	}
	pid := readPID()
	conn = e.attach(tm.ID)
	screenUntil(t, conn, "long-42")
	conn.CloseNow()
	mustLocalLoomd(t, e, "stop")
	waitLocal(t, e, false)
	if e.ptydPID() <= 0 {
		t.Fatal("stop removed ptyd")
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("terminal %d died on stop: %v", pid, err)
	}
	startLocal(t, e)
	waitLocal(t, e, true)
	if readPID() != pid {
		t.Fatalf("terminal pid changed: %d → %d", pid, readPID())
	}
}
