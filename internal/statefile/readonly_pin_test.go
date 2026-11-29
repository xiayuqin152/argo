package statefile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestReadOnlyDiagnosticsLeaveBackupsUnpinned(t *testing.T) {
	for _, tc := range []struct {
		name, raw             string
		migration, old, ioErr bool
	}{
		{name: "corrupt", raw: "{"},
		{name: "empty", raw: ""},
		{name: "migration", raw: `{"version":1}`, migration: true},
		{name: "too-old warning", raw: `{"version":1}`, old: true},
		{name: "read error", ioErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
			dirs, err := DefaultDirs()
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dirs.State, "pinned", "record", "m.json")
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			write(t, path, `{"version":2}`)
			snap, err := TakeSnapshot(dirs, ReasonHourly, "", false)
			if err != nil {
				t.Fatal(err)
			}
			kind := *testRunsInPlace
			if tc.migration {
				kind.Steps = []Step{{From: 1, Up: func([]byte) ([]byte, error) {
					return nil, errors.New("fixture migration rejected")
				}}}
			}
			if tc.old {
				kind.Steps = nil
			}
			if tc.ioErr {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			} else {
				write(t, path, tc.raw)
			}
			warnings := Warnings()
			want := "argo state restore tpin --at " + snap.ID + " --only pinned/record/m.json"
			for range 3 {
				doc, err := kind.LoadReadOnly(path)
				var text string
				if tc.old {
					if err != nil || doc.Warning == nil {
						t.Fatalf("missing old-version warning: %+v %v", doc, err)
					}
					text = doc.Warning.Message
				} else {
					var unreadable *UnreadableError
					wrapped := fmt.Errorf("wrapped: %w", err)
					if !errors.As(wrapped, &unreadable) || errors.Unwrap(unreadable) == nil {
						t.Fatalf("unreadable error identity/cause lost: %v", wrapped)
					}
					text = fmt.Sprintf("%v", wrapped)
				}
				if !strings.Contains(text, want) {
					t.Fatalf("actionable restore hint missing: %q", text)
				}
				if snapshotPinned(t, dirs, snap.ID) || !reflect.DeepEqual(warnings, Warnings()) {
					t.Fatal("read-only diagnostic pinned a backup or published a warning")
				}
			}
			// A read-only hint must not populate the ordinary hint cache and
			// suppress the pin when an ordinary operation follows it.
			doc, err := kind.Load(path)
			text := ""
			if err != nil {
				text = err.Error()
			} else if doc.Warning != nil {
				text = doc.Warning.Message
			}
			if !strings.Contains(text, want) || !snapshotPinned(t, dirs, snap.ID) {
				t.Fatalf("ordinary recovery no longer preserves its backup: %q", text)
			}
		})
	}
}
