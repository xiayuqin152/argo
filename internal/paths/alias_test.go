package paths

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// A root's resolved spelling comes from its nearest existing ancestor, so a
// removed task worktree under a symlinked home still matches the resolved
// cwd its CLI recorded (BG61-03).
func TestSpellings(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "srvdata", "u")
	if err := os.MkdirAll(filepath.Join(real, "repo"), 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "home-u")
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	realBase, err := filepath.EvalSymlinks(base) // macOS /tmp is itself a link
	if err != nil {
		t.Fatal(err)
	}
	realU := filepath.Join(realBase, "srvdata", "u")
	for _, tc := range []struct {
		in       string
		want     []string
		complete bool
	}{
		{filepath.Join(alias, "repo"), []string{filepath.Join(alias, "repo"), filepath.Join(realU, "repo")}, true},
		{filepath.Join(alias, "wt", "gone"), []string{filepath.Join(alias, "wt", "gone"), filepath.Join(realU, "wt", "gone")}, false},
		{filepath.Join(realU, "repo") + "/", []string{filepath.Join(realU, "repo")}, true},
		{filepath.Join(realU, "gone"), []string{filepath.Join(realU, "gone")}, false},
	} {
		if got := Spellings(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("Spellings(%s) = %v, want %v", tc.in, got, tc.want)
		}
		want := tc.want[len(tc.want)-1]
		if got, complete := CanonicalWithStatus(tc.in); got != want || complete != tc.complete {
			t.Errorf("CanonicalWithStatus(%s) = (%q, %t), want (%q, %t)", tc.in, got, complete, want, tc.complete)
		}
	}
}
