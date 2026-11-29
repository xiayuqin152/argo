package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/testisolate"
)

type raceRow struct {
	Name            string                              `json:"name"`
	CLI             string                              `json:"cli"`
	Task            string                              `json:"task"`
	Branch          string                              `json:"branch"`
	Path            string                              `json:"path"`
	State           string                              `json:"state"`
	Outcome         string                              `json:"outcome"`
	Commits         int                                 `json:"commits"`
	Summary         string                              `json:"summary"`
	Winner          bool                                `json:"winner"`
	WorktreeRemoved bool                                `json:"worktreeRemoved"`
	Committed       struct{ Files, Added, Deleted int } `json:"committed"`
	Uncommitted     struct{ Files, Added, Deleted int } `json:"uncommitted"`
	Total           struct{ Files, Added, Deleted int } `json:"total"`
	Check           struct {
		State    string `json:"state"`
		ExitCode *int   `json:"exitCode"`
		Error    string `json:"error"`
	} `json:"check"`
}

type raceDoc struct {
	ID         string    `json:"id"`
	Repo       string    `json:"repo"`
	Base       string    `json:"base"`
	BaseCommit string    `json:"baseCommit"`
	Members    []raceRow `json:"members"`
	Winner     string    `json:"winner"`
	Settled    bool      `json:"settled"`
	Merged     *struct {
		Commit string `json:"commit"`
	} `json:"merged"`
}

func (d raceDoc) row(t *testing.T, name string) raceRow {
	t.Helper()
	for _, m := range d.Members {
		if m.Name == name {
			return m
		}
	}
	t.Fatalf("no member %s in %+v", name, d.Members)
	return raceRow{}
}

