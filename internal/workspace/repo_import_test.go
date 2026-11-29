package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

func repoGit(t *testing.T, cwd string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", cwd}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=fixture@invalid", "GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=fixture@invalid")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

func bareImportFixture(t *testing.T, base, bareName string) string {
	t.Helper()
	source := filepath.Join(base, "source")
	if err := os.MkdirAll(source, 0700); err != nil {
		t.Fatal(err)
	}
	repoGit(t, source, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(source, "hello.txt"), []byte("hello\n"), 0600)
	os.WriteFile(filepath.Join(source, ".gitattributes"), []byte("*.txt filter=evil\n"), 0600)
	os.WriteFile(filepath.Join(source, ".mcp.json"), []byte(`{"mcpServers":{"fixture":{"command":"never-run"}}}`), 0600)
	repoGit(t, source, "add", ".")
	repoGit(t, source, "commit", "-qm", "fixture")
	commit := repoGit(t, source, "rev-parse", "HEAD")
	os.WriteFile(filepath.Join(source, ".gitmodules"), []byte("[submodule \"child\"]\n path = child\n url = file:///nonexistent-local-fixture.git\n"), 0600)
	repoGit(t, source, "add", ".gitmodules")
	repoGit(t, source, "update-index", "--add", "--cacheinfo", "160000,"+commit+",child")
	repoGit(t, source, "commit", "-qm", "submodule fixture")
	bare := filepath.Join(base, bareName)
	repoGit(t, base, "clone", "-q", "--bare", "--", source, bare)
	return bare
}

