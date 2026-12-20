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
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/control"
	"loom/internal/install"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/statefile/statefiletest"
	"loom/internal/supervise"
)

// These are two real supervised daemons under the same uid, running the
// same binary. A valid request for one must not update the other even if
// the client reaches its control socket.
func TestE2EUpdateWrongInstance(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
		t.Setenv(key, "")
	}
	a, b := newE2E(t), newE2E(t)
	startLocal(t, a)
	startLocal(t, b)
	pidA, pidB := a.servePID(), b.servePID()
	t.Setenv("HOME", filepath.Join(a.base, "home"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(a.base, "home/.local/share"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(a.base, "config"))
	t.Setenv("XDG_STATE_HOME", a.state)
	i, err := inspectUpdateInstance()
	if err != nil || i.PID != pidA || pidA == pidB {
		t.Fatalf("instances: %+v, %v", i, err)
	}
	target := updateBuild("1.0.90", 90, "next")
	binary := updateFile(t, target)
	sha, err := install.FileSHA(binary)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", b.state)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	r := updateRequest{Instance: i, Binary: binary, SHA256: sha, Target: versionOf(target)}
	err = control.CallStream(ctx, updateMethod, r, nil, func(control.Chunk) error {
		return errors.New("foreign instance offered to switch links")
	})
	if err == nil || !strings.Contains(err.Error(), "实例不符") || a.servePID() != pidA || b.servePID() != pidB {
		t.Fatalf("wrong instance: %v", err)
	}
	for _, e := range []*e2e{a, b} {
		if _, err := os.Lstat(filepath.Join(e.base, "home/.local/bin/argo")); !os.IsNotExist(err) {
			t.Fatalf("changed another instance's link: %v", err)
		}
	}
}

func TestUpdateFromCustomInstallWhenStopped(t *testing.T) {
	t.Run("direct", func(t *testing.T) { testStoppedPrivateUpdate(t, false) })
	t.Run("legacy alias", func(t *testing.T) { testStoppedPrivateUpdate(t, true) })
}

// A pre-update CLI cannot check its own upgrade. Run the downloaded
// executable as both the caller and the candidate, outside the store.
func TestUpdateFromExternalBinaryWhenStopped(t *testing.T) {
	e := newE2E(t)
	home := filepath.Join(e.base, "home")
	link := filepath.Join(home, "service's bin", "argo")
	mustLocalLoomd(t, e, "install", "--link", link)
	original := resolves(t, link)
	e.bin = nextLoomd(t)
	refuse := func(code int, want string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), e.bin, append([]string{"update", "--json"}, args...)...)
		cmd.Env = e.env
		out, err := cmd.Output()
		var refusal control.Response
		var exit *exec.ExitError
		if len(out) != 0 || !errors.As(err, &exit) || exit.ExitCode() != code ||
			json.Unmarshal(exit.Stderr, &refusal) != nil || refusal.Code != code || !strings.Contains(refusal.Error, want) {
			t.Fatalf("update %q: stdout=%q response=%+v err=%v, want exit %d and %q", args, out, refusal, err, code, want)
		}
	}
	args := []string{"--check", "--binary", e.bin}
	refuse(control.CodeFailed, "--link", args...)
	args = append(args, "--link", link)
	out, err := e.loomd(append([]string{"update", "--json"}, args...)...)
	var r updateResult
	if err != nil || json.Unmarshal([]byte(out), &r) != nil || r.Status != "available" || !r.Available ||
		r.Link != link || r.Current.Build != 0 || r.Target.Build != 90 || r.Restarted {
		t.Fatalf("explicit preflight: %s, %v", out, err)
	}
	refuse(control.CodeUsage, "-force", "--force")
	refuse(control.CodeFailed, "missing-argo", "--binary", filepath.Dir(link)+"/../missing-argo", "--link", link)
	// A self-comparison used to return current before checking the state.
	newer := statefiletest.WithVersion(t, statefiletest.A2(t, "config/workspaces.json"), 9)
	statefiletest.Write(t, filepath.Join(e.base, "config/loom/workspaces.json"), newer)
	refuse(control.CodeFailed, "读不了", args...)
	if !sameFile(link, original) || exists(filepath.Join(home, ".local/bin/argo")) || e.servePID() != 0 {
		t.Fatal("preflight changed the stopped installation")
	}
}

