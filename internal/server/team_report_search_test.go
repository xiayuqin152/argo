package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/workspace"
)

func reportSearchEnv(t *testing.T) (*Server, workspace.Workspace, providers.TaskMeta) {
	t.Helper()
	s, ws, task := conditionalTasksEnv(t)
	task.Run = "report-lead"
	task.Name = "unrelated task name"
	task.Coordination = &providers.TaskCoordination{NativeComplete: true}
	task.Report = &providers.TaskReport{Status: "done", Summary: "fixture 六项失败已经闭合 NEEDLE", Verified: []providers.VerifiedStep{{Cmd: "fixture", OK: true}}}
	task.Status = providers.TaskDone
	task.Created = time.Now().Add(-7 * 24 * time.Hour)
	if err := store.Create(model.Manifest{Version: 1, ID: task.Run, WorkspaceID: ws.ID, CWD: task.Workdir, Created: task.Created}); err != nil {
		t.Fatal(err)
	}
	return s, ws, task
}

func reportSearchRead(t *testing.T, s *Server, run, ws, query, extra string) (reportSearchReply, *httptest.ResponseRecorder) {
	t.Helper()
	r := httptest.NewRequest("GET", "/api/agents/"+run+"/report-search?ws="+url.QueryEscape(ws)+"&q="+url.QueryEscape(query)+extra, nil)
	r.SetPathValue("run", run)
	w := httptest.NewRecorder()
	s.searchTeamReports(w, r)
	var out reportSearchReply
	if w.Code == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	}
	return out, w
}

