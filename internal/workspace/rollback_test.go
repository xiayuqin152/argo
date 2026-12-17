package workspace

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// hook runs fn at one testHook stage for the duration of the test.
func hook(t *testing.T, stages map[string]func()) {
	t.Helper()
	old := testHook
	testHook = func(stage string) {
		if fn := stages[stage]; fn != nil {
			fn()
		}
	}
	t.Cleanup(func() { testHook = old })
}

// WT-RB: what happens between planning and creation, or before a rollback,
// decides what the rollback may delete.
func TestAddRepoWorktreesRollbackKeepsWhatItDidNotMake(t *testing.T) {
	cases := []struct {
		name    string
		hooks   func(a, b string) map[string]func()
		wantErr []string
		check   func(t *testing.T, a, b string)
	}{
		{
			// The user creates the task's branch after the plan saw it free,
			// at the very commit the task starts from: git refuses -b and the
			// branch stays although it looks exactly like one Argo would make.
			name: "branch created after planning",
			hooks: func(a, b string) map[string]func() {
				return map[string]func(){"planned": func() { gitTest(t, a, "branch", "t", "HEAD") }}
			},
			wantErr: []string{"已被别处建立，没有动它"},
			check: func(t *testing.T, a, b string) {
				if out, _ := gitRun(a, "rev-parse", "--verify", "--quiet", "refs/heads/t"); out != gitOut(t, a, "rev-parse", "HEAD") {
					t.Fatal("the user's branch moved or vanished")
				}
			},
		},
		{
			// b fails after a was made; meanwhile work is committed on a's new
			// branch. The worktree goes, the branch with the work stays.
			name: "branch moved before rollback",
			hooks: func(a, b string) map[string]func() {
				return map[string]func(){
					"planned":  func() { block(t, b) },
					"rollback": func() { gitTest(t, WorktreeDest(a, "t"), "commit", "-q", "--allow-empty", "-m", "agent work") },
				}
			},
			wantErr: []string{"回滚未完成", "已不在创建时的提交", "保留"},
			check: func(t *testing.T, a, b string) {
				if gitOut(t, a, "log", "-1", "--format=%s", "refs/heads/t") != "agent work" {
					t.Fatal("the branch with new work was deleted")
				}
				if _, err := os.Lstat(WorktreeDest(a, "t")); err == nil {
					t.Fatal("a's worktree was left behind")
				}
			},
		},
		{
			name: "same checkout path reused before rollback",
			hooks: func(a, b string) map[string]func() {
				wt := WorktreeDest(a, "t")
				return map[string]func(){
					"planned": func() { block(t, b) },
					"rollback": func() {
						gitTest(t, a, "worktree", "remove", wt)
						gitTest(t, a, "worktree", "add", "-q", wt, "t")
					},
				}
			},
			wantErr: []string{"回滚未完成", "保留"},
			check: func(t *testing.T, a, b string) {
				if _, err := os.Stat(WorktreeDest(a, "t") + "/tracked.txt"); err != nil {
					t.Fatalf("lost replacement: %v", err)
				}
			},
		},
		{
			// Nothing changed: everything this call made is gone, its task base
			// record too, and the same request works once b is free.
			name: "plain failure leaves nothing",
			hooks: func(a, b string) map[string]func() {
				return map[string]func(){"planned": func() { block(t, b) }}
			},
			check: func(t *testing.T, a, b string) {
				if out, _ := gitRun(a, "rev-parse", "--verify", "--quiet", "refs/heads/t"); out != "" {
					t.Fatalf("Argo's branch survived the rollback: %s", out)
				}
				if out, _ := gitRun(a, "config", "--get", "branch.t.argoBase"); out != "" {
					t.Fatalf("task base record left: %s", out)
				}
				if _, err := os.Stat(WorktreeDest(b, "t") + "/user.txt"); err != nil {
					t.Fatal("the rollback removed the directory that was in b's way")
				}
				os.RemoveAll(WorktreeDest(b, "t"))
				testHook = func(string) {}
				if _, err := AddRepoWorktrees([]string{a, b}, "t", nil); err != nil {
					t.Fatalf("retry: %v", err)
				}
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, b := setupRepo(t), setupRepo(t)
			hook(t, c.hooks(a, b))
			_, err := AddRepoWorktrees([]string{a, b}, "t", nil)
			if err == nil {
				t.Fatal("creation succeeded")
			}
			if len(c.wantErr) == 0 && strings.Contains(err.Error(), "回滚未完成") {
				t.Fatalf("a clean rollback reports leftovers: %v", err)
			}
			for _, w := range c.wantErr {
				if !strings.Contains(err.Error(), w) {
					t.Fatalf("error %q lacks %q", err, w)
				}
			}
			c.check(t, a, b)
		})
	}
}

func gitRun(dir string, args ...string) (string, error) {
	out, err := execGit(dir, args...)
	return strings.TrimSpace(out), err
}

func execGit(dir string, args ...string) (string, error) {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	return string(out), err
}

// block puts a file where b's worktree goes after planning, so its add fails.
func block(t *testing.T, b string) {
	t.Helper()
	d := WorktreeDest(b, "t")
	if err := os.MkdirAll(d, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d+"/user.txt", []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
}
