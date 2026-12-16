package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/testisolate"
)

// privateHome points HOME and every XDG directory of this test at a fresh
// directory and puts fake crontab/systemctl first on PATH.
func privateHome(t *testing.T) (home, data string) {
	t.Helper()
	testisolate.RequirePrivate(t)
	base := t.TempDir()
	home = filepath.Join(base, "home")
	for k, v := range map[string]string{
		"HOME": home, "XDG_DATA_HOME": filepath.Join(home, ".local", "share"),
		"XDG_STATE_HOME": filepath.Join(home, ".local", "state"), "XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_CACHE_HOME": filepath.Join(home, ".cache"), "XDG_RUNTIME_DIR": filepath.Join(base, "run"),
	} {
		t.Setenv(k, v)
	}
	for _, kv := range fakeAutostartTools(t, base, "") {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	return home, filepath.Join(home, ".local", "share", "loom")
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "init.defaultBranch=main"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// checkouts builds what a default `loomd task --worktree` leaves in the data
// directory: a dirty and a clean linked worktree of a repository outside it,
// and a standalone repository (odd name) with a commit on no remote.
func checkouts(t *testing.T, home, data string) (repo, dirty, clean, alone string) {
	t.Helper()
	repo = filepath.Join(home, "src", "repo")
	os.MkdirAll(repo, 0700)
	git(t, repo, "init", "-q")
	writeFile(t, filepath.Join(repo, "a.go"), "package a\n", 0600)
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "a")
	trees := filepath.Join(data, "worktrees", "repo-1234abcd")
	dirty, clean = filepath.Join(trees, "feat", "x"), filepath.Join(trees, "feat", "clean")
	git(t, repo, "worktree", "add", "-q", "-b", "feat/x", dirty)
	git(t, repo, "worktree", "add", "-q", "-b", "feat/clean", clean)
	writeFile(t, filepath.Join(dirty, "a.go"), "package a // edited by an Agent\n", 0600)
	writeFile(t, filepath.Join(dirty, "new.go"), "package a\n", 0600)
	alone = filepath.Join(data, "worktrees", "odd [1]*?")
	os.MkdirAll(alone, 0700)
	git(t, alone, "init", "-q")
	writeFile(t, filepath.Join(alone, "b"), "b", 0600)
	git(t, alone, "add", ".")
	git(t, alone, "commit", "-qm", "b")
	writeFile(t, filepath.Join(data, "bin", "0.1.0-abcdef12", "argo"), "#!/bin/sh\n", 0600)
	return repo, dirty, clean, alone
}

// BG97-01: by default the checkouts in Argo's data directory survive with
// their changes, are listed with what would be lost, and the rest of the
// data goes.
func TestUninstallKeepsCheckoutsInTheDataDirectory(t *testing.T) {
	home, data := privateHome(t)
	repo, dirty, clean, alone := checkouts(t, home, data)
	// The owned directory itself can be a checkout, for instance a
	// version-controlled configuration directory.
	config := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom")
	writeFile(t, filepath.Join(config, "settings"), "mine", 0600)
	git(t, config, "init", "-q")
	cache := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "loom")
	writeFile(t, filepath.Join(cache, "index"), "cached", 0600)

	var out bytes.Buffer
	if err := uninstallCommand([]string{"--dry-run"}, strings.NewReader(""), &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"~/.local/share/loom", "保留其中 3 个 git 工作树/仓库",
		"工作树和仓库（默认保留，加 --delete-worktrees 才删除）",
		"~/.local/share/loom/worktrees/repo-1234abcd/feat/x  分支 feat/x，有 2 处未提交的改动",
		"~/.local/share/loom/worktrees/repo-1234abcd/feat/clean  分支 feat/clean，没有未提交的改动",
		"~/.local/share/loom/worktrees/odd [1]*?  分支 main，没有未提交的改动，1 个提交不在任何远程上",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("listing lacks %q:\n%s", want, out.String())
		}
	}
	if !strings.Contains(out.String(), "Argo 目录以外的代码仓库和工作树") {
		t.Fatalf("the keep line must not claim every worktree is outside:\n%s", out.String())
	}

	out.Reset()
	if err := uninstallCommand(nil, strings.NewReader("yes\n"), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if b, err := os.ReadFile(filepath.Join(dirty, "a.go")); err != nil || string(b) != "package a // edited by an Agent\n" {
		t.Fatalf("uncommitted change lost: %q %v", b, err)
	}
	for _, p := range []string{filepath.Join(dirty, "new.go"), filepath.Join(clean, "a.go"), filepath.Join(alone, "b"),
		filepath.Join(config, ".git"), filepath.Join(config, "settings")} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s lost: %v", p, err)
		}
	}
	if list := git(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, "prunable") || !strings.Contains(list, dirty) {
		t.Fatalf("main repository lost its worktrees:\n%s", list)
	}
	for _, path := range []string{filepath.Join(data, "bin"), cache} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("Argo's own data stayed at %s: %v", path, err)
		}
	}
	if !strings.Contains(out.String(), "保留了 4 个工作树/仓库") {
		t.Fatalf("output:\n%s", out.String())
	}
}