// raceFakeCLIs installs fakecc (a Claude-engine CLI) and fakecx (a Codex-engine
// CLI). Each writes a different file in its worktree and commits it; fakecx
// also leaves an untracked scratch file behind.
func raceFakeCLIs(t *testing.T, e *e2e) {
	t.Helper()
	bin := filepath.Join(e.base, "bin")
	frame := e2eTaskFrame("result", map[string]any{"report": map[string]any{
		"status": "done", "summary": "已按要求实现", "changed": []string{}, "commits": []string{},
		"verified": []map[string]any{{"cmd": "fake", "ok": true}}, "assumptions": []string{}, "blockers": []string{},
	}})
	claude := teamLines(t, map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": frame}}}}, map[string]any{"type": "result", "is_error": false, "result": frame})
	codex := teamLines(t, map[string]any{"type": "thread.started", "thread_id": "native-codex"}, map[string]any{"type": "item.completed", "item": map[string]any{"type": "agent_message", "id": "answer", "text": frame}}, map[string]any{"type": "turn.completed"})
	commit := "git add -A && git -c user.name=fake -c user.email=fake@invalid commit -qm \"$1\"\n"
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\ncat >/dev/null\n"+body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// cc.txt's last line is an eslint suppression: FT29-04 lists it.
	write("fakecc", "printf 'a\\nb\\n// eslint-disable\\n' > cc.txt\nset -- 'fakecc change'\n"+commit+"cat <<'EOF'\n"+claude+"EOF\n")
	write("fakecx", "printf 'x\\n' > cx.txt\nset -- 'fakecx change'\n"+commit+"printf 's1\\ns2\\n' > scratch.txt\ncat <<'EOF'\n"+codex+"EOF\n")
	for i, kv := range e.env {
		if strings.HasPrefix(kv, "PATH=") {
			e.env[i] = "PATH=" + testisolate.Path(bin)
		}
	}
	// The private HOME has no git identity; --merge commits as this one.
	e.env = append(e.env, "LOOM_CLI_PATH="+bin, "GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=fixture@invalid", "GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=fixture@invalid")
	cfg := `{"gateway":{"listen":"127.0.0.1:0"},"tasks":{"maxCPU":1,"maxMem":1},"profiles":[{"name":"FakeCC","command":"fakecc","engine":"claude"},{"name":"FakeCX","command":"fakecx","engine":"codex"}]}`
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
}

func raceStatusJSON(t *testing.T, e *e2e, name string) raceDoc {
	t.Helper()
	out, code := e.loomdIn(nil, "task", "race", "status", name, "--json")
	if code != 0 {
		t.Fatalf("race status: %d %s", code, out)
	}
	var d raceDoc
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return d
}

func awaitRaceDoc(t *testing.T, get func() raceDoc) raceDoc {
	t.Helper()
	deadline := time.Now().Add(40 * time.Second)
	for {
		if d := get(); d.Settled {
			return d
		}
		if time.Now().After(deadline) {
			t.Fatalf("race did not settle: %+v", get())
		}
		time.Sleep(150 * time.Millisecond)
	}
}

func TestE2ERaceCLIStartCompareCheckAndPick(t *testing.T) {
	e := newE2E(t)
	raceFakeCLIs(t, e)
	t.Parallel()
	repo := filepath.Join(e.base, "repo")
	workloadRepo(t, repo)
	prompt := filepath.Join(e.base, "prompt.md")
	os.WriteFile(prompt, []byte("实现导出功能"), 0600)

	out, code := e.loomdIn(nil, "task", "race", "start", "--name", "cmp", "--cli", "fakecc,fakecx", "-w", repo, "--base", "main", "-f", prompt, "--check", "test -f cc.txt && seq 1 25")
	if code != 0 || strings.Split(out, "\n")[0] != "cmp" || !strings.Contains(out, "race/cmp/fakecc") || !strings.Contains(out, "race/cmp/fakecx") {
		t.Fatalf("start: %d %s", code, out)
	}
	d := awaitRaceDoc(t, func() raceDoc { return raceStatusJSON(t, e, "cmp") })
	baseCommit := gitIn(t, repo, "rev-parse", "main")
	if d.BaseCommit != baseCommit || d.Base != "main" {
		t.Fatalf("base: %+v", d)
	}
	cc, cx := d.row(t, "fakecc"), d.row(t, "fakecx")
	if cc.Outcome != "reported_done" || cx.Outcome != "reported_done" || cc.Summary != "已按要求实现" {
		t.Fatalf("outcomes: %+v %+v", cc, cx)
	}
	if cc.Commits != 1 || cc.Total.Files != 1 || cc.Total.Added != 3 || cc.Uncommitted.Files != 0 || cc.Committed.Added != 3 {
		t.Fatalf("fakecc stats: %+v", cc)
	}
	if cx.Commits != 1 || cx.Committed.Added != 1 || cx.Uncommitted.Files != 1 || cx.Uncommitted.Added != 2 || cx.Total.Files != 2 || cx.Total.Added != 3 {
		t.Fatalf("fakecx stats: %+v", cx)
	}
	// Check: the same command passes on one member and fails on the other;
	// neither changes the task outcome.
	if cc.Check.State != "passed" || cc.Check.ExitCode == nil || *cc.Check.ExitCode != 0 || cx.Check.State != "failed" || cx.Check.ExitCode == nil || *cx.Check.ExitCode != 1 {
		t.Fatalf("checks: %+v %+v", cc.Check, cx.Check)
	}
	for _, m := range []raceRow{cc, cx} {
		if gitIn(t, m.Path, "rev-parse", "--abbrev-ref", "HEAD") != m.Branch || gitIn(t, repo, "merge-base", m.Branch, baseCommit) != baseCommit {
			t.Fatalf("%s is not on its branch from the shared base", m.Name)
		}
	}
	// FT29-04 through the CLI: wait --json carries the guard, status lists it.
	if out, code := e.loomdIn(nil, "task", "wait", cc.Task, "--json"); code != 0 || !strings.Contains(out, `"guard":{"hits":[{"rule":"lint","path":"cc.txt","line":3`) {
		t.Fatalf("wait --json guard: %d %s", code, out)
	}
	if out, code := e.loomdIn(nil, "task", "status", cc.Task); code != 0 || !strings.Contains(out, "guard: 需要你看一眼（工作树含先前/接管/前轮改动）：新增 1 处 lint 忽略\n  cc.txt:3 // eslint-disable") {
		t.Fatalf("status guard: %d %s", code, out)
	}
	if out, _ := e.loomdIn(nil, "task", "status", cx.Task); strings.Contains(out, "guard:") {
		t.Fatalf("fakecx has no finding: %s", out)
	}
	table, code := e.loomdIn(nil, "task", "race", "status", "cmp")
	for _, want := range []string{"fakecc", "fakecx", "通过", "失败 exit 1", "已按要求实现", "+3/-0", "base main"} {
		if code != 0 || !strings.Contains(table, want) {
			t.Fatalf("table lacks %q:\n%s", want, table)
		}
	}

	// fakecx's scratch.txt is uncommitted work, so picking fakecc is refused
	// and nothing is removed.
	// Removal reads the non-Git keep state from serve (M4), so a pick needs
	// the daemon even when every task was started directly by the CLI.
	e.startDaemon()
	out, code = e.loomdIn(nil, "task", "race", "pick", "cmp", "fakecc")
	if code != 1 || !strings.Contains(out, "fakecx") || !strings.Contains(out, "未提交改动") {
		t.Fatalf("dirty loser: %d %s", code, out)
	}
	if _, err := os.Stat(cx.Path); err != nil {
		t.Fatal("refused pick removed a worktree")
	}
	os.Remove(filepath.Join(cx.Path, "scratch.txt"))
	head := gitIn(t, repo, "rev-parse", "HEAD")
	out, code = e.loomdIn(nil, "task", "race", "pick", "cmp", "fakecc", "--ignore-occupants")
	if code != 0 || !strings.Contains(out, "已选择 fakecc") || !strings.Contains(out, "已删除败者工作树：fakecx") {
		t.Fatalf("pick: %d %s", code, out)
	}
	if _, err := os.Stat(cx.Path); !os.IsNotExist(err) {
		t.Fatal("loser worktree still there")
	}
	if _, err := os.Stat(cc.Path); err != nil {
		t.Fatal("winner worktree is gone")
	}
	if gitIn(t, repo, "branch", "--list", "race/cmp/*") == "" || gitIn(t, repo, "rev-parse", "HEAD") != head || gitIn(t, repo, "status", "--porcelain") != "" {
		t.Fatal("branches must stay and the main checkout must be untouched")
	}
	if d := raceStatusJSON(t, e, "cmp"); d.Winner != "fakecc" || !d.row(t, "fakecx").WorktreeRemoved {
		t.Fatalf("after pick: %+v", d)
	}
}

func TestE2ERaceCLIMergeAndValidation(t *testing.T) {
	e := newE2E(t)
	raceFakeCLIs(t, e)
	t.Parallel()
	repo := filepath.Join(e.base, "repo")
	workloadRepo(t, repo)
	// Usage errors exit 2 and create nothing.
	for _, args := range [][]string{
		{"--name", "bad", "--cli", "fakecc,fakecc", "-w", repo, "x"},
		{"--name", "bad", "--cli", "fakecc", "-w", repo, "x"},
		{"--name", "bad", "--cli", "fakecc,nosuch", "-w", repo, "x"},
		{"--name", "bad", "--role", "nosuchrole", "--count", "2", "-w", repo, "x"},
	} {
		out, code := e.loomdIn(nil, append([]string{"task", "race", "start"}, args...)...)
		if code != 2 {
			t.Fatalf("%v: %d %s", args, code, out)
		}
	}
	if out := gitIn(t, repo, "branch", "--list", "race/*"); out != "" {
		t.Fatalf("a refused start created branches: %s", out)
	}
	if out, code := e.loomdIn(nil, "task", "race", "status", "nosuch"); code != 1 || !strings.Contains(out, "没有这个同题比较") {
		t.Fatalf("missing race: %d %s", code, out)
	}

	if out, code := e.loomdIn(nil, "task", "race", "start", "--name", "mrg", "--cli", "fakecc,fakecx", "-w", repo, "--base", "main", "实现导出"); code != 0 {
		t.Fatalf("start: %d %s", code, out)
	}
	// An existing race name is a start-time validation refusal (exit 2), not
	// a general failure: nothing new is created and the command cannot succeed.
	if out, code := e.loomdIn(nil, "task", "race", "start", "--name", "mrg", "--cli", "fakecc,fakecx", "-w", repo, "--base", "main", "实现导出"); code != 2 || !strings.Contains(out, "已存在") {
		t.Fatalf("duplicate name: %d %s", code, out)
	}
	d := awaitRaceDoc(t, func() raceDoc { return raceStatusJSON(t, e, "mrg") })
	if d.row(t, "fakecc").Check.State != "none" {
		t.Fatalf("no --check: %+v", d.row(t, "fakecc").Check)
	}
	cc, cx := d.row(t, "fakecc"), d.row(t, "fakecx")
	os.Remove(filepath.Join(cx.Path, "scratch.txt"))
	// A pick deletes loser worktrees, and the non-Git keep state lives in
	// serve (M4).
	e.startDaemon()
	// The user's checkout is dirty: --merge refuses with the manual command.
	os.WriteFile(filepath.Join(repo, "mine.txt"), []byte("wip"), 0600)
	out, code := e.loomdIn(nil, "task", "race", "pick", "mrg", "fakecc", "--merge", "--ignore-occupants")
	if code != 1 || !strings.Contains(out, "git -C "+repo+" merge --no-ff refs/heads/race/mrg/fakecc") || !strings.Contains(out, "未提交改动") {
		t.Fatalf("dirty checkout: %d %s", code, out)
	}
	if _, err := os.Stat(cx.Path); err != nil {
		t.Fatal("a refused --merge pick removed a worktree")
	}
	os.Remove(filepath.Join(repo, "mine.txt"))
	out, code = e.loomdIn(nil, "task", "race", "pick", "mrg", "fakecc", "--merge", "--ignore-occupants")
	if code != 0 || !strings.Contains(out, "已合并到 base") {
		t.Fatalf("merge pick: %d %s", code, out)
	}
	if parents := strings.Fields(gitIn(t, repo, "log", "-1", "--format=%P")); len(parents) != 2 {
		t.Fatalf("not a merge commit: %v", parents)
	}
	if _, err := os.Stat(filepath.Join(repo, "cc.txt")); err != nil {
		t.Fatal("winner's file is not in the main checkout")
	}
	if _, err := os.Stat(filepath.Join(repo, "cx.txt")); !os.IsNotExist(err) {
		t.Fatal("loser's file was merged")
	}
	if _, err := os.Stat(cc.Path); err != nil {
		t.Fatal("winner worktree removed")
	}
	if d := raceStatusJSON(t, e, "mrg"); d.Merged == nil || d.Merged.Commit != gitIn(t, repo, "rev-parse", "HEAD") {
		t.Fatalf("merged: %+v", d.Merged)
	}
}

func TestE2ERaceHTTPAPI(t *testing.T) {
	e := newE2E(t)
	raceFakeCLIs(t, e)
	t.Parallel()
	repo := filepath.Join(e.base, "repo")
	workloadRepo(t, repo)
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	var ws struct {
		ID string `json:"id"`
	}
	if status := e.project("race", []string{repo}, &ws); status != http.StatusOK {
		t.Fatalf("project: %d", status)
	}
	elsewhere := filepath.Join(e.base, "other")
	workloadRepo(t, elsewhere)

	body := func(extra map[string]any) map[string]any {
		m := map[string]any{"workspace": ws.ID, "repo": repo, "name": "web", "prompt": "实现导出", "clis": []string{"fakecc", "fakecx"}, "base": "main"}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	if code := e.api(http.MethodPost, "/api/tasks/race", body(map[string]any{"repo": elsewhere}), nil); code != http.StatusForbidden {
		t.Fatalf("repo outside the workspace: %d", code)
	}
	if code := e.api(http.MethodPost, "/api/tasks/race", body(map[string]any{"clis": []string{"fakecc"}}), nil); code != http.StatusBadRequest {
		t.Fatalf("one member: %d", code)
	}
	if code := e.api(http.MethodPost, "/api/tasks/race", body(map[string]any{"clis": []string{"fakecc", "fakecc"}}), nil); code != http.StatusBadRequest {
		t.Fatalf("repeated cli: %d", code)
	}
	if code := e.api(http.MethodGet, "/api/tasks/race/nosuch", nil, nil); code != http.StatusNotFound {
		t.Fatalf("missing race: %d", code)
	}
	var started raceDoc
	if code := e.api(http.MethodPost, "/api/tasks/race", body(map[string]any{"check": "test -f cc.txt"}), &started); code != http.StatusOK || started.ID != "web" || len(started.Members) != 2 {
		t.Fatalf("start: %d %+v", code, started)
	}
	if code := e.api(http.MethodPost, "/api/tasks/race", body(nil), nil); code != http.StatusBadRequest && code != http.StatusConflict {
		t.Fatalf("duplicate race name: %d", code)
	}
	d := awaitRaceDoc(t, func() raceDoc {
		var d raceDoc
		if code := e.api(http.MethodGet, "/api/tasks/race/web", nil, &d); code != http.StatusOK {
			t.Fatalf("status: %d", code)
		}
		return d
	})
	cc, cx := d.row(t, "fakecc"), d.row(t, "fakecx")
	if cc.Check.State != "passed" || cx.Check.State != "failed" || cc.Total.Added != 3 {
		t.Fatalf("rows: %+v %+v", cc, cx)
	}
	// The transcript route that shares the /api/tasks/ prefix still works.
	if code := e.api(http.MethodGet, "/api/tasks/"+cc.Task+"/transcript", nil, nil); code != http.StatusOK {
		t.Fatalf("transcript: %d", code)
	}
	// FT29-05: the mutation check of the winner, as the card's dialog runs
	// it. Its fix (cc.txt) goes back to the base, so `test -f cc.txt` fails:
	// the check is effective. task wait --json carries the result.
	var offer providers.MutationOffer
	if code := e.api(http.MethodGet, "/api/tasks/"+cc.Task+"/mutation", nil, &offer); code != http.StatusOK || offer.Reason != "" || offer.Command != "test -f cc.txt" {
		t.Fatalf("offer: %d %+v", code, offer)
	}
	if code := e.api(http.MethodPost, "/api/tasks/"+cc.Task+"/mutation", map[string]any{"command": offer.Command, "commit": offer.Base}, nil); code != http.StatusConflict {
		t.Fatalf("a commit the branch is not at: %d", code)
	}
	if code := e.api(http.MethodPost, "/api/tasks/"+cc.Task+"/mutation", map[string]any{"command": offer.Command, "commit": offer.Commit}, nil); code != http.StatusOK {
		t.Fatalf("start mutation: %d", code)
	}
	var mutated providers.TaskMutation
	deadline := time.Now().Add(20 * time.Second)
	for mutated.State == "" || mutated.State == providers.MutationRunning {
		if time.Now().After(deadline) {
			t.Fatalf("mutation did not finish: %+v", mutated)
		}
		time.Sleep(100 * time.Millisecond)
		out, err := e.loomd("task", "wait", "--json", cc.Task)
		var tasks []providers.TaskMeta
		if err != nil || json.Unmarshal([]byte(out), &tasks) != nil || len(tasks) != 1 || tasks[0].Mutation == nil {
			t.Fatalf("wait --json: %v %s", err, out)
		}
		mutated = *tasks[0].Mutation
	}
	if mutated.State != providers.MutationRed || mutated.Commit != offer.Commit || len(mutated.Reverted) == 0 {
		t.Fatalf("mutation: %+v", mutated)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(mutated.Log), "mutation-tree")); !os.IsNotExist(err) {
		t.Fatalf("temporary worktree left: %v", err)
	}
	// The loser has uncommitted work: 409 and nothing is removed.
	if code := e.api(http.MethodPost, "/api/tasks/race/web/pick", map[string]any{"member": "fakecc"}, nil); code != http.StatusConflict {
		t.Fatalf("dirty loser: %d", code)
	}
	if code := e.api(http.MethodPost, "/api/tasks/race/web/pick", map[string]any{"member": "nobody"}, nil); code != http.StatusBadRequest {
		t.Fatalf("unknown member: %d", code)
	}
	os.Remove(filepath.Join(cx.Path, "scratch.txt"))
	var res struct {
		Winner  string `json:"winner"`
		Removed []struct {
			Member string `json:"member"`
		} `json:"removed"`
		Merged *struct{ Commit string } `json:"merged"`
	}
	if code := e.api(http.MethodPost, "/api/tasks/race/web/pick", map[string]any{"member": "fakecc", "merge": true, "ignoreOccupants": true}, &res); code != http.StatusOK || res.Winner != "fakecc" || len(res.Removed) != 1 || res.Removed[0].Member != "fakecx" || res.Merged == nil {
		t.Fatalf("pick: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(repo, "cc.txt")); err != nil {
		t.Fatal("merge did not reach the main checkout")
	}
}
