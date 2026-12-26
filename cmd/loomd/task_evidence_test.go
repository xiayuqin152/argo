package main

import (
	"strings"
	"testing"

	"loom/internal/agent/providers"
)

func TestTaskProtocolEvidenceStatusAndWait(t *testing.T) {
	if isolate(t) {
		return
	}
	report := &providers.TaskReport{Status: "done", Summary: "original-round evidence", Changed: []string{}, Commits: []string{}, Verified: []providers.VerifiedStep{{Cmd: "fixture check", OK: true}}, Assumptions: []string{}, Blockers: []string{}}
	m := providers.TaskMeta{ID: "evidence", Status: providers.TaskDone, Outcome: providers.OutcomeProtocolError, ProtocolVersion: 1, Coordination: &providers.TaskCoordination{
		Error: "first malformed frame", NativeComplete: true,
		Messages: []providers.TaskMessage{{TaskFrame: providers.TaskFrame{Version: 1, Kind: "result", Report: report}, ID: "evidence:r0:1", Seq: 1}},
	}}
	text := captureStdout(t, func() { printStatus(m) })
	for _, want := range []string{"protocol_error: first malformed frame", "worker report evidence (未采纳)", "original-round evidence"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in:\n%s", want, text)
		}
	}
	if strings.Contains(text, "worker report: done") || m.Report != nil {
		t.Fatal("evidence rendered as accepted report")
	}
	if got := taskWaitCode([]providers.TaskMeta{m}, false, false); got != 1 {
		t.Fatalf("strict wait=%d, want 1", got)
	}
	m.Status = providers.TaskRunning
	if got := taskWaitCode([]providers.TaskMeta{m}, false, false); got != 1 {
		t.Fatalf("running strict wait=%d, want 1", got)
	}
}

func TestProtocolRecoveryHintUsesActualErrorShapes(t *testing.T) {
	for _, tc := range []struct {
		id, err, status string
	}{
		{"t-blocked-fields", `argo-task JSON: json: unknown field "changed"`, "blocked"},
		{"t-blocked-type", `argo-task JSON: json: cannot unmarshal object into TaskFrame.report.changed.0 of type string`, "blocked"},
		{"t-oversize", "argo-task frame exceeds 64 KiB", "done"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			report := &providers.TaskReport{Status: tc.status, Summary: "保留真实结果", Changed: []string{}, Commits: []string{}, Verified: []providers.VerifiedStep{}, Assumptions: []string{}, Blockers: []string{}}
			m := providers.TaskMeta{ID: tc.id, Status: providers.TaskDone, Outcome: providers.OutcomeProtocolError, SessionID: "native-session", ProtocolVersion: 1, Coordination: &providers.TaskCoordination{
				Error: tc.err, NativeComplete: true,
				Messages: []providers.TaskMessage{{TaskFrame: providers.TaskFrame{Version: 1, Kind: "result", Report: report}, ID: tc.id + ":r0:1", Seq: 1}},
			}}
			text := captureStdout(t, func() { printStatus(m) })
			for _, want := range []string{
				"protocol_error: " + tc.err, "protocol recovery:", "这不是权限/额度结论",
				"先核对已发生动作、已有产物及真实 done/partial/blocked", "argo task send " + tc.id,
				"最新已结束 execution", "有未答 question 用 answer", "帧 <64KiB", "--again", "blocked 仍须如实 blocked",
				"worker report evidence (未采纳): " + tc.status,
			} {
				if !strings.Contains(text, want) {
					t.Fatalf("missing %q in:\n%s", want, text)
				}
			}
			if strings.Contains(text, "worker report: ") {
				t.Fatalf("unaccepted evidence became an accepted report:\n%s", text)
			}
			if got := taskWaitCode([]providers.TaskMeta{m}, false, false); got != 1 {
				t.Fatalf("protocol wait changed to %d", got)
			}
		})
	}
}

func TestProtocolRecoveryHintDoesNotChangeOtherOutcomes(t *testing.T) {
	blockedReport := &providers.TaskReport{Status: "blocked", Summary: "真实阻塞", Changed: []string{}, Commits: []string{}, Verified: []providers.VerifiedStep{}, Assumptions: []string{}, Blockers: []string{"仍需输入"}}
	for _, tc := range []struct {
		name string
		meta providers.TaskMeta
		want string
		code int
	}{
		{"running", providers.TaskMeta{ID: "running", Status: providers.TaskRunning, Outcome: providers.OutcomeProtocolError, SessionID: "s", Coordination: &providers.TaskCoordination{NativeComplete: true}}, "", 1},
		{"native-incomplete", providers.TaskMeta{ID: "incomplete", Status: providers.TaskDone, Outcome: providers.OutcomeProtocolError, SessionID: "s", Coordination: &providers.TaskCoordination{NativeComplete: false}}, "", 1},
		{"no-session", providers.TaskMeta{ID: "no-session", Status: providers.TaskDone, Outcome: providers.OutcomeProtocolError, Coordination: &providers.TaskCoordination{NativeComplete: true}}, "", 1},
		{"permission-failure", providers.TaskMeta{ID: "permission", Status: providers.TaskDone, Outcome: providers.OutcomeFailed, Error: "permission denied", SessionID: "s", Coordination: &providers.TaskCoordination{NativeComplete: true}}, "permission denied", 1},
		{"valid-blocked", providers.TaskMeta{ID: "blocked", Status: providers.TaskDone, Outcome: providers.OutcomeBlocked, Report: blockedReport, Coordination: &providers.TaskCoordination{NativeComplete: true}}, "worker report: blocked", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := captureStdout(t, func() { printStatus(tc.meta) })
			if strings.Contains(text, "protocol recovery:") || strings.Contains(text, "argo task send ") {
				t.Fatalf("unexpected recovery hint:\n%s", text)
			}
			if tc.want != "" && !strings.Contains(text, tc.want) {
				t.Fatalf("missing %q in:\n%s", tc.want, text)
			}
			if got := taskWaitCode([]providers.TaskMeta{tc.meta}, false, false); got != tc.code {
				t.Fatalf("wait code=%d, want %d", got, tc.code)
			}
		})
	}
}
