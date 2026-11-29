package vscode

import (
	"testing"

	"loom/internal/worktrees"
)

func TestEditorStatusProtectionAssignsFilesAndConservativeUnknownDirty(t *testing.T) {
	a, b := "/repo/wt-a", "/repo/wt-b"
	out := map[string]worktrees.Protection{a: {}, b: {}, "/other": {}}
	dirty := 2
	addEditorStatus(out, editorCandidate{win: &extWindow{id: "window-1"}, paths: []string{a, b}}, editorWindowResult{
		Dirty:       &dirty,
		DirtyFiles:  []EditorFile{{Path: a + "/a.go", Label: "a.go", Active: true, Dirty: true}},
		RecentFiles: []EditorFile{{Path: a + "/a.go", Label: "a.go", Active: true, Dirty: true}, {Path: b + "/b.go", Label: "b.go"}},
	})
	if len(out[a].Reasons) != 2 {
		t.Fatalf("a reasons: %+v", out[a])
	}
	if got := out[a].Reasons[0]; got.Kind != "editor" || len(got.Items) != 2 {
		t.Fatalf("file + unnamed dirty must both be kept: %+v", got)
	}
	if got := out[a].Reasons[1]; got.Kind != "context" || len(got.Items) != 1 {
		t.Fatalf("a recent files: %+v", got)
	}
	if len(out[b].Reasons) != 2 || out[b].Reasons[0].Kind != "editor" || out[b].Reasons[1].Kind != "context" {
		t.Fatalf("unknown dirty protects the whole window; b has its own file tab too: %+v", out[b])
	}
	if len(out["/other"].Reasons) != 0 {
		t.Fatalf("unrelated path inherited editor state: %+v", out["/other"])
	}
}