// --delete-worktrees deletes them only after a second, explicit answer, and
// removes the linked worktrees from their repository's list.
func TestUninstallDeletesCheckoutsOnlyAfterTheSecondConfirmation(t *testing.T) {
	home, data := privateHome(t)
	repo, dirty, _, _ := checkouts(t, home, data)

	var out bytes.Buffer
	if err := uninstallCommand([]string{"--delete-worktrees"}, strings.NewReader("yes\nyes\n"), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "输入 delete-worktrees 确认") || !strings.Contains(out.String(), "已取消，没有做任何改动") {
		t.Fatalf("a plain yes deleted worktrees:\n%s", out.String())
	}
	if _, err := os.Stat(filepath.Join(data, "bin")); err != nil {
		t.Fatalf("cancel changed something: %v", err)
	}

	out.Reset()
	if err := uninstallCommand([]string{"--delete-worktrees"}, strings.NewReader("yes\ndelete-worktrees\n"), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if _, err := os.Lstat(data); !os.IsNotExist(err) {
		t.Fatalf("data directory stayed: %v", err)
	}
	if list := git(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, dirty) {
		t.Fatalf("repository still lists the deleted worktree:\n%s", list)
	}
}

// onRead runs fn the first time the confirmation is read: the state changes
// between the listing and the deletion.
type onRead struct {
	r    io.Reader
	fn   func()
	done bool
}

func (o *onRead) Read(p []byte) (int, error) {
	if !o.done {
		o.done = true
		o.fn()
	}
	return o.r.Read(p)
}

// A worktree that appears after the listing is kept by a default uninstall,
// and makes --delete-worktrees stop without deleting anything.
func TestUninstallRescansCheckoutsAfterTheConfirmation(t *testing.T) {
	for _, c := range []struct {
		name, answer string
		args         []string
		wantErr      string
	}{
		{"default keeps the new one", "yes\n", nil, ""},
		{"delete mode stops", "yes\ndelete-worktrees\n", []string{"--delete-worktrees"}, "工作树在确认后有变化"},
	} {
		t.Run(c.name, func(t *testing.T) {
			home, data := privateHome(t)
			repo, _, _, _ := checkouts(t, home, data)
			late := filepath.Join(data, "worktrees", "repo-1234abcd", "late")
			trace := filepath.Join(t.TempDir(), "git.trace")
			writeFile(t, trace, "", 0600)
			in := &onRead{r: strings.NewReader(c.answer), fn: func() {
				git(t, repo, "worktree", "add", "-q", "-b", "late", late)
				writeFile(t, filepath.Join(late, "wip"), "wip", 0600)
				t.Setenv("GIT_TRACE", trace)
			}}
			var out bytes.Buffer
			err := uninstallCommand(c.args, in, &out)
			if c.wantErr == "" && err != nil || c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Fatalf("err = %v, want %q\n%s", err, c.wantErr, out.String())
			}
			if _, err := os.Stat(filepath.Join(late, "wip")); err != nil {
				t.Fatalf("late worktree lost: %v", err)
			}
			b, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			if len(c.args) == 0 && len(b) > 0 {
				t.Fatalf("default uninstall reran Git after confirmation:\n%s", b)
			}
			if len(c.args) != 0 && !bytes.Contains(b, []byte("git status ")) {
				t.Fatalf("delete mode did not recheck worktree status:\n%s", b)
			}
		})
	}
}

// A failure mid-way (an undeletable directory) is reported, keeps the
// worktrees, and a rerun after fixing it finishes the job.
func TestUninstallRetriesAfterAPartialFailure(t *testing.T) {
	home, data := privateHome(t)
	_, dirty, _, _ := checkouts(t, home, data)
	locked := filepath.Join(data, "vscode", "locked")
	writeFile(t, filepath.Join(locked, "f"), "x", 0600)
	if err := os.Chmod(locked, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0700) })

	var out bytes.Buffer
	err := uninstallCommand(nil, strings.NewReader("yes\n"), &out)
	if err == nil || !strings.Contains(err.Error(), "部分文件没有删除") || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("err = %v\n%s", err, out.String())
	}
	if _, err := os.Stat(filepath.Join(dirty, "new.go")); err != nil {
		t.Fatalf("worktree lost after a partial failure: %v", err)
	}
	os.Chmod(locked, 0700)
	out.Reset()
	if err := uninstallCommand(nil, strings.NewReader("yes\n"), &out); err != nil {
		t.Fatalf("rerun: %v\n%s", err, out.String())
	}
	if _, err := os.Stat(filepath.Join(data, "vscode")); !os.IsNotExist(err) {
		t.Fatalf("rerun left vscode: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dirty, "new.go")); err != nil {
		t.Fatalf("worktree lost on rerun: %v", err)
	}
}

