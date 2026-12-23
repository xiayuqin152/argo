package browser

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"loom/internal/control"
)

// Agents open fewer tabs: a request for another address moves the page the
// Agent already has, `--new` opens a page only while the Agent is under its
// tab limit, and what is moved is only ever a page the Agent opened itself and
// the user has not taken over.

func openReply(t *testing.T, e *brokerEnv, f *fakeHost, c Caller, url string, fresh bool) (map[string]any, string) {
	t.Helper()
	a, _ := json.Marshal(map[string]any{"url": url, "new": fresh})
	ch := e.doAsync(c, Params{Op: "open", Args: a})
	m := f.nextCommand()
	if m.Op != "open" && m.Op != "goto" {
		t.Fatalf("unexpected command: %+v", m)
	}
	replySessionPage(f, m)
	r := <-ch
	if r.err != nil {
		t.Fatal(r.err)
	}
	return r.v.(map[string]any), m.Op
}

func ownTabs(e *brokerEnv, c Caller) []Tab {
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	var out []Tab
	g := e.h.callerGroupLocked(c)
	for _, t := range e.h.state.Tabs {
		if g != nil && t.Group == g.ID {
			out = append(out, t)
		}
	}
	return out
}

func tabURL(e *brokerEnv, id string) string {
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	return e.h.findLocked(id).URL
}

// Five different addresses opened as new pages leave three tabs: the first
// three open, then each moves the page used longest ago, and the reply says so.
func TestAgentNewPagesStopAtTheTabLimit(t *testing.T) {
	e, f := sessionBrowser(t)
	c := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
	var ids []string
	for i, url := range []string{"https://a/1", "https://a/2", "https://a/3"} {
		reply, op := openReply(t, e, f, c, url, true)
		if op != "open" || reply["reason"] != nil {
			t.Fatalf("page %d under the limit: op=%s reply=%v", i, op, reply)
		}
		ids = append(ids, reply["tab"].(Tab).ID)
		time.Sleep(2 * time.Millisecond)
	}
	// The Agent used the first page last: the second is now the one used longest ago.
	if _, err := e.h.Do(context.Background(), c, Params{Op: "use", Tab: ids[0]}); err != nil {
		t.Fatal(err)
	}
	reply, op := openReply(t, e, f, c, "https://a/4", true)
	moved := reply["tab"].(Tab).ID
	if op != "goto" || moved != ids[1] || reply["reused"] != true || reply["reason"] != "tab_limit" || reply["limit"] != DefaultTabLimit {
		t.Fatalf("fourth page: op=%s reply=%v, want %s moved with reason tab_limit", op, reply, ids[1])
	}
	time.Sleep(2 * time.Millisecond)
	reply, op = openReply(t, e, f, c, "https://a/5", true)
	if op != "goto" || reply["reason"] != "tab_limit" || reply["tab"].(Tab).ID != ids[2] {
		t.Fatalf("fifth page: op=%s reply=%v, want %s moved", op, reply, ids[2])
	}
	own := ownTabs(e, c)
	if len(own) != DefaultTabLimit {
		t.Fatalf("%d tabs after five addresses, want %d: %+v", len(own), DefaultTabLimit, own)
	}
	if got := tabURL(e, ids[1]); got != "https://a/4" {
		t.Fatalf("the moved page shows %s", got)
	}
}

// Without --new an Agent never adds pages: every address goes into the page it
// is on.
func TestAgentOpenWithoutNewKeepsOnePage(t *testing.T) {
	e, f := sessionBrowser(t)
	c := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
	first, op := openReply(t, e, f, c, "https://b/1", false)
	if op != "open" {
		t.Fatalf("first op %s", op)
	}
	for i := 2; i <= 5; i++ {
		reply, op := openReply(t, e, f, c, "https://b/"+string(rune('0'+i)), false)
		if op != "goto" || reply["tab"].(Tab).ID != first["tab"].(Tab).ID || reply["reason"] != nil {
			t.Fatalf("open %d: op=%s reply=%v", i, op, reply)
		}
	}
	if n := len(ownTabs(e, c)); n != 1 {
		t.Fatalf("%d tabs, want 1", n)
	}
}

