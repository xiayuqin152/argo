package providers

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const evidenceBadProgress = "```argo-task\n{\"v\":1，kind\":\"progress\"，summary\":\"typo\"}\n```"

func evidenceStream(t *testing.T, engine string) (*taskStreamWriter, string) {
	t.Helper()
	dir := taskTestEnvironment(t)
	meta := TaskMeta{ID: "evidence", Engine: engine, CLI: engine, SessionID: "trusted", Workdir: dir, Autonomy: AutonomyReadonly, Status: TaskRunning, PID: os.Getpid(), Created: time.Now(), AutoContinue: 1}
	path := writeTaskFixture(t, meta, "fixture only")
	meta, err := ReadTask(meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(path, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return &taskStreamWriter{file: f, task: meta}, path
}

func evidenceText(engine, id, text string) object {
	if engine == "claude" {
		return object{"type": "assistant", "session_id": "trusted", "message": object{"id": id, "role": "assistant", "content": []any{object{"type": "text", "text": text}}}}
	}
	return object{"type": "item.completed", "item": object{"type": "agent_message", "id": id, "text": text}}
}

func writeEvidence(t *testing.T, w *taskStreamWriter, events ...any) {
	t.Helper()
	if _, err := w.Write([]byte(jsonLines(t, events...))); err != nil {
		t.Fatal(err)
	}
}

func evidenceMeta(t *testing.T) TaskMeta {
	t.Helper()
	m, err := ReadTask("evidence")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func evidenceTerminal(engine string, failed bool) object {
	if engine == "claude" {
		return object{"type": "result", "session_id": "trusted", "is_error": failed, "result": "native failure sentinel"}
	}
	if failed {
		return object{"type": "turn.failed", "error": object{"message": "native failure sentinel"}}
	}
	return object{"type": "turn.completed"}
}

func TestTaskProtocolEvidence(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			w, path := evidenceStream(t, engine)
			writeEvidence(t, w, evidenceText(engine, "bad", evidenceBadProgress))
			firstError := evidenceMeta(t).Coordination.Error
			progress := protocolFrame(t, TaskFrame{Kind: "progress", Summary: "corrected progress", ReportFile: "research/report.md"})
			writeEvidence(t, w, evidenceText(engine, "progress", progress))
			// Real command records in the same execution retain their crosscheck.
			if engine == "claude" {
				if _, err := w.Write([]byte(claudeBash("check", "go test ./fixture", false, false))); err != nil {
					t.Fatal(err)
				}
			} else {
				writeEvidence(t, w, object{"type": "item.completed", "item": object{"id": "check", "type": "command_execution", "command": "go test ./fixture", "status": "completed", "exit_code": 0}})
			}
			report := successfulReport()
			report.Verified[0].Cmd = "go test ./fixture"
			result := protocolFrame(t, TaskFrame{Kind: "result", Report: report, ReportFile: "research/report.md", Artifacts: []TaskArtifact{{Path: "research/report.md", Label: "original report"}}})
			writeEvidence(t, w, evidenceText(engine, "result", result))
			m := evidenceMeta(t)
			if m.Coordination.Progress == nil || m.Coordination.Progress.Summary != "corrected progress" || len(m.Coordination.Messages) != 1 || m.Coordination.Messages[0].Report == nil {
				t.Fatalf("valid original-round evidence lost: %+v", m.Coordination)
			}
			if m.Report != nil || m.Outcome != OutcomeProtocolError || m.Coordination.Error != firstError || m.ReportFile != "research/report.md" {
				t.Fatalf("evidence promoted or original error changed: %+v", m)
			}
			if m.Coordination.Messages[0].Source.Retry != m.Attempts || m.Coordination.Messages[0].Source.NativeID != "result" {
				t.Fatal("lost receipt provenance")
			}
			writeEvidence(t, w, evidenceTerminal(engine, false))
			m = evidenceMeta(t)
			finishTask(&m, nil)
			if err := writeTask(m); err != nil {
				t.Fatal(err)
			}
			m = evidenceMeta(t)
			if m.Status != TaskDone || m.Outcome != OutcomeProtocolError || m.Report != nil || m.Coordination.Error != firstError || !m.Coordination.NativeComplete {
				t.Fatalf("finish accepted an evidence-only report: %+v", m)
			}
			if len(m.Crosscheck) != 1 || m.Crosscheck[0].Found != CrossOK || !strings.Contains(m.ReportError, "未采纳") {
				t.Fatalf("evidence not projected/crosschecked: %s %+v", m.ReportError, m.Crosscheck)
			}
			if ready, why := afterState(TaskMeta{After: []string{m.ID}}, map[string]TaskMeta{m.ID: m}); ready || !strings.Contains(why, OutcomeProtocolError) {
				t.Fatalf("dependency released: ready=%v why=%s", ready, why)
			}
			if reason := autoContinueReason(m); reason != "" {
				t.Fatalf("evidence triggered continuation: %s", reason)
			}
			view, err := EventsTask(m.ID, 0, 0)
			if err != nil || view.Outcome != OutcomeProtocolError || view.Error != firstError || len(view.Messages) != 1 || view.Messages[0].Report == nil {
				t.Fatalf("events lost evidence/error: %+v %v", view, err)
			}
			// A retryable native failure must still be refused by the old error.
			if err := os.WriteFile(filepath.Join(path, "stderr.log"), []byte("API Error: 429 Too Many Requests"), 0600); err != nil {
				t.Fatal(err)
			}
			m.Status = TaskFailed
			if planTaskRetry(&m) || m.Attempts != 0 {
				t.Fatal("evidence enabled a retry")
			}
		})
	}
}

