package store

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"loom/internal/statefile"
)

func TestManifestReadOnlyLimited(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir, _ := Dir("observed-run")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "manifest.json")
	for _, tc := range []struct {
		name, input string
		limit       int64
		invalid     bool
	}{
		{"legacy", `{"id":"observed-run"}`, 100, false},
		{"identity", `{"version":1,"id":"other-run"}`, 100, true},
		{"corrupt", `{broken`, 100, true},
		{"over-limit", `{"id":"observed-run"}`, 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.input), 0600); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			warnings := statefile.Warnings()
			m, n, err := ManifestReadOnlyLimited("observed-run", tc.limit)
			if (err != nil) != tc.invalid || n != min(int64(len(tc.input)), tc.limit+1) || !tc.invalid && (m.ID != "observed-run" || m.Version != manifestKind.Current) {
				t.Fatalf("manifest observation: %+v n=%d error=%v", m, n, err)
			}
			after, err := os.Stat(path)
			data, readErr := os.ReadFile(path)
			files, listErr := os.ReadDir(dir)
			if err != nil || readErr != nil || listErr != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) || string(data) != tc.input || len(files) != 1 || !reflect.DeepEqual(warnings, statefile.Warnings()) {
				t.Fatal("manifest observation changed file/backup/warnings")
			}
		})
	}
}