// A group whose current page is gone moves its most recently used page rather
// than opening another one.
func TestAgentOpenWithoutCurrentPageMovesItsMostRecentPage(t *testing.T) {
	e, f := sessionBrowser(t)
	c := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
	a, _ := openReply(t, e, f, c, "https://c/1", true)
	time.Sleep(2 * time.Millisecond)
	b, _ := openReply(t, e, f, c, "https://c/2", true)
	e.h.mu.Lock()
	e.h.callerGroupLocked(c).Current = ""
	e.h.mu.Unlock()
	reply, op := openReply(t, e, f, c, "https://c/3", false)
	if op != "goto" || reply["tab"].(Tab).ID != b["tab"].(Tab).ID || len(ownTabs(e, c)) != 2 {
		t.Fatalf("op=%s reply=%v a=%v", op, reply, a["tab"])
	}
}

// The limit moves only the Agent's own pages: a page the user took over, the
// user's pages, a page handed to the Agent and another Agent's pages stay as
// they are, and none of them counts against the limit.
func TestTabLimitNeverTouchesPagesThatAreNotTheAgentsOwn(t *testing.T) {
	e, f := sessionBrowser(t)
	c := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
	other := mustCaller("w1", "r2")
	userPage, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, "https://user/", false)
	grantUserPage(t, e, "w1", userPage.ID, "r1")
	var otherIDs []string
	for _, u := range []string{"https://o/1", "https://o/2", "https://o/3"} {
		tab, _ := sessionOpenPage(t, e, f, other, u, true)
		otherIDs = append(otherIDs, tab.ID)
	}
	// Another Agent being at its limit does not limit this one.
	var own []string
	for _, u := range []string{"https://m/1", "https://m/2", "https://m/3"} {
		reply, op := openReply(t, e, f, c, u, true)
		if op != "open" {
			t.Fatalf("%s: op=%s", u, op)
		}
		own = append(own, reply["tab"].(Tab).ID)
		time.Sleep(2 * time.Millisecond)
	}
	// The user takes the page used longest ago: it neither counts nor moves.
	e.h.mu.Lock()
	e.h.findLocked(own[0]).Takeover = true
	e.h.mu.Unlock()
	reply, op := openReply(t, e, f, c, "https://m/4", true)
	if op != "open" {
		t.Fatalf("with one page taken over only two count: op=%s reply=%v", op, reply)
	}
	fourth := reply["tab"].(Tab).ID
	time.Sleep(2 * time.Millisecond)
	reply, op = openReply(t, e, f, c, "https://m/5", true)
	moved := reply["tab"].(Tab).ID
	if op != "goto" || reply["reason"] != "tab_limit" || moved != own[1] {
		t.Fatalf("at the limit the oldest page that is not taken over moves: op=%s reply=%v", op, reply)
	}
	if tabURL(e, own[0]) != "https://m/1" {
		t.Fatalf("the page the user took over moved to %s", tabURL(e, own[0]))
	}
	if tabURL(e, fourth) != "https://m/4" || tabURL(e, own[2]) != "https://m/3" {
		t.Fatalf("pages that were not the oldest moved: %s %s", tabURL(e, fourth), tabURL(e, own[2]))
	}
	if tabURL(e, userPage.ID) != "https://user/" {
		t.Fatalf("the user's page moved to %s", tabURL(e, userPage.ID))
	}
	for i, id := range otherIDs {
		if want := []string{"https://o/1", "https://o/2", "https://o/3"}[i]; tabURL(e, id) != want {
			t.Fatalf("another Agent's page %s moved to %s", id, tabURL(e, id))
		}
	}
}

