package uibus_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/statefile"
	"loom/internal/uibus"
	"loom/internal/uibus/uibustest"
)

func diagnosticCall(t *testing.T, id string) (uibus.TerminalDiagnostics, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var out uibus.TerminalDiagnostics
	err := control.Call(ctx, "ui.terminal.diagnostics", map[string]string{"id": id}, &out)
	return out, err
}

func diagnosticReport(ev uibus.Event) map[string]any {
	return map[string]any{"schemaVersion": 1, "source": "page-localStorage+xterm-public-api", "hostID": "self", "ws": ev.WS, "id": ev.TargetTerminal,
		"moduleVersion": "0123456789abcdef01234567", "savedScrollback": 20000, "savedReason": "", "settingsScrollback": 10000,
		"scrollback": 5000, "rows": 24, "normal": map[string]int{"baseY": 5000, "length": 5024}, "activeBuffer": "alternate", "opened": true, "released": false, "unavailableReason": ""}
}

func TestTerminalDiagnosticsScopeAndPage(t *testing.T) {
	e := uibustest.New(t)
	other := e.Twin("other")
	e.Terminals["caller"], e.Terminals["target"], e.Terminals["foreign"] = e.WS, e.WS, other
	e.BindRun("run", e.WS)
	page := e.Connect(e.WS, func(ev uibus.Event) (*uibus.Ack, bool) {
		data, _ := json.Marshal(diagnosticReport(ev))
		return &uibus.Ack{ID: ev.ID, OK: true, Result: data}, true
	})
	page.Present()
	for _, c := range []struct {
		name, run, terminal, target string
		ok                          bool
	}{
		{"terminal", "", "caller", "target", true}, {"run", "run", "", "target", true},
		{"both", "run", "caller", "target", true}, {"unbound", "", "", "target", false},
		{"foreign", "", "caller", "foreign", false}, {"missing", "", "caller", "missing", false},
		{"disagree", "run", "foreign", "target", false}, {"unknown-run", "missing", "caller", "target", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("LOOM_RUN_ID", c.run)
			t.Setenv("LOOM_TERMINAL_ID", c.terminal)
			out, err := diagnosticCall(t, c.target)
			if !c.ok {
				if err == nil {
					t.Fatalf("unauthorized result: %+v", out)
				}
				return
			}
			if err != nil || out.Status != "known" || out.ObservedAt == nil || out.SavedScrollback == nil || *out.SavedScrollback != 20000 || out.Normal.Length == nil || *out.Normal.Length != 5024 || *out.ActiveBuffer != "alternate" {
				t.Fatalf("diagnostics: %+v %v", out, err)
			}
			if ev := next(t, page); ev.Op != "terminal.diagnostics" || ev.WS != e.WS || ev.TargetTerminal != "target" || ev.Focus {
				t.Fatalf("event %+v", ev)
			}
		})
	}
	select {
	case ev := <-page.Events:
		t.Fatalf("refused call reached page: %+v", ev)
	default:
	}
}

func TestTerminalDiagnosticsUnknownAndReceiptBounds(t *testing.T) {
	for _, mode := range []string{"no-page", "other-workspace", "not-present", "left", "timeout", "disconnect", "rejected", "wrong-scope", "extra-content", "huge", "missing-values", "released", "unsaved"} {
		t.Run(mode, func(t *testing.T) {
			e := uibustest.New(t)
			e.Bus.Timeout = 100 * time.Millisecond
			e.Terminals["caller"], e.Terminals["target"] = e.WS, e.WS
			t.Setenv("LOOM_TERMINAL_ID", "caller")
			want := "no-current-page"
			if mode != "no-page" {
				ws := e.WS
				if mode == "other-workspace" {
					ws = e.Twin("other")
				}
				var page *uibustest.Page
				page = e.Connect(ws, func(ev uibus.Event) (*uibus.Ack, bool) {
					if mode == "timeout" {
						return nil, false
					}
					if mode == "disconnect" {
						page.Client().Conn.Close(1000, "")
						return nil, false
					}
					r := diagnosticReport(ev)
					switch mode {
					case "wrong-scope":
						r["ws"] = "foreign"
					case "extra-content":
						r["text"] = "PRIVATE-TERMINAL-TEXT"
					case "huge":
						r["text"] = strings.Repeat("x", 5000)
					case "missing-values":
						delete(r, "scrollback")
					case "released":
						r["unavailableReason"], r["released"], r["scrollback"], r["normal"], r["rows"], r["activeBuffer"] = "released", true, nil, nil, nil, nil
					case "unsaved":
						r["savedScrollback"], r["savedReason"] = nil, "not-saved"
					}
					data, _ := json.Marshal(r)
					return &uibus.Ack{ID: ev.ID, OK: mode != "rejected", Error: "PRIVATE-ERROR-TEXT", Result: data}, true
				})
				if mode != "not-present" {
					page.Present()
				}
				if mode == "left" {
					page.Leave()
				}
			}
			switch mode {
			case "timeout":
				want = "page-timeout"
			case "disconnect":
				want = "page-disconnected"
			case "rejected":
				want = "page-rejected"
			case "wrong-scope", "extra-content", "huge", "missing-values":
				want = "invalid-page-report"
			case "released", "unsaved":
				want = "page-values-unavailable"
			}
			out, err := diagnosticCall(t, "target")
			if err != nil || out.Status != "unknown" || out.Reason != want {
				t.Fatalf("%+v %v; want %s", out, err, want)
			}
			data, _ := json.Marshal(out)
			if strings.Contains(string(data), "PRIVATE") || len(data) > 2048 {
				t.Fatalf("unsafe response: %s", data)
			}
			if want != "page-values-unavailable" && (out.SavedScrollback != nil || out.Scrollback != nil || out.ObservedAt != nil) {
				t.Fatalf("unknown guessed values: %+v", out)
			}
		})
	}
}

