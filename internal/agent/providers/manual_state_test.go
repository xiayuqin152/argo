package providers

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
)

// waitManual polls a ManualTails until its first background read finished.
func waitManual(t *testing.T, tails *ManualTails, s ManualSession) model.Snapshot {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if snap, ok := tails.Snapshot(s); ok {
			return snap
		}
		if time.Now().After(deadline) {
			t.Fatal("the first read never finished")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// cli_more 缺口 3: a bound manual transcript goes through the managed parsers:
// the first read in the background (not ready meanwhile), then only appended
// records, and a replaced transcript from its start.
func TestManualTailsReadTheBoundTranscript(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	writeLines(t, path, claudeRec("user", at(1), object{"role": "user", "content": "hi"}, nil), claudeToolUse(at(2), "bash-1"))
	var tails ManualTails
	t.Cleanup(tails.Close)
	s := ManualSession{Engine: "claude", ID: "s", Transcript: path}
	if _, ok := tails.Snapshot(s); ok {
		t.Fatal("the first read must not run inline")
	}
	snap := waitManual(t, &tails, s)
	if lead := snap.Agents[0]; lead.Status != model.Active || lead.Ask != nil {
		t.Fatalf("running turn: %+v", lead)
	}
	ask := claudeAssistant(at(3), "tool_use", object{"type": "tool_use", "id": "ask-1", "name": "AskUserQuestion",
		"input": object{"questions": []any{object{"question": "选哪个？", "options": []any{object{"label": "A"}, object{"label": "B"}}}}}})
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(encoded(t, ask))
	f.Close()
	snap, ok := tails.Snapshot(s)
	if !ok || snap.Agents[0].Ask == nil || snap.Agents[0].Ask.Text != "选哪个？" || len(snap.Agents[0].Ask.Options) != 2 {
		t.Fatalf("appended question: %v %+v", ok, snap.Agents)
	}
	// Records before the CLI process started belong to an earlier process.
	s.Started = time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC)
	if snap, _ = tails.Snapshot(s); snap.Agents[0].Ask != nil || snap.Agents[0].Status == model.Active {
		t.Fatalf("an earlier process's turn is still open: %+v", snap.Agents[0])
	}
	s.Started = time.Time{}
	// Replaced by a shorter transcript: read again from its start.
	writeLines(t, path, claudeRec("user", at(1), object{"role": "user", "content": "hi"}, nil), claudeText(at(4)))
	if snap, ok = tails.Snapshot(s); !ok || snap.Agents[0].Ask != nil || snap.Agents[0].Status == model.Active {
		t.Fatalf("after truncation: %v %+v", ok, snap.Agents[0])
	}

	codex := filepath.Join(dir, "rollout.jsonl")
	writeLines(t, codex, codexMeta("root", "", ""), call("q1", "request_user_input", object{"questions": []any{object{"question": "继续？", "options": []any{"是", "否"}}}}, 1))
	cs := ManualSession{Engine: "codex", ID: "root", Transcript: codex}
	snap = waitManual(t, &tails, cs)
	if a := snap.Agents[0].Ask; a == nil || a.Text != "继续？" || len(a.Options) != 2 {
		t.Fatalf("codex question: %+v", snap.Agents)
	}
}

func TestManualTailsDiscoverClaudeSubagentsAndWorkflows(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	session := filepath.Join(dir, "s")
	runID := "wf_manual_1"
	wfDir := filepath.Join(session, "subagents", "workflows", runID)
	ts := func(sec int) string { return time.Date(2026, 11, 6, 6, 0, sec, 0, time.UTC).Format(time.RFC3339) }

	writeLines(t, path,
		claudePrompt(ts(0), "run subagent and workflow"),
		claudeAssistant(ts(1), "tool_use",
			object{"type": "tool_use", "id": "ag1", "name": "Agent", "input": object{"description": "async helper"}},
			object{"type": "tool_use", "id": "wf1", "name": "Workflow", "input": object{"script": testWorkflowScript}},
		),
		claudeRec("user", ts(2), object{"role": "user", "content": []any{
			object{"type": "tool_result", "tool_use_id": "ag1", "content": "launched"},
		}}, object{"toolUseResult": object{"agentId": "sub-async", "status": "async_launched"}}),
		claudeRec("user", ts(3), object{"role": "user", "content": []any{
			object{"type": "tool_result", "tool_use_id": "wf1", "content": "launched"},
		}}, object{"toolUseResult": object{"taskId": "tw1", "runId": runID}}),
		claudeAssistant(ts(4), "end_turn", object{"type": "text", "text": "dispatched"}),
	)
	// Subagent transcript + meta.json on disk.
	appendFile(t, filepath.Join(session, "subagents", "agent-sub-disk.jsonl"),
		jsonLine(t, object{"type": "user", "isSidechain": true, "agentId": "sub-disk", "timestamp": ts(5), "uuid": "du", "message": object{"role": "user", "content": "inspect"}}))
	appendFile(t, filepath.Join(session, "subagents", "agent-sub-disk.meta.json"),
		`{"description":"Disk Worker","agentType":"explorer","model":"claude-haiku-4-5"}`)
	// Workflow journal + agent.
	appendFile(t, filepath.Join(wfDir, "journal.jsonl"),
		`{"type":"launched"}`+"\n"+
			`{"type":"started","key":"v2:k1","agentId":"wfa1","label":"facts:check","phase":"Facts"}`+"\n")
	appendFile(t, filepath.Join(wfDir, "agent-wfa1.jsonl"),
		jsonLine(t, object{"type": "user", "isSidechain": true, "agentId": "wfa1", "timestamp": ts(6), "uuid": "wu", "message": object{"role": "user", "content": "check"}}))

	var tails ManualTails
	t.Cleanup(tails.Close)
	ms := ManualSession{Engine: "claude", ID: "s", Transcript: path}
	snap := waitManual(t, &tails, ms)

	if len(snap.Workflows) != 1 || snap.Workflows[0].ID != runID || snap.Workflows[0].Status != model.WorkflowRunning {
		t.Fatalf("manual claude workflows = %+v", snap.Workflows)
	}
	if a := agentOf(snap, "sub-async"); a == nil || a.Status != model.Active {
		t.Fatalf("async_launched subagent missing/inactive: %+v", snap.Agents)
	}
	if a := agentOf(snap, "sub-disk"); a == nil || a.Name != "Disk Worker" || a.Kind != "explorer" {
		t.Fatalf("disk subagent missing/wrong meta: %+v", a)
	}
	if a := agentOf(snap, "wfa1"); a == nil || a.Workflow != runID || a.Status != model.Active {
		t.Fatalf("workflow agent missing/inactive: %+v", a)
	}

	// settleBeforeLaunch settles pre-launch running workflows and active subagents cleanly.
	ms.Started = time.Now().Add(time.Hour)
	settled, ok := tails.Snapshot(ms)
	if !ok || settled.Workflows[0].Status != model.WorkflowStopped {
		t.Fatalf("pre-launch manual workflow not settled: %+v", settled.Workflows)
	}
	if a := agentOf(settled, "sub-async"); a == nil || a.Status != model.Stopped {
		t.Fatalf("pre-launch async subagent not settled: %+v", a)
	}
}

func TestManualTailsDiscoverCodexChildRollouts(t *testing.T) {
	t.Parallel()
	codexHome := t.TempDir()
	day1 := filepath.Join(codexHome, "sessions", "2026", "11", "06")
	day2 := filepath.Join(codexHome, "sessions", "2026", "11", "07")
	if err := os.MkdirAll(day1, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(day2, 0700); err != nil {
		t.Fatal(err)
	}
	rootID := "019a0000-0000-7000-8000-000000000001"
	childID := "019a0000-0000-7000-8000-000000000002"
	rootPath := filepath.Join(day1, "rollout-2026-11-06T06-00-00-"+rootID+".jsonl")
	childPath := filepath.Join(day2, "rollout-2026-11-07T06-00-05-"+childID+".jsonl")

	writeLines(t, rootPath,
		codexMeta(rootID, "", ""),
		native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1),
		native("event_msg", object{"type": "item_completed", "item": object{
			"type":            "SubAgentActivity",
			"id":              "sub-1",
			"kind":            "started",
			"agent_thread_id": childID,
			"agent_path":      "/root/worker",
		}}, 2),
		native("event_msg", object{"type": "task_complete", "last_agent_message": "waiting on worker"}, 3),
	)
	writeLines(t, childPath,
		codexMeta(childID, rootID, ""),
		native("event_msg", object{"type": "task_started", "turn_id": "ct1"}, 4),
		native("event_msg", object{"type": "item_completed", "item": object{
			"type":    "AgentMessage",
			"id":      "cm1",
			"content": []any{object{"type": "output_text", "text": "working on slice"}},
		}}, 5),
	)

	var tails ManualTails
	t.Cleanup(tails.Close)
	cs := ManualSession{Engine: "codex", ID: rootID, Transcript: rootPath}
	snap := waitManual(t, &tails, cs)

	if len(snap.Agents) != 2 {
		t.Fatalf("expected root + child, got %d agents: %+v", len(snap.Agents), snap.Agents)
	}
	if snap.Agents[0].ID != rootID {
		t.Fatalf("root = %+v", snap.Agents[0])
	}
	child := agentOf(snap, childID)
	if child == nil || child.ParentID != rootID || child.Status != model.Active || child.Source != childPath {
		t.Fatalf("child = %+v", child)
	}
}

func TestManualTailsConcurrentWarmReadReturnsCachedSnapshot(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	session := filepath.Join(dir, "s")
	runID := "wf_warm_cache"
	wfDir := filepath.Join(session, "subagents", "workflows", runID)
	ts := func(sec int) string { return time.Date(2026, 11, 6, 7, 0, sec, 0, time.UTC).Format(time.RFC3339) }

	writeLines(t, path,
		claudePrompt(ts(0), "launch workflow"),
		claudeAssistant(ts(1), "tool_use", object{"type": "tool_use", "id": "wf1", "name": "Workflow", "input": object{"script": testWorkflowScript}}),
		claudeRec("user", ts(2), object{"role": "user", "content": []any{
			object{"type": "tool_result", "tool_use_id": "wf1", "content": "launched"},
		}}, object{"toolUseResult": object{"taskId": "tw1", "runId": runID}}),
		claudeAssistant(ts(3), "end_turn", object{"type": "text", "text": "dispatched"}),
	)
	appendFile(t, filepath.Join(wfDir, "journal.jsonl"),
		`{"type":"launched"}`+"\n"+`{"type":"started","key":"v2:k1","agentId":"wfa1","label":"facts:check","phase":"Facts"}`+"\n")
	appendFile(t, filepath.Join(wfDir, "agent-wfa1.jsonl"),
		jsonLine(t, object{"type": "user", "isSidechain": true, "agentId": "wfa1", "timestamp": ts(4), "uuid": "wu", "message": object{"role": "user", "content": "check"}}))

	var tails ManualTails
	t.Cleanup(tails.Close)
	ms := ManualSession{Engine: "claude", ID: "s", Transcript: path}
	initial := waitManual(t, &tails, ms)
	if len(initial.Workflows) != 1 || initial.Workflows[0].Status != model.WorkflowRunning {
		t.Fatalf("initial warm snapshot = %+v", initial.Workflows)
	}

	// Block the next warm incremental read inside the JSONL reader.
	started := make(chan string, 4)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	tails.reader = func(ctx context.Context, f *os.File) io.Reader {
		return &manualBarrierReader{ctx: ctx, file: f, release: release, started: started}
	}
	appendFile(t, path, jsonLine(t, claudePrompt(ts(10), "follow up")))

	done := make(chan model.Snapshot, 1)
	go func() {
		snap, ok := tails.SnapshotContext(context.Background(), ms)
		if !ok {
			t.Errorf("warm incremental read returned ok=false")
		}
		done <- snap
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("warm incremental read never reached reader barrier")
	}

	// Concurrent SnapshotContext callers must receive a cloned, launch-settled
	// copy of the last committed snapshot with ok=true (no drop/flicker).
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cached, ok := tails.SnapshotContext(context.Background(), ms)
			if !ok {
				t.Errorf("concurrent SnapshotContext during warm read returned ok=false")
				return
			}
			if len(cached.Workflows) != 1 || cached.Workflows[0].ID != runID || cached.Workflows[0].Status != model.WorkflowRunning {
				t.Errorf("concurrent cached workflows = %+v", cached.Workflows)
				return
			}
			if agentOf(cached, "wfa1") == nil {
				t.Errorf("concurrent cached snapshot lost workflow member: %+v", cached.Agents)
				return
			}
			// Mutating the caller's clone must not corrupt the cached snapshot.
			cached.Agents[0].Name = "mutated"
			cached.Workflows[0].Status = model.WorkflowKilled
		}()
	}
	wg.Wait()

	// Passing a newer Started timestamp must settle only the returned clone.
	settledMS := ms
	settledMS.Started = time.Now().Add(time.Hour)
	settled, ok := tails.SnapshotContext(context.Background(), settledMS)
	if !ok || len(settled.Workflows) != 1 || settled.Workflows[0].Status != model.WorkflowStopped {
		t.Fatalf("launch-settled cached clone = %v %+v, want stopped", ok, settled.Workflows)
	}
	// Subsequent call without Started still sees the pristine running workflow.
	again, ok := tails.SnapshotContext(context.Background(), ms)
	if !ok || again.Agents[0].Name == "mutated" || again.Workflows[0].Status != model.WorkflowRunning {
		t.Fatalf("cached snapshot mutated across calls: %v %+v %+v", ok, again.Agents[0].Name, again.Workflows)
	}

	unblock()
	select {
	case updated := <-done:
		if len(updated.Agents) == 0 || updated.Agents[0].Status != model.Active {
			t.Fatalf("warm incremental read after release = %+v", updated.Agents)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("warm incremental read did not finish after unblock")
	}
}