// The limit is the setting, between 1 and MaxTabLimit.
func TestTabLimitFollowsTheSetting(t *testing.T) {
	e, f := sessionBrowser(t)
	c := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
	e.h.opts.TabLimit = func() int { return 1 }
	openReply(t, e, f, c, "https://s/1", true)
	reply, op := openReply(t, e, f, c, "https://s/2", true)
	if op != "goto" || reply["reason"] != "tab_limit" || reply["limit"] != 1 || len(ownTabs(e, c)) != 1 {
		t.Fatalf("limit 1: op=%s reply=%v", op, reply)
	}
	for _, tc := range []struct{ set, want int }{{0, DefaultTabLimit}, {-4, DefaultTabLimit}, {7, 7}, {500, MaxTabLimit}} {
		e.h.opts.TabLimit = func() int { return tc.set }
		if got := e.h.tabLimit(); got != tc.want {
			t.Fatalf("setting %d → limit %d, want %d", tc.set, got, tc.want)
		}
	}
}

// A user's own `open --new` is not limited.
func TestTabLimitDoesNotApplyToTheUser(t *testing.T) {
	e, f := sessionBrowser(t)
	u := Caller{WS: "w1", User: true}
	for i := 1; i <= 5; i++ {
		reply, op := openReply(t, e, f, u, "https://u/"+string(rune('0'+i)), true)
		if op != "open" || reply["reason"] != nil {
			t.Fatalf("user page %d: op=%s reply=%v", i, op, reply)
		}
	}
}

// `ui url` asks the hub for the page to move: the current page by default, a
// new tab with --new until the limit, then the least recently used; never for a
// caller that is not an Agent, without the Mac's authorization, or when every
// page of the Agent is the user's right now.
func TestNavTargetForUIURL(t *testing.T) {
	e, f := sessionBrowser(t)
	req := control.Request{Run: "r1", Terminal: "term1"}
	c := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
	// The user has pages in the workspace: no `ui url` of anyone moves them.
	user, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, "https://user-page/", false)
	if tab, why := e.h.NavTarget(req, "w1", false); tab != "" || why != "" {
		t.Fatalf("a caller without a page: %s %s", tab, why)
	}
	if tab, _ := e.h.NavTarget(control.Request{}, "w1", false); tab != "" {
		t.Fatalf("a caller that is not an Agent was offered %s (the user's page is %s)", tab, user.ID)
	}
	first, _ := openReply(t, e, f, c, "https://n/1", true)
	id1 := first["tab"].(Tab).ID
	if tab, why := e.h.NavTarget(req, "w1", false); tab != id1 || why != "current_page" {
		t.Fatalf("default: %s %s", tab, why)
	}
	if tab, why := e.h.NavTarget(req, "w1", true); tab != "" || why != "" {
		t.Fatalf("--new under the limit opens a tab: %s %s", tab, why)
	}
	time.Sleep(2 * time.Millisecond)
	openReply(t, e, f, c, "https://n/2", true)
	time.Sleep(2 * time.Millisecond)
	openReply(t, e, f, c, "https://n/3", true)
	if tab, why := e.h.NavTarget(req, "w1", true); tab != id1 || why != "tab_limit" {
		t.Fatalf("--new at the limit: %s %s, want %s", tab, why, id1)
	}
	// The current page wins over the most recently used one: a read of another
	// page of the Agent's does not change where a link goes.
	e.h.mu.Lock()
	cur := e.h.callerGroupLocked(c).Current
	e.h.mu.Unlock()
	time.Sleep(2 * time.Millisecond)
	snap := e.doAsync(c, Params{Op: "snapshot", Tab: id1})
	if m := f.nextCommand(); m.Op != "snapshot" {
		t.Fatalf("command %+v", m)
	} else {
		f.reply(f.commandID(m), map[string]any{"snapshot": "x", "lines": 1, "total": 1})
	}
	<-snap
	if tab, why := e.h.NavTarget(req, "w1", false); tab != cur || tab == id1 || why != "current_page" {
		t.Fatalf("default after using %s: %s %s, want the current page %s", id1, tab, why, cur)
	}
	// A page the user took over is skipped, also as the current page.
	e.h.mu.Lock()
	e.h.findLocked(id1).Takeover = true
	cur = e.h.callerGroupLocked(c).Current
	e.h.mu.Unlock()
	if tab, why := e.h.NavTarget(req, "w1", false); tab == id1 || tab == "" || why != "current_page" {
		t.Fatalf("default with a taken-over page: %s %s (current %s)", tab, why, cur)
	}
	// Callers that are not Agents, and another workspace's, get nothing.
	if tab, _ := e.h.NavTarget(control.Request{}, "w1", false); tab != "" {
		t.Fatalf("a caller that is not an Agent: %s", tab)
	}
	if tab, _ := e.h.NavTarget(control.Request{Run: "r2"}, "w1", false); tab != "" {
		t.Fatalf("another Agent: %s", tab)
	}
	// No authorization from the Mac: nothing can be navigated, the link opens a tab.
	e.h.mu.Lock()
	e.h.host.grant = nil
	e.h.mu.Unlock()
	if tab, _ := e.h.NavTarget(req, "w1", false); tab != "" {
		t.Fatalf("without the Mac's authorization: %s", tab)
	}
}

