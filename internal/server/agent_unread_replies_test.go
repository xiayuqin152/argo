package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func unreadTestPrompt(id string, at time.Time) (model.Entry, *model.PromptRef) {
	owner := &model.PromptRef{ID: id}
	return model.Entry{Time: at, Role: "user", NativeID: id, Text: "ask " + id, Owner: owner}, owner
}

func unreadTestEntry(owner *model.PromptRef, role, id, text string, at time.Time) model.Entry {
	return model.Entry{Time: at, Role: role, NativeID: id, Text: text, Owner: owner}
}

func unreadTestManifest(resume bool, created time.Time) model.Manifest {
	m := model.Manifest{ID: "run-unread", Created: created, Profile: model.Profile{Engine: "claude", Name: "Claude"}}
	m.Resume = resume
	return m
}

func unreadTestDone(lead model.Agent) (model.Snapshot, teamView) {
	return model.Snapshot{Agents: []model.Agent{lead}}, teamView{View: state.View{State: state.Done, Unread: true}}
}

func TestUnreadReplyCountTurnsAndSegments(t *testing.T) {
	base := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	at := func(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }

	u1, o1 := unreadTestPrompt("u1", at(1))
	u2, o2 := unreadTestPrompt("u2", at(10))
	a1 := unreadTestEntry(o1, "assistant", "a1", "first answer", at(2))
	a1b := unreadTestEntry(o1, "assistant", "a1b", "second segment", at(3))
	progress := unreadTestEntry(o1, "assistant", "p1", "working on it", at(2))
	progress.Commentary = true
	step := model.Entry{Time: at(3), Role: "step", Text: "run tool", Owner: o1}
	finalA := unreadTestEntry(o1, "assistant", "a-final", "final answer", at(4))
	finalB := unreadTestEntry(o1, "assistant", "a-final-b", "more", at(5))
	a2 := unreadTestEntry(o2, "assistant", "a2", "second answer", at(11))

	cases := []struct {
		name   string
		lead   model.Agent
		snap   model.Snapshot
		m      model.Manifest
		seen   time.Time
		reset  time.Time
		want   int
		unread bool
		state  state.State
	}{
		{
			name: "two unseen turns count twice",
			lead: model.Agent{ID: "lead", Status: model.Complete, StatusAt: at(12),
				UserTurns: []model.Entry{u1, u2}, Entries: []model.Entry{u1, a1, u2, a2}},
			m: unreadTestManifest(false, time.Time{}), want: 2,
		},
		{
			name: "unowned assistant record cannot be counted for multiple prompts",
			lead: model.Agent{ID: "lead", Status: model.Complete, StatusAt: at(12),
				UserTurns: []model.Entry{u1, u2}, Entries: []model.Entry{u1, a1, u2,
					unreadTestEntry(nil, "assistant", "hook", "unowned", at(11))}},
			m: unreadTestManifest(false, time.Time{}), want: 0,
		},
		{
			name: "unindexed latest prompt counted once along with earlier replies",
			lead: model.Agent{ID: "lead", Status: model.Complete, StatusAt: at(12),
				UserTurns: []model.Entry{u1}, Unindexed: &u2, Entries: []model.Entry{u1, a1, u2, a2}},
			m: unreadTestManifest(false, time.Time{}), want: 2,
		},
		{
			name: "seen between turns leaves only the newer reply",
			lead: model.Agent{ID: "lead", Status: model.Complete, StatusAt: at(12),
				UserTurns: []model.Entry{u1, u2}, Entries: []model.Entry{u1, a1, u2, a2}},
			m: unreadTestManifest(false, time.Time{}), seen: at(2), want: 1,
		},
		{
			name: "reset after both replies clears the count",
			lead: model.Agent{ID: "lead", Status: model.Complete, StatusAt: at(12),
				UserTurns: []model.Entry{u1, u2}, Entries: []model.Entry{u1, a1, u2, a2}},
			m: unreadTestManifest(false, time.Time{}), reset: at(12), want: 0,
		},
		{
			name: "several segments and duplicate streaming parts are one turn",
			lead: model.Agent{ID: "lead", Status: model.Complete, StatusAt: at(12),
				UserTurns: []model.Entry{u1}, Entries: []model.Entry{u1, a1, a1b,
					unreadTestEntry(o1, "assistant", "a1b", "second segment", at(3))}},
			m: unreadTestManifest(false, time.Time{}), want: 1,
		},
		{
			name: "progress and tool step are not replies; the final answer after them is one",
			lead: model.Agent{ID: "lead", Status: model.Complete, StatusAt: at(6),
				UserTurns: []model.Entry{u1}, Entries: []model.Entry{u1, progress, finalA, finalB},
				Steps: []model.Entry{step}},
			m: unreadTestManifest(false, time.Time{}), want: 1,
		},
		{
			name: "text followed by a tool step without a final answer is not a final reply",
			lead: model.Agent{ID: "lead", Status: model.Complete, StatusAt: at(6),
				UserTurns: []model.Entry{u1}, Entries: []model.Entry{u1, a1},
				Steps: []model.Entry{step}},
			m: unreadTestManifest(false, time.Time{}), want: 0,
		},
		{
			name: "system, error and tool entries never count",
			lead: model.Agent{ID: "lead", Status: model.Complete, StatusAt: at(6),
				UserTurns: []model.Entry{u1}, Entries: []model.Entry{u1,
					unreadTestEntry(o1, "system", "s1", "system prompt", at(2)),
					unreadTestEntry(o1, "error", "e1", "boom", at(3)),
					unreadTestEntry(o1, "tool", "t1", "tool", at(4))}},
			m: unreadTestManifest(false, time.Time{}), want: 0,
		},
		{
			name: "commentary only is not a final reply",
			lead: model.Agent{ID: "lead", Status: model.Complete, StatusAt: at(6),
				UserTurns: []model.Entry{u1}, Entries: []model.Entry{u1, progress}},
			m: unreadTestManifest(false, time.Time{}), want: 0,
		},
		{
			name: "interrupted latest turn is not a final reply",
			lead: model.Agent{ID: "lead", Status: model.Complete, StatusAt: at(6), Interrupted: true,
				UserTurns: []model.Entry{u1}, Entries: []model.Entry{u1, a1}},
			m: unreadTestManifest(false, time.Time{}), want: 0,
		},
		{
			name: "earlier unread final reply survives a later interrupted turn",
			lead: model.Agent{ID: "lead", Status: model.Complete, StatusAt: at(12), Interrupted: true,
				UserTurns: []model.Entry{u1, u2}, Entries: []model.Entry{u1, a1, u2, a2}},
			m: unreadTestManifest(false, time.Time{}), want: 1,
		},
		{
			name: "multi-segment turn with a final second segment still counts once",
			lead: model.Agent{ID: "lead", Status: model.Complete, StatusAt: at(12),
				UserTurns: []model.Entry{u1}, Entries: []model.Entry{u1, progress, a1,
					unreadTestEntry(o1, "assistant", "a2", "second answer", at(11)),
					unreadTestEntry(o1, "assistant", "a2b", "more", at(12))}},
			m: unreadTestManifest(false, time.Time{}), want: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap, v := unreadTestDone(tc.lead)
			if tc.lead.StatusAt.IsZero() {
				snap.Agents[0].StatusAt = at(12)
			}
			snap.Agents[0].Status = model.Complete
			snap.Agents[0].StatusAt = tc.lead.StatusAt
			if got := unreadReplyCount(tc.m, snap, v, tc.seen, tc.reset); got != tc.want {
				t.Fatalf("unreadReplyCount = %d, want %d", got, tc.want)
			}
		})
	}

	// The helper never changes the existing unread or state semantics.
	lead := model.Agent{ID: "lead", Status: model.Complete, StatusAt: at(12),
		UserTurns: []model.Entry{u1}, Entries: []model.Entry{u1, a1}}
	snap, v := unreadTestDone(lead)
	v.State, v.Unread = state.Working, false
	if got := unreadReplyCount(unreadTestManifest(false, time.Time{}), snap, v, time.Time{}, time.Time{}); got != 0 {
		t.Fatalf("working card got unread replies %d", got)
	}
	v.State, v.Unread = state.Done, false
	if got := unreadReplyCount(unreadTestManifest(false, time.Time{}), snap, v, time.Time{}, time.Time{}); got != 0 {
		t.Fatalf("read card got unread replies %d", got)
	}
	v.State, v.Unread = state.Done, true
	if got := unreadReplyCount(unreadTestManifest(false, time.Time{}), snap, v, at(1), time.Time{}); got != 1 {
		t.Fatalf("unread card got %d, want 1", got)
	}
	v.autoContinueHeld = true
	if got := unreadReplyCount(unreadTestManifest(false, time.Time{}), snap, v, at(1), time.Time{}); got != 0 {
		t.Fatalf("auto-continue held card got unread replies %d", got)
	}
}

