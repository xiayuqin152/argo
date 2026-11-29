package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/testisolate"
	"loom/internal/workspace"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=fixture@invalid", "GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=fixture@invalid")
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, b)
	}
	return strings.TrimSpace(string(b))
}

func workloadRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "checkout", "-q", "-b", "main")
	gitIn(t, dir, "commit", "--allow-empty", "-qm", "base")
}

func installFakeClaude(t *testing.T, bin string) {
	t.Helper()
	frame := e2eTaskFrame("result", map[string]any{"report": e2eTaskReport()})
	events := teamLines(t,
		map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": frame}}}},
		map[string]any{"type": "result", "is_error": false, "result": frame})
	body := "#!/bin/sh\ninput=$(cat)\ncase \"$input\" in *慢任务*) exec sleep 60;; esac\ncat <<'EOF'\n" + events + "EOF\n"
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
}

type worktreeStatus struct {
	Worktree *struct {
		Repo       string `json:"repo"`
		Branch     string `json:"branch"`
		Base       string `json:"base"`
		BaseCommit string `json:"base_commit"`
		Path       string `json:"path"`
	} `json:"worktree"`
	Workdir string `json:"workdir"`
	Status  string `json:"status"`
}

func TestE2ETaskWorktree(t *testing.T) {
	e := newE2E(t)
	bin := filepath.Join(e.base, "bin")
	installFakeClaude(t, bin)
	t.Parallel()
	for i, kv := range e.env {
		if strings.HasPrefix(kv, "PATH=") {
			e.env[i] = "PATH=" + testisolate.Path(bin)
		}
	}
	e.env = append(e.env, "LOOM_CLI_PATH="+bin)
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(`{"gateway":{"listen":"127.0.0.1:0"},"tasks":{"maxCPU":1,"maxMem":1},"profiles":[{"name":"CC","command":"claude","engine":"claude"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(e.base, "repo")
	workloadRepo(t, repo)
	firstID := func(out string) string { return strings.TrimSpace(strings.SplitN(out, "\n", 2)[0]) }
	status := func(id string) worktreeStatus {
		t.Helper()
		out, code := e.loomdIn(nil, "task", "status", id, "--json")
		if code != 0 {
			t.Fatalf("status: %d %s", code, out)
		}
		var v worktreeStatus
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	waitDone := func(id string) {
		t.Helper()
		if out, code := e.loomdIn(nil, "task", "wait", id, "--timeout", "30"); code != 0 {
			t.Fatalf("wait %s: %d %s", id, code, out)
		}
	}

	out, code := e.loomdIn(nil, "task", "start", "--cli", "CC", "--autonomy", "full", "-w", repo, "--worktree", "feat/work", "--base", "main", "实现功能")
	if code != 0 {
		t.Fatalf("start worktree: %d %s", code, out)
	}
	first := firstID(out)
	waitDone(first)
	realRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	// The page's rule (FT111-01): <repo>-worktrees/feat-work.
	wantPath := workspace.WorktreeDest(realRepo, "feat/work")
	meta := status(first)
	if meta.Worktree == nil || meta.Worktree.Path != wantPath || meta.Worktree.Branch != "feat/work" || meta.Worktree.Base != "main" || meta.Worktree.BaseCommit == "" || meta.Worktree.Repo != repo {
		t.Fatalf("worktree meta: %+v", meta)
	}
	if meta.Workdir != wantPath {
		t.Fatalf("workdir = %s", meta.Workdir)
	}
	if branch := gitIn(t, wantPath, "rev-parse", "--abbrev-ref", "HEAD"); branch != "feat/work" {
		t.Fatalf("checked-out branch: %s", branch)
	}

	// An existing branch is never overwritten.
	if out, code := e.loomdIn(nil, "task", "start", "--cli", "CC", "-w", repo, "--worktree", "feat/work", "again"); code == 0 || !strings.Contains(out, "已存在") {
		t.Fatalf("existing branch: %d %s", code, out)
	}

	// send and --again reuse the same checkout.
	out, code = e.loomdIn(nil, "task", "send", first, "-t", "继续")
	if code != 0 {
		t.Fatalf("send: %d %s", code, out)
	}
	sent := firstID(out)
	waitDone(sent)
	if s := status(sent); s.Worktree == nil || s.Worktree.Path != wantPath || s.Workdir != wantPath {
		t.Fatalf("send did not reuse worktree: %+v", s)
	}
	out, code = e.loomdIn(nil, "task", "start", "--again", sent)
	if code != 0 {
		t.Fatalf("again: %d %s", code, out)
	}
	again := firstID(out)
	waitDone(again)
	if s := status(again); s.Worktree == nil || s.Worktree.Path != wantPath {
		t.Fatalf("again did not reuse worktree: %+v", s)
	}

	// Removal refusals: a running task, dirty checkout, unmerged branch.
	// `task worktree remove` asks serve for the non-Git keep state (M4); the
	// daemon is also what a real user runs this against.
	e.startDaemon()
	out, _ = e.loomdIn(nil, "task", "start", "--cli", "CC", "-w", repo, "--worktree", "feat/slow", "慢任务")
	slow := firstID(out)
	if out, code := e.loomdIn(nil, "task", "worktree", "remove", slow); code == 0 || !strings.Contains(out, "结束") {
		t.Fatalf("running removal: %d %s", code, out)
	}
	e.loomdIn(nil, "task", "stop", slow)
	e.loomdIn(nil, "task", "wait", slow, "--process-only", "--timeout", "30")

	if err := os.WriteFile(filepath.Join(wantPath, "dirty.txt"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if out, code := e.loomdIn(nil, "task", "worktree", "remove", first); code == 0 || !strings.Contains(out, "未提交改动") {
		t.Fatalf("dirty removal: %d %s", code, out)
	}
	os.Remove(filepath.Join(wantPath, "dirty.txt"))
	gitIn(t, wantPath, "commit", "--allow-empty", "-qm", "work")
	// A partially readable process table (a same-UID helper with a protected
	// cwd) is unknown, not safe: the first attempt names it and asks for the
	// explicit --ignore-occupants. With that confirmation the merge refusal
	// is what remains; on a clean process table the first attempt already
	// reaches it.
	out, code = e.loomdIn(nil, "task", "worktree", "remove", first)
	if code == 0 || !(strings.Contains(out, "尚未合入") || strings.Contains(out, "ignore-occupants")) {
		t.Fatalf("unmerged removal: %d %s", code, out)
	}
	if out, code := e.loomdIn(nil, "task", "worktree", "remove", first, "--ignore-occupants"); code == 0 || !strings.Contains(out, "尚未合入") {
		t.Fatalf("unmerged removal after occupant confirmation: %d %s", code, out)
	}
	gitIn(t, repo, "merge", "--no-ff", "-qm", "merge work", "feat/work")
	if out, code := e.loomdIn(nil, "task", "worktree", "remove", first, "--ignore-occupants"); code != 0 {
		t.Fatalf("merged removal: %d %s", code, out)
	}
	if _, err := os.Stat(wantPath); !os.IsNotExist(err) {
		t.Fatal("worktree still exists")
	}
	if branch := gitIn(t, repo, "branch", "--list", "feat/work"); branch == "" {
		t.Fatal("branch was deleted")
	}
}
