package store

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"loom/internal/agent/model"
)

// BG87-01: every write is kept for the run's lifetime; only a failed PTY
// write removes its own line.
func TestAutoInputsKeepEveryWriteAndRemoveOne(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := Create(model.Manifest{ID: "r1"}); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC)
	const n = 51
	for i := range n {
		if err := AppendAutoInput("r1", model.AutoInput{At: t0.Add(time.Duration(i) * time.Minute), Text: "继续", Reason: model.AutoPlanContinue}); err != nil {
			t.Fatal(err)
		}
	}
	list, err := ReadAutoInputs("r1")
	if err != nil || len(list) != n || !list[0].At.Equal(t0) {
		t.Fatalf("kept %d, err %v", len(list), err)
	}
	if err := RemoveAutoInput("r1", t0.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	list, _ = ReadAutoInputs("r1")
	if len(list) != n-1 || slices.ContainsFunc(list, func(in model.AutoInput) bool { return in.At.Equal(t0.Add(10 * time.Minute)) }) {
		t.Fatalf("after remove: %d", len(list))
	}
}

// A record cut inside a multi-byte character is reported and kept as it is:
// no append rewrites it without the broken line.
func TestCorruptAutoInputsAreKept(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := Create(model.Manifest{ID: "r1"}); err != nil {
		t.Fatal(err)
	}
	dir, _ := Dir("r1")
	path := filepath.Join(dir, AutoInputsFile)
	broken := append([]byte(`{"at":"2026-11-06T02:00:00Z","text":"继续","reason":"error_resume"}`+"\n"+`{"at":"2026-11-06T02:01:00Z","text":"继`), []byte("续")[:1]...)
	if err := os.WriteFile(path, broken, 0600); err != nil {
		t.Fatal(err)
	}
	var corrupt *CorruptError
	if _, err := ReadAutoInputs("r1"); !errors.As(err, &corrupt) {
		t.Fatalf("read err = %v", err)
	}
	if err := AppendAutoInput("r1", model.AutoInput{At: time.Now(), Text: "继续"}); !errors.As(err, &corrupt) {
		t.Fatalf("append err = %v", err)
	}
	if b, _ := os.ReadFile(path); string(b) != string(broken) {
		t.Fatal("a corrupt record was rewritten")
	}
}
