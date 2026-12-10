package automation

import (
	"context"
	"errors"
	"loom/internal/workspace/workspacetest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/review"
	"loom/internal/workspace"
)

func gitTest(t *testing.T, repo string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = repo
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeTest(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func localFixture(t *testing.T) (*workspace.Store, workspace.Workspace, AgentEvent, string) {
	t.Helper()
	base := isolated(t)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.com")
	t.Setenv("GIT_AUTHOR_DATE", "2026-01-01T00:00:00Z")
	t.Setenv("GIT_COMMITTER_DATE", "2026-01-01T00:00:00Z")
	repo := filepath.Join(base, "home", "repo")
	writeTest(t, filepath.Join(repo, "own.go"), "package app\nfunc Value() int { return 1 }\n")
	writeTest(t, filepath.Join(repo, "other.go"), "package app\nfunc Other() int { return 1 }\n")
	gitTest(t, repo, "init", "-q", "-b", "feature")
	gitTest(t, repo, "add", "own.go", "other.go")
	gitTest(t, repo, "commit", "-q", "-m", "base")
	wsStore := workspace.OpenAt(filepath.Join(base, "config", "loom", "workspaces.json"))
	ws, err := workspacetest.Create(wsStore, "test", []workspace.Root{{Path: repo, Name: "repo", Kind: "repo"}})
	if err != nil {
		t.Fatal(err)
	}
	m := model.Manifest{Version: 1, ID: "local-coder", Created: time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC), CWD: repo, WorkspaceID: ws.ID, RootSessionID: "root", Profile: model.Profile{Name: "Fake", Command: "fakecc", Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	ev := AgentEvent{Run: m.ID, Member: "root", WS: ws.ID, CWD: repo, Status: "done", At: time.Now(), Paths: []string{"own.go"}}
	return wsStore, ws, ev, repo
}

func TestLocalChangesIncludesOwnCommittedStagedUnstagedAndUntracked(t *testing.T) {
	ws, _, ev, repo := localFixture(t)
	writeTest(t, filepath.Join(repo, "own.go"), "package app\nfunc Value() int { return 2 }\n")
	t.Setenv("GIT_AUTHOR_DATE", "2026-01-01T00:02:00Z")
	t.Setenv("GIT_COMMITTER_DATE", "2026-01-01T00:02:00Z")
	gitTest(t, repo, "add", "own.go")
	gitTest(t, repo, "commit", "-q", "-m", "coder change")
	writeTest(t, filepath.Join(repo, "own.go"), "package app\nfunc Value() int { return 3 }\n")
	gitTest(t, repo, "add", "own.go")
	writeTest(t, filepath.Join(repo, "own.go"), "package app\nfunc Value() int { return 4 }\n")
	writeTest(t, filepath.Join(repo, "other.go"), "package app\n// SIBLING-SECRET\n")
	writeTest(t, filepath.Join(repo, "new_test.go"), "package app\n// own new test\n")
	ev.Paths = append(ev.Paths, filepath.Join(repo, "new_test.go"))
	before := gitTest(t, repo, "ls-files", "--stage")
	reader := LocalChanges{Store: ws}
	changes, err := reader.Changes(context.Background(), ev)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(changes.Paths, []string{"new_test.go", "own.go"}) || changes.Branch != "feature" {
		t.Fatalf("scope: %+v", changes)
	}
	for _, text := range []string{"return 1", "return 4", "own new test"} {
		if !strings.Contains(changes.Patch, text) {
			t.Fatalf("missing %q: %s", text, changes.Patch)
		}
	}
	if strings.Contains(changes.Patch, "SIBLING-SECRET") {
		t.Fatal("included sibling changes")
	}
	if after := gitTest(t, repo, "ls-files", "--stage"); after != before {
		t.Fatal("reader modified index")
	}
	writeTest(t, filepath.Join(repo, "new_test.go"), "package app\n// test edited\n")
	changed, err := reader.Changes(context.Background(), ev)
	if err != nil || changed.Revision == changes.Revision {
		t.Fatalf("untracked content missing from revision: %v", err)
	}
}

func TestLocalChangesLiteralPathsAndNoOp(t *testing.T) {
	ws, _, ev, repo := localFixture(t)
	reader := LocalChanges{Store: ws}
	empty, err := reader.Changes(context.Background(), ev)
	if err != nil || len(empty.Paths) != 0 {
		t.Fatalf("unchanged: %+v %v", empty, err)
	}
	writeTest(t, filepath.Join(repo, "wild[1].go"), "literal content\n")
	writeTest(t, filepath.Join(repo, "wild1.go"), "do not review this\n")
	ev.Paths = []string{"wild[1].go"}
	changes, err := reader.Changes(context.Background(), ev)
	if err != nil || !slices.Equal(changes.Paths, []string{"wild[1].go"}) || strings.Contains(changes.Patch, "do not review") {
		t.Fatalf("pathspec expanded: %+v %v", changes, err)
	}
}

func TestLocalChangesUsesMemberStartInsteadOfParentRunStart(t *testing.T) {
	ws, _, ev, repo := localFixture(t)
	writeTest(t, filepath.Join(repo, "own.go"), "package app\nfunc Value() int { return 2 }\n")
	t.Setenv("GIT_AUTHOR_DATE", "2026-01-01T00:02:00Z")
	t.Setenv("GIT_COMMITTER_DATE", "2026-01-01T00:02:00Z")
	gitTest(t, repo, "add", "own.go")
	gitTest(t, repo, "commit", "-q", "-m", "before this member")
	ev.Started = time.Date(2026, 1, 1, 0, 3, 0, 0, time.UTC)
	writeTest(t, filepath.Join(repo, "own.go"), "package app\nfunc Value() int { return 3 }\n")
	changes, err := (LocalChanges{Store: ws}).Changes(context.Background(), ev)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(changes.Patch, "return 2") || !strings.Contains(changes.Patch, "return 3") || strings.Contains(changes.Patch, "return 1") {
		t.Fatalf("parent changes included: %s", changes.Patch)
	}
}

func TestLocalChangesRejectOutsideAndSymlinkEscape(t *testing.T) {
	ws, _, ev, repo := localFixture(t)
	outside := filepath.Join(filepath.Dir(repo), "outside.txt")
	writeTest(t, outside, "private")
	for _, path := range []string{outside, filepath.Join(repo, "escape")} {
		if path != outside {
			if err := os.Symlink(outside, path); err != nil {
				t.Fatal(err)
			}
		}
		ev.Paths = []string{path}
		if _, err := (LocalChanges{Store: ws}).Changes(context.Background(), ev); !errors.Is(err, workspace.ErrForbidden) {
			t.Fatalf("outside path accepted: %s %v", path, err)
		}
	}
}

func TestLocalFindingsAreAnchoredUnreadAndNeverPublished(t *testing.T) {
	wsStore, ws, ev, repo := localFixture(t)
	rv, err := review.New(wsStore, "/bin/false")
	if err != nil {
		t.Fatal(err)
	}
	changes, err := (LocalChanges{Store: wsStore}).Changes(context.Background(), ev)
	if err != nil {
		t.Fatal(err)
	}
	notes := LocalNotes{Review: rv}
	input := FindingNote{WS: ws.ID, Repo: repo, Base: changes.Base, TaskID: "review-task", CLI: "fake-reviewer", Finding: Finding{Path: "own.go", Side: "new", StartLine: 2, EndLine: 2, Severity: "P1", Body: "核对边界"}}
	if _, err := notes.CreateFinding(context.Background(), input); err != nil {
		t.Fatal(err)
	}
	list, err := rv.Notes.List(repo, "", false)
	if err != nil || len(list) != 1 {
		t.Fatalf("notes: %+v %v", list, err)
	}
	n := list[0]
	if !n.Unread || n.MR != nil || n.Messages[0].Author != "agent:review-task" || !strings.Contains(n.Anchor.Selected, "Value") || !strings.Contains(n.Messages[0].Body, "[P1]") {
		t.Fatalf("finding: %+v", n)
	}
	// Deleted files can carry old-side findings anchored to the actual base.
	if err := os.Remove(filepath.Join(repo, "own.go")); err != nil {
		t.Fatal(err)
	}
	input.Finding.Side = "old"
	if _, err := notes.CreateFinding(context.Background(), input); err != nil {
		t.Fatal(err)
	}
	list, _ = rv.Notes.List(repo, "", false)
	if len(list) != 2 || list[1].Ref != changes.Base {
		t.Fatalf("old side: %+v", list)
	}
	_, err = rv.CreateAgentNote(context.Background(), ws.ID, repo, review.NewNote{MR: "https://example.invalid/mr", Path: "own.go", StartLine: 1, EndLine: 1, Body: "x"}, "review-task", "fake")
	if err == nil {
		t.Fatal("automation accepted remote publication metadata")
	}
}

// A path inside the workspace but in another root is not this repo's change.
func TestLocalChangesRejectOtherRootOfTheWorkspace(t *testing.T) {
	wsStore, ws, ev, repo := localFixture(t)
	other := filepath.Join(filepath.Dir(repo), "other")
	writeTest(t, filepath.Join(other, "secret.txt"), "private")
	roots := append(slices.Clone(ws.Roots), workspace.Root{Path: other, Name: "other", Kind: "folder"})
	if _, _, err := wsStore.AddProjectRoot(ws.ProjectID, roots[len(roots)-1].Path); err != nil {
		t.Fatal(err)
	}
	ev.Paths = []string{filepath.Join(other, "secret.txt")}
	if _, err := (LocalChanges{Store: wsStore}).Changes(context.Background(), ev); !errors.Is(err, workspace.ErrForbidden) {
		t.Fatalf("other root accepted: %v", err)
	}
}

// Bug #31: deleted files (including under deleted nested directories) reported
// through a symlinked workspace/home path must resolve against the canonical
// repo toplevel, while symlinks escaping to another workspace root or outside
// must remain forbidden even when the leaf does not exist.
func TestLocalChangesDeletedFilesInSymlinkedWorkspace(t *testing.T) {
	wsStore, ws, ev, repo := localFixture(t)
	nested := filepath.Join(repo, "sub", "deep", "gone.go")
	writeTest(t, nested, "package deep\nfunc Gone() {}\n")
	gitTest(t, repo, "add", "sub/deep/gone.go")
	gitTest(t, repo, "commit", "-q", "-m", "add nested file")

	// Access the repo through a symlinked parent directory (mirroring /tmp -> /private/tmp or symlinked $HOME).
	linkParent := filepath.Join(filepath.Dir(filepath.Dir(repo)), "linked-home")
	if err := os.Symlink(filepath.Dir(repo), linkParent); err != nil {
		t.Fatal(err)
	}
	symRepo := filepath.Join(linkParent, filepath.Base(repo))

	// Delete both a top-level file and the entire nested directory tree.
	if err := os.Remove(filepath.Join(repo, "own.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(repo, "sub")); err != nil {
		t.Fatal(err)
	}

	ev.CWD = symRepo
	ev.Paths = []string{
		filepath.Join(symRepo, "own.go"),
		filepath.Join(symRepo, "sub", "deep", "gone.go"),
		"own.go",
		filepath.Join("sub", "deep", "gone.go"),
	}
	changes, err := (LocalChanges{Store: wsStore}).Changes(context.Background(), ev)
	if err != nil {
		t.Fatalf("deleted files in symlinked workspace rejected: %v", err)
	}
	if !slices.Equal(changes.Paths, []string{"own.go", "sub/deep/gone.go"}) {
		t.Fatalf("deleted paths = %v, want [own.go sub/deep/gone.go]", changes.Paths)
	}
	if !strings.Contains(changes.Patch, "func Value()") || !strings.Contains(changes.Patch, "func Gone()") {
		t.Fatalf("patch missing deleted file hunks: %s", changes.Patch)
	}

	// Symlink inside the repo pointing to another root of the same workspace
	// must still be rejected even when the target file does not exist.
	otherRoot := filepath.Join(filepath.Dir(repo), "other-root")
	if err := os.MkdirAll(otherRoot, 0700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := wsStore.AddProjectRoot(ws.ProjectID, otherRoot); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(otherRoot, filepath.Join(repo, "to-other-root")); err != nil {
		t.Fatal(err)
	}
	ev.Paths = []string{filepath.Join(symRepo, "to-other-root", "deleted.txt")}
	if _, err := (LocalChanges{Store: wsStore}).Changes(context.Background(), ev); !errors.Is(err, workspace.ErrForbidden) {
		t.Fatalf("deleted file via symlink to other workspace root accepted: %v", err)
	}

	// Symlink pointing outside the workspace to a missing file must also be forbidden.
	outsideDir := filepath.Join(filepath.Dir(filepath.Dir(repo)), "outside-dir")
	if err := os.MkdirAll(outsideDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(repo, "to-outside")); err != nil {
		t.Fatal(err)
	}
	ev.Paths = []string{filepath.Join(symRepo, "to-outside", "missing.txt")}
	if _, err := (LocalChanges{Store: wsStore}).Changes(context.Background(), ev); !errors.Is(err, workspace.ErrForbidden) {
		t.Fatalf("missing file via symlink outside workspace accepted: %v", err)
	}
}
