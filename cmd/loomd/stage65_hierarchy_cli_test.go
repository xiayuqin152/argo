package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

func cliStrPtr(s string) *string { return &s }
func cliIntPtr(v int) *int       { return &v }

func TestStage65CLITaskTreeReparentChildrenAndStopHook(t *testing.T) {
	if isolate(t) {
		return
	}
	state := inboxEnvironment(t)
	now := time.Now().UTC()

	if err := store.Create(model.Manifest{
		ID: "run-h", Leader: true, WorkspaceID: "ws-h", Created: now,
		Profile: model.Profile{Engine: "claude"}, NativeHome: state,
		RootSessionID: "sess-h", Transcript: filepath.Join(state, "lead.jsonl"),
	}); err != nil {
		t.Fatal(err)
	}

	l1 := summaryTestMeta("t-l1")
	l1.TaskID, l1.Name, l1.Run, l1.Role = "t-l1", "架构子负责人", "run-h", "sub-leader"
	l1.ParentTaskID, l1.Level = cliStrPtr(""), cliIntPtr(1)
	l1.Status, l1.Outcome = providers.TaskRunning, providers.OutcomeRunning
	l1.RunnerPID, l1.RunnerStart = os.Getpid(), providers.ProcessStart(os.Getpid())

	l2 := summaryTestMeta("t-l2")
	l2.TaskID, l2.Name, l2.Run, l2.Role = "t-l2", "后端实现", "run-h", "coder"
	l2.ParentTaskID, l2.Level = cliStrPtr("t-l1"), cliIntPtr(2)
	l2.Status, l2.Outcome = providers.TaskDone, providers.OutcomeReportedDone

	l3 := summaryTestMeta("t-l3")
	l3.TaskID, l3.Name, l3.Run, l3.Role = "t-l3", "单测补齐", "run-h", "coder"
	l3.ParentTaskID, l3.Level = cliStrPtr("t-l2"), cliIntPtr(3)
	l3.Status, l3.Outcome, l3.Created = providers.TaskStarting, providers.OutcomeRunning, time.Now().UTC()

	for _, tm := range []providers.TaskMeta{l1, l2, l3} {
		writeTeamTask(t, tm)
	}

	// 1. `argo task tree` must be strictly read-only and print box-drawing hierarchy + rollups.
	before := inboxState(t, state)
	treeText, err := capture(t, func() error {
		return taskCommand([]string{"tree", "--run", "run-h"})
	})
	if err != nil {
		t.Fatalf("task tree text error: %v\n%s", err, treeText)
	}
	for _, want := range []string{"L0 Lead (run-h)", "[L1] t-l1", "[L2] t-l2", "[L3] t-l3", "└── ", "子树 2"} {
		if !strings.Contains(treeText, want) {
			t.Fatalf("task tree output missing %q:\n%s", want, treeText)
		}
	}
	if !reflect.DeepEqual(before, inboxState(t, state)) {
		t.Fatal("argo task tree mutated on-disk task state")
	}

	// JSON mode & `--parent t-l1`
	jsonOut, err := capture(t, func() error {
		return taskCommand([]string{"tree", "--parent", "t-l1", "--json"})
	})
	if err != nil {
		t.Fatalf("task tree --parent --json: %v", err)
	}
	var parsed struct {
		Roots  []*providers.TaskTreeNode `json:"roots"`
		Rollup providers.TaskTreeRollup  `json:"rollup"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &parsed); err != nil {
		t.Fatalf("invalid tree json: %v (%s)", err, jsonOut)
	}
	if len(parsed.Roots) != 1 || parsed.Roots[0].ID != "t-l2" || len(parsed.Roots[0].Children) != 1 || parsed.Roots[0].Children[0].ID != "t-l3" {
		t.Fatalf("unexpected tree --parent JSON: %+v", parsed)
	}

	// 2. `argo task status` prints hierarchy line:
	statusOut, err := capture(t, func() error {
		return taskCommand([]string{"status", "t-l2"})
	})
	if err != nil || !strings.Contains(statusOut, "hierarchy: L2 · parent t-l1") {
		t.Fatalf("task status missing hierarchy line: err=%v\n%s", err, statusOut)
	}

	// 3a. As verified task caller `t-l1` (`RunnerPID == os.Getpid()`), `task list --children` returns direct L2 child `t-l2`:
	t.Setenv("LOOM_RUN_ID", "run-h")
	listSubOut, err := capture(t, func() error {
		return taskCommand([]string{"list", "--children", "--summary"})
	})
	if err != nil {
		t.Fatalf("t-l1 task list --children: %v", err)
	}
	var subRows []taskListSummary
	if err := json.Unmarshal([]byte(listSubOut), &subRows); err != nil || len(subRows) != 1 || subRows[0].ID != "t-l2" {
		t.Fatalf("t-l1 task list --children rows = %+v (err=%v, raw=%s)", subRows, err, listSubOut)
	}

	// 3b. Release `t-l1` process ownership (keep Starting within grace) -> L0 `--children --run run-h` returns direct L1 child `t-l1`:
	t.Setenv("LOOM_RUN_ID", "")
	l1.Status, l1.RunnerPID, l1.RunnerStart, l1.Created = providers.TaskStarting, 0, "", time.Now().UTC()
	writeTeamTask(t, l1)
	listOut, err := capture(t, func() error {
		return taskCommand([]string{"list", "--children", "--run", "run-h", "--summary"})
	})
	if err != nil {
		t.Fatalf("L0 task list --children: %v", err)
	}
	var listRows []taskListSummary
	if err := json.Unmarshal([]byte(listOut), &listRows); err != nil || len(listRows) != 1 || listRows[0].ID != "t-l1" {
		t.Fatalf("L0 task list --children rows = %+v (err=%v, raw=%s)", listRows, err, listOut)
	}

	// 4. `argo hook` Stop event outputs JSON `{"decision":"block",...}` once for L0 Leader with active children:
	t.Setenv("LOOM_RUN_ID", "run-h")
	var hookStdout bytes.Buffer
	stopBytes, _ := json.Marshal(map[string]any{"hook_event_name": "Stop", "session_id": "sess-h", "stop_hook_active": false})
	if err := hookCommandWithWriter(bytes.NewReader(stopBytes), &hookStdout); err != nil {
		t.Fatalf("hookCommandWithWriter Stop: %v", err)
	}
	var hookDecision map[string]string
	if err := json.Unmarshal(hookStdout.Bytes(), &hookDecision); err != nil || hookDecision["decision"] != "block" || !strings.Contains(hookDecision["reason"], "t-l1") {
		t.Fatalf("unexpected Stop hook stdout: %q (err=%v)", hookStdout.String(), err)
	}
	t.Setenv("LOOM_RUN_ID", "")

	// 5. `argo task reparent t-l3 --to lead` promotes t-l3 to L1:
	repOut, err := capture(t, func() error {
		return taskCommand([]string{"reparent", "t-l3", "--to", "lead"})
	})
	if err != nil || !strings.Contains(repOut, "L1") {
		t.Fatalf("task reparent failed: err=%v out=%q", err, repOut)
	}
	updatedL3, err := providers.ReadTask("t-l3")
	if err != nil || updatedL3.ParentTaskID == nil || *updatedL3.ParentTaskID != "" || updatedL3.Level == nil || *updatedL3.Level != 1 {
		t.Fatalf("reparented t-l3 = %+v, %v", updatedL3, err)
	}
	_ = os.Setenv("LOOM_RUN_ID", "")
}