func TestTeamReportSearchHistoryFieldsAndScope(t *testing.T) {
	if isolate(t) {
		return
	}
	s, ws, task := reportSearchEnv(t)
	task.ID, task.TaskID, task.ReportFile = "a1", "a1", "research/中文NEEDLE/report.md"
	task.Report.Changed = []string{"src/needle.go"}
	task.Coordination.Messages = []providers.TaskMessage{{TaskFrame: providers.TaskFrame{Kind: "result", Artifacts: []providers.TaskArtifact{{Label: "Needle 证据", Path: "out/needle.patch"}}}}}
	protocolTaskFixture(t, task, "transcript-body-only must never match")
	newer := task
	newer.ID, newer.Prev, newer.ReportFile = "a2", "a1", ""
	newer.Created = task.Created.Add(time.Hour)
	newer.Report, newer.Coordination = nil, nil // latest is unreported, not a1's result
	protocolTaskFixture(t, newer, "")
	other := task
	other.ID, other.TaskID, other.Run = "foreign-run", "foreign-run", "other-run"
	protocolTaskFixture(t, other, "")
	other.ID, other.TaskID, other.Run, other.Workdir = "foreign-ws", "foreign-ws", task.Run, t.TempDir()
	protocolTaskFixture(t, other, "")

	out, w := reportSearchRead(t, s, task.Run, ws.ID, "needle", "")
	if w.Code != 200 || len(out.Rows) != 0 || out.Coverage.Executions != 2 || out.Coverage.Searched != 1 || out.Coverage.MissingReports != 1 {
		t.Fatalf("latest-only: %d %+v", w.Code, out)
	}
	out, _ = reportSearchRead(t, s, task.Run, ws.ID, "needle", "&history=1")
	if len(out.Rows) != 1 || out.Rows[0].ID != "a1" || out.Rows[0].Round != 1 || out.Rows[0].Latest != "a2" || len(out.Rows[0].Matches) != 4 || out.Rows[0].MoreMatches != 1 {
		t.Fatalf("history fields: %+v", out)
	}
	for _, m := range out.Rows[0].Matches {
		if m.Field != "summary" && !filepath.IsAbs(m.Path) {
			t.Fatalf("path not resolved in execution workdir: %+v", m)
		}
	}
	for _, query := range []string{"六项失败", "中文needle", "NEEDLE.PATCH"} {
		out, _ := reportSearchRead(t, s, task.Run, ws.ID, query, "&history=1")
		if len(out.Rows) != 1 || out.Rows[0].ID != "a1" {
			t.Fatalf("query %q: %+v", query, out)
		}
	}
	for _, query := range []string{"unrelated task name", "transcript-body-only"} {
		out, _ := reportSearchRead(t, s, task.Run, ws.ID, query, "&history=1")
		if len(out.Rows) != 0 {
			t.Fatalf("excluded source %q: %+v", query, out)
		}
	}
	_, wrongWS, err := s.WS.CreateProject("other", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, w := reportSearchRead(t, s, task.Run, wrongWS.ID, "needle", ""); w.Code != 404 {
		t.Fatalf("cross-workspace: %d %s", w.Code, w.Body)
	}
	for _, extra := range []string{"&offset=-1", "&offset=bad", "&offset=2049"} {
		if _, w := reportSearchRead(t, s, task.Run, ws.ID, "needle", extra); w.Code != 400 {
			t.Fatalf("bad page: %d", w.Code)
		}
	}
	for _, query := range []string{" ", strings.Repeat("中", 201)} {
		if _, w := reportSearchRead(t, s, task.Run, ws.ID, query, ""); w.Code != 400 {
			t.Fatalf("bad query: %d", w.Code)
		}
	}
}

func TestTeamReportSearchAdoptedCheckout(t *testing.T) {
	if isolate(t) {
		return
	}
	s, ws, task := reportSearchEnv(t)
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	git(t, repo, "commit", "--allow-empty", "-qm", "base")
	wt := filepath.Join(task.Workdir, "original")
	git(t, repo, "worktree", "add", "-qb", "feature", wt)
	task.WorkspaceID = ws.ID
	task.Workdir = git(t, wt, "rev-parse", "--show-toplevel")
	task.Worktree = &providers.TaskWorktree{Repo: repo, Path: task.Workdir, Branch: "feature", Adopted: true,
		GitDir: git(t, wt, "rev-parse", "--absolute-git-dir")}
	protocolTaskFixture(t, task, "")
	// A shared path must not override an explicit workspace ID.
	foreign := task
	foreign.ID, foreign.TaskID, foreign.WorkspaceID = "other", "other", "another-workspace"
	protocolTaskFixture(t, foreign, "")
	check := func(want int) {
		t.Helper()
		got, w := reportSearchRead(t, s, task.Run, ws.ID, "needle", "")
		if w.Code != 200 || len(got.Rows) != want || want == 1 && got.Rows[0].ID != task.ID {
			t.Fatalf("search: %d %s, want %d rows", w.Code, w.Body, want)
		}
	}
	check(1)
	other := wt + "-other"
	git(t, repo, "worktree", "move", wt, other)
	if err := os.Symlink(other, wt); err != nil {
		t.Fatal(err)
	}
	check(0)
	if err := os.Remove(wt); err != nil {
		t.Fatal(err)
	}
	git(t, other, "checkout", "-q", "--detach")
	git(t, repo, "worktree", "add", "-q", wt, "feature")
	check(0)
}

func TestTeamReportSearchIncompleteAndUnaccepted(t *testing.T) {
	if isolate(t) {
		return
	}
	s, ws, task := reportSearchEnv(t)
	task.ID, task.TaskID = "valid", "valid"
	protocolTaskFixture(t, task, "")
	bad := task
	bad.ID, bad.TaskID, bad.Report, bad.ReportFile = "rejected", "rejected", nil, "rejected-secret.md"
	bad.Coordination = &providers.TaskCoordination{NativeComplete: true, Error: "duplicate or invalid result",
		Messages: []providers.TaskMessage{{TaskFrame: providers.TaskFrame{Kind: "result", Report: task.Report,
			Artifacts: []providers.TaskArtifact{{Path: "rejected-secret.patch", Label: "rejected-secret"}}}}}}
	protocolTaskFixture(t, bad, "")
	out, _ := reportSearchRead(t, s, task.Run, ws.ID, "rejected-secret", "&history=1")
	if len(out.Rows) != 0 || out.Coverage.ProtocolErrors != 1 || out.Coverage.MissingReports != 1 {
		t.Fatalf("unaccepted fields searched: %+v", out)
	}
	path, _ := providers.TaskFile("broken-foreign-private-id", "meta.json")
	write(t, path, `{broken-private-content`)
	path, _ = providers.TaskFile("oversize", "meta.json")
	write(t, path, strings.Repeat(" ", reportSearchRecord+30))
	out, _ = reportSearchRead(t, s, task.Run, ws.ID, "needle", "")
	if len(out.Rows) != 0 || out.Coverage.Unreadable != 2 || out.Coverage.Searched != 0 {
		t.Fatalf("must not guess latest: %+v", out)
	}
	out, w := reportSearchRead(t, s, task.Run, ws.ID, "needle", "&history=1")
	if len(out.Rows) != 1 || out.Rows[0].ID != "valid" || out.Coverage.Unreadable != 2 || strings.Contains(w.Body.String(), "broken-private") || strings.Contains(w.Body.String(), "broken-foreign-private-id") {
		t.Fatalf("partial scoped results: %+v %s", out, w.Body)
	}
	if b, err := os.ReadFile(path); err != nil || len(b) != reportSearchRecord+30 {
		t.Fatalf("oversized record changed: %d %v", len(b), err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := scanTeamReports(ctx, ws, providers.ReportSearchTeam{Runs: map[string]bool{task.Run: true}}, "needle", true, newReportSearchBudget(ctx)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	ctx, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	_, c, err := scanTeamReports(ctx, ws, providers.ReportSearchTeam{Runs: map[string]bool{task.Run: true}}, "needle", true, newReportSearchBudget(ctx))
	if err != nil || !c.Truncated || c.Scanned != 0 {
		t.Fatalf("deadline: %+v %v", c, err)
	}
	for i := range 34 {
		path, _ := providers.TaskFile(fmt.Sprintf("large-%02d", i), "meta.json")
		// The limit counts input whitespace too, not just the decoded JSON.
		input := fmt.Sprintf(`{"id":"large-%02d","status":"done"}`, i)
		write(t, path, input+strings.Repeat(" ", reportSearchRecord-len(input)))
	}
	_, c, err = scanTeamReports(context.Background(), ws, providers.ReportSearchTeam{Runs: map[string]bool{task.Run: true}}, "needle", true, newReportSearchBudget(context.Background()))
	if err != nil || !c.Truncated || !strings.Contains(c.Reason, "32 MiB") || c.Scanned > 37 {
		t.Fatalf("total byte budget: %+v %v", c, err)
	}
}

func TestTeamReportSearch500RoundsPaginationAndNoWrites(t *testing.T) {
	if isolate(t) {
		return
	}
	s, ws, task := reportSearchEnv(t)
	paths := map[string]string{}
	for i := range 500 {
		round := task
		round.ID, round.TaskID = fmt.Sprintf("r%04d", i), fmt.Sprintf("family-%04d", i/2)
		round.Created = task.Created.Add(time.Duration(i) * time.Second)
		if i == 499 {
			round.Status = providers.TaskQueued // query must never reconcile/admit it
		} else if i == 498 {
			round.RunnerPID, round.RunnerStart = 999999999, "missing-runner-fixture"
			round.Check = &providers.TaskCheck{State: providers.CheckStateRunning, Command: "fixture", Log: filepath.Join(round.Workdir, "do-not-open-check.log")}
		}
		protocolTaskFixture(t, round, "do not read native transcript")
		path, _ := providers.TaskFile(round.ID, "meta.json")
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		paths[path] = string(b)
	}
	out, w := reportSearchRead(t, s, task.Run, ws.ID, "needle", "")
	if w.Code != 200 || out.Total != 250 || len(out.Rows) != 25 || out.Next == nil || out.Coverage.Truncated || out.Coverage.Executions != 500 || out.Coverage.Scanned > 501 {
		t.Fatalf("500 latest rounds: %d %+v", w.Code, out)
	}
	seen := map[string]bool{}
	for offset := 0; ; {
		out, w = reportSearchRead(t, s, task.Run, ws.ID, "needle", fmt.Sprintf("&history=1&offset=%d", offset))
		if w.Code != 200 || out.Total != 500 || len(out.Rows) > reportSearchPage || out.Coverage.Truncated {
			t.Fatalf("500 historical rounds: %d %+v", w.Code, out)
		}
		for _, row := range out.Rows {
			if seen[row.ID] {
				t.Fatalf("duplicate page row %s", row.ID)
			}
			seen[row.ID] = true
			if row.ID == "r0498" && row.Check != "checking" {
				t.Fatalf("search refreshed the saved check instead of reading metadata: %+v", row)
			}
		}
		if out.Next == nil {
			break
		}
		offset = *out.Next
	}
	if len(seen) != 500 {
		t.Fatalf("pagination lost rounds: %d", len(seen))
	}
	for path, before := range paths {
		b, err := os.ReadFile(path)
		if err != nil || string(b) != before {
			t.Fatalf("query wrote task state: %s %v", path, err)
		}
	}
	// Explicit bounds also hold when the host has far more than this team.
	dir, _ := providers.TasksDir()
	for i := range reportSearchRecords + 1 {
		if err := os.Mkdir(filepath.Join(dir, fmt.Sprintf("empty-%04d", i)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	out, _ = reportSearchRead(t, s, task.Run, ws.ID, "needle", "")
	if !out.Coverage.Truncated || out.Coverage.Scanned > reportSearchRecords || len(out.Rows) != 0 {
		t.Fatalf("unbounded directory or guessed latest: %+v", out)
	}
}

func TestTeamReportSearchUnicodeSnippets(t *testing.T) {
	meta := providers.TaskMeta{Report: &providers.TaskReport{Summary: "İ" + strings.Repeat("中", 80) + "结论NEEDLE" + strings.Repeat("尾", 200)}}
	matches, _ := matchTaskReport(meta, "needle")
	if len(matches) != 1 || !utf8.ValidString(matches[0].Snippet) || !strings.Contains(matches[0].Snippet, "NEEDLE") || utf8.RuneCountInString(matches[0].Snippet) > 162 {
		t.Fatalf("Unicode match window: %+v", matches)
	}
}

func TestTeamReportSearchMissingWorkdirDoesNotGuessPreviewRoot(t *testing.T) {
	meta := providers.TaskMeta{ReportFile: "notes/needle.md", Report: &providers.TaskReport{Changed: []string{"src/needle.go"}}}
	matches, _ := matchTaskReport(meta, "needle")
	if len(matches) != 2 {
		t.Fatalf("missing workdir should still allow literal path matches: %+v", matches)
	}
	for _, match := range matches {
		if match.Path != "" {
			t.Fatalf("missing workdir guessed a file's preview scope: %+v", match)
		}
	}
	meta.ReportFile = "/explicit/needle.md"
	matches, _ = matchTaskReport(meta, "needle")
	if matches[1].Path != meta.ReportFile {
		t.Fatalf("explicit absolute reference lost: %+v", matches)
	}
}

func referenceReportSnippet(text, query string) string {
	text = model.Clean(text)
	lower := strings.ToLower(text)
	at := strings.Index(lower, strings.ToLower(query))
	if at < 0 {
		return ""
	}
	chars := []rune(text)
	atRune := utf8.RuneCountInString(lower[:at])
	prefix, tail := chars[:atRune], chars[atRune:]
	start := max(0, len(prefix)-35)
	snippet := string(prefix[start:]) + string(tail[:min(len(tail), 125)])
	if start > 0 {
		snippet = "…" + snippet
	}
	if len(tail) > 125 {
		snippet += "…"
	}
	return snippet
}

func TestTeamReportSearchUnicodeCaseLengthShiftParity(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		text  string
		query string
	}{
		{"I-dot prefix 2B->1B", strings.Repeat("İ", 45) + "NEEDLE" + strings.Repeat("尾", 140), "needle"},
		{"A-stroke prefix 2B->3B", strings.Repeat("Ⱥ", 50) + "NEEDLE" + strings.Repeat("a", 130), "needle"},
		{"Kelvin prefix 3B->1B", strings.Repeat("K", 40) + "NEEDLE" + strings.Repeat("中", 130), "needle"},
		{"mixed shift exact boundary 35/125", strings.Repeat("İȺK", 11) + "ab" + "NEEDLE" + strings.Repeat("x", 119), "needle"},
		{"mixed shift boundary 36/126", strings.Repeat("İȺK", 12) + "NEEDLE" + strings.Repeat("x", 120), "needle"},
		{"short no ellipsis", "İȺK NEEDLE ok", "needle"},
		{"match inside Kelvin", strings.Repeat("Ⱥ", 38) + "KELVIN" + strings.Repeat("İ", 150), "kelvin"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			want := referenceReportSnippet(tc.text, tc.query)
			matches, more := matchTaskReport(providers.TaskMeta{
				Report: &providers.TaskReport{Summary: tc.text},
			}, tc.query)
			if more != 0 || len(matches) != 1 {
				t.Fatalf("matches = %+v, more = %d", matches, more)
			}
			if matches[0].Snippet != want {
				t.Fatalf("snippet mismatch:\n got: %q\nwant: %q", matches[0].Snippet, want)
			}
			if !utf8.ValidString(matches[0].Snippet) {
				t.Fatalf("invalid UTF-8 snippet: %q", matches[0].Snippet)
			}
		})
	}
}

func TestTeamReportSearchEqualTimestampLatestTieBreakAndCacheCancel(t *testing.T) {
	if isolate(t) {
		return
	}
	s, ws, task := reportSearchEnv(t)
	sameTime := task.Created

	// Equal timestamps in one family: larger ID ("tie-z") must win as latest.
	rA := task
	rA.ID, rA.TaskID = "tie-a", "fam-tie"
	rA.Created = sameTime
	rA.Report = &providers.TaskReport{Status: "done", Summary: "older-id OLDONLY"}
	protocolTaskFixture(t, rA, "")

	rZ := task
	rZ.ID, rZ.TaskID = "tie-z", "fam-tie"
	rZ.Created = sameTime
	rZ.Report = &providers.TaskReport{Status: "done", Summary: "newer-id NEWONLY"}
	protocolTaskFixture(t, rZ, "")

	out, w := reportSearchRead(t, s, task.Run, ws.ID, "OLDONLY", "")
	if w.Code != 200 || len(out.Rows) != 0 || out.Coverage.Executions != 2 || out.Coverage.Searched != 1 {
		t.Fatalf("discarded equal-ts round should not match in !history: %d %+v", w.Code, out)
	}
	out, w = reportSearchRead(t, s, task.Run, ws.ID, "NEWONLY", "")
	if w.Code != 200 || len(out.Rows) != 1 || out.Rows[0].ID != "tie-z" || out.Rows[0].Round != 2 || out.Rows[0].Rounds != 2 || out.Rows[0].Latest != "tie-z" {
		t.Fatalf("equal-ts winner mismatch: %d %+v", w.Code, out)
	}

	// Cached path must still honor canceled context before returning cached entry.
	cache := map[string]error{}
	ok, err := taskInWorkspaceContextCached(context.Background(), ws, rZ, cache)
	if !ok || err != nil || len(cache) == 0 {
		t.Fatalf("expected cached workspace hit: ok=%v err=%v cache=%v", ok, err, cache)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if ok, err := taskInWorkspaceContextCached(canceled, ws, rZ, cache); ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context should not use cached entry: ok=%v err=%v", ok, err)
	}
	// Never cache context.Canceled for a fresh path.
	freshTask := rZ
	freshTask.Workdir = filepath.Join(rZ.Workdir, "sub-fresh")
	if _, err := taskInWorkspaceContextCached(canceled, ws, freshTask, cache); !errors.Is(err, context.Canceled) {
		t.Fatalf("fresh canceled err = %v", err)
	}
	if _, cached := cache[freshTask.Workdir]; cached {
		t.Fatal("context.Canceled must not be stored in resolve cache")
	}
}
