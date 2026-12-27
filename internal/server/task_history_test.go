package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/workspace"
)

// Both views must apply the same scope before their respective row limits.
func checkTaskLists(t *testing.T, s *Server, query string, want ...string) {
	t.Helper()
	for _, suffix := range []string{"", "&history=1"} {
		w := conditionalTasksRead(t, s, query+suffix, "")
		var page struct {
			Tasks, Rows []taskRow
			Total, More int
			ScopeRun    string
		}
		if err := json.Unmarshal(w.Body.Bytes(), &page); w.Code != 200 || err != nil {
			t.Fatalf("query %s: %d %s", query+suffix, w.Code, w.Body)
		}
		rows := page.Tasks
		if suffix != "" {
			rows = page.Rows
			params, err := url.ParseQuery("ws=" + query)
			if err != nil || page.ScopeRun != params.Get("teamRun") {
				t.Fatalf("history team scope %q for %q, error: %v", page.ScopeRun, query, err)
			}
		}
		var ids []string
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		if rows == nil || !slices.Equal(ids, want) || page.More != 0 || suffix != "" && page.Total != len(want) {
			t.Errorf("query %s: got %d rows %v, total=%d more=%d, want %v", query+suffix, len(ids), ids[:min(5, len(ids))], page.Total, page.More, want)
		}
	}
}

func TestTaskListsIgnoreUnreadableWorktreeGroups(t *testing.T) {
	if isolate(t) {
		return
	}
	e := taskMetadataEnv(t)
	ws := e.workspace(sessionRoot(t, e, "project"))
	linked := sessionRoot(t, e, "linked")
	e.s.WS.SetLinked(func(p workspace.Project) []workspace.Root {
		return append(p.Roots, workspace.Root{Path: linked, Linked: p.Path})
	})
	putTaskMeta(t, providers.TaskMeta{ID: "linked", Workdir: linked, Status: providers.TaskQueued, Created: time.Now()})
	path := filepath.Join(e.home, "task-groups.json")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	checkTaskLists(t, e.s, ws, "linked")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	write(t, path, "{")
	checkTaskLists(t, e.s, ws, "linked")
	if data, err := os.ReadFile(path); err != nil || string(data) != "{" {
		t.Errorf("task query changed manual groups: %q %v", data, err)
	}
}

func TestTaskListRunScope(t *testing.T) {
	if isolate(t) {
		return
	}
	s, ws, task, lead := reviewScopedSearch(t)
	sibling, err := s.WS.Create("other", ws.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	resume := reviewResume(t, lead, "resume")
	foreign, fork, home, engine := resume, lead, resume, resume
	foreign.ID, foreign.WorkspaceID = "foreign", sibling.ID
	foreign.CWD = filepath.Join(t.TempDir(), "gone")
	fork.ID, fork.ForkSourceID = "fork", lead.RootSessionID
	home.ID, home.NativeHome = "home", t.TempDir()
	engine.ID, engine.Profile.Engine = "engine", "claude"
	for _, m := range []model.Manifest{foreign, fork, home, engine} {
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	for i, run := range []string{lead.ID, resume.ID, fork.ID, foreign.ID, home.ID, engine.ID, "legacy"} {
		row := task
		row.ID, row.Run, row.Team = run, run, "same-name"
		row.Created = time.Now().Add(-time.Hour + time.Duration(i)*time.Minute)
		if run == foreign.ID {
			// Sharing a project does not make this sibling the owner.
			row.Worktree = &providers.TaskWorktree{Repo: row.Workdir, Path: foreign.CWD, RemovedAt: &row.Created}
			row.Workdir = row.Worktree.Path
		}
		putTaskMeta(t, row)
	}
	checkTaskLists(t, s, ws.ID, "conditional", "legacy", "engine", "home", "fork", "resume", lead.ID)
	checkTaskLists(t, s, sibling.ID, "conditional", "legacy", "foreign")
	checkTaskLists(t, s, ws.ID+"&teamRun="+lead.ID, "resume", lead.ID)
	checkTaskLists(t, s, ws.ID+"&teamRun=resume", "resume", lead.ID)
	checkTaskLists(t, s, ws.ID+"&teamRun=foreign")
	checkTaskLists(t, s, ws.ID+"&teamRun=legacy", "legacy")
	// Legacy run only filters history and never includes other resumed runs.
	legacy := ws.ID + "&run=" + lead.ID
	if w := conditionalTasksRead(t, s, legacy, ""); w.Body.String() != conditionalTasksRead(t, s, ws.ID, "").Body.String() {
		t.Error("run changed the ordinary task list")
	}
	w := conditionalTasksRead(t, s, legacy+"&history=1", "")
	var exact taskHistoryPage
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &exact) != nil || exact.Total != 1 || len(exact.Rows) != 1 || exact.Rows[0].ID != lead.ID {
		t.Errorf("exact run history: %d %s", w.Code, w.Body)
	}
	dir, err := store.Dir(resume.ID)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "binding.json"), `{"session_id":"review-session"}`)
	query := ws.ID + "&teamRun=" + lead.ID
	checkTaskLists(t, s, query, "resume", lead.ID)
	// Replacing a warm record with a link to exactly the cached bytes
	// must not preserve its authority. A repair is visible immediately.
	for _, path := range []string{filepath.Join(dir, "binding.json"), filepath.Join(dir, "manifest.json"), filepath.Join(mustTasksDir(t), resume.ID, "meta.json")} {
		if err := os.Rename(path, path+".saved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path+".saved", path); err != nil {
			t.Fatal(err)
		}
		checkTaskLists(t, s, query, lead.ID)
		for _, suffix := range []string{"", "&history=1"} {
			w := conditionalTasksRead(t, s, query+suffix, "")
			if strings.Contains(w.Body.String(), `"scopeIncomplete":true`) != (filepath.Base(path) == "binding.json") {
				t.Errorf("wrong scope diagnostic for %s%s", filepath.Base(path), suffix)
			}
		}
		if err := os.Rename(path+".saved", path); err != nil {
			t.Fatal(err)
		}
		checkTaskLists(t, s, query, "resume", lead.ID)
	}
	for _, suffix := range []string{"", "&history=1"} {
		for _, bad := range []string{"&teamRun=bad+id", "&teamRun=", "&teamRun=legacy&teamRun=foreign", "&parentTaskId=%zz", "&parentTaskId=&parentTaskId=other"} {
			if w := conditionalTasksRead(t, s, ws.ID+bad+suffix, ""); w.Code != 400 {
				t.Errorf("invalid query %s%s: %d", bad, suffix, w.Code)
			}
		}
	}
}

