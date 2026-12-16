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
}
