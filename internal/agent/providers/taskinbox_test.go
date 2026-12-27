package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReadTaskInboxAcceptsRunnerWrittenErrorMessages(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	now := time.Now().UTC()

	feedStream := func(id, engine, cli string, lines ...string) TaskMeta {
		t.Helper()
		meta := TaskMeta{
			ID: id, Run: "team-run", CLI: cli, Engine: engine,
			Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskRunning, Created: now,
		}
		taskPath := writeTaskFixture(t, meta, "do work")
		f, err := os.Create(filepath.Join(taskPath, "events.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		w := &taskStreamWriter{file: f, task: meta}
		for _, line := range lines {
			if _, err := w.Write([]byte(line + "\n")); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.finish(); err != nil {
			t.Fatal(err)
		}
		return mustRead(t, id)
	}

	// 1) Claude native result error
	claudeTask := feedStream("claude-err", "claude", "claude",
		`{"type":"result","is_error":true,"result":"API Error: 529"}`,
	)
	// 2) Codex turn.failed error
	codexFailed := feedStream("codex-failed", "codex", "codex",
		`{"type":"turn.failed","error":{"message":"upstream failed"}}`,
	)
	// 3) Codex transient reconnect error followed by recovery and a valid result frame
	resultFrame := "```argo-task\n" +
		`{"v":1,"kind":"result","report":{"status":"done","summary":"recovered cleanly","changed":[],"commits":[],"verified":[{"cmd":"go test ./...","ok":true}],"assumptions":[],"blockers":[]}}` +
		"\n```"
	agentMsgLine, err := json.Marshal(map[string]any{
		"type": "item.completed",
		"item": map[string]any{"id": "msg-1", "type": "agent_message", "text": resultFrame},
	})
	if err != nil {
		t.Fatal(err)
	}
	codexRecovered := feedStream("codex-recover", "codex", "codex",
		`{"type":"error","message":"Reconnecting... 1/5"}`,
		string(agentMsgLine),
		`{"type":"turn.completed"}`,
	)

	// Confirm the runner actually persisted Kind:"error" messages with Seq > AckedThrough.
	for _, m := range []TaskMeta{claudeTask, codexFailed, codexRecovered} {
		foundError := false
		for _, msg := range m.Coordination.Messages {
			if msg.Kind == "error" && msg.Seq > m.Coordination.AckedThrough && msg.ID != "" && !msg.At.IsZero() && msg.Version == TaskProtocolVersion {
				foundError = true
			}
		}
		if !foundError {
			t.Fatalf("task %s did not persist runner-written error message: %+v", m.ID, m.Coordination)
		}
	}

	// Transition tasks to terminal states as finishTask does (leaving Coordination.Messages intact).
	doneAt := time.Now().UTC()
	for _, tc := range []struct {
		id     string
		status string
	}{
		{"claude-err", TaskFailed},
		{"codex-failed", TaskFailed},
		{"codex-recover", TaskDone},
	} {
		if _, err := updateTask(tc.id, func(m *TaskMeta) bool {
			m.Status = tc.status
			m.Finished = &doneAt
			m.Outcome = taskOutcome(*m)
			return true
		}); err != nil {
			t.Fatal(err)
		}
	}

	view, err := ReadTaskInbox("team-run", 50, "")
	if err != nil {
		t.Fatalf("ReadTaskInbox failed: %v", err)
	}
	if view.Incomplete || len(view.Diagnostics) != 0 {
		t.Fatalf("valid runner-written error messages poisoned inbox: incomplete=%v diagnostics=%+v", view.Incomplete, view.Diagnostics)
	}
	if len(view.Items) != 1 {
		t.Fatalf("expected only the valid result item, got %d: %+v", len(view.Items), view.Items)
	}
	if view.Items[0].ExecutionID != "codex-recover" || view.Items[0].Kind != "result" || view.Items[0].ResultStatus != "done" {
		t.Fatalf("unexpected inbox item: %+v", view.Items[0])
	}
}

func TestReadTaskInboxRejectsMalformedErrorAndUnknownKinds(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	now := time.Now().UTC()

	writeWithMsg := func(id string, msg TaskMessage) {
		t.Helper()
		writeTaskFixture(t, TaskMeta{
			ID: id, Run: "team-bad", CLI: "claude", Engine: "claude",
			Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskFailed, Created: now, Finished: &now,
			Coordination: &TaskCoordination{Sequence: msg.Seq, Messages: []TaskMessage{msg}},
		}, "p")
	}

	// Valid error frame: must be ignored cleanly (not counted as invalid_message).
	writeWithMsg("err-valid", TaskMessage{
		TaskFrame: TaskFrame{Version: TaskProtocolVersion, Kind: "error", Summary: "upstream 529"},
		ID:        "err-valid:r0:1", Seq: 1, At: now,
	})
	// Malformed error frames: missing ID, zero At, wrong Version -> must still report invalid_message.
	writeWithMsg("err-no-id", TaskMessage{
		TaskFrame: TaskFrame{Version: TaskProtocolVersion, Kind: "error", Summary: "missing id"},
		ID:        "", Seq: 1, At: now,
	})
	writeWithMsg("err-zero-at", TaskMessage{
		TaskFrame: TaskFrame{Version: TaskProtocolVersion, Kind: "error", Summary: "missing timestamp"},
		ID:        "err-zero-at:r0:1", Seq: 1, At: time.Time{},
	})
	writeWithMsg("err-bad-version", TaskMessage{
		TaskFrame: TaskFrame{Version: 99, Kind: "error", Summary: "wrong version"},
		ID:        "err-bad-version:r0:1", Seq: 1, At: now,
	})
	// Unknown kind with valid delivery metadata -> must still report invalid_message.
	writeWithMsg("unknown-kind", TaskMessage{
		TaskFrame: TaskFrame{Version: TaskProtocolVersion, Kind: "custom", Summary: "unsupported"},
		ID:        "unknown-kind:r0:1", Seq: 1, At: now,
	})

	view, err := ReadTaskInbox("team-bad", 50, "")
	if err != nil {
		t.Fatalf("ReadTaskInbox failed: %v", err)
	}
	if !view.Incomplete || len(view.Items) != 0 {
		t.Fatalf("expected incomplete inbox with 0 items: incomplete=%v items=%+v", view.Incomplete, view.Items)
	}
	if len(view.Diagnostics) != 1 || view.Diagnostics[0].Code != "invalid_message" || view.Diagnostics[0].Count != 4 {
		t.Fatalf("unexpected diagnostics: %+v", view.Diagnostics)
	}
}