func TestManualTailsSubDirNotRescannedWhenMtimeUnchanged(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	session := filepath.Join(dir, "s")
	subDir := filepath.Join(session, "subagents")
	ts := func(sec int) string { return time.Date(2026, 11, 6, 8, 0, sec, 0, time.UTC).Format(time.RFC3339) }

	// Lead launches an async subagent whose subagent file never appears on disk.
	writeLines(t, path,
		claudePrompt(ts(0), "delegate"),
		claudeAssistant(ts(1), "tool_use", object{"type": "tool_use", "id": "ag1", "name": "Agent", "input": object{"description": "ghost"}}),
		claudeRec("user", ts(2), object{"role": "user", "content": []any{
			object{"type": "tool_result", "tool_use_id": "ag1", "content": "launched"},
		}}, object{"toolUseResult": object{"agentId": "sub-no-file", "status": "async_launched"}}),
		claudeAssistant(ts(3), "end_turn", object{"type": "text", "text": "done"}),
	)
	if err := os.MkdirAll(subDir, 0700); err != nil {
		t.Fatal(err)
	}
	fixedMod := time.Date(2026, 11, 6, 8, 0, 5, 0, time.UTC)
	if err := os.Chtimes(subDir, fixedMod, fixedMod); err != nil {
		t.Fatal(err)
	}

	var tails ManualTails
	t.Cleanup(tails.Close)
	ms := ManualSession{Engine: "claude", ID: "s", Transcript: path}
	snap := waitManual(t, &tails, ms)
	if agentOf(snap, "sub-no-file") == nil {
		t.Fatalf("missing async agent: %+v", snap.Agents)
	}

	// Create a new file in subDir, then restore subDir's mtime to fixedMod.
	// Because subDir mtime did not change, the next poll must NOT re-run ReadDir
	// just because c.subs["sub-no-file"] is nil.
	appendFile(t, filepath.Join(subDir, "agent-late.jsonl"),
		jsonLine(t, object{"type": "user", "isSidechain": true, "agentId": "late", "timestamp": ts(6), "uuid": "lu", "message": object{"role": "user", "content": "late"}}))
	if err := os.Chtimes(subDir, fixedMod, fixedMod); err != nil {
		t.Fatal(err)
	}
	snap2, ok := tails.Snapshot(ms)
	if !ok {
		t.Fatal("second snapshot failed")
	}
	if agentOf(snap2, "late") != nil {
		t.Fatalf("subDir was re-scanned despite unchanged mtime: %+v", snap2.Agents)
	}

	// Once subDir mtime advances, the new file is discovered.
	newerMod := fixedMod.Add(time.Second)
	if err := os.Chtimes(subDir, newerMod, newerMod); err != nil {
		t.Fatal(err)
	}
	snap3, ok := tails.Snapshot(ms)
	if !ok || agentOf(snap3, "late") == nil {
		t.Fatalf("subDir not rescanned after mtime changed: %v %+v", ok, snap3.Agents)
	}
}

