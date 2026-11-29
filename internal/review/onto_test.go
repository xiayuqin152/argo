package review

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
)

// RV-09: a comment written on a commit is shown on a later commit of the
// same line (?onto=) where its code still is; it stays stored on its own
// commit, and comments on other lines of history or the working tree are
// left alone.
func TestNotesOntoALaterCommit(t *testing.T) {
	e := newTestEnv(t)
	c1 := run(t, e.repo, "rev-parse", "HEAD")
	var n, wt Note
	if code := e.do(t, "POST", "/api/review/notes", map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": "src/app.go", "ref": c1, "startLine": 3, "endLine": 3, "body": "q"}, &n); code != http.StatusCreated {
		t.Fatal(code)
	}
	e.do(t, "POST", "/api/review/notes", map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": "README.md", "startLine": 1, "endLine": 1, "body": "wt"}, &wt)
	write(t, filepath.Join(e.repo, "src/app.go"), "package app\n\n// one\n// two\nfunc A() {}\n")
	run(t, e.repo, "commit", "-qam", "c2")
	c2 := run(t, e.repo, "rev-parse", "HEAD")
	list := func(onto string) (int, []listedNote) {
		var raw json.RawMessage
		code := e.do(t, "GET", "/api/review/notes?"+q("ws", e.ws.ID, "repo", e.repo, "onto", onto), nil, &raw)
		var out []listedNote
		json.Unmarshal(raw, &out)
		return code, out
	}
	byID := func(l []listedNote, id string) listedNote {
		for _, x := range l {
			if x.ID == id {
				return x
			}
		}
		t.Fatalf("%s not listed", id)
		return listedNote{}
	}
	code, l := list(c2)
	if code != 200 {
		t.Fatal(code)
	}
	if got := byID(l, n.ID); got.Onto == nil || got.Onto.Ref != c2 || got.Onto.StartLine != 5 || got.Onto.Outdated || got.Ref != c1 || got.StartLine != 3 {
		t.Fatalf("mapped: %+v %+v", got.Note, got.Onto)
	}
	if got := byID(l, wt.ID); got.Onto != nil {
		t.Fatalf("working-tree note mapped: %+v", got.Onto)
	}
	if stored, _ := e.svc.Notes.Get(n.ID); stored.Ref != c1 || stored.StartLine != 3 {
		t.Fatalf("display mapping was stored: %+v", stored)
	}
	// Code gone in a later commit: shown there as outdated.
	write(t, filepath.Join(e.repo, "src/app.go"), "package app\n")
	run(t, e.repo, "commit", "-qam", "c3")
	c3 := run(t, e.repo, "rev-parse", "HEAD")
	if _, l = list(c3); byID(l, n.ID).Onto == nil || !byID(l, n.ID).Onto.Outdated {
		t.Fatalf("outdated: %+v", byID(l, n.ID).Onto)
	}
	// A commit that does not contain the note's commit (another line of
	// history) does not get it.
	run(t, e.repo, "checkout", "-q", "--orphan", "other")
	run(t, e.repo, "commit", "-qm", "orphan")
	orphan := run(t, e.repo, "rev-parse", "HEAD")
	if _, l = list(orphan); byID(l, n.ID).Onto != nil {
		t.Fatalf("mapped onto an unrelated commit: %+v", byID(l, n.ID).Onto)
	}
	if code, _ := list("main"); code != http.StatusBadRequest {
		t.Fatalf("symbolic onto: %d", code)
	}
}
