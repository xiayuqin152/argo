package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/statefile"
)

func TestManifestReadOnlyDiagnosticsLeaveBackupsUnpinned(t *testing.T) {
	for _, tc := range []struct{ name, raw string }{
		{"syntax", `{"id":`},
		{"field type", `{"version":2,"id":[]}`},
		{"identity", `{"version":2,"id":"another-run"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
			t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
			const id = "broken-run"
			if err := Create(model.Manifest{Version: 2, ID: id}); err != nil {
				t.Fatal(err)
			}
			dirs, err := statefile.DefaultDirs()
			if err != nil {
				t.Fatal(err)
			}
			snap, err := statefile.TakeSnapshot(dirs, statefile.ReasonHourly, "", false)
			if err != nil {
				t.Fatal(err)
			}
			dir, _ := Dir(id)
			path := filepath.Join(dir, "manifest.json")
			if err := os.WriteFile(path, []byte(tc.raw), 0600); err != nil {
				t.Fatal(err)
			}
			warnings := statefile.Warnings()
			_, readErr := ManifestReadOnly(id)
			var corrupt *CorruptError
			if !errors.As(readErr, &corrupt) || corrupt.Path != path || errors.Unwrap(corrupt) == nil {
				t.Fatalf("manifest error identity/cause lost: %v", readErr)
			}
			var fieldType *json.UnmarshalTypeError
			if tc.name == "syntax" && !strings.Contains(errors.Unwrap(corrupt).Error(), "不是有效的 JSON") || tc.name == "field type" && !errors.As(readErr, &fieldType) ||
				tc.name == "identity" && errors.Unwrap(corrupt).Error() != "manifest run id does not match directory" {
				t.Fatalf("manifest decode cause changed: %v", errors.Unwrap(corrupt))
			}
			runs, broken, err := ListReadOnly()
			if err != nil || len(runs) != 0 || len(broken) != 1 || broken[0].Run != id {
				t.Fatalf("read-only listing lost the corrupt record: %+v %+v %v", runs, broken, err)
			}
			want := "argo state restore runs --at " + snap.ID + " --only sessions/" + id + "/manifest.json"
			pinPath := filepath.Join(dirs.BackupRoot(), snap.ID, "pinned")
			for _, diagnostic := range []error{readErr, broken[0]} {
				for range 3 {
					wrapped := fmt.Errorf("scoped manifest: %w", diagnostic)
					var got *CorruptError
					if !errors.As(wrapped, &got) || !errors.Is(wrapped, errors.Unwrap(got)) || !strings.Contains(wrapped.Error(), want) {
						t.Fatalf("wrapped error lost its type, cause or restore command: %v", wrapped)
					}
					if _, err := os.Stat(pinPath); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("read-only manifest diagnostic pinned its backup: %v", err)
					}
				}
			}
			if !reflect.DeepEqual(warnings, statefile.Warnings()) {
				t.Fatal("read-only manifest diagnostic published warnings")
			}
			// Read-only hints must not populate the ordinary cache and prevent
			// an ordinary read from preserving the backup it recommends.
			_, ordinaryErr := Manifest(id)
			if ordinaryErr == nil || !strings.Contains(ordinaryErr.Error(), want) {
				t.Fatalf("ordinary recovery command lost: %v", ordinaryErr)
			}
			pins, err := os.ReadFile(pinPath)
			if err != nil || !strings.Contains(string(pins), "sessions/"+id+"/manifest.json") {
				t.Fatalf("ordinary manifest diagnostic no longer preserves its backup: %s %v", pins, err)
			}
		})
	}
}