func TestManualTailsSnapshotMutationIsolation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	session := filepath.Join(dir, "s")
	runID := "wf_iso_1"
	wfDir := filepath.Join(session, "subagents", "workflows", runID)
	ts := func(sec int) string { return time.Date(2026, 11, 6, 9, 0, sec, 0, time.UTC).Format(time.RFC3339) }

	writeLines(t, path,
		claudePrompt(ts(0), "create tasks and workflow"),
		claudeAssistant(ts(1), "tool_use",
			object{"type": "tool_use", "id": "t1", "name": "TaskCreate", "input": object{"subject": "First task", "activeForm": "Doing first"}},
			object{"type": "tool_use", "id": "t2", "name": "TaskCreate", "input": object{"subject": "Second task"}},
			object{"type": "tool_use", "id": "tu2", "name": "TaskUpdate", "input": object{"taskId": "2", "addBlockedBy": []any{"1"}}},
			object{"type": "tool_use", "id": "wf1", "name": "Workflow", "input": object{"script": testWorkflowScript}},
		),
		claudeRec("user", ts(2), object{"role": "user", "content": []any{
			object{"type": "tool_result", "tool_use_id": "t1", "content": "Task #1 created"},
			object{"type": "tool_result", "tool_use_id": "t2", "content": "Task #2 created"},
			object{"type": "tool_result", "tool_use_id": "tu2", "content": "Updated task #2"},
		}}, nil),
		claudeRec("user", ts(2), object{"role": "user", "content": []any{
			object{"type": "tool_result", "tool_use_id": "wf1", "content": "launched"},
		}}, object{"toolUseResult": object{"taskId": "tw1", "runId": runID}}),
		claudeAssistant(ts(3), "end_turn", object{"type": "text", "text": "dispatched"}),
	)
	appendFile(t, filepath.Join(wfDir, "journal.jsonl"),
		`{"type":"launched"}`+"\n"+`{"type":"started","key":"v2:k1","agentId":"wfa1","label":"facts:check","phase":"Facts"}`+"\n")
	appendFile(t, filepath.Join(wfDir, "agent-wfa1.jsonl"),
		jsonLine(t, object{"type": "user", "isSidechain": true, "agentId": "wfa1", "timestamp": ts(4), "uuid": "wu", "message": object{"role": "user", "content": "check"}}))

	var tails ManualTails
	t.Cleanup(tails.Close)
	ms := ManualSession{Engine: "claude", ID: "s", Transcript: path}
	if initSnap := waitManual(t, &tails, ms); len(initSnap.Workflows) != 1 || len(initSnap.Workflows[0].Phases) == 0 {
		t.Fatalf("unexpected initial snapshot: workflows=%+v", initSnap.Workflows)
	}
	// Populate base.Tasks with BlockedBy and Entries to exercise snapshot() in-place slice cloning.
	key := ms.Engine + "\x00" + ms.Transcript
	tails.mu.Lock()
	tails.tails[key].claude.base.Tasks = []model.Task{
		{ID: "1", Title: "First task", Status: model.Pending},
		{ID: "2", Title: "Second task", Status: model.Pending, BlockedBy: []string{"1"}, Entries: []model.Entry{{Role: "assistant", Text: "initial entry"}}},
	}
	tails.mu.Unlock()

	snap1, ok := tails.Snapshot(ms)
	if !ok || len(snap1.Tasks) != 2 || len(snap1.Tasks[1].BlockedBy) != 1 || len(snap1.Tasks[1].Entries) != 1 || len(snap1.Workflows) != 1 || len(snap1.Workflows[0].Phases) == 0 {
		t.Fatalf("unexpected snapshot after task seed: ok=%v tasks=%+v workflows=%+v", ok, snap1.Tasks, snap1.Workflows)
	}
	origBlockedBy := snap1.Tasks[1].BlockedBy[0]
	origEntryText := snap1.Tasks[1].Entries[0].Text
	origPhase := snap1.Workflows[0].Phases[0]
	origAgentName := snap1.Agents[0].Name

	// Mutate every slice/field in snap1; next snapshot must remain pristine.
	snap1.Agents[0].Name = "CORRUPTED"
	snap1.Tasks[1].BlockedBy[0] = "999"
	snap1.Tasks[1].Entries[0].Text = "CORRUPTED"
	snap1.Workflows[0].Phases[0] = "CORRUPTED"

	snap2, ok := tails.Snapshot(ms)
	if !ok {
		t.Fatal("second snapshot failed")
	}
	if snap2.Agents[0].Name != origAgentName {
		t.Fatalf("agent name leaked mutation: got %q, want %q", snap2.Agents[0].Name, origAgentName)
	}
	if len(snap2.Tasks) != 2 || len(snap2.Tasks[1].BlockedBy) != 1 || snap2.Tasks[1].BlockedBy[0] != origBlockedBy {
		t.Fatalf("task BlockedBy leaked mutation: %+v", snap2.Tasks)
	}
	if len(snap2.Tasks[1].Entries) != 1 || snap2.Tasks[1].Entries[0].Text != origEntryText {
		t.Fatalf("task Entries leaked mutation: %+v", snap2.Tasks[1].Entries)
	}
	if len(snap2.Workflows) != 1 || len(snap2.Workflows[0].Phases) == 0 || snap2.Workflows[0].Phases[0] != origPhase {
		t.Fatalf("workflow Phases leaked mutation: %+v", snap2.Workflows)
	}

	// Removing subagents dir clears cached wfRootMod/wfRunIDs while still settling known runs.
	if err := os.RemoveAll(filepath.Join(session, "subagents")); err != nil {
		t.Fatal(err)
	}
	snap3, ok := tails.Snapshot(ms)
	if !ok || len(snap3.Workflows) != 1 || snap3.Workflows[0].ID != runID {
		t.Fatalf("after subDir deletion: ok=%v workflows=%+v", ok, snap3.Workflows)
	}

	// Codex snapshot isolation and default clipped name.
	codexPath := filepath.Join(dir, "rollout-iso.jsonl")
	longID := "019a0000-0000-7000-8000-000000000099"
	writeLines(t, codexPath,
		codexMeta(longID, "", ""),
		native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1),
	)
	cs := ManualSession{Engine: "codex", ID: longID, Transcript: codexPath}
	csnap1 := waitManual(t, &tails, cs)
	if len(csnap1.Agents) != 1 || csnap1.Agents[0].Name == "" {
		t.Fatalf("codex snap1 = %+v", csnap1.Agents)
	}
	origCodexName := csnap1.Agents[0].Name
	csnap1.Agents[0].Name = "CORRUPTED"
	csnap2, ok := tails.Snapshot(cs)
	if !ok || len(csnap2.Agents) != 1 || csnap2.Agents[0].Name != origCodexName {
		t.Fatalf("codex snapshot leaked mutation: ok=%v agents=%+v", ok, csnap2.Agents)
	}
}

