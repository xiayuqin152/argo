package server

import (
	"strings"
	"testing"

	"loom/internal/argocli"
)

// The approval card for the doctor's settings fix names the file and what
// changes, so the user decides on the file and the one key rather than on a
// bare path and revision.
func TestApprovalSummaryNamesTheSettingsFileAndKey(t *testing.T) {
	route, ok := argocli.LookupRoute("POST /api/doctor/cli-env/fix")
	if !ok {
		t.Fatal("route missing")
	}
	for _, c := range []struct{ file, key, backup, other string }{
		{"/home/u/.claude/settings.json", "env.PATH", "settings.json.bak", "config.toml"},
		{"/home/u/.codex/config.toml", "shell_environment_policy.set.PATH", "config.toml.bak", "settings.json"},
	} {
		got := (&Server{}).approvalSummary(argocli.Request{Method: "POST", Path: route.Pattern[len("POST "):], Body: []byte(`{"file":"` + c.file + `","revision":"abc"}`)}, route)
		for _, want := range []string{c.file, c.key, "只改这一个键", c.backup} {
			if !strings.Contains(got, want) {
				t.Errorf("summary lacks %q: %s", want, got)
			}
		}
		if strings.Contains(got, c.other) {
			t.Errorf("summary names the other CLI's file %q: %s", c.other, got)
		}
	}
}
