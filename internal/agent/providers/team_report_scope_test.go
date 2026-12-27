package providers

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func testReportScopeBudget(records int) *ReportSearchBudget {
	return &ReportSearchBudget{
		Context:     context.Background(),
		RecordsLeft: records,
		BytesLeft:   32 << 20,
		RecordLimit: 1 << 20,
	}
}

func TestReportScopeFiltersForeignUnboundAndPendingRuns(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	codexHome := filepath.Join(dir, "codex-home")
	claudeHome := filepath.Join(dir, "claude-home")
	if err := os.MkdirAll(codexHome, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(claudeHome, 0700); err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC().Add(-time.Hour)
	lead := model.Manifest{
		Version:       1,
		ID:            "lead-codex",
		Created:       base,
		WorkspaceID:   "ws-a",
		CWD:           dir,
		NativeHome:    codexHome,
		Profile:       model.Profile{Engine: "codex", Command: "codex"},
		RootSessionID: "sess-lead",
		Transcript:    filepath.Join(codexHome, "sessions", "lead.jsonl"),
	}
	resume := lead
	resume.ID = "lead-resume"
	resume.Created = base.Add(time.Minute)
	resume.Resume = true
	resume.TeamID = lead.ID

	foreignWS := model.Manifest{
		Version:     1,
		ID:          "foreign-ws",
		Created:     base.Add(2 * time.Minute),
		WorkspaceID: "ws-b",
		CWD:         dir,
		NativeHome:  codexHome,
		Profile:     model.Profile{Engine: "codex", Command: "codex"},
	}
	otherEngine := model.Manifest{
		Version:     1,
		ID:          "other-engine-same-ws",
		Created:     base.Add(3 * time.Minute),
		WorkspaceID: "ws-a",
		CWD:         dir,
		Profile:     model.Profile{Engine: "other", Command: "gemini"},
	}
	claudeFresh := model.Manifest{
		Version:       1,
		ID:            "claude-fresh-same-ws",
		Created:       base.Add(4 * time.Minute),
		WorkspaceID:   "ws-a",
		CWD:           dir,
		NativeHome:    claudeHome,
		Profile:       model.Profile{Engine: "claude", Command: "claude"},
		RootSessionID: store.UUID(),
	}
	codexFresh := model.Manifest{
		Version:     1,
		ID:          "codex-fresh-same-ws",
		Created:     base.Add(5 * time.Minute),
		WorkspaceID: "ws-a",
		CWD:         dir,
		NativeHome:  codexHome,
		Profile:     model.Profile{Engine: "codex", Command: "codex"},
	}
	for _, m := range []model.Manifest{lead, resume, foreignWS, otherEngine, claudeFresh, codexFresh} {
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.CreatePending("pending-worktree"); err != nil {
		t.Fatal(err)
	}

	budget := testReportScopeBudget(100)
	team, err := ReportSearchTeamOf(lead, budget)
	if err != nil {
		t.Fatal(err)
	}
	if team.Stopped != nil || team.Unreadable != 0 {
		t.Fatalf("unexpected scope degradation: stopped=%v unreadable=%d", team.Stopped, team.Unreadable)
	}
	wantRuns := map[string]bool{lead.ID: true, resume.ID: true}
	if !reflect.DeepEqual(team.Runs, wantRuns) {
		t.Fatalf("team.Runs = %v, want %v", team.Runs, wantRuns)
	}
	for _, id := range []string{lead.ID, resume.ID, foreignWS.ID, otherEngine.ID, claudeFresh.ID, codexFresh.ID} {
		if !team.KnownRuns[id] {
			t.Fatalf("expected KnownRuns[%q] = true, got %v", id, team.KnownRuns)
		}
	}
	if team.KnownRuns["pending-worktree"] {
		t.Fatalf("CreatePending run must not be added to KnownRuns: %v", team.KnownRuns)
	}
	// 6 sibling manifest reads + 2 binding reads (lead + resume); foreign,
	// other-engine, and unrelated same-workspace runs must not read binding.json.
	if consumed := 100 - budget.RecordsLeft; consumed != 8 {
		t.Fatalf("consumed %d budget records, want 8", consumed)
	}

	// Querying a healthy unbound fresh Codex tab directly must also report 0 unreadable.
	freshTeam, err := ReportSearchTeamOf(codexFresh, testReportScopeBudget(100))
	if err != nil {
		t.Fatal(err)
	}
	if freshTeam.Stopped != nil || freshTeam.Unreadable != 0 || !reflect.DeepEqual(freshTeam.Runs, map[string]bool{codexFresh.ID: true}) {
		t.Fatalf("fresh unbound run scope: %+v", freshTeam)
	}
}

func TestReportScopeHistoricalResumeOrderingAndMissingTeamRoot(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("unbound-after-historical-resume", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		home := filepath.Join(dir, "codex-home")
		if err := os.MkdirAll(home, 0700); err != nil {
			t.Fatal(err)
		}
		base := time.Now().UTC().Add(-time.Hour)
		lead := model.Manifest{
			Version: 1, ID: "lead", Created: base, WorkspaceID: "ws-a", CWD: dir,
			NativeHome: home, Profile: model.Profile{Engine: "codex"},
			RootSessionID: "sess-1", Transcript: filepath.Join(home, "sessions", "s1.jsonl"),
		}
		hist := lead
		hist.ID, hist.Created, hist.Resume = "hist-resume", base.Add(time.Minute), true
		freshAfter := model.Manifest{
			Version: 1, ID: "fresh-after", Created: base.Add(2 * time.Minute), WorkspaceID: "ws-a", CWD: dir,
			NativeHome: home, Profile: model.Profile{Engine: "codex"},
		}
		for _, m := range []model.Manifest{lead, hist, freshAfter} {
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
		}
		team, err := ReportSearchTeamOf(lead, testReportScopeBudget(100))
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]bool{lead.ID: true, hist.ID: true}
		if team.Stopped != nil || team.Unreadable != 0 || !reflect.DeepEqual(team.Runs, want) {
			t.Fatalf("unbound run after historical resume: %+v want runs=%v", team, want)
		}
	})

	t.Run("unbound-before-historical-resume", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		home := filepath.Join(dir, "codex-home")
		if err := os.MkdirAll(home, 0700); err != nil {
			t.Fatal(err)
		}
		base := time.Now().UTC().Add(-time.Hour)
		lead := model.Manifest{
			Version: 1, ID: "lead-lost-binding", Created: base, WorkspaceID: "ws-a", CWD: dir,
			NativeHome: home, Profile: model.Profile{Engine: "codex"},
		}
		hist := model.Manifest{
			Version: 1, ID: "hist-resume", Created: base.Add(time.Minute), WorkspaceID: "ws-a", CWD: dir,
			NativeHome: home, Profile: model.Profile{Engine: "codex"},
			RootSessionID: "sess-1", Transcript: filepath.Join(home, "sessions", "s1.jsonl"), Resume: true,
		}
		for _, m := range []model.Manifest{lead, hist} {
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
		}
		team, err := ReportSearchTeamOf(lead, testReportScopeBudget(100))
		if err != nil {
			t.Fatal(err)
		}
		if team.Stopped != nil || team.Unreadable != 1 || !reflect.DeepEqual(team.Runs, map[string]bool{lead.ID: true}) {
			t.Fatalf("lost identity before historical resume must stay visible: %+v", team)
		}
	})

	for _, mode := range []string{"missing-manifest", "removed-dir"} {
		t.Run("explicit-team-root-"+mode, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			home := filepath.Join(dir, "codex-home")
			if err := os.MkdirAll(home, 0700); err != nil {
				t.Fatal(err)
			}
			base := time.Now().UTC().Add(-time.Hour)
			root := model.Manifest{
				Version: 1, ID: "team-root", Created: base, WorkspaceID: "ws-a", CWD: dir,
				NativeHome: home, Profile: model.Profile{Engine: "codex"},
				RootSessionID: "sess-1", Transcript: filepath.Join(home, "sessions", "s1.jsonl"),
			}
			r1 := root
			r1.ID, r1.Created, r1.Resume, r1.TeamID = "resume-1", base.Add(time.Minute), true, root.ID
			r2 := root
			r2.ID, r2.Created, r2.Resume, r2.TeamID = "resume-2", base.Add(2*time.Minute), true, root.ID
			for _, m := range []model.Manifest{root, r1, r2} {
				if err := store.Create(m); err != nil {
					t.Fatal(err)
				}
			}
			rootDir, err := store.Dir(root.ID)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "missing-manifest" {
				err = os.Remove(filepath.Join(rootDir, "manifest.json"))
			} else {
				err = os.RemoveAll(rootDir)
			}
			if err != nil {
				t.Fatal(err)
			}
			team, err := ReportSearchTeamOf(r1, testReportScopeBudget(100))
			if err != nil {
				t.Fatal(err)
			}
			if team.Stopped != nil || team.Unreadable != 1 || !team.KnownRuns[root.ID] || !reflect.DeepEqual(team.Runs, map[string]bool{r1.ID: true}) {
				t.Fatalf("missing explicit team root (%s): %+v", mode, team)
			}
		})
	}

	t.Run("self-team-explicit-resume", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		home := filepath.Join(dir, "codex-home")
		if err := os.MkdirAll(home, 0700); err != nil {
			t.Fatal(err)
		}
		base := time.Now().UTC().Add(-time.Hour)
		self := model.Manifest{
			Version: 1, ID: "self-resume", Created: base, WorkspaceID: "ws-a", CWD: dir,
			NativeHome: home, Profile: model.Profile{Engine: "codex"},
			RootSessionID: "sess-ext", Transcript: filepath.Join(home, "sessions", "ext.jsonl"),
			Resume: true, TeamID: "self-resume",
		}
		if err := store.Create(self); err != nil {
			t.Fatal(err)
		}
		team, err := ReportSearchTeamOf(self, testReportScopeBudget(100))
		if err != nil {
			t.Fatal(err)
		}
		if team.Stopped != nil || team.Unreadable != 0 || !reflect.DeepEqual(team.Runs, map[string]bool{self.ID: true}) {
			t.Fatalf("self-team resume: %+v", team)
		}
	})
}

