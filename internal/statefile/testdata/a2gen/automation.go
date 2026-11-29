package automation

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func copyOut(t *testing.T, src, dst string) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Dir(dst), 0700)
	if err := os.WriteFile(dst, b, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestA2Gen(t *testing.T) {
	out := os.Getenv("A2GEN_OUT")
	if out == "" {
		t.Skip("A2GEN_OUT unset")
	}
	f := newFixture(t)
	on := true
	if _, err := f.s.UpdateSettings(SettingsPatch{CrossReview: &on}); err != nil {
		t.Fatal(err)
	}
	f.s.mu.Lock()
	err := f.s.saveLocked(savedState{
		Reviews:  map[string]reviewRecord{key("ws", "run-1"): {LastStop: time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC), Revision: "abc123", Rounds: 1}},
		Failures: map[string]failureRecord{key("ws", "repo", "main", "scm", "sig"): {Occurrences: []string{"b1"}, Notified: false}},
		Notices:  []Notice{},
	})
	f.s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	copyOut(t, f.s.opts.ConfigFile, filepath.Join(out, "config", "automation.json"))
	copyOut(t, f.s.opts.StateFile, filepath.Join(out, "state", "automation.json"))
}
