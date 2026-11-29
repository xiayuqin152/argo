package main

import (
	"io"
	"strings"
	"testing"

	"loom/internal/control"
)

func TestUpstreamHelpIsPassiveAndScriptReadable(t *testing.T) {
	var out strings.Builder
	if err := upstreamCommand([]string{"--help"}, &out, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"不调用模型", "upstream status", "--json"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("help lacks %q: %s", want, out.String())
		}
	}
}

func TestUpstreamFlagErrorsAreUsageErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func([]string, io.Writer, io.Writer) error
		args []string
	}{
		{"status bad flag", upstreamStatusCommand, []string{"--no-such-flag"}},
		{"status bad days", upstreamStatusCommand, []string{"--days", "abc"}},
		{"gate bad flag", upstreamGateCommand, []string{"--no-such-flag"}},
		{"gate bad wait", upstreamGateCommand, []string{"--wait", "abc"}},
	} {
		err := tc.run(tc.args, io.Discard, io.Discard)
		if err == nil {
			t.Fatalf("%s: accepted %v", tc.name, tc.args)
		}
		if code := control.ExitCode(err); code != control.CodeUsage {
			t.Fatalf("%s: exit %d, want %d (%v)", tc.name, code, control.CodeUsage, err)
		}
	}
}
