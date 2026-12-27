package server

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func TestHandedViewKeepsPostHandoffDoneUnread(t *testing.T) {
	handoff := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	to := &model.HandOff{Run: "20261225-100000-0000fork", At: handoff}
	cases := []struct {
		name string
		v    state.View
		to   *model.HandOff
		want state.View
	}{
		{
			"handed turn is suppressed",
			state.View{State: state.Done, StateStartedAt: handoff, Unread: true, Attention: 2},
			to,
			state.View{State: state.Done, StateStartedAt: handoff},
		},
		{
			"turn before the handoff is suppressed",
			state.View{State: state.Done, StateStartedAt: handoff.Add(-time.Minute), Unread: true, Attention: 2},
			to,
			state.View{State: state.Done, StateStartedAt: handoff.Add(-time.Minute)},
		},
		{
			"new turn after the handoff stays unread",
			state.View{State: state.Done, StateStartedAt: handoff.Add(time.Minute), Unread: true, Attention: 2},
			to,
			state.View{State: state.Done, StateStartedAt: handoff.Add(time.Minute), Unread: true, Attention: 2},
		},
		{
			"legacy handoff without a time still suppresses",
			state.View{State: state.Done, StateStartedAt: handoff.Add(time.Minute), Unread: true, Attention: 2},
			&model.HandOff{Run: "legacy"},
			state.View{State: state.Done, StateStartedAt: handoff.Add(time.Minute)},
		},
		{
			"question still asks after handoff",
			state.View{State: state.Waiting, StateStartedAt: handoff, Unread: true, Attention: 5},
			to,
			state.View{State: state.Waiting, StateStartedAt: handoff, Unread: true, Attention: 5},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := handedView(c.v, c.to); got != c.want {
				t.Fatalf("handedView(%+v) = %+v, want %+v", c.v, got, c.want)
			}
		})
	}
}

func TestManualDoneUnreadTracking(t *testing.T) {
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	at := func(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }
	var observations terminalObservations
	u := func(st, text string, when time.Time, native bool) *terminalUnmanaged {
		return &terminalUnmanaged{
			Engine: "claude", State: st, StateText: text, StateAt: when,
			ownerPID: 42, ownerStart: "start-1", hasNative: native,
			Session: &unmanagedSession{Engine: "claude", ID: "session-1"},
		}
	}
	done := func(text string, when time.Time) *terminalUnmanaged {
		return u(string(state.Done), text, when, false)
	}

	// An already-done idle terminal at the first observation is seen.
	if observations.doneUnread("idle", done("空闲", at(0)), at(1)) {
		t.Fatal("existing idle terminal was marked unread on first observation")
	}
	// A newer plain idle after startup output/redraw/OSC idle is not a completion.
	observations.doneUnread("idle", u(string(state.Working), "运行中", at(2), false), at(2))
	if observations.doneUnread("idle", done("空闲", at(3)), at(4)) {
		t.Fatal("generic silence/idle was marked unread without a real turn")
	}
	if observations.doneUnread("idle", done("空闲", at(5)), at(6)) {
		t.Fatal("a newer idle timestamp was marked unread without a real completion")
	}

	// Waiting is a real turn; ending in idle after it counts as completion.
	observations.doneUnread("waiting-idle", u(string(state.Waiting), "等你回答", at(8), false), at(8))
	if !observations.doneUnread("waiting-idle", done("空闲", at(9)), at(10)) {
		t.Fatal("idle after a waiting turn was not unread")
	}
	observations.markDoneSeen("waiting-idle", done("空闲", at(9)), at(11), nil)
	if observations.doneUnread("waiting-idle", done("空闲", at(9)), at(11)) {
		t.Fatal("seen waiting-idle completion stayed unread")
	}
	// The armed turn was consumed: a later plain idle does not rearm it.
	if observations.doneUnread("waiting-idle", done("空闲", at(12)), at(13)) {
		t.Fatal("plain idle after a seen completion was marked unread")
	}

	// Native working followed by idle is a real completed turn.
	observations.doneUnread("native-idle", u(string(state.Working), "运行中", at(14), true), at(14))
	if !observations.doneUnread("native-idle", done("空闲", at(15)), at(16)) {
		t.Fatal("idle after native working was not unread")
	}
	observations.markDoneSeen("native-idle", done("空闲", at(15)), at(17), nil)
	if observations.doneUnread("native-idle", done("空闲", at(18)), at(19)) {
		t.Fatal("plain idle after seen native completion was marked unread")
	}

	// An explicit 「已完成」 is a real completion even without a native working.
	observations.doneUnread("explicit", u(string(state.Working), "运行中", at(19), false), at(19))
	if !observations.doneUnread("explicit", done("已完成", at(20)), at(21)) {
		t.Fatal("explicit completed turn was not unread")
	}
	observations.markDoneSeen("explicit", done("已完成", at(20)), at(22), nil)
	if observations.doneUnread("explicit", done("已完成", at(20)), at(22)) {
		t.Fatal("seen explicit completion stayed unread")
	}
	if observations.doneUnread("explicit", done("空闲", at(23)), at(24)) {
		t.Fatal("plain idle after a seen completion was marked unread")
	}

	// A historical done turn present at the first observation is the baseline.
	if observations.doneUnread("baseline", done("已完成", at(0)), at(1)) {
		t.Fatal("historical done at first observation was marked unread")
	}
	if !observations.doneUnread("baseline", done("已完成", at(2)), at(3)) {
		t.Fatal("completion after the first observation baseline was seen")
	}

	// A future first-observation state is also baselined, not rerun as unread.
	if observations.doneUnread("future-base", done("已完成", at(110)), at(1)) {
		t.Fatal("future done at first observation was marked unread")
	}
	if !observations.doneUnread("future-base", done("已完成", at(111)), at(2)) {
		t.Fatal("done newer than the future baseline was not unread")
	}

	// Working then done arms a new turn and stale client time must not swallow it.
	observations.doneUnread("stale", u(string(state.Working), "运行中", at(30), true), at(30))
	if !observations.doneUnread("stale", done("已完成", at(31)), at(32)) {
		t.Fatal("working -> done did not mark unread")
	}
	stale := at(30)
	observations.markDoneSeen("stale", done("已完成", at(31)), at(33), &stale)
	if !observations.doneUnread("stale", done("已完成", at(31)), at(33)) {
		t.Fatal("stale terminal seen swallowed the newer done turn")
	}
	// A future client timestamp is clamped to now; a later completion still rearms.
	future := at(600)
	observations.markDoneSeen("stale", done("已完成", at(31)), at(34), &future)
	if observations.doneUnread("stale", done("已完成", at(31)), at(34)) {
		t.Fatal("future clamped seen did not clear the current turn")
	}
	if !observations.doneUnread("stale", done("已完成", at(35)), at(36)) {
		t.Fatal("future client seen time swallowed a later completion")
	}

	// Binding refinement from session id to a transcript source keeps the mark.
	observations.doneUnread("source-upgrade", u(string(state.Working), "运行中", at(40), true), at(40))
	if !observations.doneUnread("source-upgrade", done("已完成", at(41)), at(42)) {
		t.Fatal("source-upgrade done was not unread")
	}
	upgraded := done("已完成", at(41))
	upgraded.Session = &unmanagedSession{Engine: "claude", ID: "session-1", Source: "first-home"}
	observations.doneUnread("source-upgrade", upgraded, at(43))
	if !observations.doneUnread("source-upgrade", upgraded, at(44)) {
		t.Fatal("session source upgrade reset the unread mark")
	}

	// The next process identity or a different native session resets baseline
	// on the same terminal where a previous done turn was unread.
	next := done("已完成", at(2))
	next.ownerPID = 43
	if observations.doneUnread("baseline", next, at(1)) {
		t.Fatal("new CLI process inherited the old unread state")
	}
	otherSession := done("已完成", at(2))
	otherSession.Session = &unmanagedSession{Engine: "claude", ID: "session-2"}
	if observations.doneUnread("baseline", otherSession, at(1)) {
		t.Fatal("new native session inherited the old unread state")
	}
}

