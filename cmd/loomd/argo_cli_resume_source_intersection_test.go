package main

import (
	"io"
	"strings"
	"testing"
)

func TestArgoCLIResumeSourceFlags(t *testing.T) {
	for _, spec := range argoCommands {
		if spec.group != "session" || spec.action != "resume-check" {
			continue
		}
		flags, values, _, _, _ := argoResourceFlags(spec)
		flags.SetOutput(io.Discard)
		if err := flags.Parse([]string{"--source", "opaque-source", "--engine", "codex", "--workspace", "fixture"}); err != nil {
			t.Fatal(err)
		}
		if spec.method != "GET" || spec.path != "/api/sessions/{id}/resume-check" || *values["?source"].(*string) != "opaque-source" {
			t.Fatalf("source not a read-only query flag: %+v", spec)
		}
		for _, denied := range []string{"run", "data", "file", "args", "env", "prompt"} {
			t.Run(denied, func(t *testing.T) {
				if flags.Lookup(denied) != nil {
					t.Fatalf("unapproved flag %s", denied)
				}
			})
		}
		var help strings.Builder
		argoResourceUsage(spec, "session", &help)
		if !strings.Contains(help.String(), "--source") {
			t.Fatal("source absent from help")
		}
		return
	}
	t.Fatal("resume-check spec missing")
}