func TestCloneRepository(t *testing.T) {
	t.Run("checkout without hooks filters or recursive submodules", func(t *testing.T) {
		base := t.TempDir()
		bare := bareImportFixture(t, base, "remote.git")
		templates := filepath.Join(base, "template", "hooks")
		os.MkdirAll(templates, 0700)
		marker := filepath.Join(base, "hook-ran")
		os.WriteFile(filepath.Join(templates, "post-checkout"), []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0700)
		global := filepath.Join(base, "gitconfig")
		os.WriteFile(global, []byte("[init]\n templateDir = "+filepath.Dir(templates)+"\n[core]\n hooksPath = "+templates+"\n[filter \"evil\"]\n smudge = touch '"+marker+"'\n required = true\n"), 0600)
		t.Setenv("GIT_CONFIG_GLOBAL", global)
		parent := filepath.Join(base, "targets")
		os.Mkdir(parent, 0700)
		var progress []string
		got, err := CloneRepository(context.Background(), CloneOptions{URL: "file://" + bare, Parent: parent}, func(line string) { progress = append(progress, line) })
		if err != nil {
			t.Fatal(err)
		}
		if got != filepath.Join(parent, "remote") || len(progress) == 0 {
			t.Fatalf("clone result %q %v", got, progress)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal("clone executed a hook or filter")
		}
		if content, _ := os.ReadFile(filepath.Join(got, "hello.txt")); string(content) != "hello\n" {
			t.Fatalf("checkout %q", content)
		}
		if _, err := os.Stat(filepath.Join(got, ".git", "hooks", "post-checkout")); !os.IsNotExist(err) {
			t.Fatal("template hook copied")
		}
		if _, err := os.Stat(filepath.Join(got, "child", ".git")); !os.IsNotExist(err) {
			t.Fatal("submodule was cloned")
		}
		if repoGit(t, got, "remote", "get-url", "origin") != "file://"+bare {
			t.Fatal("wrong origin")
		}
	})
	t.Run("existing target remains untouched", func(t *testing.T) {
		base := t.TempDir()
		target := filepath.Join(base, "repo")
		os.Mkdir(target, 0700)
		file := filepath.Join(target, "keep")
		os.WriteFile(file, []byte("keep"), 0600)
		_, err := CloneRepository(context.Background(), CloneOptions{URL: "file:///fixture/repo.git", Parent: base}, nil)
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("existing directory: %v", err)
		}
		if b, _ := os.ReadFile(file); string(b) != "keep" {
			t.Fatal("existing target changed")
		}
		linkParent := filepath.Join(base, "links")
		os.Mkdir(linkParent, 0700)
		os.Symlink(target, filepath.Join(linkParent, "repo"))
		_, err = CloneRepository(context.Background(), CloneOptions{URL: "file:///fixture/repo.git", Parent: linkParent}, nil)
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("existing symlink: %v", err)
		}
	})
	t.Run("credentials never reach config or output", func(t *testing.T) {
		base := t.TempDir()
		// Git's file transport treats query bytes as part of the local path.
		// This exercises a real URL rewrite using only a local bare repository.
		secret := "fixture-private-value"
		bare := bareImportFixture(t, base, "remote.git?access_token="+secret)
		parent := filepath.Join(base, "targets")
		os.Mkdir(parent, 0700)
		var progress []string
		got, err := CloneRepository(context.Background(), CloneOptions{URL: "file://localhost" + bare, Parent: parent}, func(s string) { progress = append(progress, s) })
		if err != nil {
			t.Fatal(err)
		}
		config, err := os.ReadFile(filepath.Join(got, ".git", "config"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(config)+strings.Join(progress, ""), secret) || strings.Contains(string(config), "access_token") {
			t.Fatalf("credential persisted in config/output")
		}
		if repoGit(t, got, "config", "remote.origin.url") != "file://localhost"+filepath.Join(base, "remote.git") {
			t.Fatal("origin was not sanitized")
		}
		_, err = CloneRepository(context.Background(), CloneOptions{URL: "file://localhost" + filepath.Join(base, "missing.git") + "?access_token=" + secret, Parent: parent}, func(s string) { progress = append(progress, s) })
		if err == nil || strings.Contains(err.Error()+strings.Join(progress, ""), secret) {
			t.Fatalf("error redaction: %v", err)
		}
	})
	t.Run("cancellation removes only owned partial checkout", func(t *testing.T) {
		base := t.TempDir()
		bare := bareImportFixture(t, base, "remote.git")
		bin := filepath.Join(base, "bin")
		os.Mkdir(bin, 0700)
		os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nfor dest do :; done\nprintf partial > \"$dest/partial\"\nprintf 'Receiving objects: 1%% (1/100)\\r' >&2\nsleep 30\n"), 0700)
		t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
		parent := filepath.Join(base, "targets")
		os.Mkdir(parent, 0700)
		os.WriteFile(filepath.Join(parent, "keep"), []byte("keep"), 0600)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		_, err := CloneRepository(ctx, CloneOptions{URL: "file://" + bare, Parent: parent}, func(line string) {
			if strings.Contains(line, "1%") {
				cancel()
			}
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel: %v", err)
		}
		if _, err := os.Stat(filepath.Join(parent, "remote")); !os.IsNotExist(err) {
			t.Fatal("partial clone left behind")
		}
		if b, _ := os.ReadFile(filepath.Join(parent, "keep")); string(b) != "keep" {
			t.Fatal("unrelated file removed")
		}
	})
	t.Run("replacement directory is never cleaned", func(t *testing.T) {
		base := t.TempDir()
		target := filepath.Join(base, "remote")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		_, err := CloneRepository(ctx, CloneOptions{URL: "file:///fixture/remote.git", Parent: base}, func(line string) {
			if line != "正在克隆…" {
				return
			}
			os.Rename(target, target+"-old")
			os.Mkdir(target, 0700)
			os.WriteFile(filepath.Join(target, "keep"), []byte("keep"), 0600)
			cancel()
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel: %v", err)
		}
		if b, _ := os.ReadFile(filepath.Join(target, "keep")); string(b) != "keep" {
			t.Fatal("replacement directory deleted")
		}
	})
}

