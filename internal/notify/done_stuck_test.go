package notify

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"loom/internal/agent/model"
)

// EX1-09 ①: agent.done is a working → done transition after the baseline,
// with the turn's reply as its body; a target that did not choose it gets
// nothing, and 「只在需要我时通知」 drops it like task.done.
func TestAgentDoneIsItsOwnEvent(t *testing.T) {
	level := ""
	f := newFake(t)
	h := fakeHarness(t, f, func(o *Options) {
		o.AgentInfo = func(run string) (AgentInfo, bool) {
			return AgentInfo{WS: "ws1", WSName: "支付", Run: run, Title: "修复登录", Reply: "改好了，测试都过了", Notify: level}, true
		}
	})
	h.targets(t, "", bodyTarget(f.url+"/done", KindJSON, EventAgentDone), target(f.url+"/other", KindJSON, EventAgentQuestion, EventAgentStuck))
	h.s.HandleAgentState("ws1", "run1", "working", h.now())
	h.s.HandleAgentState("ws1", "run1", "done", h.now())
	c := waitOne(t, f.ch)
	if c.raw["event"] != EventAgentDone || c.raw["title"] != "Argo · 支付 · 修复登录 做完了" || c.raw["body"] != "改好了，测试都过了" {
		t.Fatalf("done message: %s", c.body)
	}
	waitNone(t, f.ch, 100*time.Millisecond) // the other target did not choose it
	level = model.NotifyNeeds
	h.advance(time.Minute)
	h.s.HandleAgentState("ws1", "run1", "working", h.now())
	h.s.HandleAgentState("ws1", "run1", "done", h.now())
	waitNone(t, f.ch, 100*time.Millisecond)
}

// EX1-09 ①: agent.stuck goes out once per run, whatever the stuck flag does
// afterwards; an away-only target waits for the user to leave like every
// other event. BG368-01: a stuck start older than this Service (a tool that
// began before the target existed) is no baseline: the source only reports
// runs it saw turn stuck, and each is sent.
func TestAgentStuckOncePerRun(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, func(o *Options) {
		o.AgentInfo = func(run string) (AgentInfo, bool) {
			return AgentInfo{WS: "ws1", WSName: "支付", Run: run, Title: run, Stuck: "疑似原地打转 · go test 失败 8 次"}, true
		}
	})
	h.targets(t, "", bodyTarget(f.url+"/hook", KindJSON, EventAgentStuck))
	h.s.HandleAgentStuck("ws1", "old", h.now().Add(-time.Hour)) // its tool began before this Service
	if c := waitOne(t, f.ch); c.raw["run"] != "old" {
		t.Fatalf("an old stuck start was taken for a baseline: %s", c.body)
	}
	h.s.HandleAgentStuck("ws1", "run1", h.now())
	c := waitOne(t, f.ch)
	if c.raw["event"] != EventAgentStuck || c.raw["run"] != "run1" || c.raw["title"] != "Argo · 支付 · run1 疑似卡住" || c.raw["body"] != "疑似原地打转 · go test 失败 8 次" {
		t.Fatalf("stuck message: %s", c.body)
	}
	for i := 0; i < 3; i++ {
		h.advance(10 * time.Minute) // past every dedup window
		h.s.HandleAgentState("ws1", "run1", "working", h.now())
		h.s.HandleAgentStuck("ws1", "run1", h.now())
	}
	h.s.HandleAgentStuck("ws1", "old", h.now())
	waitNone(t, f.ch, 150*time.Millisecond)

	away := target(f.url+"/away", KindJSON, EventAgentStuck)
	away.OnlyWhenAway = ptr(true)
	h.targets(t, "", away)
	h.s.Present()
	h.s.HandleAgentStuck("ws1", "run2", h.now())
	waitNone(t, f.ch, 150*time.Millisecond)
	h.s.Leave()
	h.s.HandleAgentStuck("ws1", "run3", h.now())
	if c := waitOne(t, f.ch); c.raw["run"] != "run3" {
		t.Fatalf("away stuck: %s", c.body)
	}
	// A removed run is forgotten; its id never comes back for a new Agent.
	h.s.HandleAgentState("ws1", "run3", "", time.Time{})
	if h.s.stuckSeen("run3") {
		t.Fatal("a removed run is still remembered")
	}
}

