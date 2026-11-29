package review

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// UD-13: the notes store writes a repository's file only when its content
// changes, never creates one for a repository without threads, marks or a
// review point, and removes a file left with nothing (the {repo, notes:null}
// files 131 repositories got). A failed write leaves no stray file.
func TestNotesWriteOnlyChanges(t *testing.T) {
	n := &Notes{dir: t.TempDir(), now: time.Now}
	repo := "/w/r"
	file := n.file(RepoKey(repo))
	stat := func() os.FileInfo {
		info, err := os.Stat(file)
		if err != nil {
			return nil
		}
		return info
	}
	same := func(what string, before os.FileInfo) {
		t.Helper()
		if after := stat(); (before == nil) != (after == nil) || before != nil && !os.SameFile(before, after) {
			t.Fatalf("%s rewrote or created the notes file", what)
		}
	}
	// Nothing for a repository nobody used.
	for _, op := range []struct {
		what string
		do   func() error
	}{
		{"listing an unused repository", func() error {
			_, err := n.relocate(repo, func(string, string) ([]string, bool) { return nil, false })
			return err
		}},
		{"clearing a mark that is not there", func() error { return n.SetViewed(repo, "a.go", "") }},
	} {
		if err := op.do(); err != nil {
			t.Fatal(err)
		}
		same(op.what, nil)
	}
	note, err := n.Create(repo, NewNote{Path: "a.go", StartLine: 1, EndLine: 1, Body: "这里"}, AuthorUser, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := n.SetViewed(repo, "a.go", "b1"); err != nil {
		t.Fatal(err)
	}
	// No-op edits keep the file as it is.
	read, open := true, false
	for _, op := range []struct {
		what string
		do   func() error
	}{
		{"marking the same blob viewed again", func() error { return n.SetViewed(repo, "a.go", "b1") }},
		{"marking a read thread read", func() error { _, err := n.Update(note.ID, Patch{Read: &read}); return err }},
		{"reopening an open thread", func() error { _, err := n.Update(note.ID, Patch{Resolved: &open}); return err }},
	} {
		before := stat()
		time.Sleep(10 * time.Millisecond)
		if err := op.do(); err != nil {
			t.Fatal(err)
		}
		same(op.what, before)
	}
	// A real change is written; a file left empty is removed.
	before := stat()
	if err := n.SetViewed(repo, "a.go", "b2"); err != nil {
		t.Fatal(err)
	}
	if after := stat(); after == nil || os.SameFile(before, after) {
		t.Fatal("a new viewed blob was not written")
	}
	if err := n.SetViewed(repo, "a.go", ""); err != nil {
		t.Fatal(err)
	}
	if err := n.Delete(note.ID); err != nil {
		t.Fatal(err)
	}
	same("deleting the last thread", nil)
	// A legacy empty file goes away at its next update.
	if err := os.WriteFile(file, []byte(`{"repo":"/w/r","notes":null}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := n.SetViewed(repo, "b.go", ""); err != nil {
		t.Fatal(err)
	}
	same("updating a legacy empty file", nil)
	// A write that fails leaves neither the file nor a temporary one.
	if err := os.Chmod(n.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(n.dir, 0o700) })
	if _, err := n.Create(repo, NewNote{Path: "a.go", StartLine: 1, EndLine: 1, Body: "x"}, AuthorUser, ""); err == nil {
		t.Fatal("a write into a read-only directory succeeded")
	}
	os.Chmod(n.dir, 0o700)
	// (The D68 upgrade backup of the legacy file above is kept on purpose.)
	left, _ := filepath.Glob(filepath.Join(n.dir, "*"))
	for _, p := range left {
		if !strings.Contains(filepath.Base(p), ".pre-v") {
			t.Fatalf("a failed write left %v", left)
		}
	}
	// It is retried on the next change.
	if _, err := n.Create(repo, NewNote{Path: "a.go", StartLine: 1, EndLine: 1, Body: "x"}, AuthorUser, ""); err != nil || stat() == nil {
		t.Fatalf("retry after a failed write: %v", err)
	}
}
