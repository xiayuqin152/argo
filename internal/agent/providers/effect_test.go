package providers

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// FT4-02: what a command does beyond the working tree.
func TestCommandEffects(t *testing.T) {
	t.Parallel()
	for command, want := range map[string]string{
		"git push origin feat/x":                  "external 推送到远端",
		"cd /repo && git push -u origin HEAD":     "external 推送到远端",
		"git -C /repo push --force origin master": "destructive 强制推送",
		"git push -f": "destructive 强制推送",
		"git push --force-with-lease=refs/heads/x:abc": "destructive 强制推送",
		"git push origin +HEAD:master":                 "destructive 强制推送",
		"git push origin :old":                         "destructive 删除远端分支",
		"git push --delete origin old":                 "destructive 删除远端分支",
		"git reset --hard HEAD~1":                      "destructive 丢弃本地改动",
		"git reset --soft HEAD~1":                      "",
		"git clean -fdx":                               "destructive 删除未跟踪文件",
		"git clean -n":                                 "",
		"git checkout -- .":                            "destructive 丢弃文件改动",
		"git checkout HEAD -- go.mod":                  "destructive 丢弃文件改动",
		"git checkout feat/x":                          "",
		"git branch -D old":                            "destructive 强删分支",
		"git branch -d old":                            "",
		"git worktree remove --force ../wt":            "destructive 强删工作树",
		"git worktree remove ../wt":                    "",
		"rm -rf build":                                 "destructive 递归删除",
		"sudo rm -rf /":                                "destructive 递归删除",
		"rm -rf ~/.claude/projects/x":                  "destructive 递归删除",
		"rm -rf /data/*":                               "destructive 递归删除",
		"rm -rf /tmp":                                  "destructive 递归删除",
		"rm -rf /tmp/x /private/tmp/y /tmp/z-*":        "",
		"rm -rf /tmp/../etc":                           "destructive 递归删除",
		"T=$(mktemp -d); go test; rm -rf $T":           "",
		"T=$(mktemp -d -p /data/keep); rm -rf \"$T\"":  "destructive 递归删除",
		"cd /tmp/probe && rm -rf state":                "",
		"rm -rf $UNKNOWN":                              "destructive 递归删除",
		"rm build.log":                                 "",
		"gh pr create --fill":                          "external 创建 MR",
		"glab mr merge 12":                             "external 合并 MR",
		"flock -w 30 /tmp/x.lock git push -f origin x": "destructive 强制推送",
		"curl -X POST https://api.example.com/v1":      "external 向网络发送数据",
		"curl -s -d '{}' https://api.example.com/v1":                          "external 向网络发送数据",
		"wget --post-data=a=1 https://api.example.com":                        "external 向网络发送数据",
		"curl -s https://api.example.com/v1":                                  "",
		"curl -X POST http://127.0.0.1:$P/api/restore":                        "",
		"curl -X POST localhost:8080/x":                                       "",
		"curl -X POST $URL/api":                                               "external 向网络发送数据",
		"bash -lc 'cd /repo && git push -f'":                                  "destructive 强制推送",
		"git push origin x; git reset --hard":                                 "destructive 丢弃本地改动",
		"cat > notes.md <<'EOF'\ngit push --force\nEOF\nls":                   "",
		"python3 - <<EOF\nimport os\nos.system('rm -rf /')\nEOF":              "",
		"ls -la": "",
	} {
		e := commandEffects(command)
		if got := strings.TrimSpace(e.Kind + " " + e.What); got != want {
			t.Errorf("commandEffects(%q) = %q, want %q", command, got, want)
		}
	}
}

