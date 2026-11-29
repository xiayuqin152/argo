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
