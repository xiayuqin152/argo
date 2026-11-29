package browser

import (
	"os"
	"path/filepath"
	"testing"
)

func TestA2Gen(t *testing.T) {
	out := os.Getenv("A2GEN_OUT")
	if out == "" {
		t.Skip("A2GEN_OUT unset")
	}
	l := Layout{State: filepath.Join(out, "state", "browser")}
	h, err := New(Options{Layout: l})
	if err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	h.state.Tabs = []Tab{
		{ID: "t1", WS: "ws-1", Order: 0, URL: "https://example.com/", Title: "Example", Owner: "user", Created: "2026-11-04T10:00:00Z"},
		{ID: "t2", WS: "ws-1", Order: 1, URL: "http://127.0.0.1:3000/", Title: "本地服务", Owner: "agent:20261104-100000-a1b2c3d4", Context: "c1", Created: "2026-11-04T10:01:00Z"},
	}
	h.state.Next = 3
	h.state.Active = map[string]string{"ws-1": "t1"}
	h.state.Current = map[string]string{"ws-1/c1": "t2"}
	err = h.saveLocked()
	h.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := l.SaveSettings(Settings{AgentTools: false}); err != nil {
		t.Fatal(err)
	}
}
