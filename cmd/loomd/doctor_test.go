package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/fsnotify/fsnotify"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/control"
	"loom/internal/gateway"
	"loom/internal/ptyd/ptydtest"
	"loom/internal/statefile"
	"loom/internal/supervise"
	"loom/internal/testisolate"
)

func fakeDoctorCLI(t *testing.T, dir, name, version, help string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
	script := "#!/bin/sh\ncase \"$*\" in\n--version) printf '%s\\n' " + quote(version) + ";;\n--help) printf '%s\\n' " + quote(help) + ";;\n*) exit 99;;\nesac\n"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDoctorCLIVersionAndFeatures(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := setupTestHome(t)
	bin := filepath.Join(dir, "bin")
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("LOOM_CLI_PATH", bin)
	fakeDoctorCLI(t, bin, "claude", "2.1.289 (Claude Code)", "--plugin-dir <dirs>\n--session-id <id>\n--append-system-prompt <text>\n--resume [id]\n--fork-session\nCommands:\n  agents [options]\n  attach <id>\n")
	fakeDoctorCLI(t, bin, "codex", "codex-cli 0.130.0", "Options:\n  -c, --config <key=value>\nCommands:\n  resume\n  exec\nThe word fork in a sentence is not a command.\n")
	claude := doctorCLI(context.Background(), "claude")
	if len(claude) != 4 || claude[0].Status != "ok" || claude[1].Status != "ok" || claude[2].Status != "ok" || claude[3].Status != "ok" || !strings.Contains(claude[0].Detail, "2.1.289") {
		t.Fatalf("claude: %+v", claude)
	}
	codex := doctorCLI(context.Background(), "codex")
	if len(codex) != 3 || codex[0].Status != "ok" || codex[1].Status != "warn" || !strings.Contains(codex[1].Detail, "未发现 fork") || codex[2].Status != "warn" {
		t.Fatalf("codex: %+v", codex)
	}
	t.Setenv("LOOM_CLI_PATH", filepath.Join(dir, "missing"))
	if got := doctorCLI(context.Background(), "claude"); got[0].Status != "warn" || got[0].Detail != "未安装" {
		t.Fatalf("missing: %+v", got)
	}
}

func TestDoctorCLIProbeTimeoutAndOutputBound(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := setupTestHome(t)
	path := filepath.Join(dir, "slow")
	os.WriteFile(path, []byte("#!/bin/sh\nexec /bin/sleep 30\n"), 0700)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := doctorCLIOutput(ctx, path, "--version"); err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("timeout: %v, %v", err, time.Since(start))
	}
	var out doctorOutput
	data := bytes.Repeat([]byte("x"), 1<<20)
	if n, err := out.Write(data); n != len(data) || err != nil || out.Len() != 64<<10 {
		t.Fatalf("output limit: %d %v %d", n, err, out.Len())
	}
}

func TestDoctorInotifyUsageAndUnknown(t *testing.T) {
	t.Parallel()
	proc := t.TempDir()
	limits := filepath.Join(proc, "sys", "fs", "inotify")
	os.MkdirAll(limits, 0700)
	os.WriteFile(filepath.Join(limits, "max_user_watches"), []byte("10\n"), 0600)
	os.WriteFile(filepath.Join(limits, "max_user_instances"), []byte("3\n"), 0600)
	pid := filepath.Join(proc, "123")
	os.MkdirAll(filepath.Join(pid, "fd"), 0700)
	os.MkdirAll(filepath.Join(pid, "fdinfo"), 0700)
	os.Symlink("anon_inode:inotify", filepath.Join(pid, "fd", "7"))
	os.WriteFile(filepath.Join(pid, "fdinfo", "7"), []byte("pos:\t0\ninotify wd:1 ino:123\ninotify wd:2 ino:456\n"), 0600)
	check := doctorInotify(proc, os.Getuid())
	if check.Status != "ok" || !strings.Contains(check.Detail, "watches 8，instances 2") {
		t.Fatalf("usage: %+v", check)
	}
	os.WriteFile(filepath.Join(limits, "max_user_watches"), []byte("2"), 0600)
	if check := doctorInotify(proc, os.Getuid()); check.Status != "warn" || !strings.Contains(check.Detail, "watches 0") {
		t.Fatalf("exhausted: %+v", check)
	}
	// A visible process whose fd directory cannot be read must make the
	// free-capacity result unknown. ENOTDIR also works when tests run as root.
	os.Remove(filepath.Join(pid, "fd", "7"))
	os.Remove(filepath.Join(pid, "fd"))
	os.WriteFile(filepath.Join(pid, "fd"), []byte("not a directory"), 0600)
	if check := doctorInotify(proc, os.Getuid()); check.Status != "unknown" || !strings.Contains(check.Detail, "余量未知") {
		t.Fatalf("partial: %+v", check)
	}
	os.Remove(filepath.Join(limits, "max_user_watches"))
	if check := doctorInotify(proc, os.Getuid()); check.Status != "unknown" {
		t.Fatalf("no proc: %+v", check)
	}
}

