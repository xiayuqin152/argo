package providers

import "testing"

// The wrapper's own native home comes only from its last simple assignment,
// expanding $HOME, ${HOME}, ~ and ${VAR:-default}; other substitutions are not
// evidence.
func TestUsageScriptHomeExpandsSimpleAssignments(t *testing.T) {
	home := "/h"
	env := map[string]string{"CUSTOM_HOME": "/from/env"}
	for _, tc := range []struct {
		name, script string
		want         string
		ok           bool
	}{
		{"default variable", "#!/bin/sh\n# reads $CODEX_HOME/agents\n# CODEX_HOME=/not/this\nexport CODEX_HOME=\"${CUSTOM_HOME_FALLBACK:-$HOME/.custom-codex}\"\nexec codex \"$@\"\n", "/h/.custom-codex", true},
		{"set default variable", "#!/bin/sh\nexport CODEX_HOME=${CUSTOM_HOME:-$HOME/x}\n", "/from/env", true},
		{"tilde and braces", "#!/bin/sh\nCODEX_HOME='~/a'\nCODEX_HOME=${HOME}/b\n", "/h/b", true},
		{"command substitution", "#!/bin/sh\nexport CODEX_HOME=\"$(mktemp -d)\"\n", "", false},
		{"other variable", "#!/bin/sh\nexport CODEX_HOME=\"$XDG_DATA_HOME/codex\"\n", "", false},
		{"relative", "#!/bin/sh\nexport CODEX_HOME=codex\n", "", false},
		{"comment only", "#!/bin/sh\n# export CODEX_HOME=/x\nexec codex\n", "", false},
	} {
		got, ok := usageScriptHome([]byte(tc.script), "CODEX_HOME", home, func(k string) string { return env[k] })
		if got != tc.want || ok != tc.ok {
			t.Errorf("%s: got %q %v, want %q %v", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}
