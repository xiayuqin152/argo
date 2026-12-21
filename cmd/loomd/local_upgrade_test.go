package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// TestLocalPrivateLinkUpgradeRollbackKeepsTerminal drives the existing
// supervisor upgrade/rollback path through the actual local daemon CLI:
// serve --local --daemon --link <private>, a bad upgrade, rollback to the
// private link, and the original PTY. The user's fixture HOME .local/bin link
// must remain untouched.
func TestLocalPrivateLinkUpgradeRollbackKeepsTerminal(t *testing.T) {
	e := newE2E(t)
	home := filepath.Join(e.base, "home")
	private := filepath.Join(home, "private", "bin", "argo")
	if err := os.MkdirAll(filepath.Dir(private), 0700); err != nil {
		t.Fatal(err)
	}
	t.Parallel()
	if err := os.Symlink(e.bin, private); err != nil {
		t.Fatal(err)
	}
	userLink := filepath.Join(home, ".local", "bin", "argo")
	if err := os.MkdirAll(filepath.Dir(userLink), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/usr/bin/true", userLink); err != nil {
		t.Fatal(err)
	}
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
	tryBrokenUpdate(t, e)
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
