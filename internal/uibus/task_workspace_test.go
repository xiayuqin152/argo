package uibus_test

import (
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/control"
	"loom/internal/uibus/uibustest"
)

func TestTaskWorkspaceDoesNotGuessFromSharedRoot(t *testing.T) {
	e := uibustest.New(t)
	second := e.Twin("task-team")
	e.BindRun("task-lead", second)
	file := filepath.Join(e.Root, "a.go")
	caller := control.Request{Task: "worker", TaskRun: "task-lead", Agent: true}
	ws, candidates, err := e.Bus.Target(caller, file)
	if err != nil || ws != second || len(candidates) != 0 {
		t.Fatalf("task workspace came from list order or UI selection: %q %v %v", ws, candidates, err)
	}
	if _, _, err := e.Bus.Target(caller, filepath.Join(e.Out, "secret.txt")); err == nil {
		t.Fatal("task escaped its recorded team's workspace")
	}
	caller.TaskRun = ""
	if _, _, err := e.Bus.Target(caller, file); err == nil || !strings.Contains(err.Error(), "原生 shell") {
		t.Fatalf("task without a trusted team guessed a workspace: %v", err)
	}
	caller.TaskRun = "missing-lead"
	if _, _, err := e.Bus.Target(caller, file); err == nil || !strings.Contains(err.Error(), "读取后台任务所属团队") {
		t.Fatalf("missing metadata fell back to a shared root: %v", err)
	}
}
