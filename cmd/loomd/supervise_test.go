package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/gateway"
	"loom/internal/ptyd"
	"loom/internal/statefile"
)

// pairMac pairs a fake Mac with the running serve's gateway.
func pairMac(t *testing.T, e *e2e) *macClient {
	t.Helper()
	out, err := e.loomd("pair", "--host", "127.0.0.1", "--no-qr")
	if err != nil {
		t.Fatalf("pair: %v %s", err, out)
	}
	var codeLine string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "argo1:") {
			codeLine = line
		}
	}
	code, err := gateway.ParseCode(codeLine)
	if err != nil {
		t.Fatalf("code %q: %v", codeLine, err)
	}
	m := &macClient{t: t, addr: fmt.Sprintf("127.0.0.1:%d", code.Port), fp: code.Fingerprint}
	conn, _, reply, err := m.open(map[string]any{"op": "pair", "secret": code.Secret, "name": "e2e Mac"}, nil)
	if err != nil || reply["ok"] != true {
		t.Fatalf("pair: %v %v", reply, err)
	}
	conn.Close()
	m.device, m.token = reply["device"].(string), reply["token"].(string)
	return m
}

// Exercise the same host-side update path as a normal release. The fixture
// passes version and state preflight, then fails immediately on serve.
func tryBrokenUpdate(t *testing.T, e *e2e) (path, sha string) {
	t.Helper()
	decl, err := json.Marshal(map[string]any{"version": "9.9.9", "build": 99999, "commit": "bad", "ptyd": ptyd.Version, "state": statefile.Declared()})
	if err != nil {
		t.Fatal(err)
	}
	bad := []byte("#!/bin/sh\nif [ \"$1\" = version ]; then echo '" + string(decl) + "'; exit 0; fi\necho 'argo 9.9.9: cannot open config' >&2\nexit 1\n")
	path = filepath.Join(e.base, "bad-argo")
	if err := os.WriteFile(path, bad, 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := e.loomd("update", "--binary", path); err == nil || !strings.Contains(out, "已回滚") || strings.Contains(out, "rollbacks clear") {
		t.Fatalf("update did not run and roll back: %v %s", err, out)
	}
	return path, fmt.Sprintf("%x", sha256.Sum256(bad))
}

// An upgrade to a loomd that serves and passes its health check, then
// crashes, is rolled back on its second crash within the 2 min watch
// (BG6-01): the real serve and health probe, ptyd untouched. Its first death
// is a SIGKILL (the OOM killer), which does not count, and what it wrote is
// backed up before the previous binary runs (BG21-03).
func TestUpgradeThatDiesAfterHealthRollsBack(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	gwPort := freePort(t)
	os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(fmt.Sprintf(`{"gateway":{"listen":"127.0.0.1:%d"}}`, gwPort)), 0600)
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	ptydPID := e.ptydPID()
	installed := e.update()
	// Exercise the actual new binary. The first death is external (OOM-like)
	// and does not count as a failed boot. The next two simulate a panic.
	for n, sig := range []syscall.Signal{syscall.SIGKILL, syscall.SIGABRT, syscall.SIGABRT} {
		pid := e.servePID()
		if pid <= 1 || !sameFile(installed, fmt.Sprintf("/proc/%d/exe", pid)) {
			t.Fatalf("expected private update target, got serve %d", pid)
		}
		if err := syscall.Kill(pid, sig); err != nil {
			t.Fatal(err)
		}
		if n < 2 {
			e.waitServe(30*time.Second, func(after int) bool { return after != pid })
		}
	}
	var sv struct {
		Status *struct {
			Rollbacks int `json:"rollbacks"`
			Events    []struct {
				Kind    string `json:"kind"`
				Message string `json:"message"`
			} `json:"events"`
		} `json:"status"`
	}
	deadline := time.Now().Add(60 * time.Second)
	// SIGABRT can leave the dying serve partway through a response. Wait
	// for the previous binary to answer before reading the rollback report.
	e.waitServe(time.Until(deadline), func(pid int) bool {
		return sameFile(e.bin, serveImage(pid))
	})
	for {
		sv.Status = nil
		e.api(http.MethodGet, "/api/supervise", nil, &sv)
		if sv.Status != nil && sv.Status.Rollbacks == 1 {
			break
		}
		if time.Now().After(deadline) {
			log, _ := os.ReadFile(filepath.Join(e.state, "loom", "loomd.log"))
			t.Fatalf("no rollback report: %+v\n%s", sv.Status, log)
		}
		time.Sleep(200 * time.Millisecond)
	}
	var kinds []string
	for _, ev := range sv.Status.Events {
		kinds = append(kinds, ev.Kind)
	}
	last := sv.Status.Events[len(sv.Status.Events)-1].Message
	first := sv.Status.Events[2].Message
	if strings.Join(kinds, ",") != "upgrade,upgraded,crash,crash,rollback" || !strings.Contains(first, "被外部结束（不计入回滚）：被信号 killed 结束") ||
		!strings.Contains(last, "第 2 次退出") || !strings.Contains(last, "退出（代码 2）") || !strings.Contains(last, installed) ||
		!strings.Contains(last, "个文件已备份到 "+filepath.Join(e.state, "loom", "supervise", "rollback-backups")) {
		t.Fatalf("events %v, first crash %q, rollback %q", kinds, first, last)
	}
	if logs, _ := filepath.Glob(filepath.Join(e.state, "loom", "supervise", "rollback-backups", "*", "state", "loomd.log*")); len(logs) > 0 {
		t.Fatalf("loomd.log backed up: %v", logs)
	}
	if target, err := os.Readlink(filepath.Join(e.base, "home", ".local", "bin", "argo")); err != nil || target != e.bin {
		t.Fatalf("~/.local/bin/argo → %s %v, want %s", target, err, e.bin)
	}
	if e.ptydPID() != ptydPID {
		t.Fatalf("ptyd restarted: %d → %d", ptydPID, e.ptydPID())
	}
}