func TestUnreadReplyCountBoundaries(t *testing.T) {
	base := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	at := func(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }

	u1, o1 := unreadTestPrompt("u1", at(1))
	u2, o2 := unreadTestPrompt("u2", at(10))
	a1 := unreadTestEntry(o1, "assistant", "a1", "first answer", at(2))
	a2 := unreadTestEntry(o2, "assistant", "a2", "second answer", at(11))

	build := func(m model.Manifest, cleared time.Time, handoff *model.HandOff, seen, reset time.Time) int {
		lead := model.Agent{ID: "lead", Status: model.Complete, StatusAt: at(11),
			UserTurns: []model.Entry{u1, u2}, Entries: []model.Entry{u1, a1, u2, a2}}
		snap, v := unreadTestDone(lead)
		snap.Cleared = cleared
		v.HandedTo = handoff
		return unreadReplyCount(m, snap, v, seen, reset)
	}

	// /clear and handoff ignore prior replies; resume ignores the whole old
	// session; each boundary still keeps replies after it.
	if got := build(unreadTestManifest(false, time.Time{}), at(3), nil, time.Time{}, time.Time{}); got != 1 {
		t.Fatalf("clear boundary = %d, want 1", got)
	}
	if got := build(unreadTestManifest(false, time.Time{}), time.Time{}, &model.HandOff{At: at(3)}, time.Time{}, time.Time{}); got != 1 {
		t.Fatalf("handoff boundary = %d, want 1", got)
	}
	if got := build(unreadTestManifest(true, at(3)), time.Time{}, nil, time.Time{}, time.Time{}); got != 1 {
		t.Fatalf("resume boundary = %d, want 1", got)
	}
	if got := build(unreadTestManifest(true, at(20)), time.Time{}, nil, time.Time{}, time.Time{}); got != 0 {
		t.Fatalf("old history after resume = %d, want 0", got)
	}
	if got := build(unreadTestManifest(true, time.Time{}), time.Time{}, nil, time.Time{}, time.Time{}); got != 0 {
		t.Fatalf("resume without creation time = %d, want 0 (unconfirmed)", got)
	}
	// Seeding with a resume's new reply after its creation counts only it.
	m := unreadTestManifest(true, at(3))
	if got := build(m, time.Time{}, nil, at(5), time.Time{}); got != 1 {
		t.Fatalf("resume seen boundary = %d, want 1", got)
	}
}