// FT4-01: secrets never reach a permission text or an effect record.
func TestCommandSummaryMasksSecrets(t *testing.T) {
	t.Parallel()
	sha := strings.Repeat("ab12", 10)
	for command, want := range map[string]string{
		"extcli --token abc123 tcc list":                                 "extcli --token *** tcc list",
		"GITHUB_TOKEN=ghp_x curl https://x.dev":                            "GITHUB_TOKEN=*** curl https://x.dev",
		`curl -H "Authorization: Bearer s3cr3t" https://x.dev`:             `curl -H "Authorization: Bearer ***" https://x.dev`,
		"git clone https://bob:pa55@code.example.com/r.git":                "git clone https://***@code.example.com/r.git",
		"echo sk-ant-api03-abcdefghijklmnopqrstu":                          "echo ***",
		"echo eyJhbGciOiJIUzI1.eyJzdWIiOjEyMzQ1.c2ln":                      "echo ***",
		"echo " + strings.Repeat("Zx9", 14):                                "echo ***",
		"git reset --hard " + sha:                                          "git reset --hard " + sha,
		"REF=" + sha + " make":                                             "REF=" + sha + " make",
		"cat /srv/data/home/me/workspaces/acme/repos/loom/worktrees/a1.go": "cat /srv/data/home/me/workspaces/acme/repos/loom/worktrees/a1.go",
	} {
		if got := commandSummary(command); got != want {
			t.Errorf("commandSummary(%q) = %q, want %q", command, got, want)
		}
	}
	// 120 characters at most, cut between characters, never inside one.
	long := commandSummary("echo " + strings.Repeat("中文", 100))
	if n := utf8.RuneCountInString(long); n != 120 || !utf8.ValidString(long) || !strings.HasSuffix(long, "…") {
		t.Fatalf("clip: %d runes, valid %v: %q", n, utf8.ValidString(long), long)
	}
}

