package browser

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/events/eventstest"
)

// takenTab opens an Agent tab and lets the fake host report the user took it.
func takenTab(t *testing.T, e *brokerEnv, f *fakeHost) string {
	t.Helper()
	e.waitReady(t, f)
	f.grant("w1")
	tab := openTab(t, e, f)
	f.send(map[string]any{"type": "ui", "requestId": "take", "action": "takeover", "tab": tab, "ws": "w1", "active": true})
	f.readMap("uiResult")
	return tab
}

func (e *brokerEnv) tab(id string) Tab {
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	return *e.h.findLocked(id)
}

// idleReport sends the host's report and waits until the server has it.
func (e *brokerEnv) idleReport(t *testing.T, f *fakeHost, tab string, idle bool) {
	t.Helper()
	f.send(map[string]any{"type": "takeoverIdle", "tab": tab, "idle": idle})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		e.h.mu.Lock()
		got := e.h.host.idle[tab]
		e.h.mu.Unlock()
		if got == idle {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("idle report not applied")
}

func click(e *brokerEnv) chan error {
	done := make(chan error, 1)
	go func() {
		_, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "click", Args: json.RawMessage(`{"ref":"e1"}`)})
		done <- err
	}()
	return done
}

// The host reported the user gave the tab no input for 5 minutes: the Agent
// asking for it gets it back, and its write runs instead of failing.
func TestTakeoverIdleTabIsHandedBackToTheAgentThatAsks(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	tab := takenTab(t, e, f)
	e.idleReport(t, f, tab, true)
	sub := e.events(t, "w1")
	done := click(e)
	// The released catalog reaches the host before the command it allows.
	sawRelease := false
	for {
		m := f.read()
		if m.Type == "catalog" && takeoverIn(m, tab) == false {
			sawRelease = true
		}
		if m.Type == "command" {
			if !sawRelease {
				t.Fatal("command before the released catalog")
			}
			if m.Op != "click" || messageTabID(m.Tab) != tab {
				t.Fatalf("command %+v", m)
			}
			f.reply(f.commandID(m), map[string]any{})
			break
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := e.tab(tab); got.Takeover || got.AgentWaiting {
		t.Fatalf("tab after release %+v", got)
	}
	sub.waitTab(t, tab, func(m map[string]any) bool { return m["takeover"] == false })
	b, _ := os.ReadFile(filepath.Join(e.dir, "tabs.json"))
	if strings.Contains(string(b), `"takeover":true`) {
		t.Fatalf("release not saved: %s", b)
	}
	// The report was for that takeover only: taking it again needs a new one.
	f.send(map[string]any{"type": "ui", "requestId": "again", "action": "takeover", "tab": tab, "ws": "w1", "active": true})
	f.readMap("uiResult")
	if err := <-click(e); err == nil || !strings.Contains(err.Error(), ErrTakeover) {
		t.Fatalf("stale idle report released a new takeover: %v", err)
	}
}

// No idle report (the user is on the tab, or an older Mac app): the write is
// refused at once and the tab says the Agent is waiting, until handed back.
func TestTakeoverInUseMarksAgentWaiting(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	tab := takenTab(t, e, f)
	sub := e.events(t, "w1")
	start := time.Now()
	err := <-click(e)
	if err == nil || !strings.Contains(err.Error(), ErrTakeover) || exitCode(err) != 1 {
		t.Fatalf("write while the user holds the tab: %v", err)
	}
	t.Logf("refusal: %v", time.Since(start))
	if got := e.tab(tab); !got.Takeover || !got.AgentWaiting {
		t.Fatalf("tab %+v", got)
	}
	// The page learns it from the tabs event, the Mac from the catalog.
	sub.waitTab(t, tab, func(m map[string]any) bool { return m["agentWaiting"] == true })
	for {
		if m := f.read(); m.Type == "catalog" && waitingIn(m, tab) {
			break
		}
	}
	// A second refusal does not publish again.
	time.Sleep(50 * time.Millisecond)
	before := sub.count()
	if err := <-click(e); err == nil {
		t.Fatal("second write allowed")
	}
	time.Sleep(50 * time.Millisecond)
	if sub.count() != before {
		t.Fatal("unchanged waiting state was published again")
	}
	f.send(map[string]any{"type": "ui", "requestId": "back", "action": "takeover", "tab": tab, "ws": "w1", "active": false})
	f.readMap("uiResult")
	if got := e.tab(tab); got.Takeover || got.AgentWaiting {
		t.Fatalf("hand-back left %+v", got)
	}
}

// The user came back to the tab: the host withdraws its report and the tab
// stays the user's.
func TestTakeoverIdleReportWithdrawnOnUse(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	tab := takenTab(t, e, f)
	e.idleReport(t, f, tab, true)
	e.idleReport(t, f, tab, false)
	if err := <-click(e); err == nil || !strings.Contains(err.Error(), ErrTakeover) {
		t.Fatalf("write after the user came back: %v", err)
	}
	if got := e.tab(tab); !got.Takeover || !got.AgentWaiting {
		t.Fatalf("tab %+v", got)
	}
}

// The user hands the tab back and takes it again: the idle report was about
// the earlier takeover and must not release the new one.
func TestTakeoverIdleReportEndsWithTheTakeover(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	tab := takenTab(t, e, f)
	e.idleReport(t, f, tab, true)
	for _, active := range []bool{false, true} {
		f.send(map[string]any{"type": "ui", "requestId": "toggle", "action": "takeover", "tab": tab, "ws": "w1", "active": active})
		f.readMap("uiResult")
	}
	if err := <-click(e); err == nil || !strings.Contains(err.Error(), ErrTakeover) {
		t.Fatalf("new takeover released by an old idle report: %v", err)
	}
}

// A help request (ask-user) is the user's until they answer it, even if the
// host saw no input.
func TestTakeoverAskUserIsNotReleased(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	tab := takenTab(t, e, f)
	e.idleReport(t, f, tab, true)
	e.h.mu.Lock()
	e.h.asks = map[string]bool{tab: true}
	e.h.mu.Unlock()
	if err := <-click(e); err == nil || !strings.Contains(err.Error(), ErrTakeover) {
		t.Fatalf("write during ask-user: %v", err)
	}
	if got := e.tab(tab); !got.Takeover || got.AgentWaiting {
		t.Fatalf("ask-user tab %+v", got)
	}
}

// An idle report for a tab that is not taken over, or from a replaced host,
// is not kept.
func TestTakeoverIdleReportNeedsATakenTab(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	f.grant("w1")
	tab := openTab(t, e, f)
	f.send(map[string]any{"type": "takeoverIdle", "tab": tab, "idle": true})
	f.send(map[string]any{"type": "resync", "revision": f.rev})
	f.readMap("catalog")
	e.h.mu.Lock()
	kept := e.h.host.idle[tab]
	e.h.mu.Unlock()
	if kept {
		t.Fatal("idle report kept for a tab that is not taken over")
	}
}

// UK-F1 (D72): the live tabs.json shape (2026-11-05), two tabs saved with
// takeover:true. A loomd restart keeps the user's takeover, so an Agent write
// is still refused and a read still works; only the session flag
// agentWaiting is cleared.
func TestTakeoverSurvivesARestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	raw := `{"version":1,"next":10,"nextRef":1,"revision":7,"tabs":[
{"id":"t3","ws":"w1","order":0,"url":"https://accounts.google.com/","title":"登录","owner":"user","active":false,"takeover":true,"created":"2026-11-03T03:22:29Z"},
{"id":"t9","ws":"w1","order":1,"url":"https://cloud.corp.example/tce/","title":"云引擎","owner":"agent:20261101-194325-056061a3","active":false,"takeover":true,"agentWaiting":true,"loading":true,"created":"2026-11-03T13:43:56Z"}],
"current":{},"active":{},"origins":{}}`
	if err := os.WriteFile(filepath.Join(dir, "tabs.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	h, err := New(Options{Layout: Layout{State: dir}, Workspace: func(string) error { return nil }, Token: func() string { return brokerToken }})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.mu.Lock()
	for _, tab := range h.state.Tabs {
		if !tab.Takeover || tab.AgentWaiting || tab.Loading {
			t.Errorf("%s after restart: %+v", tab.ID, tab)
		}
	}
	h.mu.Unlock()
	// The Agent that owns t9 still cannot write while the user holds it.
	if _, err := h.Do(context.Background(), mustCaller("w1", "20261101-194325-056061a3"), Params{Op: "reload", Tab: "t9"}); err == nil || !strings.Contains(err.Error(), ErrTakeover) {
		t.Fatalf("Agent write on t9 after restart: %v", err)
	}
	// The user's own page is not an Agent's to drive at all.
	if _, err := h.Do(context.Background(), mustCaller("w1", "20261101-194325-056061a3"), Params{Op: "reload", Tab: "t3"}); faultCode(err) != "forbidden" {
		t.Fatalf("Agent write on the user's page t3 after restart: %v", err)
	}
	// Reads stay allowed (no host here, so they stop at the connection, not at takeover).
	if _, err := h.Do(context.Background(), mustCaller("w1", "20261101-194325-056061a3"), Params{Op: "snapshot", Tab: "t9"}); err == nil || strings.Contains(err.Error(), ErrTakeover) {
		t.Fatalf("read after restart: %v", err)
	}
}

func catalogTab(m hostMessage, tab string) map[string]any {
	list, _ := m.Catalog["tabs"].([]any)
	for _, v := range list {
		if t, _ := v.(map[string]any); t["id"] == tab {
			return t
		}
	}
	return nil
}

func waitingIn(m hostMessage, tab string) bool { return catalogTab(m, tab)["agentWaiting"] == true }

// takeoverIn is nil when the catalog does not list the tab.
func takeoverIn(m hostMessage, tab string) any { return catalogTab(m, tab)["takeover"] }

type eventSub struct {
	mu   sync.Mutex
	msgs []map[string]any
}

// events records every browser event of one workspace, as the page sees them
// on its "browser" subscription of the window socket.
func (e *brokerEnv) events(t *testing.T, ws string) *eventSub {
	t.Helper()
	host := strings.TrimPrefix(e.srv.URL, "http://")
	c := eventstest.Dial(t, host, eventstest.Header(host, brokerToken), nil)
	feed := c.Open("browser", ws, nil)
	s := &eventSub{}
	go func() {
		for {
			b, err := feed.Read(time.Hour)
			if err != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(b, &m) != nil {
				continue
			}
			s.mu.Lock()
			s.msgs = append(s.msgs, m)
			s.mu.Unlock()
		}
	}()
	return s
}

func (s *eventSub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.msgs)
}

func (s *eventSub) waitTab(t *testing.T, tab string, ok func(map[string]any) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		for _, m := range s.msgs {
			list, _ := m["tabs"].([]any)
			for _, v := range list {
				if tm, _ := v.(map[string]any); m["type"] == "tabs" && tm["id"] == tab && ok(tm) {
					s.mu.Unlock()
					return
				}
			}
		}
		s.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("tabs event never matched")
}

// UD04-4: two Agent writes reach an idle tab together. The first hands it
// back; the second finds it already back and must run, not get a false 409.
func TestTakeoverSecondWriteOnAReleasedTabRuns(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	tab := takenTab(t, e, f)
	e.idleReport(t, f, tab, true)
	if !e.h.releaseIdleTakeover("w1", tab) {
		t.Fatal("first write did not get the idle tab")
	}
	// The second write read Takeover before the first released it.
	if !e.h.releaseIdleTakeover("w1", tab) {
		t.Fatal("second write on the tab that is already back was refused")
	}
	// Still refused when the tab is the user's again, or a help request holds it.
	f.send(map[string]any{"type": "ui", "requestId": "again", "action": "takeover", "tab": tab, "ws": "w1", "active": true})
	f.readMap("uiResult")
	if e.h.releaseIdleTakeover("w1", tab) {
		t.Fatal("a new takeover was released without an idle report")
	}
	e.h.mu.Lock()
	setTakeover(e.h.findLocked(tab), false)
	e.h.asks = map[string]bool{tab: true}
	e.h.mu.Unlock()
	if e.h.releaseIdleTakeover("w1", tab) {
		t.Fatal("a tab held by ask-user passed")
	}
}
