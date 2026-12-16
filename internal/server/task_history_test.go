package server

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

func TestWorkspaceTaskHistory(t *testing.T) {
	if isolate(t) {
		return
	}
	e := taskMetadataEnv(t)
	root := sessionRoot(t, e, "history")
	ws := e.workspace(root)
	outside := sessionRoot(t, e, "elsewhere")
	now := time.Now().UTC().Add(-48 * time.Hour)
	save := func(id, family, dir, summary string, n int) {
		at := now.Add(time.Duration(n) * time.Minute)
		protocolTaskFixture(t, providers.TaskMeta{ID: id, TaskID: family, Name: "构建 " + id, Team: "nightly", Run: "parent", CLI: "Codex", Model: "test-model", ProtocolVersion: providers.TaskProtocolVersion, Workdir: dir, Created: at, Finished: &at, Status: providers.TaskDone, Report: &providers.TaskReport{Status: "done", Summary: summary, Verified: []providers.VerifiedStep{{Cmd: "make", OK: true}}}, Coordination: &providers.TaskCoordination{NativeComplete: true}}, "")
	}
	save("old", "group", root, strings.Repeat("复", 200)+"独有的旧结果", 0)
	save("new", "group", root, "换用新包", 1)
	save("other", "group", outside, "跨工作区", 2)
	for i := 0; i < 51; i++ {
		save(fmt.Sprintf("row-%02d", i), "", root, "正常", 3)
	}
	// A damaged family review must not hide an execution from history
	// or count as unreadable task metadata.
	write(t, filepath.Join(mustTasksDir(t), "row-00", "review.json"), "{")
	bad := filepath.Join(mustTasksDir(t), "bad", "meta.json")
	defer os.Remove(bad)
	write(t, bad, `{"id":"other"}`)
	path := "/api/tasks?ws=" + ws + "&history=1"
	get := func(extra string) taskHistoryPage {
		t.Helper()
		var page taskHistoryPage
		e.api(http.MethodGet, path+extra, nil, &page)
		return page
	}
	page := get("")
	if len(page.Rows) != 50 || page.Total != 52 || page.Next != "row-01" || page.Unreadable != 1 {
		t.Fatalf("first len=%d total=%d next=%q unreadable=%d", len(page.Rows), page.Total, page.Next, page.Unreadable)
	}
	before := page.Next
	page = get("&before=" + before)
	if len(page.Rows) != 2 || page.Next != "" || page.Rows[0].ID != "row-00" || page.Rows[1].ID != "new" || page.Rows[1].Rounds != 2 {
		t.Fatalf("last page: %+v", page)
	}
	page = get("&q=" + url.QueryEscape("独有"))
	if page.Total != 1 || page.Rows[0].ID != "old" || page.Rows[0].Round != 1 || !strings.Contains(page.Rows[0].Summary, "独有") {
		t.Fatalf("old hit: %+v", page)
	}
	page = get("&family=group")
	if page.Total != 2 || page.Rows[0].ID != "new" || page.Rows[1].ID != "old" {
		t.Fatalf("rounds: %+v", page)
	}
	for query, total := range map[string]int{"&state=done&run=parent": 52, "&state=attention": 0, "&run=other": 0, "&q=TEST-MODEL": 53, "&q=other": 0} {
		if got := get(query); got.Total != total || got.Rows == nil {
			t.Errorf("%s got %d, want %d", query, got.Total, total)
		}
	}
	for _, query := range []string{"&before=other", "&state=invalid"} {
		if rec := e.do(http.MethodGet, path+query, nil, bearer); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", query, rec.Code)
		}
	}

	if page := get("&q=nightly"); page.Total != 53 || page.Rows[0].Team != "nightly" {
		t.Fatalf("team search: %d rows", page.Total)
	}
	save("successor", before, root, "本族的新一轮", 4)
	page = get("&before=" + before)
	if page.Total != 52 || page.Next != "" || len(page.Rows) != 2 || page.Rows[0].ID != "row-00" || page.Rows[1].ID != "new" {
		t.Fatalf("page after a new round supersedes the cursor: %+v", page)
	}

	protocolTaskFixture(t, providers.TaskMeta{
		ID: "bad-question", TaskID: "group", Workdir: root, Created: now.Add(5 * time.Minute),
		Status: providers.TaskDone, ProtocolVersion: providers.TaskProtocolVersion,
		Coordination: &providers.TaskCoordination{Messages: []providers.TaskMessage{{TaskFrame: providers.TaskFrame{Kind: "question"}}}},
	}, "")
	page = get("&family=group")
	if page.Total != 2 || page.Unreadable != 2 || len(page.Rows) != 2 || page.Rows[0].ID != "new" || page.Rows[0].Rounds != 2 {
		t.Fatalf("family with a damaged question: %+v", page)
	}
	protocolTaskFixture(t, providers.TaskMeta{ID: "dependent", Workdir: root, ProtocolVersion: providers.TaskProtocolVersion,
		Status: providers.TaskQueued, Created: now, BlockedReason: "failed prerequisite"}, "")
	if page := get("&state=attention"); page.Total != 1 || page.Rows[0].ID != "dependent" || page.Rows[0].Summary != "failed prerequisite" {
		t.Fatalf("blocked dependency missing from attention: %+v", page)
	}
}

