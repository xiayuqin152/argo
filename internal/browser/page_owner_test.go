package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"loom/internal/auth"
)

// expectNoHostCommand asserts the Mac host was never asked to drive a page: a
// sent command would still be waiting for its reply in host.pending.
func expectNoHostCommand(t *testing.T, e *brokerEnv) {
	t.Helper()
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	if hs := e.h.host; hs != nil && len(hs.pending) != 0 {
		t.Fatalf("a refused page command reached the Mac host: %d pending", len(hs.pending))
	}
}

// TestAgentCannotOperateAnotherSessionsPage is report #1: explicit --tab ids
// and use must not reach another session's pages, because a page command used
// to check only the workspace.
func TestAgentCannotOperateAnotherSessionsPage(t *testing.T) {
	e, f := sessionBrowser(t)
	ca, cb := mustCaller("w1", "a"), mustCaller("w1", "b")
	ta, _ := sessionOpenPage(t, e, f, ca, "https://agent-a/", false)
	tb, _ := sessionOpenPage(t, e, f, cb, "https://agent-b/", false)
	if ta.Group == tb.Group {
		t.Fatalf("fixture: groups shared: %+v %+v", ta, tb)
	}
	args, _ := json.Marshal(map[string]any{"url": "https://hijacked-by-a/"})
	for _, p := range []Params{
		{Op: "goto", Tab: tb.ID, Args: args},
		{Op: "snapshot", Tab: tb.ID},
		{Op: "use", Tab: tb.ID},
		{Op: "close", Tab: tb.ID},
	} {
		_, err := e.h.Do(context.Background(), ca, p)
		if faultCode(err) != "forbidden" || !strings.Contains(err.Error(), "别的会话或用户") {
			t.Fatalf("%s on another session's page: %v", p.Op, err)
		}
	}
	expectNoHostCommand(t, e)
	e.h.mu.Lock()
	got, cur := *e.h.findLocked(tb.ID), e.h.state.Current[ca.key()]
	e.h.mu.Unlock()
	if got.URL != "https://agent-b/" || got.Group != tb.Group || got.Title != "Page https://agent-b/" {
		t.Fatalf("foreign page changed: %+v", got)
	}
	if cur != ta.ID {
		t.Fatalf("refused use changed the caller's current page: %q", cur)
	}
	// The Agent's own page is still driven normally.
	ch := e.doAsync(ca, Params{Op: "goto", Tab: ta.ID, Args: args})
	m := f.nextCommand()
	if m.Op != "goto" || messageTabID(m.Tab) != ta.ID {
		t.Fatalf("own page command: %+v", m)
	}
	replySessionPage(f, m)
	if r := <-ch; r.err != nil {
		t.Fatal(r.err)
	}
}

// TestAgentWithoutGroupCannotUseUserPage is report #1's second half: use used
// to skip the ownership check entirely when the caller had no group yet, so a
// fresh Agent could adopt the user's page as its current page.
func TestAgentWithoutGroupCannotUseUserPage(t *testing.T) {
	e, f := sessionBrowser(t)
	user, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, "https://user-page/", false)
	fresh := mustCaller("w1", "fresh")
	if _, err := e.h.Do(context.Background(), fresh, Params{Op: "use", Tab: user.ID}); faultCode(err) != "forbidden" {
		t.Fatalf("fresh Agent used the user's page: %v", err)
	}
	e.h.mu.Lock()
	cur := e.h.state.Current[fresh.key()]
	e.h.mu.Unlock()
	if cur != "" {
		t.Fatalf("refused use still set current=%q", cur)
	}
	args, _ := json.Marshal(map[string]any{"url": "https://hijacked-by-fresh/"})
	if _, err := e.h.Do(context.Background(), fresh, Params{Op: "goto", Tab: user.ID, Args: args}); faultCode(err) != "forbidden" {
		t.Fatalf("fresh Agent drove the user's page: %v", err)
	}
	// Once the Agent opens a page in its own browser tab it works as usual.
	own, _ := sessionOpenPage(t, e, f, fresh, "https://fresh/", false)
	if own.Group == user.Group {
		t.Fatalf("fresh Agent claimed the user's group: %+v", own)
	}
	if _, err := e.h.Do(context.Background(), fresh, Params{Op: "use", Tab: own.ID}); err != nil {
		t.Fatalf("use own page: %v", err)
	}
}