// A data directory that is a symlink: only the link goes; the listing says
// so instead of a size of what is not deleted.
func TestUninstallRemovesOnlyTheLinkOfASymlinkedDataDirectory(t *testing.T) {
	home, data := privateHome(t)
	elsewhere := filepath.Join(home, "big-disk", "loom")
	writeFile(t, filepath.Join(elsewhere, "bin", "argo"), "x", 0600)
	os.MkdirAll(filepath.Dir(data), 0700)
	if err := os.Symlink(elsewhere, data); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := uninstallCommand(nil, strings.NewReader("yes\n"), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "符号链接，指向 ~/big-disk/loom：只删除链接") {
		t.Fatalf("listing:\n%s", out.String())
	}
	if _, err := os.Lstat(data); !os.IsNotExist(err) {
		t.Fatalf("link stayed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(elsewhere, "bin", "argo")); err != nil {
		t.Fatalf("link target touched: %v", err)
	}
}

// BG97-03: from a shell whose ancestor runs out of Argo's directories (the
// built-in VS Code's terminal), and with another such process running, the
// uninstall refuses before stopping anything.
func TestE2EUninstallRefusesBeforeStoppingWhenArgoProgramsWouldStay(t *testing.T) {
	e := newE2E(t)
	e.env = append(e.env, fakeAutostartTools(t, e.base, "")...)
	e.startDaemon()
	serve := e.servePID()
	data := filepath.Join(e.base, "home", ".local", "share", "loom")
	node := filepath.Join(data, "vscode", "bin", "node")
	sh, err := os.ReadFile("/bin/sh")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, node, string(sh), 0700)

	run := func(name string, args ...string) (string, error) {
		cmd := exec.Command(name, args...)
		cmd.Env = e.env
		cmd.Stdin = strings.NewReader("yes\n")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	out, err := run(node, "-c", strconv.Quote(e.bin)+" uninstall")
	if err == nil || !strings.Contains(out, "这个终端运行在 Argo 目录里的 "+node+" 下") {
		t.Fatalf("ran from a VS Code terminal: %v\n%s", err, out)
	}
	if syscall.Kill(serve, 0) != nil {
		t.Fatal("serve stopped before the refusal")
	}

	sleeper := exec.Command(node, "-c", "sleep 30")
	sleeper.Env = e.env
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sleeper.Process.Kill(); sleeper.Wait() })
	time.Sleep(200 * time.Millisecond)
	out, err = run(e.bin, "uninstall")
	if err == nil || !strings.Contains(out, "pid "+strconv.Itoa(sleeper.Process.Pid)) || !strings.Contains(out, "没有停止任何进程") {
		t.Fatalf("another Argo program is running: %v\n%s", err, out)
	}
	if syscall.Kill(serve, 0) != nil {
		t.Fatal("serve stopped although nothing could be deleted")
	}
	sleeper.Process.Kill()
	sleeper.Wait()
	if out, err := run(e.bin, "uninstall"); err != nil || !strings.Contains(out, "已卸载 Argo") {
		t.Fatalf("retry: %v\n%s", err, out)
	}
}

// BG107-02: what --delete-worktrees would lose also covers files .gitignore
// hides (.env, build output) and commits made on a detached HEAD, which no
// branch keeps once the worktree is pruned.
func TestUninstallCountsIgnoredFilesAndDetachedCommits(t *testing.T) {
	home, data := privateHome(t)
	repo := filepath.Join(home, "src", "repo")
	os.MkdirAll(repo, 0700)
	git(t, repo, "init", "-q")
	writeFile(t, filepath.Join(repo, ".gitignore"), ".env\nbuild/\n", 0600)
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "a")
	trees := filepath.Join(data, "worktrees", "repo-1234abcd")
	ignored, detached := filepath.Join(trees, "ignored"), filepath.Join(trees, "detached")
	git(t, repo, "worktree", "add", "-q", "-b", "ignored", ignored)
	writeFile(t, filepath.Join(ignored, ".env"), "TOKEN=x", 0600)
	writeFile(t, filepath.Join(ignored, "build", "out.bin"), "x", 0600)
	git(t, repo, "worktree", "add", "-q", "--detach", detached)
	for _, msg := range []string{"x", "y"} {
		git(t, detached, "commit", "-q", "--allow-empty", "-m", msg)
	}
	// A standalone repository on a detached HEAD: deleting it loses the
	// branch commit and the detached one. An empty one has nothing to lose.
	alone, empty := filepath.Join(data, "worktrees", "alone"), filepath.Join(data, "worktrees", "empty")
	os.MkdirAll(alone, 0700)
	os.MkdirAll(empty, 0700)
	git(t, alone, "init", "-q")
	git(t, alone, "commit", "-q", "--allow-empty", "-m", "on main")
	git(t, alone, "checkout", "-q", "--detach")
	git(t, alone, "commit", "-q", "--allow-empty", "-m", "detached")
	git(t, empty, "init", "-q")

	var out bytes.Buffer
	if err := uninstallCommand([]string{"--delete-worktrees"}, strings.NewReader("yes\nno\n"), &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"worktrees/repo-1234abcd/ignored  分支 ignored，没有未提交的改动，2 个被 .gitignore 忽略的文件或目录",
		"worktrees/repo-1234abcd/detached  分离 HEAD，没有未提交的改动，2 个提交不在任何分支上",
		"worktrees/alone  分离 HEAD，没有未提交的改动，2 个提交不在任何远程上",
		"worktrees/empty  分支 main，没有未提交的改动",
		"还会删除上面列出的 4 个工作树/仓库（3 个有会丢失的改动或提交）",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("listing lacks %q:\n%s", want, out.String())
		}
	}
}