func TestUnreadReplyCountWindowAndIdentityGuards(t *testing.T) {
	base := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	at := func(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }

	// 100 entries with the oldest after the boundary: the window may have
	// dropped an unread reply, so keep the signal and omit the number.
	var full []model.Entry
	u, o := unreadTestPrompt("u1", at(1))
	full = append(full, u)
	for i := 1; i < model.MaxEntries; i++ {
		full = append(full, unreadTestEntry(o, "assistant", "a", "answer", at(1+i)))
	}
	lead := model.Agent{ID: "lead", Status: model.Complete, StatusAt: at(200),
		UserTurns: []model.Entry{u}, Entries: full}
	snap, v := unreadTestDone(lead)
	if got := unreadReplyCount(unreadTestManifest(false, time.Time{}), snap, v, time.Time{}, time.Time{}); got != 0 {
		t.Fatalf("truncated entry window = %d, want 0", got)
	}
	// If the oldest retained entry is before the boundary, later entries are
	// complete even at the cap.
	seen := at(2)
	if got := unreadReplyCount(unreadTestManifest(false, time.Time{}), snap, v, seen, time.Time{}); got != 1 {
		// With all entries contiguous the one final answer is after seen; the
		// oldest entry is at(1) before seen, so the count is confirmed.
		t.Fatalf("complete tail entry window = %d, want 1", got)
	}

	// 100 prompts with the oldest after the boundary: an unread turn may have
	// been evicted from the prompt window.
	var turns []model.Entry
	var entries []model.Entry
	for i := 0; i < model.MaxUserTurns; i++ {
		p, owner := unreadTestPrompt("u"+string(rune('A'+i%26))+string(rune('a'+i/26)), at(1+i))
		turns = append(turns, p)
		entries = append(entries, p, unreadTestEntry(owner, "assistant", "a", "answer", at(1+i)))
	}
	if got := unreadReplyCount(unreadTestManifest(false, time.Time{}),
		model.Snapshot{Agents: []model.Agent{{ID: "lead", Status: model.Complete, StatusAt: at(200), UserTurns: turns, Entries: entries}}},
		teamView{View: state.View{State: state.Done, Unread: true}}, time.Time{}, time.Time{}); got != 0 {
		t.Fatalf("truncated user turn window = %d, want 0", got)
	}

	// A step window starting after the answer cannot prove it was final.
	p1, o1 := unreadTestPrompt("u1", at(1))
	p2, o2 := unreadTestPrompt("u2", at(10))
	steps := make([]model.Entry, 0, model.MaxSteps)
	for i := 0; i < model.MaxSteps; i++ {
		steps = append(steps, model.Entry{Time: at(11 + i), Role: "step", Text: "tool", Owner: o2})
	}
	lead = model.Agent{ID: "lead", Status: model.Complete, StatusAt: at(100),
		UserTurns: []model.Entry{p1, p2},
		Entries: []model.Entry{p1, unreadTestEntry(o1, "assistant", "a1", "old answer", at(2)),
			p2, unreadTestEntry(o2, "assistant", "a2", "new answer", at(100))},
		Steps: steps}
	snap, v = unreadTestDone(lead)
	// Turn 1's answer precedes the retained step window; omit rather than
	// risk counting a non-final reply.
	if got := unreadReplyCount(unreadTestManifest(false, time.Time{}), snap, v, time.Time{}, time.Time{}); got != 0 {
		t.Fatalf("truncated step window = %d, want 0", got)
	}

	// An assistant answer owned by a turn not in the visible prompt window is
	// not attributed to another turn.
	other := &model.PromptRef{ID: "evicted"}
	lead = model.Agent{ID: "lead", Status: model.Complete, StatusAt: at(20),
		UserTurns: []model.Entry{p1},
		Entries:   []model.Entry{p1, unreadTestEntry(other, "assistant", "late", "late answer", at(5))}}
	snap, v = unreadTestDone(lead)
	if got := unreadReplyCount(unreadTestManifest(false, time.Time{}), snap, v, time.Time{}, time.Time{}); got != 0 {
		t.Fatalf("unknown owner = %d, want 0", got)
	}

	// Identity and permission boundaries: only the run's native lead can carry
	// the count; members, runner agents and other engines (generic terminal
	// state) keep their own unread semantics.
	good := model.Agent{ID: "lead", Status: model.Complete, StatusAt: at(5),
		UserTurns: []model.Entry{p1}, Entries: []model.Entry{p1, unreadTestEntry(o1, "assistant", "a1", "ok", at(2))}}
	for _, tc := range []struct {
		name string
		lead model.Agent
		m    model.Manifest
	}{
		{"member", func() model.Agent { a := good; a.ParentID = "lead"; return a }(), unreadTestManifest(false, time.Time{})},
		{"runner", func() model.Agent { a := good; a.Kind = "task:codex"; return a }(), unreadTestManifest(false, time.Time{})},
		{"other engine", good, func() model.Manifest {
			m := unreadTestManifest(false, time.Time{})
			m.Profile.Engine = "other"
			return m
		}()},
	} {
		snap, v := unreadTestDone(tc.lead)
		if got := unreadReplyCount(tc.m, snap, v, time.Time{}, time.Time{}); got != 0 {
			t.Fatalf("%s: unreadReplyCount = %d, want 0", tc.name, got)
		}
	}
}

