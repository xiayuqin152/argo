package providers

import (
	"strings"
	"testing"
)

// Review the final production writer -> finish -> persisted projection. These
// synthetic receipts use the existing private environment; no worker is run.
// Require the schema field; array indices in decoder diagnostics vary by Go version.
func TestTaskReportDiagnosticsIndependentReview(t *testing.T) {
	if isolate(t) {
		return
	}
	badType := "```argo-task\n" + `{"v":1,"kind":"result","report":{"status":"done","summary":"review-private-body-sentinel","changed":[{"path":"synthetic.md","token":"review-private-value-sentinel"}],"commits":[],"verified":[],"assumptions":[],"blockers":[]}}` + "\n```"
	badJSON := "```argo-task\n" + `{"v":1,"kind":"result","report":@,"summary":"review-private-body-sentinel"}` + "\n```"
	valid := protocolFrame(t, TaskFrame{Kind: "result", Report: successfulReport()})
	credential := "CredentialCanaryAbCd0123456789QrStUvWxYz"
	key := "TaskFrame.report.changed.0=" + credential
	badKey := strings.Replace(valid, `"v":1`, `"v":1,"`+key+`":true`, 1)
	for _, tc := range []struct {
		name, cause, diagnostic, outcome, auto string
		events                                 []any
	}{
		{"field-type", "字段 report.changed", "argo-task 协议错误，汇报未采纳：", OutcomeProtocolError, "", []any{evidenceText("codex", "bad-type", badType)}},
		{"no-frame", "", "没有 argo-task result 汇报", OutcomeUnreported, "unreported", []any{evidenceText("codex", "ordinary", "ordinary final answer")}},
		{"invalid-json", "argo-task JSON:", "argo-task 协议错误，汇报未采纳：", OutcomeProtocolError, "", []any{evidenceText("codex", "bad-json", badJSON)}},
		{"credential-key", "unknown field", "argo-task 协议错误，汇报未采纳：", OutcomeProtocolError, "", []any{evidenceText("codex", "bad-key", badKey)}},
		{"untrusted-frames", "", "没有 argo-task result 汇报", OutcomeUnreported, "unreported", []any{
			object{"type": "item.completed", "item": object{"type": "command_execution", "aggregated_output": valid}},
			object{"type": "item.completed", "item": object{"type": "reasoning", "text": badType}},
			object{"type": "user", "message": object{"role": "user", "content": valid}},
			evidenceText("codex", "quote", "Quoted example:\n"+valid),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := evidenceStream(t, "codex")
			writeEvidence(t, w, tc.events...)
			writeEvidence(t, w, evidenceTerminal("codex", false))
			m := evidenceMeta(t)
			original := m.Coordination.Error
			if tc.cause == "" && original != "" || tc.cause != "" && !strings.Contains(original, tc.cause) {
				t.Fatal("fixture did not reach the expected parser/source boundary")
			}
			zero := 0 // Native process exit is distinct from protocol outcome.
			m.ExitCode = &zero
			finishTask(&m, nil)
			if err := writeTask(m); err != nil {
				t.Fatal(err)
			}
			m = evidenceMeta(t)
			if m.Report != nil || len(m.Coordination.Messages) != 0 || m.Coordination.Sequence != 0 {
				t.Fatal("invalid or untrusted result was adopted")
			}
			if m.Coordination.Error != original || m.Status != TaskDone || !m.Coordination.NativeComplete || m.Outcome != tc.outcome || autoContinueReason(m) != tc.auto {
				t.Fatal("original error, completion, outcome or continuation semantics changed")
			}
			if m.ExitCode == nil || *m.ExitCode != 0 || m.Gateway || m.Error != "" {
				t.Fatal("diagnostic changed native success metadata")
			}
			for _, secret := range []string{"review-private-body-sentinel", "review-private-value-sentinel", "```argo-task", credential} {
				if strings.Contains(m.ReportError, secret) {
					t.Fatal("report diagnostic copied the original payload")
				}
			}
			if !strings.HasPrefix(m.ReportError, tc.diagnostic) || tc.cause != "" && !strings.Contains(m.ReportError, tc.cause) {
				t.Fatalf("field/JSON cause was not projected, or true no-frame wording changed: diagnostic=%q", m.ReportError)
			}
			if tc.name == "credential-key" {
				if !strings.Contains(m.ReportError, "***") || strings.Contains(m.ReportError, "TaskFrame.report.changed") {
					t.Fatal("an untrusted key was treated as a schema field")
				}
				fallback := taskReportParseDiagnostic("synthetic parse failure token="+credential+" "+strings.Repeat("x", 800), nil)
				if strings.Contains(fallback, credential) || !strings.Contains(fallback, "***") || len([]rune(fallback)) > 400 {
					t.Fatal("unstructured diagnostic bypassed credential redaction or length limit")
				}
			}
			t.Log("PASS: persisted diagnostic and original control semantics")
		})
	}
}
