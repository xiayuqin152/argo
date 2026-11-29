package uibus_test

import (
	"encoding/json"
	"testing"

	"loom/internal/uibus"
	"loom/internal/uibus/uibustest"
)

func TestTerminalDiagnosticsSwitchTiming(t *testing.T) {
	for _, mode := range []string{"complete", "pending", "partial", "same-grid-no-fence", "same-grid-false-parsed", "unobserved", "foreign-host", "foreign-workspace", "foreign-terminal", "backwards", "gap", "missing-request", "negative", "complete-without-frame", "bad-reason", "extra-text"} {
		t.Run(mode, func(t *testing.T) {
			e := uibustest.New(t)
			e.Terminals["caller"], e.Terminals["target"] = e.WS, e.WS
			t.Setenv("LOOM_TERMINAL_ID", "caller")
			page := e.Connect(e.WS, func(ev uibus.Event) (*uibus.Ack, bool) {
				r := diagnosticReport(ev)
				s := map[string]any{"source": "page-terminal-switch", "hostID": "self", "ws": ev.WS, "id": ev.TargetTerminal, "sequence": 1, "requestedAt": 100.5,
					"status": "complete", "reason": "", "revealMs": 1, "outputFlushMs": 2, "outputParsedMs": 30, "gridMs": 31, "nextFrameMs": 48}
				switch mode {
				case "pending":
					s["status"], s["outputParsedMs"], s["gridMs"], s["nextFrameMs"] = "pending", nil, nil, nil
				case "partial":
					s["status"], s["reason"], s["nextFrameMs"] = "partial", "not-visible", nil
				case "same-grid-no-fence", "same-grid-false-parsed":
					s["status"], s["reason"], s["outputParsedMs"], s["gridMs"], s["nextFrameMs"] = "partial", "same-grid-no-fence", nil, nil, nil
					if mode == "same-grid-false-parsed" {
						s["outputParsedMs"] = 30
					}
				case "foreign-host":
					s["hostID"] = "other"
				case "foreign-workspace":
					s["ws"] = "other"
				case "foreign-terminal":
					s["id"] = "other"
				case "backwards":
					s["gridMs"] = 20
				case "gap":
					s["outputParsedMs"] = nil
				case "missing-request":
					delete(s, "requestedAt")
				case "negative":
					s["requestedAt"] = -1
				case "complete-without-frame":
					s["nextFrameMs"] = nil
				case "bad-reason":
					s["status"], s["reason"], s["nextFrameMs"] = "partial", "PRIVATE-ERROR-TEXT", nil
				case "extra-text":
					s["text"] = "PRIVATE-TERMINAL-TEXT"
				}
				if mode != "unobserved" {
					r["switchTiming"] = s
				}
				data, _ := json.Marshal(r)
				return &uibus.Ack{ID: ev.ID, OK: true, Result: data}, true
			})
			page.Present()
			out, err := diagnosticCall(t, "target")
			if err != nil {
				t.Fatal(err)
			}
			valid := mode == "complete" || mode == "pending" || mode == "partial" || mode == "same-grid-no-fence" || mode == "unobserved"
			if valid {
				if out.Status != "known" || (mode == "unobserved") != (out.SwitchTiming == nil) {
					t.Fatalf("valid observation: %+v", out)
				}
			} else if out.Status != "unknown" || out.Reason != "invalid-page-report" || out.SwitchTiming != nil {
				t.Fatalf("invalid timing must stay unknown without its payload: %+v", out)
			}
		})
	}
}
