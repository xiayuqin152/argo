package providers

import (
	"context"
	"crypto/sha1"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"loom/internal/gitx"
)

func legacyTaskUntrackedDiff(t testing.TB, dir string, paths []string) string {
	t.Helper()
	var expected strings.Builder
	for _, path := range paths {
		out, err := gitx.Run(context.Background(), dir, nil, "diff", "--no-index", "--", os.DevNull, filepath.Join(dir, path))
		if err != nil && gitx.ExitCode(err) != 1 {
			t.Fatal(err)
		}
		expected.Write(out)
	}
	return expected.String()
}

func taskDiffUntrackedPaths(t testing.TB, repo string) []string {
	t.Helper()
	out, err := gitx.Run(context.Background(), repo, nil, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}

func TestTaskUntrackedBatchContract(t *testing.T) {
	for _, setting := range []string{"default", "core.quotePath=false", "core.filemode=false", "core.symlinks=false", "diff.noprefix=true", "diff.mnemonicprefix=true", "core.autocrlf=true", "core.abbrev=12", "core.ignorecase=true", "core.splitIndex=true", "diff.algorithm=histogram", "color.ui=always", "attributes", "order"} {
		t.Run(setting, func(t *testing.T) {
			repo := newGitRepo(t)
			if key, value, found := strings.Cut(setting, "="); found {
				gitFixture(t, repo, "config", key, value)
			}
			files := map[string][]byte{
				"empty": {}, "text": []byte("hello\n"), "binary": {0, 1, 2},
				"white space": []byte("white\n"), "new\nline": []byte("newline\n"),
				"quote\"\\tab\t": []byte("quote\n"), "目录": []byte("unicode\n"),
				"a.txt": []byte("a\r\nb\r\n"), "a/z": []byte("nested\n"),
				":(glob)*": []byte("literal\n"), "-option": []byte("literal option\n"),
			}
			for name, content := range files {
				path := filepath.Join(repo, name)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, content, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chmod(filepath.Join(repo, "text"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("missing\ntarget", filepath.Join(repo, "link")); err != nil {
				t.Fatal(err)
			}
			if setting == "attributes" {
				if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("a.txt text eol=lf\nbinary diff\ntext -diff\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if setting == "order" {
				order := filepath.Join(t.TempDir(), "order")
				if err := os.WriteFile(order, []byte("text\nbinary\na/*\n"), 0600); err != nil {
					t.Fatal(err)
				}
				gitFixture(t, repo, "config", "diff.orderFile", order)
			}
			paths := taskDiffUntrackedPaths(t, repo)
			before := gitFixture(t, repo, "status", "--porcelain=v1", "--untracked-files=all")
			expected := legacyTaskUntrackedDiff(t, repo, paths)
			actual, err := taskUntrackedBatchDiff(repo, paths)
			if err != nil || actual != expected {
				t.Fatalf("batch differs from legacy: err=%v\nexpected=%q\nactual=%q", err, expected, actual)
			}
			if after := gitFixture(t, repo, "status", "--porcelain=v1", "--untracked-files=all"); after != before {
				t.Fatalf("repo changed: before=%q after=%q", before, after)
			}
		})
	}
}

func TestTaskUntrackedPrivateLinkedWorktree(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo :\n目录")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, repo, "init", "-q")
	gitFixture(t, repo, "commit", "--allow-empty", "-qm", "base")
	worktree := filepath.Join(t.TempDir(), "work tree\n目录")
	gitFixture(t, repo, "worktree", "add", "-qb", "batch", worktree)
	for _, name := range []string{"one", "two"} {
		if err := os.WriteFile(filepath.Join(worktree, name), []byte("new\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := func() map[string][sha1.Size]byte {
		t.Helper()
		files := make(map[string][sha1.Size]byte)
		err := filepath.WalkDir(filepath.Join(repo, ".git"), func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if !entry.IsDir() {
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				files[path] = sha1.Sum(data)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
	paths := taskDiffUntrackedPaths(t, worktree)
	before := snapshot()
	expected := legacyTaskUntrackedDiff(t, worktree, paths)
	actual, err := taskUntrackedBatchDiff(worktree, paths)
	if err != nil || actual != expected {
		t.Fatalf("linked worktree batch mismatch: %v\nexpected=%q\nactual=%q", err, expected, actual)
	}
	if after := snapshot(); !reflect.DeepEqual(before, after) {
		t.Fatal("original Git metadata, index or object database changed")
	}
}

func TestTaskUntrackedConfiguredDriverFallback(t *testing.T) {
	for _, setting := range []string{"filter", "driver", "prefix"} {
		t.Run(setting, func(t *testing.T) {
			repo := newGitRepo(t)
			for _, name := range []string{"one", "two"} {
				if err := os.WriteFile(filepath.Join(repo, name), []byte("content\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var attributes string
			switch setting {
			case "filter":
				gitFixture(t, repo, "config", "filter.fixture.clean", "cat")
				attributes = "* filter=fixture\n"
			case "driver":
				gitFixture(t, repo, "config", "diff.fixture.textconv", "cat")
				attributes = "* diff=fixture\n"
			case "prefix":
				gitFixture(t, repo, "config", "diff.srcPrefix", "custom/")
			}
			if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte(attributes), 0600); err != nil {
				t.Fatal(err)
			}
			paths := taskDiffUntrackedPaths(t, repo)
			if _, err := taskUntrackedBatchDiff(repo, paths); err == nil {
				t.Fatal("configured driver must use legacy diff")
			}
			expected := legacyTaskUntrackedDiff(t, repo, paths)
			actual, err := taskUntrackedDiff(repo, paths)
			if err != nil || actual != expected {
				t.Fatalf("configured fallback mismatch: %v", err)
			}
		})
	}
}

func TestTaskUntrackedFallbackAndScope(t *testing.T) {
	repo := newGitRepo(t)
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(".gitattributes", "*.txt -diff\n")
	write(".gitignore", "ignored\n")
	write("deleted", "tracked\n")
	gitFixture(t, repo, "add", ".")
	gitFixture(t, repo, "commit", "-qm", "tracked fixture")
	write("ignored", "excluded\n")
	write("one.txt", "one\n")
	write("two.txt", "two\n")
	if err := os.Remove(filepath.Join(repo, "deleted")); err != nil {
		t.Fatal(err)
	}
	paths := taskDiffUntrackedPaths(t, repo)
	if strings.Join(paths, ",") != "one.txt,two.txt" {
		t.Fatal(paths)
	}
	for _, missingAttributes := range []bool{false, true} {
		if missingAttributes {
			if err := os.Remove(filepath.Join(repo, ".gitattributes")); err != nil {
				t.Fatal(err)
			}
			if _, err := taskUntrackedBatchDiff(repo, paths); err == nil {
				t.Fatal("missing indexed attributes must fall back")
			}
		}
		expected := legacyTaskUntrackedDiff(t, repo, paths)
		actual, err := taskUntrackedDiff(repo, paths)
		if err != nil || actual != expected {
			t.Fatalf("fallback mismatch: %v", err)
		}
	}
	if out, err := taskUntrackedDiff(repo, nil); err != nil || out != "" {
		t.Fatalf("empty: %q %v", out, err)
	}
	if err := os.Remove(filepath.Join(repo, "two.txt")); err != nil {
		t.Fatal(err)
	}
	out, err := taskUntrackedDiff(repo, paths)
	if err != nil || out != legacyTaskUntrackedDiff(t, repo, paths) {
		t.Fatalf("missing file must retain legacy output and exit-1 handling: %v", err)
	}
}

func TestTaskUntrackedAbbreviationUsesRepositoryObjects(t *testing.T) {
	repo := newGitRepo(t)
	gitFixture(t, repo, "config", "core.abbrev", "4")
	target := "target\n"
	targetHash := fmt.Sprintf("%x", sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(target), target))))
	var collision string
	for candidate := 0; ; candidate++ {
		collision = fmt.Sprintf("collision %d\n", candidate)
		hash := fmt.Sprintf("%x", sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(collision), collision))))
		if hash[:4] == targetHash[:4] {
			break
		}
	}
	path := filepath.Join(t.TempDir(), "collision")
	if err := os.WriteFile(path, []byte(collision), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, repo, "hash-object", "-w", "--", path)
	for _, name := range []string{"one", "two"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(target), 0600); err != nil {
			t.Fatal(err)
		}
	}
	paths := taskDiffUntrackedPaths(t, repo)
	expected := legacyTaskUntrackedDiff(t, repo, paths)
	actual, err := taskUntrackedBatchDiff(repo, paths)
	if err != nil || expected != actual {
		t.Fatalf("repository abbreviation mismatch: %v\nexpected=%q\nactual=%q", err, expected, actual)
	}
}

// Regression for providers-taskdiff-untracked-batch-fails-in-sparse-worktree:
// taskUntrackedBatchDiff must pass -c core.sparseCheckout=false so DiffTask
// works on sparse-checkout worktrees containing untracked files outside the
// sparse cone.
func TestTaskUntrackedBatchDiffInSparseWorktree(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	for name, body := range map[string]string{
		"a/tracked.txt": "a\n",
		"b/tracked.txt": "b\n",
	} {
		p := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gitFixture(t, repo, "add", "-A")
	gitFixture(t, repo, "commit", "-qm", "seed dirs")
	baseCommit := strings.TrimSpace(gitFixture(t, repo, "rev-parse", "HEAD"))

	wt := filepath.Join(t.TempDir(), "sparse-wt")
	if _, err := gitx.AddWorktreeID(context.Background(), repo, wt, []string{"-b", "feat/sparse", wt, "HEAD"}, []string{"a"}); err != nil {
		t.Fatalf("AddWorktreeID: %v", err)
	}
	for name, body := range map[string]string{
		"a/in.txt":       "inside cone\n",
		"outside/u1.txt": "outside one\n",
		"outside/u2.txt": "outside two\n",
	} {
		p := filepath.Join(wt, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	paths := taskDiffUntrackedPaths(t, wt)
	expected := legacyTaskUntrackedDiff(t, wt, paths)
	actual, err := taskUntrackedDiff(wt, paths)
	if err != nil {
		t.Fatalf("taskUntrackedDiff on sparse worktree: %v", err)
	}
	if actual != expected {
		t.Fatalf("sparse untracked diff mismatch:\ngot:\n%s\nwant:\n%s", actual, expected)
	}
	if got := strings.TrimSpace(gitFixture(t, wt, "config", "--get", "core.sparseCheckout")); got != "true" {
		t.Fatalf("core.sparseCheckout mutated to %q", got)
	}

	// Verify DiffTask(id, "full") end-to-end on the sparse task worktree.
	gitDir, err := gitx.GitDir(wt)
	if err != nil {
		t.Fatal(err)
	}
	writeTaskFixture(t, TaskMeta{
		ID: "sparse-diff", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: wt, Status: TaskDone, Outcome: OutcomeReportedDone,
		Worktree: &TaskWorktree{
			Repo: repo, Branch: "feat/sparse", Base: "master", BaseCommit: baseCommit,
			Path: wt, GitDir: gitDir,
		},
	}, "p")
	diff, err := DiffTask("sparse-diff", "full")
	if err != nil {
		t.Fatalf("DiffTask(full) on sparse worktree: %v", err)
	}
	if diff.UntrackedDiff != expected {
		t.Fatalf("DiffTask untracked diff mismatch:\ngot:\n%s\nwant:\n%s", diff.UntrackedDiff, expected)
	}
}

func BenchmarkTaskUntrackedLatency(b *testing.B) {
	repo := b.TempDir()
	if _, err := gitx.Run(context.Background(), repo, nil, "init", "-q"); err != nil {
		b.Fatal(err)
	}
	paths := make([]string, 2000)
	for index := range paths {
		paths[index] = fmt.Sprintf("untracked-%04d.txt", index)
		if err := os.WriteFile(filepath.Join(repo, paths[index]), []byte("same controlled sample\n"), 0600); err != nil {
			b.Fatal(err)
		}
	}
	var expected string
	for _, method := range []string{"legacy", "batch"} {
		b.Run(method, func(b *testing.B) {
			for iteration := 0; iteration < b.N; iteration++ {
				var output string
				if method == "legacy" {
					output = legacyTaskUntrackedDiff(b, repo, paths)
					expected = output
				} else {
					var err error
					output, err = taskUntrackedBatchDiff(repo, paths)
					if err != nil {
						b.Fatal(err)
					}
					if expected != "" && output != expected {
						b.Fatal("batch output differs from the same legacy sample")
					}
				}
				b.ReportMetric(float64(len(output)), "output-bytes")
			}
		})
	}
}