func TestManualTailsReadsNoSubagentDirWorkflowSummary(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	session := filepath.Join(dir, "s")
	runID := "wf_nosub_1"
	ts := func(sec int) string { return time.Date(2026, 11, 6, 9, 30, sec, 0, time.UTC).Format(time.RFC3339) }

	writeLines(t, path,
		claudePrompt(ts(0), "run no-subagent workflow"),
		claudeAssistant(ts(1), "tool_use", object{"type": "tool_use", "id": "wf1", "name": "Workflow", "input": object{"script": testWorkflowScript}}),
		claudeRec("user", ts(2), object{"role": "user", "content": []any{
			object{"type": "tool_result", "tool_use_id": "wf1", "content": "Workflow launched. Run ID: " + runID},
		}}, object{"toolUseResult": object{"taskId": "tw1", "runId": runID}}),
		claudeAssistant(ts(3), "end_turn", object{"type": "text", "text": "started"}),
	)
	// No subagents/ directory exists at all — only workflows/<runID>.json.
	appendFile(t, filepath.Join(session, "workflows", runID+".json"),
		jsonLine(t, object{"runId": runID, "workflowName": "empty-trace-analyzability", "status": "failed", "taskId": "tw1"}))

	var tails ManualTails
	t.Cleanup(tails.Close)
	ms := ManualSession{Engine: "claude", ID: "s", Transcript: path}
	snap := waitManual(t, &tails, ms)
	if len(snap.Workflows) != 1 || snap.Workflows[0].ID != runID || snap.Workflows[0].Status != "failed" {
		t.Fatalf("no-subagent-dir manual workflow = %+v, want failed", snap.Workflows)
	}
}

