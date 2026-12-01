package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
)

// FT44-01: a symlinked name counts once, a deleted file still counts, an edit
// at the question's own instant or before it does not, and no ask time means 0.
func TestChangedSinceCountsFilesOnceAfterTheQuestion(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.go")
	write(t, real, "x")
	link := filepath.Join(dir, "link.go")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 5, 19, 10, 0, 0, time.UTC)
	files := []fileView{
		{Path: link, At: at.Add(time.Minute)},
		{Path: real, At: at.Add(2 * time.Minute)},
		{Path: filepath.Join(dir, "gone.go"), At: at.Add(time.Minute)},
		{Path: filepath.Join(dir, "same.go"), At: at},
		{Path: filepath.Join(dir, "old.go"), At: at.Add(-time.Minute)},
	}
	if got := changedSince(at, files); got != 2 {
		t.Fatalf("changedSince = %d, want 2 (real.go via both names, gone.go)", got)
	}
	if got := changedSince(time.Time{}, files); got != 0 {
		t.Fatalf("no ask time: %d", got)
	}
}

// The listing counts other Agents of the same workspace, not other
// workspaces; /api/attention carries when the question was asked.
func TestWaitingQuestionCarriesAskTimeAndWorkspaceChanges(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, b := e.repos()
	wa, wb := e.workspace(a), e.workspace(b)
	_, asker := notificationAgent(t, e, wa, a)
	_, editor := notificationAgent(t, e, wa, a)
	_, stranger := notificationAgent(t, e, wb, b)
	asked := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	lines := func(records ...map[string]any) string {
		var out []string
		for _, r := range records {
			data, _ := json.Marshal(r)
			out = append(out, string(data))
		}
		return strings.Join(out, "\n") + "\n"
	}
	call := func(at time.Time, id, name string, input map[string]any) map[string]any {
		return map[string]any{"type": "assistant", "timestamp": at, "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_use", "id": id, "name": name, "input": input}}}}
	}
	result := func(at time.Time, id string) map[string]any {
		return map[string]any{"type": "user", "timestamp": at, "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": id, "content": "ok"}}}}
	}
	writeFile := func(at time.Time, id, path string) []map[string]any {
		return []map[string]any{call(at, id, "Write", map[string]any{"file_path": path, "content": "x"}), result(at, id)}
	}
	transcript := func(cwd, session string, records []map[string]any) {
		write(t, filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(cwd), session+".jsonl"), lines(records...))
	}
	transcript(a, asker.RootSessionID, []map[string]any{call(asked, "q1", "AskUserQuestion", map[string]any{"questions": []any{
		map[string]any{"question": "要不要把 skip_time 默认值改成 5", "options": []any{map[string]any{"label": "改"}}}}})})
	var edits []map[string]any
	edits = append(edits, writeFile(asked.Add(-time.Minute), "w0", filepath.Join(a, "before.go"))...)
	edits = append(edits, writeFile(asked.Add(time.Minute), "w1", filepath.Join(a, "skip.go"))...)
	edits = append(edits, writeFile(asked.Add(2*time.Minute), "w2", filepath.Join(a, "skip_test.go"))...)
	transcript(a, editor.RootSessionID, edits)
	transcript(b, stranger.RootSessionID, writeFile(asked.Add(time.Minute), "w3", filepath.Join(b, "other.go")))

	card := waitCard(t, e, wa, asker.ID, func(c agentCard) bool { return c.State == state.Waiting && c.Ask != nil })
	waitCard(t, e, wa, editor.ID, func(c agentCard) bool { return true })
	deadline := time.Now().Add(10 * time.Second)
	for card.Ask.ChangedSince != 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		card = cardOf(t, e, wa, asker.ID)
	}
	if !card.Ask.At.Equal(asked) || card.Ask.ChangedSince != 2 {
		t.Fatalf("ask at %v changedSince %d, want %v and 2 (skip.go, skip_test.go)", card.Ask.At, card.Ask.ChangedSince, asked)
	}
	var snapshot struct {
		Waiting []attentionQuestion `json:"waiting"`
	}
	e.api(http.MethodGet, "/api/attention", nil, &snapshot)
	if len(snapshot.Waiting) != 1 || !snapshot.Waiting[0].At.Equal(asked) {
		t.Fatalf("attention question time: %+v", snapshot.Waiting)
	}
}

