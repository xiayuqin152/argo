package browser

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

func TestSessionOwnerNeverMatchesUser(t *testing.T) {
	for _, tc := range []struct {
		ws, session, want string
	}{
		{"w1", "w1/run/r1", "agent:r1"},
		{"w1", "w1/terminal/term1", "terminal:term1"},
		{"w1", "w1/session/s1", "session:s1"},
		{"w1", "w1/run/", ""},
		{"w1", "w1/terminal/", ""},
		{"w1", "w1/session/", ""},
		{"w1", "w1/other/x", ""},
		{"w1", "w2/run/r1", ""},
		{"w1", "", ""},
	} {
		if got := sessionOwner(tc.ws, tc.session); got != tc.want {
			t.Errorf("sessionOwner(%q, %q) = %q, want %q", tc.ws, tc.session, got, tc.want)
		}
	}
}

func TestAgentTerminalClosedRevokesGrantsAndClearsCurrent(t *testing.T) {
	e, f := auditBrowser(t)
	userPage, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, "https://user-w1.example/", false)
	otherWSPage, _ := sessionOpenPage(t, e, f, Caller{WS: "w2", User: true}, "https://user-w2.example/", false)

	r1 := mustCaller("w1", "r1")
	r2 := mustCaller("w1", "r2")
	r1OtherWS := mustCaller("w2", "r1")

	grantUserPage(t, e, "w1", userPage.ID, "r1")
	grantUserPage(t, e, "w1", userPage.ID, "r2")
	grantUserPage(t, e, "w2", otherWSPage.ID, "r1")

	// Grant-only run: r1 has no own tabs or groups in w1, only a granted user tab.
	if _, err := e.h.Do(context.Background(), r1, Params{Op: "use", Tab: userPage.ID}); err != nil {
		t.Fatalf("r1 use granted page: %v", err)
	}
	if _, err := e.h.Do(context.Background(), r2, Params{Op: "use", Tab: userPage.ID}); err != nil {
		t.Fatalf("r2 use granted page: %v", err)
	}
	if _, err := e.h.Do(context.Background(), r1OtherWS, Params{Op: "use", Tab: otherWSPage.ID}); err != nil {
		t.Fatalf("w2/r1 use granted page: %v", err)
	}
	catalogApplied(e, f, auditHostA)
	auditBefore := len(readAudit(t, e.h))

	e.h.AgentTerminalClosed("w1", "r1")

	e.h.mu.Lock()
	gotUser := e.h.findLocked(userPage.ID)
	gotOtherWS := e.h.findLocked(otherWSPage.ID)
	curR1, hasCurR1 := e.h.state.Current["w1/run/r1"]
	curR2 := e.h.state.Current["w1/run/r2"]
	curOtherWS := e.h.state.Current["w2/run/r1"]
	revAfter := e.h.state.Revision
	var userGrants, otherWSGrants []string
	if gotUser != nil {
		userGrants = append([]string(nil), gotUser.GrantedRuns...)
	}
	if gotOtherWS != nil {
		otherWSGrants = append([]string(nil), gotOtherWS.GrantedRuns...)
	}
	e.h.mu.Unlock()

	if !slices.Equal(userGrants, []string{"r2"}) {
		t.Fatalf("w1 user page GrantedRuns = %v, want [r2]", userGrants)
	}
	if !slices.Equal(otherWSGrants, []string{"r1"}) {
		t.Fatalf("w2 user page GrantedRuns = %v, want [r1]", otherWSGrants)
	}
	if hasCurR1 {
		t.Fatalf("w1/run/r1 current leaked: %q", curR1)
	}
	if curR2 != userPage.ID || curOtherWS != otherWSPage.ID {
		t.Fatalf("unrelated current entries changed: r2=%q w2/r1=%q", curR2, curOtherWS)
	}

	// Persisted to tabs.json so a restart does not resurrect the revoked grant or current pointer.
	raw, err := os.ReadFile(filepath.Join(e.dir, "tabs.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved catalog
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if _, ok := saved.Current["w1/run/r1"]; ok {
		t.Fatal("tabs.json still retains w1/run/r1 current")
	}
	for _, tab := range saved.Tabs {
		if tab.ID == userPage.ID && !slices.Equal(tab.GrantedRuns, []string{"r2"}) {
			t.Fatalf("tabs.json user page GrantedRuns = %v, want [r2]", tab.GrantedRuns)
		}
	}

	// Subsequent commands from the ended run on the previously granted page are forbidden.
	if _, err := e.h.Do(context.Background(), r1, Params{Op: "snapshot", Tab: userPage.ID}); faultCode(err) != "forbidden" {
		t.Fatalf("ended run drove revoked user page: %v", err)
	}
	expectNoHostCommand(t, e)

	// Idempotent on repeated close calls.
	e.h.AgentTerminalClosed("w1", "r1")
	e.h.mu.Lock()
	revSecond := e.h.state.Revision
	e.h.mu.Unlock()
	if revSecond != revAfter {
		t.Fatalf("repeated AgentTerminalClosed changed revision: %d -> %d", revAfter, revSecond)
	}

	// Queued catalog audit event for the automatic revoke is recorded upon catalogApplied.
	catalogApplied(e, f, auditHostA)
	items := readAudit(t, e.h)
	foundRevoke := false
	for _, ev := range items[auditBefore:] {
		if ev.WS == "w1" && ev.Run == "r1" && ev.Tab == userPage.ID && ev.Action == "revoke" {
			foundRevoke = true
			break
		}
	}
	if !foundRevoke {
		t.Fatalf("expected revoke audit event for w1/r1/%s, got %+v", userPage.ID, items[auditBefore:])
	}
}

func TestTerminalClosedRevokesAgentGrantsAndClosesAgentTabs(t *testing.T) {
	e, f := sessionBrowser(t)
	userPage, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, "https://user.example/", false)
	agentCaller := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
	agentPage, _ := sessionOpenPage(t, e, f, agentCaller, "https://agent.example/", false)

	// Also place an ungrouped tab owned by agent:r1 to verify TerminalClosed derives
	// owner="agent:r1" (not "terminal:term1") for a group whose Session is w1/run/r1.
	e.h.mu.Lock()
	e.h.state.Tabs = append(e.h.state.Tabs, Tab{
		ID:      "t99",
		WS:      "w1",
		URL:     "https://agent-extra.example/",
		Owner:   "agent:r1",
		Created: "2026-01-01T00:00:05Z",
	})
	if e.h.state.Next <= 99 {
		e.h.state.Next = 100
	}
	e.h.state.Revision++
	if err := e.h.saveLocked(); err != nil {
		e.h.mu.Unlock()
		t.Fatal(err)
	}
	e.h.mu.Unlock()

	grantUserPage(t, e, "w1", userPage.ID, "r1")
	if _, err := e.h.Do(context.Background(), agentCaller, Params{Op: "use", Tab: userPage.ID}); err != nil {
		t.Fatalf("agentCaller use granted page: %v", err)
	}

	e.h.TerminalClosed("w1", "term1")

	e.h.mu.Lock()
	keptUser := e.h.findLocked(userPage.ID)
	closedAgent := e.h.findLocked(agentPage.ID)
	closedExtra := e.h.findLocked("t99")
	_, hasCur := e.h.state.Current["w1/run/r1"]
	var grants []string
	if keptUser != nil {
		grants = append([]string(nil), keptUser.GrantedRuns...)
	}
	e.h.mu.Unlock()

	if keptUser == nil {
		t.Fatal("user tab must not be closed by TerminalClosed")
	}
	if closedAgent != nil || closedExtra != nil {
		t.Fatalf("agent tabs were not closed: agentPage=%+v extra=%+v", closedAgent, closedExtra)
	}
	if len(grants) != 0 {
		t.Fatalf("user tab retained grant after TerminalClosed: %v", grants)
	}
	if hasCur {
		t.Fatal("w1/run/r1 current entry survived TerminalClosed")
	}
	if _, err := e.h.Do(context.Background(), agentCaller, Params{Op: "snapshot", Tab: userPage.ID}); faultCode(err) != "forbidden" {
		t.Fatalf("agent drove revoked user page after TerminalClosed: %v", err)
	}
	expectNoHostCommand(t, e)
}