// An upgrade to a loomd that passes the local `version --json` probe
// but cannot serve is rolled back by the supervisor: the link points at the
// previous binary again, the previous serve answers, and ptyd and its
// terminal never noticed (api.md v1.22 #9).
func TestUpgradeToBrokenBinaryRollsBack(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	gwPort := freePort(t)
	os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(fmt.Sprintf(`{"gateway":{"listen":"127.0.0.1:%d"}}`, gwPort)), 0600)
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	m := pairMac(t, e)

	proj := filepath.Join(e.base, "home", "proj")
	os.MkdirAll(proj, 0755)
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("sv", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	var tm term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": proj, "command": []string{"/bin/sh"}}, &tm); c != http.StatusOK {
		t.Fatalf("terminal: %d", c)
	}
	servePID, ptydPID := e.servePID(), e.ptydPID()

	upgradeAt := time.Now()
	_, sha := tryBrokenUpdate(t, e)
	installed := filepath.Join(e.base, "home", ".local", "share", "loom", "bin", "9.9.9-"+sha[:8], "argo")
	link := filepath.Join(e.base, "home", ".local", "bin", "argo")

	// Back within the 30 s grace on the previous binary.
	e.waitServe(30*time.Second, func(pid int) bool {
		exe, _ := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
		return pid != servePID && exe == e.bin
	})
	if d := time.Since(upgradeAt); d > 30*time.Second {
		t.Fatalf("rollback took %s", d)
	}
	if target, err := os.Readlink(link); err != nil || target != e.bin {
		t.Fatalf("~/.local/bin/argo → %s %v, want %s", target, err, e.bin)
	}
	if c, err := m.health(); err != nil || c != http.StatusOK {
		t.Fatalf("gateway after rollback: %d %v", c, err)
	}
	if e.ptydPID() != ptydPID {
		t.Fatalf("ptyd restarted: %d → %d", ptydPID, e.ptydPID())
	}
	var list []term
	e.api(http.MethodGet, "/api/terminals?ws="+ws.ID, nil, &list)
	if len(list) != 1 || list[0].ID != tm.ID || !list[0].Alive {
		t.Fatalf("terminals after rollback: %+v", list)
	}
	var sv struct {
		Supervised bool `json:"supervised"`
		Status     *struct {
			Rollbacks int `json:"rollbacks"`
			Events    []struct {
				Kind    string `json:"kind"`
				Message string `json:"message"`
				Tail    string `json:"tail"`
			} `json:"events"`
		} `json:"status"`
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		sv.Status = nil
		e.api(http.MethodGet, "/api/supervise", nil, &sv)
		if sv.Status != nil && sv.Status.Rollbacks == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no rollback report: %+v", sv)
		}
		time.Sleep(200 * time.Millisecond)
	}
	var kinds []string
	for _, ev := range sv.Status.Events {
		kinds = append(kinds, ev.Kind)
	}
	if strings.Join(kinds, ",") != "upgrade,rollback" {
		t.Fatalf("events %v", kinds)
	}
	rb := sv.Status.Events[1]
	if !strings.Contains(rb.Message, installed) || !strings.Contains(rb.Message, "已回滚到 "+e.bin) || !strings.Contains(rb.Tail, "cannot open config") {
		t.Fatalf("rollback record %+v", rb)
	}

	// The same record through loomd logs.
	out, err = e.loomd("logs", "--component", "supervise", "-n", "1")
	if err != nil || !strings.Contains(out, `"kind":"rollback"`) {
		t.Fatalf("argo logs --component supervise: %v %s", err, out)
	}
	out, err = e.loomd("logs", "-n", "50")
	if err != nil || !strings.Contains(out, "已回滚到") || !strings.Contains(out, "cannot open config") {
		t.Fatalf("argo logs: %v %s", err, out)
	}
	if out, err := e.loomd("logs", "--component", "nope"); err == nil || !strings.Contains(out, "未知组件") {
		t.Fatalf("unknown component: %v %s", err, out)
	}

	// loomd stop ends the supervisor too: serve stays down.
	if out, err := e.loomd("stop"); err != nil || !strings.Contains(out, "看护进程") {
		t.Fatalf("stop: %v %s", err, out)
	}
	time.Sleep(1500 * time.Millisecond) // longer than the restart backoff
	if serveRunning := e.api(http.MethodGet, "/api/health", nil, nil) == http.StatusOK; serveRunning {
		t.Fatal("serve came back after argo stop")
	}
	if syscall.Kill(ptydPID, 0) != nil {
		t.Fatal("stop ended ptyd")
	}
}

