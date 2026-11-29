package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// The real private daemon's browser channel -> statefile -> activity API ->
// argo-cli timeline path. No page engine or user terminal is involved.
func TestBrowserAuditTimelineCLI(t *testing.T) {
	e := newE2E(t)
	e.startDaemon()
	tok, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(tok)
	root := filepath.Join(e.base, "project")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	var ws struct{ ID string }
	if code := e.project("browser audit", []string{root}, &ws); code != http.StatusOK {
		t.Fatalf("project: %d", code)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	base := fmt.Sprintf("http://127.0.0.1:%d", e.port())
	conn, _, err := websocket.Dial(ctx, strings.Replace(base, "http", "ws", 1)+"/api/browser/host", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + e.token}, "Origin": {base}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	var hello map[string]any
	if err := wsjson.Read(ctx, conn, &hello); err != nil {
		t.Fatal(err)
	}
	host := &fakeBrowserHost{t: t, conn: conn, epoch: hello["epoch"].(string)}
	const hostID = "11111111-1111-4111-8111-111111111111"
	host.send(map[string]any{"type": "ready", "protocol": 1, "revision": hello["revision"], "hostID": hostID})
	host.send(map[string]any{"type": "grant", "workspace": "*", "token": "g_audit"})
	if m := host.next("grantState"); m["active"] != true {
		t.Fatalf("grant: %v", m)
	}
	host.send(map[string]any{"type": "adopt", "requestId": "open-1", "provisional": "p1", "ws": ws.ID, "user": true, "url": "https://user:password@platform.example/private?token=secret-query#secret-fragment"})
	adopted := host.next("adopted")
	tab := adopted["tab"].(map[string]any)["id"].(string)
	host.send(map[string]any{"type": "ui", "requestId": "take-1", "ws": ws.ID, "tab": tab, "action": "takeover", "active": true})
	if m := host.next("uiResult"); m["ok"] != true {
		t.Fatalf("takeover: %v", m)
	}
	for _, state := range []string{"inProgress", "completed"} {
		host.send(map[string]any{"type": "download", "tab": tab, "id": "d1", "name": "secret-document.txt", "state": state})
	}
	host.send(map[string]any{"type": "revoke", "token": "g_audit", "reason": "denied"})
	host.next("grantState") // wire barrier
	var timeline struct {
		Items []struct {
			ID, Type, Kind, HostID, Epoch, Tab, Origin string
		} `json:"items"`
	}
	if code := e.api("GET", "/api/activity?type=browser&ws="+ws.ID, nil, &timeline); code != http.StatusOK {
		t.Fatalf("timeline: %d", code)
	}
	if len(timeline.Items) != 4 {
		t.Fatalf("expected open/takeover/download start/complete: %+v", timeline.Items)
	}
	for _, item := range timeline.Items {
		if item.Type != "browser" || item.HostID != hostID || item.Epoch != host.epoch || item.Tab != tab || item.Origin != "https://platform.example" {
			t.Fatalf("browser identity: %+v", item)
		}
	}
	alias := filepath.Join(filepath.Dir(e.bin), "argo-cli")
	if err := os.Symlink(e.bin, alias); err != nil {
		t.Fatal(err)
	}
	call := func(args ...string) []byte {
		t.Helper()
		cmd := exec.Command(alias, append([]string{"timeline", "--type", "browser", "--workspace", ws.ID}, args...)...)
		cmd.Env = e.env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("timeline CLI: %v %s", err, out)
		}
		return out
	}
	text := call("--q", "platform.example")
	if !strings.Contains(string(text), "浏览器") || !strings.Contains(string(text), "打开页面") || !strings.Contains(string(text), "下载完成") {
		t.Fatalf("browser text output: %s", text)
	}
	var viaCLI struct{ Items []json.RawMessage }
	if err := json.Unmarshal(call("--json"), &viaCLI); err != nil || len(viaCLI.Items) != len(timeline.Items) {
		t.Fatalf("browser JSON output: %v %+v", err, viaCLI)
	}
	file := filepath.Join(e.state, "loom", "browser", "audit.json")
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"password", "/private", "secret-query", "secret-fragment", "secret-document"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("audit leaked %s", secret)
		}
	}
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("audit file mode: %v %v", info, err)
	}
}