// FT4-01: a permission prompt says what the call would do, with the
// command or the path, and marks what cannot be undone. The tool_input
// shapes are the ones Claude Code 2.1.289 sends (perm_detail probe).
func TestClaudePermissionSaysWhatItDoes(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// A linked worktree's .git is a file; an empty .git directory is not a
	// repository.
	wt := filepath.Join(base, "wt")
	if err := os.MkdirAll(filepath.Join(wt, "stray", ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: /r/.git/worktrees/wt\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}
	cwd := filepath.Join(repo, "sub")
	for _, c := range []struct {
		tool       string
		in         object
		cwd        string
		text, risk string
	}{
		{"Bash", object{"command": "git push --force origin feat/x", "description": "Force push branch"}, cwd, "⚠ 危险：强制推送 · 要执行：git push --force origin feat/x", "destructive"},
		{"Bash", object{"command": "git push origin feat/x"}, cwd, "对外：推送到远端 · 要执行：git push origin feat/x", "external"},
		{"Bash", object{"command": "go test ./..."}, cwd, "要执行：go test ./...", ""},
		{"Bash", object{"command": "curl -H 'Authorization: Bearer s3cr3t' https://x.dev"}, cwd, "要执行：curl -H 'Authorization: Bearer ***' https://x.dev", ""},
		// The project is the directory with .git, not just cwd.
		{"Write", object{"file_path": filepath.Join(repo, "a", "new.go"), "content": "x"}, cwd, "要写入：a/new.go", ""},
		{"Edit", object{"file_path": filepath.Join(repo, "sub", "b.go")}, cwd, "要写入：sub/b.go", ""},
		// cwd through a symbolic link, path resolved (macOS /tmp).
		{"Write", object{"file_path": filepath.Join(repo, "c.go")}, filepath.Join(link, "sub"), "要写入：c.go", ""},
		{"Write", object{"file_path": "/home/someone/outside/notes.txt", "content": "hello\n"}, cwd, "⚠ 危险：写项目外的文件 · 要写入：/home/someone/outside/notes.txt", "destructive"},
		{"Write", object{"file_path": filepath.Join(repo, "sub", "..", "x[1]*?.go")}, cwd, "要写入：x[1]*?.go", ""},
		{"Write", object{"file_path": "/home/someone/../other/x[1]*.go"}, cwd, "⚠ 危险：写项目外的文件 · 要写入：/home/other/x[1]*.go", "destructive"},
		{"Write", object{"file_path": "/tmp/scratch/out.txt"}, cwd, "要写入：/tmp/scratch/out.txt", ""},
		{"Edit", object{"file_path": filepath.Join(wt, "d.go")}, filepath.Join(wt, "stray"), "要写入：d.go", ""},
		{"Read", object{"file_path": "/etc/hosts"}, cwd, "要读取：/etc/hosts", ""},
		{"WebFetch", object{"url": "https://docs.example.com/a/b?token=abc"}, cwd, "要访问：docs.example.com/a/b", ""},
		{"mcp__argo-browser__click", object{}, cwd, "argo-browser · click", ""},
	} {
		text, risk := claudePermission(c.tool, c.in, c.cwd)
		if text != c.text || risk != c.risk {
			t.Errorf("%s %v: %q %q, want %q %q", c.tool, c.in, text, risk, c.text, c.risk)
		}
	}
}

// FT4-03: every entry point that sees a command records its effect once
// per call, with failures; the list is bounded.
func TestEffectsFromEveryCommandSource(t *testing.T) {
	t.Run("claude transcript", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "root.jsonl")
		writeLines(t, path,
			claudeTool("p", "Bash", object{"command": "git push --force origin x"}, 1), claudeResult("p", true, nil, 2),
			claudeTool("l", "Bash", object{"command": "ls"}, 3), claudeResult("l", false, nil, 4),
			claudeTool("m", "Bash", object{"command": "gh pr create --fill"}, 5))
		s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
		root := s.Agents[0]
		for range 2 { // a replay of the same records adds nothing
			if err := parseClaude(path, &root, &s, map[string]string{}); err != nil {
				t.Fatal(err)
			}
		}
		got := fmt.Sprint(effectsOf(root))
		if got != "[destructive 强制推送 git push --force origin x failed external 创建 MR gh pr create --fill]" {
			t.Fatal(got)
		}
	})
	t.Run("codex rollout", func(t *testing.T) {
		if isolate(t) {
			return
		}
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("GEMCC_TASKS_DIR", t.TempDir())
		path := filepath.Join(t.TempDir(), "rollout-root.jsonl")
		writeLines(t, path, codexMeta("root", "", ""),
			call("e1", "exec_command", object{"cmd": "git reset --hard"}, 1),
			execCall(`tools.exec_command({cmd:"ls"}); tools.exec_command({cmd:"git push origin x"})`, 2))
		m := model.Manifest{ID: "fx-codex", Profile: model.Profile{Engine: "codex"}, Transcript: path}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		got := fmt.Sprint(effectsOf(Load(m).Agents[0]))
		if got != "[destructive 丢弃本地改动 git reset --hard external 推送到远端 git push origin x]" {
			t.Fatal(got)
		}
	})
	t.Run("codex exec events", func(t *testing.T) {
		a := model.Agent{}
		item := object{"id": "i1", "type": "command_execution", "command": "/bin/bash -lc 'git push origin x'"}
		applyCodexExecEvent(&a, object{"type": "item.started", "item": item})
		done := object{"id": "i1", "type": "command_execution", "command": item["command"], "exit_code": 1.0}
		applyCodexExecEvent(&a, object{"type": "item.completed", "item": done})
		if got := fmt.Sprint(effectsOf(a)); got != "[external 推送到远端 /bin/bash -lc 'git push origin x' failed]" {
			t.Fatal(got)
		}
	})
	t.Run("bounded", func(t *testing.T) {
		a := model.Agent{}
		for i := range 60 {
			noteCommandEffect(&a, fmt.Sprint(i), "git push", time.Unix(int64(i), 0))
		}
		if len(a.Effects) != 50 || a.Effects[0].ID != "10" || a.Effects[49].ID != "59" {
			t.Fatalf("kept %d, first %s", len(a.Effects), a.Effects[0].ID)
		}
	})
}

func effectsOf(a model.Agent) []string {
	var out []string
	for _, e := range a.Effects {
		s := e.Kind + " " + e.What + " " + e.Text
		if e.Failed {
			s += " failed"
		}
		out = append(out, s)
	}
	return out
}

