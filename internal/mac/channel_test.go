package mac

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"loom/internal/channel"
	"loom/internal/control"
)

// Exercise the real control -> channel -> Mac hub path, including the
// caller used by the shell's audit log and rollback after permission denial.
func TestChannelHostRequestsPreserveSpecCallerAndDenial(t *testing.T) {
	e := newEnv(t)
	fh := e.host(func(r request) map[string]any {
		if r.Op == "channel.open" && r.Args["name"] == "denied" {
			return map[string]any{"error": "端口通道已关闭", "code": "off"}
		}
		return map[string]any{"result": map[string]any{}, "effect": "L0"}
	})
	dir, err := os.MkdirTemp("", "lca")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("XDG_STATE_HOME", dir)
	m, err := channel.New(channel.Options{Dir: filepath.Join(dir, "channels"), Mac: e.hub})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	cs := control.NewServer()
	m.RegisterControl(cs)
	path, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.Listen(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	t.Setenv("LOOM_RUN_ID", "channel-agent")
	t.Setenv("LOOM_TERMINAL_ID", "channel-terminal")
	ctx := context.Background()
	if err := control.Call(ctx, "channel.open", channel.OpenParams{Name: "web", FromMac: "localhost:3000"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := control.Call(ctx, "channel.close", map[string]string{"name": "web"}, nil); err != nil {
		t.Fatal(err)
	}
	err = control.Call(ctx, "channel.open", channel.OpenParams{Name: "denied", FromMac: "127.0.0.1:3001"}, nil)
	if control.ExitCode(err) != control.CodeDisconnected {
		t.Fatalf("denied open: %v (exit %d)", err, control.ExitCode(err))
	}
	if len(m.List()) != 0 {
		t.Fatalf("closed or denied channels retained: %+v", m.List())
	}
	deniedSocket, err := m.SocketPath("denied")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(deniedSocket); !os.IsNotExist(err) {
		t.Fatalf("denied channel socket retained: %v", err)
	}
	got := fh.requests()
	if len(got) != 4 {
		t.Fatalf("host requests: %+v", got)
	}
	for _, r := range got {
		if r.Caller != (Caller{Run: "channel-agent", Terminal: "channel-terminal"}) {
			t.Fatalf("%s lost audit caller: %+v", r.Op, r.Caller)
		}
	}
	if got[0].Op != "channel.open" || got[0].Args["kind"] != "from-mac" || got[0].Args["target"] != "localhost:3000" || got[0].Args["name"] != "web" {
		t.Fatalf("open Spec: %+v", got[0])
	}
	if got[3].Op != "channel.close" || got[3].Args["name"] != "denied" {
		t.Fatalf("failed open rollback missing: %+v", got[3])
	}
	if got[1].Op != "channel.close" || got[1].Args["name"] != "web" {
		t.Fatalf("close name: %+v", got[1])
	}
	if err := e.hub.Request(ctx, "channel.close", map[string]string{"name": "background"}); err != nil {
		t.Fatal(err)
	}
	got = fh.requests()
	if got[len(got)-1].Caller != (Caller{}) {
		t.Fatal("background work inherited a previous request's caller")
	}
}
