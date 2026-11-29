package providers

import (
	"strings"
	"testing"
)

// Exercise live assistant receipts followed by the production final projection.
// All task records and native events belong to the existing private test fixture.
func TestTaskReportParseDiagnostics(t *testing.T) {
	if isolate(t) {
		return
	}
	valid := protocolFrame(t, TaskFrame{Kind: "result", Report: successfulReport()})
	invalid := strings.Replace(valid, `"changed":[]`, `"changed":[{"path":"synthetic.md","label":"private-payload-sentinel"}]`, 1)
	for _, tc := range []struct {
		name, text, want, outcome, auto string
		accepted, ignored, noTerminal   bool
	}{
		{name: "changed-object", text: invalid, want: "report.changed", outcome: OutcomeProtocolError},
		{name: "invalid-json", text: "```argo-task\n{\"v\":1,\"kind\":\"result\",\"report\":]}\n```", want: "argo-task JSON:", outcome: OutcomeProtocolError},
		{name: "redacted-error", text: strings.Replace(valid, `"v":1`, `"v":1,"token=synthetic-credential-sentinel":true`, 1), want: "unknown field", outcome: OutcomeProtocolError},
		{name: "valid", text: valid, outcome: OutcomeReportedDone, accepted: true},
		{name: "no-result", text: "ordinary assistant output", want: "没有 argo-task result 汇报", outcome: OutcomeUnreported, auto: "unreported"},
		{name: "tool-and-reference", text: invalid, want: "没有 argo-task result 汇报", outcome: OutcomeUnreported, auto: "unreported", ignored: true},
		{name: "native-incomplete", text: invalid, want: "native stream ended without a terminal result", outcome: OutcomeProtocolError, noTerminal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := evidenceStream(t, "codex")
			if tc.ignored {
				for _, event := range []object{
					{"type": "item.completed", "item": object{"type": "command_execution", "aggregated_output": tc.text}},
					{"type": "item.completed", "item": object{"type": "reasoning", "text": tc.text}},
					{"type": "user", "message": object{"role": "user", "content": tc.text}},
					evidenceText("codex", "reference", "Quoted example:\n"+tc.text),
				} {
					writeEvidence(t, w, event)
				}
			} else {
				writeEvidence(t, w, evidenceText("codex", "result", tc.text))
			}
			if !tc.noTerminal {
				writeEvidence(t, w, evidenceTerminal("codex", false))
			}
			m := evidenceMeta(t)
			firstError := m.Coordination.Error
			finishTask(&m, nil)
			if m.Status != TaskDone || m.Coordination.NativeComplete == tc.noTerminal || taskOutcome(m) != tc.outcome || autoContinueReason(m) != tc.auto {
				t.Fatalf("completion semantics changed: status=%s native=%v outcome=%s auto=%s", m.Status, m.Coordination.NativeComplete, taskOutcome(m), autoContinueReason(m))
			}
			if (m.Report != nil) != tc.accepted || m.Coordination.Error != firstError {
				t.Fatal("accepted report or original protocol error changed")
			}
			if tc.want == "" && m.ReportError != "" || tc.want != "" && !strings.Contains(m.ReportError, tc.want) {
				t.Fatalf("DIAGNOSTIC_MISSING: want %q in report_error, got %q", tc.want, m.ReportError)
			}
			for _, sentinel := range []string{"private-payload-sentinel", "synthetic-credential-sentinel", "```argo-task"} {
				if strings.Contains(m.ReportError, sentinel) {
					t.Fatal("report_error exposed payload or credential sentinel")
				}
			}
			if tc.name == "redacted-error" && !strings.Contains(m.ReportError, "***") {
				t.Fatal("credential-shaped field was not masked")
			}
			if tc.outcome == OutcomeProtocolError && !tc.noTerminal && strings.Contains(m.ReportError, "没有 argo-task result") {
				t.Fatal("invalid frame still described as absent")
			}
		})
	}
}

func TestTaskReportParseDiagnosticsAcceptedResult(t *testing.T) {
	if isolate(t) {
		return
	}
	w, _ := evidenceStream(t, "codex")
	writeEvidence(t, w, evidenceText("codex", "valid", protocolFrame(t, TaskFrame{Kind: "result", Report: successfulReport()})))
	accepted := evidenceMeta(t).Report
	writeEvidence(t, w, evidenceText("codex", "invalid", evidenceBadProgress), evidenceTerminal("codex", false))
	m := evidenceMeta(t)
	finishTask(&m, nil)
	if m.Report == nil || m.Report.Summary != accepted.Summary || m.ReportError != "" || taskOutcome(m) != OutcomeProtocolError || autoContinueReason(m) != "" {
		t.Fatal("later invalid frame replaced an accepted report or changed outcome")
	}
}

func TestTaskReportParseDiagnosticsBounded(t *testing.T) {
	if isolate(t) {
		return
	}
	w, _ := evidenceStream(t, "codex")
	longKey := "token=" + strings.Repeat("synthetic-credential-", 70)
	valid := protocolFrame(t, TaskFrame{Kind: "result", Report: successfulReport()})
	writeEvidence(t, w, evidenceText("codex", "bad", strings.Replace(valid, `"v":1`, `"v":1,"`+longKey+`":true`, 1)), evidenceTerminal("codex", false))
	m := evidenceMeta(t)
	finishTask(&m, nil)
	if !strings.Contains(m.ReportError, "unknown field") || !strings.Contains(m.ReportError, "***") || strings.Contains(m.ReportError, "synthetic-credential-") || len([]rune(m.ReportError)) > 450 {
		t.Fatal("diagnostic was missing, unmasked or unbounded")
	}
}
