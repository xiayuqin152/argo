package server

// Regression probes preserved from the independent F1 review.
// Original probes and failing logs remain in research/team-report-search-fixes.
import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/workspace"
)

func reviewScopedSearch(t *testing.T) (*Server, workspace.Workspace, providers.TaskMeta, model.Manifest) {
	t.Helper()
	s, ws, task := reportSearchEnv(t)
	m, err := store.Manifest(task.Run)
	if err != nil {
		t.Fatal(err)
	}
	m.Profile = model.Profile{Engine: "codex", Command: "codex"}
	m.NativeHome = filepath.Join(t.TempDir(), "native-home")
	m.RootSessionID = "review-session"
	m.Transcript = filepath.Join(m.NativeHome, "sessions", "review.jsonl")
	if err := store.Write(m.ID, "manifest.json", m); err != nil {
		t.Fatal(err)
	}
	return s, ws, task, m
}

func reviewResume(t *testing.T, m model.Manifest, id string) model.Manifest {
	t.Helper()
	n := m
	n.ID, n.TeamID, n.Resume, n.Created = id, m.ID, true, m.Created.Add(time.Minute)
	if err := store.Create(n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestReviewF1ProductionResumeScope(t *testing.T) {
	if isolate(t) {
		return
	}
	s, ws, task, lead := reviewScopedSearch(t)
	r := reviewResume(t, lead, "resume-valid")
	task.ID, task.TaskID, task.Run = "allowed-resume-task", "allowed-resume-task", r.ID
	protocolTaskFixture(t, task, "excluded-native-body")
	for _, kind := range []string{"fork", "workspace", "home", "engine"} {
		m := lead
		m.ID, m.TeamID, m.Resume, m.Created = "foreign-"+kind, lead.ID, true, lead.Created.Add(2*time.Minute)
		switch kind {
		case "fork":
			m.Resume, m.TeamID = false, ""
		case "workspace":
			m.WorkspaceID = "other-workspace"
		case "home":
			m.NativeHome = filepath.Join(t.TempDir(), "other-home")
		case "engine":
			m.Profile.Engine = "claude"
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		x := task
		x.ID, x.TaskID, x.Run = m.ID+"-task", m.ID+"-task", m.ID
		protocolTaskFixture(t, x, "excluded-native-body")
	}
	out, w := reportSearchRead(t, s, lead.ID, ws.ID, "needle", "&history=1")
	if w.Code != 200 || out.Total != 1 || out.Rows[0].ID != task.ID || out.Coverage.Executions != 1 {
		t.Fatalf("trusted resume scope: status=%d response=%s", w.Code, w.Body)
	}
	t.Log("F1_PRODUCTION_SCOPE_OK: resume joined; fork/workspace/home/engine excluded")
}

func TestReviewF1ScopeDamageCoverage(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, damage := range []string{"missing-manifest", "corrupt-manifest", "corrupt-binding"} {
		t.Run(damage, func(t *testing.T) {
			s, ws, task, lead := reviewScopedSearch(t)
			resume := reviewResume(t, lead, "review-resume")
			task.ID, task.TaskID = "a1", "family-a"
			protocolTaskFixture(t, task, "")
			newer := task
			newer.ID, newer.Run, newer.Prev, newer.Created = "a2", resume.ID, "a1", task.Created.Add(time.Hour)
			newer.Report, newer.Coordination = nil, nil
			protocolTaskFixture(t, newer, "")
			before, w := reportSearchRead(t, s, lead.ID, ws.ID, "needle", "")
			if w.Code != 200 || before.Total != 0 || before.Coverage.Executions != 2 {
				t.Fatalf("healthy latest precondition: %d %+v", w.Code, before)
			}
			dir, err := store.Dir(resume.ID)
			if err != nil {
				t.Fatal(err)
			}
			switch damage {
			case "missing-manifest":
				err = os.Remove(filepath.Join(dir, "manifest.json"))
			case "corrupt-manifest":
				err = os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{broken"), 0600)
			case "corrupt-binding":
				err = os.WriteFile(filepath.Join(dir, "binding.json"), []byte("{broken"), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			after, w := reportSearchRead(t, s, lead.ID, ws.ID, "needle", "")
			if w.Code != 200 {
				t.Fatalf("unexpected status %d: %s", w.Code, w.Body)
			}
			if after.Total == 1 && after.Rows[0].ID == "a1" && after.Rows[0].Latest == "a1" &&
				!after.Coverage.Truncated && after.Coverage.Unreadable == 0 && len(after.Coverage.Errors) == 0 {
				t.Errorf("F1_SCOPE_COVERAGE_LOST: %s made old a1 latest with complete coverage: %s", damage, w.Body)
			}
		})
	}
}

func TestReviewF1AcceptedReferencesAfterProtocolError(t *testing.T) {
	if isolate(t) {
		return
	}
	s, ws, task := reportSearchEnv(t)
	task.ID, task.TaskID, task.ReportFile = "accepted", "accepted", "research/kept-report.md"
	// appendTaskMessage retains the first accepted Report/ReportFile/result
	// when a duplicate result later sets Coordination.Error and returns.
	task.Coordination = &providers.TaskCoordination{Error: "multiple result frames in one execution round", NativeComplete: true,
		Messages: []providers.TaskMessage{{TaskFrame: providers.TaskFrame{Version: 1, Kind: "result", Report: task.Report,
			ReportFile: task.ReportFile, Artifacts: []providers.TaskArtifact{{Path: "research/kept-artifact.patch", Label: "kept-artifact"}}}}}}
	protocolTaskFixture(t, task, "")
	accepted, err := providers.ReadTask(task.ID)
	if err != nil || accepted.Report == nil {
		t.Fatalf("accepted projection precondition: %+v %v", accepted, err)
	}
	card := taskCardsWithMetadata(model.Snapshot{Agents: []model.Agent{{ID: "task:" + task.ID}}}, map[string]providers.TaskMeta{task.ID: accepted})[task.ID]
	if card == nil || card.ReportFile == "" || len(card.Artifacts) != 1 {
		t.Fatalf("existing UI links precondition: %+v", card)
	}
	for _, query := range []string{"kept-report", "kept-artifact"} {
		out, w := reportSearchRead(t, s, task.Run, ws.ID, query, "&history=1")
		if w.Code != 200 {
			t.Fatalf("query status=%d: %s", w.Code, w.Body)
		}
		if out.Total != 1 {
			t.Errorf("F1_ACCEPTED_REFERENCE_DROPPED: query=%q accepted UI reference absent: %s", query, w.Body)
		}
	}
}

func TestReviewF1ScopeReadDeadlineAndCancel(t *testing.T) {
	if isolate(t) {
		return
	}
	s, ws, task, lead := reviewScopedSearch(t)
	task.ID, task.TaskID = "bounded-task", "bounded-task"
	protocolTaskFixture(t, task, "")
	// A nonregular record in another team proves that pre-scan reads are
	// outside the query deadline/cancellation. The FIFO is private and owned.
	foreign := lead
	foreign.ID, foreign.Created = "unrelated-run", lead.Created.Add(time.Minute)
	if err := store.Create(foreign); err != nil {
		t.Fatal(err)
	}
	dir, err := store.Dir(foreign.ID)
	if err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "binding.json")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Open(fifo, syscall.O_RDWR|syscall.O_NONBLOCK, 0600)
	if err != nil {
		t.Fatal(err)
	}
	keeper := os.NewFile(uintptr(fd), fifo)
	defer keeper.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := httptest.NewRequest("GET", fmt.Sprintf("/api/agents/%s/report-search?ws=%s&q=needle", lead.ID, ws.ID), nil).WithContext(ctx)
	r.SetPathValue("run", lead.ID)
	w, done := httptest.NewRecorder(), make(chan struct{})
	start := time.Now()
	go func() { defer close(done); s.searchTeamReports(w, r) }()
	// This is one bounded timer, not external sleep polling. Keep the writer
	// open beyond the product's declared 3s bound, then release and join.
	timer := time.NewTimer(3300 * time.Millisecond)
	select {
	case <-done:
		timer.Stop()
		return
	case <-timer.C:
	}
	cancel()
	cancelTimer := time.NewTimer(100 * time.Millisecond)
	ignoredCancel := false
	select {
	case <-done:
		cancelTimer.Stop()
	case <-cancelTimer.C:
		ignoredCancel = true
	}
	if _, err := keeper.Write([]byte("{}")); err != nil {
		t.Fatal(err)
	}
	keeper.Close()
	join := time.NewTimer(2 * time.Second)
	defer join.Stop()
	select {
	case <-done:
	case <-join.C:
		t.Fatal("probe handler did not join after releasing owned FIFO")
	}
	t.Errorf("F1_SCOPE_READ_UNBOUNDED: handler outlived 3s; ignored cancellation=%v; elapsed=%v; released and joined status=%d", ignoredCancel, time.Since(start), w.Code)
}

func TestTeamReportSearchAcceptedReferencesExcludeLaterReceipts(t *testing.T) {
	if isolate(t) {
		return
	}
	s, ws, task := reportSearchEnv(t)
	task.ID, task.TaskID, task.ReportFile = "accepted-receipt", "accepted-receipt", "receipt-only.md"
	task.Coordination = &providers.TaskCoordination{Error: "later protocol failure", NativeComplete: true,
		Messages: []providers.TaskMessage{{TaskFrame: providers.TaskFrame{Kind: "result", Report: task.Report,
			ReportFile: "accepted-report.md", Artifacts: []providers.TaskArtifact{{Path: "accepted-artifact.patch"}}}}},
		Progress: &providers.TaskMessage{TaskFrame: providers.TaskFrame{Kind: "progress", ReportFile: task.ReportFile,
			Artifacts: []providers.TaskArtifact{{Path: "receipt-only.patch", Label: "receipt-only"}}}},
	}
	protocolTaskFixture(t, task, "")
	for _, query := range []string{"accepted-report", "accepted-artifact"} {
		out, w := reportSearchRead(t, s, task.Run, ws.ID, query, "&history=1")
		if w.Code != 200 || out.Total != 1 {
			t.Fatalf("accepted reference %s: %d %s", query, w.Code, w.Body)
		}
	}
	if out, w := reportSearchRead(t, s, task.Run, ws.ID, "receipt-only", "&history=1"); w.Code != 200 || out.Total != 0 {
		t.Fatalf("receipt-only data searched: %d %s", w.Code, w.Body)
	}
	// A received result without the matching accepted projection never proves
	// its references were accepted, including a result from a prior retry.
	for _, mismatch := range []string{"report", "retry", "missing"} {
		x := task
		message := task.Coordination.Messages[0]
		switch mismatch {
		case "report":
			message.Report = &providers.TaskReport{Summary: "unaccepted"}
		case "retry":
			message.Source.Retry = task.Attempts + 1
		case "missing":
			x.Report = nil
		}
		x.Coordination = &providers.TaskCoordination{Error: "rejected result", Messages: []providers.TaskMessage{message}}
		if matches, _ := matchTaskReport(x, "accepted-"); len(matches) != 0 {
			t.Fatalf("%s grants receipt references: %+v", mismatch, matches)
		}
	}
	// A final result may omit a path already sent in progress. Preserve that
	// accepted reference only while its sequence proves it preceded the result.
	message := task.Coordination.Messages[0]
	message.Seq = 2
	task.Coordination.Messages = []providers.TaskMessage{message}
	task.Coordination.Progress.Seq = 1
	if matches, _ := matchTaskReport(task, "receipt-only"); len(matches) == 0 {
		t.Fatal("proven prior accepted progress references lost")
	}
	task.Coordination.Progress.Seq = 3
	if matches, _ := matchTaskReport(task, "receipt-only"); len(matches) != 0 {
		t.Fatalf("later receipt-only progress searched: %+v", matches)
	}
}

func TestTeamReportSearchScopeMissingDirectoryAndNonregularRecords(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, damage := range []string{"removed-run", "fifo-manifest", "fifo-binding", "symlink-binding", "directory-binding", "oversize-binding"} {
		t.Run(damage, func(t *testing.T) {
			s, ws, task, lead := reviewScopedSearch(t)
			resume := reviewResume(t, lead, "damaged-resume")
			task.ID, task.TaskID = "scope-a1", "scope-family"
			protocolTaskFixture(t, task, "")
			newer := task
			newer.ID, newer.Run, newer.Created = "scope-a2", resume.ID, task.Created.Add(time.Hour)
			newer.Report, newer.Coordination = nil, nil
			protocolTaskFixture(t, newer, "")
			dir, _ := store.Dir(resume.ID)
			binding := filepath.Join(dir, "binding.json")
			var err error
			switch damage {
			case "removed-run":
				err = os.RemoveAll(dir)
			case "fifo-manifest":
				if err = os.Remove(filepath.Join(dir, "manifest.json")); err == nil {
					err = syscall.Mkfifo(filepath.Join(dir, "manifest.json"), 0600)
				}
			case "fifo-binding":
				err = syscall.Mkfifo(binding, 0600)
			case "symlink-binding":
				target := filepath.Join(t.TempDir(), "untrusted.json")
				write(t, target, `{ "session_id": "untrusted" }`)
				err = os.Symlink(target, binding)
			case "directory-binding":
				err = os.Mkdir(binding, 0700)
			case "oversize-binding":
				err = os.WriteFile(binding, []byte(strings.Repeat(" ", reportSearchRecord+1)), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			out, w := reportSearchRead(t, s, lead.ID, ws.ID, "needle", "")
			if w.Code != 200 || out.Total != 0 || out.Coverage.ScopeUnreadable != 1 || len(out.Coverage.Errors) == 0 {
				t.Fatalf("scope loss must not claim a1 latest: %d %s", w.Code, w.Body)
			}
			if time.Since(start) > time.Second {
				t.Fatalf("nonregular scope read blocked: %v", time.Since(start))
			}
			out, w = reportSearchRead(t, s, lead.ID, ws.ID, "needle", "&history=1")
			if w.Code != 200 || out.Total != 1 || out.Rows[0].ID != task.ID || out.Coverage.ScopeUnreadable == 0 {
				t.Fatalf("partial history must stay in trusted scope: %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestTeamReportSearchScopeSharesBudgetAndCancellation(t *testing.T) {
	if isolate(t) {
		return
	}
	_, ws, task, lead := reviewScopedSearch(t)
	reviewResume(t, lead, "budget-resume")
	task.ID, task.TaskID = "budget-task", "budget-task"
	protocolTaskFixture(t, task, "")
	ctx := context.Background()
	for _, limit := range []string{"records", "bytes", "deadline", "cancel"} {
		t.Run(limit, func(t *testing.T) {
			queryCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			if limit == "deadline" {
				queryCtx, cancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer cancel()
			}
			budget := newReportSearchBudget(queryCtx)
			switch limit {
			case "records":
				budget.RecordsLeft = 3 // one manifest and two bindings consume the entire budget
			case "bytes":
				budget.BytesLeft = 8
			case "cancel":
				cancel()
			}
			team, err := providers.ReportSearchTeamOf(lead, budget)
			if err != nil {
				t.Fatal(err)
			}
			rows, c, err := scanTeamReports(queryCtx, ws, team, "needle", true, budget)
			if limit == "cancel" {
				if !errors.Is(err, context.Canceled) || budget.RecordsLeft != reportSearchRecords {
					t.Fatalf("canceled scope still read: %+v %v", c, err)
				}
				return
			}
			if err != nil || !c.Truncated || c.Reason == "" || len(rows) != 0 || c.Scanned != 0 {
				t.Fatalf("scope budget escaped into task scan: rows=%+v coverage=%+v err=%v", rows, c, err)
			}
		})
	}
}

func TestTeamReportSearchMissingLearnedBindingCoverage(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, damage := range []string{"missing", "empty-identity"} {
		t.Run(damage, func(t *testing.T) {
			s, ws, task, lead := reviewScopedSearch(t)
			// A native launch learns its session through binding.json. Older
			// resumes without TeamID require that identity to join the team.
			binding := providers.Binding{SessionID: lead.RootSessionID, Transcript: lead.Transcript}
			resume := lead
			resume.ID, resume.Resume, resume.Created = "learned-resume", true, lead.Created.Add(time.Minute)
			if err := store.Create(resume); err != nil {
				t.Fatal(err)
			}
			lead.RootSessionID, lead.Transcript = "", ""
			if err := store.Write(lead.ID, "manifest.json", lead); err != nil {
				t.Fatal(err)
			}
			if err := store.Write(lead.ID, "binding.json", binding); err != nil {
				t.Fatal(err)
			}
			task.ID, task.TaskID = "learned-a1", "learned-family"
			protocolTaskFixture(t, task, "")
			newer := task
			newer.ID, newer.Run, newer.Created = "learned-a2", resume.ID, task.Created.Add(time.Hour)
			newer.Report, newer.Coordination = nil, nil
			protocolTaskFixture(t, newer, "")
			before, w := reportSearchRead(t, s, lead.ID, ws.ID, "needle", "")
			if w.Code != 200 || before.Total != 0 || before.Coverage.Executions != 2 || before.Coverage.ScopeUnreadable != 0 {
				t.Fatalf("learned session precondition: %d %s", w.Code, w.Body)
			}
			dir, _ := store.Dir(lead.ID)
			if damage == "missing" {
				if err := os.Remove(filepath.Join(dir, "binding.json")); err != nil {
					t.Fatal(err)
				}
			} else if err := store.Write(lead.ID, "binding.json", providers.Binding{}); err != nil {
				t.Fatal(err)
			}
			after, w := reportSearchRead(t, s, lead.ID, ws.ID, "needle", "")
			if w.Code != 200 || after.Total != 0 || after.Coverage.ScopeUnreadable != 1 {
				t.Fatalf("F1_MISSING_BINDING_COVERAGE: %s lost learned identity and claimed complete latest: %d %s", damage, w.Code, w.Body)
			}
		})
	}
}

func TestTeamReportSearchIgnoresForeignUnboundAndPendingRuns(t *testing.T) {
	if isolate(t) {
		return
	}
	assertHealthyDefaultSearch := func(t *testing.T, s *Server, leadID, wsID, wantTaskID string) {
		t.Helper()
		out, w := reportSearchRead(t, s, leadID, wsID, "needle", "")
		if w.Code != 200 || out.Total != 1 || len(out.Rows) != 1 || out.Rows[0].ID != wantTaskID ||
			out.Coverage.ScopeUnreadable != 0 || len(out.Coverage.Errors) != 0 || out.Coverage.Truncated {
			t.Fatalf("default team report search degraded: status=%d body=%s", w.Code, w.Body)
		}
	}

	t.Run("foreign-workspace-and-other-engine", func(t *testing.T) {
		s, ws, task, lead := reviewScopedSearch(t)
		task.ID, task.TaskID = "scoped-task", "scoped-task"
		protocolTaskFixture(t, task, "")

		foreignCodex := model.Manifest{
			Version: 1, ID: "foreign-ws-unbound", Created: lead.Created.Add(time.Minute),
			WorkspaceID: "other-ws", CWD: t.TempDir(),
			NativeHome: filepath.Join(t.TempDir(), "other-codex"),
			Profile:    model.Profile{Engine: "codex", Command: "codex"},
		}
		sameWSOther := model.Manifest{
			Version: 1, ID: "same-ws-other-engine", Created: lead.Created.Add(2 * time.Minute),
			WorkspaceID: ws.ID, CWD: task.Workdir,
			Profile: model.Profile{Engine: "other", Command: "gemini"},
		}
		foreignOther := model.Manifest{
			Version: 1, ID: "foreign-ws-other-engine", Created: lead.Created.Add(3 * time.Minute),
			WorkspaceID: "other-ws", CWD: t.TempDir(),
			Profile: model.Profile{Engine: "other", Command: "opencode"},
		}
		for _, m := range []model.Manifest{foreignCodex, sameWSOther, foreignOther} {
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
		}
		// A task from a same-workspace other-engine run must stay excluded
		// without triggering !team.KnownRuns[task.Run].
		otherTask := task
		otherTask.ID, otherTask.TaskID, otherTask.Run = "other-engine-task", "other-engine-task", sameWSOther.ID
		protocolTaskFixture(t, otherTask, "")

		assertHealthyDefaultSearch(t, s, lead.ID, ws.ID, task.ID)
	})

	t.Run("fresh-unbound-same-workspace-runs", func(t *testing.T) {
		s, ws, task, lead := reviewScopedSearch(t)
		task.ID, task.TaskID = "scoped-task", "scoped-task"
		protocolTaskFixture(t, task, "")

		freshCodex := model.Manifest{
			Version: 1, ID: "fresh-codex-tab", Created: lead.Created.Add(time.Minute),
			WorkspaceID: ws.ID, CWD: task.Workdir, NativeHome: lead.NativeHome,
			Profile: model.Profile{Engine: "codex", Command: "codex"},
		}
		freshClaude := model.Manifest{
			Version: 1, ID: "fresh-claude-tab", Created: lead.Created.Add(2 * time.Minute),
			WorkspaceID: ws.ID, CWD: task.Workdir, NativeHome: filepath.Join(t.TempDir(), "claude-home"),
			Profile: model.Profile{Engine: "claude", Command: "claude"}, RootSessionID: store.UUID(),
		}
		for _, m := range []model.Manifest{freshCodex, freshClaude} {
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
		}
		assertHealthyDefaultSearch(t, s, lead.ID, ws.ID, task.ID)
	})

	t.Run("pending-worktree-launch", func(t *testing.T) {
		s, ws, task, lead := reviewScopedSearch(t)
		task.ID, task.TaskID = "scoped-task", "scoped-task"
		protocolTaskFixture(t, task, "")

		if err := store.CreatePending("pending-worktree-launch"); err != nil {
			t.Fatal(err)
		}
		assertHealthyDefaultSearch(t, s, lead.ID, ws.ID, task.ID)
	})

	t.Run("unbound-run-after-historical-resume", func(t *testing.T) {
		s, ws, task, lead := reviewScopedSearch(t)
		task.ID, task.TaskID = "scoped-task", "scoped-task"
		protocolTaskFixture(t, task, "")

		hist := lead
		hist.ID, hist.Resume, hist.TeamID, hist.Created = "historical-resume", true, "", lead.Created.Add(time.Minute)
		freshAfter := model.Manifest{
			Version: 1, ID: "fresh-after-historical", Created: lead.Created.Add(2 * time.Minute),
			WorkspaceID: ws.ID, CWD: task.Workdir, NativeHome: lead.NativeHome,
			Profile: model.Profile{Engine: "codex", Command: "codex"},
		}
		for _, m := range []model.Manifest{hist, freshAfter} {
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
		}
		assertHealthyDefaultSearch(t, s, lead.ID, ws.ID, task.ID)
	})
}