// NavigateURL moves the page, shows it and tells the window that asked (claim);
// a page that is not the caller's is refused before the Mac is asked.
func TestNavigateURLMovesTheCallersPageAndAnnouncesIt(t *testing.T) {
	e, f := sessionBrowser(t)
	req := control.Request{Run: "r1", Terminal: "term1"}
	c := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
	reply, _ := openReply(t, e, f, c, "https://v/1", true)
	id := reply["tab"].(Tab).ID
	user, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, "https://user/", false)
	win := e.window(t)
	win.Subscribe("browser", "w1", nil)
	win.NextData("browser", "tabs", 5*time.Second)

	done := make(chan error, 1)
	var nav any
	go func() {
		var err error
		nav, err = e.h.NavigateURL(context.Background(), req, "w1", id, "https://v/2", "ctoken", reasonCurrentPage)
		done <- err
	}()
	m := f.nextCommand()
	if m.Op != "goto" || messageTabID(m.Tab) != id || m.Args["url"] != "https://v/2" {
		t.Fatalf("host command %+v", m)
	}
	replySessionPage(f, m)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if nav == nil {
		t.Fatal("no navigation result")
	}
	if tabURL(e, id) != "https://v/2" {
		t.Fatalf("page shows %s", tabURL(e, id))
	}
	var act map[string]any
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); {
		act = decodeActivity(t, win.NextData("browser", "browserActivity", 5*time.Second).Data)
		if act["op"] == "open" {
			break
		}
	}
	if act["claim"] != "ctoken" || act["tab"] != id {
		t.Fatalf("activity %v", act)
	}
	e.h.mu.Lock()
	active := e.h.state.Active["w1"]
	e.h.mu.Unlock()
	if active != id {
		t.Fatalf("the moved page is not the one shown: %s", active)
	}
	if _, err := e.h.NavigateURL(context.Background(), req, "w1", user.ID, "https://v/3", "", reasonCurrentPage); faultCode(err) != "tab_not_found" {
		t.Fatalf("a page that is not the caller's: %v", err)
	}
	expectNoHostCommand(t, e)
}

// The saved setting (PUT /api/browser/settings) is what the Hub enforces.
func TestTabLimitReadsTheSavedSetting(t *testing.T) {
	e, f := sessionBrowser(t)
	c := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
	if err := e.h.layout.SaveSettings(Settings{AgentTools: true, AgentTabLimit: 2}); err != nil {
		t.Fatal(err)
	}
	openReply(t, e, f, c, "https://l/1", true)
	time.Sleep(2 * time.Millisecond)
	openReply(t, e, f, c, "https://l/2", true)
	reply, op := openReply(t, e, f, c, "https://l/3", true)
	if op != "goto" || reply["reason"] != "tab_limit" || reply["limit"] != 2 || len(ownTabs(e, c)) != 2 {
		t.Fatalf("saved limit 2: op=%s reply=%v", op, reply)
	}
}