func TestTaskListParentExecution(t *testing.T) {
	if isolate(t) {
		return
	}
	s, ws, task := conditionalTasksEnv(t)
	parent, other, lead, depth := "round-one", "round-two", "", 2
	task.ID, task.ParentTaskID, task.Level = "child", &parent, &depth
	task.Created = task.Created.Add(-time.Hour)
	putTaskMeta(t, task)
	task.ID, task.ParentTaskID = "direct", &lead
	putTaskMeta(t, task)
	checkTaskLists(t, s, ws.ID, "conditional", "direct", "child")
	checkTaskLists(t, s, ws.ID+"&parentTaskId=", "direct")
	for i := range maxTaskRows + 5 {
		task.ID, task.ParentTaskID = fmt.Sprintf("other-%03d", i), &other
		task.Created = time.Now()
		putTaskMeta(t, task)
	}
	query := ws.ID + "&parentTaskId=" + parent
	checkTaskLists(t, s, query, "child")
	w := conditionalTasksRead(t, s, query+"&history=1", "")
	var page struct{ Rows []taskRow }
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || len(page.Rows) != 1 ||
		page.Rows[0].ParentTaskID == nil || *page.Rows[0].ParentTaskID != parent ||
		page.Rows[0].Depth == nil || *page.Rows[0].Depth != depth {
		t.Error("history lost recorded parent execution or depth")
	}
}

