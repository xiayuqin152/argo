package browser

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// What `ui url` claims and reuse may hand an Agent, next to the session
// ownership rules (canOperateLocked): a page opened or reused for a caller is
// its own, a page that is not its own is never found, and a refused command
// never reaches the page (so it cannot return page content or candidates).

// currentShell makes the fake Mac a shell that puts the claim token of a
// `ui url` open on its adopt messages (and says so on its ready message).
func currentShell(t *testing.T, e *brokerEnv, f *fakeHost) {
	t.Helper()
	f.send(map[string]any{"type": "ready", "protocol": 1, "revision": f.rev, "claims": true})
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		e.h.mu.Lock()
		ok := e.h.host != nil && e.h.host.claims
		e.h.mu.Unlock()
		if ok {
			return
		}
	}
	t.Fatal("the host did not announce claims")
}

// claimAdopt asks for a link as c and has the native side adopt it into pane
// (the group the page made, "" for none), the way the page and the shell
// carry the claim token.
func claimAdopt(t *testing.T, e *brokerEnv, f *fakeHost, c Caller, link, pane string) Tab {
	t.Helper()
	token, wait, cancel := e.h.ExpectURL(c, link)
	defer cancel()
	tab := adoptClaim(t, f, "w1", link, pane, token)
	if id := wait(context.Background(), 2*time.Second); id != tab.ID {
		t.Fatalf("claim wait returned %q, want %s", id, tab.ID)
	}
	return tab
}

