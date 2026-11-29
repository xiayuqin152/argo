package providers

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/worktreesetup"
)

// portWorktree is a real Argo worktree with a port range, and a plain dir.
func portWorktree(t *testing.T) (worktree, plain, portRange string) {
	t.Helper()
	taskTestEnvironment(t)
	t.Setenv("SHELL", "/bin/sh")
	repo := newGitRepo(t)
	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{Init: "true"}); err != nil {
		t.Fatal(err)
	}
	plan, err := planTaskWorktree(repo, "feat/ports", "HEAD", filepath.Join(t.TempDir(), "wt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	if err := prepareTaskWorktree(plan, false); err != nil {
		t.Fatal(err)
	}
	st, _ := worktreesetup.StatusForDir(plan.Path)
	if st.PortRange == "" {
		t.Fatalf("no port range: %+v", st)
	}
	return plan.Path, repo, strings.Replace(st.PortRange, "-", "–", 1)
}

func flagValues(args []string, flag string) []string {
	var vs []string
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			vs = append(vs, args[i+1])
		}
	}
	return vs
}

// FT128-02: an Agent started in a worktree with a port range is told the
// range in its appended system prompt, interactive and as a task, Claude
// and Codex; elsewhere nothing is added; a profile's own prompt and a
// user's own Codex developer_instructions are kept.
func TestAgentsAreToldTheirPortRange(t *testing.T) {
	if isolate(t) {
		return
	}
	wt, plain, ports := portWorktree(t)
	launch := func(engine, cwd string, leader bool, args ...string) []string {
		t.Helper()
		m := model.Manifest{ID: "r-" + engine + filepath.Base(cwd), RootSessionID: "uuid", CWD: cwd, Leader: leader,
			Profile: model.Profile{Engine: engine, Command: engine, Args: args}}
		if err := store.Create(m); err != nil && !os.IsExist(err) {
			t.Fatal(err)
		}
		out, err := LaunchArgs(m, "/example/bin/argo")
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	has := func(vs []string) bool { return len(vs) == 1 && strings.Contains(vs[0], "本地端口 "+ports) }
	if got := flagValues(launch("claude", wt, false), "--append-system-prompt"); !has(got) {
		t.Fatalf("claude in a worktree: %q", got)
	}
	if got := flagValues(launch("claude", plain, false), "--append-system-prompt"); len(got) != 1 || strings.Contains(got[0], "本地端口") {
		t.Fatalf("claude outside a worktree: %q", got)
	}
	if got := flagValues(launch("claude", wt, false, "--append-system-prompt", "mine"), "--append-system-prompt"); !has(got) || !strings.HasPrefix(got[0], "mine\n\n") {
		t.Fatalf("profile's own prompt: %q", got)
	}
	if got := flagValues(launch("claude", wt, true), "--append-system-prompt"); !has(got) || !strings.Contains(got[0], "主 Agent") {
		t.Fatalf("lead and ports: %q", got)
	}
	codex := func(cwd string, args ...string) bool {
		return slices.ContainsFunc(flagValues(launch("codex", cwd, false, args...), "-c"), func(v string) bool {
			return strings.HasPrefix(v, "developer_instructions=") && strings.Contains(v, ports)
		})
	}
	if !codex(wt) || codex(plain) {
		t.Fatal("codex: note in the worktree only")
	}
	if !codex(wt, "-c", `developer_instructions="mine"`) {
		t.Fatal("port note not appended alongside user instructions")
	}
	home, _ := os.UserHomeDir()
	os.MkdirAll(filepath.Join(home, ".codex"), 0700)
	os.WriteFile(filepath.Join(home, ".codex", "config.toml"), []byte("[profiles.x]\n  developer_instructions = \"mine\"\n"), 0600)
	if !codex(wt) {
		t.Fatal("unused profile should not suppress Argo context")
	}
	os.Remove(filepath.Join(home, ".codex", "config.toml"))

	// Tasks run headless with the same note.
	for _, engine := range []string{"claude", "codex"} {
		args, err := taskArgs(model.Profile{Engine: engine, Command: engine}, TaskMeta{Autonomy: AutonomyWorkspace, SessionID: "s", Workdir: wt}, "out")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.Join(args, "\x00"), ports) {
			t.Errorf("%s task: %q", engine, args)
		}
		plainArgs, _ := taskArgs(model.Profile{Engine: engine, Command: engine}, TaskMeta{Autonomy: AutonomyWorkspace, SessionID: "s", Workdir: plain}, "out")
		if strings.Contains(strings.Join(plainArgs, "\x00"), "本地端口") {
			t.Errorf("%s task outside a worktree: %q", engine, plainArgs)
		}
	}
}
