package vscode

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func staleBridge(t *testing.T, l Layout) {
	t.Helper()
	dir := filepath.Join(l.Extensions, "loom.loom-bridge-0.1.0")
	for name, text := range map[string]string{"extension.js": "old code, same package version", "removed.js": "obsolete module"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func upgradeExt(t *testing.T, l Layout, hash string) *fakeExt {
	t.Helper()
	c, err := net.Dial("unix", l.BridgeSocket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	e := &fakeExt{t: t, conn: c, dec: json.NewDecoder(c)}
	e.send(map[string]any{"type": "hello", "folders": []string{os.Getenv("HOME")}, "bridgeHash": hash})
	return e
}

func TestStartupBridgeUpgradeReloadsEveryHostWithoutRestartingServer(t *testing.T) {
	l := testEnv(t)
	fakeInstall(t, l)
	first := newTestServer(t, Options{Roots: rootsOf(nil)})
	pid, _ := fakePID(t, first)
	sup := supervisorPID(l)
	first.m.Close()
	first.srv.Close()
	staleBridge(t, l)

	// No /vscode/ request on the new loomd: startup itself must install.
	next := newTestServer(t, Options{Roots: rootsOf(nil)})
	want, err := extensionHash(embeddedBridge(), "loom-bridge")
	if err != nil {
		t.Fatal(err)
	}
	got, err := extensionHash(os.DirFS(l.Extensions), "loom.loom-bridge-0.1.0")
	if err != nil || got != want || !next.m.upgrade.active {
		t.Fatalf("startup install: hash=%s want=%s active=%v err=%v", got, want, next.m.upgrade.active, err)
	}
	if _, err := os.Stat(filepath.Join(l.Extensions, "loom.loom-bridge-0.1.0", "removed.js")); !os.IsNotExist(err) {
		t.Fatalf("obsolete module survived: %v", err)
	}
	// Each surviving host reloads, including one reconnecting after another
	// host has already confirmed the new content hash.
	for i := 0; i < 2; i++ {
		old := upgradeExt(t, l, "previous hash")
		msg := old.read()
		if msg["type"] != "reload" || msg["id"] == nil {
			t.Fatalf("reload request: %v", msg)
		}
		old.send(map[string]any{"id": msg["id"], "result": map[string]bool{"ok": true}})
		old.conn.Close()
		current := upgradeExt(t, l, want)
		select {
		case <-next.m.upgrade.ready:
		case <-time.After(2 * time.Second):
			t.Fatal("new extension host did not confirm its loaded hash")
		}
		current.conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		if _, err := current.conn.Read(make([]byte, 1)); err == nil {
			t.Fatal("current host received another reload (reload loop)")
		} else if e, ok := err.(net.Error); !ok || !e.Timeout() {
			t.Fatalf("current host disconnected: %v", err)
		}
		current.conn.Close()
	}
	if got, _ := fakePID(t, next); got != pid || supervisorPID(l) != sup {
		t.Fatalf("online upgrade restarted server/supervisor: %d/%d -> %d/%d", pid, sup, got, supervisorPID(l))
	}
	// If loomd exits after replacing files but before reloading all hosts,
	// the next startup still checks loaded code, even though disk is current.
	next.m.Close()
	next.srv.Close()
	recovered := newTestServer(t, Options{Roots: rootsOf(nil)})
	old := upgradeExt(t, l, "host left over from interrupted upgrade")
	old.conn.SetReadDeadline(time.Now().Add(time.Second))
	var msg map[string]any
	if err := old.dec.Decode(&msg); err != nil || msg["type"] != "reload" {
		t.Fatalf("interrupted upgrade was not recovered: %v %v", msg, err)
	}
	old.send(map[string]any{"id": msg["id"], "result": map[string]bool{"ok": true}})
	upgradeExt(t, l, recovered.m.upgrade.hash)
}

func TestStartupBridgeUpgradeRestartsOfflineOrLegacyServer(t *testing.T) {
	for _, mode := range []string{"offline", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			l := testEnv(t)
			fakeInstall(t, l)
			first := newTestServer(t, Options{Roots: rootsOf(nil)})
			pid, _ := fakePID(t, first)
			sup := supervisorPID(l)
			first.m.Close()
			first.srv.Close()
			staleBridge(t, l)
			before := bridgeReconnectWait
			bridgeReconnectWait = 300 * time.Millisecond
			t.Cleanup(func() { bridgeReconnectWait = before })
			next := newTestServer(t, Options{Roots: rootsOf(nil)})
			if mode == "legacy" {
				old := upgradeExt(t, l, "")
				msg := old.read()
				old.send(map[string]any{"id": msg["id"], "error": "未知消息 reload"})
			}
			waitFor(t, "new supervisor after extension upgrade", 5*time.Second, func() bool {
				p := supervisorPID(l)
				return p > 0 && p != sup && dialOK(l.ServerSocket)
			})
			if got, _ := fakePID(t, next); got == pid {
				t.Fatal("old server still running")
			}
		})
	}
}

func TestBridgeHashMatchesLoadedJavaScriptAndUnchangedStartup(t *testing.T) {
	l := testEnv(t)
	first := newTestServer(t, Options{Roots: rootsOf(nil)})
	want := first.m.upgrade.hash
	file := filepath.Join(l.Extensions, "loom.loom-bridge-0.1.0", "content-hash.js")
	out, err := exec.Command("node", "-p", "require(process.argv[1])", file).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != want {
		t.Fatalf("loaded JS hash: %s want=%s err=%v", out, want, err)
	}
	// Preserve mtimes as well as bytes on a normal loomd restart.
	before := map[string]time.Time{}
	fs.WalkDir(os.DirFS(l.Extensions), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			t.Fatal(err)
		}
		info, err := d.Info()
		if err != nil {
			t.Fatal(err)
		}
		before[p] = info.ModTime()
		return nil
	})
	first.m.Close()
	first.srv.Close()
	next := newTestServer(t, Options{Roots: rootsOf(nil)})
	if next.m.upgrade.active || next.m.upgrade.hash != want {
		t.Fatal("unchanged extension scheduled an upgrade")
	}
	for p, stamp := range before {
		info, err := os.Stat(filepath.Join(l.Extensions, p))
		if err != nil || !info.ModTime().Equal(stamp) {
			t.Fatalf("unchanged startup rewrote %s: %v", p, err)
		}
	}
}

