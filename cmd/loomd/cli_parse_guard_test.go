package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every command parses flags through parseCommand so usage errors are exit 2
// and -h is exit 0. This guard catches a new command that calls FlagSet.Parse
// directly; exceptions carry an explicit `cli-parse-exception:` comment.
func TestNoDirectFlagSetParsing(t *testing.T) {
	direct := regexp.MustCompile(`\.Parse\(args`)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || filepath.Base(name) == "cli_usage.go" {
			continue
		}
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if direct.Match(b) && !strings.Contains(string(b), "cli-parse-exception:") {
			t.Errorf("%s calls FlagSet.Parse directly; use parseCommand (or add a documented cli-parse-exception)", name)
		}
	}
}
