package server

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/events"
	"loom/internal/watch"
)

// fakeFeeder is a feature package that feeds the window socket the way the ui
// bus, the bridge and the browser hub do.
type fakeFeeder struct{ fed chan struct{} }

func (fakeFeeder) Register(*http.ServeMux) {}
func (f fakeFeeder) Feed(m *events.Mux) {
	m.Add("fake", fakeSource{}, events.Options{})
	close(f.fed)
}

type fakeSource struct{}

func (fakeSource) Open(req events.Request, sink events.Sink) (events.Subscription, error) {
	sink.Send([]byte(`{"type":"hello-fake"}`))
	return fakeSub{}, nil
}

type fakeSub struct{}

func (fakeSub) Close()                  {}
func (fakeSub) Inbound(json.RawMessage) {}

func TestFeaturePackagesFeedTheWindowSocket(t *testing.T) {
	if isolate(t) {
		return
	}
	fed := make(chan struct{})
	e := newEnv(t, fakeFeeder{fed})
	e.api(http.MethodGet, "/api/health", nil, nil) // builds the handler, which registers the feeds
	select {
	case <-fed:
	case <-time.After(5 * time.Second):
		t.Fatal("the server never asked the feature package for its feeds")
	}
	id := e.workspace(e.home)
	c := e.window(t)
	c.Subscribe("fake", id, nil)
	if f := c.NextData("fake", "hello-fake", 5*time.Second); f.WS != id {
		t.Fatalf("%+v", f)
	}
	c.Subscribe("no-such-feed", id, nil)
	if f := c.NextError("no-such-feed", 5*time.Second); f.Code != events.CodeUnsupported {
		t.Fatalf("%+v", f)
	}
}

// Every feed validates its workspace like its own endpoint did.
func TestFeedsRefuseUnknownWorkspaces(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.window(t)
	for _, src := range []string{"watch", "background"} {
		c.Subscribe(src, "no-such-workspace", nil)
		if f := c.NextError(src, 5*time.Second); f.Code != events.CodeNotFound || f.WS != "no-such-workspace" {
			t.Fatalf("%s unknown workspace: %+v", src, f)
		}
		c.Subscribe(src, "", nil)
		if f := c.NextError(src, 5*time.Second); f.Code != events.CodeInvalid {
			t.Fatalf("%s no workspace: %+v", src, f)
		}
	}
	// A background profile the workspace cannot use is a refusal in the list, as before.
	if c.Closed() {
		t.Fatal("refusals closed the window socket")
	}
}

// A page cannot watch another workspace's roots through its own workspace's
// subscription, and cannot reach one by subscribing to a foreign workspace.
func TestWatchScopeIsCheckedAgainstTheSubscribedWorkspace(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	wsA, wsB := e.workspace(a), e.workspace(b)
	c := e.window(t)
	c.Subscribe("watch", wsA, map[string]any{"roots": []string{b}})
	if f := c.NextError("watch", 5*time.Second); f.Code != events.CodeForbidden {
		t.Fatalf("a root of another workspace: %+v", f)
	}
	c.Subscribe("watch", wsB, map[string]any{"roots": []string{a}})
	if f := c.NextError("watch", 5*time.Second); f.Code != events.CodeForbidden {
		t.Fatalf("the other way round: %+v", f)
	}
	c.Subscribe("watch", wsA, map[string]any{"roots": []string{filepath.Join(a, "src")}})
	if f := c.NextError("watch", 5*time.Second); f.Code != events.CodeForbidden {
		t.Fatalf("a directory inside a root: %+v", f)
	}
	c.Quiet(200 * time.Millisecond) // nothing was subscribed behind the refusals
	c.Subscribe("watch", wsA, map[string]any{"roots": []string{a}})
	if f := c.NextData("watch", "git", 5*time.Second); f.WS != wsA {
		t.Fatalf("own root: %+v", f)
	}
}

// Moving the window to another context subscribes again on the same socket:
// the new roots get their snapshot and their live events, the roots that left
// get none, and a root both contexts share keeps delivering without a gap.
func TestWatchFollowsTheContextOnOneSocket(t *testing.T) {
	if isolate(t) {
		return
	}
	watch.FileDebounce = 20 * time.Millisecond
	watch.GitDebounce = 50 * time.Millisecond
	e := newEnv(t)
	c := e.container()
	v := e.projectFixture(c, "w")
	amain := filepath.Join(c, "repos", "a", "main")
	afeat := filepath.Join(c, "repos", "a", "worktrees", "feat")
	bmain := filepath.Join(c, "repos", "b", "main")
	win := e.window(t)
	gitRoots := func(sub uint64, want ...string) {
		t.Helper()
		for _, root := range want {
			deadline := time.Now().Add(10 * time.Second)
			f := win.NextData("watch", "git", time.Until(deadline))
			// A live event from the previous subscription can already be in
			// the socket when the new subscription's snapshot is requested.
			for f.Sub != sub {
				f = win.NextData("watch", "git", time.Until(deadline))
			}
			var ev struct{ Root string }
			if err := json.Unmarshal(f.Data, &ev); err != nil || ev.Root != root || f.WS != v.ID {
				t.Fatalf("git event %s %+v, want root %s of %s", f.Data, f, root, v.ID)
			}
		}
	}
	sub := win.Subscribe("watch", v.ID, map[string]any{"roots": []string{amain, afeat}})
	gitRoots(sub, amain, afeat)
	// Switch to a context that shares amain and adds bmain.
	sub = win.Subscribe("watch", v.ID, map[string]any{"roots": []string{amain, bmain}})
	gitRoots(sub, amain, bmain)
	eventually(t, "watches in place", func() bool { return e.s.watches.Watching(amain) && e.s.watches.Watching(bmain) })
	// afeat left the scope: its changes are not this window's business.
	git(t, afeat, "checkout", "-qb", "left-behind")
	for deadline := time.Now().Add(400 * time.Millisecond); ; {
		f, err := win.TryNext(time.Until(deadline))
		if err != nil {
			break
		}
		if strings.Contains(string(f.Data), afeat) {
			t.Fatalf("an event for a root that left the scope: %s", f.Data)
		}
	}
	// The shared and the new root keep delivering.
	git(t, amain, "checkout", "-qb", "shared")
	for {
		f := win.NextData("watch", "git", 10*time.Second)
		var ev struct{ Root string }
		json.Unmarshal(f.Data, &ev)
		if ev.Root == amain {
			break
		}
		if ev.Root == afeat {
			t.Fatalf("an event for a root that left the scope: %s", f.Data)
		}
	}
	git(t, bmain, "checkout", "-qb", "new-root")
	for {
		f := win.NextData("watch", "git", 10*time.Second)
		var ev struct{ Root string }
		json.Unmarshal(f.Data, &ev)
		if ev.Root == bmain {
			break
		}
	}
	// Switching back is a new subscription with a fresh snapshot of its roots.
	sub = win.Subscribe("watch", v.ID, map[string]any{"roots": []string{amain, afeat}})
	gitRoots(sub, amain, afeat)
}