func paneGroup(t *testing.T, e *brokerEnv) Group {
	t.Helper()
	status, body := groupRequest(t, e, "POST", "w1", "", "")
	if status != 200 {
		t.Fatalf("group: %d %s", status, body)
	}
	var g Group
	if err := json.Unmarshal(body, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func gotoPage(t *testing.T, e *brokerEnv, f *fakeHost, c Caller, tab, url string) {
	t.Helper()
	args, _ := json.Marshal(map[string]any{"url": url})
	ch := e.doAsync(c, Params{Op: "goto", Tab: tab, Args: args})
	m := f.nextCommand()
	if m.Op != "goto" || messageTabID(m.Tab) != tab {
		t.Fatalf("goto went to %+v", m)
	}
	replySessionPage(f, m)
	if r := <-ch; r.err != nil {
		t.Fatalf("goto %s: %v", tab, r.err)
	}
}

// An Agent that already has a browser tab gets the page of its `ui url` link
// in that tab: use, --tab and the page commands work at once, for an Agent run
// and for a terminal alike. Nobody else can drive it.
func TestUIURLClaimJoinsTheCallersOwnGroupAndIsDrivable(t *testing.T) {
	for _, c := range []Caller{{WS: "w1", Run: "r1", Terminal: "term1"}, {WS: "w1", Terminal: "term9"}} {
		t.Run(c.owner(), func(t *testing.T) {
			e, f := sessionBrowser(t)
			currentShell(t, e, f)
			own, _ := sessionOpenPage(t, e, f, c, "https://own/", false)
			other := mustCaller("w1", "r2")
			sessionOpenPage(t, e, f, other, "https://other/", false)
			pane := paneGroup(t, e) // the pane's group: empty, nobody's

			tab := claimAdopt(t, e, f, c, "https://docs.example/a", pane.ID)
			if tab.Group != own.Group || tab.Owner != c.owner() {
				t.Fatalf("the claimed page is not in the caller's group: %+v (own group %s)", tab, own.Group)
			}
			e.h.mu.Lock()
			pg := e.h.groupLocked(pane.ID)
			paneKept := pg != nil && pg.Session == "" && !e.h.groupHasTabsLocked(pane.ID)
			e.h.mu.Unlock()
			if !paneKept {
				t.Fatal("the pane's own empty group was taken over or dropped")
			}

			if _, err := e.h.Do(context.Background(), c, Params{Op: "use", Tab: tab.ID}); err != nil {
				t.Fatalf("use: %v", err)
			}
			gotoPage(t, e, f, c, tab.ID, "https://docs.example/b")
			// The listing shows it, as the caller's own page.
			v, err := e.h.Do(context.Background(), c, Params{Op: "tabs"})
			if err != nil {
				t.Fatal(err)
			}
			listed := false
			for _, p := range v.(map[string]any)["tabs"].([]agentTab) {
				listed = listed || p.ID == tab.ID
			}
			if !listed {
				t.Fatalf("tabs does not list the claimed page: %+v", v)
			}

			// Another Agent cannot touch it.
			for _, p := range []Params{{Op: "use", Tab: tab.ID}, {Op: "snapshot", Tab: tab.ID}, {Op: "close", Tab: tab.ID}} {
				if _, err := e.h.Do(context.Background(), other, p); faultCode(err) != "forbidden" {
					t.Fatalf("%s on a claimed page by another Agent: %v", p.Op, err)
				}
			}
			expectNoHostCommand(t, e)
		})
	}
}

// A caller without a group gets one for its claimed page; a pane group that
// holds the user's pages is the user's and is never taken over.
func TestUIURLClaimDoesNotTakeOverAUserGroup(t *testing.T) {
	e, f := sessionBrowser(t)
	currentShell(t, e, f)
	user, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, "https://user-page/", false)
	c := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
	e.h.mu.Lock()
	before := *e.h.groupLocked(user.Group)
	e.h.mu.Unlock()
	tab := claimAdopt(t, e, f, c, "https://docs.example/a", user.Group)
	if tab.Group == user.Group || tab.Owner != "agent:r1" {
		t.Fatalf("the claimed page went into the user's group: %+v", tab)
	}
	e.h.mu.Lock()
	bound := e.h.callerGroupLocked(c)
	after := *e.h.groupLocked(user.Group)
	e.h.mu.Unlock()
	if bound == nil || bound.ID != tab.Group || bound.Terminal != "term1" || bound.Current != tab.ID {
		t.Fatalf("no group of its own for the claimed page: %+v", bound)
	}
	if after != before {
		t.Fatalf("the user's group changed: %+v -> %+v", before, after)
	}
	if _, err := e.h.Do(context.Background(), c, Params{Op: "use", Tab: tab.ID}); err != nil {
		t.Fatalf("use the claimed page: %v", err)
	}
	if _, err := e.h.Do(context.Background(), c, Params{Op: "use", Tab: user.ID}); faultCode(err) != "forbidden" {
		t.Fatalf("the claim opened up the user's page: %v", err)
	}
	expectNoHostCommand(t, e)
}

// A `ui url` whose caller's workspace Argo could not tell is adopted into the
// workspace the page is in; the group key must be that workspace's, or the
// Agent's own commands would not match it.
func TestUIURLClaimWithoutKnownWorkspaceStillBelongsToTheCaller(t *testing.T) {
	e, f := sessionBrowser(t)
	currentShell(t, e, f)
	asked := Caller{Run: "r1", Terminal: "term1"}
	tab := claimAdopt(t, e, f, asked, "https://docs.example/a", "")
	c := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
	if tab.Owner != "agent:r1" {
		t.Fatalf("owner %q", tab.Owner)
	}
	e.h.mu.Lock()
	bound := e.h.callerGroupLocked(c)
	e.h.mu.Unlock()
	if bound == nil || bound.ID != tab.Group {
		t.Fatalf("no group for the caller in the page's workspace: %+v (tab group %s)", bound, tab.Group)
	}
	gotoPage(t, e, f, c, tab.ID, "https://docs.example/b")
}

// Reuse only finds pages the caller may drive: its own and the ones the user
// handed to it. A page of the user or of another Agent at the same address is
// not found, so the caller opens a new one and the other page is untouched.
func TestReuseNeverFindsAPageTheCallerCannotDrive(t *testing.T) {
	e, f := sessionBrowser(t)
	const shared = "https://shared.example/"
	user, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, shared, false)
	a, b, c := mustCaller("w1", "a"), mustCaller("w1", "b"), mustCaller("w1", "c")
	bOwn, _ := sessionOpenPage(t, e, f, b, "https://b-only/", false)

	// Neither the user's page nor B's page can be reused by A, by ui url or open.
	for _, url := range []string{shared, "https://b-only/"} {
		if id, ok := e.h.ReuseURL(a, url); ok {
			t.Fatalf("ReuseURL(%s) handed A the page %s", url, id)
		}
	}
	if id, ok := e.h.ReuseURL(Caller{WS: "w1", User: true}, shared); ok {
		t.Fatalf("a user caller reused %s", id)
	}
	got, op := sessionOpenPage(t, e, f, a, shared, false)
	if op != "open" || got.ID == user.ID || got.Group == user.Group {
		t.Fatalf("open reused the user's page: %s %+v", op, got)
	}
	got, op = sessionOpenPage(t, e, f, a, "https://b-only/", true)
	if op != "open" || got.ID == bOwn.ID || got.Group == bOwn.Group {
		t.Fatalf("open reused B's page: %s %+v", op, got)
	}

	// The user hands the page to C: only C finds it.
	grantUserPage(t, e, "w1", user.ID, "c")
	if id, ok := e.h.ReuseURL(b, shared); ok {
		t.Fatalf("a page granted to C was reused by B: %s", id)
	}
	if id, ok := e.h.ReuseURL(c, shared); !ok || id != user.ID {
		t.Fatalf("C did not find the page the user handed to it: %q %v", id, ok)
	}
	raw, _ := json.Marshal(map[string]any{"url": shared})
	r := <-e.doAsync(c, Params{Op: "open", Args: raw})
	if r.err != nil {
		t.Fatal(r.err)
	}
	out := r.v.(map[string]any)
	if out["tab"].(Tab).ID != user.ID || out["reused"] != true {
		t.Fatalf("open did not reuse the granted page: %+v", out)
	}
	// Reusing it does not make it C's: C still cannot close it.
	e.h.mu.Lock()
	still := e.h.findLocked(user.ID)
	owner, group := still.Owner, still.Group
	e.h.mu.Unlock()
	if owner != "user" || group != user.Group {
		t.Fatalf("reuse changed the page's owner or group: %s %s", owner, group)
	}
	if _, err := e.h.Do(context.Background(), c, Params{Op: "close", Tab: user.ID}); faultCode(err) != "forbidden" {
		t.Fatalf("C closed the user's page: %v", err)
	}
}

