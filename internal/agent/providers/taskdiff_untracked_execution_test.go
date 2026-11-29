package providers

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/gitx"
)

func TestTaskUntrackedExecutionBoundaries(t *testing.T) {
	for _, scenario := range []string{"hook-default", "hook-configured", "config", "ls-files", "check-attr", "rev-parse", "add", "diff"} {
		t.Run(scenario, func(t *testing.T) {
			repo := newGitRepo(t)
			paths := []string{"one", "two"}
			for _, path := range paths {
				if err := os.WriteFile(filepath.Join(repo, path), []byte("content\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			hookCase := strings.HasPrefix(scenario, "hook-")
			marker := filepath.Join(repo, ".git", "taskdiff-hook-ran")
			if hookCase {
				hooks := filepath.Join(repo, ".git", "hooks")
				if scenario == "hook-configured" {
					hooks = t.TempDir()
					gitFixture(t, repo, "config", "core.hooksPath", hooks)
				}
				t.Setenv("TASKDIFF_HOOK_MARKER", marker)
				script := "#!/bin/sh\nprintf 'hook ran\\n' >> \"$TASKDIFF_HOOK_MARKER\"\n"
				if err := os.WriteFile(filepath.Join(hooks, "post-index-change"), []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
			}
			expected := legacyTaskUntrackedDiff(t, repo, paths)
			realGit, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			bin, private := t.TempDir(), t.TempDir()
			trace := filepath.Join(bin, "trace")
			script := `#!/bin/sh
printf '%s\n' "$*" >> "$TASKDIFF_TRACE"
case "$TASKDIFF_FAILURE:$*" in
  config:*' config '*|ls-files:*' ls-files '*|check-attr:*' check-attr '*|rev-parse:*' rev-parse '*|add:*' add '*|diff:*' --ita-invisible-in-index '*)
    echo "taskdiff-injected-$TASKDIFF_FAILURE" >&2
    exit 73;;
esac
exec "$TASKDIFF_REAL_GIT" "$@"
`
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("TMPDIR", private)
			t.Setenv("TASKDIFF_TRACE", trace)
			t.Setenv("TASKDIFF_REAL_GIT", realGit)
			t.Setenv("TASKDIFF_FAILURE", scenario)
			actual, err := taskUntrackedDiff(repo, paths)
			commands, readErr := os.ReadFile(trace)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if hookCase {
				if err != nil || actual != expected {
					t.Fatalf("hook isolation changed output: %v", err)
				}
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatalf("repository hook executed: %v", err)
				}
				if !strings.Contains(string(commands), " add ") {
					t.Fatal("hook isolation did not exercise the private index")
				}
			} else {
				var gitError *gitx.Error
				if !errors.As(err, &gitError) || gitx.ExitCode(err) != 73 || gitError.Stderr != "taskdiff-injected-"+scenario || gitError.Dir != repo {
					t.Fatalf("original Git failure was not returned: %v", err)
				}
			}
			if strings.Contains(string(commands), "--no-index") {
				t.Fatal("batch execution unexpectedly used the per-file path")
			}
			entries, err := os.ReadDir(private)
			if err != nil || len(entries) != 0 {
				t.Fatalf("private index/objects not cleaned: %v %v", entries, err)
			}
		})
	}
}
