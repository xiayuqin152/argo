package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

// A family continuation resets the execution-local sequence. The diagnostic
// must identify the new execution and explain how to resume, rather than make a
// valid previous-round cursor look like caller corruption.
func TestEventsCursorScoutFamilyResetDiagnostic(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir+"/state")
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TASK_ID", "")
	old := providers.TaskMeta{ID: "family", Run: "lead", Status: providers.TaskDone,
		Outcome: providers.OutcomePartial, ProtocolVersion: 1, Created: time.Now(),
		Coordination: &providers.TaskCoordination{Sequence: 3}}
	writeTeamTask(t, old)
	next := providers.TaskMeta{ID: "next", TaskID: "family", Prev: old.ID, Run: "lead", Status: providers.TaskRunning,
		ProtocolVersion: 1, Created: time.Now(), Coordination: &providers.TaskCoordination{Sequence: 1}}
	writeTeamTask(t, next)
	view, err := providers.EventsTask(old.ID, 0, 0)
	if err != nil || view.TaskID != old.ID || view.ID != old.ID || view.Cursor != 3 {
		t.Fatalf("legacy family and cursor: %+v, %v", view, err)
	}
	ref, err := providers.ResolveTaskRef(providers.TaskRef{Family: old.ID})
	if err != nil || ref.ID != next.ID {
		t.Fatalf("latest family execution = %q, %v; want %q", ref.ID, err, next.ID)
	}
	output, err := capture(t, func() error { return taskEvents([]string{ref.ID, "--after", "3"}) })
	if err == nil || output != "" || !strings.Contains(err.Error(), "cursor is ahead") {
		t.Fatalf("unexpected cross-round result: output=%q err=%v", output, err)
	}
	for _, want := range []string{next.ID, "--after 0"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("cross-round diagnostic lacks %q: %v", want, err)
		}
	}
	future, futureErr := capture(t, func() error { return taskEvents([]string{next.ID, "--after", "2"}) })
	if futureErr == nil || future != "" || !strings.Contains(futureErr.Error(), "cursor is ahead") || errors.Is(futureErr, providers.ErrWaitTimeout) {
		t.Fatalf("same-execution future cursor must still be rejected, not timed out: output=%q err=%v", future, futureErr)
	}
}