// A refused request is answered before the page is asked: nothing of the
// page (write effects, stale-ref candidates, network summary, snapshots) can
// come back for a page the caller may not drive, and the answer names none of
// them.
func TestRefusedPageCommandsNeverReachThePageOrListCandidates(t *testing.T) {
	e, f := sessionBrowser(t)
	a, b := mustCaller("w1", "a"), mustCaller("w1", "b")
	ta, _ := sessionOpenPage(t, e, f, a, "https://agent-a/", false)
	sessionOpenPage(t, e, f, b, "https://agent-b/", false)
	user, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, "https://user-page/", false)
	arg := func(kv map[string]any) json.RawMessage { raw, _ := json.Marshal(kv); return raw }
	ops := func(tab string) []Params {
		return []Params{
			{Op: "click", Tab: tab, Args: arg(map[string]any{"ref": "e41", "snapshot": true})},
			{Op: "fill", Tab: tab, Args: arg(map[string]any{"ref": "e41", "text": "x"})},
			{Op: "select", Tab: tab, Args: arg(map[string]any{"ref": "e41", "value": "a"})},
			{Op: "find", Tab: tab, Args: arg(map[string]any{"role": "button", "name": "提交"})},
			{Op: "snapshot", Tab: tab, Args: arg(map[string]any{"diff": true})},
			{Op: "network", Tab: tab, Args: arg(map[string]any{"failed": true})},
			{Op: "goto", Tab: tab, Args: arg(map[string]any{"url": "https://hijacked/"})},
			{Op: "open", Tab: tab, Args: arg(map[string]any{"url": "https://hijacked/"})},
		}
	}
	leak := []string{"ref=", "候选", "role/name", "页面上现有", "失败汇总", "状态变化"}
	check := func(what string, msg string) {
		t.Helper()
		for _, s := range leak {
			if strings.Contains(msg, s) {
				t.Fatalf("%s: the refusal says %q: %s", what, s, msg)
			}
		}
	}
	for _, victim := range []Tab{ta, user} {
		for _, p := range ops(victim.ID) {
			_, err := e.h.Do(context.Background(), b, p)
			if err == nil {
				t.Fatalf("%s on %s by B was allowed", p.Op, victim.ID)
			}
			if c := faultCode(err); c != "forbidden" && c != "tab_not_found" {
				t.Fatalf("%s on %s by B: %v", p.Op, victim.ID, err)
			}
			check(p.Op, err.Error())
		}
		// The same through batch: each step is refused, none reaches the page.
		out, err := e.h.Do(context.Background(), b, Params{Op: "batch", Commands: ops(victim.ID)[:7]})
		if err != nil {
			t.Fatalf("batch: %v", err)
		}
		for i, s := range out.(map[string]any)["results"].([]StepResult) {
			if s.OK || len(s.Result) != 0 {
				t.Fatalf("batch step %d (%s) on %s was allowed: %+v", i, s.Op, victim.ID, s)
			}
			check(s.Op, s.Error)
		}
	}
	expectNoHostCommand(t, e)

	// An implicit command with a foreign current page is refused the same way.
	e.h.mu.Lock()
	e.h.state.Current[b.key()] = ta.ID
	e.h.mu.Unlock()
	if _, err := e.h.Do(context.Background(), b, Params{Op: "click", Args: arg(map[string]any{"ref": "e41"})}); faultCode(err) != "forbidden" {
		t.Fatalf("implicit click on a foreign current page: %v", err)
	}
	expectNoHostCommand(t, e)
}