func TestUnreadRepliesCardSummaryAndEventConsistency(t *testing.T) {
	v := teamView{Run: "run-unread", WS: "ws", Terminal: "t", Revision: "rev",
		View:          state.View{State: state.Done, Unread: true, Attention: 2, StateStartedAt: time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)},
		UnreadReplies: 2}
	card := summarize(v)
	if card.UnreadReplies != 2 {
		t.Fatalf("card unreadReplies = %d, want 2", card.UnreadReplies)
	}
	summary := summarizeMembers(card)
	if summary.UnreadReplies != 2 {
		t.Fatalf("summary unreadReplies = %d, want 2", summary.UnreadReplies)
	}
	for name, value := range map[string]any{"card": card, "summary": summary} {
		b, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), `"unreadReplies":2`) {
			t.Fatalf("%s json lacks unreadReplies: %s", name, b)
		}
	}
	ev := newAgentEvent("run-unread", "ws", v)
	if ev.UnreadReplies != 2 {
		t.Fatalf("event unreadReplies = %d, want 2", ev.UnreadReplies)
	}
	b, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"unreadReplies":2`) {
		t.Fatalf("event json lacks unreadReplies: %s", b)
	}

	// Reading clears the field on every representation and changes the event
	// identity so an incremental feed refreshes the summary.
	read := v
	read.View.Unread = false
	read.View.Attention = 0
	read.UnreadReplies = 0
	if ev2 := newAgentEvent("run-unread", "ws", read); ev2.UnreadReplies != 0 || ev.sameAs(ev2) {
		t.Fatalf("read event did not clear/change: %+v", ev2)
	} else {
		raw, _ := json.Marshal(ev2)
		if strings.Contains(string(raw), "unreadReplies") {
			t.Fatalf("read event kept unreadReplies: %s", raw)
		}
	}
	if got := summarize(read).UnreadReplies; got != 0 {
		t.Fatalf("read card kept unreadReplies %d", got)
	}
	readJSON, err := json.Marshal(summarize(read))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(readJSON), "unreadReplies") {
		t.Fatalf("read card json kept unreadReplies: %s", readJSON)
	}

	// A count-only change (stale seen while the card stays unread) also
	// differs for the feed identity.
	one := v
	one.UnreadReplies = 1
	if ev.sameAs(newAgentEvent("run-unread", "ws", one)) {
		t.Fatal("event identity ignored an unreadReplies change")
	}
}

// The listing handler, both member projections and the team view carry the
// same value through the real view cache; seeing the run clears it.
func TestUnreadRepliesListAndSeen(t *testing.T) {
	base := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	u, owner := unreadTestPrompt("u1", base.Add(time.Second))
	a1 := unreadTestEntry(owner, "assistant", "a1", "done", base.Add(2*time.Second))
	a2 := unreadTestEntry(owner, "assistant", "a2", "another segment", base.Add(3*time.Second))
	run := store.NewID()
	ws := "unread-ws"
	snap := model.Snapshot{Revision: "unread-test", Agents: []model.Agent{{
		ID: run, Status: model.Complete, StatusAt: base.Add(4 * time.Second),
		UserTurns: []model.Entry{u}, Entries: []model.Entry{u, a1, a2},
	}}}
	e := newHandlerEnv(t, New)
	m := model.Manifest{Version: 1, ID: run, WorkspaceID: ws, CWD: e.home, RootSessionID: run,
		Profile: model.Profile{Engine: "claude", Name: "Claude"}, Demo: true}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	info := ptyd.Info{ID: "term-unread", WS: ws, Alive: true, Agent: []byte(
		`{"run":"` + run + `","engine":"claude","profile":"Claude"}`)}
	ready := make(chan struct{})
	close(ready)
	entry := &agentRun{manifest: m, snap: snap, loadedAt: time.Now(), ready: ready,
		view: teamView{Run: run, WS: ws, Terminal: info.ID}, viewRev: snap.Revision, viewAt: time.Now()}
	e.s.agents.runs[run] = entry
	terms := map[string]ptyd.Info{run: info}
	read := func(query string, out any) []byte {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/agents?ws="+ws+query, nil)
		rec := httptest.NewRecorder()
		e.s.writeAgentList(rec, req, terms, 1)
		if rec.Code != http.StatusOK {
			t.Fatalf("list %q: %d %s", query, rec.Code, rec.Body)
		}
		if out != nil {
			if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
		return rec.Body.Bytes()
	}

	var cards []agentCard
	read("", &cards)
	if len(cards) != 1 || !cards[0].Unread || cards[0].UnreadReplies != 1 {
		t.Fatalf("cards = %+v, want done-unread with 1 unread reply", cards)
	}
	var summary []agentSummaryCard
	rawSummary := read("&members=summary", &summary)
	if len(summary) != 1 || summary[0].UnreadReplies != 1 {
		t.Fatalf("summary cards = %+v, want unreadReplies 1", summary)
	}
	if !strings.Contains(string(rawSummary), `"unreadReplies":1`) {
		t.Fatalf("summary json missing unreadReplies: %s", rawSummary)
	}
	team, _, err := e.s.agents.teamWithEvent(t.Context(), run, info.ID, &info, 1, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if team.UnreadReplies != 1 {
		t.Fatalf("team unreadReplies = %d, want 1", team.UnreadReplies)
	}

	// Seeing the run clears the count on the next card, summary and team view.
	entry.mu.Lock()
	entry.track.Seen(base.Add(5 * time.Second))
	entry.mu.Unlock()
	cards = nil
	read("", &cards)
	if len(cards) != 1 || cards[0].Unread || cards[0].UnreadReplies != 0 {
		t.Fatalf("card after seen = %+v, want cleared", cards)
	}
	summary = nil
	read("&members=summary", &summary)
	if len(summary) != 1 || summary[0].Unread || summary[0].UnreadReplies != 0 {
		t.Fatalf("summary after seen = %+v, want cleared", summary)
	}
	team, _, err = e.s.agents.teamWithEvent(t.Context(), run, info.ID, &info, 1, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if team.Unread || team.UnreadReplies != 0 {
		t.Fatalf("team after seen = %+v, want cleared", team.View)
	}
}