func TestInvalidExtensionRegistryDoesNotBlockStartup(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(fmt.Sprint("stale bridge=", stale), func(t *testing.T) {
			l := testEnv(t)
			first := newTestServer(t, Options{Roots: rootsOf(nil)})
			first.m.Close()
			first.srv.Close()
			if stale {
				staleBridge(t, l)
			}
			file := filepath.Join(l.Extensions, "extensions.json")
			input := []byte(`[{"identifier":`)
			if err := os.WriteFile(file, input, 0644); err != nil {
				t.Fatal(err)
			}
			next := newTestServer(t, Options{Roots: rootsOf(nil)})
			warning := next.m.StartupWarning()
			if warning == nil || warning.Component != "vscode" || warning.Reason == "" || !strings.Contains(warning.Message, warning.Reason) || !strings.Contains(warning.Message, warning.Backup) {
				t.Fatalf("missing startup warning: %+v", warning)
			}
			if b, err := os.ReadFile(warning.Backup); err != nil || !bytes.Equal(b, input) {
				t.Fatalf("backup: %q %v", b, err)
			}
			if info, err := os.Stat(warning.Backup); err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("backup mode: %v %v", info, err)
			}
			b, err := os.ReadFile(file)
			var entries []map[string]any
			if err != nil || json.Unmarshal(b, &entries) != nil || len(entries) != 1 || entries[0]["identifier"].(map[string]any)["id"] != "loom.loom-bridge" {
				t.Fatalf("reset extension registry: %s %v", b, err)
			}
		})
	}
}