func TestReportScopeExplicitResumePruningMatchesTeamsFrom(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	home := filepath.Join(dir, "codex-home")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC().Add(-time.Hour)
	root := model.Manifest{
		Version: 1, ID: "root", Created: base, WorkspaceID: "ws-a", CWD: dir,
		NativeHome: home, Profile: model.Profile{Engine: "codex"},
		RootSessionID: "sess-1", Transcript: filepath.Join(home, "sessions", "s1.jsonl"),
	}
	r1 := root
	r1.ID, r1.Created, r1.Resume, r1.TeamID = "resume-1", base.Add(time.Minute), true, root.ID
	r2 := root
	r2.ID, r2.Created, r2.Resume, r2.TeamID = "resume-2", base.Add(2*time.Minute), true, root.ID
	// Fork that carried over TeamID while Resume == false must not join root.
	fork := root
	fork.ID, fork.Created, fork.Resume, fork.TeamID = "fork-run", base.Add(3*time.Minute), false, root.ID
	// Chained TeamID pointing to non-root resume-1 must not join resume-1.
	chained := root
	chained.ID, chained.Created, chained.Resume, chained.TeamID = "chained-leaf", base.Add(4*time.Minute), true, r1.ID
	// Unrelated run in same workspace/engine with a corrupt binding must not
	// pollute r1's explicit team scope when no historical resume exists.
	unrelated := model.Manifest{
		Version: 1, ID: "unrelated-corrupt-binding", Created: base.Add(5 * time.Minute), WorkspaceID: "ws-a", CWD: dir,
		NativeHome: home, Profile: model.Profile{Engine: "codex"},
	}
	for _, m := range []model.Manifest{root, r1, r2, fork, chained, unrelated} {
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	unrelatedDir, err := store.Dir(unrelated.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unrelatedDir, "binding.json"), []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}

	gotR1, err := ReportSearchTeamOf(r1, testReportScopeBudget(100))
	if err != nil {
		t.Fatal(err)
	}
	wantR1 := map[string]bool{root.ID: true, r1.ID: true, r2.ID: true}
	if gotR1.Stopped != nil || gotR1.Unreadable != 0 || !reflect.DeepEqual(gotR1.Runs, wantR1) {
		t.Fatalf("explicit resume scope: %+v want runs=%v", gotR1, wantR1)
	}

	gotFork, err := ReportSearchTeamOf(fork, testReportScopeBudget(100))
	if err != nil {
		t.Fatal(err)
	}
	if gotFork.Stopped != nil || gotFork.Unreadable != 0 || !reflect.DeepEqual(gotFork.Runs, map[string]bool{fork.ID: true}) {
		t.Fatalf("fork scope: %+v", gotFork)
	}

	gotChained, err := ReportSearchTeamOf(chained, testReportScopeBudget(100))
	if err != nil {
		t.Fatal(err)
	}
	if gotChained.Stopped != nil || gotChained.Unreadable != 0 || !reflect.DeepEqual(gotChained.Runs, map[string]bool{chained.ID: true}) {
		t.Fatalf("chained TeamID scope must match teamsFrom: %+v", gotChained)
	}
}