// A page in the Agent's own browser tab that is not the Agent's (the user made
// it there) and a page that waits for the user are never counted or moved.
func TestTabLimitSkipsUserPagesInTheAgentsTabAndPagesWaitingForTheUser(t *testing.T) {
	e, f := sessionBrowser(t)
	c := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
	var ids []string
	for _, u := range []string{"https://p/1", "https://p/2", "https://p/3"} {
		reply, _ := openReply(t, e, f, c, u, true)
		ids = append(ids, reply["tab"].(Tab).ID)
		time.Sleep(2 * time.Millisecond)
	}
	e.h.mu.Lock()
	e.h.findLocked(ids[0]).Owner = "user" // the user's page in the Agent's pane
	e.h.mu.Unlock()
	reply, op := openReply(t, e, f, c, "https://p/4", true)
	if op != "open" {
		t.Fatalf("a user page does not count: op=%s reply=%v", op, reply)
	}
	fourth := reply["tab"].(Tab).ID
	time.Sleep(2 * time.Millisecond)
	e.h.mu.Lock()
	if e.h.asks == nil {
		e.h.asks = map[string]bool{}
	}
	e.h.asks[ids[1]] = true // the Agent asked the user something on this page
	e.h.mu.Unlock()
	reply, op = openReply(t, e, f, c, "https://p/5", true)
	// ids[1] waits for the user and ids[0] is the user's: the oldest other is ids[2].
	if op != "open" {
		t.Fatalf("a page waiting for the user does not count: op=%s reply=%v", op, reply)
	}
	fifth := reply["tab"].(Tab).ID
	reply, op = openReply(t, e, f, c, "https://p/6", true)
	if op != "goto" || reply["tab"].(Tab).ID != ids[2] || reply["reason"] != "tab_limit" {
		t.Fatalf("at the limit: op=%s reply=%v, want %s", op, reply, ids[2])
	}
	if tabURL(e, ids[0]) != "https://p/1" || tabURL(e, ids[1]) != "https://p/2" || tabURL(e, fourth) != "https://p/4" || tabURL(e, fifth) != "https://p/5" {
		t.Fatal("a page that must not move was moved")
	}
}

func openReplyTab(t *testing.T, e *brokerEnv, f *fakeHost, c Caller, tab, url string, args map[string]any) (map[string]any, string) {
	t.Helper()
	payload := map[string]any{"url": url}
	for k, v := range args {
		payload[k] = v
	}
	a, _ := json.Marshal(payload)
	ch := e.doAsync(c, Params{Op: "open", Tab: tab, Args: a})
	m := f.nextCommand()
	if m.Op != "open" && m.Op != "goto" {
		t.Fatalf("unexpected command: %+v", m)
	}
	replySessionPage(f, m)
	r := <-ch
	if r.err != nil {
		t.Fatal(r.err)
	}
	return r.v.(map[string]any), m.Op
}