// BG232-01: deleting a standalone repository also loses its stash and the
// commits only a non-branch ref keeps (an abort backup); a ref onto a branch
// commit adds nothing to what the branch count already names. A linked
// worktree's stash lives in the main repository and survives.
func TestReadCheckoutCountsStashAndBackupRefs(t *testing.T) {
	home, _ := privateHome(t)
	for _, c := range []struct {
		name  string
		setup func(dir string) (read string, linked bool)
		want  string
	}{
		{"stash", func(dir string) (string, bool) {
			writeFile(t, filepath.Join(dir, "a"), "wip", 0600)
			git(t, dir, "stash", "push", "-q", "-m", "wip")
			return dir, false
		}, "分支 main，没有未提交的改动，1 条 stash"},
		{"abort backup", func(dir string) (string, bool) {
			git(t, dir, "checkout", "-q", "-b", "tmp")
			git(t, dir, "commit", "-q", "--allow-empty", "-m", "backup")
			git(t, dir, "update-ref", "refs/argo/abort-backup/1", "HEAD")
			git(t, dir, "checkout", "-q", "main")
			git(t, dir, "branch", "-qD", "tmp")
			return dir, false
		}, "分支 main，没有未提交的改动，1 个提交只在 refs/argo/abort-backup/1 上"},
		{"ref onto an unpushed branch commit", func(dir string) (string, bool) {
			git(t, dir, "commit", "-q", "--allow-empty", "-m", "b")
			git(t, dir, "update-ref", "refs/argo/abort-backup/2", "HEAD")
			return dir, false
		}, "分支 main，没有未提交的改动，1 个提交不在任何远程上"},
		{"unborn orphan over an unpushed branch", func(dir string) (string, bool) {
			git(t, dir, "commit", "-q", "--allow-empty", "-m", "b")
			git(t, dir, "checkout", "-q", "--orphan", "new")
			git(t, dir, "rm", "-rqf", ".")
			return dir, false
		}, "分支 new，没有未提交的改动，1 个提交不在任何远程上"},
		{"unreadable stash", func(dir string) (string, bool) {
			writeFile(t, filepath.Join(dir, ".git", "refs", "stash"), strings.Repeat("1", 40)+"\n", 0600)
			return dir, false
		}, "git 读不到它的状态，按有改动处理"},
		{"linked worktree of a repository with a stash", func(dir string) (string, bool) {
			wt := dir + "-wt"
			git(t, dir, "worktree", "add", "-q", "-b", "wt", wt)
			writeFile(t, filepath.Join(dir, "a"), "wip", 0600)
			git(t, dir, "stash", "push", "-q", "-m", "wip")
			return wt, true
		}, "分支 wt，没有未提交的改动"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := filepath.Join(home, strings.ReplaceAll(c.name, " ", "-"))
			os.MkdirAll(dir, 0700)
			git(t, dir, "init", "-q")
			writeFile(t, filepath.Join(dir, "a"), "a", 0600)
			git(t, dir, "add", ".")
			git(t, dir, "commit", "-qm", "a")
			git(t, dir, "remote", "add", "origin", dir)
			git(t, dir, "fetch", "-q", "origin")
			read, linked := c.setup(dir)
			got := readCheckout(read, linked)
			if wantLosing := !linked; got.losing() != wantLosing || got.describe() != c.want {
				t.Fatalf("losing=%v describe=%q, want %v %q", got.losing(), got.describe(), wantLosing, c.want)
			}
		})
	}
}