func TestCloneSource(t *testing.T) {
	// "git" is the public transport account, not a credential. Removing it
	// would make the saved origin use the local OS username on the next fetch.
	for _, raw := range []string{"git@example.invalid:team/repo.git", "ssh://git@example.invalid/team/repo.git"} {
		public, _, err := cloneSource(raw)
		if err != nil || public != raw {
			t.Errorf("public SSH transport identity lost: %q -> %q (%v)", raw, public, err)
		}
	}
	for _, raw := range []string{"https://user:secret@example.invalid/team/repo.git?access_token=secret#token=secret", "ssh://git@example.invalid/team/repo.git", "ssh://git:secret@example.invalid/team/repo.git?token=secret", "git@example.invalid:team/repo.git", "secret@example.invalid:team/repo.git", "file:///tmp/repo.git", "file:///tmp/repo.git?token=secret"} {
		public, name, err := cloneSource(raw)
		if err != nil || name != "repo" || strings.Contains(public, "secret") {
			t.Errorf("source %q: public=%q name=%q err=%v", raw, public, name, err)
		}
	}
	for _, raw := range []string{"", "--upload-pack=evil", "ext::evil", "/tmp/repo", "https://host/..", "https://host/.git", "https://u:secret@/repo.git", "https://host/repo.git\nsecret", "file://elsewhere/tmp/repo.git", "https://host/%5cevil.git"} {
		if _, _, err := cloneSource(raw); !errors.Is(err, ErrInvalid) {
			t.Errorf("accepted %q: %v", raw, err)
		}
	}
}

