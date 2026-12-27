package gitx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{
		"-c", "user.name=tester",
		"-c", "user.email=tester@example.com",
		"-c", "init.defaultBranch=main",
		"-c", "commit.gpgsign=false",
	}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestDirsHardening(t *testing.T) {
	t.Run("rejects malformed and non-regular git files", func(t *testing.T) {
		targetDir := filepath.Join(t.TempDir(), "real-git-dir")
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			t.Fatal(err)
		}
		targetFile := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(targetFile, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name  string
			setup func(root string)
		}{
			{
				name:  "empty .git file",
				setup: func(root string) { _ = os.WriteFile(filepath.Join(root, ".git"), nil, 0o644) },
			},
			{
				name:  "empty gitdir target",
				setup: func(root string) { _ = os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir:   \n"), 0o644) },
			},
			{
				name:  "multi-line gitdir target",
				setup: func(root string) { _ = os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: "+targetDir+"\nextra\n"), 0o644) },
			},
			{
				name:  "dangling gitdir target",
				setup: func(root string) { _ = os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: /nonexistent/path/to/git\n"), 0o644) },
			},
			{
				name:  "gitdir points to regular file",
				setup: func(root string) { _ = os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: "+targetFile+"\n"), 0o644) },
			},
			{
				name:  "gitdir missing space after colon",
				setup: func(root string) { _ = os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir:"+targetDir+"\n"), 0o644) },
			},
			{
				name:  "gitdir leading space",
				setup: func(root string) { _ = os.WriteFile(filepath.Join(root, ".git"), []byte("  gitdir: "+targetDir+"\n"), 0o644) },
			},
			{
				name:  "gitdir leading newline",
				setup: func(root string) { _ = os.WriteFile(filepath.Join(root, ".git"), []byte("\ngitdir: "+targetDir+"\n"), 0o644) },
			},
			{
				name:  "gitdir tab after colon",
				setup: func(root string) { _ = os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir:\t"+targetDir+"\n"), 0o644) },
			},
			{
				name:  "gitdir two spaces after colon",
				setup: func(root string) { _ = os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir:  "+targetDir+"\n"), 0o644) },
			},
			{
				name: "oversized .git file",
				setup: func(root string) {
					_ = os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: "+targetDir+" "+strings.Repeat("a", 8192)), 0o644)
				},
			},
			{
				name:  "broken symlink .git",
				setup: func(root string) { _ = os.Symlink(filepath.Join(root, "missing"), filepath.Join(root, ".git")) },
			},
			{
				name: "empty commondir file",
				setup: func(root string) {
					gd := filepath.Join(root, ".git")
					_ = os.MkdirAll(gd, 0o755)
					_ = os.WriteFile(filepath.Join(gd, "commondir"), []byte("   \n"), 0o644)
				},
			},
			{
				name: "multi-line commondir file",
				setup: func(root string) {
					gd := filepath.Join(root, ".git")
					_ = os.MkdirAll(gd, 0o755)
					_ = os.WriteFile(filepath.Join(gd, "commondir"), []byte("..\n..\n"), 0o644)
				},
			},
			{
				name: "broken symlink commondir",
				setup: func(root string) {
					gd := filepath.Join(root, ".git")
					_ = os.MkdirAll(gd, 0o755)
					_ = os.Symlink(filepath.Join(gd, "missing"), filepath.Join(gd, "commondir"))
				},
			},
			{
				name: "dangling commondir target",
				setup: func(root string) {
					gd := filepath.Join(root, ".git")
					_ = os.MkdirAll(gd, 0o755)
					_ = os.WriteFile(filepath.Join(gd, "commondir"), []byte("/nonexistent/path/to/common\n"), 0o644)
				},
			},
			{
				name: "commondir points to regular file",
				setup: func(root string) {
					gd := filepath.Join(root, ".git")
					_ = os.MkdirAll(gd, 0o755)
					_ = os.WriteFile(filepath.Join(gd, "commondir"), []byte(targetFile+"\n"), 0o644)
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				tc.setup(root)
				if gd, cd, ok := Dirs(root); ok {
					t.Fatalf("Dirs(%s) = (%q, %q, true), want false", tc.name, gd, cd)
				}
			})
		}
	})

	t.Run("fifo .git does not block", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("no fifo on windows")
		}
		root := t.TempDir()
		fifo := filepath.Join(root, ".git")
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, ok := Dirs(root); ok {
			t.Fatal("FIFO .git must be rejected")
		}
		hasDotGit, _, _, err := InspectGitRoot(root)
		if !hasDotGit || err == nil {
			t.Fatalf("InspectGitRoot(FIFO) = (%v, %v), want (true, error)", hasDotGit, err)
		}
	})
}

func TestHasValidHead(t *testing.T) {
	valid := []struct {
		name    string
		content string
	}{
		{"symref", "ref: refs/heads/main\n"},
		{"symref no space", "ref:refs/heads/topic\n"},
		{"symref reftable stub", "ref: refs/heads/.invalid\n"},
		{"symref utf8 branch", "ref: refs/heads/修复\n"},
		{"symref trailing spaces crlf", "ref: refs/heads/main   \r\n"},
		{"sha1 lower", strings.Repeat("a", 40) + "\n"},
		{"sha1 upper", strings.Repeat("A", 40) + "\n"},
		{"sha256", strings.Repeat("0123456789abcdef", 4) + "\n"},
	}
	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			gd := t.TempDir()
			if err := os.WriteFile(filepath.Join(gd, "HEAD"), []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			if !HasValidHead(gd) {
				t.Fatalf("HasValidHead(%q) = false, want true", tc.content)
			}
		})
	}

	invalid := []struct {
		name  string
		setup func(gd string)
	}{
		{"missing", func(string) {}},
		{"directory", func(gd string) { _ = os.MkdirAll(filepath.Join(gd, "HEAD"), 0o755) }},
		{"empty", func(gd string) { _ = os.WriteFile(filepath.Join(gd, "HEAD"), nil, 0o644) }},
		{"blank ref", func(gd string) { _ = os.WriteFile(filepath.Join(gd, "HEAD"), []byte("ref:   \n"), 0o644) }},
		{"space in ref", func(gd string) { _ = os.WriteFile(filepath.Join(gd, "HEAD"), []byte("ref: refs/heads/bad ref\n"), 0o644) }},
		{"leading space symref", func(gd string) { _ = os.WriteFile(filepath.Join(gd, "HEAD"), []byte(" ref: refs/heads/main\n"), 0o644) }},
		{"leading newline symref", func(gd string) { _ = os.WriteFile(filepath.Join(gd, "HEAD"), []byte("\nref: refs/heads/main\n"), 0o644) }},
		{"leading space oid", func(gd string) { _ = os.WriteFile(filepath.Join(gd, "HEAD"), []byte(" "+strings.Repeat("a", 40)+"\n"), 0o644) }},
		{"non-refs symref", func(gd string) { _ = os.WriteFile(filepath.Join(gd, "HEAD"), []byte("ref: foo\n"), 0o644) }},
		{"self HEAD symref", func(gd string) { _ = os.WriteFile(filepath.Join(gd, "HEAD"), []byte("ref: HEAD\n"), 0o644) }},
		{"bare refs slash", func(gd string) { _ = os.WriteFile(filepath.Join(gd, "HEAD"), []byte("ref: refs/\n"), 0o644) }},
		{"empty segment", func(gd string) { _ = os.WriteFile(filepath.Join(gd, "HEAD"), []byte("ref: refs/heads//main\n"), 0o644) }},
		{"dotdot traversal under refs", func(gd string) { _ = os.WriteFile(filepath.Join(gd, "HEAD"), []byte("ref: refs/heads/../../etc/passwd\n"), 0o644) }},
		{"dotdot relative traversal", func(gd string) { _ = os.WriteFile(filepath.Join(gd, "HEAD"), []byte("ref: ../../../tmp/fifo\n"), 0o644) }},
		{"dot segment", func(gd string) { _ = os.WriteFile(filepath.Join(gd, "HEAD"), []byte("ref: refs/heads/./main\n"), 0o644) }},
		{"backslash in ref", func(gd string) { _ = os.WriteFile(filepath.Join(gd, "HEAD"), []byte("ref: refs/heads\\main\n"), 0o644) }},
		{"vertical tab after ref", func(gd string) { _ = os.WriteFile(filepath.Join(gd, "HEAD"), []byte("ref:\vrefs/heads/main\n"), 0o644) }},
		{"form feed after ref", func(gd string) { _ = os.WriteFile(filepath.Join(gd, "HEAD"), []byte("ref:\frefs/heads/main\n"), 0o644) }},
		{"control char in ref", func(gd string) { _ = os.WriteFile(filepath.Join(gd, "HEAD"), []byte("ref: refs/heads/a\x01b\n"), 0o644) }},
		{"multi-line", func(gd string) { _ = os.WriteFile(filepath.Join(gd, "HEAD"), []byte("ref: refs/heads/main\ngarbage\n"), 0o644) }},
		{"short hex", func(gd string) { _ = os.WriteFile(filepath.Join(gd, "HEAD"), []byte(strings.Repeat("a", 39)+"\n"), 0o644) }},
		{"non-hex", func(gd string) { _ = os.WriteFile(filepath.Join(gd, "HEAD"), []byte(strings.Repeat("g", 40)+"\n"), 0o644) }},
		{"garbage", func(gd string) { _ = os.WriteFile(filepath.Join(gd, "HEAD"), []byte("corrupt\n"), 0o644) }},
	}
	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			gd := t.TempDir()
			tc.setup(gd)
			if HasValidHead(gd) {
				t.Fatalf("HasValidHead(%s) = true, want false", tc.name)
			}
		})
	}

	if runtime.GOOS != "windows" {
		t.Run("invalid/fifo HEAD does not block", func(t *testing.T) {
			gd := t.TempDir()
			if err := syscall.Mkfifo(filepath.Join(gd, "HEAD"), 0o600); err != nil {
				t.Fatal(err)
			}
			if HasValidHead(gd) {
				t.Fatal("FIFO HEAD must be rejected")
			}
		})
	}
}

