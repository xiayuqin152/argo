package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/notify"
	"loom/internal/ptyd"
)

type agentNotificationTransport struct{}

func (agentNotificationTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req.Body.Close()
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

type agentNotificationFixture struct {
	s       *Server
	notices *notify.Service
	at      time.Time
	elapsed atomic.Int64
	current atomic.Pointer[teamView]
	entered chan struct{}
	release chan struct{}
	drained chan struct{}
	barrier int
}

func newAgentNotificationFixture(t *testing.T, event string) *agentNotificationFixture {
	t.Helper()
	dir := t.TempDir()
	s := agentEventStreamFixture(t)
	f := &agentNotificationFixture{s: s, at: time.Now().UTC(),
		entered: make(chan struct{}), release: make(chan struct{}), drained: make(chan struct{}, 1)}
	var err error
	f.notices, err = notify.New(notify.Options{
		ConfigFile: filepath.Join(dir, "notify.json"),
		Now:        func() time.Time { return f.at.Add(time.Duration(f.elapsed.Load())) },
		Client:     &http.Client{Transport: agentNotificationTransport{}},
		AgentInfo: func(run string) (notify.AgentInfo, bool) {
			switch run {
			case "gate":
				close(f.entered)
				select {
				case <-f.release:
				case <-s.ctx.Done():
				}
			case "run":
				v := f.current.Load()
				info := notify.AgentInfo{Reply: v.Reply, Interrupted: v.State == state.Done && v.Interrupted, Reset: v.doneFromReset()}
				if len(v.Asks) > 0 {
					info.Question = v.Asks[0].Text
				}
				return info, true
			default:
				f.drained <- struct{}{}
			}
			return notify.AgentInfo{}, false
		},
		Tasks: func() ([]providers.TaskMeta, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.notices.Close(); s.bg.Wait() })
	if _, err := f.notices.SetTargets(nil, []notify.TargetRequest{{
		Name: "test", Kind: notify.KindJSON, URL: "https://notify.invalid/", Events: []string{event},
	}}); err != nil {
		t.Fatal(err)
	}
	// Only subscribe to the state stream. The tests drive the listing
	// synchronously and do not need the stuck observer's initial scan.
	f.notices.Start(struct{ notify.AgentSource }{s}, nil)
	return f
}

func (f *agentNotificationFixture) publish(v teamView) {
	f.current.Store(&v)
	f.s.agents.publish(newAgentEvent("run", "ws", v))
}

func (f *agentNotificationFixture) holdDelivery(t *testing.T) {
	t.Helper()
	f.s.agents.publish(agentEvent{Run: "gate", WS: "ws", State: "error", at: f.at})
	select {
	case <-f.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("notification subscriber did not reach the gate")
	}
}

func (f *agentNotificationFixture) records(t *testing.T) []notify.OutboxRecord {
	t.Helper()
	f.barrier++
	f.s.agents.publish(agentEvent{Run: "drain-" + strconv.Itoa(f.barrier), WS: "ws", State: "error", at: f.at})
	select {
	case <-f.drained:
		return f.notices.History("", "", 0, time.Time{}).Records
	case <-time.After(5 * time.Second):
		t.Fatal("notification subscriber did not drain the observations")
		return nil
	}
}

func TestAgentNotificationReplacesWaitingQuestion(t *testing.T) {
	f := newAgentNotificationFixture(t, notify.EventAgentQuestion)
	ask := func(id, text string, at time.Time) teamView {
		return teamView{Revision: "same-revision", Asks: []askView{{QuestionID: id, Text: text, At: f.at}},
			View: state.View{State: state.Waiting, StateStartedAt: at}}
	}
	q1, q2 := ask("q1", "First question", f.at), ask("q2", "Replacement question", f.at)
	first, next := newAgentEvent("run", "ws", q1), newAgentEvent("run", "ws", q2)
	if first.sameObservation(next) || !first.sameAs(next) {
		t.Fatal("question replacement must reach the notifier even if the socket snapshot is unchanged")
	}
	f.publish(q1)
	if got := f.records(t); len(got) != 1 || got[0].Payload.Body != "First question" {
		t.Fatalf("first question notifications = %+v", got)
	}
	f.publish(q2) // still waiting, with the same evidence time
	q2.Revision = "q2-updated"
	f.publish(q2)
	if got := f.records(t); len(got) != 2 || got[0].Payload.Body != "Replacement question" || got[1].Payload.Body != "First question" {
		t.Fatalf("waiting replacement notifications = %+v, want exactly Q1 and Q2", got)
	}
	f.elapsed.Store(int64(time.Minute)) // beyond the ordinary state dedup window
	f.publish(teamView{View: state.View{State: state.Working, StateStartedAt: f.at.Add(time.Minute)}})
	f.publish(q2)
	f.publish(q1)
	if got := f.records(t); len(got) != 2 || got[0].Payload.Body != "Replacement question" || got[1].Payload.Body != "First question" {
		t.Fatalf("replayed question notifications = %+v, want each question once", got)
	}
}

func TestAgentNotificationReplaysNativeQuestions(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	f := newAgentNotificationFixture(t, notify.EventAgentQuestion)
	s := f.s
	s.continues, s.ends, s.trust = newContinueEngine(s), newEndRecorder(s), newTrustNotices()
	home := t.TempDir()
	path := filepath.Join(home, "questions.jsonl")
	m := model.Manifest{ID: "run", WorkspaceID: "ws", LaunchID: store.NewID(), CWD: home,
		RootSessionID: "root", NativeHome: home, Transcript: path, Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"questions": []any{map[string]any{"question": "Continue?", "options": []any{map[string]any{"label": "yes"}}}}}
	notificationHook(t, m, "PreToolUse", map[string]any{"tool_use_id": "call-1", "tool_name": "AskUserQuestion", "tool_input": args})
	observe := func() teamView {
		t.Helper()
		v, err := s.agents.team(m.ID, "")
		if err != nil || v.State != state.Waiting || len(v.WaitingIDs) != 1 {
			t.Fatalf("expected one waiting question, got %v %v %v", v.State, v.WaitingIDs, err)
		}
		f.publish(v)
		return v
	}
	hook := observe()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	record := func(id string) {
		t.Helper()
		err := json.NewEncoder(file).Encode(map[string]any{"type": "assistant", "timestamp": hook.StateStartedAt,
			"message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "name": "AskUserQuestion", "input": args, "id": id}}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	record("call-1")
	native := observe()
	record("call-2")
	next := observe()
	if hook.WaitingIDs[0] != native.WaitingIDs[0] || native.WaitingIDs[0] == next.WaitingIDs[0] {
		t.Fatalf("question identities: hook=%q native=%q replacement=%q", hook.WaitingIDs, native.WaitingIDs, next.WaitingIDs)
	}
	f.publish(hook)
	if got := f.records(t); len(got) != 2 {
		t.Fatalf("expected one notification per native call, got %+v", got)
	}
}

func TestAgentNotificationUsesPublishedDoneTurn(t *testing.T) {
	f := newAgentNotificationFixture(t, notify.EventAgentDone)
	// Hold the subscriber through an interruption and a card reset. A lookup
	// by run after they are queued only sees the next working turn.
	f.holdDelivery(t)
	f.publish(teamView{View: state.View{State: state.Working, StateStartedAt: f.at}})
	f.publish(teamView{Reply: "Interrupted reply", View: state.View{State: state.Done, Interrupted: true, StateStartedAt: f.at.Add(time.Second)}})
	reset := f.at.Add(2 * time.Second)
	f.publish(teamView{resetAt: reset, View: state.View{State: state.Done, StateStartedAt: reset}})
	f.publish(teamView{View: state.View{State: state.Working, StateStartedAt: f.at.Add(3 * time.Second)}})
	close(f.release)
	interrupted := f.records(t)

	f.publish(teamView{Reply: "Finished reply", View: state.View{State: state.Done, StateStartedAt: f.at.Add(4 * time.Second)}})
	got := f.records(t)
	if len(interrupted) != 0 || len(got) != 1 || got[0].Payload.Body != "Finished reply" {
		t.Fatalf("done turn notifications: after interruption = %+v, after completion = %+v, want only the finished reply", interrupted, got)
	}
}

func TestAgentNotificationCompletedBeforeReset(t *testing.T) {
	f := newAgentNotificationFixture(t, notify.EventAgentDone)
	f.holdDelivery(t)
	done := teamView{Revision: "same", Reply: "Completed before reset", View: state.View{State: state.Done, StateStartedAt: f.at}}
	resetAt := f.at.Add(time.Second)
	reset := teamView{Revision: "same", resetAt: resetAt, View: state.View{State: state.Done, StateStartedAt: resetAt}}
	f.publish(done)
	f.publish(reset)
	close(f.release)
	if got := f.records(t); len(got) != 1 || got[0].Payload.Body != done.Reply {
		t.Fatalf("completion lost or replaced by later reset: %+v", got)
	}
	// The next turn can finish between polls without a working event.
	f.elapsed.Store(int64(time.Minute))
	done.StateStartedAt = f.at.Add(time.Minute)
	done.Reply = "New result"
	prev, next := newAgentEvent("run", "ws", reset), newAgentEvent("run", "ws", done)
	if prev.sameObservation(next) || !prev.sameAs(next) {
		t.Fatal("short completed turn was dropped or forced an unchanged socket refresh")
	}
	f.publish(done)
	if got := f.records(t); len(got) != 2 || got[0].Payload.Body != done.Reply {
		t.Fatalf("notifications after short turn: %+v", got)
	}
}

func TestAgentNotificationBaselineAndDelayedQuestions(t *testing.T) {
	f := newAgentNotificationFixture(t, notify.EventAgentQuestion)
	f.holdDelivery(t)
	ask := func(id string, at time.Time) teamView {
		return teamView{Asks: []askView{{QuestionID: id, Text: id}}, View: state.View{State: state.Waiting, StateStartedAt: at}}
	}
	old := ask("historical", f.at.Add(-time.Hour))
	f.publish(old)
	f.publish(ask("first", f.at))
	f.publish(ask("second", f.at))
	f.publish(old)
	close(f.release)
	if got := f.records(t); len(got) != 2 || got[0].Payload.Body != "second" || got[1].Payload.Body != "first" {
		t.Fatalf("queued questions replaced or historical question replayed: %+v", got)
	}
}

func TestAgentNotificationLateHistoryKeepsLiveState(t *testing.T) {
	f := newAgentNotificationFixture(t, notify.EventAgentError)
	f.publish(teamView{Error: "failure", View: state.View{State: state.Error, StateStartedAt: f.at}})
	f.elapsed.Store(int64(time.Minute))
	old := f.at.Add(-time.Hour)
	f.publish(teamView{Asks: []askView{{QuestionID: "old", At: old}}, View: state.View{State: state.Waiting, StateStartedAt: old}})
	f.publish(teamView{Error: "same failure", View: state.View{State: state.Error, StateStartedAt: f.at.Add(time.Minute)}})
	got := f.records(t)
	var failures []string
	for _, r := range got {
		if r.Payload.Run == "run" {
			failures = append(failures, r.Payload.Body)
		}
	}
	if len(failures) != 1 || failures[0] != "failure" {
		t.Fatalf("historical question rearmed a live error: %v", failures)
	}
}

func TestAgentNotificationRearmsAfterOverflow(t *testing.T) {
	f := newAgentNotificationFixture(t, notify.EventAgentQuestion)
	wait := func(at time.Time) teamView {
		return teamView{View: state.View{State: state.Waiting, StateStartedAt: at}}
	}
	f.publish(wait(f.at))
	f.holdDelivery(t)
	f.elapsed.Store(int64(time.Minute))
	// A CLI without question IDs relies on the intervening working state.
	h := f.s.agents
	late := agentEvent{Run: "run", WS: "ws", State: "working", at: f.at.Add(-time.Hour), order: h.eventOrder.Add(1)}
	for range 70 {
		f.publish(teamView{View: state.View{State: state.Working, StateStartedAt: f.at.Add(time.Second)}})
	}
	h.publish(late) // an older read finishes after the live recovery
	f.publish(wait(f.at.Add(time.Minute)))
	close(f.release)
	if got := f.records(t); len(got) != 2 {
		t.Fatalf("lost new wait after recovery during overflow: got %d notifications", len(got))
	}
}

func TestAgentNotificationMemberQuestions(t *testing.T) {
	f := newAgentNotificationFixture(t, notify.EventAgentQuestion)
	ask := func(text string, at time.Time) *model.Ask {
		return &model.Ask{ID: "same-call", Kind: "question", Text: text, At: at}
	}
	old := f.at.Add(-time.Minute)
	snap := model.Snapshot{Agents: []model.Agent{
		{ID: "lead", Status: model.Active, Ask: ask("lead", f.at)},
		{ID: "a", ParentID: "lead", Status: model.Active, Ask: ask("old", old)},
		{ID: "b", ParentID: "lead", Status: model.Active, Ask: ask("member", f.at)},
		{ID: "c", ParentID: "lead", Status: model.Active, Kind: "external:cli", Ask: ask("detached", f.at)},
	}}
	v := buildTeamView(model.Manifest{ID: "run", CWD: t.TempDir()}, "", snap, f.at, "", nil, false)
	var tracker state.Tracker
	v.View = tracker.Update(state.Of(snap, time.Time{}, f.at), f.at)
	f.holdDelivery(t)
	f.publish(v)
	v.Asks = v.Asks[1:] // The old question becomes first, the other new one stays.
	f.publish(v)
	v.Asks = []askView{{QuestionID: "late", Text: "late history", At: old}}
	v.StateStartedAt = f.at
	f.publish(v)
	close(f.release)
	if got := f.records(t); len(got) != 2 || got[0].Payload.Body != "member" || got[1].Payload.Body != "lead" {
		t.Fatalf("want one notice per new native question, got %+v", got)
	}
}

func TestDetachedTaskQuestionDoesNotOccupyLeadDialogs(t *testing.T) {
	s, m, term := openingQueueFixture(t)
	s.setLoadEvery(0)
	lead := codexAgent{e: &env{t: t}, transcript: m.Transcript}
	lead.working()
	// The task asks the same question with the same call ID in a separate CLI.
	parent := ""
	protocolTaskFixture(t, providers.TaskMeta{
		ID: "child", Run: m.ID, Name: m.Title, ParentTaskID: &parent,
		CLI: "claude", Engine: "claude", ProtocolVersion: providers.TaskProtocolVersion,
		Status: providers.TaskRunning, RunnerPID: os.Getpid(), Created: m.Created, Started: &m.Created,
	}, `{"type":"assistant","timestamp":"`+m.Created.Format(time.RFC3339Nano)+`","message":{"content":[{"type":"tool_use","id":"ask-1","name":"AskUserQuestion","input":{"questions":[{"question":"要继续吗？"}]}}]}}`+"\n")
	view := func() teamView {
		t.Helper()
		v, err := s.agents.team(m.ID, "")
		if err != nil || len(v.Members) != 1 || !v.Members[0].Ask {
			t.Fatalf("missing task question on member: %+v, %v", v.Members, err)
		}
		return v
	}
	if v := view(); v.State != state.Working || summarize(v).Ask != nil {
		t.Errorf("task question on working lead: %s, %+v", v.State, v.Asks)
	}

	lead.ask()
	v := view()
	notice := newAgentEvent(m.ID, m.WorkspaceID, v).notice
	if v.State != state.Waiting || len(v.Asks) != 1 || len(v.WaitingIDs) != 1 || v.Asks[0].QuestionID != v.WaitingIDs[0] {
		t.Fatalf("expected only the lead's question: asks=%+v unread=%v", v.Asks, v.WaitingIDs)
	}
	if notice == nil || len(notice.Questions) != 1 || !notice.Questions[0].Async || notice.Questions[0].ID != v.WaitingIDs[0] {
		t.Errorf("async notification disagrees with the waiting question: %+v", notice)
	}
	if target, err := s.queue.targetOf(m.ID, map[string]ptyd.Info{m.ID: term}); err != nil || !target.asyncAskOnly {
		t.Errorf("task dialog blocked async chat: %v", err)
	}

	lead.done()
	if ended := view(); ended.State != state.Waiting || len(ended.Asks) != 1 || ended.Asks[0].Async || ended.Asks[0].QuestionID != v.Asks[0].QuestionID {
		t.Fatalf("unanswered lead question after the turn: %+v", ended.Asks)
	}
	lead.record("event_msg", map[string]any{"type": "task_started", "turn_id": "t2"})
	lead.askSync()
	v = view()
	if v.State != state.Waiting || len(v.Asks) != 1 || v.Asks[0].Agent != "" || v.Asks[0].Async || v.Asks[0].TerminalOnly != "" {
		t.Fatalf("expected one answerable lead dialog: %+v", v.Asks)
	}
	if err := s.writeUnlessWaiting(t.Context(), m.ID, term.ID, time.Time{}, errAgentWaiting, func() error { return nil }); err != errAgentWaiting {
		t.Errorf("blocking lead question let ordinary input through: %v", err)
	}

	// A client could still hold a task question ID from a previous view.
	if err := s.agents.withFreshHookLock(t.Context(), m.ID, func(e *agentRun) error {
		child := e.snap.Agents[1]
		if e.matchQuestion(child.ID, questionIdentity(m, child)) != nil || e.matchQuestion("", v.Asks[0].QuestionID) == nil {
			t.Error("only the lead's question should match a reply")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	lead.record("response_item", map[string]any{"type": "function_call_output", "call_id": "ask-sync-1", "output": "ok"})
	lead.done()
	if v := view(); v.State != state.Done || len(v.Asks) != 0 || len(v.WaitingIDs) != 0 {
		t.Errorf("finished lead retained a question: %s, %+v", v.State, v.Asks)
	}
}

func TestAgentNotificationNonLeadingQuestionChange(t *testing.T) {
	v := teamView{Revision: "same", View: state.View{State: state.Waiting},
		Asks: []askView{{QuestionID: "lead"}, {QuestionID: "private-id", Text: "private-text"}}}
	first := newAgentEvent("run", "ws", v)
	v.Asks[1].QuestionID = "replacement"
	next := newAgentEvent("run", "ws", v)
	if first.sameObservation(next) || !first.sameAs(next) || !next.sameObservation(newAgentEvent("run", "ws", v)) {
		t.Fatal("a replacement must change only the notification identity, once")
	}
	if data, err := first.marshalBytes(); err != nil || bytes.Contains(data, []byte("private")) {
		t.Fatalf("unexpected socket event: %s, %v", data, err)
	}
}

func TestAgentNotificationDelayedDone(t *testing.T) {
	f := newAgentNotificationFixture(t, notify.EventAgentDone)
	first := teamView{Reply: "first", View: state.View{State: state.Done, StateStartedAt: f.at}}
	second := teamView{Reply: "second", View: state.View{State: state.Done, StateStartedAt: f.at.Add(time.Minute)}}
	working := teamView{View: state.View{State: state.Working, StateStartedAt: f.at.Add(time.Second)}}
	f.holdDelivery(t)
	f.publish(first)
	f.publish(working)
	f.elapsed.Store(int64(time.Minute))
	f.publish(second)
	close(f.release)
	if got := f.records(t); len(got) != 2 || got[0].Payload.Body != "second" || got[1].Payload.Body != "first" {
		t.Fatalf("delayed completions = %+v", got)
	}
	f.elapsed.Store(int64(2 * time.Minute))
	f.publish(working)
	f.publish(second)
	if got := f.records(t); len(got) != 2 {
		t.Fatalf("replayed completion = %+v", got)
	}
}

func TestAgentNotificationSurvivesProgressOverflow(t *testing.T) {
	for _, tc := range []struct{ event, body string }{
		{notify.EventAgentQuestion, "before"}, {notify.EventAgentQuestion, "问题内容见终端"},
		{notify.EventAgentDone, "before"}, {notify.EventAgentError, "before"},
	} {
		t.Run(tc.event, func(t *testing.T) {
			f := newAgentNotificationFixture(t, tc.event)
			f.holdDelivery(t)
			first := teamView{View: state.View{StateStartedAt: f.at}}
			switch tc.event {
			case notify.EventAgentQuestion:
				first.State = state.Waiting
				if tc.body == "before" {
					first.Asks = []askView{{QuestionID: "q", Text: "before"}}
				}
			case notify.EventAgentDone:
				first.State, first.Reply = state.Done, "before"
			case notify.EventAgentError:
				first.State, first.Error = state.Error, "before"
			}
			f.publish(first)
			for range 64 {
				f.s.agents.publish(agentEvent{Run: "noise", State: "working", Revision: "progress"})
			}
			f.publish(teamView{View: state.View{State: state.Working, StateStartedAt: f.at.Add(time.Second)}})
			close(f.release)
			var got []string
			for _, rec := range f.records(t) {
				if rec.Payload.Run == "run" {
					got = append(got, rec.Payload.Body)
				}
			}
			if len(got) != 1 || got[0] != tc.body {
				t.Fatalf("notification after overflow = %q", got)
			}
		})
	}
}

func TestAgentWatcherKeepsStuckEdgeDuringOverflow(t *testing.T) {
	s := agentEventStreamFixture(t)
	h := s.agents
	since := time.Now()
	var got []time.Time
	drained := make(chan struct{})
	lists := 0
	h.list = func(context.Context) ([]ptyd.Info, int, error) {
		lists++
		if lists == 2 {
			close(drained) // resync follows delivery of the pending signals
		}
		return nil, 1, nil
	}
	stop := s.OnAgentStuck(func(_, run string, at time.Time) {
		if run == "gate" {
			// The callback is the sole consumer. The run recovers before
			// it can observe the transient stuck state through a fresh List.
			for range 65 {
				h.publish(agentEvent{Run: "noise", State: "working"})
			}
			for range 2 {
				h.publish(agentEvent{Run: "run", State: "working", Stuck: true, stuckAt: since})
			}
			h.publish(agentEvent{Run: "run", State: "working"})
			// Both the recovery and a new run's baseline can be in the
			// same overflow batch as the next stuck transition.
			h.publish(agentEvent{Run: "new", State: "working"})
			h.publish(agentEvent{Run: "new", State: "working", Stuck: true, stuckAt: since.Add(time.Minute)})
			h.publish(agentEvent{Run: "run", State: "working", Stuck: true, stuckAt: since.Add(2 * time.Minute)})
			return
		}
		got = append(got, at)
	})
	h.publish(agentEvent{Run: "run", State: "working"})
	h.publish(agentEvent{Run: "gate", State: "working"})
	h.publish(agentEvent{Run: "gate", State: "working", Stuck: true})
	defer func() { stop(); s.bg.Wait() }()
	select {
	case <-drained:
		if len(got) != 3 || !got[0].Equal(since) || !got[1].Equal(since.Add(time.Minute)) || !got[2].Equal(since.Add(2*time.Minute)) {
			t.Fatalf("stuck times = %v, want three rising edges starting at %v", got, since)
		}
	case <-time.After(time.Second):
		t.Fatal("lost stuck transition during overflow")
	}
}

func TestAgentNotificationDoneBehindWaitingClock(t *testing.T) {
	f := newAgentNotificationFixture(t, notify.EventAgentDone)
	var tracker state.Tracker
	// The member's wait can keep the displayed clock ahead of the lead's completion.
	tracker.Update(state.Result{State: state.Waiting, At: f.at}, f.at)
	done := func(at time.Time, reply string) teamView {
		raw := state.Result{State: state.Done, At: at}
		return teamView{Reply: reply, View: tracker.Update(raw, f.at), observed: raw, evidenceAt: at}
	}
	old, fresh := done(f.at.Add(-time.Minute), "old"), done(f.at, "fresh")
	f.publish(old)
	f.publish(fresh)
	if got := f.records(t); len(got) != 1 || got[0].Payload.Body != "fresh" {
		t.Fatalf("completion behind waiting clock = %+v", got)
	}
	first, next := newAgentEvent("run", "ws", old), newAgentEvent("run", "ws", fresh)
	if first.sameObservation(next) || !first.sameAs(next) {
		t.Fatal("the notifier lost a turn with the same displayed time")
	}
	second := done(f.at.Add(time.Millisecond), "second")
	f.publish(second) // another turn finished before the next working observation
	if got := f.records(t); len(got) != 2 || got[0].Payload.Body != "second" {
		t.Fatalf("lost a rapid native completion: %+v", got)
	}
	for range 2 {
		f.s.agents.publish(agentEvent{Run: "run", WS: "ws", Removed: true})
		f.publish(fresh)
		f.publish(second)
	}
	if got := f.records(t); len(got) != 2 {
		t.Fatalf("replayed a native completion after restore: %+v", got)
	}
}

func TestAgentNotificationOSCTurnsAcrossReconnects(t *testing.T) {
	f := newAgentNotificationFixture(t, notify.EventAgentDone)
	f.current.Store(&teamView{})
	s, h := f.s, f.s.agents
	s.continues, s.ends, s.trust = newContinueEngine(s), newEndRecorder(s), newTrustNotices()
	s.queue, s.timing.PollEvery = &queueHub{}, time.Hour
	s.continues.loaded, s.ends.scannedAt = true, 1
	s.loadEvery.Store(int64(time.Hour))
	m := model.Manifest{ID: "run", WorkspaceID: "ws", CWD: t.TempDir(), Profile: model.Profile{Engine: "other"}}
	e := &agentRun{manifest: m, loadedAt: time.Now(), ready: make(chan struct{})}
	close(e.ready)
	h.runs[m.ID] = e
	h.checkout.init()
	h.checkout.dirs[m.CWD] = checkoutDirs{}
	info := ptyd.Info{ID: "term", WS: "ws", Alive: true, Agent: []byte(`{"run":"run","engine":"other"}`)}
	// Replayed A gets a later display time. B and C keep that time and
	// the same card revision, even though their done offsets advance.
	const a = capWorking + capDone
	const b = a + "  " + capWorking + capDone
	const c = b + capWorking + capDone
	frames := []string{a, "", a + " ", "", a + "  ", b, a, b, b + capDone + capIdle, c, c + capWorking, ""}
	want := []int{1, 1, 1, 1, 1, 2, 2, 2, 2, 3, 4, 4}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	pass := 0
	h.list = func(context.Context) ([]ptyd.Info, int, error) {
		if pass > 0 {
			if got := len(f.records(t)); got != want[pass-1] {
				t.Fatalf("after frame %d: %d notifications, want %d", pass, got, want[pass-1])
			}
		}
		if pass == len(frames) {
			cancel()
			return nil, 1, nil
		}
		output := frames[pass]
		pass++
		h.wake <- struct{}{}
		if output == "" {
			f.elapsed.Add(int64(time.Minute))
			return nil, 1, nil
		}
		info.OutputAt = f.at.Add(time.Duration(f.elapsed.Load()))
		end := int64(len(output))
		stream := []fakeStreamFrame{
			{event: &ptyd.Event{Type: "snapshot", End: &end, OutputEndSupported: true}},
			{data: []byte(output)},
		}
		if output == c+capWorking {
			// D finishes after exit while List still reports a live PTY.
			final := end + int64(len(capDone))
			stream = append(stream, fakeStreamFrame{event: &ptyd.Event{Type: "exit"}},
				fakeStreamFrame{data: []byte(capDone)}, fakeStreamFrame{event: &ptyd.Event{Type: "output-end", End: &final}})
		}
		s.signalWatch = readSignalFrames(info, stream...).signalWatch
		return []ptyd.Info{info}, 1, nil
	}
	h.poll(ctx)
	if ctx.Err() != context.Canceled {
		t.Fatalf("poll stopped after %d frames: %v", pass, ctx.Err())
	}
}

func TestAgentNotificationErrorBehindWaitingClock(t *testing.T) {
	f := newAgentNotificationFixture(t, notify.EventAgentError)
	var tracker state.Tracker
	f.publish(teamView{View: tracker.Update(state.Result{State: state.Waiting, At: f.at}, f.at)})
	failure := func(at time.Time, text string) teamView {
		v := tracker.Update(state.Result{State: state.Error, At: at}, f.at)
		v.ErrorAt = at
		return teamView{View: v, Error: text, Revision: "same"}
	}
	old, live := failure(f.at.Add(-time.Hour), "history"), failure(f.at, "live")
	a, b := newAgentEvent("run", "ws", old), newAgentEvent("run", "ws", live)
	if !a.at.Equal(b.at) || !a.sameAs(b) || a.sameObservation(b) {
		t.Fatal("the native failure changed behind an unchanged display clock")
	}
	f.publish(old)
	f.publish(live)
	var bodies []string
	for _, r := range f.records(t) {
		if r.Payload.Run == "run" {
			bodies = append(bodies, r.Payload.Body)
		}
	}
	if len(bodies) != 1 || bodies[0] != "live" {
		t.Fatalf("failure notifications = %q, want only the live error", bodies)
	}
}

func TestAgentNotificationCoalescesOneWaitingInterval(t *testing.T) {
	h := agentEventStreamFixture(t).agents
	sub, stop := h.subscribeFor("", agentWatchState)
	defer stop()
	at := time.Now()
	v := teamView{View: state.View{State: state.Waiting, StateStartedAt: at},
		Asks: []askView{{QuestionID: "q", At: at}}}
	for i := range agentsQueue + 1 {
		v.Revision = strconv.Itoa(i)
		h.publish(newAgentEvent("waiter", "ws", v))
	}
	v.Asks[0].QuestionID = "replacement"
	h.publish(newAgentEvent("waiter", "ws", v))
	h.publish(agentEvent{Run: "other", WS: "ws", ptyRestarted: true, at: at})
	h.publish(agentEvent{Run: "other", WS: "ws", Removed: true})
	got := h.takeSignals(sub, "", true)
	if sub.overflowed || len(got) != 4 || got[0].notice.Questions[0].ID != "q" ||
		got[1].notice.Questions[0].ID != "replacement" || !got[2].ptyRestarted || !got[3].Removed {
		t.Fatalf("expected two questions, restart and removal, got %d signals (overflow=%v)", len(got), sub.overflowed)
	}
}

func TestAgentNotificationEvidenceStaysOffSocket(t *testing.T) {
	for _, v := range []teamView{
		{Asks: []askView{{QuestionID: "private-id", Text: "private-question"}}, WaitingIDs: []string{"private-id"}, View: state.View{State: state.Waiting}},
		{Reply: "private-reply", View: state.View{State: state.Done}},
		{Error: "private-error", View: state.View{State: state.Error, Text: "private-label"}},
	} {
		data, err := newAgentEvent("run", "ws", v).marshalBytes()
		if err != nil || bytes.Contains(data, []byte("private")) {
			t.Fatalf("unexpected socket event: %s, %v", data, err)
		}
	}
}

func TestAgentNotificationRestoredFailure(t *testing.T) {
	f := newAgentNotificationFixture(t, notify.EventAgentError)
	h := f.s.agents
	v := teamView{Error: "failed", View: state.View{State: state.Error, StateStartedAt: f.at, ErrorAt: f.at}}
	f.current.Store(&v)
	failure := func(launch, message string, at time.Time) {
		view := v
		view.Error, view.ErrorAt = message, at
		card := newAgentEvent("run", "ws", view)
		card.launch.id = launch
		h.publish(card)
	}
	failure("L1", "failed", f.at)
	h.publish(agentEvent{Run: "run", WS: "ws", Removed: true})
	f.holdDelivery(t)
	for range 64 {
		h.publish(agentEvent{Run: "gate", WS: "ws", State: "working", Revision: "progress"})
	}
	f.elapsed.Store(int64(time.Minute))
	failure("L2", "failed", f.at)
	failure("L2", "new failure", f.at.Add(time.Minute))
	h.publish(agentEvent{Run: "run", WS: "ws", State: "working", at: f.at.Add(time.Minute)})
	failure("L2", "flap", f.at.Add(time.Minute+time.Second))
	close(f.release)
	f.records(t)
	h.publish(agentEvent{Run: "run", WS: "ws", Removed: true})
	f.elapsed.Store(int64(2 * time.Minute))
	failure("L3", "flap", f.at.Add(time.Minute+time.Second))
	var got []string
	for _, r := range f.records(t) {
		if r.Payload.Run == "run" {
			got = append(got, r.Payload.Body)
		}
	}
	if !slices.Equal(got, []string{"new failure", "failed"}) {
		t.Errorf("native failure after restore = %q", got)
	}
}

func TestAgentNotificationOSCTurnsAfterPTYDRestart(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	f := newAgentNotificationFixture(t, notify.EventAgentDone)
	f.current.Store(&teamView{})
	s, h := f.s, f.s.agents
	s.continues, s.ends, s.trust = newContinueEngine(s), newEndRecorder(s), newTrustNotices()
	s.queue, s.timing.PollEvery = &queueHub{}, time.Hour
	s.continues.loaded, s.ends.scannedAt = true, 1
	s.loadEvery.Store(int64(time.Hour))
	m := model.Manifest{ID: "run", WorkspaceID: "ws", CWD: t.TempDir(), Profile: model.Profile{Engine: "other"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	h.checkout.init()
	h.checkout.dirs[m.CWD] = checkoutDirs{}
	info := ptyd.Info{ID: "term", WS: "ws", Alive: true, Agent: []byte(`{"run":"run","engine":"other"}`)}

	type step struct {
		pid    int
		output string
		want   int
	}
	// First ptyd (pid 1001) emits offset=1, advances to a higher offset, and
	// reconnects without duplicating. Then ptyd restarts (pid 1002) and
	// readopts the same terminal ID with a fresh replay ring buffer where a new
	// OSC 7501 done starts at byte offset 0 (DoneOffset == 1).
	const firstHigh = capDone + "padding-output" + capWorking + capDone
	steps := []step{
		{pid: 1001, output: capDone, want: 1},
		{pid: 1001, output: firstHigh, want: 2},
		{pid: 1001, output: "", want: 2},
		{pid: 1001, output: firstHigh, want: 2},
		{pid: 1002, output: capDone, want: 3},
		{pid: 1002, output: capDone, want: 3},
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	pass := 0
	h.list = func(context.Context) ([]ptyd.Info, int, error) {
		if pass > 0 {
			recs := f.records(t)
			if len(recs) != steps[pass-1].want {
				t.Fatalf("after step %d (pid=%d): %d notifications, want %d", pass, steps[pass-1].pid, len(recs), steps[pass-1].want)
			}
		}
		if pass == len(steps) {
			cancel()
			return nil, steps[len(steps)-1].pid, nil
		}
		st := steps[pass]
		pass++
		h.wake <- struct{}{}
		if st.output == "" {
			f.elapsed.Add(int64(time.Minute))
			return nil, st.pid, nil
		}
		f.elapsed.Add(int64(time.Second))
		info.OutputAt = f.at.Add(time.Duration(f.elapsed.Load()))
		end := int64(len(st.output))
		stream := []fakeStreamFrame{
			{event: &ptyd.Event{Type: "snapshot", End: &end, OutputEndSupported: true}},
			{data: []byte(st.output)},
		}
		s.signalWatch = readSignalFrames(info, stream...).signalWatch
		return []ptyd.Info{info}, st.pid, nil
	}
	h.poll(ctx)
	if ctx.Err() != context.Canceled {
		t.Fatalf("poll stopped after %d steps: %v", pass, ctx.Err())
	}
	recs := f.records(t)
	if len(recs) != 3 {
		t.Fatalf("final notifications = %d, want 3", len(recs))
	}
	// Pre-restart offset=1 (recs[2]) and post-restart offset=1 (recs[0]) must
	// not collide on the logical message ID suffix in outbox EventID.
	_, postMsgID, okPost := strings.Cut(recs[0].EventID, "-")
	_, preMsgID, okPre := strings.Cut(recs[2].EventID, "-")
	if !okPost || !okPre || postMsgID == "" || preMsgID == "" || postMsgID == preMsgID {
		t.Fatalf("post-restart offset=1 logical msg ID collided with pre-restart: post=%q pre=%q", recs[0].EventID, recs[2].EventID)
	}
}
