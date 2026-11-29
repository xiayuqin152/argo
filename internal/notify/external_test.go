package notify

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestExternalWaitingSurvivesIncompleteObservations(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	h.targets(t, "", target(f.url, KindJSON, EventAgentQuestion))
	x := ExternalSession{Engine: "codex", ID: "session", Status: "waiting", StatusAt: h.now().Add(time.Second), Live: true, WS: "ws1"}
	list := []ExternalSession{x}
	var sourceErr error
	h.s.opts.External = func(context.Context) ([]ExternalSession, error) { return list, sourceErr }
	h.s.PollExternalOnce()
	waitOne(t, f.ch)
	sourceErr = errors.New("process table unavailable")
	list = nil
	h.s.PollExternalOnce()
	h.advance(externalSeenTTL + time.Second)
	h.s.PollExternalOnce()
	sourceErr = nil
	list = []ExternalSession{x}
	h.s.PollExternalOnce()
	list = nil // a successful short disappearance keeps the episode too
	h.s.PollExternalOnce()
	list = []ExternalSession{x}
	list[0].Status = "" // the native parser is not ready yet
	h.s.PollExternalOnce()
	list[0].Status = "busy"
	h.s.PollExternalOnce()
	list[0] = x
	h.s.PollExternalOnce()
	if h := h.s.History("", "", 0, time.Time{}); h.Total != 1 {
		t.Fatalf("one episode produced duplicate events: %+v", h)
	}
	// The retained map has both a count cap and an idle expiry.
	list = nil
	for i := 0; i < maxExternalSeen+10; i++ {
		list = append(list, ExternalSession{Engine: "codex", ID: strconv.Itoa(i), Status: "busy", Live: true})
	}
	h.s.PollExternalOnce()
	if got := len(h.s.externalSeen); got != maxExternalSeen {
		t.Fatalf("retained %d sessions, want %d", got, maxExternalSeen)
	}
	h.advance(externalSeenTTL + time.Second)
	list = nil
	h.s.PollExternalOnce()
	if got := len(h.s.externalSeen); got != 0 {
		t.Fatalf("idle episodes did not expire: %d", got)
	}
}

// feat/notify-outbox: hand started CLI sessions (the user's dominant
// workflow) use the same targets and outbox as managed Agents. A waiting
// episode notifies once, a later episode notifies again, and what existed
// before the daemon watched is baseline only.
func TestExternalSessionWaitingNotifiesOncePerEpisode(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	req := target(f.url+"/hook", KindJSON, EventAgentQuestion)
	req.IncludeBody = ptr(true)
	h.targets(t, "", req)
	now := h.now()

	var list []ExternalSession
	h.s.opts.External = func(ctx context.Context) ([]ExternalSession, error) { return list, nil }

	// A wait that began before the service watched is baseline.
	list = []ExternalSession{{Engine: "claude", ID: "s1", Title: "登录排查", Status: "waiting",
		WaitingFor: "permission prompt", StatusAt: now.Add(-time.Minute), Live: true, WS: "ws1", WSName: "演示工作区"}}
	h.s.PollExternalOnce()
	waitNone(t, f.ch, 100*time.Millisecond)

	// A new wait after the baseline is one agent.question.
	list[0].StatusAt = now.Add(time.Second)
	h.s.PollExternalOnce()
	c := waitOne(t, f.ch)
	if c.raw["event"] != EventAgentQuestion || c.raw["run"] != externalRun("claude", "s1") || c.raw["ws"] != "ws1" {
		t.Fatalf("external question: %s", c.body)
	}
	if title, _ := c.raw["title"].(string); !strings.Contains(title, "登录排查") || !strings.Contains(title, "等你回答") {
		t.Fatalf("title = %v", title)
	}
	if body, _ := c.raw["body"].(string); !strings.Contains(body, "permission prompt") || !strings.Contains(body, "终端") {
		t.Fatalf("body = %v", body)
	}
	// The same status time again (a registry heartbeat) is not a new event.
	h.s.PollExternalOnce()
	waitNone(t, f.ch, 100*time.Millisecond)

	// Leaving waiting and coming back with a new status time is a new event.
	list[0].Status = "idle"
	h.s.PollExternalOnce()
	list[0].Status = "waiting"
	list[0].StatusAt = now.Add(30 * time.Second)
	h.s.PollExternalOnce()
	waitOne(t, f.ch)

	// A session with no status time is announced when it *becomes* waiting
	// after the baseline, once per episode.
	timeless := ExternalSession{Engine: "claude", ID: "s2", Title: "第二个会话", Status: "idle", Live: true, WS: "ws1", WSName: "演示工作区"}
	list = append(list, timeless)
	h.s.PollExternalOnce()
	list[1].Status = "waiting"
	h.s.PollExternalOnce()
	waitOne(t, f.ch)
	h.s.PollExternalOnce()
	waitNone(t, f.ch, 100*time.Millisecond)

	// Not live (a finished conversation) is never an event.
	list = []ExternalSession{{Engine: "claude", ID: "s3", Title: "已结束", Status: "waiting", StatusAt: now.Add(time.Minute), Live: false, WS: "ws1"}}
	h.s.PollExternalOnce()
	waitNone(t, f.ch, 100*time.Millisecond)
}

// An external session's first sight already waiting, without a status time,
// is baseline: a restart must not replay it.
func TestExternalSessionTimelessFirstSightIsBaseline(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	h.targets(t, "", target(f.url+"/hook", KindJSON, EventAgentQuestion))
	h.s.opts.External = func(ctx context.Context) ([]ExternalSession, error) {
		return []ExternalSession{{Engine: "codex", ID: "x", Title: "手敲会话", Status: "waiting", Live: true, WS: "ws1"}}, nil
	}
	h.s.PollExternalOnce()
	waitNone(t, f.ch, 100*time.Millisecond)
}