func TestTaskProtocolEvidenceRejectsFrames(t *testing.T) {
	if isolate(t) {
		return
	}
	w, _ := evidenceStream(t, "codex")
	writeEvidence(t, w, evidenceText("codex", "bad", evidenceBadProgress))
	firstError := evidenceMeta(t).Coordination.Error
	valid := protocolFrame(t, TaskFrame{Kind: "result", Report: successfulReport()})
	for _, text := range []string{
		strings.Replace(valid, `"v":1`, `"v":1,"run":"forged"`, 1),
		strings.Replace(valid, `"v":1`, `"v":1,"source":{"retry":9}`, 1),
		strings.Replace(valid, `"v":1`, `"v":1,"evidence":true`, 1),
		strings.Replace(valid, `"commits":[]`, `"commits":null`, 1),
		protocolFrame(t, TaskFrame{Kind: "question", Summary: "question", Question: &TaskQuestion{Text: "advance?", Blocking: true}}),
		protocolFrame(t, TaskFrame{Kind: "blocked", Summary: "blocked", Blockers: []string{"stop"}}),
	} {
		writeEvidence(t, w, evidenceText("codex", "rejected", text))
	}
	writeEvidence(t, w, object{"type": "item.completed", "item": object{"type": "command_execution", "aggregated_output": valid}})
	writeEvidence(t, w, object{"type": "item.completed", "item": object{"type": "reasoning", "text": valid}})
	m := evidenceMeta(t)
	if len(m.Coordination.Messages) != 0 || m.Coordination.Sequence != 0 || m.Report != nil || pendingTaskQuestion(m) != nil || TaskAsk(m) != "" || m.Coordination.Error != firstError {
		t.Fatalf("untrusted/control frame adopted: %+v", m)
	}
}

func TestTaskProtocolEvidenceSourceIsolation(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			w, _ := evidenceStream(t, engine)
			writeEvidence(t, w, evidenceText(engine, "bad", evidenceBadProgress))
			firstError := evidenceMeta(t).Coordination.Error
			valid := protocolFrame(t, TaskFrame{Kind: "result", Report: successfulReport()})
			w.task.Attempts++
			writeEvidence(t, w, evidenceText(engine, "wrong-retry", valid))
			w.task.Attempts--
			if len(evidenceMeta(t).Coordination.Messages) != 0 {
				t.Fatal("cross-retry evidence collected")
			}
			w.task.ID = "unknown"
			// Test the receiver directly: os/exec stops copying after a Write
			// error, so reusing that writer's partial line is not a valid stream.
			if err := w.record([]byte(jsonLines(t, evidenceText(engine, "unknown", valid)))); err == nil {
				t.Fatal("unknown task accepted")
			}
			w.task.ID = "evidence"
			if engine == "claude" {
				foreign := evidenceText(engine, "foreign", valid)
				foreign["session_id"] = "foreign"
				writeEvidence(t, w, foreign)
			} else {
				writeEvidence(t, w, object{"type": "thread.started", "thread_id": "foreign"})
			}
			writeEvidence(t, w, evidenceText(engine, "after-mismatch", valid))
			m := evidenceMeta(t)
			if len(m.Coordination.Messages) != 0 || m.Report != nil || m.SessionID != "trusted" || m.Coordination.Error != firstError {
				t.Fatalf("foreign source adopted or first error replaced: %+v", m)
			}
			finishTask(&m, nil)
			if m.Coordination.Error != firstError {
				t.Fatal("finish replaced original protocol error")
			}
		})
	}
}

