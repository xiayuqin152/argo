package providers

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// Replay the rejected wire shapes from the session analysis through native
// receipts and the persisted projection. Only synthetic private values are used.
// Require the schema field; array indices in decoder diagnostics vary by Go version.
func TestTaskReportShapeDiagnostics(t *testing.T) {
	if isolate(t) {
		return
	}
	valid := protocolFrame(t, TaskFrame{Kind: "result", Report: successfulReport()})
	for _, tc := range []struct {
		name, input string
		want        []string
		typeError   bool
	}{
		{"changed-object", strings.Replace(valid, `"changed":[]`, `"changed":[{"path":"private-payload-sentinel.md","note":"CredentialCanaryAbCd0123456789"}]`, 1), []string{"字段 report.changed", "字符串路径数组", `"changed":["research/report.md"]`}, true},
		{"changed-map", strings.Replace(valid, `"changed":[]`, `"changed":{"private-payload-sentinel.md":true}`, 1), []string{"字段 report.changed", "字符串路径数组"}, true},
		{"changed-number", strings.Replace(valid, `"changed":[]`, `"changed":[314159265358979323846264338327950]`, 1), []string{"字段 report.changed", "字符串路径数组"}, true},
		{"top-level-head", strings.Replace(valid, `"v":1`, `"v":1,"head":"private-payload-sentinel CredentialCanaryAbCd0123456789"`, 1), []string{"unknown field ***"}, false},
		{"report-head", strings.Replace(valid, `"report":{`, `"report":{"head":"private-payload-sentinel CredentialCanaryAbCd0123456789",`, 1), []string{"unknown field ***"}, false},
		{"verified-evidence", strings.Replace(valid, `"ok":true`, `"ok":true,"evidence":"private-payload-sentinel token=CredentialCanaryAbCd0123456789"`, 1), []string{"unknown field", "evidence", "report.verified", `"verified":[{"cmd":"go test ./...","ok":true}]`}, false},
		{"unknown-key", strings.Replace(valid, `"v":1`, `"v":1,"TaskFrame.report.changed.0=CredentialCanaryAbCd0123456789":true`, 1), []string{"unknown field", "***"}, false},
		{"report-escape", strings.Replace(valid, `"kind":"result"`, `"kind":"result","report_file":"../../private-path-sentinel/report.md"`, 1), []string{"invalid file reference", "escapes task workdir", "../", "research/report.md", "不授予读取权限"}, false},
		{"changed-escape", strings.Replace(valid, `"changed":[]`, `"changed":["../../private-path-sentinel/report.md"]`, 1), []string{"escapes task workdir", "不授予读取权限"}, false},
		{"artifact-escape", strings.Replace(valid, `"kind":"result"`, `"kind":"result","artifacts":[{"path":"../../private-path-sentinel/report.md","label":"report"}]`, 1), []string{"escapes task workdir", "不授予读取权限"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame, err := parseTaskFrame(tc.input)
			if frame != nil || err == nil {
				t.Fatal("invalid input was accepted")
			}
			var typeError *json.UnmarshalTypeError
			if errors.As(err, &typeError) != tc.typeError {
				t.Fatal("decoder cause changed")
			}
			for _, engine := range []string{"codex", "claude"} {
				t.Run(engine, func(t *testing.T) {
					w, _ := evidenceStream(t, engine)
					writeEvidence(t, w, evidenceText(engine, "invalid", tc.input), evidenceTerminal(engine, false))
					m := evidenceMeta(t)
					original := m.Coordination.Error
					zero := 0
					m.ExitCode = &zero
					finishTask(&m, nil)
					if err := writeTask(m); err != nil {
						t.Fatal(err)
					}
					m = evidenceMeta(t)
					if m.Report != nil || m.Outcome != OutcomeProtocolError || m.Coordination.Error != original || original != err.Error() || !m.Coordination.NativeComplete || m.Status != TaskDone || m.ExitCode == nil || *m.ExitCode != 0 || autoContinueReason(m) != "" {
						t.Fatal("protocol rejection, native exit or continuation semantics changed")
					}
					for _, diagnostic := range []string{original, m.ReportError} {
						for _, want := range tc.want {
							if !strings.Contains(diagnostic, want) {
								t.Fatalf("missing %q in diagnostic %q", want, diagnostic)
							}
						}
						for _, secret := range []string{"private-payload-sentinel", "private-path-sentinel", "CredentialCanaryAbCd0123456789", "314159265358979323846264338327950", "```argo-task"} {
							if strings.Contains(diagnostic, secret) {
								t.Fatal("diagnostic exposed a private input value")
							}
						}
					}
				})
			}
		})
	}
}

func TestTaskReportDiagnosticAbsoluteReference(t *testing.T) {
	t.Parallel()
	path := "/outside-authorized-worktree/report.md"
	frame, err := parseTaskFrame(protocolFrame(t, TaskFrame{Kind: "result", Report: successfulReport(), ReportFile: path}))
	if err != nil || frame == nil || frame.ReportFile != path {
		t.Fatal("absolute reference was rejected or rewritten")
	}
	m := TaskMeta{Status: TaskDone, ProtocolVersion: 1, Report: frame.Report, Coordination: &TaskCoordination{NativeComplete: true}}
	if taskOutcome(m) != OutcomeReportedDone {
		t.Fatal("reference readability changed report completion semantics")
	}
}
