package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/state"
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
