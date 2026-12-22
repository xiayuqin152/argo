package review

import (
	"bytes"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/statefile"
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
	if err := n.SetViewed(repo, "a.go", "b1"); err != nil {
		t.Fatal(err)
	}
	note, err := n.Create(repo, NewNote{
		Path: "a.go", StartLine: 1, EndLine: 1, Body: "这里",
		Anchor: Anchor{Before: []string{}, Selected: "x", After: []string{}},
	}, AuthorUser, "")
	if err != nil {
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

func TestNoteIDCollision(t *testing.T) {
	f := notesFile{Repo: "/repo"}
	prefix := RepoKey(f.Repo) + "-"
	f.Notes = []Note{{ID: prefix + "00000001"}}
	id, err := f.newID(bytes.NewReader([]byte{0, 0, 0, 1, 0, 0, 0, 2}))
	if err != nil || id != prefix+"00000002" {
		t.Fatalf("ID after collision = %s, %v", id, err)
	}
}

func TestNotesRejectInconsistentRecords(t *testing.T) {
	n := openNotesAt(t.TempDir())
	const repo = "/repo"
	key := RepoKey(repo)
	id := key + "-00000001"
	for name, corrupt := range map[string]func(*notesFile){
		"old repo":     func(f *notesFile) { f.Repo = "/old" },
		"foreign row":  func(f *notesFile) { f.Notes[0].Repo = "/other" },
		"foreign id":   func(f *notesFile) { f.Notes[0].ID = RepoKey("/other") + "-00000001" },
		"bad path":     func(f *notesFile) { f.Notes[0].Path = "../a" },
		"bad range":    func(f *notesFile) { f.Notes[0].StartLine = 0 },
		"empty thread": func(f *notesFile) { f.Notes[0].Messages = nil },
		"duplicate":    func(f *notesFile) { f.Notes = append(f.Notes, f.Notes[0]) },
	} {
		t.Run(name, func(t *testing.T) {
			f := notesFile{Version: 1, Repo: repo, Notes: []Note{{
				ID: id, Repo: repo, Path: "a", StartLine: 1, EndLine: 1, Side: SideNew,
				Messages: []Message{{Author: AuthorUser, Body: "question"}},
			}}}
			corrupt(&f)
			raw := jsonOf(t, f)
			write(t, n.file(key), raw)
			if _, err := n.List(repo, "", false); err == nil {
				t.Fatal("accepted inconsistent thread")
			}
			if err := n.MarkSent([]string{id}, nil, nil); err == nil {
				t.Fatal("marked inconsistent thread sent")
			}
			if b, err := os.ReadFile(n.file(key)); err != nil || string(b) != raw {
				t.Fatalf("rewrote inconsistent file: %v", err)
			}
		})
	}
}

func TestRelocateStaleLineNumber(t *testing.T) {
	note := Note{StartLine: math.MaxInt, EndLine: math.MaxInt, Anchor: Anchor{Selected: "a\nb"}}
	if _, _, ok := Relocate([]string{"x"}, note); ok {
		t.Fatal("matched an out-of-range selection")
	}
}

func TestNoteUpdateAtomic(t *testing.T) {
	e := newRootEnv(t)
	var note Note
	const notes = "/api/review/notes"
	if code := e.do(t, "POST", notes, map[string]any{"ws": e.ws.ID, "repo": e.pack, "path": "src/app.go", "startLine": 1, "endLine": 1, "body": "question"}, &note); code != http.StatusCreated {
		t.Fatal(code)
	}
	url := notes + "/" + note.ID
	patch := map[string]any{"ws": e.ws.ID, "reanchor": Lines{3, 3}, "body": " "}
	if code := e.do(t, "PUT", url, patch, nil); code != http.StatusBadRequest {
		t.Fatalf("invalid patch: %d", code)
	}
	var got Note
	if code := e.do(t, "GET", url+"?ws="+e.ws.ID, nil, &got); code != 200 || got.StartLine != 1 || !got.Updated.Equal(note.Updated) {
		t.Fatalf("failed edit moved the anchor: %d, line %d", code, got.StartLine)
	}
	patch["body"] = "revised"
	if code := e.do(t, "PUT", url, patch, &got); code != 200 || got.StartLine != 3 || got.Anchor.Selected != "func A() {}" || got.Messages[0].Body != "revised" {
		t.Fatalf("combined edit: %d, %+v", code, got)
	}
}

func TestRefreshKeepsConcurrentReanchor(t *testing.T) {
	n := openNotesAt(t.TempDir())
	note, err := n.Create("/repo", NewNote{
		Path: "a.go", StartLine: 1, EndLine: 1, Body: "?", Anchor: Anchor{Selected: "old"},
	}, AuthorUser, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.Reanchor(note.ID, 0, 1, Anchor{}); err == nil {
		t.Fatal("stored invalid lines that prevent reopening the notes file")
	}
	_, err = n.relocate(note.Repo, func(string, string) ([]string, bool) {
		if _, err := n.Reanchor(note.ID, 1, 1, Anchor{Selected: "new"}); err != nil {
			t.Fatal(err)
		}
		if _, err := n.Reply(note.ID, AgentAuthor("run"), "", "answer"); err != nil {
			t.Fatal(err)
		}
		return []string{"new"}, true
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := openNotesAt(n.Dir()).Get(note.ID)
	if err != nil || got.Outdated || got.Anchor.Selected != "new" || !got.Unread || len(got.Messages) != 2 {
		t.Fatalf("stale refresh changed the reanchor: %+v, %v", got, err)
	}
}

func TestNotesLockTextHoldsStoreLockAndInvalidatesCache(t *testing.T) {
	dir := t.TempDir()
	otherDir := t.TempDir()
	a, b, other := openNotesAt(dir), openNotesAt(dir), openNotesAt(otherDir)
	repo := "/w/lock-text-repo"
	key := RepoKey(repo)

	if _, err := a.Create(repo, NewNote{Path: "a.go", StartLine: 1, EndLine: 1, Body: "secret token"}, AuthorUser, ""); err != nil {
		t.Fatal(err)
	}
	if list, err := b.List(repo, "", false); err != nil || len(list) != 1 || list[0].Messages[0].Body != "secret token" {
		t.Fatalf("b.List warm = %+v %v", list, err)
	}
	// Both stores have cached the file.
	for name, st := range map[string]*Notes{"a": a, "b": b} {
		st.mu.Lock()
		_, ok := st.cache[key]
		st.mu.Unlock()
		if !ok {
			t.Fatalf("store %s cache was not populated", name)
		}
	}

	path := a.file(key)
	infoBefore, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := notesKind.WithTextLock(path, func() error {
		for name, st := range map[string]*Notes{"a": a, "b": b} {
			if st.mu.TryLock() {
				st.mu.Unlock()
				t.Errorf("store %s on target dir was free during WithTextLock", name)
			}
		}
		if !other.mu.TryLock() {
			t.Error("store on another dir was locked during WithTextLock")
		} else {
			other.mu.Unlock()
		}
		// Same-length rewrite with preserved mtime simulates an in-place purge.
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rewritten := strings.Replace(string(raw), "secret token", "REDACTED TOK", 1)
		if err := os.WriteFile(path, []byte(rewritten), 0o600); err != nil {
			return err
		}
		return os.Chtimes(path, infoBefore.ModTime(), infoBefore.ModTime())
	}); err != nil {
		t.Fatal(err)
	}

	for name, st := range map[string]*Notes{"a": a, "b": b} {
		st.mu.Lock()
		_, cached := st.cache[key]
		st.mu.Unlock()
		if cached {
			t.Fatalf("store %s cache was not invalidated by WithTextLock", name)
		}
		list, err := st.List(repo, "", false)
		if err != nil || len(list) != 1 || list[0].Messages[0].Body != "REDACTED TOK" {
			t.Fatalf("store %s List after WithTextLock = %+v %v, want REDACTED TOK", name, list, err)
		}
	}
}

func TestNotesCacheGuardsUpgradeAndConcurrentTextRewrite(t *testing.T) {
	// 1. Legacy v0 upgrade rewrites the file during Load (pre-stat != post-stat,
	// doc.From != Current): readView must not cache the pre-upgrade state under
	// the upgraded file's stat.
	dir := t.TempDir()
	n := openNotesAt(dir)
	repo := "/w/upgrade-repo"
	key := RepoKey(repo)
	path := n.file(key)
	legacy := `{"repo":"/w/upgrade-repo","notes":[{"id":"` + key + `-01234567","repo":"/w/upgrade-repo","path":"a.go","side":"new","startLine":1,"endLine":1,"anchor":{"selected":"x"},"messages":[{"author":"user","body":"old body","at":"2026-01-01T00:00:00Z"}],"status":"pending","created":"2026-01-01T00:00:00Z","updated":"2026-01-01T00:00:00Z"}]}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	n.mu.Lock()
	f, err := n.readView(key)
	_, cachedAfterUpgrade := n.cache[key]
	n.mu.Unlock()
	if err != nil || len(f.Notes) != 1 || f.Notes[0].Messages[0].Body != "old body" {
		t.Fatalf("readView legacy = %+v %v", f, err)
	}
	if cachedAfterUpgrade {
		t.Fatal("readView should not populate cache when Load upgraded the file on disk")
	}
	// Second read on steady v1 file populates cache with current gen.
	n.mu.Lock()
	_, err = n.readView(key)
	ent, cachedSteady := n.cache[key]
	n.mu.Unlock()
	if err != nil || !cachedSteady || ent.gen != notesTextGen.Load() {
		t.Fatalf("steady readView cache = cached:%v gen:%d want:%d err:%v", cachedSteady, ent.gen, notesTextGen.Load(), err)
	}

	// 2. Concurrent readers, writers, and WithTextLock/TextRewritten purges must
	// never poison the cache with pre-purge content.
	note, err := n.Create(repo, NewNote{Path: "b.go", StartLine: 2, EndLine: 2, Body: "initial secret"}, AuthorUser, "")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_, _ = n.List(repo, "", false)
					_, _ = n.Get(note.ID)
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 20 {
			body := "secret value"
			if i%2 == 1 {
				body = "secret newer"
			}
			_, _ = n.Update(note.ID, Patch{Body: &body})
		}
	}()
	for range 10 {
		_ = notesKind.WithTextLock(path, func() error {
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			out := strings.ReplaceAll(string(raw), "secret", "purged")
			return os.WriteFile(path, []byte(out), 0o600)
		})
		statefile.TextRewritten()
	}
	close(stop)
	wg.Wait()

	// Final deterministic purge after all writers stopped must always be observed.
	if err := notesKind.WithTextLock(path, func() error {
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out := strings.ReplaceAll(string(raw), "secret", "purged")
		out = strings.ReplaceAll(out, "old body", "final-ok")
		return os.WriteFile(path, []byte(out), 0o600)
	}); err != nil {
		t.Fatal(err)
	}
	statefile.TextRewritten()

	list, err := n.List(repo, "", false)
	if err != nil || len(list) != 2 {
		t.Fatalf("final List = %+v %v", list, err)
	}
	for _, item := range list {
		for _, msg := range item.Messages {
			if strings.Contains(msg.Body, "secret") || strings.Contains(msg.Body, "old body") {
				t.Fatalf("stale unpurged content survived in cache: %q", msg.Body)
			}
		}
	}
}
