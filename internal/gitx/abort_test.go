package gitx

import (
	"bytes"
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func gitCmd(dir string, args ...string) ([]byte, error) {
	c := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@e", "-c", "init.defaultBranch=main", "-c", "advice.detachedHead=false"}, args...)...)
	c.Dir = dir
	return c.CombinedOutput()
}

func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitCmd(dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// stopT runs an operation that must stop on its conflict.
func stopT(t *testing.T, dir string, args ...string) {
	t.Helper()
	if out, err := gitCmd(dir, args...); err == nil {
		t.Fatalf("git %v should stop on the conflict: %s", args, out)
	}
}

func put(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "<missing>"
	}
	return string(b)
}

// BG35-01, against real git for every kind: the user edits notes.txt and
// creates a file named with glob and multibyte characters while the operation
// is stopped, the Agent resolves with `git add -A`, and un.txt has an edit that
// stays unstaged. The plan names the user's files (rebase also un.txt, which
// its hard reset discards), the abort really discards them, and the backup
// brings them back unstaged.
func TestAbortBackupAndRestoreEveryKind(t *testing.T) {
	odd := "n*[?]笔记.txt"
	for _, kind := range []string{"merge", "cherry-pick", "revert", "rebase", "am"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			put(t, filepath.Join(dir, "c.txt"), "base\n")
			put(t, filepath.Join(dir, "notes.txt"), "keep\n")
			put(t, filepath.Join(dir, "un.txt"), "u\n")
			gitT(t, dir, "init", "-q")
			gitT(t, dir, "add", ".")
			gitT(t, dir, "commit", "-qm", "base")
			gitT(t, dir, "checkout", "-qb", "other")
			put(t, filepath.Join(dir, "c.txt"), "other\n")
			put(t, filepath.Join(dir, "o.txt"), "o\n")
			gitT(t, dir, "add", ".")
			gitT(t, dir, "commit", "-qm", "other")
			gitT(t, dir, "checkout", "-q", "main")
			put(t, filepath.Join(dir, "c.txt"), "main\n")
			gitT(t, dir, "commit", "-qam", "main")
			switch kind {
			case "merge", "cherry-pick":
				stopT(t, dir, kind, "other")
			case "revert":
				gitT(t, dir, "checkout", "-q", "other")
				put(t, filepath.Join(dir, "c.txt"), "x\n")
				gitT(t, dir, "commit", "-qam", "x")
				stopT(t, dir, "revert", "--no-edit", "HEAD~1")
			case "rebase":
				gitT(t, dir, "checkout", "-q", "other")
				stopT(t, dir, "rebase", "main")
			case "am":
				patch := filepath.Join(t.TempDir(), "p")
				gitT(t, dir, "format-patch", "-q", "-1", "other", "-o", patch)
				stopT(t, dir, "am", "-3", "-q", filepath.Join(patch, "0001-other.patch"))
			}
			gitDir := filepath.Join(dir, ".git")
			op := ReadOperation(gitDir)
			if op == nil || op.Kind != kind {
				t.Fatalf("operation: %+v", op)
			}
			put(t, filepath.Join(dir, "notes.txt"), "keep\nnote\n")
			put(t, filepath.Join(dir, odd), "mine\n")
			put(t, filepath.Join(dir, "c.txt"), "resolved\n")
			gitT(t, dir, "add", "-A")
			put(t, filepath.Join(dir, "un.txt"), "u\nunstaged\n")

			ctx := context.Background()
			plan, err := PlanAbort(ctx, dir, gitDir, *op)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{odd, "notes.txt"}
			if kind == "rebase" {
				want = append(want, "un.txt")
			}
			slices.Sort(plan.Backup)
			slices.Sort(want)
			if !slices.Equal(plan.Backup, want) || plan.Unstaged != (kind == "rebase") {
				t.Fatalf("plan = %+v, want backup %q", plan, want)
			}
			ref, err := Backup(ctx, dir, plan.Backup, "test")
			if err != nil {
				t.Fatal(err)
			}
			gitT(t, dir, kind, "--abort")
			if ReadOperation(gitDir) != nil || read(t, filepath.Join(dir, "notes.txt")) != "keep\n" || read(t, filepath.Join(dir, odd)) != "<missing>" {
				t.Fatalf("the abort should have discarded the staged edits: notes=%q", read(t, filepath.Join(dir, "notes.txt")))
			}
			got, err := RestoreBackup(ctx, dir, ref)
			if err != nil {
				t.Fatal(err)
			}
			slices.Sort(got)
			if !slices.Equal(got, want) || read(t, filepath.Join(dir, "notes.txt")) != "keep\nnote\n" || read(t, filepath.Join(dir, odd)) != "mine\n" || read(t, filepath.Join(dir, "un.txt")) != "u\nunstaged\n" {
				t.Fatalf("restored %q: notes=%q odd=%q un=%q", got, read(t, filepath.Join(dir, "notes.txt")), read(t, filepath.Join(dir, odd)), read(t, filepath.Join(dir, "un.txt")))
			}
			if staged := gitT(t, dir, "diff", "--cached", "--name-only"); staged != "" {
				t.Fatalf("restored changes must be unstaged, staged: %q", staged)
			}
		})
	}
}