// EX1-09 ①: one failed attempt is retried exactly once; events held by the
// rate limit are delivered later, never duplicated and never merged away.
func TestRateLimitedRetryDoesNotDuplicate(t *testing.T) {
	f := newFake(t)
	f.set(http.StatusInternalServerError, 0, 1)
	h := fakeHarness(t, f, func(o *Options) { o.RateLimit, o.RateWindow = 1, time.Minute })
	h.targets(t, "", target(f.url+"/hook", KindJSON, EventAgentDone, EventAgentStuck))
	h.s.HandleAgentStuck("ws1", "run1", h.now())
	first := waitOne(t, f.ch)
	if first.raw["run"] != "run1" {
		t.Fatalf("first attempt: %s", first.body)
	}
	h.advanceUntil(t, "重试", func() bool { return f.count() >= 2 })
	retry := waitOne(t, f.ch)
	if retry.raw["run"] != "run1" || retry.raw["event"] != EventAgentStuck {
		t.Fatalf("retry: %s", retry.body)
	}
	// The rate window counts a delivery when its success is recorded, not
	// when the endpoint receives it.
	h.waitFor(t, "重试成功入账", func() bool {
		return len(h.s.History("", outboxSent, 0, time.Time{}).Records) == 1
	})
	for i := 0; i < 3; i++ {
		run := fmt.Sprintf("held-%d", i)
		h.s.HandleAgentState("ws1", run, "working", h.now())
		h.s.HandleAgentState("ws1", run, "done", h.now())
		h.s.HandleAgentStuck("ws1", "run1", h.now()) // already sent: not even held
	}
	time.Sleep(150 * time.Millisecond)
	if got := f.count(); got != 2 {
		t.Fatalf("requests in the window = %d, want 2 (one failure, one retry)", got)
	}
	seen := map[string]bool{}
	for i := 0; i < 3; i++ {
		h.advance(61 * time.Second)
		c := waitOne(t, f.ch)
		if c.raw["event"] != EventAgentDone {
			t.Fatalf("held event = %v", c.raw["event"])
		}
		seen[fmt.Sprint(c.raw["run"])] = true
		// The send enters the rolling rate window when its result is
		// recorded, not when the endpoint receives it.
		h.waitFor(t, "本次投递入账", func() bool {
			return len(h.s.History("", outboxSent, 0, time.Time{}).Records) == i+2
		})
	}
	for i := 0; i < 3; i++ {
		if !seen[fmt.Sprintf("held-%d", i)] {
			t.Fatalf("held message lost: %v", seen)
		}
	}
	waitNone(t, f.ch, 100*time.Millisecond)
}

// A turn shorter than the Agent poll is seen as done → done with a later
// state time (the working phase fell between two polls): still one
// agent.done per turn; the same done event again is not.
func TestShortTurnBetweenPollsIsStillDone(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, nil)
	h.targets(t, "", target(f.url+"/hook", KindJSON, EventAgentDone))
	t1 := h.now()
	h.s.HandleAgentState("ws1", "run1", "working", t1)
	h.s.HandleAgentState("ws1", "run1", "done", t1)
	waitOne(t, f.ch)
	h.s.HandleAgentState("ws1", "run1", "done", t1) // the same event again
	waitNone(t, f.ch, 100*time.Millisecond)
	h.advance(time.Minute)
	h.s.HandleAgentState("ws1", "run1", "done", h.now()) // a whole turn between polls
	waitOne(t, f.ch)
	waitNone(t, f.ch, 100*time.Millisecond)
}