func TestTaskListAndHistoryAutoRounds(t *testing.T) {
	if isolate(t) {
		return
	}
	e := taskMetadataEnv(t)
	root := sessionRoot(t, e, "auto")
	path := "/api/tasks?ws=" + e.workspace(root)
	at := time.Now().UTC()
	// The runner exited after publishing its successor but before updating
	// the legacy first round. A timestamp tie is broken by execution ID.
	first := providers.TaskMeta{ID: "first", Workdir: root, NativeHome: root, SessionID: "session", Autonomy: providers.AutonomyReadonly,
		ProtocolVersion: 1, Created: at, Status: providers.TaskDone, Finished: &at, AutoContinue: 1, AutoPending: true}
	next := providers.TaskMeta{ID: "next", TaskID: first.ID, Prev: first.ID, Resume: true, AutoReason: "unreported",
		Workdir: root, NativeHome: root, SessionID: first.SessionID, Model: "selected", Autonomy: first.Autonomy,
		ProtocolVersion: 1, Created: at, Status: providers.TaskQueued}
	protocolTaskFixture(t, first, "")
	protocolTaskFixture(t, next, "")
	var list struct {
		Tasks []struct {
			ID, TaskID  string
			Model       *string
			AutoPending bool
		}
	}
	e.api(http.MethodGet, path, nil, &list)
	if len(list.Tasks) != 2 || list.Tasks[0].ID != next.ID || list.Tasks[0].TaskID != first.ID ||
		list.Tasks[0].Model == nil || *list.Tasks[0].Model != next.Model || list.Tasks[1].TaskID != first.ID ||
		list.Tasks[1].Model != nil || !list.Tasks[1].AutoPending {
		t.Errorf("queued successor and legacy family: %+v", list.Tasks)
	}
	history := func(query string) taskHistoryPage {
		var page taskHistoryPage
		e.api(http.MethodGet, path+"&history=1"+query, nil, &page)
		return page
	}
	if p := history("&family=first"); len(p.Rows) != 2 || p.Rows[0].ID != next.ID || p.Rows[0].Round != 2 || !p.Rows[1].AutoPending {
		t.Fatalf("queued rounds: %+v", p)
	}
	paired := map[string]providers.TaskMeta{next.ID: next}
	next.Status, next.Finished = providers.TaskDone, &at
	next.Coordination = &providers.TaskCoordination{NativeComplete: true}
	next.Report = &providers.TaskReport{Status: "done", Verified: []providers.VerifiedStep{{Cmd: "fixture", OK: true}}}
	protocolTaskFixture(t, next, "")
	snap := model.Snapshot{Agents: []model.Agent{{ID: providers.TaskMemberID(first.ID)}}}
	for _, index := range []string{"", next.ID} {
		first.AutoNext = index
		paired[first.ID] = first
		if c := taskCardsWithMetadata(snap, paired)[first.ID]; c == nil || !c.AutoPending || c.Latest != next.ID {
			t.Errorf("queued snapshot mixed with later successor: %+v", c)
		}
	}
	if p := history("&family=first&state=active"); p.Total != 0 {
		t.Errorf("completed successor still active: %+v", p)
	}
	if p := history("&state=done"); len(p.Rows) != 1 || p.Rows[0].ID != next.ID || p.Rows[0].Rounds != 2 {
		t.Errorf("completed family: %+v", p)
	}
	rows, err := providers.TaskBoard(providers.BoardFilter{IDs: []string{first.ID}}, false)
	if err != nil || len(rows) != 1 || rows[0].Latest != next.ID || rows[0].Rounds != 2 || rows[0].Outcome != providers.OutcomeReportedDone {
		t.Errorf("review board disagrees with history: %+v, %v", rows, err)
	}
}