func TestManualTerminalDoneUnreadIdleStartup(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, fastTiming())
	a, _ := e.repos()
	ws := e.workspace(a)
	bin := filepath.Join(e.home, "bin")
	writeExec(t, filepath.Join(bin, "claude"), fakeStatusCLI)

	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": a}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": filepath.Join(bin, "claude") + "\n"}, nil)
	waitScreen(t, e, term.ID, "PSREADY")
	idle := waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool {
		return u.Engine == "claude" && u.State == string(state.Done) && u.StateText == "空闲"
	})
	if idle.Unread || idle.Attention != 0 {
		t.Fatalf("startup idle was marked unread: %+v", idle)
	}
}

func TestManualTerminalDoneUnreadAndSeen(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, fastTiming())
	a, _ := e.repos()
	ws := e.workspace(a)
	bin := filepath.Join(e.home, "bin")
	writeExec(t, filepath.Join(bin, "claude"), fakeStatusCLI)

	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": a}, &term)
	input := func(s string) {
		e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": s + "\n"}, nil)
	}
	input(filepath.Join(bin, "claude") + "\n")
	waitScreen(t, e, term.ID, "PSREADY")
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool {
		return u.Engine == "claude" && u.State == string(state.Working)
	})
	input("done")
	done := waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool {
		return u.State == string(state.Done) && u.StateText == "已完成" && u.Unread
	})
	if done.Attention != 2 || done.StateAt.IsZero() {
		t.Fatalf("manual done unread view = %+v, want attention 2 and stateAt", done)
	}

	// A future client stateStartedAt is clamped to the request's entry time;
	// the later working -> done turn must still rearm.
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	var seen terminalView
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/seen", map[string]any{"stateStartedAt": future}, &seen)
	if seen.Unmanaged == nil || seen.Unmanaged.Unread || seen.Unmanaged.Attention != 0 {
		t.Fatalf("manual terminal seen = %+v", seen.Unmanaged)
	}

	input("work")
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool {
		return u.State == string(state.Working)
	})
	time.Sleep(10 * time.Millisecond)
	input("done")
	again := waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool {
		return u.State == string(state.Done) && u.StateText == "已完成" && u.Unread
	})
	if again.Attention != 2 || !again.StateAt.After(done.StateAt) {
		t.Fatalf("second manual done view = %+v, want newer unread turn", again)
	}
}