func TestChangedSinceSymlinkResolverEdges(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	realDir := filepath.Join(base, "realdir")
	if err := os.MkdirAll(realDir, 0755); err != nil {
		t.Fatal(err)
	}
	dirLink := filepath.Join(base, "dirlink")
	if err := os.Symlink(realDir, dirLink); err != nil {
		t.Fatal(err)
	}
	fileA := filepath.Join(realDir, "a.go")
	fileB := filepath.Join(realDir, "b.go")
	write(t, fileA, "a")
	write(t, fileB, "b")
	dangling := filepath.Join(realDir, "dangling.go")
	if err := os.Symlink(filepath.Join(realDir, "missing-target.go"), dangling); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 5, 19, 10, 0, 0, time.UTC)

	var resolver symlinkResolver
	files := []fileView{
		// Same regular file through symlinked parent dir and real dir: counts once.
		{Path: filepath.Join(dirLink, "a.go"), At: at.Add(time.Minute)},
		{Path: fileA, At: at.Add(2 * time.Minute)},
		// Second file in symlinked parent dir reuses cached dir resolution.
		{Path: filepath.Join(dirLink, "b.go"), At: at.Add(time.Minute)},
		// Deleted file inside symlinked dir: Lstat fails, keeps cleaned path without resolving parent dir.
		{Path: filepath.Join(dirLink, "gone.go"), At: at.Add(time.Minute)},
		// Dangling symlink: falls back to EvalSymlinks (errors), keeps cleaned path.
		{Path: dangling, At: at.Add(time.Minute)},
		// Directory symlink and special basenames.
		{Path: dirLink, At: at.Add(time.Minute)},
		{Path: realDir, At: at.Add(time.Minute)},
		{Path: ".", At: at.Add(time.Minute)},
		{Path: "..", At: at.Add(time.Minute)},
		{Path: string(filepath.Separator), At: at.Add(time.Minute)},
	}
	// Distinct resolved targets:
	// 1. realDir/a.go (dirLink/a.go == realDir/a.go)
	// 2. realDir/b.go
	// 3. dirLink/gone.go (deleted, not parent-resolved)
	// 4. dangling
	// 5. realDir (dirLink == realDir)
	// 6. "."
	// 7. ".."
	// 8. "/"
	if got := changedSinceWith(at, files, &resolver); got != 8 {
		t.Fatalf("changedSinceWith = %d, want 8", got)
	}
	if resolved := resolver.resolve(filepath.Join(dirLink, "gone.go")); resolved != filepath.Join(dirLink, "gone.go") {
		t.Fatalf("deleted file in symlinked dir resolved parent: got %q", resolved)
	}
	if _, ok := resolver.dirs[dirLink]; !ok {
		t.Fatalf("expected dirLink cached in resolver.dirs, got %+v", resolver.dirs)
	}
	// Reusing the same resolver across a second card returns consistent counts.
	if got := changedSinceWith(at.Add(90*time.Second), files, &resolver); got != 1 {
		t.Fatalf("second card changedSinceWith = %d, want 1", got)
	}
}

func TestAgentProcessLazyPopulationAndRace(t *testing.T) {
	now := time.Date(2026, 11, 5, 20, 0, 0, 0, time.UTC)
	runID := store.NewID()
	snap := model.Snapshot{
		Revision: "rev-lazy-1",
		Agents: []model.Agent{
			{
				ID:     "lead",
				Status: model.Complete,
				Entries: []model.Entry{
					{Time: now, Role: "user", Text: "run check"},
					{Time: now.Add(2 * time.Second), Role: "assistant", Text: "all good"},
				},
				Steps: []model.Entry{
					{Time: now.Add(time.Second), Role: "tool", Text: "Bash go test"},
				},
			},
		},
	}
	// Fixture starts with empty viewRev so the first call triggers a cache miss.
	e := agentListSummaryFixture(t, teamView{Run: runID, WS: "lazy-ws"}, snap)
	entry := e.s.agents.runs[runID]
	entry.mu.Lock()
	entry.viewRev = ""
	entry.viewAt = time.Time{}
	entry.mu.Unlock()

	// 1. Summary path (team) builds without Process and marks it deferred.
	vSummary, err := e.s.agents.team(runID, "")
	if err != nil {
		t.Fatal(err)
	}
	if vSummary.Process != nil {
		t.Fatalf("team() eagerly built Process: %+v", vSummary.Process)
	}
	entry.mu.Lock()
	deferred := entry.viewProcessDeferred
	entry.mu.Unlock()
	if !deferred {
		t.Fatal("expected viewProcessDeferred=true after team() cache miss")
	}

	// 2. Second team() cache hit still leaves Process deferred.
	vSummary2, err := e.s.agents.team(runID, "")
	if err != nil {
		t.Fatal(err)
	}
	if vSummary2.Process != nil {
		t.Fatalf("cached team() populated Process: %+v", vSummary2.Process)
	}

	// 3. Concurrent team(), teamWithProcess(), and teamDetail() under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			if _, err := e.s.agents.team(runID, ""); err != nil {
				t.Errorf("team: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			v, err := e.s.agents.teamWithProcess(runID, "")
			if err != nil {
				t.Errorf("teamWithProcess: %v", err)
				return
			}
			if len(v.Process) != 3 {
				t.Errorf("teamWithProcess len(Process) = %d, want 3", len(v.Process))
			}
		}()
		go func() {
			defer wg.Done()
			v, err := e.s.agents.teamDetail(runID, "")
			if err != nil {
				t.Errorf("teamDetail: %v", err)
				return
			}
			if len(v.Process) != 3 {
				t.Errorf("teamDetail len(Process) = %d, want 3", len(v.Process))
			}
		}()
	}
	wg.Wait()

	entry.mu.Lock()
	stillDeferred := entry.viewProcessDeferred
	entry.mu.Unlock()
	if stillDeferred {
		t.Fatal("expected viewProcessDeferred=false after lazy population")
	}

	// 4. Directly-injected fixture view (viewProcessDeferred == false) preserves its Process.
	injected := []processItem{{Type: "message", Role: "assistant", Text: "injected-only"}}
	entry.mu.Lock()
	entry.view.Process = injected
	entry.viewProcessDeferred = false
	entry.mu.Unlock()
	vInjected, err := e.s.agents.teamWithProcess(runID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(vInjected.Process) != 1 || vInjected.Process[0].Text != "injected-only" {
		t.Fatalf("injected Process overwritten: %+v", vInjected.Process)
	}
}