func diagnosticState(t *testing.T, base string) map[string]string {
	t.Helper()
	state := map[string]string{}
	for _, name := range []string{"config", "state"} {
		err := filepath.WalkDir(filepath.Join(base, name), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			value := fmt.Sprintf("%v %v", info.Mode(), info.ModTime())
			if info.Mode().IsRegular() {
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				value += string(data)
			}
			state[path] = value
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return state
}

func TestTerminalDiagnosticsMetadataReadOnly(t *testing.T) {
	for _, mode := range []string{"legacy", "future", "malformed-workspace", "malformed-manifest", "missing-workspace", "orphan-workspace"} {
		t.Run(mode, func(t *testing.T) {
			e := uibustest.New(t)
			e.BindRun("diagnostic-run", e.WS)
			e.Terminals["target"] = e.WS
			t.Setenv("LOOM_RUN_ID", "diagnostic-run")
			runDir, err := store.Dir("diagnostic-run")
			if err != nil {
				t.Fatal(err)
			}
			paths := []string{filepath.Join(e.Base, "config", "loom", "workspaces.json"), filepath.Join(runDir, "manifest.json")}
			for i, path := range paths {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var record map[string]any
				if err := json.Unmarshal(data, &record); err != nil {
					t.Fatal(err)
				}
				record["version"] = []int{4, 0}[i] // both ordinary loaders would migrate
				if mode == "future" {
					record["version"] = 99
				}
				if i == 0 && mode == "missing-workspace" {
					record["workspaces"] = []any{}
				}
				if i == 0 && mode == "orphan-workspace" {
					record["projects"] = []any{}
				}
				data, err = json.Marshal(record)
				if err != nil {
					t.Fatal(err)
				}
				if i == 0 && mode == "malformed-workspace" || i == 1 && mode == "malformed-manifest" {
					data = []byte("{truncated")
				}
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			before, warnings := diagnosticState(t, e.Base), statefile.Warnings()
			out, err := diagnosticCall(t, "target")
			if mode == "legacy" || mode == "future" {
				if err != nil || out.Status != "unknown" || out.Reason != "no-current-page" || out.SavedScrollback != nil {
					t.Fatalf("scope/no-page: %+v %v", out, err)
				}
			} else if err == nil {
				t.Fatalf("invalid workspace/caller accepted: %+v", out)
			}
			if !reflect.DeepEqual(before, diagnosticState(t, e.Base)) || !reflect.DeepEqual(warnings, statefile.Warnings()) {
				t.Fatal("diagnostic changed metadata, backups, quarantine or health warnings")
			}
		})
	}
}

func TestTerminalDiagnosticsUsesTerminalWSForPreferredWS(t *testing.T) {
	e := uibustest.New(t)
	ws2 := e.Twin("ws2")
	wsOther := e.Twin("ws-other")
	e.BindRun("run-ws2", ws2)
	e.BindRun("run-other", wsOther)

	page := e.Connect(ws2, func(ev uibus.Event) (*uibus.Ack, bool) {
		data, _ := json.Marshal(diagnosticReport(ev))
		return &uibus.Ack{ID: ev.ID, OK: true, Result: data}, true
	})
	page.Present()

	e.Bus.TerminalWS = nil
	e.Bus.TerminalWSFor = func(id, preferredWS string) (string, error) {
		switch id {
		case "caller-ws2":
			return ws2, nil
		case "hc-shared":
			if preferredWS == ws2 {
				return ws2, nil
			}
			return e.WS, nil
		default:
			return "", fmt.Errorf("missing terminal %s", id)
		}
	}

	// Both plain terminal in ws2 and a ws2 run running inside hc-shared succeed.
	for _, tc := range []struct{ name, run, term string }{
		{"plain-ws2", "", "caller-ws2"},
		{"run-in-hc-shared", "run-ws2", "hc-shared"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LOOM_RUN_ID", tc.run)
			t.Setenv("LOOM_TERMINAL_ID", tc.term)
			out, err := diagnosticCall(t, "hc-shared")
			if err != nil || out.Status != "known" || out.WS != ws2 || out.ID != "hc-shared" {
				t.Fatalf("diagnostics: %+v %v", out, err)
			}
			if ev := next(t, page); ev.Op != "terminal.diagnostics" || ev.WS != ws2 || ev.TargetTerminal != "hc-shared" {
				t.Fatalf("event = %+v", ev)
			}
		})
	}

	// Non-matching workspace caller is rejected for both req.Terminal and target ID.
	t.Setenv("LOOM_RUN_ID", "run-other")
	t.Setenv("LOOM_TERMINAL_ID", "hc-shared")
	if out, err := diagnosticCall(t, "hc-shared"); err == nil {
		t.Fatalf("mismatched run with hc-shared unexpectedly succeeded: %+v", out)
	}
	t.Setenv("LOOM_TERMINAL_ID", "")
	if out, err := diagnosticCall(t, "hc-shared"); err == nil {
		t.Fatalf("mismatched run targeting hc-shared unexpectedly succeeded: %+v", out)
	}
}
