package browser

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestSameDocumentURL(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		same bool
	}{
		{"https://a.test/x?y=1", "https://a.test/x?y=1", true},
		{"https://a.test/x?y=1#top", "https://a.test/x?y=1", true},
		{"HTTPS://A.test:443/x", "https://a.test/x", true},
		{"https://a.test", "https://a.test/", true},
		{"http://a.test/x", "https://a.test/x", false},
		{"https://a.test/x?y=1", "https://a.test/x?y=2", false},
		{"https://a.test/x", "https://a.test/y", false},
		{"https://a.test:8443/x", "https://a.test/x", false},
		{"about:blank", "about:blank", true},
		{"about:blank", "https://a.test/", false},
	} {
		if got := sameDocumentURL(tc.a, tc.b); got != tc.same {
			t.Errorf("sameDocumentURL(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.same)
		}
	}
}

func decodeActivity(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// `use` used to move only the Agent's own pointer: the page stayed behind the
// user's. It now makes the page the UI-active one and tells the panes.
func TestUseBringsThePageToTheFront(t *testing.T) {
	e, f := sessionBrowser(t)
	c := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
	first, _ := sessionOpenPage(t, e, f, c, "https://one/", false)
	second, _ := sessionOpenPage(t, e, f, c, "https://two/", true)
	win := e.window(t)
	win.Subscribe("browser", "w1", nil)
	win.NextData("browser", "tabs", 5*time.Second)

	v, err := e.h.Do(context.Background(), c, Params{Op: "use", Tab: first.ID})
	if err != nil {
		t.Fatal(err)
	}
	got := v.(map[string]any)["tab"].(Tab)
	if got.ID != first.ID || !got.Active {
		t.Fatalf("use did not report the page as active: %+v", got)
	}
	e.h.mu.Lock()
	active, current := e.h.state.Active["w1"], e.h.state.Current[c.key()]
	e.h.mu.Unlock()
	if active != first.ID || current != first.ID {
		t.Fatalf("active=%s current=%s, want %s", active, current, first.ID)
	}
	tabs := win.NextData("browser", "tabs", 5*time.Second)
	if m := decodeActivity(t, tabs.Data); m["active"] != first.ID {
		t.Fatalf("the window was not told the active page: %s", tabs.Data)
	}
	act := win.NextData("browser", "browserActivity", 5*time.Second)
	m := decodeActivity(t, act.Data)
	if m["op"] != "use" || m["tab"] != first.ID || m["group"] != first.Group || m["run"] != "r1" {
		t.Fatalf("activity event: %s", act.Data)
	}

	// Switching back works the same, and an already-active page still
	// announces itself so a pane that shows another page of the group follows.
	if _, err := e.h.Do(context.Background(), c, Params{Op: "use", Tab: second.ID}); err != nil {
		t.Fatal(err)
	}
	win.NextData("browser", "browserActivity", 5*time.Second)
	if _, err := e.h.Do(context.Background(), c, Params{Op: "use", Tab: second.ID}); err != nil {
		t.Fatal(err)
	}
	win.NextData("browser", "browserActivity", 5*time.Second)
}

// A page the Agent's group already shows is brought forward, not navigated or
// opened a second time; --new and --tab keep their meaning.
func TestOpenShowsAnAlreadyOpenPageInsteadOfOpeningItTwice(t *testing.T) {
	e, f := sessionBrowser(t)
	c := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
	a, _ := sessionOpenPage(t, e, f, c, "https://one/", false)
	b, _ := sessionOpenPage(t, e, f, c, "https://two/", true)
	if b.ID == a.ID {
		t.Fatal("setup: --new reused the page")
	}
	win := e.window(t)
	win.Subscribe("browser", "w1", nil)
	win.NextData("browser", "tabs", 5*time.Second)

	for _, url := range []string{"https://one/", "https://one/#section"} {
		raw, _ := json.Marshal(map[string]any{"url": url})
		ch := e.doAsync(c, Params{Op: "open", Args: raw})
		select {
		case r := <-ch:
			if r.err != nil {
				t.Fatal(r.err)
			}
			out := r.v.(map[string]any)
			tab := out["tab"].(Tab)
			if tab.ID != a.ID || out["reused"] != true || !tab.Active {
				t.Fatalf("open %s: %+v", url, out)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("open %s went to the host instead of showing the open page", url)
		}
		act := win.NextData("browser", "browserActivity", 5*time.Second)
		if m := decodeActivity(t, act.Data); m["tab"] != a.ID || m["op"] != "use" {
			t.Fatalf("reused page was not announced: %s", act.Data)
		}
		// The page the Agent used last is the current one again.
		e.h.mu.Lock()
		current := e.h.state.Current[c.key()]
		e.h.mu.Unlock()
		if current != a.ID {
			t.Fatalf("current=%s want %s", current, a.ID)
		}
		if _, err := e.h.Do(context.Background(), c, Params{Op: "use", Tab: b.ID}); err != nil {
			t.Fatal(err)
		}
		win.NextData("browser", "browserActivity", 5*time.Second)
	}

	// A different address still navigates the current page (the old rule).
	cur, op := sessionOpenPage(t, e, f, c, "https://three/", false)
	if op != "goto" || cur.ID != b.ID {
		t.Fatalf("different URL: %s %+v", op, cur)
	}
	// --new opens another page even for a URL that is already open.
	dup, op := sessionOpenPage(t, e, f, c, "https://one/", true)
	if op != "open" || dup.ID == a.ID {
		t.Fatalf("--new reused: %s %+v", op, dup)
	}
	// Another Agent's pages are not reusable by this one.
	other := Caller{WS: "w1", Run: "r2", Terminal: "term2"}
	own, op := sessionOpenPage(t, e, f, other, "https://one/", false)
	if op != "open" || own.ID == a.ID || own.Group == a.Group {
		t.Fatalf("reused another Agent's page: %s %+v", op, own)
	}
}

// ReuseURL is what `loomd ui url` asks before it sends a link to the window.
func TestReuseURLActivatesTheCallersOwnPageOnly(t *testing.T) {
	e, f := sessionBrowser(t)
	c := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
	a, _ := sessionOpenPage(t, e, f, c, "https://one/", false)
	if id, ok := e.h.ReuseURL(c, "https://one/"); !ok || id != a.ID {
		t.Fatalf("own page: %q %v", id, ok)
	}
	if _, ok := e.h.ReuseURL(c, "https://elsewhere/"); ok {
		t.Fatal("a page that is not open was reported reusable")
	}
	if _, ok := e.h.ReuseURL(Caller{WS: "w1", Run: "r2"}, "https://one/"); ok {
		t.Fatal("another Agent's page was reused")
	}
	e.h.mu.Lock()
	active := e.h.state.Active["w1"]
	e.h.mu.Unlock()
	if active != a.ID {
		t.Fatalf("not active: %s", active)
	}
}

func adoptWithGroup(t *testing.T, f *fakeHost, ws, url, group string) Tab {
	t.Helper()
	return adoptClaim(t, f, ws, url, group, "")
}

// adoptClaim is the shell's adopt message for a native tab opened for url,
// carrying the `ui url` claim token when it has one.
func adoptClaim(t *testing.T, f *fakeHost, ws, url, group, claim string) Tab {
	t.Helper()
	m := map[string]any{"type": "adopt", "requestId": "adopt-" + url + claim, "provisional": "p-" + url + claim, "ws": ws, "url": url, "user": true, "group": group}
	if claim != "" {
		m["claim"] = claim
	}
	f.send(m)
	reply := f.readType("adopted")
	raw, _ := json.Marshal(reply)
	var env struct{ Tab Tab }
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	return env.Tab
}

// The tab the user's Argo opens for an Agent's `ui url` link is the Agent's:
// it can use and close it, and it goes away with the Agent's terminal. It was
// always the user's before, which an Agent can neither close nor have cleaned.
func TestUIURLTabBelongsToTheAgentThatAskedForIt(t *testing.T) {
	e, f := sessionBrowser(t)
	c := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
	const link = "https://docs.example/a?x=1"
	_, wait, cancel := e.h.ExpectURL(c, link)
	defer cancel()
	// The page makes the pane's group first, then the Mac adopts into it.
	status, body := groupRequest(t, e, "POST", "w1", "", "")
	if status != 200 {
		t.Fatalf("group: %d %s", status, body)
	}
	var g Group
	if err := json.Unmarshal(body, &g); err != nil {
		t.Fatal(err)
	}
	tab := adoptWithGroup(t, f, "w1", link+"#frag", g.ID)
	if tab.Owner != "agent:r1" {
		t.Fatalf("owner %q, want agent:r1", tab.Owner)
	}
	if id := wait(context.Background(), 2*time.Second); id != tab.ID {
		t.Fatalf("wait returned %q, want %s", id, tab.ID)
	}
	e.h.mu.Lock()
	bound := e.h.callerGroupLocked(c)
	e.h.mu.Unlock()
	if bound == nil || bound.ID != g.ID || bound.Terminal != "term1" || bound.Current != tab.ID {
		t.Fatalf("the pane's group did not become the Agent's: %+v", bound)
	}
	if _, err := e.h.Do(context.Background(), c, Params{Op: "use", Tab: tab.ID}); err != nil {
		t.Fatalf("the Agent cannot use its own tab: %v", err)
	}
	// Closing it is allowed (the native side checks the same owner).
	ch := e.doAsync(c, Params{Op: "close", Tab: tab.ID})
	m := f.nextCommand()
	if m.Op != "close" {
		t.Fatalf("command %+v", m)
	}
	f.reply(f.commandID(m), map[string]any{})
	if r := <-ch; r.err != nil {
		t.Fatalf("close: %v", r.err)
	}
	// A second adoption of the same link is the user's own: the claim was one-shot.
	again := adoptWithGroup(t, f, "w1", link, "")
	if again.Owner != "user" {
		t.Fatalf("claim was reused: %+v", again)
	}
}

func TestUIURLClaimIsScopedAndExpires(t *testing.T) {
	e, f := sessionBrowser(t)
	c := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
	_, wait, cancel := e.h.ExpectURL(c, "https://docs.example/a")
	defer cancel()
	// Another page of the same host, or the same URL in another workspace, is not it.
	if tab := f.adoptTab("w1", "https://docs.example/b"); tab.Owner != "user" {
		t.Fatalf("other URL claimed: %+v", tab)
	}
	if tab := f.adoptTab("w2", "https://docs.example/a"); tab.Owner != "user" {
		t.Fatalf("other workspace claimed: %+v", tab)
	}
	// After the window the claim is gone.
	e.h.mu.Lock()
	e.h.claims[0].expires = time.Now().Add(-time.Second)
	e.h.mu.Unlock()
	if tab := f.adoptTab("w1", "https://docs.example/a"); tab.Owner != "user" {
		t.Fatalf("expired claim applied: %+v", tab)
	}
	if id := wait(context.Background(), 20*time.Millisecond); id != "" {
		t.Fatalf("wait reported %q for an expired claim", id)
	}

	// A caller Argo cannot identify only learns the tab; it stays the user's.
	anon := Caller{WS: "w1"}
	token, wait2, cancel2 := e.h.ExpectURL(anon, "https://docs.example/c")
	if token != "" {
		t.Fatalf("a caller Argo cannot identify got the claim token %q", token)
	}
	defer cancel2()
	tab := f.adoptTab("w1", "https://docs.example/c")
	if tab.Owner != "user" {
		t.Fatalf("anonymous caller took ownership: %+v", tab)
	}
	if id := wait2(context.Background(), 2*time.Second); id != tab.ID {
		t.Fatalf("anonymous wait: %q want %s", id, tab.ID)
	}
}