func TestAgentProcessStepBlockSlicingAndBuildTeamByID(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 5, 21, 0, 0, 0, time.UTC)

	// Empty agent produces non-nil empty process slice.
	if empty := process(model.Agent{}, ""); empty == nil || len(empty) != 0 {
		t.Fatalf("empty process = %#v, want non-nil empty slice", empty)
	}

	a := model.Agent{
		ID: "lead",
		Entries: []model.Entry{
			{Time: now.Add(2 * time.Second), Role: "user", Text: "m1"},
			{Time: now.Add(5 * time.Second), Role: "assistant", Text: "m2"},
		},
		Steps: []model.Entry{
			{Time: now.Add(1 * time.Second), Role: "tool", Text: "s1"},
			{Time: now.Add(3 * time.Second), Role: "tool", Text: "s2"},
			{Time: now.Add(4 * time.Second), Role: "tool", Text: "s3"},
			{Time: now.Add(6 * time.Second), Role: "tool", Text: "s4"},
		},
	}
	items := process(a, "")
	if len(items) != 5 {
		t.Fatalf("len(items) = %d, want 5: %+v", len(items), items)
	}
	if items[0].Type != "steps" || len(items[0].Steps) != 1 || cap(items[0].Steps) != 1 {
		t.Fatalf("first steps block = %+v (cap=%d)", items[0], cap(items[0].Steps))
	}
	if items[2].Type != "steps" || len(items[2].Steps) != 2 || cap(items[2].Steps) != 2 {
		t.Fatalf("second steps block = %+v (cap=%d)", items[2], cap(items[2].Steps))
	}
	if items[4].Type != "steps" || len(items[4].Steps) != 1 || cap(items[4].Steps) != 1 {
		t.Fatalf("trailing steps block = %+v (cap=%d)", items[4], cap(items[4].Steps))
	}
	// Appending to block 0 must not overwrite block 2's backing array.
	_ = append(items[0].Steps, model.Entry{Text: "mutated"})
	if items[2].Steps[0].Text != "s2" {
		t.Fatalf("3-index slice failed to isolate backing array: got %q", items[2].Steps[0].Text)
	}

	// buildTeamView hoists byID for task owner lookup and keeps v.Tasks non-nil.
	m := model.Manifest{ID: "run-byid", WorkspaceID: "ws1", Profile: model.Profile{Name: "Claude", Engine: "claude"}}
	snap := model.Snapshot{
		Agents: []model.Agent{
			{ID: "lead", Status: model.Active, Entries: a.Entries, Steps: a.Steps},
			{ID: "worker-1", ParentID: "lead", Status: model.Active},
		},
		Tasks: []model.Task{
			{ID: "t1", Title: "owned by worker", Owner: "worker-1", Status: model.Active},
			{ID: "t2", Title: "owned by lead", Owner: "lead", Status: model.Complete},
			{ID: "t3", Title: "owned by unknown", Owner: "ghost", Status: model.Active},
		},
	}
	vNoProc := buildTeamView(m, "term1", snap, now, "", nil, false)
	if vNoProc.Process != nil {
		t.Fatalf("buildTeamView(includeProcess=false) populated Process: %+v", vNoProc.Process)
	}
	if len(vNoProc.Tasks) != 3 || vNoProc.Tasks[0].Member != "worker-1" || vNoProc.Tasks[1].Member != "" || vNoProc.Tasks[2].Member != "" || vNoProc.Done != 1 {
		t.Fatalf("task owner lookup via hoisted byID: %+v done=%d", vNoProc.Tasks, vNoProc.Done)
	}
	vEmptyTasks := buildTeamView(m, "term1", model.Snapshot{}, now, "", nil, true)
	if vEmptyTasks.Tasks == nil {
		t.Fatal("expected non-nil empty Tasks slice")
	}
}
