package worktrees

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func appendTo(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

// BG2-01 / WT-FD: a delete removes exactly what the user confirmed. Any
// change after the list was read — while the dialog was open or while the
// archive hook ran, by an Argo worker or anything else — refuses with the
// fresh entry, and nothing is deleted.
func TestRemoveKeepsChangesMadeAfterConfirmation(t *testing.T) {
	weird := "a*?[b] 设计稿.txt" // wildcard characters and multibyte text in one name
	cases := []struct {
		name    string
		setup   func(t *testing.T, wt string) // before the list is read
		after   func(t *testing.T, wt string) // after confirmation, before the request
		hook    func(t *testing.T, wt string) // while the archive hook runs
		confirm bool                          // send the listed fingerprint
		removed bool
	}{
		{name: "new file while the dialog was open", confirm: true,
			after: func(t *testing.T, wt string) { appendTo(t, filepath.Join(wt, "new.txt"), "x") }},
		{name: "more edits to a file that was already changed", confirm: true,
			setup: func(t *testing.T, wt string) { appendTo(t, filepath.Join(wt, "base.txt"), "1") },
			after: func(t *testing.T, wt string) { appendTo(t, filepath.Join(wt, "base.txt"), "2") }},
		{name: "edits to a file with wildcard and multibyte characters", confirm: true,
			setup: func(t *testing.T, wt string) { appendTo(t, filepath.Join(wt, weird), "1") },
			after: func(t *testing.T, wt string) { appendTo(t, filepath.Join(wt, weird), "2") }},
		{name: "new file while the archive hook ran", confirm: true,
			hook: func(t *testing.T, wt string) { appendTo(t, filepath.Join(wt, "hook.txt"), "x") }},
		{name: "a request without a fingerprint still re-checks after the hook",
			hook: func(t *testing.T, wt string) { appendTo(t, filepath.Join(wt, "hook.txt"), "x") }},
		{name: "another branch at the same commit", confirm: true,
			hook: func(t *testing.T, wt string) { git(t, wt, "checkout", "-qb", "other") }},
		{name: "another directory with the original gitfile", confirm: true,
			hook: func(t *testing.T, wt string) {
				if err := os.Rename(wt, wt+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(wt, 0700); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{".git", "base.txt"} {
					if err := os.Rename(filepath.Join(wt+".old", name), filepath.Join(wt, name)); err != nil {
						t.Fatal(err)
					}
				}
			}},
		{name: "a commit while the archive hook ran", confirm: true,
			hook: func(t *testing.T, wt string) {
				appendTo(t, filepath.Join(wt, "c.txt"), "x")
				git(t, wt, "add", "-A")
				git(t, wt, "commit", "-qm", "late")
			}},
		{name: "nothing changed", confirm: true, removed: true,
			setup: func(t *testing.T, wt string) { appendTo(t, filepath.Join(wt, weird), "1") }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			wt := f.add("dirty")
			if c.setup != nil {
				c.setup(t, wt)
			}
			listed := entryOf(t, f.listed(t), wt)
			if listed.Fingerprint == "" {
				t.Fatal("the list gives no fingerprint")
			}
			if c.after != nil {
				c.after(t, wt)
			}
			if c.hook != nil {
				f.hook = func(context.Context, BeforeRemoveRequest) error { c.hook(t, wt); return nil }
			}
			req := RemoveRequest{Project: f.project.ID, Path: wt, Force: true}
			if c.confirm {
				req.Fingerprint = listed.Fingerprint
			}
			_, err := f.service().Remove(context.Background(), req)
			_, statErr := os.Stat(wt)
			if c.removed {
				if err != nil || statErr == nil {
					t.Fatalf("unchanged worktree: err %v, still there %v", err, statErr == nil)
				}
				return
			}
			var changed *ChangedSinceConfirm
			if !errors.As(err, &changed) || changed.Entry.Path != wt || changed.Entry.Fingerprint == listed.Fingerprint {
				t.Fatalf("want ChangedSinceConfirm with a fresh entry, got %v", err)
			}
			if statErr != nil {
				t.Fatal("the worktree was deleted")
			}
		})
	}
}