// The user opening the same address by hand while an Agent's `ui url` link is
// pending is not the Agent's page: only the adoption that carries the link's
// token is, and it is claimed once.
func TestUIURLClaimGoesOnlyToTheAdoptionThatCarriesItsToken(t *testing.T) {
	e, f := sessionBrowser(t)
	currentShell(t, e, f)
	c := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
	const link = "https://docs.example/login"
	win := e.window(t)
	win.Subscribe("browser", "w1", nil)
	win.NextData("browser", "tabs", 5*time.Second)

	token, wait, cancel := e.h.ExpectURL(c, link)
	defer cancel()
	if token == "" {
		t.Fatal("an identifiable caller got no claim token")
	}
	byHand := adoptClaim(t, f, "w1", link+"#top", "", "")
	if byHand.Owner != "user" {
		t.Fatalf("a page the user opened by hand was claimed: %+v", byHand)
	}
	if wrong := adoptClaim(t, f, "w1", link, "", "cnot-the-token"); wrong.Owner != "user" {
		t.Fatalf("a wrong token claimed the page: %+v", wrong)
	}
	if elsewhere := adoptClaim(t, f, "w2", link, "", token); elsewhere.Owner != "user" {
		t.Fatalf("the token claimed a page of another workspace: %+v", elsewhere)
	}
	if id := wait(context.Background(), 30*time.Millisecond); id != "" {
		t.Fatalf("the link's claim was taken by %s", id)
	}

	tab := adoptClaim(t, f, "w1", link, "", token)
	if tab.Owner != "agent:r1" {
		t.Fatalf("the page opened for the link is not the Agent's: %+v", tab)
	}
	if id := wait(context.Background(), 2*time.Second); id != tab.ID {
		t.Fatalf("wait returned %q, want %s", id, tab.ID)
	}
	if _, err := e.h.Do(context.Background(), c, Params{Op: "use", Tab: tab.ID}); err != nil {
		t.Fatalf("use the claimed page: %v", err)
	}
	if _, err := e.h.Do(context.Background(), c, Params{Op: "use", Tab: byHand.ID}); faultCode(err) != "forbidden" {
		t.Fatalf("the Agent drives the page the user opened by hand: %v", err)
	}
	if again := adoptClaim(t, f, "w1", link, "", token); again.Owner != "user" {
		t.Fatalf("a claim was used twice: %+v", again)
	}

	// The window that opened the link is told which tab and group it landed
	// in, with the token it holds; nothing else announces it.
	act := decodeActivity(t, win.NextData("browser", "browserActivity", 5*time.Second).Data)
	if act["claim"] != token || act["tab"] != tab.ID || act["group"] != tab.Group || act["op"] != "open" || act["run"] != "r1" {
		t.Fatalf("activity %+v for tab %+v", act, tab)
	}
}