func TestTaskProtocolEvidenceNativeFailure(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		for _, nativeFailure := range []bool{true, false} {
			name := engine + "/stderr"
			if nativeFailure {
				name = engine + "/native"
			}
			t.Run(name, func(t *testing.T) {
				w, path := evidenceStream(t, engine)
				writeEvidence(t, w, evidenceText(engine, "bad", evidenceBadProgress))
				firstError := evidenceMeta(t).Coordination.Error
				writeEvidence(t, w, evidenceText(engine, "result", protocolFrame(t, TaskFrame{Kind: "result", Report: successfulReport()})), evidenceTerminal(engine, nativeFailure))
				var waitErr error
				if !nativeFailure {
					waitErr = errors.New("exit status 1")
					for _, file := range []string{"stderr.log", "runner.log"} {
						if err := os.WriteFile(filepath.Join(path, file), []byte("stderr failure sentinel\n"), 0600); err != nil {
							t.Fatal(err)
						}
					}
				}
				m := evidenceMeta(t)
				finishTask(&m, waitErr)
				if m.Status != TaskFailed || taskOutcome(m) != OutcomeFailed || m.Report != nil || len(m.Coordination.Messages) != 1 || m.Coordination.Error != firstError || !strings.Contains(m.Error, "failure sentinel") {
					t.Fatalf("failure laundered/lost: %+v", m)
				}
				if nativeFailure && m.Coordination.NativeComplete {
					t.Fatal("native error became native_complete")
				}
				b, err := os.ReadFile(filepath.Join(path, "events.jsonl"))
				if err != nil || nativeFailure && !strings.Contains(string(b), "failure sentinel") {
					t.Fatal("original native output lost", err)
				}
				if !nativeFailure {
					b, err := os.ReadFile(filepath.Join(path, "stderr.log"))
					if err != nil || string(b) != "stderr failure sentinel\n" {
						t.Fatal("original stderr changed", err)
					}
				}
			})
		}
	}
}

func TestTaskProtocolEvidenceBoundsAndDedup(t *testing.T) {
	t.Parallel()
	meta := TaskMeta{ID: "bounded", ProtocolVersion: 1, Status: TaskRunning, Coordination: &TaskCoordination{Error: "first error"}}
	progress := TaskFrame{Version: 1, Kind: "progress", Summary: "received"}
	result := TaskFrame{Version: 1, Kind: "result", Report: successfulReport()}
	appendTaskMessage(&meta, progress, TaskSource{Offset: 1})
	appendTaskMessage(&meta, progress, TaskSource{Offset: 1})
	appendTaskMessage(&meta, result, TaskSource{Offset: 2})
	appendTaskMessage(&meta, result, TaskSource{Offset: 2})
	appendTaskMessage(&meta, result, TaskSource{Offset: 3})
	if meta.Coordination.Sequence != 2 || len(meta.Coordination.Messages) != 1 || meta.Report != nil || meta.Coordination.Error != "first error" {
		t.Fatalf("duplicate changed receipt or error: %+v", meta)
	}
	appendTaskMessage(&meta, progress, TaskSource{Offset: 4, NativeID: strings.Repeat("x", maxTaskMeta)})
	if meta.Coordination.Progress.Source.Offset != 1 || meta.Coordination.Error != "first error" {
		t.Fatal("oversized evidence replaced retained progress/error")
	}
	meta.Coordination.Messages = make([]TaskMessage, maxTaskMessages)
	appendTaskMessage(&meta, result, TaskSource{Offset: 5})
	if len(meta.Coordination.Messages) != maxTaskMessages || meta.Coordination.Error != "first error" {
		t.Fatal("evidence exceeded message cap or replaced error")
	}
	// A result accepted before the error remains the only result; evidence
	// collection cannot overwrite it or turn this execution back into success.
	meta = TaskMeta{ID: "accepted", ProtocolVersion: 1, Status: TaskDone, Coordination: &TaskCoordination{NativeComplete: true}}
	appendTaskMessage(&meta, result, TaskSource{Offset: 1})
	meta.Coordination.Error = "later malformed frame"
	later := TaskFrame{Version: 1, Kind: "result", Report: successfulReport()}
	later.Report.Summary = "must not replace the first result"
	appendTaskMessage(&meta, later, TaskSource{Offset: 2})
	if meta.Report != result.Report || len(meta.Coordination.Messages) != 1 || taskOutcome(meta) != OutcomeProtocolError {
		t.Fatal("an error followed by a second result replaced the accepted report")
	}
}
