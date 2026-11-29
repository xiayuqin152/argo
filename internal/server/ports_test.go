package server

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"loom/internal/ports"
	"loom/internal/testisolate"
	"loom/internal/userscope"
)

func TestWorkspacePortsListsOnlyThisWorkspaceAndIsExplicit(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	dir := filepath.Join(e.home, "ports-project")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var ws wsView
	e.createProject("ports", []string{dir}, &ws)

	if w := e.do(http.MethodGet, "/api/workspaces/missing/ports", nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown workspace: %d %s", w.Code, w.Body)
	}
	var view workspacePortsView
	e.api(http.MethodGet, "/api/workspaces/"+ws.ID+"/ports", nil, &view)
	if view.Ports == nil || len(view.Ports) != 0 {
		t.Fatalf("empty workspace ports: %#v", view)
	}
	// BG228-01: the kernel :0 range rides along, read from the real kernel.
	if want, ok := ports.EphemeralRange(); !ok || view.Ephemeral == nil || *view.Ephemeral != want {
		t.Fatalf("ephemeral range: got %#v, kernel %v %v", view.Ephemeral, want, ok)
	}
}

// FT57-03: a listener that no terminal's process tree reaches (setsid, its
// parent gone) is listed under unowned (?unowned=1, the open popover), port
// and process name only, where this host has no systemd user scopes to find
// its terminal by; where it has them, the field is absent.
func TestWorkspacePortsListsUnownedWithoutScopes(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	dir := filepath.Join(e.home, "p")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var ws wsView
	e.createProject("p", []string{dir}, &ws)
	out := filepath.Join(dir, "bg")
	// The API sorts and caps unowned ports at 50. Reserve a low test port so
	// unrelated ephemeral listeners from parallel packages cannot hide ours.
	listener, port := testisolate.Listener(t, nil)
	defer listener.Close()
	socket, err := listener.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	bg := exec.Command("setsid", "-f", "python3", "-c", `import os,socket,sys,time
s=socket.socket(fileno=3);s.listen()
open(sys.argv[1]+'.tmp','w').write('%d %d'%(os.getpid(),s.getsockname()[1]));os.rename(sys.argv[1]+'.tmp',sys.argv[1]);time.sleep(60)`, out)
	bg.ExtraFiles = []*os.File{socket}
	if err := bg.Run(); err != nil { // no pipes: setsid -f returns at once
		t.Fatal(err)
	}
	// The child has inherited the socket; only it should own the listener.
	socket.Close()
	listener.Close()
	var pid, reportedPort int
	for deadline := time.Now().Add(10 * time.Second); reportedPort == 0; time.Sleep(20 * time.Millisecond) {
		b, _ := os.ReadFile(out)
		fmt.Sscan(string(b), &pid, &reportedPort)
		if time.Now().After(deadline) {
			t.Fatal("background listener did not start")
		}
	}
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	if reportedPort != port {
		t.Fatalf("background listener port %d, reserved %d", reportedPort, port)
	}
	var idle workspacePortsView
	e.api(http.MethodGet, "/api/workspaces/"+ws.ID+"/ports", nil, &idle)
	if idle.Unowned != nil {
		t.Fatalf("unowned without ?unowned=1: %+v", idle.Unowned)
	}
	var raw map[string]json.RawMessage
	e.api(http.MethodGet, "/api/workspaces/"+ws.ID+"/ports?unowned=1", nil, &raw)
	var unowned []map[string]any
	json.Unmarshal(raw["unowned"], &unowned)
	listed := false
	for _, u := range unowned {
		if u["port"] == float64(port) {
			_, hasPID := u["pid"]
			listed = u["process"] == "python3" && !hasPID
		}
	}
	if scoped := userscope.Unavailable() == ""; listed == scoped || scoped && raw["unowned"] != nil {
		t.Fatalf("scopes %v: :%d listed %v in %s", scoped, port, listed, raw["unowned"])
	}
}