func testStoppedPrivateUpdate(t *testing.T, legacy bool) {
	e := newE2E(t)
	home := filepath.Join(e.base, "home")
	private := filepath.Join(home, "private/bin/argo")
	user := filepath.Join(home, ".local/bin/argo")
	statefiletest.Write(t, user, []byte("unrelated"))
	mustLocalLoomd(t, e, "install", "--link", private)
	original := resolves(t, private)
	if err := os.Mkdir(filepath.Join(home, "private/bin/child"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("private/bin/child", filepath.Join(home, "step")); err != nil {
		t.Fatal(err)
	}
	invoked := private
	old := filepath.Join(filepath.Dir(private), "loomd")
	if legacy {
		if err := os.Rename(private, old); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../../step/../loomd", private); err != nil {
			t.Fatal(err)
		}
	} else {
		// Both links name the same image. Only argv[0] identifies the install.
		if err := os.Symlink(original, filepath.Join(home, "argo")); err != nil {
			t.Fatal(err)
		}
		invoked = home + "/step/../argo"
	}
	next := updateFile(t, updateBuild("1.0.90", 90, "new"))
	for _, status := range []string{"available", "installed"} {
		args := []string{"update", "--json", "--binary", next}
		if status == "available" {
			args = append(args, "--check")
		}
		cmd := exec.CommandContext(t.Context(), invoked, args...)
		cmd.Env = e.env
		if !legacy && status == "available" {
			// A shell can pass a bare argv[0] after searching this directory.
			cmd.Args[0] = "argo"
			cmd.Env = append(cmd.Env, "PATH="+home+"/step/..")
		}
		out, err := cmd.Output()
		var r updateResult
		if err != nil || json.Unmarshal(out, &r) != nil || r.Status != status || r.Link != private || r.Restarted {
			t.Fatalf("custom CLI %q: %s, %v", args, out, err)
		}
		if (status == "available") != sameFile(original, private) || string(statefiletest.Read(t, user)) != "unrelated" ||
			legacy && !sameFile(old, original) {
			t.Fatalf("unexpected link after %s: %s", status, resolves(t, private))
		}
	}
	if e.servePID() != 0 {
		t.Fatal("stopped update started serve")
	}
}

// Drive the top-level CLI against a real private Linux daemon. No pairing,
// external download, real user directory or auxiliary restart endpoint.
func TestE2EUpdateKeepsTerminalAndPrivateLink(t *testing.T) {
	e := newE2E(t)
	next := nextLoomd(t)
	home := filepath.Join(e.base, "home")
	private := filepath.Join(home, "private/bin/argo")
	user := filepath.Join(home, ".local/bin/argo")
	statefiletest.Write(t, user, []byte("unrelated"))
	if err := os.MkdirAll(filepath.Dir(private), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(e.bin, private); err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(mustLocalLoomd(t, e, "token"))
	mustLocalLoomd(t, e, "serve", "--daemon", "--port", strconv.Itoa(e.port()), "--link", private)
	sdir := filepath.Join(e.state, "loom", "supervise")
	parent, err := supervise.RunningPID(sdir)
	if err != nil || parent == 0 {
		t.Fatalf("supervisor: pid=%d, %v", parent, err)
	}
	original := e.servePID()
	var ws struct{ ID string }
	project := filepath.Join(home, "project")
	if err := os.MkdirAll(project, 0700); err != nil {
		t.Fatal(err)
	}
	if c := e.project("update", []string{project}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	var tm term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": project, "command": []string{"/bin/sh"}}, &tm); c != http.StatusOK {
		t.Fatalf("terminal: %d", c)
	}
	ptyPID := e.ptydPID()
	if ptyPID <= 0 || parent <= 0 || original <= 0 {
		t.Fatalf("initial pids: %d, %d, %d", ptyPID, parent, original)
	}
	conn := e.attach(tm.ID)
	if err := conn.Write(t.Context(), websocket.MessageBinary, []byte("kept=42; echo before-$((kept+1))\n")); err != nil {
		t.Fatal(err)
	}
	screenUntil(t, conn, "before-43")
	conn.CloseNow()
	waitUntil(t, 10*time.Second, "the live terminal in the ptyd manifest", func() bool {
		path := filepath.Join(e.state, "loom", "ptyd-v"+strconv.Itoa(ptyd.Version)+"-terminals.json")
		b, err := os.ReadFile(path)
		return err == nil && strings.Contains(string(b), tm.ID)
	})

	run := func(args ...string) (updateResult, error) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), e.bin, append([]string{"update", "--json", "--binary"}, args...)...)
		cmd.Env = e.env
		out, err := cmd.Output()
		var r updateResult
		if err != nil {
			return r, err
		}
		if err := json.Unmarshal(out, &r); err != nil {
			t.Fatalf("update output: %s, %v", out, err)
		}
		return r, nil
	}
	if r, err := run(next, "--check"); err != nil || !r.Available || r.Restarted || r.Link != private || e.servePID() != original || !sameFile(private, e.bin) {
		t.Fatalf("check: %+v, %v", r, err)
	}
	refuse := func(want string, args ...string) {
		t.Helper()
		_, err := run(args...)
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 || !json.Valid(exit.Stderr) || !strings.Contains(string(exit.Stderr), want) {
			t.Fatalf("failed update: %v, want %s", err, want)
		}
	}
	incompatible := updateBuild("1.0.90", 90, "incompatible")
	incompatible.PTYD++
	incompatible.PTYDAttachable = nil
	strands := updateFile(t, incompatible)
	refuse("接不回", strands, "--check")
	refuse("接不回", strands)
	// Refuse even after the CLI acknowledged the proposed path when the
	// supervisor cannot be told which binary to start.
	marker := supervise.UpgradeFile(sdir)
	if err := os.Mkdir(marker, 0700); err != nil {
		t.Fatal(err)
	}
	refuse("记录升级失败", next)
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if e.servePID() != original || !sameFile(private, e.bin) || e.ptydPID() != ptyPID {
		t.Fatal("refusal changed the link, serve or ptyd")
	}
	kept := 42
	assertRunning := func(exe string) {
		t.Helper()
		pid, err := supervise.RunningPID(sdir)
		if !sameFile(exe, procid.ImagePath(e.servePID())) || !sameFile(private, exe) || string(statefiletest.Read(t, user)) != "unrelated" ||
			err != nil || pid != parent || e.ptydPID() != ptyPID {
			t.Fatalf("wrong instance or link after upgrade: %s", statefiletest.Read(t, filepath.Join(e.state, "loom/loomd.log")))
		}
		conn := e.attach(tm.ID)
		defer conn.CloseNow()
		if err := conn.Write(t.Context(), websocket.MessageBinary, []byte("echo survived-$((kept+=1))\n")); err != nil {
			t.Fatal(err)
		}
		kept++
		screenUntil(t, conn, "survived-"+strconv.Itoa(kept))
	}
	result, err := run(next)
	if err != nil || result.Status != "restarted" || !result.Restarted || result.Target.Build != 90 || e.servePID() == original {
		t.Fatalf("update: %+v, %v; %s", result, err, statefiletest.Read(t, filepath.Join(e.state, "loom/loomd.log")))
	}
	assertRunning(result.Path)
	goodPID := e.servePID()
	if r, err := run(next); err != nil || r.Restarted || r.Status != "current" || e.servePID() != goodPID {
		t.Fatalf("idempotence: %+v %v", r, err)
	}
	bad := updateFile(t, updateBuild("1.0.91", 91, "bad"))
	for attempt, want := range []string{"已回滚", "rollbacks clear"} {
		before := e.servePID()
		refuse(want, bad)
		if attempt == 0 {
			e.waitServe(30*time.Second, func(pid int) bool { return pid != goodPID })
		} else if after := e.servePID(); after != before {
			t.Fatalf("retry of failed binary restarted serve: %d -> %d", before, after)
		}
		assertRunning(result.Path)
	}
}