// A backup is only restored over files that are as the abort left them; a
// deletion is restored too, and a ref outside the backup namespace is refused.
func TestRestoreBackupRefusesChangedFiles(t *testing.T) {
	dir := t.TempDir()
	put(t, filepath.Join(dir, "a.txt"), "a\n")
	put(t, filepath.Join(dir, "gone.txt"), "g\n")
	gitT(t, dir, "init", "-q")
	gitT(t, dir, "add", ".")
	gitT(t, dir, "commit", "-qm", "base")
	ctx := context.Background()
	put(t, filepath.Join(dir, "a.txt"), "mine\n")
	os.Remove(filepath.Join(dir, "gone.txt"))
	ref, err := Backup(ctx, dir, []string{"a.txt", "gone.txt"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "checkout", "--", ".")
	put(t, filepath.Join(dir, "a.txt"), "changed again\n")
	_, err = RestoreBackup(ctx, dir, ref)
	if c, ok := err.(*BackupConflictError); !ok || !slices.Equal(c.Paths, []string{"a.txt"}) || read(t, filepath.Join(dir, "gone.txt")) != "g\n" {
		t.Fatalf("a changed file must stop the restore before anything is written: %v", err)
	}
	gitT(t, dir, "checkout", "--", "a.txt")
	if _, err := RestoreBackup(ctx, dir, ref); err != nil || read(t, filepath.Join(dir, "a.txt")) != "mine\n" || read(t, filepath.Join(dir, "gone.txt")) != "<missing>" {
		t.Fatalf("restore: %v a=%q gone=%q", err, read(t, filepath.Join(dir, "a.txt")), read(t, filepath.Join(dir, "gone.txt")))
	}
	for _, bad := range []string{"HEAD", "refs/heads/main", BackupPrefix + "../heads/main"} {
		if _, err := RestoreBackup(ctx, dir, bad); err != ErrNotBackup {
			t.Fatalf("%s: %v", bad, err)
		}
	}
}

func TestAbortPlanAndRestoreWithRenames(t *testing.T) {
	ctx := context.Background()

	// 1) Unrelated staged `git mv old.txt new.txt` during conflicted merge & rebase:
	// PlanAbort must include both old.txt and new.txt so Backup -> abort -> RestoreBackup
	// removes old.txt and restores new.txt without leaving duplicates.
	for _, kind := range []string{"merge", "rebase"} {
		t.Run("unrelated_mv_"+kind, func(t *testing.T) {
			dir := t.TempDir()
			put(t, filepath.Join(dir, "c.txt"), "base\n")
			put(t, filepath.Join(dir, "old.txt"), "unique content for rename detection\nline2\nline3\n")
			gitT(t, dir, "init", "-q")
			gitT(t, dir, "config", "diff.renames", "copies")
			gitT(t, dir, "add", ".")
			gitT(t, dir, "commit", "-qm", "base")

			gitT(t, dir, "checkout", "-qb", "other")
			put(t, filepath.Join(dir, "c.txt"), "other\n")
			gitT(t, dir, "commit", "-qam", "other")

			gitT(t, dir, "checkout", "-q", "main")
			put(t, filepath.Join(dir, "c.txt"), "main\n")
			gitT(t, dir, "commit", "-qam", "main")

			if kind == "merge" {
				stopT(t, dir, "merge", "other")
			} else {
				gitT(t, dir, "checkout", "-q", "other")
				stopT(t, dir, "rebase", "main")
			}

			gitT(t, dir, "mv", "old.txt", "new.txt")
			gitDir := filepath.Join(dir, ".git")
			op := ReadOperation(gitDir)
			if op == nil || op.Kind != kind {
				t.Fatalf("op = %+v", op)
			}
			plan, err := PlanAbort(ctx, dir, gitDir, *op)
			if err != nil {
				t.Fatal(err)
			}
			slices.Sort(plan.Backup)
			want := []string{"new.txt", "old.txt"}
			if !slices.Equal(plan.Backup, want) {
				t.Fatalf("plan.Backup = %q, want %q", plan.Backup, want)
			}
			ref, err := Backup(ctx, dir, plan.Backup, "backup rename")
			if err != nil {
				t.Fatal(err)
			}
			gitT(t, dir, kind, "--abort")
			if read(t, filepath.Join(dir, "old.txt")) == "<missing>" || read(t, filepath.Join(dir, "new.txt")) != "<missing>" {
				t.Fatalf("after abort expected old.txt restored and new.txt gone")
			}
			restored, err := RestoreBackup(ctx, dir, ref)
			if err != nil {
				t.Fatal(err)
			}
			slices.Sort(restored)
			if !slices.Equal(restored, want) {
				t.Fatalf("restored = %q, want %q", restored, want)
			}
			if read(t, filepath.Join(dir, "old.txt")) != "<missing>" {
				t.Fatalf("old.txt still exists after RestoreBackup: %q", read(t, filepath.Join(dir, "old.txt")))
			}
			if got := read(t, filepath.Join(dir, "new.txt")); got != "unique content for rename detection\nline2\nline3\n" {
				t.Fatalf("new.txt = %q", got)
			}
		})
	}

	// 2) Operation-owned renames in merge and revert (even with diff.renames=copies)
	// must be recognized as operation-owned, yielding empty plan.Backup.
	for _, kind := range []string{"merge", "revert"} {
		t.Run("operation_owned_rename_"+kind, func(t *testing.T) {
			dir := t.TempDir()
			put(t, filepath.Join(dir, "c.txt"), "base\n")
			put(t, filepath.Join(dir, "src.txt"), "renamed file payload with plenty of lines\n2\n3\n4\n")
			gitT(t, dir, "init", "-q")
			gitT(t, dir, "config", "diff.renames", "copies")
			gitT(t, dir, "add", ".")
			gitT(t, dir, "commit", "-qm", "base")

			if kind == "merge" {
				gitT(t, dir, "checkout", "-qb", "other")
				put(t, filepath.Join(dir, "c.txt"), "other\n")
				gitT(t, dir, "mv", "src.txt", "dst.txt")
				gitT(t, dir, "commit", "-qam", "other rename")

				gitT(t, dir, "checkout", "-q", "main")
				put(t, filepath.Join(dir, "c.txt"), "main\n")
				gitT(t, dir, "commit", "-qam", "main")
				stopT(t, dir, "merge", "other")
			} else {
				put(t, filepath.Join(dir, "c.txt"), "v2\n")
				gitT(t, dir, "mv", "src.txt", "dst.txt")
				gitT(t, dir, "commit", "-qam", "rename and edit")

				put(t, filepath.Join(dir, "c.txt"), "v3\n")
				gitT(t, dir, "commit", "-qam", "edit c again")
				stopT(t, dir, "revert", "--no-edit", "HEAD~1")
			}

			gitDir := filepath.Join(dir, ".git")
			op := ReadOperation(gitDir)
			if op == nil || op.Kind != kind {
				t.Fatalf("op = %+v", op)
			}
			plan, err := PlanAbort(ctx, dir, gitDir, *op)
			if err != nil {
				t.Fatal(err)
			}
			if len(plan.Backup) != 0 {
				t.Fatalf("%s operation-owned rename misclassified into Backup: %q", kind, plan.Backup)
			}
		})
	}
}

func TestBackupDoesNotCorruptSplitIndex(t *testing.T) {
	dir := t.TempDir()
	put(t, filepath.Join(dir, "a.txt"), "a\n")
	put(t, filepath.Join(dir, "b.txt"), "b\n")
	gitT(t, dir, "init", "-q")
	gitT(t, dir, "add", ".")
	gitT(t, dir, "commit", "-qm", "base")

	gitT(t, dir, "config", "core.splitIndex", "true")
	gitT(t, dir, "config", "splitIndex.maxPercentChange", "0")
	gitT(t, dir, "config", "splitIndex.sharedIndexExpire", "now")
	gitT(t, dir, "update-index", "--split-index")

	gitDir := filepath.Join(dir, ".git")
	readShared := func() map[string][]byte {
		t.Helper()
		entries, err := os.ReadDir(gitDir)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string][]byte{}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "sharedindex.") {
				b, err := os.ReadFile(filepath.Join(gitDir, e.Name()))
				if err != nil {
					t.Fatal(err)
				}
				out[e.Name()] = b
			}
		}
		return out
	}
	sharedBefore := readShared()
	if len(sharedBefore) != 1 {
		t.Fatalf("expected 1 sharedindex.* before Backup, got %d", len(sharedBefore))
	}
	indexBefore, err := os.ReadFile(filepath.Join(gitDir, "index"))
	if err != nil {
		t.Fatal(err)
	}

	put(t, filepath.Join(dir, "a.txt"), "a-edited\n")
	put(t, filepath.Join(dir, "new.txt"), "new\n")
	if err := os.Remove(filepath.Join(dir, "b.txt")); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	ref, err := Backup(ctx, dir, []string{"a.txt", "b.txt", "new.txt"}, "split-index backup")
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if !strings.HasPrefix(ref, BackupPrefix) {
		t.Fatalf("unexpected ref: %q", ref)
	}

	if !maps.EqualFunc(sharedBefore, readShared(), bytes.Equal) {
		t.Fatal("Backup mutated .git/sharedindex.*")
	}
	indexAfter, err := os.ReadFile(filepath.Join(gitDir, "index"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(indexBefore, indexAfter) {
		t.Fatal("Backup mutated real .git/index")
	}
	// Real index must still be readable by git.
	_ = gitT(t, dir, "status", "--porcelain=v1")

	// Verify the backup restores cleanly after discarding changes.
	gitT(t, dir, "checkout", "--", "a.txt", "b.txt")
	if err := os.Remove(filepath.Join(dir, "new.txt")); err != nil {
		t.Fatal(err)
	}
	restored, err := RestoreBackup(ctx, dir, ref)
	if err != nil {
		t.Fatalf("RestoreBackup: %v", err)
	}
	slices.Sort(restored)
	if !slices.Equal(restored, []string{"a.txt", "b.txt", "new.txt"}) {
		t.Fatalf("restored = %v", restored)
	}
	if got := read(t, filepath.Join(dir, "a.txt")); got != "a-edited\n" {
		t.Fatalf("a.txt = %q", got)
	}
	if got := read(t, filepath.Join(dir, "b.txt")); got != "<missing>" {
		t.Fatalf("b.txt = %q", got)
	}
	if got := read(t, filepath.Join(dir, "new.txt")); got != "new\n" {
		t.Fatalf("new.txt = %q", got)
	}
}