func TestTaskHistoryCursorScopeAndDistantChanges(t *testing.T) {
	if isolate(t) {
		return
	}
	s, ws, task := conditionalTasksEnv(t)
	lead := ""
	task.ParentTaskID = &lead
	for i := range 160 {
		task.ID = fmt.Sprintf("row-%03d", i)
		putTaskMeta(t, task)
	}
	query := ws.ID + "&history=1&state=active"
	get := func(cursor string) taskHistoryPage {
		t.Helper()
		w := conditionalTasksRead(t, s, query+"&before="+url.QueryEscape(cursor), "")
		var p taskHistoryPage
		if err := json.Unmarshal(w.Body.Bytes(), &p); w.Code != 200 || err != nil {
			t.Fatalf("page: %d %s", w.Code, w.Body)
		}
		return p
	}
	first := get("")
	if len(first.Rows) != 50 || first.Next == "" {
		t.Fatalf("first page: %d, next=%q", len(first.Rows), first.Next)
	}
	other := &Server{WS: s.WS}
	if w := conditionalTasksRead(t, other, query+"&before="+url.QueryEscape(first.Next), ""); w.Code != 400 || !strings.Contains(w.Body.String(), "task_history_changed") {
		t.Errorf("another server accepted the same task IDs: HTTP %d", w.Code)
	}
	for _, extra := range []string{"&parentTaskId=", "&run=legacy", "&teamRun=legacy", "&q=row", "&family=row-000"} {
		w := conditionalTasksRead(t, s, query+extra+"&before="+url.QueryEscape(first.Next), "")
		if w.Code != 400 || !strings.Contains(w.Body.String(), "task_history_changed") {
			t.Errorf("cursor used with %s: HTTP %d", extra, w.Code)
		}
	}
	// Updates on page four must not force a restart from page one.
	task.Status = providers.TaskDone
	task.ID = "row-000"
	putTaskMeta(t, task)
	second := get(first.Next)
	if second.Total != 160 || len(second.Rows) != 50 || second.Rows[0].ID != "row-109" || second.Rows[49].ID != "row-060" {
		t.Fatalf("wrong continuation: %+v", second)
	}
	// A new round can also reorder two unread families without crossing
	// the boundary. Neither has appeared in the client's list yet.
	task.ID, task.TaskID, task.Status = "row-007-next", "row-000", providers.TaskQueued
	putTaskMeta(t, task)
	if page := get(first.Next); page.Total != 161 || !slices.EqualFunc(page.Rows, second.Rows, func(a, b taskHistoryRow) bool { return a.ID == b.ID }) {
		t.Fatal("unread-only reorder changed the next page")
	}
}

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
	if len(page.Rows) != 50 || page.Total != 52 || page.Rows[49].ID != "row-01" || page.Next == "" || page.Unreadable != 1 {
		t.Fatalf("first len=%d total=%d next=%q unreadable=%d", len(page.Rows), page.Total, page.Next, page.Unreadable)
	}
	last, before := page.Rows[49].ID, url.QueryEscape(page.Next)
	if old := get("&run=parent&before=" + url.QueryEscape(last)); old.Total != 52 || len(old.Rows) != 2 || old.Rows[0].ID != "row-00" {
		t.Errorf("legacy execution cursor: %+v", old)
	}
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
	save("successor", last, root, "本族的新一轮", 4)
	page = get("&before=" + before)
	if page.Total != 52 || page.Next != "" || len(page.Rows) != 2 || page.Rows[0].ID != "row-00" || page.Rows[1].ID != "new" {
		t.Fatalf("page after a new round supersedes the cursor: %+v", page)
	}
	// Promoting an unread family across the boundary keeps total unchanged.
	save("row-02-new", "row-00", root, "未读的新一轮", 3)
	w := e.do(http.MethodGet, path+"&before="+before, nil, bearer)
	if w.Code != 400 || !strings.Contains(w.Body.String(), `"code":"task_history_changed"`) {
		t.Errorf("unread family moved past cursor: HTTP %d", w.Code)
	}
	if p := get(""); p.Total != 52 || len(p.Rows) != 50 || p.Rows[49].ID != "row-02-new" || p.Rows[49].Round != 2 {
		t.Fatalf("refreshed history: %+v", p)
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
	// Finish the successor between collecting the records and projecting
	// the rows. This response must show the queued snapshot on both sides.
	location := taskLocation
	defer func() { taskLocation = location }()
	changed := false
	taskLocation = func(path string) (os.FileInfo, error) {
		taskLocation = location
		finished := next
		finished.Status, finished.Finished = providers.TaskDone, &at
		putTaskMeta(t, finished)
		changed = true
		return location(path)
	}
	var list struct {
		Tasks []struct {
			ID, TaskID  string
			State       string
			Model       *string
			AutoPending bool
		}
	}
	e.api(http.MethodGet, path, nil, &list)
	if !changed || len(list.Tasks) != 2 || list.Tasks[0].State != providers.TaskQueued || list.Tasks[0].ID != next.ID || list.Tasks[0].TaskID != first.ID ||
		list.Tasks[0].Model == nil || *list.Tasks[0].Model != next.Model || list.Tasks[1].TaskID != first.ID ||
		list.Tasks[1].Model != nil || !list.Tasks[1].AutoPending {
		t.Errorf("queued successor and legacy family: %+v", list.Tasks)
	}
	putTaskMeta(t, next)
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