func TestAgentExplicitTabWithNewRespectsTabLimit(t *testing.T) {
	e, f := sessionBrowser(t)
	c := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
	var ids []string
	for _, u := range []string{"https://ex/1", "https://ex/2", "https://ex/3"} {
		reply, op := openReply(t, e, f, c, u, true)
		if op != "open" {
			t.Fatalf("under limit op=%s", op)
		}
		ids = append(ids, reply["tab"].(Tab).ID)
		time.Sleep(2 * time.Millisecond)
	}
	// Use ids[0] so ids[1] is the least recently used page.
	if _, err := e.h.Do(context.Background(), c, Params{Op: "use", Tab: ids[0]}); err != nil {
		t.Fatal(err)
	}

	// Combining explicit --tab with --new (or --new-tab) must still enforce TabLimit.
	reply, op := openReplyTab(t, e, f, c, ids[0], "https://ex/4", map[string]any{"new": true})
	if op != "goto" || reply["tab"].(Tab).ID != ids[1] || reply["reused"] != true || reply["reason"] != "tab_limit" || reply["limit"] != DefaultTabLimit {
		t.Fatalf("explicit --tab + --new bypassed limit: op=%s reply=%v, want LRU %s", op, reply, ids[1])
	}
	time.Sleep(2 * time.Millisecond)
	reply, op = openReplyTab(t, e, f, c, ids[0], "https://ex/5", map[string]any{"newTab": true})
	if op != "goto" || reply["tab"].(Tab).ID != ids[2] || reply["reused"] != true || reply["reason"] != "tab_limit" {
		t.Fatalf("explicit --tab + --newTab bypassed limit: op=%s reply=%v, want LRU %s", op, reply, ids[2])
	}
	if n := len(ownTabs(e, c)); n != DefaultTabLimit {
		t.Fatalf("own tabs = %d, want %d", n, DefaultTabLimit)
	}

	// Explicit --tab WITHOUT --new still navigates that exact tab directly.
	reply, op = openReplyTab(t, e, f, c, ids[0], "https://ex/explicit", nil)
	if op != "goto" || reply["tab"].(Tab).ID != ids[0] || reply["reason"] != nil {
		t.Fatalf("explicit --tab without --new: op=%s reply=%v", op, reply)
	}

	// Unauthorized foreign explicit --tab with --new is still refused before open.
	other := Caller{WS: "w1", Run: "r2", Terminal: "term2"}
	otherReply, _ := openReply(t, e, f, other, "https://other/1", true)
	foreignID := otherReply["tab"].(Tab).ID
	raw, _ := json.Marshal(map[string]any{"url": "https://ex/foreign", "new": true})
	if _, err := e.h.Do(context.Background(), c, Params{Op: "open", Tab: foreignID, Args: raw}); faultCode(err) != "forbidden" {
		t.Fatalf("foreign --tab + --new err = %v, want forbidden", err)
	}

	// Nonexistent explicit --tab with --new still returns tab_not_found.
	if _, err := e.h.Do(context.Background(), c, Params{Op: "open", Tab: "t999", Args: raw}); faultCode(err) != "tab_not_found" {
		t.Fatalf("missing --tab + --new err = %v, want tab_not_found", err)
	}

	// User callers remain exempt from TabLimit even with explicit --tab + --new.
	user := Caller{WS: "w1", User: true}
	var userTab string
	for i := 1; i <= DefaultTabLimit+1; i++ {
		r, op := openReplyTab(t, e, f, user, userTab, "https://user/"+string(rune('0'+i)), map[string]any{"new": true})
		if op != "open" {
			t.Fatalf("user caller limited on tab %d: op=%s reply=%v", i, op, r)
		}
		userTab = r["tab"].(Tab).ID
	}

	// If the tab_limit-selected own page is closed mid-goto, open reports tab_not_found (not foreign_page).
	if _, err := e.h.Do(context.Background(), c, Params{Op: "use", Tab: ids[2]}); err != nil {
		t.Fatal(err)
	}
	rawMid, _ := json.Marshal(map[string]any{"url": "https://ex/mid-close", "new": true})
	ch := e.doAsync(c, Params{Op: "open", Tab: ids[2], Args: rawMid})
	cmd := f.nextCommand()
	if cmd.Op != "goto" {
		t.Fatalf("expected goto for tab_limit reuse, got %+v", cmd)
	}
	movedID := messageTabID(cmd.Tab)
	e.h.mu.Lock()
	otherGroup := e.h.callerGroupLocked(other).ID
	for i := range e.h.state.Tabs {
		if e.h.state.Tabs[i].ID == movedID {
			e.h.state.Tabs[i].Group = otherGroup // simulate ownership change right as goto replies
		}
	}
	e.h.mu.Unlock()
	// Reply directly (without an intervening state frame) so goto returns into
	// open()'s post-goto ownership check, exercising explicitTab == false.
	f.reply(f.commandID(cmd), map[string]any{"page": map[string]any{"url": "https://ex/mid-close", "title": "Moved"}})
	res := <-ch
	if faultCode(res.err) != "tab_not_found" {
		t.Fatalf("mid-goto ownership loss after tab_limit rewrite err = %v, want tab_not_found", res.err)
	}
}