func TestEffectsUnderTempDynamicAndHeredoc(t *testing.T) {
	customTmp := t.TempDir()
	t.Setenv("TMPDIR", customTmp)
	if !underTemp(filepath.Join(customTmp, "sub")) {
		t.Fatalf("underTemp did not pick up dynamic TMPDIR %q", customTmp)
	}
	// Multi-line script with <<-EOF tab-indented closing delimiter and early destructive stop.
	script := "cat <<-EOF\n\tgit push --force\n\tEOF\ngit push --force origin main\ncat <<EOF\nignored\nEOF"
	if e := commandEffects(script); e.Kind != effectDestructive || e.What != "强制推送" {
		t.Fatalf("commandEffects(heredoc) = %+v, want destructive 强制推送", e)
	}
	// redactCommand short strings without ':', '://', '@' stay unchanged.
	if got := redactCommand("go test ./internal/agent/providers"); got != "go test ./internal/agent/providers" {
		t.Fatalf("redactCommand changed benign command: %q", got)
	}
}

func TestEffectIsGitDirAndProjectRelative(t *testing.T) {
	t.Parallel()
	base := t.TempDir()

	// Non-existent .git.
	if isGitDir(filepath.Join(base, "missing", ".git")) {
		t.Fatal("non-existent .git reported true")
	}
	// Empty .git directory.
	emptyGit := filepath.Join(base, "empty", ".git")
	if err := os.MkdirAll(emptyGit, 0700); err != nil {
		t.Fatal(err)
	}
	if isGitDir(emptyGit) {
		t.Fatal("empty .git dir reported true")
	}
	// Repo .git directory with HEAD.
	repo := filepath.Join(base, "repo")
	repoGit := filepath.Join(repo, ".git")
	if err := os.MkdirAll(repoGit, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoGit, "HEAD"), []byte("ref: refs/heads/main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if !isGitDir(repoGit) {
		t.Fatal("repo .git dir with HEAD reported false")
	}
	// Linked worktree .git regular file.
	wt := filepath.Join(base, "wt")
	if err := os.MkdirAll(wt, 0700); err != nil {
		t.Fatal(err)
	}
	wtGit := filepath.Join(wt, ".git")
	if err := os.WriteFile(wtGit, []byte("gitdir: /some/repo/.git/worktrees/wt\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if !isGitDir(wtGit) {
		t.Fatal("linked worktree .git file reported false")
	}
	// Short <7-byte .git file.
	shortGit := filepath.Join(base, "short-git")
	if err := os.WriteFile(shortGit, []byte("gitdir"), 0600); err != nil {
		t.Fatal(err)
	}
	if isGitDir(shortGit) {
		t.Fatal("short <7-byte .git file reported true")
	}
	// Symlink to .git directory and symlink to .git regular file.
	symDir := filepath.Join(base, "sym-dir-git")
	if err := os.Symlink(repoGit, symDir); err != nil {
		t.Fatal(err)
	}
	if !isGitDir(symDir) {
		t.Fatal("symlink to .git dir reported false")
	}
	symFile := filepath.Join(base, "sym-file-git")
	if err := os.Symlink(wtGit, symFile); err != nil {
		t.Fatal(err)
	}
	if !isGitDir(symFile) {
		t.Fatal("symlink to .git file reported false")
	}

	// projectRelative: lexical path inside root vs via symlink.
	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(sub, 0700); err != nil {
		t.Fatal(err)
	}
	if rel, ok := projectRelative(filepath.Join(repo, "pkg", "a.go"), sub); !ok || rel != filepath.Join("pkg", "a.go") {
		t.Fatalf("lexical inside root = %q, %v", rel, ok)
	}
	repoLink := filepath.Join(base, "repo-link")
	if err := os.Symlink(repo, repoLink); err != nil {
		t.Fatal(err)
	}
	if rel, ok := projectRelative(filepath.Join(repo, "pkg", "a.go"), filepath.Join(repoLink, "sub")); !ok || rel != filepath.Join("pkg", "a.go") {
		t.Fatalf("via symlink = %q, %v", rel, ok)
	}
	outside := filepath.Join(base, "outside.go")
	if rel, ok := projectRelative(outside, sub); ok || rel != outside {
		t.Fatalf("outside root = %q, %v", rel, ok)
	}
}
