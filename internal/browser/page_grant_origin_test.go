package browser

import (
	"context"
	"testing"
	"time"
)

// A page the user hands to an Agent (quote / element pick) follows its tab
// across navigation. The user can revoke the hand-off, and closing the tab
// removes it (bughunt5 #6 修订).

var stateSeq uint64 = 1000

// navigatedTo is the Mac telling loomd that tab id now shows url (the user
// typed it, a link or a redirect took the page there).
func navigatedTo(t *testing.T, e *brokerEnv, f *fakeHost, id, url string) {
	t.Helper()
	stateSeq++
	f.send(map[string]any{"type": "state", "tab": id, "seq": stateSeq, "fields": map[string]any{"url": url, "title": "Page " + url}})
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if tabURL(e, id) == url {
			return
		}
	}
	t.Fatalf("loomd did not apply the navigation of %s to %s", id, url)
}

func grantedRuns(e *brokerEnv, id string) []string {
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	return append([]string(nil), e.h.findLocked(id).GrantedRuns...)
}

func canUse(e *brokerEnv, c Caller, id string) bool {
	_, err := e.h.Do(context.Background(), c, Params{Op: "use", Tab: id})
	return err == nil
}

func TestPageGrantSurvivesSameAndCrossOriginNavigation(t *testing.T) {
	e, f := sessionBrowser(t)
	page, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, "https://mail.example/inbox", false)
	a := mustCaller("w1", "a")
	grantUserPage(t, e, "w1", page.ID, "a")
	if !canUse(e, a, page.ID) {
		t.Fatal("the granted Agent cannot use the page")
	}
	// Path, query and fragment changes, another host, scheme or port, and
	// about:blank all keep the grant on the tab.
	for _, destination := range []string{
		"https://mail.example/inbox?folder=sent",
		"https://mail.example/inbox?folder=sent#msg-3",
		"https://MAIL.example:443/settings",
		"https://bank.example/login",
		"http://mail.example/inbox",
		"http://mail.example:443/inbox",
		"https://mail.example:8443/inbox",
		"about:blank",
		"https://mail.example/inbox",
	} {
		navigatedTo(t, e, f, page.ID, destination)
		if got := grantedRuns(e, page.ID); len(got) != 1 || got[0] != "a" {
			t.Fatalf("grant lost after navigating to %s: %v", destination, got)
		}
		if !canUse(e, a, page.ID) {
			t.Fatalf("the granted Agent was refused after %s", destination)
		}
	}
	// The retained grant still authorizes a real page command, not just use.
	ch := e.doAsync(a, Params{Op: "snapshot", Tab: page.ID})
	m := f.nextCommand()
	if m.Op != "snapshot" || messageTabID(m.Tab) != page.ID {
		t.Fatalf("snapshot after navigation: %+v", m)
	}
	f.reply(f.commandID(m), map[string]any{"snapshot": "inbox", "lines": 1, "total": 1})
	if r := <-ch; r.err != nil {
		t.Fatalf("snapshot after navigation: %v", r.err)
	}
	// Revoking the same tab after navigation takes access away immediately.
	status, out := userPageRequest(t, e, "DELETE", "/api/browser/grant?ws=w1&tab="+page.ID+"&run=a", nil)
	if status != 200 || out["ok"] != true {
		t.Fatalf("revoke after navigation: %d %v", status, out)
	}
	if canUse(e, a, page.ID) || len(grantedRuns(e, page.ID)) != 0 {
		t.Fatal("revoke after navigation left the grant usable")
	}
	if _, err := e.h.Do(context.Background(), a, Params{Op: "snapshot", Tab: page.ID}); faultCode(err) != "forbidden" {
		t.Fatalf("snapshot after revoke: %v", err)
	}
	expectNoHostCommand(t, e)
}

