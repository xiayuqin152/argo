package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// The script, tool result, journal, agent meta and run summary below follow
// Claude Code 2.1.289's Workflow files (shapes read from 39 local runs:
// journal types launched/started/result/failed, summary status
// completed/killed, agent states done/error/progress/start).
const testWorkflowScript = "export const meta = {\n  name: 'empty-trace-analyzability',\n  description: 'Analyze the trace',\n  phases: [\n    { title: 'Facts', detail: 'chains' },\n    { title: \"Simulate\", detail: 'python' },\n  ],\n}\nconst x = await agent('...')\n"

func jsonLine(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

func appendFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

func agentOf(s model.Snapshot, id string) *model.Agent {
	for i := range s.Agents {
		if s.Agents[i].ID == id {
			return &s.Agents[i]
		}
	}
	return nil
}

// FT99-01: a Workflow run's agents are members of the lead, named by their
// label and grouped by run and phase; the run shows its phase and progress
// from the journal while it runs and its summary once it ends; a killed run
// stops its unfinished agents without failing them.
func TestClaudeWorkflowMembers(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	session := filepath.Join(dir, "s")
	run := "wf_e1151ee4-ca5"
	wfDir := filepath.Join(session, "subagents", "workflows", run)
	at := func(sec int) string { return time.Date(2026, 11, 6, 3, 0, sec, 0, time.UTC).Format(time.RFC3339) }
	m := model.Manifest{Version: 1, ID: "wf-run", Created: time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC), RootSessionID: "s", Transcript: path, Profile: model.Profile{Engine: "claude", Command: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	appendFile(t, path, jsonLine(t, claudePrompt(at(0), "分析空候选"))+
		jsonLine(t, claudeAssistant(at(1), "tool_use", object{"type": "tool_use", "id": "wf1", "name": "Workflow", "input": object{"script": testWorkflowScript}}))+
		jsonLine(t, claudeRec("user", at(2), object{"role": "user", "content": []any{object{"type": "tool_result", "tool_use_id": "wf1",
			"content": "Workflow launched in background. Task ID: w9ik\nSummary: Analyze the trace\nTranscript dir: " + wfDir + "\nRun ID: " + run + "\n"}}}, nil))+
		jsonLine(t, claudeAssistant(at(3), "end_turn", object{"type": "text", "text": "工作流已在后台运行"})))
	agentRecords := func(id, reply string, sec int) string {
		return jsonLine(t, object{"type": "user", "isSidechain": true, "agentId": id, "timestamp": at(sec), "uuid": id + "u", "message": object{"role": "user", "content": "[Workflow harness — computed task] 查链路"}}) +
			jsonLine(t, object{"type": "assistant", "isSidechain": true, "agentId": id, "timestamp": at(sec + 1), "uuid": id + "a", "message": object{"id": id + "m", "role": "assistant", "stop_reason": "end_turn", "content": []any{object{"type": "text", "text": reply}}}})
	}
	appendFile(t, filepath.Join(wfDir, "agent-a1.jsonl"), agentRecords("a1", "链路结论", 4))
	appendFile(t, filepath.Join(wfDir, "agent-a1.meta.json"), `{"agentType":"workflow-subagent","description":"facts:dynamic-chain","workflowPhase":"Facts","spawnDepth":1}`)
	appendFile(t, filepath.Join(wfDir, "journal.jsonl"), `{"type":"launched"}`+"\n"+
		`{"type":"started","key":"v2:k1","agentId":"a1","label":"facts:dynamic-chain","phase":"Facts"}`+"\n"+
		`{"type":"result","key":"v2:k1","agentId":"a1","result":{"ok":true}}`+"\n"+
		`{"type":"started","key":"v2:k2","agentId":"a2","label":"sim:python","phase":"Simulate"}`+"\n"+
		`{"type":"started","key":"v2:k3","agentId":"a3","label":"facts:scale","phase":"Facts"}`+"\n"+
		`{"type":"result","key":"v2:k3","agentId":"a3","result":{"findings":["规模 1e6"]}}`+"\n")
	// a3 returns structured output: no closing text.
	appendFile(t, filepath.Join(wfDir, "agent-a3.jsonl"), jsonLine(t, object{"type": "user", "isSidechain": true, "agentId": "a3", "timestamp": at(6), "uuid": "a3u", "message": object{"role": "user", "content": "查规模"}}))
	appendFile(t, filepath.Join(wfDir, "agent-a2.jsonl"), jsonLine(t, object{"type": "assistant", "isSidechain": true, "agentId": "a2", "timestamp": at(9), "uuid": "a2a",
		"message": object{"id": "a2m", "role": "assistant", "stop_reason": "tool_use", "content": []any{object{"type": "tool_use", "id": "b1", "name": "Bash", "input": object{"command": "python sim.py"}}}}}))
	// A top-level subagent of the same session is still read.
	appendFile(t, filepath.Join(session, "subagents", "agent-plain.jsonl"), agentRecords("plain", "普通子 Agent", 5))

	s := Load(m)
	if lead := s.Agents[0]; lead.Activity != "工作流 empty-trace-analyzability" {
		t.Fatalf("lead activity = %q", lead.Activity)
	}
	if len(s.Workflows) != 1 {
		t.Fatalf("workflows = %+v", s.Workflows)
	}
	w := s.Workflows[0]
	if w.ID != run || w.Name != "empty-trace-analyzability" || w.Status != model.WorkflowRunning || strings.Join(w.Phases, "|") != "Facts|Simulate" || w.Phase != 2 || w.Agents != 3 || w.Done != 2 || w.Failed != 0 {
		t.Fatalf("running workflow = %+v", w)
	}
	a1, a2, plain := agentOf(s, "a1"), agentOf(s, "a2"), agentOf(s, "plain")
	if a1 == nil || a2 == nil || plain == nil {
		t.Fatalf("members: %+v", s.Agents)
	}
	if a1.Name != "facts:dynamic-chain" || a1.Workflow != run || a1.Phase != "Facts" || a1.ParentID != s.Agents[0].ID || a1.Status != model.Complete || a1.Reply != "链路结论" {
		t.Fatalf("finished workflow agent = %+v", *a1)
	}
	if a3 := agentOf(s, "a3"); a3 == nil || a3.Status != model.Complete || !strings.Contains(a3.Reply, `"findings"`) || !strings.Contains(a3.Reply, "规模 1e6") {
		t.Fatalf("structured result = %+v", a3)
	}
	if a2.Name != "sim:python" || a2.Phase != "Simulate" || a2.Status != model.Active {
		t.Fatalf("running workflow agent = %s %s %s", a2.Name, a2.Phase, a2.Status)
	}
	if plain.Workflow != "" || plain.Status == model.Unknown {
		t.Fatalf("plain subagent = %+v", *plain)
	}

	// The CLI exits before the run wrote a summary: the run is stopped.
	exited := time.Date(2026, 11, 6, 3, 1, 0, 0, time.UTC)
	if err := store.Write(m.ID, "runtime.json", model.Runtime{Exited: &exited}); err != nil {
		t.Fatal(err)
	}
	if s := Load(m); s.Workflows[0].Status != model.WorkflowStopped || agentOf(s, "a2").Status != model.Stopped {
		t.Fatalf("after the CLI exited: %+v, a2 %s", s.Workflows[0], agentOf(s, "a2").Status)
	}
	dir2, _ := store.Dir(m.ID)
	if err := os.Remove(filepath.Join(dir2, "runtime.json")); err != nil {
		t.Fatal(err)
	}

	// The run is killed: its summary appears; the running agent stops.
	appendFile(t, filepath.Join(session, "workflows", run+".json"), jsonLine(t, object{"runId": run, "workflowName": "empty-trace-analyzability", "status": "killed",
		"phases": []any{object{"title": "Facts"}, object{"title": "Simulate"}}, "agentCount": 2,
		"workflowProgress": []any{object{"type": "workflow_phase", "index": 1, "title": "Facts"}, object{"type": "workflow_phase", "index": 2, "title": "Simulate"},
			object{"type": "workflow_agent", "label": "facts:dynamic-chain", "phaseIndex": 1, "phaseTitle": "Facts", "agentId": "a1", "state": "done"},
			object{"type": "workflow_agent", "label": "sim:python", "phaseIndex": 2, "phaseTitle": "Simulate", "agentId": "a2", "state": "progress"}}}))
	s = Load(m)
	w = s.Workflows[0]
	if w.Status != model.WorkflowKilled || w.Done != 2 || w.Failed != 0 {
		t.Fatalf("killed workflow = %+v", w)
	}
	if a2 := agentOf(s, "a2"); a2.Status != model.Stopped {
		t.Fatalf("a killed run's running agent = %s, want stopped", a2.Status)
	}
}

// The meta literal of a Workflow script: name and phase titles in any quote
// style; a script without one falls back to the call's description.
func TestWorkflowMeta(t *testing.T) {
	t.Parallel()
	name, phases := workflowMeta(testWorkflowScript)
	if name != "empty-trace-analyzability" || strings.Join(phases, "|") != "Facts|Simulate" {
		t.Fatalf("meta = %q %q", name, phases)
	}
	if name, phases := workflowMeta("const x = 1"); name != "" || phases != nil {
		t.Fatalf("no meta = %q %q", name, phases)
	}
	for _, c := range []struct {
		in   object
		want string
	}{
		{object{"script": testWorkflowScript}, "工作流 empty-trace-analyzability"},
		{object{"script": "x", "description": "一个很长很长很长很长很长很长的工作流描述文字"}, "工作流 一个很长很长很长很长很长很长的工作流描述"},
		{object{}, "工作流"},
	} {
		if got := claudeToolActivity("Workflow", c.in); got != c.want {
			t.Errorf("activity(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestClaudeWorkflowStructuredResultQueueOpAndTaskStop(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if !untimedTools["Workflow"] {
		t.Fatal("Workflow must be in untimedTools")
	}

	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "flow.mjs")
	if err := os.WriteFile(scriptPath, []byte(testWorkflowScript), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "s.jsonl")
	session := filepath.Join(dir, "s")
	run1 := "wf_struct_1"
	run2 := "wf_struct_2"
	at := func(sec int) string { return time.Date(2026, 11, 6, 4, 0, sec, 0, time.UTC).Format(time.RFC3339) }
	m := model.Manifest{Version: 1, ID: "wf-struct-run", Created: time.Date(2026, 11, 6, 3, 0, 0, 0, time.UTC), RootSessionID: "s", Transcript: path, Profile: model.Profile{Engine: "claude", Command: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}

	// Launch workflow 1 via structured toolUseResult (no Run ID in text),
	// launch async subagent "sub-1", launch background Monitor "mon-1",
	// and launch workflow 2 to be killed via TaskStop.
	appendFile(t, path,
		jsonLine(t, claudePrompt(at(0), "run everything"))+
			jsonLine(t, claudeAssistant(at(1), "tool_use",
				object{"type": "tool_use", "id": "wf1", "name": "Workflow", "input": object{}},
				object{"type": "tool_use", "id": "ag1", "name": "Agent", "input": object{"description": "async worker", "prompt": "work"}},
				object{"type": "tool_use", "id": "mon1", "name": "Monitor", "input": object{"description": "watch logs"}},
				object{"type": "tool_use", "id": "wf2", "name": "Workflow", "input": object{"script": testWorkflowScript}},
			))+
			jsonLine(t, claudeRec("user", at(2), object{"role": "user", "content": []any{
				object{"type": "tool_result", "tool_use_id": "wf1", "content": "launched"},
			}}, object{"toolUseResult": object{"taskId": "twf1", "runId": run1, "workflowName": "from-result", "summary": "struct summary", "scriptPath": scriptPath}}))+
			jsonLine(t, claudeRec("user", at(3), object{"role": "user", "content": []any{
				object{"type": "tool_result", "tool_use_id": "ag1", "content": "launched"},
			}}, object{"toolUseResult": object{"agentId": "sub-1", "status": "async_launched"}}))+
			jsonLine(t, claudeRec("user", at(4), object{"role": "user", "content": []any{
				object{"type": "tool_result", "tool_use_id": "mon1", "content": "monitoring"},
			}}, object{"toolUseResult": object{"backgroundTaskId": "mon-task-1"}}))+
			jsonLine(t, claudeRec("user", at(5), object{"role": "user", "content": []any{
				object{"type": "tool_result", "tool_use_id": "wf2", "content": "launched"},
			}}, object{"toolUseResult": object{"taskId": "twf2", "runId": run2, "workflowName": "kill-me"}}))+
			jsonLine(t, claudeAssistant(at(6), "end_turn", object{"type": "text", "text": "all launched"})))

	// Subagent meta.json populates Name, Kind, ParentID, Model when present.
	subDir := filepath.Join(session, "subagents")
	appendFile(t, filepath.Join(subDir, "agent-sub-2.jsonl"),
		jsonLine(t, object{"type": "user", "isSidechain": true, "agentId": "sub-2", "timestamp": at(6), "uuid": "s2u", "message": object{"role": "user", "content": "child task"}}))
	appendFile(t, filepath.Join(subDir, "agent-sub-2.meta.json"),
		`{"description":"Meta Child","agentType":"researcher","parentAgentId":"sub-1","spawnDepth":2,"model":"claude-sonnet-4-6"}`)

	// Workflow 1 agent hit an intermediate end_turn while journal state is still "started".
	wf1Dir := filepath.Join(session, "subagents", "workflows", run1)
	appendFile(t, filepath.Join(wf1Dir, "journal.jsonl"),
		`{"type":"launched"}`+"\n"+
			`{"type":"started","key":"v2:k1","agentId":"wa1","label":"phase-1-worker","phase":"Facts"}`+"\n")
	appendFile(t, filepath.Join(wf1Dir, "agent-wa1.jsonl"),
		jsonLine(t, object{"type": "user", "isSidechain": true, "agentId": "wa1", "timestamp": at(5), "uuid": "wa1u", "message": object{"role": "user", "content": "go"}})+
			jsonLine(t, object{"type": "assistant", "isSidechain": true, "agentId": "wa1", "timestamp": at(6), "uuid": "wa1a", "message": object{"id": "wa1m", "role": "assistant", "stop_reason": "end_turn", "content": []any{object{"type": "text", "text": "intermediate"}}}}))

	s := Load(m)
	if len(s.Workflows) != 2 {
		t.Fatalf("workflows = %+v", s.Workflows)
	}
	if s.Workflows[0].ID != run1 || s.Workflows[0].Name != "empty-trace-analyzability" || s.Workflows[0].Status != model.WorkflowRunning || s.Workflows[0].Updated.IsZero() {
		t.Fatalf("workflow 1 = %+v", s.Workflows[0])
	}
	if s.Workflows[1].ID != run2 || s.Workflows[1].Status != model.WorkflowRunning {
		t.Fatalf("workflow 2 = %+v", s.Workflows[1])
	}
	if wa1 := agentOf(s, "wa1"); wa1 == nil || wa1.Status != model.Active {
		t.Fatalf("started workflow agent with intermediate end_turn must stay Active: %+v", wa1)
	}
	if sub2 := agentOf(s, "sub-2"); sub2 == nil || sub2.Name != "Meta Child" || sub2.Kind != "researcher" || sub2.ParentID != "sub-1" || sub2.Usage.Model != "claude-sonnet-4-6" {
		t.Fatalf("sub-2 meta = %+v", sub2)
	}
	if _, ok := s.Agents[0].Background["mon-task-1"]; !ok {
		t.Fatalf("Monitor backgroundTaskId not captured: %+v", s.Agents[0].Background)
	}

	// queue-operation(enqueue) settles tracked workflow, async subagent, and
	// parent background task, while ignoring unmatched subagent b* bash task.
	appendFile(t, path,
		jsonLine(t, object{"type": "queue-operation", "operation": "enqueue", "timestamp": at(10), "content": "<task-notification><task-id>b999</task-id><status>completed</status></task-notification>"})+
			jsonLine(t, object{"type": "queue-operation", "operation": "enqueue", "timestamp": at(11), "content": "<task-notification><task-id>twf1</task-id><status>completed</status></task-notification>"})+
			jsonLine(t, object{"type": "queue-operation", "operation": "enqueue", "timestamp": at(12), "content": "<task-notification><task-id>sub-1</task-id><status>completed</status></task-notification>"})+
			jsonLine(t, object{"type": "queue-operation", "operation": "enqueue", "timestamp": at(13), "content": "<task-notification><task-id>mon-task-1</task-id><status>completed</status></task-notification>"})+
			jsonLine(t, object{"type": "queue-operation", "operation": "dequeue", "timestamp": at(14), "content": "<task-notification><task-id>twf2</task-id><status>completed</status></task-notification>"}))

	s = Load(m)
	if agentOf(s, "b999") != nil {
		t.Fatalf("unmatched subagent bash notification created an agent: %+v", s.Agents)
	}
	if s.Workflows[0].Status != model.WorkflowCompleted {
		t.Fatalf("workflow 1 after enqueue = %+v, want completed", s.Workflows[0])
	}
	if wa1 := agentOf(s, "wa1"); wa1 == nil || wa1.Status != model.Complete {
		t.Fatalf("unfinished member of completed workflow must settle to complete: %+v", wa1)
	}
	if s.Workflows[1].Status != model.WorkflowRunning {
		t.Fatalf("dequeue must not settle workflow 2: %+v", s.Workflows[1])
	}
	if sub1 := agentOf(s, "sub-1"); sub1 == nil || sub1.Status != model.Complete {
		t.Fatalf("sub-1 after enqueue = %+v, want complete", sub1)
	}
	if len(s.Agents[0].Background) != 0 {
		t.Fatalf("mon-task-1 not settled by enqueue: %+v", s.Agents[0].Background)
	}

	// TaskStop kills workflow 2 (by task_id in toolUseResult) and stops async subagent sub-3.
	appendFile(t, path,
		jsonLine(t, claudeAssistant(at(20), "tool_use",
			object{"type": "tool_use", "id": "ag3", "name": "Agent", "input": object{"description": "stop me"}},
			object{"type": "tool_use", "id": "stop-wf2", "name": "TaskStop", "input": object{}},
		))+
			jsonLine(t, claudeRec("user", at(21), object{"role": "user", "content": []any{
				object{"type": "tool_result", "tool_use_id": "ag3", "content": "launched"},
			}}, object{"toolUseResult": object{"agentId": "sub-3", "status": "async_launched"}}))+
			jsonLine(t, claudeRec("user", at(22), object{"role": "user", "content": []any{
				object{"type": "tool_result", "tool_use_id": "stop-wf2", "content": "stopped"},
			}}, object{"toolUseResult": object{"task_id": "twf2"}}))+
			jsonLine(t, claudeAssistant(at(23), "tool_use",
				object{"type": "tool_use", "id": "stop-sub3", "name": "TaskStop", "input": object{"task_id": "sub-3"}},
			))+
			jsonLine(t, claudeRec("user", at(24), object{"role": "user", "content": []any{
				object{"type": "tool_result", "tool_use_id": "stop-sub3", "content": "stopped"},
			}}, object{"toolUseResult": object{"task_id": "sub-3"}})))

	s = Load(m)
	if s.Workflows[1].Status != model.WorkflowKilled {
		t.Fatalf("workflow 2 after TaskStop = %+v, want killed", s.Workflows[1])
	}
	if sub3 := agentOf(s, "sub-3"); sub3 == nil || sub3.Status != model.Stopped {
		t.Fatalf("sub-3 after TaskStop = %+v, want stopped", sub3)
	}
}

func TestSettleBeforeLaunchSettlesWorkflows(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 11, 6, 5, 0, 0, 0, time.UTC)
	launched := t0.Add(10 * time.Minute)
	snap := model.Snapshot{
		Agents: []model.Agent{{ID: "lead", Status: model.Done, StatusAt: t0}},
		Workflows: []model.Workflow{
			{ID: "wf_old", Status: model.WorkflowRunning, Started: t0, Updated: t0.Add(5 * time.Minute)},
			{ID: "wf_live", Status: model.WorkflowRunning, Started: launched.Add(time.Second), Updated: launched.Add(2 * time.Second)},
			{ID: "wf_done", Status: model.WorkflowCompleted, Started: t0, Updated: t0.Add(time.Minute)},
		},
	}
	settleBeforeLaunch(&snap, launched)
	if snap.Workflows[0].Status != model.WorkflowStopped {
		t.Fatalf("pre-launch running workflow = %s, want stopped", snap.Workflows[0].Status)
	}
	if snap.Workflows[1].Status != model.WorkflowRunning {
		t.Fatalf("post-launch running workflow = %s, want running", snap.Workflows[1].Status)
	}
	if snap.Workflows[2].Status != model.WorkflowCompleted {
		t.Fatalf("completed workflow = %s, want completed", snap.Workflows[2].Status)
	}
}

func TestReconcileBackgroundKeepsMonitorAndLocalBash(t *testing.T) {
	t.Parallel()
	f := newClaudeFile("")
	now := time.Date(2026, 11, 6, 5, 0, 0, 0, time.UTC)
	a := model.Agent{}
	tasks := []HookBackgroundTask{
		{ID: "b1", Type: "local_bash", Status: "running", Description: "go test"},
		{ID: "m1", Type: "monitor", Status: "running", Description: "tail logs"},
		{ID: "s1", Type: "subagent", Status: "running", Description: "worker"},
		{ID: "w1", Type: "local_workflow", Status: "running", Description: "wf"},
	}
	f.reconcileBackground(&a, []HookEvent{{Event: "Stop", Received: now, Background: &tasks}})
	if len(a.Background) != 2 || a.Background["b1"].Description != "go test" || a.Background["m1"].Description != "tail logs" {
		t.Fatalf("reconcileBackground = %+v, want local_bash + monitor only", a.Background)
	}
}

func TestPreLaunchCrashedWorkflowWithoutCallAtUsesDiskModTime(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	session := filepath.Join(dir, "s")
	runID := "wf_disk_orphan"
	wfDir := filepath.Join(session, "subagents", "workflows", runID)
	diskTime := time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC)
	launched := time.Date(2026, 11, 6, 3, 0, 0, 0, time.UTC)

	m := model.Manifest{Version: 1, ID: "wf-disk-orphan", Created: launched, RootSessionID: "s", Transcript: path, Profile: model.Profile{Engine: "claude", Command: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(m.ID, "runtime.json", model.Runtime{Started: launched}); err != nil {
		t.Fatal(err)
	}
	// Main transcript has no Workflow tool call for wf_disk_orphan (e.g. compacted/missing).
	appendFile(t, path, jsonLine(t, claudePrompt(launched.Add(time.Second).Format(time.RFC3339), "hi"))+
		jsonLine(t, claudeAssistant(launched.Add(2*time.Second).Format(time.RFC3339), "end_turn", object{"type": "text", "text": "hello"})))
	journalPath := filepath.Join(wfDir, "journal.jsonl")
	agentPath := filepath.Join(wfDir, "agent-wa1.jsonl")
	appendFile(t, journalPath, `{"type":"launched"}`+"\n"+`{"type":"started","key":"v2:k1","agentId":"wa1","label":"orphan-worker","phase":"Facts"}`+"\n")
	appendFile(t, agentPath, jsonLine(t, object{"type": "assistant", "isSidechain": true, "agentId": "wa1", "timestamp": diskTime.Format(time.RFC3339), "uuid": "wa1a",
		"message": object{"id": "wa1m", "role": "assistant", "stop_reason": "tool_use", "content": []any{object{"type": "tool_use", "id": "b1", "name": "Bash", "input": object{"command": "sleep 60"}}}}}))
	for _, p := range []string{journalPath, agentPath, wfDir} {
		if err := os.Chtimes(p, diskTime, diskTime); err != nil {
			t.Fatal(err)
		}
	}

	s := Load(m)
	if len(s.Workflows) != 1 {
		t.Fatalf("workflows = %+v", s.Workflows)
	}
	w := s.Workflows[0]
	if !w.Started.Equal(diskTime) {
		t.Fatalf("orphan workflow Started = %v, want disk mtime %v", w.Started, diskTime)
	}
	if w.Status != model.WorkflowStopped {
		t.Fatalf("pre-launch orphan workflow status = %s, want stopped", w.Status)
	}
	if wa1 := agentOf(s, "wa1"); wa1 == nil || wa1.Status != model.Stopped {
		t.Fatalf("pre-launch orphan workflow member = %+v, want stopped", wa1)
	}
}

func TestManagedWorkflowReconcilesAgainstStopHookBackgroundTasks(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	session := filepath.Join(dir, "s")
	runID := "wf_stop_reconcile"
	wfDir := filepath.Join(session, "subagents", "workflows", runID)
	t0 := time.Date(2026, 11, 6, 4, 0, 0, 0, time.UTC)
	at := func(sec int) string { return t0.Add(time.Duration(sec) * time.Second).Format(time.RFC3339) }

	m := model.Manifest{Version: 1, ID: "wf-stop-run", Created: t0.Add(-time.Minute), RootSessionID: "s", Transcript: path, Profile: model.Profile{Engine: "claude", Command: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	appendFile(t, path,
		jsonLine(t, claudePrompt(at(0), "run wf"))+
			jsonLine(t, claudeAssistant(at(1), "tool_use", object{"type": "tool_use", "id": "wf1", "name": "Workflow", "input": object{"script": testWorkflowScript}}))+
			jsonLine(t, claudeRec("user", at(2), object{"role": "user", "content": []any{
				object{"type": "tool_result", "tool_use_id": "wf1", "content": "launched"},
			}}, object{"toolUseResult": object{"taskId": "twf1", "runId": runID}}))+
			jsonLine(t, claudeAssistant(at(3), "end_turn", object{"type": "text", "text": "running"})))
	appendFile(t, filepath.Join(wfDir, "journal.jsonl"),
		`{"type":"launched"}`+"\n"+`{"type":"started","key":"v2:k1","agentId":"wa1","label":"worker","phase":"Facts"}`+"\n")
	appendFile(t, filepath.Join(wfDir, "agent-wa1.jsonl"),
		jsonLine(t, object{"type": "assistant", "isSidechain": true, "agentId": "wa1", "timestamp": at(4), "uuid": "wa1a",
			"message": object{"id": "wa1m", "role": "assistant", "stop_reason": "tool_use", "content": []any{object{"type": "tool_use", "id": "b1", "name": "Bash", "input": object{"command": "go test"}}}}}))

	runDir, err := store.Dir(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	eventsPath := filepath.Join(runDir, "events.jsonl")

	// 1. Pre-start Stop hook with empty background_tasks must NOT settle the workflow.
	empty := []HookBackgroundTask{}
	writeEvents := func(evts ...HookEvent) {
		var b strings.Builder
		for _, e := range evts {
			b.WriteString(jsonLine(t, e))
		}
		if err := os.WriteFile(eventsPath, []byte(b.String()), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeEvents(HookEvent{Received: t0, Event: "Stop", Background: &empty})
	s := Load(m)
	if s.Workflows[0].Status != model.WorkflowRunning || agentOf(s, "wa1").Status != model.Active {
		t.Fatalf("pre-start Stop hook settled workflow: %+v / %+v", s.Workflows[0], agentOf(s, "wa1"))
	}

	// 2. Post-start Stop hook without background_tasks (nil, older CLI) must NOT settle.
	writeEvents(HookEvent{Received: t0.Add(10 * time.Second), Event: "Stop"})
	s = Load(m)
	if s.Workflows[0].Status != model.WorkflowRunning || agentOf(s, "wa1").Status != model.Active {
		t.Fatalf("Stop hook without background_tasks settled workflow: %+v / %+v", s.Workflows[0], agentOf(s, "wa1"))
	}

	// 3. Post-start Stop hook listing twf1 as running keeps it Working.
	running := []HookBackgroundTask{{ID: "twf1", Type: "local_workflow", Status: "running"}}
	writeEvents(HookEvent{Received: t0.Add(15 * time.Second), Event: "Stop", Background: &running})
	s = Load(m)
	if s.Workflows[0].Status != model.WorkflowRunning || agentOf(s, "wa1").Status != model.Active {
		t.Fatalf("Stop hook with running twf1 settled workflow: %+v / %+v", s.Workflows[0], agentOf(s, "wa1"))
	}

	// 4. Post-start Stop hook with complete snapshot omitting twf1 settles crashed workflow & member.
	writeEvents(
		HookEvent{Received: t0.Add(15 * time.Second), Event: "Stop", Background: &running},
		HookEvent{Received: t0.Add(30 * time.Second), Event: "Stop", Background: &empty},
	)
	s = Load(m)
	if s.Workflows[0].Status != model.WorkflowStopped {
		t.Fatalf("Stop hook omitting twf1 = %+v, want stopped", s.Workflows[0])
	}
	if wa1 := agentOf(s, "wa1"); wa1 == nil || wa1.Status != model.Stopped {
		t.Fatalf("member after Stop hook omission = %+v, want stopped", wa1)
	}

	// 5. Post-start Stop hook marking twf1 completed settles workflow & unfinished member as completed.
	completed := []HookBackgroundTask{{ID: "twf1", Type: "local_workflow", Status: "completed"}}
	writeEvents(HookEvent{Received: t0.Add(35 * time.Second), Event: "Stop", Background: &completed})
	s = Load(m)
	if s.Workflows[0].Status != model.WorkflowCompleted {
		t.Fatalf("Stop hook completed twf1 = %+v, want completed", s.Workflows[0])
	}
	if wa1 := agentOf(s, "wa1"); wa1 == nil || wa1.Status != model.Complete {
		t.Fatalf("member after Stop hook completed = %+v, want complete", wa1)
	}
}

func TestClaudeSubMetaMissingCacheAndSettledWorkflowCache(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	session := filepath.Join(dir, "s")
	subDir := filepath.Join(session, "subagents")
	subPath := filepath.Join(subDir, "agent-sub1.jsonl")
	t0 := time.Date(2026, 11, 6, 5, 0, 0, 0, time.UTC)
	appendFile(t, subPath, jsonLine(t, object{"type": "user", "isSidechain": true, "agentId": "sub1", "timestamp": t0.Format(time.RFC3339), "uuid": "u1", "message": object{"role": "user", "content": "hi"}}))

	c := newClaudeSession(path, model.Agent{ID: "s", Kind: "claude"}, time.Time{})
	snap := model.Snapshot{Agents: []model.Agent{{ID: "s"}}}
	c.readSub(&snap, "sub1", subPath, t0)
	sub := c.subs["sub1"]
	if sub == nil || !sub.metaMissing || sub.metaRead || !sub.metaDirMod.Equal(t0) {
		t.Fatalf("after first missing meta read: %+v", sub)
	}
	// Write meta.json, then poll with unchanged dirMod: cached ENOENT skips re-open.
	appendFile(t, filepath.Join(subDir, "agent-sub1.meta.json"), `{"description":"Late Meta","agentType":"explorer"}`)
	snap2 := model.Snapshot{Agents: []model.Agent{{ID: "s"}}}
	c.readSub(&snap2, "sub1", subPath, t0)
	if sub.metaRead {
		t.Fatal("missing meta.json was re-read despite unchanged dirMod")
	}
	// Poll with newer dirMod: re-checks and loads meta.json.
	snap3 := model.Snapshot{Agents: []model.Agent{{ID: "s"}}}
	c.readSub(&snap3, "sub1", subPath, t0.Add(time.Second))
	if !sub.metaRead || sub.metaMissing {
		t.Fatalf("meta.json not loaded after dirMod advanced: %+v", sub)
	}
	if a := agentOf(snap3, "sub1"); a == nil || a.Name != "Late Meta" || a.Kind != "explorer" {
		t.Fatalf("sub1 after meta load = %+v", a)
	}

	// Settled workflow with terminal summary uses cached directory/agent state on subsequent polls.
	runID := "wf_settled_cache"
	wfDir := filepath.Join(session, "subagents", "workflows", runID)
	appendFile(t, filepath.Join(wfDir, "journal.jsonl"),
		`{"type":"launched"}`+"\n"+`{"type":"started","key":"v2:k1","agentId":"w1","label":"cached-worker","phase":"Facts"}`+"\n"+`{"type":"result","key":"v2:k1","agentId":"w1","result":{"ok":true}}`+"\n")
	appendFile(t, filepath.Join(wfDir, "agent-w1.jsonl"),
		jsonLine(t, object{"type": "user", "isSidechain": true, "agentId": "w1", "timestamp": t0.Format(time.RFC3339), "uuid": "w1u", "message": object{"role": "user", "content": "run"}}))
	appendFile(t, filepath.Join(session, "workflows", runID+".json"),
		jsonLine(t, object{"runId": runID, "workflowName": "cached-wf", "status": "completed"}))

	s1 := model.Snapshot{Agents: []model.Agent{{ID: "s"}}}
	c.readWorkflows(&s1, session)
	c.settleWorkflows(&s1, nil)
	r := c.runs[runID]
	if r == nil || !r.settled || r.dirMod.IsZero() {
		t.Fatalf("workflow run not marked settled: %+v", r)
	}
	// Second poll with nothing changed still merges the cached workflow and agent.
	s2 := model.Snapshot{Agents: []model.Agent{{ID: "s"}}}
	c.readWorkflows(&s2, session)
	c.settleWorkflows(&s2, nil)
	if len(s2.Workflows) != 1 || s2.Workflows[0].Status != model.WorkflowCompleted {
		t.Fatalf("settled workflow on second poll = %+v", s2.Workflows)
	}
	if a := agentOf(s2, "w1"); a == nil || a.Name != "cached-worker" || a.Status != model.Complete {
		t.Fatalf("settled workflow agent on second poll = %+v", a)
	}
}

func TestClaudeWorkflowLifecycleFailedNoSubagentResumeAndJournalStates(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	session := filepath.Join(dir, "s")
	at := func(sec int) string { return time.Date(2026, 11, 6, 6, 0, sec, 0, time.UTC).Format(time.RFC3339) }
	m := model.Manifest{Version: 1, ID: "wf-life", Created: time.Date(2026, 11, 6, 5, 0, 0, 0, time.UTC), RootSessionID: "s", Transcript: path, Profile: model.Profile{Engine: "claude", Command: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}

	// 1. Failed Workflow tool_result and non-Workflow Read tool_result mentioning
	// "Run ID: wf_phantom" must NOT create workflows.
	// 2. Valid no-subagent-dir workflow wf_nosub starts cleanly and settles via workflows/wf_nosub.json.
	// 3. Valid workflow wf_res starts with taskId t_old, gets killed, then is resumed with taskId t_new.
	appendFile(t, path,
		jsonLine(t, claudePrompt(at(0), "run workflows"))+
			jsonLine(t, claudeAssistant(at(1), "tool_use",
				object{"type": "tool_use", "id": "wf-err", "name": "Workflow", "input": object{"script": testWorkflowScript}},
				object{"type": "tool_use", "id": "read-1", "name": "Read", "input": object{"file_path": "/tmp/log.txt"}},
				object{"type": "tool_use", "id": "wf-nosub", "name": "Workflow", "input": object{"script": testWorkflowScript}},
				object{"type": "tool_use", "id": "wf-res1", "name": "Workflow", "input": object{"script": testWorkflowScript}},
			))+
			jsonLine(t, claudeRec("user", at(2), object{"role": "user", "content": []any{
				object{"type": "tool_result", "tool_use_id": "wf-err", "is_error": true, "content": "SyntaxError\nRun ID: wf_failed_call"},
				object{"type": "tool_result", "tool_use_id": "read-1", "content": "Previous log mentioned Run ID: wf_phantom\n"},
				object{"type": "tool_result", "tool_use_id": "wf-nosub", "content": "Launched\nRun ID: wf_nosub\nTask ID: t_nosub\n"},
				object{"type": "tool_result", "tool_use_id": "wf-res1", "content": "Launched\nRun ID: wf_res\nTask ID: t_old\n"},
			}}, nil)),
	)
	// No subagents/ directory exists yet; wf_nosub writes a failed summary.
	appendFile(t, filepath.Join(session, "workflows", "wf_nosub.json"),
		jsonLine(t, object{"runId": "wf_nosub", "workflowName": "empty-trace-analyzability", "status": "failed", "taskId": "t_nosub", "timestamp": at(5)}))
	// wf_res writes a killed summary for attempt 1.
	wfResDir := filepath.Join(session, "subagents", "workflows", "wf_res")
	appendFile(t, filepath.Join(wfResDir, "journal.jsonl"),
		`{"type":"launched"}`+"\n"+
			`{"type":"started","agentId":"a_abort","label":"aborted-step","phase":"Facts"}`+"\n"+
			`{"type":"aborted","agentId":"a_abort"}`+"\n"+
			`{"type":"started","agentId":"a_live","label":"running-step","phase":"Simulate"}`+"\n")
	appendFile(t, filepath.Join(wfResDir, "agent-a_abort.jsonl"),
		jsonLine(t, object{"type": "user", "isSidechain": true, "agentId": "a_abort", "timestamp": at(3), "uuid": "ab1", "message": object{"role": "user", "content": "go"}}))
	appendFile(t, filepath.Join(wfResDir, "agent-a_live.jsonl"),
		jsonLine(t, object{"type": "user", "isSidechain": true, "agentId": "a_live", "timestamp": at(3), "uuid": "lv1", "message": object{"role": "user", "content": "go"}}))
	appendFile(t, filepath.Join(session, "workflows", "wf_res.json"),
		jsonLine(t, object{"runId": "wf_res", "workflowName": "empty-trace-analyzability", "status": "killed", "taskId": "t_old", "timestamp": at(6),
			"workflowProgress": []any{
				// Summary tries to downgrade terminal journal state "aborted" to "progress": journal must win.
				object{"type": "workflow_agent", "agentId": "a_abort", "state": "progress"},
			}}))

	var loader Loader
	s1 := loader.Load(m)
	if len(s1.Workflows) != 2 {
		t.Fatalf("workflows = %+v, want only wf_nosub and wf_res (no phantom/failed call)", s1.Workflows)
	}
	wfByID := map[string]model.Workflow{}
	for _, w := range s1.Workflows {
		wfByID[w.ID] = w
	}
	if wfByID["wf_nosub"].Status != "failed" {
		t.Fatalf("wf_nosub = %+v, want failed", wfByID["wf_nosub"])
	}
	if wfByID["wf_res"].Status != model.WorkflowKilled {
		t.Fatalf("wf_res attempt 1 = %+v, want killed", wfByID["wf_res"])
	}
	if a := agentOf(s1, "a_abort"); a == nil || a.Status != model.Stopped {
		t.Fatalf("aborted journal agent = %+v, want Stopped", a)
	}
	if a := agentOf(s1, "a_live"); a == nil || a.Status != model.Stopped {
		t.Fatalf("unfinished agent of killed workflow = %+v, want Stopped", a)
	}

	// Late-flushed journal entry after settled summary wakes up settled cache.
	appendFile(t, filepath.Join(wfResDir, "journal.jsonl"),
		`{"type":"skipped","agentId":"a_skip","label":"skipped-step","phase":"Simulate"}`+"\n")
	appendFile(t, filepath.Join(wfResDir, "agent-a_skip.jsonl"),
		jsonLine(t, object{"type": "user", "isSidechain": true, "agentId": "a_skip", "timestamp": at(7), "uuid": "sk1", "message": object{"role": "user", "content": "skip"}}))
	sLate, _ := loader.Refresh(m)
	if a := agentOf(sLate, "a_skip"); a == nil || a.Status != model.Stopped {
		t.Fatalf("late-flushed skipped agent = %+v, want Stopped", a)
	}

	// Warm resume wf_res with a new Task ID (t_new): stale summary (t_old) must be
	// ignored, and a delayed notification for t_old must NOT kill the resumed run.
	appendFile(t, path,
		jsonLine(t, claudeAssistant(at(10), "tool_use",
			object{"type": "tool_use", "id": "wf-res2", "name": "Workflow", "input": object{"resume": "wf_res"}},
		))+
			jsonLine(t, claudeRec("user", at(11), object{"role": "user", "content": []any{
				object{"type": "tool_result", "tool_use_id": "wf-res2", "content": "Resumed\nRun ID: wf_res\nTask ID: t_new\n"},
			}}, nil))+
			jsonLine(t, claudeRec("queue-operation", at(12), nil, object{
				"operation": "enqueue",
				"content":   "<task-notification><task-id>t_old</task-id><status>killed</status><summary>old attempt</summary></task-notification>",
			})),
	)
	sResumed, _ := loader.Refresh(m)
	for _, w := range sResumed.Workflows {
		if w.ID == "wf_res" {
			if w.Status != model.WorkflowRunning || w.Name != "empty-trace-analyzability" {
				t.Fatalf("resumed wf_res = %+v, want running with preserved name", w)
			}
		}
	}

	// New summary for t_new with status "error" settles wf_res and stops unfinished agents.
	if err := os.WriteFile(filepath.Join(session, "workflows", "wf_res.json"),
		[]byte(jsonLine(t, object{"runId": "wf_res", "workflowName": "empty-trace-analyzability", "status": "error", "taskId": "t_new", "timestamp": at(15)})), 0600); err != nil {
		t.Fatal(err)
	}
	sEnded, _ := loader.Refresh(m)
	for _, w := range sEnded.Workflows {
		if w.ID == "wf_res" && w.Status != "error" {
			t.Fatalf("new summary status = %+v, want error", w)
		}
	}
	if a := agentOf(sEnded, "a_live"); a == nil || a.Status != model.Stopped {
		t.Fatalf("unfinished agent of error workflow = %+v, want Stopped", a)
	}
}
