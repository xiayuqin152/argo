package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
)

// EX1-09: OnAgentStuck fires on each off → on edge of the event's stuck
// flag, with when the run started looking stuck; repeats, a recovery, other
// event kinds and a run first seen already stuck do not fire.
func TestOnAgentStuckFiresOnTheEdge(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	type fired struct {
		run   string
		since time.Time
	}
	got := make(chan fired, 16)
	stop := e.s.OnAgentStuck(func(ws, run string, since time.Time) { got <- fired{run, since} })
	defer stop()
	time.Sleep(300 * time.Millisecond) // its snapshot (no runs here) is taken
	t1 := time.Date(2026, 11, 6, 9, 0, 0, 0, time.UTC)
	stuck := func(rev string, on bool) agentEvent {
		ev := agentEvent{Run: "run1", WS: "ws", Revision: rev, State: "working", Stuck: on}
		if on {
			ev.stuckAt = t1
		}
		return ev
	}
	for _, ev := range []agentEvent{
		stuck("r1", false),
		stuck("r2", true), // fires
		stuck("r3", true),
		{Terminal: "term-x", Title: "renamed"},
		stuck("r4", false),
		stuck("r5", true), // fires again: the notifier keeps once per run
		{Run: "run1", WS: "ws", Removed: true},
		{Run: "run1", WS: "ws", Revision: "r6", State: "working", Stuck: true, stuckAt: t1.Add(time.Hour)}, // first sight, already stuck: baseline
	} {
		e.s.agents.publish(ev)
	}
	want := []time.Time{t1, t1}
	for i, w := range want {
		select {
		case f := <-got:
			if f.run != "run1" || !f.since.Equal(w) {
				t.Fatalf("fire %d = %+v, want since %v", i, f, w)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("fire %d missing", i)
		}
	}
	select {
	case f := <-got:
		t.Fatalf("extra fire %+v", f)
	case <-time.After(150 * time.Millisecond):
	}
}

// The event built from a team view carries the stuck start (data, not
// identity), and agent.stuck's body uses the sidebar's words.
func TestStuckNoticeText(t *testing.T) {
	now := time.Date(2026, 11, 6, 9, 30, 0, 0, time.UTC)
	since := now.Add(-12 * time.Minute)
	v := teamView{Stuck: &stuckView{Suspected: true, Reason: "tool", Since: since}}
	v.State = state.Working
	ev := newAgentEvent("r", "ws", v)
	if !ev.Stuck || !ev.stuckAt.Equal(since) || !ev.sameAs(agentEvent{Run: "r", WS: "ws", State: "working", Stuck: true}) {
		t.Fatalf("event: %+v", ev)
	}
	for _, c := range []struct {
		v    *stuckView
		want string
	}{
		{nil, ""},
		{&stuckView{Suspected: true, Reason: "tool", Since: since}, "疑似卡住 · 已用 12 分钟"},
		{&stuckView{Suspected: true, Reason: "silent", Since: now.Add(-20 * time.Second)}, "疑似卡住 · 1 分钟没有 hook 也没有输出"},
		{&stuckView{Suspected: true, Reason: "loop", Action: "go test ./x", Failures: 8}, "疑似原地打转 · go test ./x 失败 8 次"},
		{&stuckView{Suspected: true, Reason: "loop", Failures: 6}, "疑似原地打转 · 同一操作 失败 6 次"},
	} {
		if got := stuckNoticeText(c.v, now); got != c.want {
			t.Errorf("%+v: %q, want %q", c.v, got, c.want)
		}
	}
}

// BG368-01: the baseline is what a subscriber finds already stuck, not the
// stuck run's start. A tool that began nearly ten minutes before the
// subscription and turns stuck after it fires once (with the old start); a
// subscriber that arrives while the run is already stuck records it and
// stays quiet through later changes.
func TestOnAgentStuckBaselineIsTheFirstObservation(t *testing.T) {
	if isolate(t) {
		return
	}
	// An unchanged view is rebuilt after viewMaxAge; that rebuild is what
	// turns a silent long tool stuck. Register restore via t.Cleanup before
	// newEnvWith so LIFO cleanup stops server goroutines before restoring it.
	origViewMaxAge := viewMaxAge
	t.Cleanup(func() { viewMaxAge = origViewMaxAge })
	viewMaxAge = 200 * time.Millisecond
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	write(t, filepath.Join(bin, "fakecc"), "#!/bin/sh\nexec sleep 60\n")
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": m.RootSessionID, "source": "startup"})
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": m.RootSessionID})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working && c.Stuck == nil })
	appendEvent := func(ev providers.HookEvent) {
		t.Helper()
		dir, err := store.Dir(run)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(ev)
		f, err := os.OpenFile(filepath.Join(dir, "events.jsonl"), os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	type fired struct {
		run   string
		since time.Time
	}
	listen := func() (chan fired, func()) {
		ch := make(chan fired, 8)
		return ch, e.s.OnAgentStuck(func(_, run string, since time.Time) { ch <- fired{run, since} })
	}
	// The poll already runs for another listener (an open page). The tool
	// began 4 s short of the stuck threshold, and the poll has shown it
	// running: the flip comes from time alone, as the only event this new
	// subscriber gets for the run.
	stopPage := e.s.OnAgentState(func(string, string, string, time.Time) {})
	defer stopPage()
	old := time.Now().Add(-state.StuckAfter + 4*time.Second).UTC()
	appendEvent(providers.HookEvent{Received: old, Event: "PreToolUse", SessionID: m.RootSessionID, Tool: "Bash", ToolUseID: "slow", Activity: "go test ./..."})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.Busy != nil && c.Stuck == nil })
	time.Sleep(300 * time.Millisecond) // the poll has published the busy run
	early, stopEarly := listen()
	defer stopEarly()
	select {
	case f := <-early:
		if f.run != run || f.since.Sub(old).Abs() > time.Second {
			t.Fatalf("fired %+v, want %s since %v", f, run, old)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("a run that turned stuck after the subscription did not fire")
	}
	late, stopLate := listen()
	defer stopLate()
	time.Sleep(150 * time.Millisecond)
	// The run changes while still stuck: a new event for the late subscriber.
	appendEvent(providers.HookEvent{Received: time.Now().UTC(), Event: "Notification", SessionID: m.RootSessionID, Message: "still going"})
	select {
	case f := <-late:
		t.Fatalf("a run already stuck at subscription fired: %+v", f)
	case <-time.After(time.Second):
	}
}

// BG376-01: the notice info tells a turn the user broke off and a 「重置状态」
// from a turn that finished.
func TestAgentNoticeTellsInterruptedAndReset(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	write(t, filepath.Join(filepath.Dir(e.s.Exe), "fakecc"), "#!/bin/sh\nexec sleep 60\n")
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": m.RootSessionID, "source": "startup"})
	turn := func() {
		sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": m.RootSessionID})
		waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working })
	}
	notice := func() AgentNoticeInfo {
		t.Helper()
		info, ok := e.s.AgentNotice(run)
		if !ok {
			t.Fatal("no notice info")
		}
		return info
	}
	turn()
	sendHook(t, map[string]any{"hook_event_name": "Stop", "session_id": m.RootSessionID})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Done })
	if n := notice(); n.Interrupted || n.Reset {
		t.Fatalf("a finished turn: %+v", n)
	}
	turn()
	e.api(http.MethodPost, "/api/agents/"+run+"/reset", map[string]any{}, nil)
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Done })
	if n := notice(); !n.Reset || n.Interrupted {
		t.Fatalf("after 重置状态: %+v", n)
	}
	turn()
	if err := e.s.agents.interrupt(run, time.Now()); err != nil {
		t.Fatal(err)
	}
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Done && c.Interrupted })
	if n := notice(); !n.Interrupted || n.Reset {
		t.Fatalf("a broken-off turn: %+v", n)
	}
}