// The Agent's own navigation also keeps the grant. Closing the tab removes the
// record instead of transferring it to another page.
func TestPageGrantSurvivesAgentNavigationAndDiesWithItsTab(t *testing.T) {
	e, f := sessionBrowser(t)
	page, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, "https://docs.example/a", false)
	a := mustCaller("w1", "a")
	grantUserPage(t, e, "w1", page.ID, "a")

	for _, destination := range []string{"https://docs.example/b", "https://elsewhere.example/", "https://docs.example/c"} {
		gotoPage(t, e, f, a, page.ID, destination)
		if got := grantedRuns(e, page.ID); len(got) != 1 || got[0] != "a" {
			t.Fatalf("grant lost after the Agent navigated to %s: %v", destination, got)
		}
		if !canUse(e, a, page.ID) {
			t.Fatalf("the Agent was refused after its own goto to %s", destination)
		}
	}
	if status, body := groupRequest(t, e, "DELETE", "w1", page.Group, ""); status != 200 {
		t.Fatalf("close granted tab: %d %s", status, body)
	}
	e.h.mu.Lock()
	gone := e.h.findLocked(page.ID) == nil
	e.h.mu.Unlock()
	if !gone || canUse(e, a, page.ID) {
		t.Fatal("closing the tab left its grant behind")
	}
	newPage, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, "https://docs.example/c", false)
	if newPage.ID == page.ID {
		t.Fatalf("fixture: recreated the same tab id %s", page.ID)
	}
	if canUse(e, a, newPage.ID) || len(grantedRuns(e, newPage.ID)) != 0 {
		t.Fatal("the closed tab's grant leaked to its replacement")
	}
	expectNoHostCommand(t, e)
}

// The user takes a page back: one run's grant or all of them, user session only.
func TestUserCanRevokeAPageGrant(t *testing.T) {
	e, f := sessionBrowser(t)
	page, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, "https://user-page/", false)
	a, b := mustCaller("w1", "a"), mustCaller("w1", "b")
	grantUserPage(t, e, "w1", page.ID, "a")
	grantUserPage(t, e, "w1", page.ID, "b")

	revoke := func(query string) (int, map[string]any) {
		return userPageRequest(t, e, "DELETE", "/api/browser/grant?ws=w1&"+query, nil)
	}
	if status, _ := bearerRequest(t, e, "DELETE", "/api/browser/grant?ws=w1&tab="+page.ID+"&run=a", nil); status != 403 {
		t.Fatalf("a bearer client revoked: %d", status)
	}
	if !canUse(e, a, page.ID) {
		t.Fatal("the refused revoke changed something")
	}
	status, out := revoke("tab=" + page.ID + "&run=a")
	if status != 200 || out["ok"] != true {
		t.Fatalf("revoke a: %d %v", status, out)
	}
	if canUse(e, a, page.ID) || !canUse(e, b, page.ID) {
		t.Fatal("revoking a's grant must end a's access and keep b's")
	}
	if got := grantedRuns(e, page.ID); len(got) != 1 || got[0] != "b" {
		t.Fatalf("grants %v", got)
	}
	// Without run every grant on the tab goes.
	if status, out := revoke("tab=" + page.ID); status != 200 || out["ok"] != true {
		t.Fatalf("revoke all: %d %v", status, out)
	}
	if canUse(e, b, page.ID) || len(grantedRuns(e, page.ID)) != 0 {
		t.Fatal("revoke without run left a grant")
	}
	// Revoking nothing is fine; bad input and another workspace's tab are refused.
	if status, _ := revoke("tab=" + page.ID); status != 200 {
		t.Fatalf("nothing to revoke: %d", status)
	}
	if status, _ := revoke("tab=zz"); status != 400 {
		t.Fatalf("bad tab: %d", status)
	}
	if status, _ := revoke("tab=" + page.ID + "&run=../x"); status != 400 {
		t.Fatalf("bad run: %d", status)
	}
	if status, _ := revoke("tab=t99"); status != 404 {
		t.Fatalf("unknown tab: %d", status)
	}
	// The page can be handed over again after a revoke.
	grantUserPage(t, e, "w1", page.ID, "a")
	if !canUse(e, a, page.ID) {
		t.Fatal("a fresh grant after a revoke does not work")
	}
	expectNoHostCommand(t, e)
}
