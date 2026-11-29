package main

import (
	"crypto/sha256"
	"encoding/hex"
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

// upgradeProbeVersion lets a fake new binary pass the state preflight too, so
// these tests reach the serve/rollback behaviour they mean to exercise.
func upgradeProbeVersion() string {
	b, _ := json.Marshal(map[string]any{"version": "9.9.9", "commit": "bad", "ptyd": ptyd.Version, "state": statefile.Declared()})
	return string(b)
}

// pushUpgrade has the Mac push script as loomd 9.9.9 and returns where the
// gateway installed it; the script's `version --json` answers the probe.
func pushUpgrade(t *testing.T, e *e2e, m *macClient, script string) string {
	t.Helper()
	shebang, rest, _ := strings.Cut(script, "\n")
	bad := []byte(fmt.Sprintf("%s\nif [ \"$1\" = version ]; then echo '%s'; exit 0; fi\n%s\n", shebang, upgradeProbeVersion(), rest))
	sum := sha256.Sum256(bad)
	hexSum := hex.EncodeToString(sum[:])
	conn, _, reply, err := m.open(map[string]any{"op": "upgrade", "sha256": hexSum, "size": len(bad)}, bad)
	if err != nil || reply["ok"] != true {
		t.Fatalf("upgrade: %v %v", reply, err)
	}
	conn.Close()
	installed := filepath.Join(e.base, "home", ".local", "share", "loom", "bin", "9.9.9-"+hexSum[:8], "argo")
	if reply["path"] != installed {
		t.Fatalf("installed at %v", reply["path"])
	}
	return installed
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
	m := pairMac(t, e)
	ptydPID := e.ptydPID()
	// The real loomd serves as 9.9.9 and is signalled 1.5 s after its port
	// opens (the supervisor's probe runs every 200 ms): SIGKILL on its first
	// start, SIGABRT (Go: exit 2, like a panic) on the next ones.
	installed := pushUpgrade(t, e, m, fmt.Sprintf(`#!/bin/bash
n=$(( $(cat %[1]q 2>/dev/null || echo 0) + 1 )); echo $n >%[1]q
sig=ABRT; [ $n = 1 ] && sig=KILL
(until (exec 3<>/dev/tcp/127.0.0.1/%[2]d) 2>/dev/null; do sleep 0.1; done; sleep 1.5; kill -$sig $$) &
exec %[3]q "$@"`, filepath.Join(e.base, "starts"), e.port(), e.bin))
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

// An upgrade to a loomd that passes the gateway's `version --json` probe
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
	installed := pushUpgrade(t, e, m, `#!/bin/sh
echo "argo 9.9.9: cannot open config" >&2
exit 1`)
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

// IN-06: after the supervisor rolled a pushed loomd back, the next connection
// must not install the same binary again. The Mac decides from the hello alone
// (version/commit/build differ from what it carries), so without a record of
// the rolled-back sha every reconnect pushed the same broken loomd and cost one
// more serve restart and a 30 s grace. The record survives serve restarts, the
// hello names it with the reason, and the gateway refuses that sha before
// reading the upload.
func TestRolledBackUpgradeIsNotPushedAgain(t *testing.T) {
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

	bad := []byte(fmt.Sprintf(`#!/bin/sh
if [ "$1" = version ]; then echo '%s'; exit 0; fi
echo "argo 9.9.9: cannot open config" >&2
exit 1
`, upgradeProbeVersion()))
	sum := sha256.Sum256(bad)
	hexSum := hex.EncodeToString(sum[:])
	push := func() map[string]any {
		conn, _, reply, err := m.open(map[string]any{"op": "upgrade", "sha256": hexSum, "size": len(bad)}, bad)
		if err != nil {
			t.Fatalf("upgrade: %v", err)
		}
		conn.Close()
		return reply
	}
	servePID := e.servePID()
	if reply := push(); reply["ok"] != true {
		t.Fatalf("first upgrade: %v", reply)
	}
	e.waitServe(30*time.Second, func(pid int) bool {
		exe, _ := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
		return pid != servePID && exe == e.bin
	})
	rolledBackPID := e.servePID()

	// The reconnecting Mac's hello: the running loomd is still not the one it
	// carries (9.9.9/bad), which is exactly what made it push again.
	ctl, ctlR, reply, err := m.open(map[string]any{"op": "control"}, nil)
	if err != nil || reply["ok"] != true {
		t.Fatalf("control: %v %v", reply, err)
	}
	line, err := ctlR.ReadBytes('\n')
	ctl.Close()
	if err != nil {
		t.Fatal(err)
	}
	var hello struct {
		Version    string `json:"version"`
		Commit     string `json:"commit"`
		RolledBack []struct {
			SHA256 string `json:"sha256"`
			Reason string `json:"reason"`
		} `json:"rolledBack"`
	}
	if err := json.Unmarshal(line, &hello); err != nil {
		t.Fatalf("hello %s: %v", line, err)
	}
	if hello.Version == "9.9.9" || hello.Commit == "bad" {
		t.Fatalf("hello after rollback names the broken argo: %s", line)
	}

	second := push()
	time.Sleep(2 * time.Second)
	if second["ok"] == true || e.servePID() != rolledBackPID {
		t.Fatalf("the rolled-back sha was installed again (reply %v, serve %d → %d): every reconnect repeats the broken upgrade",
			second, rolledBackPID, e.servePID())
	}
	if msg, _ := second["error"].(string); !strings.Contains(msg, "已回滚") || !strings.Contains(msg, "没有在时限内通过健康检查") && !strings.Contains(msg, "退出") {
		t.Fatalf("refusal %v does not say the version was rolled back and why", second)
	}
	if len(hello.RolledBack) != 1 || hello.RolledBack[0].SHA256 != hexSum || hello.RolledBack[0].Reason == "" {
		t.Fatalf("hello does not name the rolled-back sha: %s", line)
	}

	// A restart of serve (a new process reading the record) keeps the refusal.
	if out, err := e.loomd("stop"); err != nil {
		t.Fatalf("stop: %v %s", err, out)
	}
	e.startDaemon()
	if reply := push(); reply["ok"] == true {
		t.Fatalf("after a restart the rolled-back sha was installed again: %v", reply)
	}

	// loomd rollbacks names it; clear lets the same binary be tried again.
	if out, err := e.loomd("rollbacks"); err != nil || !strings.Contains(out, hexSum) {
		t.Fatalf("rollbacks: %v %s", err, out)
	}
	if out, err := e.loomd("rollbacks", "clear"); err != nil || !strings.Contains(out, "已清除") {
		t.Fatalf("rollbacks clear: %v %s", err, out)
	}
	if reply := push(); reply["ok"] != true {
		t.Fatalf("after clear the upgrade is still refused: %v", reply)
	}
}
