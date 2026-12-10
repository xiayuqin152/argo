package browser

import (
	"context"
	"encoding/json"
	"testing"
)

// Regression test for Bug #12: activating a user-granted tab while an Agent
// owns its own browser group sets state.Current[session] to the granted tab in
// the user's group. Restarting loomd must not overwrite the Agent group's
// Current with that foreign tab or quarantine/wipe tabs.json.
func TestGrantedTabActivationSurvivesCatalogReload(t *testing.T) {
	e, f := sessionBrowser(t)
	user := Caller{WS: "w1", User: true}
	agent := mustCaller("w1", "run1")

	userTab, _ := sessionOpenPage(t, e, f, user, "https://user-granted.test/", false)
	agentTab, _ := sessionOpenPage(t, e, f, agent, "https://agent-own.test/", false)
	if userTab.Group == agentTab.Group {
		t.Fatalf("fixture: expected distinct groups, got %q", userTab.Group)
	}
	grantUserPage(t, e, "w1", userTab.ID, "run1")

	// 1. Agent activates the granted tab with `use`.
	if _, err := e.h.Do(context.Background(), agent, Params{Op: "use", Tab: userTab.ID}); err != nil {
		t.Fatalf("agent use granted tab: %v", err)
	}

	assertReloadClean := func(label, wantGroupCurrent string, wantTabs int) {
		t.Helper()
		h2, err := New(Options{Layout: Layout{State: e.dir}, Workspace: func(string) error { return nil }})
		if err != nil {
			t.Fatalf("%s: New failed: %v", label, err)
		}
		defer h2.Close()
		if w := h2.StartupWarning(); w != nil {
			t.Fatalf("%s: catalog was quarantined on reload: %+v", label, w)
		}
		h2.mu.Lock()
		defer h2.mu.Unlock()
		if len(h2.state.Tabs) != wantTabs {
			t.Fatalf("%s: tabs=%d, want %d", label, len(h2.state.Tabs), wantTabs)
		}
		if got := h2.state.Current[agent.key()]; got != userTab.ID {
			t.Fatalf("%s: state.Current[%s]=%q, want %q", label, agent.key(), got, userTab.ID)
		}
		g := h2.groupLocked(agentTab.Group)
		if g == nil {
			t.Fatalf("%s: agent group %s missing after reload", label, agentTab.Group)
		}
		if g.Current != wantGroupCurrent {
			t.Fatalf("%s: agent group Current=%q, want %q", label, g.Current, wantGroupCurrent)
		}
	}

	assertReloadClean("after use", agentTab.ID, 2)

	// 2. Agent opens the granted tab's URL (reusing the granted tab).
	openArgs, _ := json.Marshal(map[string]any{"url": "https://user-granted.test/"})
	if _, err := e.h.Do(context.Background(), agent, Params{Op: "open", Args: openArgs}); err != nil {
		t.Fatalf("agent open reusing granted tab: %v", err)
	}
	assertReloadClean("after open reuse", agentTab.ID, 2)

	// 3. Agent closes its own tab, leaving its group with Current == "" while
	// state.Current[session] still points at the user-granted tab.
	ch := e.doAsync(agent, Params{Op: "close", Tab: agentTab.ID})
	msg := f.nextCommand()
	if msg.Op != "close" || messageTabID(msg.Tab) != agentTab.ID {
		t.Fatalf("unexpected close command: %+v", msg)
	}
	f.reply(f.commandID(msg), map[string]any{"closed": true})
	if r := <-ch; r.err != nil {
		t.Fatalf("close agent own tab: %v", r.err)
	}
	assertReloadClean("after closing own tab", "", 1)
}
