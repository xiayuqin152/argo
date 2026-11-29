package providers

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/install"
)

// A queued or drained task runs later, after upgrades may have pruned the
// version that recorded it: spawnTaskRunner must start the install link, not
// the versioned path stored in the task record.
func TestTaskRunnerUsesTheInstallLink(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	out := filepath.Join(dir, "runner-argv")
	t.Setenv("ARGV_OUT", out)
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, ".local", "share"))
	l, err := install.DefaultLayout()
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "loomd.src")
	// Write to a private temp file and rename it into place: a plain `>` makes
	// the destination visible (empty) before printf runs, and the test's poll
	// could read that empty file under load.
	if err := os.WriteFile(src, []byte("#!/bin/sh\ntmp=\"$ARGV_OUT.$$\"\nprintf '%s\\n' \"$0\" > \"$tmp\" && mv \"$tmp\" \"$ARGV_OUT\"\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	v1, err := l.Install(src, "v1")
	if err != nil {
		t.Fatal(err)
	}
	meta := TaskMeta{
		ID: "runner-link", CLI: "claude", Engine: "claude", Status: TaskRunning,
		Workdir: dir, Executable: filepath.Join(v1, "argo"),
	}
	writeTaskFixture(t, meta, "prompt")
	if _, err := spawnTaskRunner(meta); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, err := os.ReadFile(out)
		if err == nil {
			if got := string(b); got != l.Link+"\n" {
				t.Fatalf("runner started %q, want the install link %q", got, l.Link)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("runner did not start: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
