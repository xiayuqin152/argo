package gitx

import (
	"context"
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