// Two Agents asking for the same link each get the page opened with their
// own token, whatever order the adoptions arrive in.
func TestUIURLClaimsForTheSameLinkAreToldApartByToken(t *testing.T) {
	e, f := sessionBrowser(t)
	currentShell(t, e, f)
	const link = "https://docs.example/same"
	a, b := Caller{WS: "w1", Run: "ra", Terminal: "ta"}, Caller{WS: "w1", Run: "rb", Terminal: "tb"}
	tokenA, waitA, cancelA := e.h.ExpectURL(a, link)
	defer cancelA()
	tokenB, waitB, cancelB := e.h.ExpectURL(b, link)
	defer cancelB()
	if tokenA == tokenB {
		t.Fatal("two claims share a token")
	}
	tb := adoptClaim(t, f, "w1", link, "", tokenB)
	ta := adoptClaim(t, f, "w1", link, "", tokenA)
	if tb.Owner != "agent:rb" || ta.Owner != "agent:ra" || tb.Group == ta.Group {
		t.Fatalf("claims crossed: A got %+v, B got %+v", ta, tb)
	}
	if waitA(context.Background(), time.Second) != ta.ID || waitB(context.Background(), time.Second) != tb.ID {
		t.Fatal("a wait returned the other Agent's tab")
	}
}

// A shell that predates tokens (its ready message has no `claims`) cannot
// carry one: the claim is matched by the next adoption of the same URL.
func TestUIURLClaimOnAShellWithoutTokensFallsBackToTheURL(t *testing.T) {
	e, f := sessionBrowser(t) // sessionBrowser's ready message has no claims
	c := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
	const link = "https://docs.example/legacy"
	token, wait, cancel := e.h.ExpectURL(c, link)
	defer cancel()
	if token == "" {
		t.Fatal("no token")
	}
	other := adoptClaim(t, f, "w1", "https://docs.example/other", "", "")
	tab := adoptClaim(t, f, "w1", link+"#frag", "", "")
	if other.Owner != "user" || tab.Owner != "agent:r1" {
		t.Fatalf("legacy URL match: other %+v, link %+v", other, tab)
	}
	if id := wait(context.Background(), 2*time.Second); id != tab.ID {
		t.Fatalf("wait returned %q, want %s", id, tab.ID)
	}
}

