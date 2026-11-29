package providers

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/control"
)

func TestSendTaskWithRoundName(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	rec := filepath.Join(dir, "rec")
	fakeCLI(t, filepath.Join(dir, "claude"), rec, jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	runner := testRunner(t, dir)
	first := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "claude", Name: "family-title", Run: "lead", Workdir: dir, Autonomy: AutonomyReadonly, Prompt: "first prompt"}, runner))

	second := tasker{t}.await(SendTaskWithRoundName(first.ID, "second prompt", "round-two", runner, false))
	if second.Name != "round-two" || second.TaskID != first.TaskID || second.Prev != first.ID || second.SessionID != first.SessionID || !second.Resume || second.Autonomy != first.Autonomy || second.Profile != first.Profile || second.Run != first.Run || second.Workdir != first.Workdir {
		t.Fatalf("named successor changed identity or title: first=%+v second=%+v", first, second)
	}
	assertTaskPrompt := func(id, want string) {
		t.Helper()
		path, err := TaskFile(id, "prompt.md")
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(path)
		if err != nil || string(b) != want {
			t.Fatalf("%s prompt = %q, %v; want %q", id, b, err, want)
		}
	}
	assertTaskPrompt(first.ID, "first prompt")
	assertTaskPrompt(second.ID, "second prompt")
	unchanged, err := ReadTask(first.ID)
	if err != nil || unchanged.Name != "family-title" || unchanged.SessionID != first.SessionID || unchanged.Resume != first.Resume {
		t.Fatalf("historical round changed: %+v, %v", unchanged, err)
	}

	third := tasker{t}.await(SendTask(second.ID, "third prompt", runner))
	if third.Name != "round-two" || third.TaskID != first.TaskID || third.Prev != second.ID || third.SessionID != first.SessionID || !third.Resume || third.Autonomy != first.Autonomy {
		t.Fatalf("default send did not only inherit the current round: %+v", third)
	}
	assertTaskPrompt(third.ID, "third prompt")

	again := tasker{t}.await(AgainTask(third.ID, TaskSpec{}, runner))
	if again.Name != third.Name || again.TaskID != third.TaskID || again.Again != third.ID || again.Prev != "" || again.Resume || again.Autonomy != third.Autonomy {
		t.Fatalf("--again behavior changed: %+v", again)
	}
	assertTaskPrompt(again.ID, "third prompt")
}

func TestTaskFamilyRoundNameRefs(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	at := time.Now().Add(-time.Hour)
	fixture := func(id, family, name, run, team string, minutes int) {
		writeTaskFixture(t, TaskMeta{ID: id, TaskID: family, Name: name, Run: run, Team: team, CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskDone, Created: at.Add(time.Duration(minutes) * time.Minute)}, "work")
	}
	fixture("f1", "", "family-title", "run1", "team1", 0)
	fixture("f1r2", "f1", "round-two", "run1", "team1", 1)
	fixture("f2", "", "family-title", "run2", "team2", 2)
	fixture("f3", "", "family-title", "run1", "team1", 3)
	fixture("f4", "", "same-title", "run3", "team3", 4)
	fixture("f4r2", "f4", "same-title", "run3", "team3", 5)

	latest, err := ResolveTaskRef(TaskRef{Name: "round-two", Run: "run1", Team: "team1"})
	if err != nil || latest.ID != "f1r2" {
		t.Fatalf("latest round name: %+v, %v", latest, err)
	}
	latest, err = ResolveTaskRef(TaskRef{Name: "same-title", Run: "run3", Team: "team3"})
	if err != nil || latest.ID != "f4r2" {
		t.Fatalf("one family was not deduplicated: %+v, %v", latest, err)
	}
	latest, err = ResolveTaskRef(TaskRef{Name: "family-title", Run: "run2", Team: "team2"})
	if err != nil || latest.ID != "f2" {
		t.Fatalf("run/team boundary changed: %+v, %v", latest, err)
	}
	_, err = ResolveTaskRef(TaskRef{Name: "family-title", Run: "run1", Team: "team1"})
	var ce *control.Error
	if !errors.As(err, &ce) || ce.Code != control.CodeUsage || !strings.Contains(err.Error(), "f1") || !strings.Contains(err.Error(), "f3") {
		t.Fatalf("cross-family ambiguity changed: %v", err)
	}
	if _, err := ResolveTaskRef(TaskRef{Name: "family-title", Run: "run1", Team: "team2"}); !errors.As(err, &ce) || ce.Code != control.CodeUsage {
		t.Fatalf("team filter widened: %v", err)
	}

	rows, err := TaskBoard(BoardFilter{IDs: []string{"f1r2"}}, false)
	if err != nil || len(rows) != 1 || rows[0].Name != "round-two" || rows[0].FamilyName != "family-title" || rows[0].Latest != "f1r2" || rows[0].Rounds != 2 {
		t.Fatalf("board family/round names: %+v, %v", rows, err)
	}
}
