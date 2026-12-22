package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/workspace"
)

// These metadata requests use the authenticated handler directly. They need
// a private task store, but no PTY daemon, CLI or HTTP listener.
func taskMetadataEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	s, err := New(testToken, workspace.OpenAt(filepath.Join(dir, "workspaces.json")), nil, nil, "/bin/false")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return &env{t: t, home: dir, s: s, host: "127.0.0.1"}
}

// UT-03/UT-07: the team's cards know their family round, and the board
// endpoint reads one row per family of a run.
func TestTaskCardRoundsAndBoard(t *testing.T) {
	if isolate(t) {
		return
	}
	e := taskMetadataEnv(t)
	at := time.Now().Add(-time.Hour)
	for i, id := range []string{"r1", "r2", "r3"} {
		m := providers.TaskMeta{ID: id, TaskID: "r1", Name: "fix", ProtocolVersion: 1, Run: "lead", Engine: "claude", CLI: "claude", Status: providers.TaskDone, Outcome: providers.OutcomeReportedDone, Created: at.Add(time.Duration(i) * time.Minute),
			Report: &providers.TaskReport{Status: "done", Summary: "round " + id}, Workdir: "/w"}
		if id == "r2" {
			m.ReportFile = "notes/report.md" // UT-08: r3 names none, the board keeps r2's
		}
		protocolTaskFixture(t, m, "")
	}
	protocolTaskFixture(t, providers.TaskMeta{ID: "solo", Name: "solo", ProtocolVersion: 1, Run: "lead", Engine: "claude", CLI: "claude", Status: providers.TaskRunning, Created: at.Add(5 * time.Minute),
		Worktree: &providers.TaskWorktree{Repo: "/r", Branch: "b", Base: "main", BaseCommit: "abc", Path: "/nonexistent-worktree", Adopted: true}}, "")
	protocolTaskFixture(t, providers.TaskMeta{ID: "other", ProtocolVersion: 1, Run: "other-lead", Engine: "claude", CLI: "claude", Status: providers.TaskDone, Created: at}, "")

	cards := taskCards(model.Snapshot{Agents: []model.Agent{{ID: "task:r3"}, {ID: "task:r1"}, {ID: "task:r2"}, {ID: "task:solo"}}})
	for id, want := range map[string]int{"r1": 1, "r2": 2, "r3": 3} {
		if c := cards[id]; c.Round != want || c.Rounds != 3 || c.Latest != "r3" {
			t.Fatalf("%s: round %d/%d latest %s", id, c.Round, c.Rounds, c.Latest)
		}
	}
	if cards["r2"].ReportFile != "/w/notes/report.md" || cards["r3"].ReportFile != "" {
		t.Fatalf("report files: %q %q", cards["r2"].ReportFile, cards["r3"].ReportFile)
	}
	if c := cards["solo"]; c.Round != 1 || c.Rounds != 1 || c.Latest != "solo" || !c.Worktree.Adopted || c.Worktree.BaseCommit != "" {
		t.Fatalf("solo: %+v %+v", c, c.Worktree)
	}

	notes := filepath.Join(e.home, "review notes.md")
	write(t, notes, "第一行\r\n第二行\n")
	if _, err := providers.SetTaskReview("r2", providers.ReviewChange{State: providers.ReviewChanges, Notes: notes}); err != nil {
		t.Fatal(err)
	}
	if _, err := providers.SetTaskReview("r3", providers.ReviewChange{State: providers.ReviewPending}); err != nil {
		t.Fatal(err)
	}
	// The board projects the review of the family, without reading the copy
	// or publishing the private timestamp used for delivery recovery.
	copyPath, err := providers.TaskFile("r1", "review-notes.md")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(copyPath); err != nil {
		t.Fatal(err)
	}
	var board struct {
		Rows       []providers.BoardRow `json:"rows"`
		Unreadable []string             `json:"unreadable"`
	}
	response := e.do(http.MethodGet, "/api/tasks/board?run=lead", nil, bearer)
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &board) != nil ||
		strings.Contains(response.Body.String(), `"notes_at"`) || strings.Contains(response.Body.String(), `"recorded_at"`) {
		t.Fatalf("review board response: %d %s", response.Code, response.Body)
	}
	if len(board.Rows) != 2 || board.Unreadable == nil {
		t.Fatalf("board: %+v", board)
	}
	fix, solo := board.Rows[0], board.Rows[1]
	if r := fix.Review; r == nil || r.State != providers.ReviewPending || r.Notes == nil || r.Notes.Source != notes || r.Notes.Attached != "" || fix.ReviewError != "" || solo.Review != nil {
		t.Fatalf("family review: %+v, %q", r, fix.ReviewError)
	}
	if fix.Family != "r1" || fix.Rounds != 3 || fix.Latest != "r3" || fix.Summary != "round r3" || fix.Worktree != nil || fix.ReportFile != "/w/notes/report.md" {
		t.Fatalf("fix row: %+v", fix)
	}
	if solo.Family != "solo" || solo.Worktree == nil || solo.StatsError == "" || solo.State != providers.TaskRunning {
		t.Fatalf("solo row: %+v", solo)
	}
	// The page's read never reconciles: the dead "running" task stays running.
	if m, _ := providers.ReadTask("solo"); m.Status != providers.TaskRunning {
		t.Fatalf("board changed a task: %+v", m)
	}
	if w := e.do(http.MethodGet, "/api/tasks/board", nil, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("missing run: %d", w.Code)
	}
	if w := e.do(http.MethodGet, "/api/tasks/board?run=lead", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("without a token: %d", w.Code)
	}

	// FT30-02: the preflight endpoint checks only ended worktree families
	// (here none: r1 has no worktree, solo is still running).
	var pf providers.Preflight
	e.api(http.MethodGet, "/api/tasks/preflight?run=lead&into=main", nil, &pf)
	if !pf.Supported || len(pf.Rows) != 0 || pf.Pairs == nil {
		t.Fatalf("preflight: %+v", pf)
	}
	// UT-10: the merge endpoint refuses before touching anything.
	for body, want := range map[string]int{`{"id":"r1"}`: http.StatusBadRequest, `{"id":"r1","into":"/nonexistent"}`: http.StatusBadRequest, `{"id":"nosuch","into":"/x"}`: http.StatusNotFound} {
		if w := e.do(http.MethodPost, "/api/tasks/merge", json.RawMessage(body), bearer); w.Code != want {
			t.Fatalf("merge %s: %d %s", body, w.Code, w.Body)
		}
	}
	// UT-11: handoff needs a CLI and an existing task; the latest round of
	// a running family is refused.
	if w := e.do(http.MethodPost, "/api/tasks/r1/handoff", json.RawMessage(`{}`), bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("handoff without cli: %d", w.Code)
	}
	if w := e.do(http.MethodPost, "/api/tasks/nosuch/handoff", json.RawMessage(`{"cli":"claude"}`), bearer); w.Code != http.StatusNotFound {
		t.Fatalf("handoff of a missing task: %d %s", w.Code, w.Body)
	}
	for _, target := range []string{"/api/tasks/preflight", "/api/tasks/preflight?run=lead&into=-x"} {
		if w := e.do(http.MethodGet, target, nil, bearer); w.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d", target, w.Code)
		}
	}
}

