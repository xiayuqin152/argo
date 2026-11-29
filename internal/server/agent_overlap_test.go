package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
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