type panicReader struct{}

func (panicReader) Read([]byte) (int, error) {
	panic("injected manual reader panic")
}

func TestManualTailsPanicSafety(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	ts := func(sec int) string { return time.Date(2026, 11, 6, 10, 0, sec, 0, time.UTC).Format(time.RFC3339) }
	writeLines(t, path, claudePrompt(ts(0), "hi"), claudeText(ts(1)))

	var tails ManualTails
	t.Cleanup(tails.Close)
	ms := ManualSession{Engine: "claude", ID: "s", Transcript: path}
	if snap := waitManual(t, &tails, ms); len(snap.Agents) != 1 {
		t.Fatalf("cold snapshot failed: %+v", snap.Agents)
	}

	// Trigger a panic on the next synchronous warm read; it must propagate and
	// release tail.loading/tail.cancel cleanly.
	appendFile(t, path, jsonLine(t, claudePrompt(ts(2), "next")))
	tails.reader = func(context.Context, *os.File) io.Reader { return panicReader{} }
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
			}
		}()
		tails.Snapshot(ms)
	}()
	if !panicked {
		t.Fatal("expected reader panic to propagate")
	}

	// Restore normal reader; subsequent Snapshot must not stay stuck in loading=true.
	tails.reader = nil
	snap, ok := tails.Snapshot(ms)
	if !ok || len(snap.Agents) != 1 || snap.Agents[0].Status != model.Active {
		t.Fatalf("snapshot after recovered panic: ok=%v agents=%+v", ok, snap.Agents)
	}
}