func TestTerminalClosedEmptyWSCleansAllWorkspaces(t *testing.T) {
	e, f := sessionBrowser(t)
	userW1, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, "https://user-w1.example/", false)
	userW2, _ := sessionOpenPage(t, e, f, Caller{WS: "w2", User: true}, "https://user-w2.example/", false)

	ext1W1, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", Terminal: "hc-1"}, "https://hc1-w1.example/", false)
	ext1W1Takeover, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", Terminal: "hc-1"}, "https://hc1-w1-takeover.example/", true)
	ext1W2, _ := sessionOpenPage(t, e, f, Caller{WS: "w2", Terminal: "hc-1"}, "https://hc1-w2.example/", false)
	ext2W1, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", Terminal: "hc-2"}, "https://hc2-w1.example/", false)
	ext2W2, _ := sessionOpenPage(t, e, f, Caller{WS: "w2", Terminal: "hc-2"}, "https://hc2-w2.example/", false)
	runInExtW2, _ := sessionOpenPage(t, e, f, Caller{WS: "w2", Run: "r-ext", Terminal: "hc-1"}, "https://rext-w2.example/", false)
	grantUserPage(t, e, "w2", userW2.ID, "r-ext")

	// Mark one hc-1 tab taken over, add a legacy-migrated group (empty Terminal)
	// in w3, an ungrouped hc-1 tab in w4, and a Current-only entry in w5.
	e.h.mu.Lock()
	for i := range e.h.state.Tabs {
		if e.h.state.Tabs[i].ID == ext1W1Takeover.ID {
			e.h.state.Tabs[i].Takeover = true
		}
	}
	e.h.state.Groups = append(e.h.state.Groups, Group{
		ID:      "b900",
		WS:      "w3",
		Session: "w3/terminal/hc-1",
		Current: "t900",
	})
	e.h.state.Tabs = append(e.h.state.Tabs,
		Tab{ID: "t900", WS: "w3", Group: "b900", URL: "https://legacy-w3.example/", Owner: "terminal:hc-1", Created: "2026-01-01T00:00:06Z"},
		Tab{ID: "t901", WS: "w4", URL: "https://ungrouped-w4.example/", Owner: "terminal:hc-1", Created: "2026-01-01T00:00:07Z"},
	)
	e.h.state.Current["w3/terminal/hc-1"] = "t900"
	e.h.state.Current["w5/terminal/hc-1"] = "t999"
	if e.h.state.Next <= 901 {
		e.h.state.Next = 902
	}
	e.h.state.Revision++
	if err := e.h.saveLocked(); err != nil {
		e.h.mu.Unlock()
		t.Fatal(err)
	}
	e.h.mu.Unlock()

	// Empty ws cleans hc-1 across every workspace while keeping taken-over tabs,
	// user tabs, and other terminals untouched.
	e.h.TerminalClosed("", "hc-1")

	e.h.mu.Lock()
	for _, closedID := range []string{ext1W1.ID, ext1W2.ID, runInExtW2.ID, "t900", "t901"} {
		if tab := e.h.findLocked(closedID); tab != nil {
			e.h.mu.Unlock()
			t.Fatalf("tab %s leaked after TerminalClosed(\"\", \"hc-1\"): %+v", closedID, *tab)
		}
	}
	gotTakeover := e.h.findLocked(ext1W1Takeover.ID)
	gotUserW1 := e.h.findLocked(userW1.ID)
	gotUserW2 := e.h.findLocked(userW2.ID)
	gotExt2W1 := e.h.findLocked(ext2W1.ID)
	gotExt2W2 := e.h.findLocked(ext2W2.ID)
	for _, g := range e.h.state.Groups {
		if g.Terminal == "hc-1" || strings.HasSuffix(g.Session, "/terminal/hc-1") || g.Session == "w2/run/r-ext" {
			e.h.mu.Unlock()
			t.Fatalf("group leaked after TerminalClosed(\"\", \"hc-1\"): %+v", g)
		}
	}
	for _, key := range []string{"w1/terminal/hc-1", "w2/terminal/hc-1", "w2/run/r-ext", "w3/terminal/hc-1", "w4/terminal/hc-1", "w5/terminal/hc-1"} {
		if cur, ok := e.h.state.Current[key]; ok {
			e.h.mu.Unlock()
			t.Fatalf("Current[%q] = %q leaked after TerminalClosed(\"\", \"hc-1\")", key, cur)
		}
	}
	revAfter := e.h.state.Revision
	var w2Grants []string
	if gotUserW2 != nil {
		w2Grants = append([]string(nil), gotUserW2.GrantedRuns...)
	}
	e.h.mu.Unlock()

	if gotTakeover == nil || gotTakeover.Owner != "user" || gotTakeover.Takeover {
		t.Fatalf("taken-over tab should survive as user tab: %+v", gotTakeover)
	}
	if gotUserW1 == nil || gotUserW2 == nil || gotExt2W1 == nil || gotExt2W2 == nil {
		t.Fatalf("unrelated tabs were closed: u1=%v u2=%v ext2w1=%v ext2w2=%v", gotUserW1, gotUserW2, gotExt2W1, gotExt2W2)
	}
	if len(w2Grants) != 0 {
		t.Fatalf("w2 user tab retained r-ext grant: %v", w2Grants)
	}

	// Persisted to tabs.json so restart cannot resurrect leaked entries.
	raw, err := os.ReadFile(filepath.Join(e.dir, "tabs.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved catalog
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	for _, tab := range saved.Tabs {
		if tab.Owner == "terminal:hc-1" || tab.Owner == "agent:r-ext" {
			t.Fatalf("tabs.json retained leaked tab: %+v", tab)
		}
	}
	for key := range saved.Current {
		if strings.HasSuffix(key, "/terminal/hc-1") || key == "w2/run/r-ext" {
			t.Fatalf("tabs.json retained leaked Current[%q]", key)
		}
	}

	// Empty terminal is always a no-op.
	e.h.TerminalClosed("", "")
	e.h.mu.Lock()
	revNoop := e.h.state.Revision
	e.h.mu.Unlock()
	if revNoop != revAfter {
		t.Fatalf("TerminalClosed(\"\", \"\") bumped revision %d -> %d", revAfter, revNoop)
	}

	// Non-empty ws keeps single-workspace scoping: closing hc-2 in w1 leaves w2 untouched.
	e.h.TerminalClosed("w1", "hc-2")
	e.h.mu.Lock()
	stillW1 := e.h.findLocked(ext2W1.ID)
	stillW2 := e.h.findLocked(ext2W2.ID)
	_, curExt2W2 := e.h.state.Current["w2/terminal/hc-2"]
	e.h.mu.Unlock()
	if stillW1 != nil {
		t.Fatalf("w1 hc-2 tab was not closed: %+v", stillW1)
	}
	if stillW2 == nil || !curExt2W2 {
		t.Fatalf("w2 hc-2 tab/current was closed by w1-scoped TerminalClosed: tab=%v cur=%v", stillW2, curExt2W2)
	}
}