func TestInspectGitRootAndRootGitDir(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()

	// 1. Plain folder (standalone and nested inside parent repo): no .git, must NOT climb.
	plain := filepath.Join(base, "plain")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	if gd, hasDotGit, err := RootGitDir(ctx, plain); gd != "" || hasDotGit || err != nil {
		t.Fatalf("plain dir = (%q, %v, %v), want (\"\", false, nil)", gd, hasDotGit, err)
	}

	// 2. Normal repo + symlinked root.
	parent := filepath.Join(base, "parent")
	if err := os.MkdirAll(parent, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "seed.txt"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, parent, "init", "-q")
	runTestGit(t, parent, "add", "seed.txt")
	runTestGit(t, parent, "commit", "-qm", "init")

	nestedPlain := filepath.Join(parent, "subplain")
	if err := os.MkdirAll(nestedPlain, 0o755); err != nil {
		t.Fatal(err)
	}
	if gd, hasDotGit, err := RootGitDir(ctx, nestedPlain); gd != "" || hasDotGit || err != nil {
		t.Fatalf("nested plain dir climbed to parent: (%q, %v, %v)", gd, hasDotGit, err)
	}

	gd, hasDotGit, err := RootGitDir(ctx, parent)
	if err != nil || !hasDotGit || RealPath(gd) != RealPath(filepath.Join(parent, ".git")) {
		t.Fatalf("normal repo = (%q, %v, %v)", gd, hasDotGit, err)
	}

	alias := filepath.Join(base, "parent-alias")
	if err := os.Symlink(parent, alias); err != nil {
		t.Fatal(err)
	}
	if gd2, hasDotGit2, err2 := RootGitDir(ctx, alias); err2 != nil || !hasDotGit2 || RealPath(gd2) != RealPath(filepath.Join(parent, ".git")) {
		t.Fatalf("symlinked repo = (%q, %v, %v)", gd2, hasDotGit2, err2)
	}

	// 3. Linked worktree (including relative gitdir accessed via symlink).
	wt := filepath.Join(base, "wt-task")
	runTestGit(t, parent, "worktree", "add", "-q", "-b", "task", wt)
	wtGD, wtHas, wtErr := RootGitDir(ctx, wt)
	if wtErr != nil || !wtHas || !strings.Contains(filepath.ToSlash(wtGD), "/worktrees/wt-task") {
		t.Fatalf("worktree = (%q, %v, %v)", wtGD, wtHas, wtErr)
	}
	relTarget, err := filepath.Rel(wt, wtGD)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+relTarget+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wtAlias := filepath.Join(t.TempDir(), "wt-alias")
	if err := os.Symlink(wt, wtAlias); err != nil {
		t.Fatal(err)
	}
	if gdA, hasA, errA := RootGitDir(ctx, wtAlias); errA != nil || !hasA || RealPath(gdA) != RealPath(wtGD) {
		t.Fatalf("symlinked worktree with relative gitdir = (%q, %v, %v)", gdA, hasA, errA)
	}

	// 4. Git submodule.
	subOrigin := filepath.Join(base, "sub-origin")
	if err := os.MkdirAll(subOrigin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subOrigin, "mod.go"), []byte("package mod\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, subOrigin, "init", "-q")
	runTestGit(t, subOrigin, "add", "mod.go")
	runTestGit(t, subOrigin, "commit", "-qm", "sub init")
	runTestGit(t, parent, "-c", "protocol.file.allow=always", "submodule", "add", "-q", subOrigin, "vendor-sub")
	subPath := filepath.Join(parent, "vendor-sub")
	subGD, subHas, subErr := RootGitDir(ctx, subPath)
	if subErr != nil || !subHas || !strings.Contains(filepath.ToSlash(subGD), "/modules/vendor-sub") {
		t.Fatalf("submodule = (%q, %v, %v)", subGD, subHas, subErr)
	}

	// 5. Invalid own .git cases — both standalone AND nested inside parent repo (must NOT climb!).
	invalidCases := []struct {
		name      string
		needsGit  bool // true when structural check passes and git rev-parse rejects it
		setup     func(dir string)
	}{
		{
			name:  "empty .git dir",
			setup: func(dir string) { _ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755) },
		},
		{
			name: "corrupt HEAD",
			setup: func(dir string) {
				_ = os.MkdirAll(filepath.Join(dir, ".git", "objects"), 0o755)
				_ = os.MkdirAll(filepath.Join(dir, ".git", "refs"), 0o755)
				_ = os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("not-a-valid-head\n"), 0o644)
			},
		},
		{
			name:  "empty .git file",
			setup: func(dir string) { _ = os.WriteFile(filepath.Join(dir, ".git"), nil, 0o644) },
		},
		{
			name:  "dangling .git file",
			setup: func(dir string) { _ = os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: ./missing-gitdir\n"), 0o644) },
		},
		{
			name:  "broken .git symlink",
			setup: func(dir string) { _ = os.Symlink(filepath.Join(dir, "nowhere"), filepath.Join(dir, ".git")) },
		},
		{
			name:     "corrupt git config",
			needsGit: true,
			setup: func(dir string) {
				runTestGit(t, dir, "init", "-q")
				_ = os.WriteFile(filepath.Join(dir, ".git", "config"), []byte("[core\n broken\n"), 0o644)
			},
		},
		{
			name:     "core.bare=true",
			needsGit: true,
			setup: func(dir string) {
				runTestGit(t, dir, "init", "-q")
				runTestGit(t, dir, "config", "core.bare", "true")
			},
		},
	}

	for _, tc := range invalidCases {
		for _, loc := range []struct {
			label  string
			parent string
		}{
			{"standalone", base},
			{"nested-in-parent-repo", parent},
		} {
			t.Run(tc.name+"/"+loc.label, func(t *testing.T) {
				dir := filepath.Join(loc.parent, "bad-"+strings.ReplaceAll(tc.name, " ", "-")+"-"+loc.label)
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				tc.setup(dir)

				has, _, _, ierr := InspectGitRoot(dir)
				if !has {
					t.Fatalf("InspectGitRoot: hasDotGit=false, want true")
				}
				if !tc.needsGit && ierr == nil {
					t.Fatalf("InspectGitRoot: expected structural error, got nil")
				}

				gd, hasDotGit, err := RootGitDir(ctx, dir)
				if !hasDotGit || err == nil || gd != "" {
					t.Fatalf("RootGitDir(%s/%s) = (%q, %v, %v), want (\"\", true, error)", tc.name, loc.label, gd, hasDotGit, err)
				}
			})
		}
	}

	// 6. .git file pointing to a gitdir whose core.worktree is a different directory: toplevel != child -> rejected.
	t.Run("gitfile resolving to different toplevel", func(t *testing.T) {
		other := filepath.Join(base, "other-worktree")
		if err := os.MkdirAll(other, 0o755); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, other, "init", "-q")
		runTestGit(t, other, "config", "core.worktree", other)

		child := filepath.Join(base, "mismatched-child")
		if err := os.MkdirAll(child, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(child, ".git"), []byte("gitdir: "+filepath.Join(other, ".git")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if gd, hasDotGit, err := RootGitDir(ctx, child); !hasDotGit || err == nil || gd != "" {
			t.Fatalf("expected toplevel mismatch error, got (%q, %v, %v)", gd, hasDotGit, err)
		}
	})

	// 7. Structurally invalid .git must NOT spawn git at all.
	t.Run("structural failure does not spawn git", func(t *testing.T) {
		dir := filepath.Join(base, "no-git-spawn")
		if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(base, "git-was-spawned")
		fakeBin := filepath.Join(base, "fake-bin")
		if err := os.MkdirAll(fakeBin, 0o755); err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\necho spawned > \"" + marker + "\"\nexit 99\n"
		if err := os.WriteFile(filepath.Join(fakeBin, "git"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", fakeBin)
		if gd, hasDotGit, err := RootGitDir(ctx, dir); !hasDotGit || err == nil || gd != "" {
			t.Fatalf("RootGitDir = (%q, %v, %v), want (\"\", true, error)", gd, hasDotGit, err)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("RootGitDir spawned git for a structurally invalid .git directory")
		}

		// Malformed gitfile pointing at a real valid gitdir must also fail structurally without spawning git.
		badFileDir := filepath.Join(base, "no-git-spawn-bad-gitfile")
		if err := os.MkdirAll(badFileDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(badFileDir, ".git"), []byte("gitdir:"+filepath.Join(parent, ".git")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if gd, hasDotGit, err := RootGitDir(ctx, badFileDir); !hasDotGit || err == nil || gd != "" {
			t.Fatalf("RootGitDir(malformed gitfile) = (%q, %v, %v), want (\"\", true, error)", gd, hasDotGit, err)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("RootGitDir spawned git for a malformed gitfile")
		}
	})
}

func TestCeilingEnv(t *testing.T) {
	dir := t.TempDir()
	env := CeilingEnv(dir)
	wantParent := filepath.Dir(RealPath(dir))
	if len(env) != 1 || env[0] != "GIT_CEILING_DIRECTORIES="+wantParent {
		t.Fatalf("CeilingEnv(%q) = %v, want GIT_CEILING_DIRECTORIES=%s", dir, env, wantParent)
	}
	if env := CeilingEnv(string(filepath.Separator)); env != nil {
		t.Fatalf("CeilingEnv(root) = %v, want nil", env)
	}
	colonParent := filepath.Join(t.TempDir(), "a"+string(filepath.ListSeparator)+"b")
	child := filepath.Join(colonParent, "child")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	if env := CeilingEnv(child); env != nil {
		t.Fatalf("CeilingEnv(parent with ListSeparator) = %v, want nil", env)
	}
}

func TestDirsSymlinkedCommondirAndRelativeGitdir(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	deepRepo := filepath.Join(base, "deep", "nested", "repo")
	if err := os.MkdirAll(deepRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deepRepo, "seed.txt"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, deepRepo, "init", "-q")
	runTestGit(t, deepRepo, "add", "seed.txt")
	runTestGit(t, deepRepo, "commit", "-qm", "init")

	wt := filepath.Join(base, "wt-orig")
	runTestGit(t, deepRepo, "worktree", "add", "-q", "-b", "task", wt)
	wtGitDir := filepath.Join(deepRepo, ".git", "worktrees", "wt-orig")
	wantCommon := RealPath(filepath.Join(deepRepo, ".git"))

	// (a) Symlinked .git pointing to a linked worktree gitdir with relative commondir "../..".
	symWT := filepath.Join(t.TempDir(), "sym-wt")
	if err := os.MkdirAll(symWT, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(wtGitDir, filepath.Join(symWT, ".git")); err != nil {
		t.Fatal(err)
	}
	gd, cd, ok := Dirs(symWT)
	if !ok || RealPath(cd) != wantCommon {
		t.Fatalf("Dirs(symlinked .git) = (%q, %q, %v), want common=%q", gd, cd, ok, wantCommon)
	}
	if has, _, cd2, err := InspectGitRoot(symWT); !has || err != nil || RealPath(cd2) != wantCommon {
		t.Fatalf("InspectGitRoot(symlinked .git) = (%v, %q, %v)", has, cd2, err)
	}
	if rgd, has, err := RootGitDir(ctx, symWT); err != nil || !has || RealPath(rgd) != RealPath(wtGitDir) {
		t.Fatalf("RootGitDir(symlinked .git) = (%q, %v, %v)", rgd, has, err)
	}

	// (b) .git file pointing to a symlinked gitdir whose commondir is "../..".
	linkDir := filepath.Join(t.TempDir(), "gitdir-link")
	if err := os.Symlink(wtGitDir, linkDir); err != nil {
		t.Fatal(err)
	}
	fileWT := filepath.Join(t.TempDir(), "file-sym-wt")
	if err := os.MkdirAll(fileWT, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fileWT, ".git"), []byte("gitdir: "+linkDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gd, cd, ok = Dirs(fileWT)
	if !ok || RealPath(cd) != wantCommon {
		t.Fatalf("Dirs(gitfile->symlinked gitdir) = (%q, %q, %v), want common=%q", gd, cd, ok, wantCommon)
	}
	if rgd, has, err := RootGitDir(ctx, fileWT); err != nil || !has || RealPath(rgd) != RealPath(wtGitDir) {
		t.Fatalf("RootGitDir(gitfile->symlinked gitdir) = (%q, %v, %v)", rgd, has, err)
	}

	// (c) Direct Dirs(symlinkedRoot) where .git file has a relative gitdir target.
	relTarget, err := filepath.Rel(wt, wtGitDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+relTarget+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wtAlias := filepath.Join(t.TempDir(), "wt-alias")
	if err := os.Symlink(wt, wtAlias); err != nil {
		t.Fatal(err)
	}
	gd, cd, ok = Dirs(wtAlias)
	if !ok || RealPath(gd) != RealPath(wtGitDir) || RealPath(cd) != wantCommon {
		t.Fatalf("Dirs(symlinkedRoot with relative gitdir) = (%q, %q, %v), want (%q, %q, true)", gd, cd, ok, wtGitDir, wantCommon)
	}
}

func TestTrailingSpaceGitPaths(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()

	// 1. Repository whose worktree directory name ends with a space.
	endSpace := filepath.Join(base, "end ")
	if err := os.MkdirAll(endSpace, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, endSpace, "init", "-q")
	gd, hasDotGit, err := RootGitDir(ctx, endSpace)
	wantGD := filepath.Join(RealPath(endSpace), ".git")
	if err != nil || !hasDotGit || gd != wantGD {
		t.Fatalf("RootGitDir(trailing-space worktree) = (%q, %v, %v), want (%q, true, nil)", gd, hasDotGit, err, wantGD)
	}

	// 2. Repository using --separate-git-dir whose gitdir ends with a space.
	sepWork := filepath.Join(base, "sep-work")
	sepGit := filepath.Join(base, "sep gitdir ")
	if err := os.MkdirAll(sepWork, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, sepWork, "init", "-q", "--separate-git-dir", sepGit)
	dirGD, dirCD, ok := Dirs(sepWork)
	if !ok || RealPath(dirGD) != RealPath(sepGit) || RealPath(dirCD) != RealPath(sepGit) {
		t.Fatalf("Dirs(trailing-space gitfile) = (%q, %q, %v), want %q", dirGD, dirCD, ok, sepGit)
	}
	gd, hasDotGit, err = RootGitDir(ctx, sepWork)
	if err != nil || !hasDotGit || RealPath(gd) != RealPath(sepGit) {
		t.Fatalf("RootGitDir(trailing-space gitfile) = (%q, %v, %v), want %q", gd, hasDotGit, err, sepGit)
	}

	// 3. Repository whose symlinked .git target directory ends with a space.
	symWork := filepath.Join(base, "sym-work")
	symGit := filepath.Join(base, "gd ")
	if err := os.MkdirAll(symWork, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, symWork, "init", "-q")
	if err := os.Rename(filepath.Join(symWork, ".git"), symGit); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(symGit, filepath.Join(symWork, ".git")); err != nil {
		t.Fatal(err)
	}
	gd, hasDotGit, err = RootGitDir(ctx, symWork)
	if err != nil || !hasDotGit || RealPath(gd) != RealPath(symGit) {
		t.Fatalf("RootGitDir(symlinked trailing-space gitdir) = (%q, %v, %v), want %q", gd, hasDotGit, err, symGit)
	}

	// 4. commondir pointing to a directory whose name ends with a space.
	commonSpace := filepath.Join(base, "common space ")
	if err := os.MkdirAll(filepath.Join(commonSpace, "objects"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(commonSpace, "refs"), 0o755); err != nil {
		t.Fatal(err)
	}
	cdRoot := filepath.Join(base, "commondir-space")
	if err := os.MkdirAll(filepath.Join(cdRoot, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cdRoot, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cdRoot, ".git", "commondir"), []byte(commonSpace+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, gotCommon, ok := Dirs(cdRoot)
	if !ok || gotCommon != commonSpace {
		t.Fatalf("Dirs(trailing-space commondir) common = (%q, %v), want (%q, true)", gotCommon, ok, commonSpace)
	}
	if has, _, _, err := InspectGitRoot(cdRoot); !has || err != nil {
		t.Fatalf("InspectGitRoot(trailing-space commondir) = (%v, %v), want (true, nil)", has, err)
	}
}

func TestRootIgnoredAndIgnoredDirsDoNotClimbOnInvalidDotGit(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	if err := os.WriteFile(filepath.Join(parent, ".gitignore"), []byte("fresh/\nbuild/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "seed.txt"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, parent, "init", "-q")
	runTestGit(t, parent, "add", ".gitignore", "seed.txt")
	runTestGit(t, parent, "commit", "-qm", "init")

	child := filepath.Join(parent, "child")
	if err := os.MkdirAll(filepath.Join(child, "fresh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(child, "own_ignored"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(child, ".gitignore"), []byte("own_ignored/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(child, "fresh", "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(child, "own_ignored", "b.txt"), []byte("b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, child, "init", "-q")

	// Valid child repo uses only child's own ignore rules.
	got := RootIgnored(ctx, child, []string{"fresh/", "own_ignored/"})
	if got["fresh/"] || !got["own_ignored/"] {
		t.Fatalf("RootIgnored(valid child) = %v, want own_ignored/ only", got)
	}
	dirs := IgnoredDirs(ctx, child)
	if len(dirs) != 1 || dirs[0] != filepath.Join(child, "own_ignored") {
		t.Fatalf("IgnoredDirs(valid child) = %v, want [%s]", dirs, filepath.Join(child, "own_ignored"))
	}

	// Corrupt HEAD at runtime -> must NOT climb to parent repo's .gitignore.
	if err := os.WriteFile(filepath.Join(child, ".git", "HEAD"), []byte("ref: foo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := RootIgnored(ctx, child, []string{"fresh/", "own_ignored/"}); len(got) != 0 {
		t.Fatalf("RootIgnored(corrupt HEAD) climbed to parent: %v", got)
	}
	if dirs := IgnoredDirs(ctx, child); len(dirs) != 0 {
		t.Fatalf("IgnoredDirs(corrupt HEAD) climbed to parent: %v", dirs)
	}

	// Remove .git completely at runtime -> must NOT climb to parent repo's .gitignore.
	if err := os.RemoveAll(filepath.Join(child, ".git")); err != nil {
		t.Fatal(err)
	}
	if got := RootIgnored(ctx, child, []string{"fresh/", "own_ignored/"}); len(got) != 0 {
		t.Fatalf("RootIgnored(removed .git) climbed to parent: %v", got)
	}
	if dirs := IgnoredDirs(ctx, child); len(dirs) != 0 {
		t.Fatalf("IgnoredDirs(removed .git) climbed to parent: %v", dirs)
	}
}
