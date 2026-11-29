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
