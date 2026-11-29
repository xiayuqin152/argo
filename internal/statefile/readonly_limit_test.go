package statefile

import (
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
)

func TestLoadReadOnlyLimit(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		limit       int64
		invalid     bool
	}{
		{"legacy", `["old"]`, 100, false},
		{"future", `{"version":99,"items":["saved"]}`, 100, false},
		{"corrupt", `{broken`, 100, true},
		{"over-limit", `["too long"]`, 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			write(t, path, tc.input)
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			warnings := Warnings()
			k := sampleKind()
			doc, n, err := k.LoadReadOnlyLimit(path, tc.limit)
			if (err != nil) != tc.invalid || n != min(int64(len(tc.input)), tc.limit+1) {
				t.Fatalf("bounded quiet decode: %+v n=%d error=%v", doc, n, err)
			}
			if !tc.invalid && len(decodeSample(t, doc).Items) != 1 {
				t.Fatal("bounded quiet read lost saved content")
			}
			after, err := os.Stat(path)
			if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) || read(t, path) != tc.input || len(siblings(t, path, ".")) != 0 || !reflect.DeepEqual(warnings, Warnings()) {
				t.Fatal("bounded observation changed file/backup/warnings")
			}
		})
	}
	t.Run("fifo", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "fifo")
		if err := syscall.Mkfifo(path, 0600); err != nil {
			t.Fatal(err)
		}
		k := sampleKind()
		if _, n, err := k.LoadReadOnlyLimit(path, 10); err == nil || n != 0 {
			t.Fatalf("bounded quiet read accepted FIFO: %d %v", n, err)
		}
	})
}