// FT115-02: GET check-fix proposes the fixed text only for a failed check;
// POST send needs text, refuses a running task (409) and names a missing
// one (404). Sending itself is covered by e2e-team-board.
func TestTaskCheckFixAndSendEndpoints(t *testing.T) {
	if isolate(t) {
		return
	}
	e := taskMetadataEnv(t)
	code := 1
	fixture := func(id, status string, check *providers.TaskCheck) {
		protocolTaskFixture(t, providers.TaskMeta{ID: id, ProtocolVersion: providers.TaskProtocolVersion, Engine: "claude", CLI: "claude", Autonomy: providers.AutonomyFull,
			Workdir: e.home, Status: status, Outcome: providers.OutcomeReportedDone, Created: time.Now().UTC(), Check: check}, "")
	}
	fixture("bad", providers.TaskDone, &providers.TaskCheck{Command: "go test ./x", State: providers.CheckStateFailed, ExitCode: &code})
	fixture("good", providers.TaskDone, &providers.TaskCheck{Command: "true", State: providers.CheckStatePassed})
	fixture("busy", providers.TaskRunning, nil)
	var got struct{ Text string }
	e.api(http.MethodGet, "/api/tasks/bad/check-fix", nil, &got)
	if !strings.HasPrefix(got.Text, "Argo 在你的目录里跑了 `go test ./x`，退出码 1") {
		t.Fatalf("check-fix: %q", got.Text)
	}
	for _, c := range []struct {
		method, target, body string
		code                 int
	}{
		{http.MethodGet, "/api/tasks/good/check-fix", "", http.StatusBadRequest},
		{http.MethodGet, "/api/tasks/nosuch/check-fix", "", http.StatusNotFound},
		{http.MethodPost, "/api/tasks/bad/send", `{"text":"  "}`, http.StatusBadRequest},
		{http.MethodPost, "/api/tasks/busy/send", `{"text":"修"}`, http.StatusConflict},
		{http.MethodPost, "/api/tasks/nosuch/send", `{"text":"修"}`, http.StatusNotFound},
	} {
		var body any
		if c.body != "" {
			body = json.RawMessage(c.body)
		}
		if w := e.do(c.method, c.target, body, bearer); w.Code != c.code {
			t.Fatalf("%s %s: %d %s, want %d", c.method, c.target, w.Code, w.Body, c.code)
		}
	}
}