// Concurrent open + ExpectURL/adopt for a fresh caller (both new group creation
// and empty pane group takeover) must bind to a single group for c.key(), keep
// the opened tab immediately drivable, and persist a catalog that reloads cleanly.
func TestConcurrentOpenAndUIURLClaimAdoptReuseSingleGroup(t *testing.T) {
	for _, tc := range []struct {
		name    string
		usePane bool
	}{
		{name: "new_group", usePane: false},
		{name: "empty_pane_takeover", usePane: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f := sessionBrowser(t)
			currentShell(t, e, f)
			c := Caller{WS: "w1", Run: "r1", Terminal: "term1"}

			paneID := ""
			if tc.usePane {
				paneID = paneGroup(t, e).ID
			}

			openArgs, _ := json.Marshal(map[string]any{"url": "https://open.example/"})
			openCh := e.doAsync(c, Params{Op: "open", Args: openArgs})
			openCmd := f.nextCommand()
			if openCmd.Op != "open" {
				t.Fatalf("expected open command, got %+v", openCmd)
			}

			// While Hub.open is awaiting the host reply without h.mu, a `ui url`
			// claim adoption binds a group for the same caller.
			adopted := claimAdopt(t, e, f, c, "https://claim.example/", paneID)
			if tc.usePane && adopted.Group != paneID {
				t.Fatalf("expected empty pane group %s to be taken over, got %+v", paneID, adopted)
			}

			replySessionPage(f, openCmd)
			res := <-openCh
			if res.err != nil {
				t.Fatalf("open failed after concurrent adopt: %v", res.err)
			}
			opened := res.v.(map[string]any)["tab"].(Tab)
			if opened.Group != adopted.Group {
				t.Fatalf("opened tab group %q != adopted group %q (opened=%+v adopted=%+v)", opened.Group, adopted.Group, opened, adopted)
			}

			e.h.mu.Lock()
			var matched []Group
			for _, g := range e.h.state.Groups {
				if g.Session == c.key() {
					matched = append(matched, g)
				}
			}
			cur := e.h.state.Current[c.key()]
			openedInState := e.h.findLocked(opened.ID)
			adoptedInState := e.h.findLocked(adopted.ID)
			e.h.mu.Unlock()
			if len(matched) != 1 {
				t.Fatalf("expected exactly 1 group for %s, got %d: %+v", c.key(), len(matched), matched)
			}
			if matched[0].ID != adopted.Group || matched[0].Terminal != c.Terminal || matched[0].Current != opened.ID || cur != opened.ID {
				t.Fatalf("canonical group/current mismatch: group=%+v cur=%q opened=%s", matched[0], cur, opened.ID)
			}
			if openedInState == nil || adoptedInState == nil || openedInState.Group != adopted.Group || adoptedInState.Group != adopted.Group {
				t.Fatalf("tabs mismatch: opened=%+v adopted=%+v", openedInState, adoptedInState)
			}

			// Immediate use and snapshot access on the opened tab (and use on the
			// adopted tab) must succeed without returning forbidden.
			if _, err := e.h.Do(context.Background(), c, Params{Op: "use", Tab: opened.ID}); err != nil {
				t.Fatalf("use opened tab: %v", err)
			}
			snapCh := e.doAsync(c, Params{Op: "snapshot", Tab: opened.ID})
			snapCmd := f.nextCommand()
			if snapCmd.Op != "snapshot" || messageTabID(snapCmd.Tab) != opened.ID {
				t.Fatalf("expected snapshot on %s, got %+v", opened.ID, snapCmd)
			}
			f.reply(f.commandID(snapCmd), map[string]any{"snapshot": "ok"})
			if r := <-snapCh; r.err != nil {
				t.Fatalf("snapshot opened tab: %v", r.err)
			}
			if _, err := e.h.Do(context.Background(), c, Params{Op: "use", Tab: adopted.ID}); err != nil {
				t.Fatalf("use adopted tab: %v", err)
			}

			// Persisted tabs.json must reload cleanly without invalidCatalog.
			cat, err := loadCatalog(e.dir)
			if err != nil {
				t.Fatalf("loadCatalog failed: %v", err)
			}
			sessionGroups := 0
			for _, g := range cat.Groups {
				if g.Session == c.key() {
					sessionGroups++
				}
			}
			if sessionGroups != 1 {
				t.Fatalf("reloaded catalog has %d groups for %s, want 1: %+v", sessionGroups, c.key(), cat.Groups)
			}
		})
	}
}