// Drive the HTTP one-click remote server update endpoints against a real
// supervised Linux daemon with a private install link and a hermetic local
// release server compiled into both initial and v1.0.90 binaries via -ldflags.
func TestE2EHTTPUpdateKeepsTerminalAndPrivateLink(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the binary")
	}

	const (
		nextCommit = "0123456789abcdef0123456789abcdef01234567"
		badCommit  = "fedcba9876543210fedcba9876543210fedcba98"
	)

	var (
		relMu       sync.Mutex
		curManifest []byte
		assets      = map[string][]byte{}
	)
	releaseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relMu.Lock()
		defer relMu.Unlock()
		if r.URL.Path == "/latest/download/argo-linux.json" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(curManifest)
			return
		}
		if data, ok := assets[r.URL.Path]; ok {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return
		}
		http.NotFound(w, r)
	}))
	defer releaseSrv.Close()

	e := newE2E(t, "-ldflags", "-X loom/internal/corerelease.releasesURL="+releaseSrv.URL)

	nextBin := filepath.Join(t.TempDir(), "argo-v1.0.90")
	build := exec.Command(goTool(t), "build", "-tags=argo_test_bin", "-ldflags",
		"-X loom/internal/server.Version=1.0.90 -X loom/internal/server.Commit="+nextCommit[:12]+
			" -X loom/internal/server.buildText=90 -X loom/internal/corerelease.releasesURL="+releaseSrv.URL,
		"-o", nextBin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build v1.0.90: %v %s", err, out)
	}
	nextBytes, err := os.ReadFile(nextBin)
	if err != nil {
		t.Fatal(err)
	}
	nextSHA := fmt.Sprintf("%x", sha256.Sum256(nextBytes))

	badBytes := updateScript(t, updateBuild("1.0.91", 91, badCommit[:12]))
	badSHA := fmt.Sprintf("%x", sha256.Sum256(badBytes))

	setRelease := func(version string, buildNum int, commit, sha string, payload []byte) {
		relMu.Lock()
		defer relMu.Unlock()
		assets["/download/v"+strings.TrimPrefix(version, "v")+"/argo-linux-"+runtime.GOARCH] = payload
		curManifest = []byte(fmt.Sprintf(`{"version":"v%s","build":%d,"commit":"%s","sha256":{"%s":"%s"}}`,
			strings.TrimPrefix(version, "v"), buildNum, commit, runtime.GOARCH, sha))
	}
	setRelease("1.0.90", 90, nextCommit, nextSHA, nextBytes)

	home := filepath.Join(e.base, "home")
	private := filepath.Join(home, "private/bin/argo")
	user := filepath.Join(home, ".local/bin/argo")
	statefiletest.Write(t, user, []byte("unrelated"))
	if err := os.MkdirAll(filepath.Dir(private), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(e.bin, private); err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(mustLocalLoomd(t, e, "token"))
	mustLocalLoomd(t, e, "serve", "--daemon", "--port", strconv.Itoa(e.port()), "--link", private)

	// Force direct loopback access regardless of host proxy env vars.
	if c := e.api(http.MethodPut, "/api/network/proxy", map[string]any{"mode": "off"}, nil); c != http.StatusOK {
		t.Fatalf("disable proxy: %d", c)
	}

	sdir := filepath.Join(e.state, "loom", "supervise")
	parent, err := supervise.RunningPID(sdir)
	if err != nil || parent == 0 {
		t.Fatalf("supervisor: pid=%d, %v", parent, err)
	}
	original := e.servePID()

	// 1. Verify dynamic capability "runtime.argo-update".
	var health struct {
		Version      string   `json:"version"`
		Build        int      `json:"build"`
		Capabilities []string `json:"capabilities"`
	}
	if c := e.api(http.MethodGet, "/api/health", nil, &health); c != http.StatusOK || !slices.Contains(health.Capabilities, "runtime.argo-update") {
		t.Fatalf("GET /api/health: status=%d %+v, want capability runtime.argo-update", c, health)
	}

	// 2. Create a live workspace terminal with shell state kept=42.
	var ws struct{ ID string }
	project := filepath.Join(home, "project")
	if err := os.MkdirAll(project, 0700); err != nil {
		t.Fatal(err)
	}
	if c := e.project("http-update", []string{project}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	var tm term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": project, "command": []string{"/bin/sh"}}, &tm); c != http.StatusOK {
		t.Fatalf("terminal: %d", c)
	}
	ptyPID := e.ptydPID()
	if ptyPID <= 0 || parent <= 0 || original <= 0 {
		t.Fatalf("initial pids: ptyd=%d supervisor=%d serve=%d", ptyPID, parent, original)
	}
	conn := e.attach(tm.ID)
	if err := conn.Write(t.Context(), websocket.MessageBinary, []byte("kept=42; echo before-$((kept+1))\n")); err != nil {
		t.Fatal(err)
	}
	screenUntil(t, conn, "before-43")
	conn.CloseNow()
	waitUntil(t, 10*time.Second, "the live terminal in the ptyd manifest", func() bool {
		path := filepath.Join(e.state, "loom", "ptyd-v"+strconv.Itoa(ptyd.Version)+"-terminals.json")
		b, err := os.ReadFile(path)
		return err == nil && strings.Contains(string(b), tm.ID)
	})

	rawReq := func(method, path string, body []byte, authed bool) (int, []byte) {
		t.Helper()
		var r io.Reader
		if body != nil {
			r = bytes.NewReader(body)
		}
		req, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", e.port(), path), r)
		if err != nil {
			t.Fatal(err)
		}
		if authed {
			req.Header.Set("Authorization", "Bearer "+e.token)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("%s %s read: %v", method, path, err)
		}
		return resp.StatusCode, b
	}

	// 3. Verify 401 unauth, 400 unknown field, and argo-cli refusal.
	if code, _ := rawReq(http.MethodGet, "/api/runtime/argo", nil, false); code != http.StatusUnauthorized {
		t.Fatalf("unauth GET /api/runtime/argo = %d, want 401", code)
	}
	if code, _ := rawReq(http.MethodPost, "/api/runtime/argo/update", []byte("{}"), false); code != http.StatusUnauthorized {
		t.Fatalf("unauth POST /api/runtime/argo/update = %d, want 401", code)
	}
	if code, body := rawReq(http.MethodPost, "/api/runtime/argo/update", []byte(`{"binary":"/tmp/evil"}`), true); code != http.StatusBadRequest {
		t.Fatalf("unknown-field POST = %d %s, want 400", code, body)
	}
	for _, cliArgs := range [][]string{
		{"cli", "api", "GET", "/api/runtime/argo"},
		{"cli", "api", "POST", "/api/runtime/argo/update", "--data", "{}"},
	} {
		out, err := e.loomd(cliArgs...)
		if err == nil || !strings.Contains(out, "不在 argo-cli 的 JSON 接口列表") {
			t.Fatalf("argo %q = %q (err=%v), want refusal outside argo-cli JSON routes", cliArgs, out, err)
		}
	}

	// 4. GET /api/runtime/argo?check=1 reports v1.0.90 available without changing state.
	var status runtimeArgoStatus
	if c := e.api(http.MethodGet, "/api/runtime/argo?check=1", nil, &status); c != http.StatusOK {
		t.Fatalf("GET /api/runtime/argo?check=1 = %d", c)
	}
	if !status.Supported || !status.Supervised || !status.CanUpdate || status.Updating ||
		!status.Checked || status.Status != "available" || !status.Available ||
		status.Link != private || status.Latest == nil || status.Latest.Build != 90 ||
		status.LatestSHA256 != nextSHA || status.BlockedByRollback || len(status.RolledBack) != 0 || status.CheckError != "" {
		t.Fatalf("unexpected GET ?check=1 status: %+v", status)
	}
	if e.servePID() != original || !sameFile(private, e.bin) {
		t.Fatal("GET ?check=1 altered serve or private link")
	}

	// 5. POST /api/runtime/argo/update returns 200 BEFORE shutdown, then supervisor hands over to v1.0.90.
	var upd runtimeArgoUpdateResponse
	if c := e.api(http.MethodPost, "/api/runtime/argo/update", map[string]any{}, &upd); c != http.StatusOK {
		t.Fatalf("POST /api/runtime/argo/update = %d", c)
	}
	if upd.Status != "restarted" || !upd.Restarted || upd.Target.Build != 90 ||
		upd.SHA256 != nextSHA || upd.Link != private || upd.Path == "" {
		t.Fatalf("unexpected POST update response: %+v", upd)
	}
	e.waitServe(30*time.Second, func(pid int) bool { return pid != original })

	kept := 42
	assertRunning := func(exe string) {
		t.Helper()
		supPID, err := supervise.RunningPID(sdir)
		if !sameFile(exe, procid.ImagePath(e.servePID())) || !sameFile(private, exe) ||
			string(statefiletest.Read(t, user)) != "unrelated" ||
			err != nil || supPID != parent || e.ptydPID() != ptyPID {
			t.Fatalf("wrong instance or link after upgrade: exe=%s serveImg=%s link=%s sup=%d(want %d) ptyd=%d(want %d)\n%s",
				exe, procid.ImagePath(e.servePID()), resolves(t, private), supPID, parent, e.ptydPID(), ptyPID,
				statefiletest.Read(t, filepath.Join(e.state, "loom/loomd.log")))
		}
		conn := e.attach(tm.ID)
		defer conn.CloseNow()
		if err := conn.Write(t.Context(), websocket.MessageBinary, []byte("echo survived-$((kept+=1))\n")); err != nil {
			t.Fatal(err)
		}
		kept++
		screenUntil(t, conn, "survived-"+strconv.Itoa(kept))
	}

	assertRunning(upd.Path)
	goodPID := e.servePID()

	// Verify health now reports v1.0.90 build 90.
	health = struct {
		Version      string   `json:"version"`
		Build        int      `json:"build"`
		Capabilities []string `json:"capabilities"`
	}{}
	if c := e.api(http.MethodGet, "/api/health", nil, &health); c != http.StatusOK || health.Build != 90 || health.Version != "1.0.90" {
		t.Fatalf("health after upgrade: status=%d %+v", c, health)
	}

	// 6. Repeat POST /api/runtime/argo/update returns "current" without restarting.
	var repeat runtimeArgoUpdateResponse
	if c := e.api(http.MethodPost, "/api/runtime/argo/update", map[string]any{}, &repeat); c != http.StatusOK {
		t.Fatalf("repeat POST = %d", c)
	}
	if repeat.Status != "current" || repeat.Restarted || repeat.Current.Build != 90 || repeat.Target.Build != 90 || e.servePID() != goodPID {
		t.Fatalf("repeat POST = %+v (pid=%d, want %d)", repeat, e.servePID(), goodPID)
	}

	// 7. Publish crashing v1.0.91 -> POST returns 200, supervisor rolls back to v1.0.90,
	// and rolledback.json surfaces on GET (?check=1 -> blockedByRollback) and POST (-> 409).
	setRelease("1.0.91", 91, badCommit, badSHA, badBytes)
	var badUpd runtimeArgoUpdateResponse
	if c := e.api(http.MethodPost, "/api/runtime/argo/update", map[string]any{}, &badUpd); c != http.StatusOK {
		t.Fatalf("v1.0.91 POST = %d", c)
	}
	if badUpd.Status != "restarted" || !badUpd.Restarted || badUpd.Target.Build != 91 || badUpd.SHA256 != badSHA {
		t.Fatalf("unexpected v1.0.91 POST response: %+v", badUpd)
	}
	e.waitServe(30*time.Second, func(pid int) bool { return pid != goodPID })
	assertRunning(upd.Path)
	rolledBackPID := e.servePID()

	var afterRB runtimeArgoStatus
	if c := e.api(http.MethodGet, "/api/runtime/argo?check=1", nil, &afterRB); c != http.StatusOK {
		t.Fatalf("GET ?check=1 after rollback = %d", c)
	}
	if !afterRB.BlockedByRollback || afterRB.RollbackReason == "" || afterRB.Status != "rolled_back" ||
		afterRB.Available || afterRB.CanUpdate || len(afterRB.RolledBack) == 0 {
		t.Fatalf("unexpected GET ?check=1 after rollback: %+v", afterRB)
	}
	foundBad := false
	for _, rb := range afterRB.RolledBack {
		if strings.EqualFold(rb.SHA256, badSHA) {
			foundBad = true
			break
		}
	}
	if !foundBad {
		t.Fatalf("rolledBack did not include %s: %+v", badSHA, afterRB.RolledBack)
	}

	code, body := rawReq(http.MethodPost, "/api/runtime/argo/update", []byte("{}"), true)
	if code != http.StatusConflict || !strings.Contains(string(body), "已回滚") {
		t.Fatalf("POST blocked release = %d %s, want 409 已回滚", code, body)
	}
	if e.servePID() != rolledBackPID {
		t.Fatalf("refused POST restarted serve: %d -> %d", rolledBackPID, e.servePID())
	}
}