func TestDoctorDoesNotCreateState(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := setupTestHome(t)
	t.Setenv("LOOM_CLI_PATH", filepath.Join(dir, "empty"))
	t.Setenv("PATH", filepath.Join(dir, "empty"))
	var out bytes.Buffer
	err := doctorCommand([]string{"--json"}, &out)
	if control.ExitCode(err) != 1 {
		t.Fatalf("missing tools must fail: %v", err)
	}
	var report diagnosticReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil || report.Schema != 1 || len(report.Checks) < 7 {
		t.Fatalf("report: %v %s", err, out.String())
	}
	for _, name := range []string{"c", "s", "d", "cache"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("doctor created state %s: %v", name, err)
		}
	}
	if got := doctorCertificate(); got.Status != "warn" {
		t.Fatal(got)
	}
}

func doctorFindCheck(r diagnosticReport, id string) doctorCheck {
	for _, c := range r.Checks {
		if c.ID == id {
			return c
		}
	}
	return doctorCheck{}
}

func assertDoctorE2E(t *testing.T, e *e2e, setupOutput string) {
	t.Helper()
	out, err := e.loomd("doctor", "--json")
	var cli diagnosticReport
	if err != nil || json.Unmarshal([]byte(out), &cli) != nil {
		t.Fatalf("doctor CLI: %v %s", err, out)
	}
	token, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(token)
	var report diagnosticReport
	// serve's catalog answers from the detector's last pass; the first
	// request of a fresh host starts that pass.
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if status := e.api("GET", "/api/doctor", nil, &report); status != 200 || report.Schema != 1 {
			t.Fatalf("doctor API: %d %+v", status, report)
		}
		if doctorFindCheck(report, "profile.gemcc").ID != "" || time.Now().After(deadline) {
			break
		}
	}
	config := filepath.Join(e.base, "config", "loom", "config.json")
	for _, r := range []struct {
		name       string
		report     diagnosticReport
		statefiles string
	}{{"CLI", cli, "unknown"}, {"API", report, "ok"}} {
		for _, id := range []string{"ptyd", "supervise", "disk", "log"} {
			if c := doctorFindCheck(r.report, id); c.ID == "" || c.Status == "error" {
				t.Errorf("%s %s: %+v", r.name, id, c)
			}
		}
		if c := doctorFindCheck(r.report, "statefiles"); c.Status != r.statefiles {
			t.Errorf("%s statefiles: %+v", r.name, c)
		}
		if c := doctorFindCheck(r.report, "profile.gemcc"); c.Status != "ok" || !strings.Contains(c.Detail, "test-version；底层引擎 ") {
			t.Errorf("%s wrapper: %+v", r.name, c)
		}
		if c := doctorFindCheck(r.report, "profile.brokencc"); c.Status != "warn" || !strings.Contains(c.Detail, "存在但没有可执行位；声明于 "+config) {
			t.Errorf("%s configured: %+v", r.name, c)
		}
	}
	b, err := os.ReadFile(filepath.Join(e.base, "config", "loom", "gateway", "cert.pem"))
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(b)
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := gateway.Fingerprint(cert.Raw)
	encoded, _ := json.Marshal(report)
	if !strings.Contains(string(encoded), fingerprint) || strings.Contains(string(encoded), e.token) {
		t.Fatalf("fingerprint absent or credential leaked: %s", encoded)
	}
	for _, id := range []string{"rg", "vscode", "claude", "codex", "certificate"} {
		found := false
		for _, c := range report.Checks {
			if c.ID == id {
				found = true
				if c.Status != "ok" {
					t.Fatalf("%s: %+v", id, c)
				}
			}
		}
		if !found {
			t.Fatalf("missing check %s", id)
		}
	}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/api/doctor", e.port()))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated report: %d", resp.StatusCode)
	}
	// Match the native doctor's path: pinned TLS, token op, http op, a
	// credentialed GET with Connection: close and a bounded length response.
	var code gateway.Code
	for _, line := range strings.Split(setupOutput, "\n") {
		if strings.HasPrefix(line, "argo1:") {
			code, err = gateway.ParseCode(line)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	m := &macClient{t: t, addr: fmt.Sprintf("127.0.0.1:%d", code.Port), fp: code.Fingerprint}
	conn, _, reply, err := m.open(map[string]any{"op": "pair", "secret": code.Secret, "name": "Doctor test Mac"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if reply["ok"] != true {
		t.Fatalf("pair: %v", reply)
	}
	m.device, _ = reply["device"].(string)
	m.token, _ = reply["token"].(string)
	apiToken := m.tokenForAPI()
	conn, reader, reply, err := m.open(map[string]any{"op": "http"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if reply["ok"] != true {
		t.Fatalf("http: %v", reply)
	}
	fmt.Fprintf(conn, "GET /api/doctor HTTP/1.1\r\nHost: 127.0.0.1\r\nAuthorization: Bearer %s\r\nConnection: close\r\n\r\n", apiToken)
	response, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || response.StatusCode != 200 || response.ContentLength != int64(len(body)) || response.ContentLength <= 0 {
		t.Fatalf("gateway report framing: %v, status %d, length %d/%d", err, response.StatusCode, response.ContentLength, len(body))
	}
	if err := json.Unmarshal(body, &report); err != nil || report.Schema != 1 || !strings.Contains(string(body), fingerprint) {
		t.Fatalf("gateway report: %v %s", err, body)
	}
}

func doctorScript(t *testing.T, dir, name, body string, mode os.FileMode) string {
	t.Helper()
	os.MkdirAll(dir, 0700)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

// One case per way a profile reaches the catalog (path, wrapper, config,
// alias, other engine) and per failure the user meets: lost execute bit,
// missing engine, declared but absent, a hanging --version.
func TestDoctorProfile(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := setupTestHome(t)
	real := filepath.Join(dir, "real-bin")
	link := filepath.Join(dir, "bin") // the CLI directory is a symlink, as /tmp is on macOS
	os.MkdirAll(real, 0700)
	os.Symlink(real, link)
	t.Setenv("LOOM_CLI_PATH", link)
	// The wrappers run `claude` by name: the test's fake, never an installed one.
	t.Setenv("PATH", testisolate.Path(link))
	ran := filepath.Join(dir, "ran")
	// Each fake insists on exactly --version, so an extra argument fails.
	version := "[ \"$*\" = --version ] || exit 99\n"
	doctorScript(t, real, "claude", version+"echo '2.1.289 (Claude Code)'\n", 0700)
	doctorScript(t, real, "g*m?[cc", version+"exec claude \"$@\"\n", 0700)
	doctorScript(t, real, "nobits", "exec claude \"$@\"\n", 0600)
	doctorScript(t, real, "agy", "touch "+ran+"\n", 0700)
	// Like the real dscc/gemcc: a key-bearing per-run file removed by an
	// EXIT trap, then the engine. A timeout must let the trap run. The trap
	// comes first: set after the file, a 200 ms deadline on a loaded machine
	// can land between the two and no signal choice saves the file (int45).
	secret := filepath.Join(dir, "settings.secret.json")
	os.WriteFile(filepath.Join(real, "hang"), []byte("#!/usr/bin/env bash\ntrap 'rm -f "+secret+"' EXIT\necho key > "+secret+"\n/bin/sleep 30\n"), 0700)
	doctorScript(t, real, "bad", "exit 3\n", 0700)
	profile := func(command, engine, source string) providers.ProfileInfo {
		return providers.ProfileInfo{Profile: model.Profile{Name: command, Command: command, Engine: engine}, Source: source}
	}
	alias := profile("ali", "claude", "alias")
	alias.Alias = true
	short, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	for _, tc := range []struct {
		ctx    context.Context
		p      providers.ProfileInfo
		status string
		detail []string
	}{
		{context.Background(), profile("g*m?[cc", "claude", "wrapper"), "ok", []string{"bin/g*m?[cc · 2.1.289 (Claude Code)", "底层引擎 " + link + "/claude"}},
		{context.Background(), profile("nobits", "claude", "config"), "warn", []string{"nobits 存在但没有可执行位", "声明于 " + filepath.Join(dir, "c", "loom", "config.json")}},
		{context.Background(), profile("gone", "codex", "config"), "warn", []string{"未找到 gone", "声明于"}},
		{context.Background(), profile("g*m?[cc", "codex", "wrapper"), "warn", []string{"底层引擎 codex 不在 CLI 目录中"}},
		{context.Background(), profile("agy", "other", "path"), "ok", []string{"体检不运行"}},
		{context.Background(), alias, "unknown", []string{"体检不执行"}},
		{context.Background(), profile("bad", "claude", "path"), "error", []string{"--version 失败：exit status 3"}},
		{short, profile("hang", "claude", "path"), "error", []string{"内没有返回"}},
	} {
		c := doctorProfile(tc.ctx, tc.p, filepath.Join(dir, "c", "loom", "config.json"))
		for _, want := range tc.detail {
			if c.Status != tc.status || !strings.Contains(c.Detail, want) {
				t.Errorf("%s/%s: want %s %q, got %+v", tc.p.Command, tc.p.Source, tc.status, want, c)
			}
		}
	}
	if _, err := os.Stat(ran); !os.IsNotExist(err) {
		t.Fatal("a command of another engine was run")
	}
	if _, err := os.Stat(secret); !os.IsNotExist(err) {
		t.Fatalf("timed-out wrapper left its per-run file: %v", err)
	}
}

// loomd doctor lists config.json's profiles and the screened CLI directories
// without the catalog's rescan (which writes the CLI cache), skips hidden
// ones and claude/codex (checked in depth), and probes them all at once.
func TestDoctorCommandProfilesConcurrentWithoutCache(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := setupTestHome(t)
	bin := filepath.Join(dir, "bin")
	t.Setenv("LOOM_CLI_PATH", bin)
	t.Setenv("PATH", testisolate.Path(bin))
	started := filepath.Join(dir, "started")
	if err := os.MkdirAll(started, 0700); err != nil {
		t.Fatal(err)
	}
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.Close()
	if err := watcher.Add(started); err != nil {
		t.Fatal(err)
	}
	gate := testisolate.NewGate(t)
	// Each one answers only after all three started: run one after another,
	// the first would time out.
	barrier := "touch " + started + "/\"${0##*/}\"\n" + gate.Command() + " || exit $?\n"
	fakeDoctorCLI(t, bin, "claude", "2.1.289 (Claude Code)", "--plugin-dir\n--session-id\n--append-system-prompt\n--resume\n--fork-session\n")
	for _, name := range []string{"dscc", "altcc", "hiddencc"} {
		doctorScript(t, bin, name, barrier+"exec claude \"$@\"\n", 0700)
	}
	os.MkdirAll(filepath.Join(dir, "c", "loom"), 0700)
	os.WriteFile(filepath.Join(dir, "c", "loom", "config.json"), []byte(`{"profiles":[{"command":"mycc","name":"我的 CC","engine":"claude"},{"command":"hiddencc","hidden":true}]}`), 0600)
	doctorScript(t, bin, "mycc", barrier+"exec claude \"$@\"\n", 0700)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	var checks []doctorCheck
	done := make(chan struct{})
	go func() {
		defer close(done)
		checks = doctorCLIs(ctx, false)
	}()
	defer func() {
		cancel()
		if err := gate.Close(); err != nil {
			t.Error(err)
		}
		<-done
	}()
	pending := map[string]bool{"dscc": true, "altcc": true, "mycc": true}
	for len(pending) != 0 {
		select {
		case event := <-watcher.Events:
			if event.Has(fsnotify.Create) {
				delete(pending, filepath.Base(event.Name))
			}
		case err := <-watcher.Errors:
			t.Fatalf("profile arrival notification: %v", err)
		case <-done:
			t.Fatalf("profile probes ended before all arrived: %v", pending)
		case <-ctx.Done():
			t.Fatalf("profiles did not all arrive: %v", pending)
		}
	}
	gate.Release()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("profile probes did not finish after barrier release")
	}
	got := map[string]doctorCheck{}
	var order []string
	for _, c := range checks {
		got[c.ID] = c
		if strings.HasPrefix(c.ID, "profile.") {
			order = append(order, c.ID)
		}
	}
	if strings.Join(order, ",") != "profile.我的 CC,profile.altcc,profile.dscc" {
		t.Fatalf("profiles: %v", order)
	}
	for _, id := range order {
		if got[id].Status != "ok" {
			t.Errorf("%s: %+v", id, got[id])
		}
	}
	if !strings.Contains(got["profile.dscc"].Detail, "底层引擎") || strings.Contains(got["profile.我的 CC"].Detail, "底层引擎") {
		t.Errorf("engine check belongs to screened wrappers: %+v", checks)
	}
	if _, err := os.Stat(filepath.Join(dir, "cache")); !os.IsNotExist(err) {
		t.Fatalf("CLI cache written: %v", err)
	}
	os.WriteFile(filepath.Join(dir, "c", "loom", "config.json"), []byte(`{"profiles":{}}`), 0600)
	if checks := doctorCLIs(context.Background(), false); checks[len(checks)-1].ID != "profiles" || checks[len(checks)-1].Status != "error" {
		t.Fatalf("broken config: %+v", checks[len(checks)-1])
	}
}

func TestDoctorPTYD(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "doctor-ptyd-") // short enough for sun_path
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) }) // after ptydtest's cleanup
	socket := filepath.Join(dir, "p.sock")
	if c := doctorPTYD(socket, "/proc", "/proc/self/exe"); c.Status != "unknown" || !strings.Contains(c.Detail, "未运行") {
		t.Fatalf("absent: %+v", c)
	}
	// Accepts and never answers the hello: busy, not absent.
	busy, err := net.Listen("unix", filepath.Join(dir, "busy.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	go func() {
		for {
			conn, err := busy.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
		}
	}()
	if c := doctorPTYD(filepath.Join(dir, "busy.sock"), "/proc", "/proc/self/exe"); c.Status != "warn" || !strings.Contains(c.Detail, "没有正常应答") {
		t.Fatalf("busy: %+v", c)
	}
	ptydtest.Start(t, socket) // in process: its /proc/<pid>/exe is this test binary
	if c := doctorPTYD(socket, "/proc", "/proc/self/exe"); c.Status != "ok" || !strings.Contains(c.Detail, "同一个二进制") {
		t.Fatalf("same: %+v", c)
	}
	proc := filepath.Join(dir, "proc", strconv.Itoa(os.Getpid()))
	os.MkdirAll(proc, 0700)
	old := filepath.Join(dir, "argo-old")
	os.WriteFile(old, []byte("old"), 0700)
	os.Symlink(old, filepath.Join(proc, "exe"))
	if c := doctorPTYD(socket, filepath.Join(dir, "proc"), "/proc/self/exe"); c.Status != "warn" || !strings.Contains(c.Detail, "ptyd 运行的是 "+old) || !strings.Contains(c.Detail, "还有 0 个活终端") {
		t.Fatalf("other binary: %+v", c)
	}
}

func TestDoctorSupervise(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		ages   []time.Duration // crashes, oldest first
		status string
		detail string
	}{
		{"none", nil, "ok", "近 1 小时重启 0 次，近 24 小时 0 次"},
		{"three", []time.Duration{50 * time.Minute, 30 * time.Minute, time.Minute}, "ok", "近 1 小时重启 3 次"},
		{"four", []time.Duration{25 * time.Hour, 2 * time.Hour, 59 * time.Minute, 30 * time.Minute, 20 * time.Minute, time.Minute}, "warn", "近 1 小时重启 4 次，近 24 小时 5 次"},
	} {
		dir := t.TempDir()
		var lines []byte
		for i, age := range tc.ages {
			b, _ := json.Marshal(supervise.Event{Time: now.Add(-age), Kind: supervise.KindCrash, Message: fmt.Sprintf("serve 被信号 killed 结束 #%d", i)})
			lines = append(append(lines, b...), '\n')
		}
		b, _ := json.Marshal(supervise.Event{Time: now, Kind: supervise.KindUpgraded, Message: "upgraded"})
		os.WriteFile(supervise.EventsFile(dir), append(append(lines, b...), '\n'), 0600)
		c := doctorSupervise(dir, now)
		if c.Status != tc.status || !strings.Contains(c.Detail, tc.detail) || len(tc.ages) > 0 && !strings.Contains(c.Detail, fmt.Sprintf("#%d", len(tc.ages)-1)) {
			t.Errorf("%s: %+v", tc.name, c)
		}
	}
	if c := doctorSupervise(filepath.Join(t.TempDir(), "missing"), now); c.Status != "ok" || !strings.Contains(c.Detail, "看护进程未运行") {
		t.Fatalf("no record: %+v", c)
	}
}

func TestDoctorDisk(t *testing.T) {
	t.Parallel()
	const gib, mib = 1 << 30, 1 << 20
	statfs := func(free map[string]uint64) func(string) (uint64, uint64, error) {
		return func(path string) (uint64, uint64, error) {
			if path == "/broken" {
				return 0, 0, errors.New("permission denied")
			}
			n, ok := free[path]
			if !ok {
				return 0, 0, fmt.Errorf("unexpected path %s", path)
			}
			return n, n, nil // the free size doubles as the device id
		}
	}
	targets := []doctorDiskTarget{{"状态目录", "/s"}, {"数据目录", "/d"}, {"仓库", "/r1"}, {"仓库", "/r2"}}
	for _, tc := range []struct {
		state, repos uint64
		status       string
	}{
		{2 * gib, 2 * gib, "ok"},
		{3 * gib, 2*gib - 1, "warn"},
		{500 * mib, 3 * gib, "warn"},
		{3 * gib, 500*mib - 1, "error"},
	} {
		c := doctorDisk(targets, statfs(map[string]uint64{"/s": tc.state, "/d": tc.state, "/r1": tc.repos, "/r2": tc.repos}))
		if c.Status != tc.status || strings.Count(c.Detail, "剩余") != 2 && tc.state != tc.repos {
			t.Errorf("%d/%d: %+v", tc.state, tc.repos, c)
		}
	}
	c := doctorDisk(targets, statfs(map[string]uint64{"/s": 3 * gib, "/d": 3 * gib, "/r1": 4 * gib, "/r2": 4 * gib}))
	if c.Detail != "状态目录 /s：剩余 3.0 GiB；仓库 /r1 等 2 个仓库：剩余 4.0 GiB" {
		t.Fatalf("grouping: %q", c.Detail)
	}
	c = doctorDisk(append(targets, doctorDiskTarget{"仓库", "/broken"}), statfs(map[string]uint64{"/s": 3 * gib, "/d": 3 * gib, "/r1": 3 * gib, "/r2": 3 * gib}))
	if c.Status != "unknown" || !strings.Contains(c.Detail, "（含 2 个仓库）：剩余 3.0 GiB") || !strings.Contains(c.Detail, "/broken：permission denied") {
		t.Fatalf("one unreadable target: %+v", c)
	}
	// The real call measures a directory that does not exist yet where it
	// would be created, through a symlinked parent.
	dir := t.TempDir()
	os.Symlink(dir, filepath.Join(dir, "link"))
	free, device, err := doctorStatfs(filepath.Join(dir, "link", "not", "yet"))
	var info syscall.Stat_t
	syscall.Stat(dir, &info)
	if err != nil || free == 0 || device != uint64(info.Dev) {
		t.Fatalf("statfs: %d %d %v", free, device, err)
	}
}

func TestDoctorStateWarnings(t *testing.T) {
	t.Parallel()
	w := statefile.Warning{Component: "checkpoints", Reason: "invalid character", Backup: "/s/checkpoints.json.invalid-1"}
	if c := doctorStateWarnings(true, []statefile.Warning{w}); c.Status != "warn" || !strings.Contains(c.Detail, "checkpoints：备份在 /s/checkpoints.json.invalid-1") {
		t.Fatalf("warning: %+v", c)
	}
	if c := doctorStateWarnings(true, nil); c.Status != "ok" {
		t.Fatalf("none: %+v", c)
	}
	if c := doctorStateWarnings(false, nil); c.Status != "unknown" {
		t.Fatalf("command: %+v", c)
	}
}

func TestDoctorLog(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.Local)
	path := filepath.Join(t.TempDir(), "loomd.log")
	long := strings.Repeat("磁盘", 150) // past the 200-rune summary
	log := strings.Join([]string{
		now.Add(-2*time.Hour).Format(time.RFC3339) + " gateway: control closed error=read: timeout", // too old
		now.Add(-30*time.Minute).Format(time.RFC3339) + " gateway: refused: TLS handshake failed",   // not an error form
		now.Add(-20*time.Minute).Format("2006/01/02 15:04:05") + " vscode extension upgrade: 安装失败",
		"panic: runtime error: index out of range", // undated: the time of the line before
		now.Add(-time.Minute).Format(time.RFC3339) + " supervise: 写入失败 " + long,
	}, "\n") + "\n"
	os.WriteFile(path, []byte(log), 0600)
	c := doctorLog(path, now)
	if c.Status != "warn" || !strings.HasPrefix(c.Detail, "3 行错误；最后一条（11:59:00）") || !strings.HasSuffix(c.Detail, "磁…") || !utf8.ValidString(c.Detail) {
		t.Fatalf("errors: %+v", c)
	}
	// Every line read is from the last hour: the count is a lower bound.
	var b strings.Builder
	for range doctorLogLines + 1 {
		b.WriteString(now.Format(time.RFC3339) + " x: 失败\n")
	}
	os.WriteFile(path, []byte(b.String()), 0600)
	if c := doctorLog(path, now); !strings.HasPrefix(c.Detail, fmt.Sprintf("至少 %d 行错误", doctorLogLines)) {
		t.Fatalf("bounded: %+v", c)
	}
	os.WriteFile(path, []byte(now.Add(-2*time.Hour).Format(time.RFC3339)+" x: 失败\n"), 0600)
	if c := doctorLog(path, now); c.Status != "ok" {
		t.Fatalf("old only: %+v", c)
	}
	if c := doctorLog(filepath.Join(t.TempDir(), "none"), now); c.Status != "ok" {
		t.Fatalf("no log: %+v", c)
	}
}