// A current page persisted before this fix (or written by an older build) must
// not turn an implicit command into a cross-session write.
func TestAgentPersistedForeignCurrentIsRefused(t *testing.T) {
	e, f := sessionBrowser(t)
	ca, cb := mustCaller("w1", "a"), mustCaller("w1", "b")
	sessionOpenPage(t, e, f, ca, "https://agent-a/", false)
	tb, _ := sessionOpenPage(t, e, f, cb, "https://agent-b/", false)
	e.h.mu.Lock()
	e.h.state.Current[ca.key()] = tb.ID
	e.h.mu.Unlock()
	if _, err := e.h.Do(context.Background(), ca, Params{Op: "snapshot"}); faultCode(err) != "forbidden" {
		t.Fatalf("implicit command drove a foreign current page: %v", err)
	}
	v, err := e.h.Do(context.Background(), ca, Params{Op: "tabs"})
	if err != nil {
		t.Fatal(err)
	}
	if got := v.(map[string]any)["current"]; got != nil {
		t.Fatalf("tabs reported a foreign current: %v", got)
	}
	expectNoHostCommand(t, e)
}

// The user is not restricted by the session binding: it may select and drive
// any page, and the web UI keeps the whole workspace view.
func TestUserCallerCanOperateAnyPage(t *testing.T) {
	e, f := sessionBrowser(t)
	ca := mustCaller("w1", "a")
	ta, _ := sessionOpenPage(t, e, f, ca, "https://agent-a/", false)
	user := Caller{WS: "w1", User: true}
	if _, err := e.h.Do(context.Background(), user, Params{Op: "use", Tab: ta.ID}); err != nil {
		t.Fatalf("user use: %v", err)
	}
	args, _ := json.Marshal(map[string]any{"url": "https://user-drive/"})
	ch := e.doAsync(user, Params{Op: "goto", Tab: ta.ID, Args: args})
	m := f.nextCommand()
	if m.Op != "goto" || messageTabID(m.Tab) != ta.ID {
		t.Fatalf("user command: %+v", m)
	}
	replySessionPage(f, m)
	if r := <-ch; r.err != nil {
		t.Fatal(r.err)
	}
}

// The Agent-facing tabs view lists only its own browser tab's pages; another
// session's pages and the user's page are user data. The web UI sees all.
func TestAgentTabsViewHidesOtherSessionsPages(t *testing.T) {
	e, f := sessionBrowser(t)
	ca, cb := mustCaller("w1", "a"), mustCaller("w1", "b")
	ta, _ := sessionOpenPage(t, e, f, ca, "https://agent-a/", false)
	sessionOpenPage(t, e, f, cb, "https://agent-b/", false)
	sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, "https://user-page/", false)
	v, err := e.h.Do(context.Background(), ca, Params{Op: "tabs"})
	if err != nil {
		t.Fatal(err)
	}
	m := v.(map[string]any)
	tabs, _ := m["tabs"].([]agentTab)
	groups, _ := m["groups"].([]Group)
	if len(tabs) != 1 || tabs[0].ID != ta.ID || tabs[0].Granted {
		t.Fatalf("Agent tabs view leaked other pages: %+v", tabs)
	}
	if len(groups) != 1 || groups[0].ID != ta.Group || groups[0].Session != ca.key() {
		t.Fatalf("Agent groups view leaked other browser tabs: %+v", groups)
	}
	if m["current"] != ta.ID || m["active"] != nil {
		t.Fatalf("Agent tabs view reported user state: current=%v active=%v", m["current"], m["active"])
	}
	ui := getTabs(t, e, "w1")
	all, _ := ui["tabs"].([]any)
	if len(all) != 3 {
		t.Fatalf("web UI lost the workspace view: %+v", ui)
	}
	// A fresh Agent sees no pages and no groups at all.
	fresh := mustCaller("w1", "fresh")
	v, err = e.h.Do(context.Background(), fresh, Params{Op: "tabs"})
	if err != nil {
		t.Fatal(err)
	}
	m = v.(map[string]any)
	if tabs, _ := m["tabs"].([]agentTab); len(tabs) != 0 {
		t.Fatalf("fresh Agent listed pages: %+v", tabs)
	}
	if groups, _ := m["groups"].([]Group); len(groups) != 0 {
		t.Fatalf("fresh Agent listed groups: %+v", groups)
	}
	if m["current"] != nil {
		t.Fatalf("fresh Agent has a current page: %v", m["current"])
	}
}

