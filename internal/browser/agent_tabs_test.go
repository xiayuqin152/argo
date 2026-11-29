package browser

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func agentTabsHub(t *testing.T) (*Hub, string) {
	t.Helper()
	dir := t.TempDir()
	h, err := New(Options{Layout: Layout{State: dir}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	h.mu.Lock()
	h.state.Tabs = []Tab{
		{ID: "t1", WS: "w1", URL: "https://a/", Owner: "agent:r1", Created: "2026-01-01T00:00:00Z"},
		{ID: "t2", WS: "w1", URL: "https://b/", Owner: "agent:r1", Takeover: true, Created: "2026-01-01T00:00:01Z"},
		{ID: "t3", WS: "w1", URL: "https://c/", Owner: "agent:r2", Created: "2026-01-01T00:00:02Z"},
		{ID: "t4", WS: "w1", URL: "https://d/", Owner: "user", Created: "2026-01-01T00:00:03Z"},
	}
	h.state.Active = map[string]string{"w1": "t2"}
	h.state.Current = map[string]string{"w1/run/r1": "t2", "w1/run/r2": "t3"}
	h.state.Next = 5
	h.state.Revision++
	if err := h.saveLocked(); err != nil {
		t.Fatal(err)
	}
	h.mu.Unlock()
	return h, dir
}

func TestAgentTerminalClosedKeepsTakenOverTabs(t *testing.T) {
	h, dir := agentTabsHub(t)
	h.AgentTerminalClosed("w1", "r1")

	h.mu.Lock()
	tabs := append([]Tab(nil), h.state.Tabs...)
	current := map[string]string{}
	for k, v := range h.state.Current {
		current[k] = v
	}
	h.mu.Unlock()

	byID := map[string]Tab{}
	for _, tab := range tabs {
		byID[tab.ID] = tab
	}
	if _, ok := byID["t1"]; ok {
		t.Fatal("t1 属于结束的 run 且未被接管，应被关闭")
	}
	if got := byID["t2"]; got.Owner != "user" || got.Takeover {
		t.Fatalf("被用户接管的 t2 应转为用户标签：%+v", got)
	}
	if _, ok := byID["t3"]; !ok {
		t.Fatal("t3 属于另一个 run，不能关闭")
	}
	if _, ok := byID["t4"]; !ok {
		t.Fatal("用户自己的 t4 不能关闭")
	}
	if _, ok := current["w1/run/r1"]; ok {
		t.Fatal("结束的 run 的 current 记录应被删除")
	}

	// Persisted: a later restart must not resurrect the closed tab.
	b, err := os.ReadFile(filepath.Join(dir, "tabs.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved catalog
	if err := json.Unmarshal(b, &saved); err != nil {
		t.Fatal(err)
	}
	for _, tab := range saved.Tabs {
		if tab.ID == "t1" {
			t.Fatal("tabs.json 仍在结束的 run 的已关闭标签")
		}
	}

	// Idempotent: the second close does nothing.
	h.mu.Lock()
	before := h.state.Revision
	h.mu.Unlock()
	h.AgentTerminalClosed("w1", "r1")
	h.mu.Lock()
	after := h.state.Revision
	h.mu.Unlock()
	if after != before {
		t.Fatalf("重复清理不应改变目录版本：%d → %d", before, after)
	}
}

func TestAgentTerminalClosedOtherWorkspaceIsUntouched(t *testing.T) {
	h, _ := agentTabsHub(t)
	h.mu.Lock()
	h.state.Tabs = append(h.state.Tabs, Tab{ID: "t5", WS: "w2", URL: "https://e/", Owner: "agent:r1", Created: "2026-01-01T00:00:04Z"})
	h.mu.Unlock()
	h.AgentTerminalClosed("w1", "r1")
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.findLocked("t5") == nil {
		t.Fatal("另一个 workspace 里的同名 run 标签不能关闭")
	}
}

// The shell's load failure reaches the caller as load_failed with its Chinese
// reason; a generic fallback would hide the cause (OR-016).
func TestLoadFailedKeepsItsCode(t *testing.T) {
	err := hostError(hostReply{Code: "load_failed", Error: "连不上 localhost:5173"})
	var f *Fault
	if !errors.As(err, &f) {
		t.Fatalf("不是 Fault：%v", err)
	}
	if f.Code != "load_failed" || f.Status != 502 || f.Exit != 1 || f.Message != "连不上 localhost:5173" {
		t.Fatalf("load_failed 被改写：%+v", f)
	}
}