func TestManualTailsManySubagents(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	session := filepath.Join(dir, "s")
	subDir := filepath.Join(session, "subagents")
	ts := func(sec int) string { return time.Date(2026, 11, 6, 11, 0, sec, 0, time.UTC).Format(time.RFC3339) }

	writeLines(t, path, claudePrompt(ts(0), "fan out"), claudeAssistant(ts(1), "end_turn", object{"type": "text", "text": "ok"}))
	const numSubs = 55
	for i := range numSubs {
		id := fmt.Sprintf("sub-%03d", i)
		appendFile(t, filepath.Join(subDir, "agent-"+id+".jsonl"),
			jsonLine(t, object{"type": "user", "isSidechain": true, "agentId": id, "timestamp": ts(2 + i), "uuid": "u-" + id, "message": object{"role": "user", "content": "work"}}))
		appendFile(t, filepath.Join(subDir, "agent-"+id+".meta.json"),
			fmt.Sprintf(`{"description":"Worker %03d","agentType":"explorer"}`, i))
	}

	var tails ManualTails
	t.Cleanup(tails.Close)
	ms := ManualSession{Engine: "claude", ID: "s", Transcript: path}
	snap := waitManual(t, &tails, ms)
	if len(snap.Agents) != numSubs+1 {
		t.Fatalf("got %d agents, want %d", len(snap.Agents), numSubs+1)
	}
	for i := range numSubs {
		id := fmt.Sprintf("sub-%03d", i)
		a := agentOf(snap, id)
		if a == nil || a.Name != fmt.Sprintf("Worker %03d", i) || a.Kind != "explorer" {
			t.Fatalf("subagent %s = %+v", id, a)
		}
	}

	// Warm incremental poll with all 55 subagents remains consistent.
	snap2, ok := tails.Snapshot(ms)
	if !ok || len(snap2.Agents) != numSubs+1 {
		t.Fatalf("warm poll got ok=%v agents=%d", ok, len(snap2.Agents))
	}
}
