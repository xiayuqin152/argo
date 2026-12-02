package review

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorktreeProtectionListsOpenUnsentAndLinkedNotesWithoutWriting(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	notes, err := OpenNotes()
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "wt")
	keep, err := notes.Create(repo, NewNote{Path: "a.go", StartLine: 3, EndLine: 3, Body: "还没发", MR: "https://code.example.com/demo/repo/merge_requests/7", MRHead: "abc"}, AuthorUser, "")
	if err != nil {
		t.Fatal(err)
	}
	if keep.ID == "" {
		t.Fatal("fixture note has no id")
	}
	resolved, err := notes.Create(repo, NewNote{Path: "done.go", StartLine: 1, EndLine: 1, Body: "已处理"}, AuthorUser, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := notes.MarkSent([]string{resolved.ID}, nil, nil); err != nil {
		t.Fatal(err)
	}
	yes := true
	if _, err := notes.Update(resolved.ID, Patch{Resolved: &yes}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "notes", RepoKey(repo)+".json")
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	protection := (&Service{Notes: notes}).WorktreeProtection(context.Background(), []string{repo})[repo]
	after, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("cleanup protection rewrote review notes")
	}
	if len(protection.Reasons) != 2 {
		t.Fatalf("reasons: %+v", protection.Reasons)
	}
	var reviewReason, link bool
	for _, reason := range protection.Reasons {
		switch reason.Kind {
		case "review":
			reviewReason = true
			if len(reason.Items) != 1 || !strings.Contains(reason.Label, "1 条未解决") || !strings.Contains(reason.Items[0].Label, "a.go:3") || !strings.Contains(reason.Items[0].Label, "未发送") {
				t.Fatalf("review reason: %+v", reason)
			}
		case "link":
			link = true
			if len(reason.Items) != 1 || !strings.Contains(reason.Items[0].Label, "/merge_requests/7") {
				t.Fatalf("link reason: %+v", reason)
			}
		}
	}
	if !reviewReason || !link {
		t.Fatalf("missing review/link reasons: %+v", protection.Reasons)
	}
}

func TestWorktreeProtectionFollowsSymlinkedWorktreePath(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	notes, err := OpenNotes()
	if err != nil {
		t.Fatal(err)
	}
	realParent := filepath.Join(root, "real")
	realRepo := filepath.Join(realParent, "wt")
	if err := os.MkdirAll(realRepo, 0755); err != nil {
		t.Fatal(err)
	}
	aliasParent := filepath.Join(root, "alias")
	if err := os.Symlink(realParent, aliasParent); err != nil {
		t.Fatal(err)
	}
	symlinkRepo := filepath.Join(aliasParent, "wt")
	realCanon, err := filepath.EvalSymlinks(realRepo)
	if err != nil {
		t.Fatal(err)
	}

	// Notes created via Service.createNote are stored under the canonical real path.
	if _, err := notes.Create(realCanon, NewNote{
		Path: "a.go", StartLine: 5, EndLine: 5, Body: "未解决评论",
		MR: "https://code.example.com/demo/repo/merge_requests/42", MRHead: "deadbeef",
	}, AuthorUser, ""); err != nil {
		t.Fatal(err)
	}

	got := (&Service{Notes: notes}).WorktreeProtection(context.Background(), []string{symlinkRepo})
	protection, ok := got[symlinkRepo]
	if !ok {
		t.Fatalf("result not keyed by caller-provided symlink path %q: %+v", symlinkRepo, got)
	}
	if protection.Error != "" {
		t.Fatalf("unexpected error: %s", protection.Error)
	}
	var hasReview, hasLink bool
	for _, r := range protection.Reasons {
		switch r.Kind {
		case "review":
			hasReview = true
			if len(r.Items) != 1 || !strings.Contains(r.Items[0].Label, "a.go:5") {
				t.Fatalf("unexpected review reason: %+v", r)
			}
		case "link":
			hasLink = true
			if len(r.Items) != 1 || !strings.Contains(r.Items[0].Label, "/merge_requests/42") {
				t.Fatalf("unexpected link reason: %+v", r)
			}
		}
	}
	if !hasReview || !hasLink {
		t.Fatalf("symlinked worktree path missed protection reasons: %+v", protection.Reasons)
	}

	// A second note persisted directly under the raw symlink spelling is also
	// included without losing or duplicating the canonical note.
	if _, err := notes.Create(symlinkRepo, NewNote{
		Path: "b.go", StartLine: 2, EndLine: 2, Body: "raw spelling note",
	}, AuthorUser, ""); err != nil {
		t.Fatal(err)
	}
	got2 := (&Service{Notes: notes}).WorktreeProtection(context.Background(), []string{symlinkRepo})[symlinkRepo]
	for _, r := range got2.Reasons {
		if r.Kind == "review" && len(r.Items) != 2 {
			t.Fatalf("expected 2 merged review items across canonical+raw spellings, got %+v", r.Items)
		}
	}
}
