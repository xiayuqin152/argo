package statefile

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestLoadReadOnlyPreservesFilesAndWarnings(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		invalid   bool
	}{
		{"old", `["a"]`, false},
		{"future", `{"version":99,"items":["a"]}`, false},
		{"damaged", `{truncated`, true},
		{"bad migration", `{"bad":true}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kind := sampleKind()
			path := filepath.Join(t.TempDir(), "record.json")
			write(t, path, tc.raw)
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			warnings := Warnings()
			doc, err := kind.LoadReadOnly(path)
			var unreadable *UnreadableError
			if tc.invalid {
				if !errors.As(err, &unreadable) {
					t.Fatalf("invalid read: %+v %v", doc, err)
				}
			} else if err != nil || len(decodeSample(t, doc).Items) != 1 {
				t.Fatalf("read: %+v %v", doc, err)
			}
			after, err := os.Stat(path)
			if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) || read(t, path) != tc.raw || len(siblings(t, path, ".")) != 0 || !reflect.DeepEqual(warnings, Warnings()) {
				t.Fatal("read-only load changed the file, created a backup, or published a warning")
			}
			if tc.name == "future" && (doc.Warning == nil || !doc.ReadOnly) {
				t.Fatal("future warning was not returned to the scoped caller")
			}
			if tc.name == "future" {
				ordinary, err := kind.Load(path)
				if err != nil || ordinary.Warning == nil || len(Warnings()) != len(warnings)+1 {
					t.Fatalf("ordinary load lost its published warning: %+v %v", ordinary, err)
				}
			}
			if tc.name == "old" {
				if _, err := kind.Load(path); err != nil || len(siblings(t, path, ".pre-v2-")) != 1 {
					t.Fatalf("ordinary load lost its migration behavior: %v", err)
				}
			}
		})
	}
}