// BG376-01: only a turn that finished is agent.done. A turn the user broke
// off (Esc, the phone's 「打断」: done, interrupted) and the card's 「重置状态」
// (shown done from the reset) send nothing; a normal turn sends once.
func TestAgentDoneSkipsInterruptedAndReset(t *testing.T) {
	f := newFake(t)
	h := fakeHarness(t, f, func(o *Options) {
		o.AgentInfo = func(run string) (AgentInfo, bool) {
			return AgentInfo{WS: "ws1", Run: run, Title: run, Interrupted: run == "broken", Reset: run == "reset"}, true
		}
	})
	h.targets(t, "", target(f.url+"/hook", KindJSON, EventAgentDone))
	for _, run := range []string{"broken", "reset", "finished"} {
		h.s.HandleAgentState("ws1", run, "working", h.now())
		h.s.HandleAgentState("ws1", run, "done", h.now())
	}
	if c := waitOne(t, f.ch); c.raw["run"] != "finished" {
		t.Fatalf("sent %s", c.body)
	}
	waitNone(t, f.ch, 150*time.Millisecond)
}

// Bug #34: an Interrupted or Reset done transition sends nothing and must not
// stamp rt.sent["done"] into the 30s dedup window, so a follow-up turn on the
// same run that genuinely finishes within DedupWindow still emits agent.done.
func TestInterruptedAndResetDoneDoNotPoisonDedupWindow(t *testing.T) {
	for _, tc := range []struct {
		name        string
		interrupted bool
		reset       bool
		shortTurn   bool // true: done -> done without intermediate working poll
	}{
		{name: "interrupted then working-done", interrupted: true},
		{name: "interrupted then short done-done", interrupted: true, shortTurn: true},
		{name: "reset then working-done", reset: true},
		{name: "reset then short done-done", reset: true, shortTurn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			suppressed := true
			infoCalls := 0
			f := newFake(t)
			h := fakeHarness(t, f, func(o *Options) {
				o.AgentInfo = func(run string) (AgentInfo, bool) {
					infoCalls++
					return AgentInfo{
						WS:          "ws1",
						WSName:      "支付",
						Run:         run,
						Title:       "跟进任务",
						Reply:       "真正完成了",
						Interrupted: suppressed && tc.interrupted,
						Reset:       suppressed && tc.reset,
					}, true
				}
			})
			h.targets(t, "", bodyTarget(f.url+"/done", KindJSON, EventAgentDone))

			t1 := h.now()
			h.s.HandleAgentState("ws1", "run1", "working", t1)
			h.s.HandleAgentState("ws1", "run1", "done", t1)
			// Duplicate snapshot of the same suppressed done event should be ignored without calling AgentInfo again.
			h.s.HandleAgentState("ws1", "run1", "done", t1)
			waitNone(t, f.ch, 100*time.Millisecond)
			if infoCalls != 1 {
				t.Fatalf("AgentInfo calls on suppressed done + duplicate = %d, want 1", infoCalls)
			}

			// Real follow-up turn finishes 5 seconds later (well within 30s DedupWindow).
			suppressed = false
			h.advance(5 * time.Second)
			t2 := h.now()
			if !tc.shortTurn {
				h.s.HandleAgentState("ws1", "run1", "working", t2)
			}
			h.s.HandleAgentState("ws1", "run1", "done", t2)

			c := waitOne(t, f.ch)
			if c.raw["event"] != EventAgentDone || c.raw["run"] != "run1" || c.raw["body"] != "真正完成了" {
				t.Fatalf("unexpected follow-up done message: %s", c.body)
			}

			// A second real done within DedupWindow after a real send must still be deduplicated.
			h.advance(5 * time.Second)
			t3 := h.now()
			h.s.HandleAgentState("ws1", "run1", "working", t3)
			h.s.HandleAgentState("ws1", "run1", "done", t3)
			waitNone(t, f.ch, 100*time.Millisecond)
		})
	}
}
