package usagestats

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestUnchangedExpiredFileKeepsItsHead covers US-14: an expired transcript
// whose size and mtime did not change keeps the stored prefix hash instead of
// reading its 4 KB head on every scan. The file is made unreadable after the
// first scan, so any re-read loses the hash.
func TestUnchangedExpiredFileKeepsItsHead(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	old := filepath.Join(claude, "projects", "-w", "old.jsonl")
	writeFile(t, old, claudeRecord("o", "2026-10-01T12:00:00+08:00", "/w", "m1", 1, 0, 0, 0))
	stamp := time.Date(2026, 10, 1, 12, 0, 0, 0, fixedNow().Location())
	if err := os.Chtimes(old, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	svc := newTestService(t, claude, codex, "")
	scan(t, svc)
	head := svc.files[old].Head
	if head == "" {
		t.Fatal("first scan stored no head")
	}
	if err := os.Chmod(old, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(old, 0600) })
	scan(t, svc)
	if got := svc.files[old].Head; got != head {
		t.Fatalf("unchanged expired file was re-read: head %q, want %q", got, head)
	}

	// A touched expired file (mtime changed, still before the window) is
	// hashed again.
	if err := os.Chmod(old, 0600); err != nil {
		t.Fatal(err)
	}
	appendFile(t, old, "x\n")
	if err := os.Chtimes(old, stamp.Add(time.Hour), stamp.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	if st := svc.files[old]; st.Size == int64(len(claudeRecord("o", "2026-10-01T12:00:00+08:00", "/w", "m1", 1, 0, 0, 0))) || st.Head == "" {
		t.Fatalf("changed expired file not re-stat'ed: %+v", st)
	}
}
