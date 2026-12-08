package server

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

// editRecords is a Claude transcript in which the agent edited each path at
// its time (tool_use + successful tool_result).
func editRecords(edits map[string]time.Time) []string {
	var out []string
	i := 0
	for path, at := range edits {
		i++
		id := "call-" + string(rune('a'+i))
		ts := at.UTC().Format(time.RFC3339Nano)
		use, _ := json.Marshal(map[string]any{"type": "assistant", "uuid": id + "-use", "timestamp": ts, "message": map[string]any{"role": "assistant",
			"content": []any{map[string]any{"type": "tool_use", "id": id, "name": "Edit", "input": map[string]any{"file_path": path, "old_string": "a", "new_string": "b"}}}}})
		res, _ := json.Marshal(map[string]any{"type": "user", "uuid": id + "-res", "timestamp": ts, "message": map[string]any{"role": "user",
			"content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": "ok"}}}})
		out = append(out, string(use), string(res))
	}
	return out
}

// overlapRun creates a run in cwd that started at created and made edits.
func (e *env) overlapRun(t *testing.T, ws, cwd string, created time.Time, title string, edits map[string]time.Time) model.Manifest {
	t.Helper()
	transcript := filepath.Join(t.TempDir(), "session.jsonl")
	writeNativeTranscript(t, transcript, editRecords(edits)...)
	m := model.Manifest{Version: 1, ID: store.NewID(), Created: created, CWD: cwd, WorkspaceID: ws, Title: title,
		RootSessionID: "sess-" + title, Transcript: transcript, Profile: model.Profile{Engine: "claude", Command: "claude", Name: "CC"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	return m
}

func overlapsOf(t *testing.T, e *env, m model.Manifest) map[string][]string {
	t.Helper()
	v, err := e.s.agents.team(m.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for _, o := range v.Overlaps {
		for _, a := range o.Agents {
			out[o.Rel] = append(out[o.Rel], a.Title)
		}
	}
	return out
}

// FT10-03: two Agents that each changed a file after the other started both
// say so, also when one reached the checkout through a symlink and the name
// has glob characters; an Agent that started after the other's last edit of
// the file worked on top of it and is not reported, and the start comes from
// the review's start snapshot when the run has one.
func TestAgentOverlapsBetweenRuns(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := filepath.Join(e.home, "repo")
	if err := os.MkdirAll(filepath.Join(root, "src"), 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(e.home, "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	var ws wsView
	e.createProject("same", []string{root}, &ws)
	t0 := time.Now().Add(-time.Hour).UTC()
	at := func(min int) time.Time { return t0.Add(time.Duration(min) * time.Minute) }
	shared := "src/处理 [1]*?.go"
	a := e.overlapRun(t, ws.ID, root, at(0), "A", map[string]time.Time{filepath.Join(root, shared): at(5), filepath.Join(root, "a.go"): at(5)})
	b := e.overlapRun(t, ws.ID, link, at(1), "B", map[string]time.Time{shared: at(6)}) // relative to the symlinked cwd
	c := e.overlapRun(t, ws.ID, root, at(10), "C", map[string]time.Time{filepath.Join(root, shared): at(11)})

	evA := func() agentEvent {
		v, err := e.s.agents.team(a.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		return newAgentEvent(a.ID, ws.ID, v)
	}
	before := evA() // only A is in the hub yet
	for _, m := range []model.Manifest{b, c} {
		overlapsOf(t, e, m) // load B and C
	}
	if after := evA(); after.sameAs(before) {
		t.Fatal("A got no event when B started sharing its file")
	}
	for _, tc := range []struct {
		m    model.Manifest
		want string
	}{{a, "B"}, {b, "A"}, {c, ""}} {
		got := overlapsOf(t, e, tc.m)
		if strings.Join(got[shared], ",") != tc.want || len(got) > 1 {
			t.Errorf("%s overlaps %v, want %s: %q", tc.m.Title, got, shared, tc.want)
		}
	}
	card := summarize(func() teamView { v, _ := e.s.agents.team(a.ID, ""); return v }())
	if len(card.Overlaps) != 1 || card.Overlaps[0].Agents[0].Run != b.ID || card.Overlaps[0].Agents[0].WS != ws.ID {
		t.Fatalf("card overlaps %+v", card.Overlaps)
	}

	// B's start snapshot was taken after A's edit: B worked on top of it.
	e.s.AgentStartedAt = func(run string) (time.Time, bool) { return at(5).Add(time.Second), run == b.ID }
	for _, m := range []model.Manifest{a, b} {
		e.s.agents.mu.Lock()
		e.s.agents.runs[m.ID].viewRev = "" // rebuild the change set
		e.s.agents.mu.Unlock()
		overlapsOf(t, e, m)
	}
	for _, m := range []model.Manifest{a, b} {
		if got := overlapsOf(t, e, m); len(got) != 0 {
			t.Errorf("%s overlaps %v after B's start snapshot", m.Title, got)
		}
	}
}

// The review's entry: FileOverlaps answers for the paths the review found
// (command changes included), keyed by those paths.
func TestFileOverlapsForReviewPaths(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := filepath.Join(e.home, "repo")
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}
	var ws wsView
	e.createProject("review", []string{root}, &ws)
	t0 := time.Now().Add(-time.Hour).UTC()
	a := e.overlapRun(t, ws.ID, root, t0, "A", map[string]time.Time{})
	b := e.overlapRun(t, ws.ID, root, t0, "B", map[string]time.Time{filepath.Join(root, "gen.go"): t0.Add(2 * time.Minute)})
	overlapsOf(t, e, b)
	got := e.s.FileOverlaps(a.ID, map[string]time.Time{
		filepath.Join(root, "gen.go"):  t0.Add(time.Minute), // a command change of A
		filepath.Join(root, "mine.go"): t0.Add(time.Minute),
	})
	if len(got) != 1 || len(got[filepath.Join(root, "gen.go")]) != 1 || got[filepath.Join(root, "gen.go")][0].Title != "B" {
		t.Fatalf("FileOverlaps = %+v", got)
	}
	if got := e.s.FileOverlaps("missing", map[string]time.Time{filepath.Join(root, "gen.go"): t0}); len(got) != 0 {
		t.Fatalf("unknown run: %+v", got)
	}
}

// ① A file two members of one team changed names both with their ids, so
// the team view can open each member.
func TestTeamConflictsCarryMemberIDs(t *testing.T) {
	at := time.Now()
	snap := model.Snapshot{Agents: []model.Agent{
		{ID: "lead", Changes: []model.Change{{Path: "/r/x.go", At: at}}},
		{ID: "m1", ParentID: "lead", Name: "worker", Changes: []model.Change{{Path: "/r/x.go", At: at}, {Path: "/r/y.go", At: at}}},
	}}
	v := buildTeam(model.Manifest{ID: "run", CWD: "/r"}, "", snap, at, "")
	if len(v.Conflicts) != 1 || v.Conflicts[0].Path != "/r/x.go" || len(v.Conflicts[0].Members) != 2 ||
		v.Conflicts[0].Members[0].ID != "lead" || v.Conflicts[0].Members[1].ID != "m1" || v.Conflicts[0].Members[1].Name != "worker" {
		t.Fatalf("conflicts %+v", v.Conflicts)
	}
}

func TestAgentClosedRunLRUDoesNotPolluteActiveOverlaps(t *testing.T) {
	if isolate(t) {
		return
	}
	prevCap := maxClosedCachedRuns
	maxClosedCachedRuns = 3
	t.Cleanup(func() { maxClosedCachedRuns = prevCap })

	e := newEnv(t)
	root := filepath.Join(e.home, "repo")
	if err := os.MkdirAll(filepath.Join(root, "src"), 0755); err != nil {
		t.Fatal(err)
	}
	var ws wsView
	e.createProject("closed-lru", []string{root}, &ws)

	t0 := time.Now().Add(-time.Hour).UTC()
	shared := filepath.Join(root, "src", "shared.go")
	a := e.overlapRun(t, ws.ID, root, t0, "A", map[string]time.Time{shared: t0.Add(5 * time.Minute)})
	b := e.overlapRun(t, ws.ID, root, t0.Add(time.Minute), "B", map[string]time.Time{shared: t0.Add(6 * time.Minute)})

	var loadCountB atomic.Int32
	prevLoad := wholeLoad.Load()
	wrapped := func(l *providers.Loader, m model.Manifest) model.Snapshot {
		if m.ID == b.ID {
			loadCountB.Add(1)
		}
		return (*prevLoad)(l, m)
	}
	wholeLoad.Store(&wrapped)
	t.Cleanup(func() { wholeLoad.Store(prevLoad) })

	// Both A and B loaded: active overlap exists.
	if got := overlapsOf(t, e, a); len(got) != 0 {
		t.Fatalf("A before B: %v", got)
	}
	if got := overlapsOf(t, e, b); len(got) != 1 {
		t.Fatalf("B after A: %v", got)
	}
	if got := overlapsOf(t, e, a); len(got) != 1 {
		t.Fatalf("A after B: %v", got)
	}
	if loadCountB.Load() != 1 {
		t.Fatalf("B cold loads = %d, want 1", loadCountB.Load())
	}

	// Attach live-only state to B (follow + continues), then simulate a 1s poll
	// tick where only A still has an active terminal.
	e.s.agents.setFollow(b.ID, true)
	if _, err := e.s.continues.stateFor(b.ID); err != nil {
		t.Fatal(err)
	}
	e.s.continues.scheduleRetry(b.ID, time.Hour)
	genBeforePrune := e.s.agents.filesGen.Load()

	e.s.agents.prune(map[string]bool{a.ID: true})

	// Live-only state for B must be dropped and filesGen bumped immediately.
	if e.s.agents.followed(b.ID) {
		t.Fatal("closed run B kept follow state after prune")
	}
	e.s.continues.mu.Lock()
	_, hasState := e.s.continues.states[b.ID]
	_, hasRetry := e.s.continues.retries[b.ID]
	e.s.continues.mu.Unlock()
	if hasState || hasRetry {
		t.Fatalf("closed run B kept continues state=%v retry=%v after prune", hasState, hasRetry)
	}
	if e.s.agents.filesGen.Load() <= genBeforePrune {
		t.Fatal("prune dropping closed run B's files did not bump filesGen")
	}
	if got := overlapsOf(t, e, a); len(got) != 0 {
		t.Fatalf("A still saw overlap from closed run B: %v", got)
	}
	if w, ok := e.s.agents.writer(shared); !ok || w.Run != a.ID {
		t.Fatalf("writer(%s) = %+v %v, want active run A (%s)", shared, w, ok, a.ID)
	}

	// B must remain cached in h.runs across repeated poll ticks and views without
	// cold-reparsing, and viewing B (even after viewMaxAge) must not repopulate
	// B.files or bump filesGen or pollute A's overlaps.
	genAfterPrune := e.s.agents.filesGen.Load()
	for i := 0; i < 3; i++ {
		e.s.agents.prune(map[string]bool{a.ID: true})
		entB, err := e.s.agents.entry(b.ID)
		if err != nil {
			t.Fatal(err)
		}
		entB.mu.Lock()
		entB.viewAt = time.Now().Add(-viewMaxAge - time.Second)
		entB.loadedAt = time.Now()
		entB.mu.Unlock()
		if v, err := e.s.agents.team(b.ID, ""); err != nil || len(v.Overlaps) != 0 {
			t.Fatalf("closed view B[%d]: overlaps=%+v err=%v", i, v.Overlaps, err)
		}
	}
	if loadCountB.Load() != 1 {
		t.Fatalf("closed run B was cold-reparsed (%d loads, want 1)", loadCountB.Load())
	}
	if e.s.agents.filesGen.Load() != genAfterPrune {
		t.Fatalf("viewing closed run B bumped filesGen from %d to %d", genAfterPrune, e.s.agents.filesGen.Load())
	}
	if got := overlapsOf(t, e, a); len(got) != 0 {
		t.Fatalf("A saw overlap after viewing closed run B: %v", got)
	}

	// Bounded closed-run LRU (cap=3): active run A does not consume closed cap,
	// and touching an older closed run promotes it to MRU so the oldest untouched
	// closed run is evicted first.
	closed := make([]model.Manifest, 4)
	for i := range closed {
		closed[i] = e.overlapRun(t, ws.ID, root, t0.Add(time.Duration(i+2)*time.Minute), fmt.Sprintf("C%d", i), map[string]time.Time{shared: t0.Add(7 * time.Minute)})
		ent, err := e.s.agents.load(closed[i].ID)
		if err != nil {
			t.Fatal(err)
		}
		ent.mu.Unlock()
	}
	// At this point closed runs in hub are: B, C0, C1, C2, C3 (5 total, cap=3).
	// Touch B and C0 so MRU order among closed runs is B, C0, C3 (newest), while C1 and C2 are oldest.
	if _, err := e.s.agents.entry(closed[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.agents.entry(b.ID); err != nil {
		t.Fatal(err)
	}
	e.s.agents.prune(map[string]bool{a.ID: true})

	e.s.agents.mu.Lock()
	_, hasA := e.s.agents.runs[a.ID]
	_, hasB := e.s.agents.runs[b.ID]
	_, hasC0 := e.s.agents.runs[closed[0].ID]
	_, hasC1 := e.s.agents.runs[closed[1].ID]
	_, hasC2 := e.s.agents.runs[closed[2].ID]
	_, hasC3 := e.s.agents.runs[closed[3].ID]
	totalRuns := len(e.s.agents.runs)
	e.s.agents.mu.Unlock()
	if !hasA || !hasB || !hasC0 || !hasC3 || hasC1 || hasC2 || totalRuns != 4 {
		t.Fatalf("LRU state mismatch: A=%v B=%v C0=%v C1=%v C2=%v C3=%v total=%d", hasA, hasB, hasC0, hasC1, hasC2, hasC3, totalRuns)
	}
	if got := overlapsOf(t, e, a); len(got) != 0 {
		t.Fatalf("active A polluted by cached closed runs: %v", got)
	}

	// Re-activating B (e.g. after resume) immediately restores B's active overlap files,
	// without inheriting stale PTY working observations from its prior closed launch.
	entB, err := e.s.agents.entry(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	e.s.agents.markActive(map[string]bool{a.ID: true, b.ID: true})
	entB.mu.Lock()
	entB.workingAt = map[int]bool{999: true}
	entB.observations = map[string]ptyObservation{"old-term": {pid: 999, working: true}}
	entB.mu.Unlock()
	e.s.agents.setFollow("orphan-follow-run", true)
	e.s.agents.prune(map[string]bool{a.ID: true})
	if e.s.agents.followed("orphan-follow-run") {
		t.Fatal("prune did not sweep orphaned follow entry")
	}
	e.s.agents.markActive(map[string]bool{a.ID: true, b.ID: true})
	if obs := e.s.agents.observedAtPTY(999); obs[b.ID].working {
		t.Fatalf("reactivated B inherited stale workingAt from closed launch: %+v", obs)
	}
	if got := overlapsOf(t, e, b); len(got) != 1 {
		t.Fatalf("reactivated B overlaps = %v, want 1", got)
	}
	if got := overlapsOf(t, e, a); len(got) != 1 {
		t.Fatalf("A after reactivating B overlaps = %v, want 1", got)
	}

	// Changing LaunchID via withManifest on a cached run resets loadedAt and stale PTY caches.
	entB.mu.Lock()
	entB.loadedAt = time.Now()
	entB.workingAt = map[int]bool{777: true}
	entB.mu.Unlock()
	if err := e.s.WithManifest(b.ID, func() error {
		cur, err := store.Manifest(b.ID)
		if err != nil {
			return err
		}
		cur.LaunchID = "relaunch-2"
		return store.Write(b.ID, "manifest.json", cur)
	}); err != nil {
		t.Fatal(err)
	}
	entB.mu.Lock()
	launchAfter := entB.manifest.LaunchID
	loadedAfter := entB.loadedAt
	workingAfter := len(entB.workingAt)
	entB.mu.Unlock()
	if launchAfter != "relaunch-2" || !loadedAfter.IsZero() || workingAfter != 0 {
		t.Fatalf("withManifest relaunch did not reset cached state: launch=%q loadedAt=%v workingAt=%d", launchAfter, loadedAfter, workingAfter)
	}

	// renamedSource invalidates cached closed fork views without publishing events
	// for closed forks, while still publishing for active forks.
	sub := &agentSub{C: make(chan agentEvent, 8), Resync: make(chan struct{}, 1)}
	e.s.agents.subMu.Lock()
	e.s.agents.subs[sub] = struct{}{}
	e.s.agents.subMu.Unlock()
	t.Cleanup(func() {
		e.s.agents.subMu.Lock()
		delete(e.s.agents.subs, sub)
		e.s.agents.subMu.Unlock()
	})
	e.s.agents.prune(map[string]bool{a.ID: true})
	entB.mu.Lock()
	entB.manifest.ForkRunID = a.ID
	entB.viewRev = "rev-1"
	entB.viewAt = time.Now()
	entB.view.Fork = &forkRef{Run: a.ID, Title: "old-A"}
	entB.mu.Unlock()
	e.s.agents.renamedSource(a.ID)
	entB.mu.Lock()
	forkTitleCleared := entB.view.Fork != nil && entB.view.Fork.Title == "" && entB.viewRev == ""
	entB.mu.Unlock()
	if !forkTitleCleared {
		t.Fatal("renamedSource did not invalidate cached closed fork view")
	}
	select {
	case ev := <-sub.C:
		t.Fatalf("renamedSource published event for closed cached fork: %+v", ev)
	default:
	}
	e.s.agents.markActive(map[string]bool{a.ID: true, b.ID: true})
	e.s.agents.renamedSource(a.ID)
	select {
	case ev := <-sub.C:
		if ev.Run != b.ID {
			t.Fatalf("renamedSource active fork event = %+v, want run %s", ev, b.ID)
		}
	default:
		t.Fatal("renamedSource did not publish event for active fork")
	}

	// Hard forget (used on ptyd restart) still clears both active and closed runs.
	e.s.agents.forget(map[string]bool{})
	e.s.agents.mu.Lock()
	afterForget := len(e.s.agents.runs)
	e.s.agents.mu.Unlock()
	if afterForget != 0 {
		t.Fatalf("forget({}) left %d runs in hub, want 0", afterForget)
	}
}