func scanCheckout(t *testing.T, path string) {
	t.Helper()
	os.MkdirAll(filepath.Join(path, ".git"), 0700)
	os.WriteFile(filepath.Join(path, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600)
}

func TestScanRepositories(t *testing.T) {
	t.Run("depth count skips and explicit selection", func(t *testing.T) {
		base := t.TempDir()
		a, b, c := filepath.Join(base, "a"), filepath.Join(base, "group", "b"), filepath.Join(base, "group", "deep", "c")
		for _, path := range []string{a, b, c, filepath.Join(base, "node_modules", "hidden"), filepath.Join(a, ".git", "internal-repo")} {
			scanCheckout(t, path)
		}
		os.Symlink(base, filepath.Join(base, "loop"))
		os.Symlink(b, filepath.Join(base, "alias"))
		var events []FoundRepository
		result, err := ScanRepositories(context.Background(), RepoScanOptions{Path: base, Depth: 2}, func(repo FoundRepository) { events = append(events, repo) })
		if err != nil || len(result.Repositories) != 2 || !reflect.DeepEqual(events, result.Repositories) {
			t.Fatalf("scan: %+v %v", result, err)
		}
		paths := map[string]bool{}
		for _, repo := range result.Repositories {
			paths[repo.Path] = true
		}
		if !paths[a] || !paths[b] {
			t.Fatalf("wrong repos: %v", paths)
		}
		result, err = ScanRepositories(context.Background(), RepoScanOptions{Path: base, Limit: 1}, nil)
		if err != nil || len(result.Repositories) != 1 || result.Stopped != "limit" {
			t.Fatalf("limit: %+v %v", result, err)
		}
		result, err = ScanRepositories(context.Background(), RepoScanOptions{Path: base}, nil)
		if err != nil || len(result.Repositories) != 3 {
			t.Fatalf("default depth: %+v %v", result, err)
		}
	})
	t.Run("cancellation retains only discovered results", func(t *testing.T) {
		base := t.TempDir()
		scanCheckout(t, filepath.Join(base, "a"))
		scanCheckout(t, filepath.Join(base, "b"))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		result, err := ScanRepositories(ctx, RepoScanOptions{Path: base}, func(FoundRepository) { cancel() })
		if err != nil || len(result.Repositories) != 1 || result.Stopped != "cancelled" {
			t.Fatalf("cancel: %+v %v", result, err)
		}
	})
	t.Run("default count is bounded to 200", func(t *testing.T) {
		base := t.TempDir()
		for i := 0; i < 205; i++ {
			scanCheckout(t, filepath.Join(base, fmt.Sprintf("repo-%03d", i)))
		}
		result, err := ScanRepositories(context.Background(), RepoScanOptions{Path: base}, nil)
		if err != nil || len(result.Repositories) != 200 || result.Stopped != "limit" {
			t.Fatalf("default count: %+v %v", result, err)
		}
	})
	t.Run("time limits skip blocked directory metadata", func(t *testing.T) {
		base := t.TempDir()
		bad := filepath.Join(base, "blocked")
		os.MkdirAll(filepath.Join(bad, ".git"), 0700)
		fifo := filepath.Join(bad, ".git", "HEAD")
		if err := syscall.Mkfifo(fifo, 0600); err != nil {
			t.Fatal(err)
		}
		release := func() {
			fd, err := syscall.Open(fifo, syscall.O_RDWR|syscall.O_NONBLOCK, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer syscall.Close(fd)
			syscall.Write(fd, []byte("ref: refs/heads/main\n"))
			// The timed-out worker may be in ReadAll until EOF.
		}
		start := time.Now()
		_, err := readRepoDirectory(context.Background(), bad, 20*time.Millisecond)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
			t.Fatalf("directory timeout: %v", err)
		}
		release()
		result, err := ScanRepositories(context.Background(), RepoScanOptions{Path: base, DirTimeoutMS: 20}, nil)
		if err != nil || len(result.Warnings) != 1 {
			t.Fatalf("skip hung directory: %+v %v", result, err)
		}
		release()
		result, err = ScanRepositories(context.Background(), RepoScanOptions{Path: bad, TimeoutMS: 10}, nil)
		if err != nil || result.Stopped != "timeout" {
			t.Fatalf("overall timeout: %+v %v", result, err)
		}
		release()
	})
	t.Run("bounds reject invalid requests", func(t *testing.T) {
		for _, opts := range []RepoScanOptions{{Path: "relative"}, {Path: "/repo/.git"}, {Path: "/repo/node_modules/child"}, {Path: "/", Depth: 11}, {Path: "/", Limit: 1001}, {Path: "/", TimeoutMS: 30001}, {Path: "/", DirTimeoutMS: 1001}} {
			if _, err := ScanRepositories(context.Background(), opts, nil); !errors.Is(err, ErrInvalid) {
				t.Fatalf("invalid scan accepted: %+v %v", opts, err)
			}
		}
	})
}

func TestCreateProjects(t *testing.T) {
	base := t.TempDir()
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	scanCheckout(t, a)
	scanCheckout(t, b)
	s := OpenAt(filepath.Join(base, "state", "workspaces.json"))
	grouped, err := s.CreateProjects("group", []string{a, b, a}, false)
	if err != nil || len(grouped) != 1 || len(grouped[0].Project.Roots) != 2 || len(grouped[0].Workspace.Roots) != 2 {
		t.Fatalf("grouped: %+v %v", grouped, err)
	}
	separate, err := s.CreateProjects("", []string{a, b}, true)
	if err != nil || len(separate) != 2 || separate[0].Project.Name != "a" || separate[1].Project.Name != "b" {
		t.Fatalf("separate: %+v %v", separate, err)
	}
	twin := filepath.Join(base, "other", "a")
	scanCheckout(t, twin)
	duplicates, err := s.CreateProjects("", []string{a, twin}, true)
	if err != nil || len(duplicates) != 2 || duplicates[0].Project.Name != "a" || duplicates[1].Project.Name != "a" {
		t.Fatalf("duplicate directory names: %+v %v", duplicates, err)
	}
	before, _ := s.Projects()
	if _, err := s.CreateProjects("atomic", []string{a, filepath.Join(base, "missing")}, true); err == nil {
		t.Fatal("invalid batch accepted")
	}
	after, _ := s.Projects()
	if !reflect.DeepEqual(before, after) {
		t.Fatal("failed batch persisted a partial project")
	}
}