// Failed builds stay blocked across reconnects and restarts until cleared on the host.
func TestRolledBackUpgradeIsNotRetried(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	e.startDaemon()
	e.token = strings.TrimSpace(mustLocalLoomd(t, e, "token"))
	m := pairMac(t, e)
	old := e.servePID()
	bad, sha := tryBrokenUpdate(t, e)
	e.waitServe(30*time.Second, func(pid int) bool { return pid != old })
	if code, err := m.health(); err != nil || code != http.StatusOK {
		t.Fatalf("reconnect after rollback: %d %v", code, err)
	}
	refused := func() {
		t.Helper()
		pid := e.servePID()
		out, err := e.loomd("update", "--binary", bad)
		if err == nil || !strings.Contains(out, "已回滚") || !strings.Contains(out, sha) || !strings.Contains(out, "rollbacks clear") || e.servePID() != pid {
			t.Fatalf("failed version retried or missing reason: %v %s", err, out)
		}
	}
	refused()
	mustLocalLoomd(t, e, "stop")
	e.startDaemon()
	refused()
	if out := mustLocalLoomd(t, e, "rollbacks"); !strings.Contains(out, sha) {
		t.Fatalf("rollbacks: %s", out)
	}
	mustLocalLoomd(t, e, "rollbacks", "clear")
	tryBrokenUpdate(t, e)
}
