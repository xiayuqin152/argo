package browser

import (
	"sync"
	"testing"
	"time"
)

// reapClock holds the hub's session check back until a test runs it, and
// answers SessionGone from a set.
type reapClock struct {
	mu       sync.Mutex
	gone     map[string]bool
	pending  func()
	canceled bool
	armed    int
}

func (c *reapClock) tune(o *Options) {
	c.gone = map[string]bool{}
	o.SessionGone = func(key string) bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.gone[key]
	}
	o.AfterFunc = func(d time.Duration, f func()) func() {
		if d != sessionReapEvery {
			t := time.AfterFunc(d, f)
			return func() { t.Stop() }
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.pending, c.armed, c.canceled = f, c.armed+1, false
		return func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.canceled = true
		}
	}
}

func (c *reapClock) exit(key string) {
	c.mu.Lock()
	c.gone[key] = true
	c.mu.Unlock()
}

// tick runs the check the hub armed, as its timer would.
func (c *reapClock) tick(t *testing.T) {
	t.Helper()
	c.mu.Lock()
	f := c.pending
	c.pending = nil
	c.mu.Unlock()
	if f == nil {
		t.Fatal("the hub armed no session check")
	}
	f()
}

// An external Agent has no terminal or run whose end says it is over: when the
// process behind its session key is gone, its tabs go the way an Agent's do
// when its terminal closes (closeSession): a page the user took over becomes
// the user's, every other page and the group are removed. Sessions still alive,
// and runs and terminals, are not touched.
func TestBrowserReapsTheTabsOfAGoneSession(t *testing.T) {
	clock := &reapClock{}
	e := newBrokerEnvWith(t, clock.tune)
	f := e.dial(t)
	t.Cleanup(func() { _ = f.conn.CloseNow() })
	e.waitReady(t, f)
	f.grant(AllWorkspaces)

	gone := Caller{WS: "w1", Session: "101:7"}
	alive := Caller{WS: "w1", Session: "202:8"}
	run := Caller{WS: "w1", Run: "r1"}
	taken, _ := sessionOpenPage(t, e, f, gone, "https://taken/", false)
	other, _ := sessionOpenPage(t, e, f, gone, "https://other/", true)
	kept, _ := sessionOpenPage(t, e, f, alive, "https://alive/", false)
	managed, _ := sessionOpenPage(t, e, f, run, "https://run/", false)
	f.send(map[string]any{"type": "ui", "requestId": "hold", "ws": "w1", "tab": taken.ID, "action": "takeover", "active": true})
	f.readType("uiResult")

	clock.tick(t)
	e.h.mu.Lock()
	if e.h.findLocked(taken.ID) == nil || e.h.findLocked(other.ID) == nil || e.h.callerGroupLocked(gone) == nil {
		t.Error("a live session lost its tabs")
	}
	e.h.mu.Unlock()
	if clock.armed != 2 {
		t.Fatalf("the check was armed %d times, want it re-armed after each run", clock.armed)
	}

	clock.exit(gone.Session)
	clock.tick(t)
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	user, removed := e.h.findLocked(taken.ID), e.h.findLocked(other.ID)
	g := e.h.groupLocked(taken.Group)
	if user == nil || user.Owner != "user" || user.Takeover || removed != nil || g == nil || g.Session != "" || e.h.callerGroupLocked(gone) != nil {
		t.Errorf("gone session: taken=%+v other=%+v group=%+v", user, removed, g)
	}
	if e.h.findLocked(kept.ID) == nil || e.h.callerGroupLocked(alive) == nil || e.h.findLocked(managed.ID) == nil || e.h.callerGroupLocked(run) == nil {
		t.Error("the check touched a session that is alive, or a run")
	}
}

// A hub that cannot tell a gone session keeps every tab and arms nothing, and
// one that is closed stops checking.
func TestBrowserSessionCheckStartsAndStopsWithTheHub(t *testing.T) {
	plain := newBrokerEnv(t)
	plain.h.mu.Lock()
	armed := plain.h.stopReap != nil
	plain.h.mu.Unlock()
	if armed {
		t.Error("a hub without SessionGone armed a session check")
	}

	clock := &reapClock{}
	e := newBrokerEnvWith(t, clock.tune)
	if clock.armed != 1 {
		t.Fatalf("a new hub armed the check %d times", clock.armed)
	}
	e.h.Close()
	if !clock.canceled {
		t.Error("Close left the session check armed")
	}
	// A timer that fires after Close does nothing, not even re-arm.
	clock.tick(t)
	if clock.armed != 1 {
		t.Errorf("a closed hub re-armed the check (%d)", clock.armed)
	}
}