func getTabs(t *testing.T, e *brokerEnv, ws string) map[string]any {
	t.Helper()
	req, err := http.NewRequest("GET", e.srv.URL+"/api/browser/tabs?ws="+ws, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+brokerToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

// userPageRequest performs one request as the user's browser page: the
// session cookie, same-origin fetch metadata and the page key a change needs.
func userPageRequest(t *testing.T, e *brokerEnv, method, path string, body any) (int, map[string]any) {
	t.Helper()
	id, err := e.sessions.Issue()
	if err != nil {
		t.Fatal(err)
	}
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	host := strings.TrimPrefix(e.srv.URL, "http://")
	req.Header.Set("Cookie", auth.CookieName(host)+"="+id)
	req.Header.Set("Origin", e.srv.URL)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("X-Loom-Session", e.sessions.PageKey(id))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// bearerRequest is what a process holding the loomd token can do: it has no
// browser session or page key.
func bearerRequest(t *testing.T, e *brokerEnv, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+brokerToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func grantUserPage(t *testing.T, e *brokerEnv, ws, tab, run string) {
	t.Helper()
	status, out := userPageRequest(t, e, "POST", "/api/browser/grant?ws="+ws, map[string]any{"tab": tab, "run": run})
	if status != 200 || out["ok"] != true {
		t.Fatalf("page grant: %d %+v", status, out)
	}
}

// TestUserPageGrantLetsOnlyThatRunDrive is round 2: a page the user quoted or
// picked into one Agent's composer may be driven by that Agent only, and never
// closed by it.
func TestUserPageGrantLetsOnlyThatRunDrive(t *testing.T) {
	e, f := sessionBrowser(t)
	page, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, "https://user-page/", false)
	a, b := mustCaller("w1", "a"), mustCaller("w1", "b")
	// Navigation keeps the grant on the tab, including across origins.
	args, _ := json.Marshal(map[string]any{"url": "https://user-page/granted-by-user"})
	if _, err := e.h.Do(context.Background(), a, Params{Op: "goto", Tab: page.ID, Args: args}); faultCode(err) != "forbidden" {
		t.Fatalf("ungranted Agent drove the user's page: %v", err)
	}
	grantUserPage(t, e, "w1", page.ID, "a")
	// A may use and drive it.
	if _, err := e.h.Do(context.Background(), a, Params{Op: "use", Tab: page.ID}); err != nil {
		t.Fatalf("granted Agent use: %v", err)
	}
	ch := e.doAsync(a, Params{Op: "goto", Tab: page.ID, Args: args})
	m := f.nextCommand()
	if m.Op != "goto" || messageTabID(m.Tab) != page.ID {
		t.Fatalf("granted command: %+v", m)
	}
	replySessionPage(f, m)
	if r := <-ch; r.err != nil {
		t.Fatal(r.err)
	}
	// Its tabs view lists the page, marked granted, and as current.
	v, err := e.h.Do(context.Background(), a, Params{Op: "tabs"})
	if err != nil {
		t.Fatal(err)
	}
	tabs, _ := v.(map[string]any)["tabs"].([]agentTab)
	if len(tabs) != 1 || tabs[0].ID != page.ID || !tabs[0].Granted || v.(map[string]any)["current"] != page.ID {
		t.Fatalf("granted page in the Agent view: %+v current=%v", tabs, v.(map[string]any)["current"])
	}
	// B is still refused, including downloads of that tab.
	if _, err := e.h.Do(context.Background(), b, Params{Op: "goto", Tab: page.ID, Args: args}); faultCode(err) != "forbidden" {
		t.Fatalf("another Agent drove the granted page: %v", err)
	}
	if _, err := e.h.Do(context.Background(), b, Params{Op: "use", Tab: page.ID}); faultCode(err) != "forbidden" {
		t.Fatalf("another Agent used the granted page: %v", err)
	}
	if _, err := e.h.Do(context.Background(), b, Params{Op: "downloads", Tab: page.ID}); faultCode(err) != "forbidden" {
		t.Fatalf("another Agent listed the granted page's downloads: %v", err)
	}
	if _, err := e.h.Do(context.Background(), a, Params{Op: "downloads", Tab: page.ID}); err != nil {
		t.Fatalf("granted Agent downloads: %v", err)
	}
	// The grant never carries the user's close authority.
	if _, err := e.h.Do(context.Background(), a, Params{Op: "close", Tab: page.ID}); faultCode(err) != "forbidden" || !strings.Contains(err.Error(), "只能关闭你自己打开的标签") {
		t.Fatalf("granted Agent closed the user's page: %v", err)
	}
	e.h.mu.Lock()
	alive := e.h.findLocked(page.ID) != nil
	e.h.mu.Unlock()
	if !alive {
		t.Fatal("refused close removed the user's page")
	}
}

// TestUserPageGrantPersistsAndDiesWithItsTab: the grant is in tabs.json and
// comes back with the catalog, but a closed tab's grant is gone for good.
func TestUserPageGrantPersistsAndDiesWithItsTab(t *testing.T) {
	e, f := sessionBrowser(t)
	user := Caller{WS: "w1", User: true}
	page, _ := sessionOpenPage(t, e, f, user, "https://user-page/", false)
	a, b := mustCaller("w1", "a"), mustCaller("w1", "b")
	grantUserPage(t, e, "w1", page.ID, "a")
	h2, err := New(Options{Layout: Layout{State: e.dir}})
	if err != nil {
		t.Fatal(err)
	}
	h2.mu.Lock()
	restored := h2.findLocked(page.ID)
	grantedA, grantedB := false, false
	if restored != nil {
		grantedA, grantedB = h2.canOperateLocked(a, restored), h2.canOperateLocked(b, restored)
	}
	h2.mu.Unlock()
	h2.Close()
	if restored == nil || !grantedA || grantedB || len(restored.GrantedRuns) != 1 || restored.GrantedRuns[0] != "a" {
		t.Fatalf("grant did not survive restart: %+v grantedA=%v grantedB=%v", restored, grantedA, grantedB)
	}
	// Closing the user's browser tab (its group) takes the grant with it.
	if status, body := groupRequest(t, e, "DELETE", "w1", page.Group, ""); status != 200 {
		t.Fatalf("close user tab: %d %s", status, body)
	}
	e.h.mu.Lock()
	gone := e.h.findLocked(page.ID) == nil
	e.h.mu.Unlock()
	if !gone {
		t.Fatal("user tab was not closed")
	}
	newPage, _ := sessionOpenPage(t, e, f, user, "https://user-page/", false)
	if newPage.ID == page.ID {
		t.Fatalf("fixture: recreated the same tab id %s", page.ID)
	}
	args, _ := json.Marshal(map[string]any{"url": "https://hijacked/"})
	if _, err := e.h.Do(context.Background(), a, Params{Op: "goto", Tab: newPage.ID, Args: args}); faultCode(err) != "forbidden" {
		t.Fatalf("closed tab's grant leaked to a new page: %v", err)
	}
}

// TestOnlyTheUserPageSessionMayGrant: the grant endpoint acts for the user,
// so the loomd token alone (no browser session/page key) is refused.
func TestOnlyTheUserPageSessionMayGrant(t *testing.T) {
	e, f := sessionBrowser(t)
	page, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, "https://user-page/", false)
	status, out := bearerRequest(t, e, "POST", "/api/browser/grant?ws=w1", map[string]any{"tab": page.ID, "run": "a"})
	if status != 403 || !strings.Contains(fmt.Sprint(out["error"]), "只有网页里的用户") {
		t.Fatalf("bearer-token grant: %d %+v", status, out)
	}
	e.h.mu.Lock()
	grants := append([]string(nil), e.h.findLocked(page.ID).GrantedRuns...)
	e.h.mu.Unlock()
	if len(grants) != 0 {
		t.Fatalf("refused grant was recorded: %v", grants)
	}
	// A browser page still needs a real tab and run.
	if status, _ := userPageRequest(t, e, "POST", "/api/browser/grant?ws=w1", map[string]any{"tab": "t999", "run": "a"}); status != 404 {
		t.Fatalf("unknown tab: %d", status)
	}
	if status, _ := userPageRequest(t, e, "POST", "/api/browser/grant?ws=w1", map[string]any{"tab": page.ID, "run": "bad run!"}); status != 400 {
		t.Fatalf("bad run: %d", status)
	}
	grantUserPage(t, e, "w1", page.ID, "a")
	grantUserPage(t, e, "w1", page.ID, "a") // idempotent
	e.h.mu.Lock()
	grants = append([]string(nil), e.h.findLocked(page.ID).GrantedRuns...)
	e.h.mu.Unlock()
	if len(grants) != 1 || grants[0] != "a" {
		t.Fatalf("duplicate grant: %v", grants)
	}
}

// The Agent's CLI listing says which pages the user handed to it, so it can
// tell them apart from its own browser tab's pages.
func TestFormatTabsMarksGrantedPages(t *testing.T) {
	out := Format("tabs", map[string]any{"current": "t2", "tabs": []any{
		map[string]any{"id": "t1", "owner": "user", "title": "用户页", "url": "https://u/", "granted": true},
		map[string]any{"id": "t2", "owner": "agent:a", "title": "我的页", "url": "https://a/"},
	}})
	for _, want := range []string{"t1\tuser [用户交办]\t用户页\thttps://u/", "* t2\tagent:a\t我的页\thttps://a/"} {
		if !strings.Contains(out, want) {
			t.Fatalf("tabs text lacks %q: %q", want, out)
		}
	}
}

// An explicit --tab outside the Agent's pages is refused before the Mac user
// is asked for browser control: the CLI's default 60 s grant wait must not
// fire for a page that would be refused anyway.
func TestForeignTabRefusedBeforeGrantWait(t *testing.T) {
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	page := f.adoptTab("w1", "https://user-page/")
	args, _ := json.Marshal(map[string]any{"url": "https://hijacked/"})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := e.h.Do(ctx, mustCaller("w1", "a"), Params{Op: "goto", Tab: page.ID, GrantWaitMS: 60000, Args: args})
	if faultCode(err) != "forbidden" || !strings.Contains(err.Error(), "别的会话或用户") {
		t.Fatalf("foreign tab with grant wait: %v", err)
	}
	e.h.mu.Lock()
	waits := len(e.h.grantReqs)
	e.h.mu.Unlock()
	if waits != 0 {
		t.Fatalf("the user was asked to grant for a foreign page: %d requests", waits)
	}
}

// Explicit `open --tab` navigates via goto and must not falsely fail with
// tab_not_found when the caller has no own session group (fresh granted Agent
// or User caller on a UI-adopted user group), while still refusing if a page
// grant is revoked while goto is in flight.
func TestOpenExplicitTabAfterGotoAuthorization(t *testing.T) {
	t.Run("fresh_agent_with_granted_user_tab", func(t *testing.T) {
		e, f := sessionBrowser(t)
		page := f.adoptTab("w1", "https://user-page/")
		fresh := mustCaller("w1", "fresh")
		grantUserPage(t, e, "w1", page.ID, fresh.Run)

		e.h.mu.Lock()
		hasGroup := e.h.callerGroupLocked(fresh) != nil
		e.h.mu.Unlock()
		if hasGroup {
			t.Fatal("fixture: fresh Agent should not have a group")
		}

		args, _ := json.Marshal(map[string]any{"url": "https://user-page/after-open"})
		ch := e.doAsync(fresh, Params{Op: "open", Tab: page.ID, Args: args})
		m := f.nextCommand()
		if m.Op != "goto" || messageTabID(m.Tab) != page.ID {
			t.Fatalf("expected goto on %s, got %+v", page.ID, m)
		}
		replySessionPage(f, m)
		res := <-ch
		if res.err != nil {
			t.Fatalf("fresh Agent open --tab on granted page failed: %v", res.err)
		}
		got := res.v.(map[string]any)["tab"].(Tab)
		if got.ID != page.ID || got.URL != "https://user-page/after-open" {
			t.Fatalf("unexpected tab returned: %+v", got)
		}
		e.h.mu.Lock()
		cur := e.h.state.Current[fresh.key()]
		e.h.mu.Unlock()
		if cur != page.ID {
			t.Fatalf("fresh Agent current = %q, want %s", cur, page.ID)
		}
	})

	t.Run("user_caller_on_adopted_user_group", func(t *testing.T) {
		e, f := sessionBrowser(t)
		page := f.adoptTab("w1", "https://adopted-user/")
		user := Caller{WS: "w1", User: true}

		e.h.mu.Lock()
		g := e.h.groupLocked(page.Group)
		hasCallerGroup := e.h.callerGroupLocked(user) != nil
		session := ""
		if g != nil {
			session = g.Session
		}
		e.h.mu.Unlock()
		if g == nil || session != "" || hasCallerGroup {
			t.Fatalf("fixture: expected adopted user group with empty Session, got group=%+v hasCallerGroup=%v", g, hasCallerGroup)
		}

		args, _ := json.Marshal(map[string]any{"url": "https://adopted-user/next"})
		ch := e.doAsync(user, Params{Op: "open", Tab: page.ID, Args: args})
		m := f.nextCommand()
		if m.Op != "goto" || messageTabID(m.Tab) != page.ID {
			t.Fatalf("expected goto on %s, got %+v", page.ID, m)
		}
		replySessionPage(f, m)
		res := <-ch
		if res.err != nil {
			t.Fatalf("user caller open --tab on adopted user tab failed: %v", res.err)
		}
		got := res.v.(map[string]any)["tab"].(Tab)
		if got.ID != page.ID || got.URL != "https://adopted-user/next" {
			t.Fatalf("unexpected tab returned: %+v", got)
		}
		e.h.mu.Lock()
		cur := e.h.state.Current[user.key()]
		e.h.mu.Unlock()
		if cur != page.ID {
			t.Fatalf("user current = %q, want %s", cur, page.ID)
		}
	})

	t.Run("grant_revoked_mid_goto_refused", func(t *testing.T) {
		e, f := sessionBrowser(t)
		a := mustCaller("w1", "a")
		own, _ := sessionOpenPage(t, e, f, a, "https://agent-a/", false)
		page := f.adoptTab("w1", "https://user-page/")
		grantUserPage(t, e, "w1", page.ID, a.Run)

		args, _ := json.Marshal(map[string]any{"url": "https://user-page/revoked"})
		ch := e.doAsync(a, Params{Op: "open", Tab: page.ID, Args: args})
		m := f.nextCommand()
		if m.Op != "goto" || messageTabID(m.Tab) != page.ID {
			t.Fatalf("expected goto on %s, got %+v", page.ID, m)
		}

		status, out := userPageRequest(t, e, "DELETE", "/api/browser/grant?ws=w1&tab="+page.ID+"&run="+a.Run, nil)
		if status != http.StatusOK || out["ok"] != true {
			t.Fatalf("revoke page grant: %d %+v", status, out)
		}

		replySessionPage(f, m)
		res := <-ch
		if faultCode(res.err) != "forbidden" {
			t.Fatalf("expected forbidden when grant revoked mid-goto, got err=%v val=%+v", res.err, res.v)
		}
		e.h.mu.Lock()
		cur := e.h.state.Current[a.key()]
		e.h.mu.Unlock()
		if cur != own.ID {
			t.Fatalf("revoked open --tab updated Current[%s] to %q, want %s", a.key(), cur, own.ID)
		}
	})
}
