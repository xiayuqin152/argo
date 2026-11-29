package paths

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCanonicalResolvesNearestExistingAncestor(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real", "home")
	if err := os.MkdirAll(real, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(realBase, "real", "home", "missing", "child")
	if got := Canonical(filepath.Join(alias, "missing", "child")); got != want {
		t.Fatalf("Canonical(alias/missing/child) = %q, want %q", got, want)
	}
	if got := Canonical(""); got != "" {
		t.Fatalf("Canonical(empty) = %q", got)
	}
}

func TestSameDir(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(real, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		a, b string
		want bool
	}{
		{"symlink alias", real, alias, true},
		{"missing child below alias", filepath.Join(real, "future", "session"), filepath.Join(alias, "future", "session"), true},
		{"different directory", real, base, false},
		{"empty left", "", real, false},
		{"empty right", real, "", false},
		{"both empty", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := SameDir(tc.a, tc.b); got != tc.want {
				t.Fatalf("SameDir(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
		})
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if !SameDir("relative", filepath.Join(cwd, "relative")) {
		t.Fatal("a relative path and its absolute spelling must match")
	}
}
