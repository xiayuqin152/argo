package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"loom/internal/control"
	"loom/internal/uibus"
	"loom/internal/uibus/uibustest"
)

func TestTerminalDiagnosticsCLI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := uibustest.New(t)
	e.Terminals["caller"], e.Terminals["target"] = e.WS, e.WS
	t.Setenv("LOOM_TERMINAL_ID", "caller")
	var out, errout bytes.Buffer
	// Both CLI entrypoints use terminalRun; no pty output method is registered
	// in this fixture, so accidentally falling through to a text read fails.
	if err := terminalRun([]string{"read", "target", "--diagnostics", "--json"}, &out, &errout); err != nil {
		t.Fatal(err)
	}
	var d uibus.TerminalDiagnostics
	if err := json.Unmarshal(out.Bytes(), &d); err != nil || d.Status != "unknown" || d.Reason != "no-current-page" {
		t.Fatalf("%s %v", out.String(), err)
	}
	page := e.Connect(e.WS, func(ev uibus.Event) (*uibus.Ack, bool) {
		data, _ := json.Marshal(map[string]any{"schemaVersion": 1, "source": "page-localStorage+xterm-public-api", "hostID": "self", "ws": ev.WS, "id": ev.TargetTerminal,
			"savedScrollback": 10000, "savedReason": "", "settingsScrollback": 20000, "scrollback": 5000, "rows": 30,
			"normal": map[string]int{"baseY": 5000, "length": 5030}, "activeBuffer": "normal", "opened": true, "unavailableReason": ""})
		return &uibus.Ack{ID: ev.ID, OK: true, Result: data}, true
	})
	page.Present()
	out.Reset()
	if err := argoCLI([]string{"terminal", "read", "target", "--diagnostics"}, strings.NewReader(""), &out, &errout); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out.Bytes(), &d); err != nil || d.Status != "known" || *d.Normal.Length != 5030 {
		t.Fatalf("%s %v", out.String(), err)
	}
	for _, flags := range [][]string{{"--screen"}, {"--screen=false"}, {"--lines=0"}, {"--since=0"}} {
		if err := terminalRun(append([]string{"read", "target", "--diagnostics"}, flags...), &out, &errout); control.ExitCode(err) != control.CodeUsage {
			t.Fatalf("%v: %v", flags, err)
		}
	}
}
