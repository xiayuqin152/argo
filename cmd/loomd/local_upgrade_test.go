package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// upgradeTriggerOverlay injects the one-shot upgrade trigger into a temporary
// copy of serve.go and returns a Go -overlay file. The production source and
// release binary contain no test trigger. The injected hook only feeds the
// existing `upgraded` channel, so serve shuts down normally, serveCommand sees
// restartServe, and upgradeExit runs through the real return path.
func upgradeTriggerOverlay(t *testing.T) string {
	t.Helper()
	original, err := filepath.Abs("serve.go")
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(original)
	if err != nil {
		t.Fatal(err)
	}
	marker := "\tupgraded := make(chan restartServe, 1)\n"
	if !bytes.Contains(src, []byte(marker)) {
		t.Fatalf("serve.go upgrade marker not found")
	}
	injected := marker + `
	if exe := os.Getenv("LOOM_TEST_UPGRADE_EXE"); exe != "" && supervisor != 0 {
		if trigger := os.Getenv("LOOM_TEST_UPGRADE_TRIGGER"); trigger != "" {
			go func() {
				for {
					if _, err := os.Stat(trigger); err == nil {
						os.Remove(trigger)
						select {
						case upgraded <- restartServe{exe: exe}:
						default:
						}
						return
					}
					time.Sleep(50 * time.Millisecond)
				}
			}()
		}
	}
`
	modified := bytes.Replace(src, []byte(marker), []byte(injected), 1)
	dir := t.TempDir()
	copyPath := filepath.Join(dir, "serve.go")
	if err := os.WriteFile(copyPath, modified, 0600); err != nil {
		t.Fatal(err)
	}
	overlay := struct {
		Replace map[string]string `json:"Replace"`
	}{Replace: map[string]string{original: copyPath}}
	data, err := json.Marshal(overlay)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestProductionLoomdHasNoTestUpgradeTrigger(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	data, err := os.ReadFile(e.bin)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("LOOM_TEST_UPGRADE_EXE")) || bytes.Contains(data, []byte("LOOM_TEST_UPGRADE_TRIGGER")) {
		t.Fatal("production argo contains the test upgrade trigger")
	}
}

// TestLocalPrivateLinkUpgradeRollbackKeepsTerminal drives the existing
// supervisor upgrade/rollback path through the actual local daemon CLI:
// serve --local --daemon --link <private>, a bad upgrade, rollback to the
// private link, and the original PTY. The user's fixture HOME .local/bin link
// must remain untouched.
func TestLocalPrivateLinkUpgradeRollbackKeepsTerminal(t *testing.T) {
	e := newE2E(t, "-overlay", upgradeTriggerOverlay(t))
	home := filepath.Join(e.base, "home")
	private := filepath.Join(home, "private", "bin", "argo")
	if err := os.MkdirAll(filepath.Dir(private), 0700); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(e.base, "bad-loomd")
	// It passes the handover preflight (it declares this build's state and
	// ptyd ranges) and then fails to serve, so the supervisor rolls back.
	decl, err := exec.Command(e.bin, "version", "--json").Output()
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nif [ \"$1\" = version ]; then echo '" + strings.TrimSpace(string(decl)) + "'; exit 0; fi\nexit 1\n"
	if err := os.WriteFile(bad, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	// The supervisor rollback expects the private link to point at the bad
	// binary, just as a gateway upgrade would have switched it.
	t.Parallel()
	if err := os.Symlink(bad, private); err != nil {
		t.Fatal(err)
	}
	userLink := filepath.Join(home, ".local", "bin", "argo")
	if err := os.MkdirAll(filepath.Dir(userLink), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/usr/bin/true", userLink); err != nil {
		t.Fatal(err)
	}
	trigger := filepath.Join(e.base, "trigger-upgrade")
	e.env = append(e.env, "LOOM_TEST_UPGRADE_EXE="+bad, "LOOM_TEST_UPGRADE_TRIGGER="+trigger)

	e.token = strings.TrimSpace(mustLocalLoomd(t, e, "token"))
	if out, err := e.loomd("serve", "--local", "--daemon", "--port", strconv.Itoa(e.port()), "--link", private); err != nil {
		t.Fatalf("serve --local --link: %v %s", err, out)
	}
	waitLocal(t, e, true)
	proj := filepath.Join(home, "proj")
	if err := os.MkdirAll(proj, 0755); err != nil {
		t.Fatal(err)
	}
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("upgrade", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("project: %d", c)
	}
	var tm term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": proj, "command": []string{"/bin/sh"}}, &tm); c != http.StatusOK {
		t.Fatalf("terminal: %d", c)
	}
	conn := e.attach(tm.ID)
	conn.Write(context.Background(), websocket.MessageBinary, []byte("echo rollback-$((8*5)); echo $$ > rollback-shell.pid\n"))
	screenUntil(t, conn, "rollback-40")
	conn.CloseNow()
	shellPID := func() int {
		// The marker output arrives before the next command writes the file.
		var b []byte
		var err error
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			b, err = os.ReadFile(filepath.Join(proj, "rollback-shell.pid"))
			if err == nil && len(strings.TrimSpace(string(b))) > 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("rollback-shell.pid: %v", err)
			}
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || n <= 0 {
			t.Fatalf("shell pid %q %v", b, err)
		}
		return n
	}()
	oldServe, ptydPID := e.servePID(), e.ptydPID()
	if oldServe <= 0 || ptydPID <= 0 {
		t.Fatalf("pids: serve %d ptyd %d", oldServe, ptydPID)
	}
	if err := os.WriteFile(trigger, []byte("go\n"), 0600); err != nil {
		t.Fatal(err)
	}
	e.waitServe(30*time.Second, func(pid int) bool { return pid != oldServe })
	v := waitLocal(t, e, true)
	if v.Serve.Mode != "local" {
		t.Fatalf("serve after rollback is not local: %+v", v)
	}
	if target, err := os.Readlink(private); err != nil || target != e.bin {
		t.Fatalf("private link → %q %v, want %q", target, err, e.bin)
	}
	if target, err := os.Readlink(userLink); err != nil || target != "/usr/bin/true" {
		t.Fatalf("user CLI link was changed → %q %v", target, err)
	}
	if e.ptydPID() != ptydPID {
		t.Fatalf("ptyd restarted: %d → %d", ptydPID, e.ptydPID())
	}
	if err := syscall.Kill(shellPID, 0); err != nil {
		t.Fatalf("original terminal %d died: %v", shellPID, err)
	}
	var alive term
	if c := e.api(http.MethodGet, "/api/terminals/"+tm.ID, nil, &alive); c != http.StatusOK || !alive.Alive {
		t.Fatalf("terminal after rollback: %d %+v", c, alive)
	}
	conn = e.attach(tm.ID)
	defer conn.CloseNow()
	screenUntil(t, conn, "rollback-40")
}