func TestAgentSeenStaleStateStartedAtKeepsNewTurnUnread(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)

	notificationHook(t, m, "UserPromptSubmit", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })
	notificationHook(t, m, "Stop", nil)
	first := waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Done && c.Unread })
	if first.StateStartedAt.IsZero() {
		t.Fatal("first completed turn has no stateStartedAt")
	}
	var seen teamView
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/seen", map[string]any{
		"waitingIDs": []string{}, "stateStartedAt": first.StateStartedAt.UTC().Format(time.RFC3339Nano),
	}, &seen)
	if seen.Unread || seen.State != state.Done {
		t.Fatalf("seen current turn: %+v", seen.View)
	}

	time.Sleep(5 * time.Millisecond)
	notificationHook(t, m, "UserPromptSubmit", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })
	time.Sleep(5 * time.Millisecond)
	notificationHook(t, m, "Stop", nil)
	second := waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Done && c.Unread })
	if !second.StateStartedAt.After(first.StateStartedAt) {
		t.Fatalf("second turn stateStartedAt %v not after first %v", second.StateStartedAt, first.StateStartedAt)
	}

	// The client's old card reports the previous turn's stateStartedAt. It must
	// not mark the newly completed turn seen.
	var stale teamView
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/seen", map[string]any{
		"waitingIDs": []string{}, "stateStartedAt": first.StateStartedAt.UTC().Format(time.RFC3339Nano),
	}, &stale)
	if !stale.Unread || stale.State != state.Done || !stale.StateStartedAt.Equal(second.StateStartedAt) {
		t.Fatalf("stale seen cleared the new turn: %+v", stale.View)
	}
	if c := cardOf(t, e, ws, m.ID); !c.Unread {
		t.Fatalf("new turn no longer unread after stale seen: %+v", c.View)
	}

	// An empty stateStartedAt keeps older callers working.
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/seen", map[string]any{
		"waitingIDs": []string{}, "stateStartedAt": "",
	}, &seen)
	if seen.Unread || seen.State != state.Done {
		t.Fatalf("legacy seen with empty stateStartedAt: %+v", seen.View)
	}
}

func TestAgentSeenStaleStateStartedAtFutureClamped(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)

	notificationHook(t, m, "UserPromptSubmit", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })
	notificationHook(t, m, "Stop", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Done && c.Unread })

	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	var seen teamView
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/seen", map[string]any{
		"waitingIDs": []string{}, "stateStartedAt": future,
	}, &seen)
	if seen.Unread || seen.State != state.Done {
		t.Fatalf("future seen did not clear the current turn: %+v", seen.View)
	}

	// A second turn completing after the clamped request must become unread;
	// an unclamped future SeenAt would have swallowed it.
	time.Sleep(5 * time.Millisecond)
	notificationHook(t, m, "UserPromptSubmit", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })
	notificationHook(t, m, "Stop", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Done && c.Unread })
}

func TestEngineOtherDoneUnreadSurvivesTerminalOverride(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, fastTiming())
	a, _ := e.repos()
	ws := e.workspace(a)
	script := filepath.Join(e.home, "bin", "othercli")
	writeExec(t, script, fakeStatusCLI)

	m := model.Manifest{
		Version: 1, ID: store.NewID(), Created: time.Now().UTC(), CWD: a,
		WorkspaceID: ws, LaunchID: store.UUID(),
		Profile: model.Profile{Name: "Other CLI", Engine: "other", Command: script},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(agentMeta{Run: m.ID, Launch: m.LaunchID, Profile: "Other CLI", Engine: "other"})
	term, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: a, Command: []string{script}, Agent: meta, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.s.PTY.Kill(term.ID) })

	input := func(s string) {
		e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": s + "\n"}, nil)
	}
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })
	input("done")
	done := waitCard(t, e, ws, m.ID, func(c agentCard) bool {
		return c.State == state.Done && c.Text == "已完成" && c.Unread
	})
	if done.Attention != 2 {
		t.Fatalf("engine other done card = %+v, want attention 2", done.View)
	}

	var team teamView
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/seen", nil, &team)
	if team.Unread || team.State != state.Done {
		t.Fatalf("engine other seen = %+v", team.View)
	}

	input("work")
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })
	time.Sleep(10 * time.Millisecond)
	input("done")
	again := waitCard(t, e, ws, m.ID, func(c agentCard) bool {
		return c.State == state.Done && c.Text == "已完成" && c.Unread
	})
	if again.Attention != 2 {
		t.Fatalf("engine other second done card = %+v, want attention 2", again.View)
	}
}