// A window that goes away takes its subscriptions with it.
func TestClosingTheWindowEndsItsFeeds(t *testing.T) {
	if isolate(t) {
		return
	}
	old := backgroundEvery
	backgroundEvery = 20 * time.Millisecond
	t.Cleanup(func() { backgroundEvery = old })
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	for range 5 {
		w := e.window(t)
		w.Subscribe("watch", id, map[string]any{"roots": []string{a}})
		w.Subscribe("background", id, nil)
		w.NextData("watch", "git", 5*time.Second)
		w.Conn.CloseNow()
	}
	eventually(t, "feed goroutines gone", func() bool {
		return len(goroutinesIn("server.watchFeed.Open", "server.backgroundFeed.Open")) == 0
	})
}

func TestWindowSocketSeesOnlyItsOwnSubscriptions(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	wsA, wsB := e.workspace(a), e.workspace(b)
	one, two := e.window(t), e.window(t)
	one.Subscribe("watch", wsA, map[string]any{"roots": []string{a}})
	two.Subscribe("watch", wsB, map[string]any{"roots": []string{b}})
	f1, f2 := one.NextData("watch", "git", 5*time.Second), two.NextData("watch", "git", 5*time.Second)
	if f1.WS != wsA || f2.WS != wsB || !strings.Contains(string(f1.Data), a) || !strings.Contains(string(f2.Data), b) {
		t.Fatalf("%+v %+v", f1, f2)
	}
}

// R-1: the background list comes from the CLI (`claude agents --json`, up to
// 3 s). Its first message is that list and nothing of the feed comes before
// it, but the listing runs on the subscription's own goroutine: the window's
// read loop, which every other feed's subscribe and message passes through,
// does not wait for the CLI.
func TestBackgroundListIsTheFirstMessageAndASlowCLIHoldsBackNoOtherFeed(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	native, _ := e.backgroundCLIs()
	a, _ := e.repos()
	id := e.workspace(a)
	backgroundFixture(t, native, bgJob("job123", a))
	// The CLI answers only once the test lets it.
	release := filepath.Join(e.home, "release")
	write(t, native, `#!/bin/sh
case "$1" in
  --version) echo '2.1.289 (Claude Code)';;
  agents) while [ ! -e "`+release+`" ]; do /bin/sleep 0.01; done; /bin/cat "$0.json";;
  *) exit 9;;
esac
`)
	c := e.window(t)
	c.Subscribe("background", id, nil)
	c.Subscribe("watch", id, map[string]any{"roots": []string{a}})
	for {
		f, err := c.TryNext(2 * time.Second)
		if err != nil {
			t.Fatalf("watch snapshot while the CLI runs: %v (the read loop waits for the background listing)", err)
		}
		if f.Src == "background" {
			t.Fatalf("background frame before the CLI answered: %+v", f)
		}
		if f.Src == "watch" && f.DataType() == "git" {
			break
		}
	}
	write(t, release, "")
	for {
		f := c.Next(5 * time.Second)
		if f.Src != "background" {
			continue
		}
		var list backgroundList
		if f.Type != "" || json.Unmarshal(f.Data, &list) != nil || list.Error != "" || len(list.Sessions) != 1 || list.Sessions[0].ID != "job123" {
			t.Fatalf("first background frame %+v; want the CLI's list", f)
		}
		break
	}
}

// Every background list names the CLI the subscription asked for, also when
// that CLI cannot list: the page drops the lists of an earlier CLI choice by it.
func TestBackgroundListNamesTheRequestedCLIEvenWhenItFails(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	e.backgroundCLIs()
	a, _ := e.repos()
	id := e.workspace(a)
	c := e.window(t)
	for _, profile := range []string{"Codex", "Gemini CC"} {
		c.Subscribe("background", id, map[string]any{"profile": profile})
		var list backgroundList
		for {
			f := c.Next(5 * time.Second)
			if f.Src == "background" && f.Type == "" && json.Unmarshal(f.Data, &list) == nil {
				break
			}
		}
		if list.Profile != profile || (profile == "Codex") != (list.Error != "") {
			t.Fatalf("%s: %+v", profile, list)
		}
	}
}
