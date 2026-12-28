package usage

import (
	"os"
	"path/filepath"
	"testing"
)

// InspectStatusLine keeps the existing ownsSettings rules and adds the
// wrapper statusLine facts the doctor needs (whether a script passes its own
// --settings and whether it references LOOM_STATUSLINE_SETTINGS).
func TestInspectStatusLineWrapperSupport(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	native := fakeCLI(t, bin, "claude-native", "\x7fELF-native-claude")
	nodeEntry := fakeCLI(t, bin, "claude-node", "#!/usr/bin/env node\n// --settings appears in Claude Code's help\n")
	direct := fakeCLI(t, bin, "wrap-plain", "#!/bin/sh\nexec claude --model x \"$@\"\n")
	unmerged := fakeCLI(t, bin, "claude-spcc", "#!/bin/sh\nSECRET=do-not-print\nexec claude --settings \"$CFG\" \"$@\"\n")
	merged := fakeCLI(t, bin, "claude-merged", "#!/bin/sh\ncfg=${LOOM_STATUSLINE_SETTINGS:-}\nexec claude --settings \"$OUT\" \"$@\"\n")
	missing := filepath.Join(bin, "missing-claude")

	cases := []struct {
		name string
		cli  string
		args []string
		env  [][]string
		want StatusLineSupport
	}{
		{name: "native binary", cli: native, want: StatusLineSupport{Path: native, Readable: true}},
		{name: "node entry script", cli: nodeEntry, want: StatusLineSupport{Path: nodeEntry, Readable: true}},
		{name: "plain wrapper without --settings", cli: direct, want: StatusLineSupport{Path: direct, Readable: true}},
		{name: "wrapper passing --settings", cli: unmerged, want: StatusLineSupport{Path: unmerged, Readable: true, Wrapper: true}},
		{name: "wrapper merging statusLine", cli: merged, want: StatusLineSupport{Path: merged, Readable: true, Wrapper: true, MergesStatusLine: true}},
		{name: "profile --settings", cli: native, args: []string{"--settings", "/tmp/user.json"}, want: StatusLineSupport{Path: native, Readable: true, ProfileSettings: true}},
		{name: "profile --settings after --", cli: native, args: []string{"--", "--settings", "/tmp/user.json"}, want: StatusLineSupport{Path: native, Readable: true}},
		{name: "wrapper found on launch PATH", cli: "claude-spcc", env: [][]string{{"PATH=" + bin}}, want: StatusLineSupport{Path: unmerged, Readable: true, Wrapper: true}},
		{name: "missing CLI stays unknown", cli: missing, want: StatusLineSupport{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got StatusLineSupport
			if len(tc.env) > 0 {
				got = InspectStatusLine(tc.cli, tc.args, tc.env...)
			} else {
				got = InspectStatusLine(tc.cli, tc.args)
			}
			if got != tc.want {
				t.Fatalf("InspectStatusLine = %+v, want %+v", got, tc.want)
			}
			wantOwns := tc.want.ProfileSettings || tc.want.Wrapper || !tc.want.Readable
			if got.OwnsSettings() != wantOwns {
				t.Fatalf("OwnsSettings() = %v, want %v", got.OwnsSettings(), wantOwns)
			}
			if tc.name != "wrapper found on launch PATH" {
				if owns := ownsSettings(tc.cli, tc.args); owns != wantOwns {
					t.Fatalf("ownsSettings = %v, want %v (legacy rule)", owns, wantOwns)
				}
			}
		})
	}
	// LaunchArgs' environ resolution and InspectStatusLine must agree on the
	// same launch PATH; inspect never runs the CLI or changes the file.
	before, err := os.ReadFile(unmerged)
	if err != nil {
		t.Fatal(err)
	}
	if owns := ownsSettings("claude-spcc", nil, []string{"PATH=" + bin}); !owns {
		t.Fatal("ownsSettings did not see the wrapper on the launch PATH")
	}
	after, err := os.ReadFile(unmerged)
	if err != nil || string(after) != string(before) {
		t.Fatalf("InspectStatusLine changed the CLI file: %v", err)
	}
}
