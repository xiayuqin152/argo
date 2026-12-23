package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/testisolate"
)

// FT29-01/02 through the real binary and detached runners, for both engines:
// the repository's default check (loomd worktree setup set --check) is fixed
// when the task is dispatched, runs once after reported_done, and task wait
// --json returns its final state; the report's verified commands are looked
// up in the execution's own stream. The fakes check their argv and fail
// otherwise. No model, no server.
func TestE2ETaskCheck(t *testing.T) {
	e := newE2E(t)
	bin := filepath.Join(e.base, "bin")
	repo := filepath.Join(e.base, "repo")
	workloadRepo(t, repo)
	gate := filepath.Join(e.base, "go") // the fakes answer once it exists
	report := map[string]any{"status": "done", "summary": "改完了", "changed": []string{}, "commits": []string{}, "assumptions": []string{}, "blockers": []string{},
		"verified": []map[string]any{{"cmd": "go build ./...", "ok": true}, {"cmd": "go test ./...", "ok": true}}}
	frame := e2eTaskFrame("result", map[string]any{"report": report})
	streams := map[string]string{
		"claude": teamLines(t,
			map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "id": "toolu_1", "name": "Bash", "input": map[string]any{"command": "cd " + repo + " && go build ./..."}}}}},
			map[string]any{"type": "user", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "is_error": false, "content": "(Bash completed with no output)"}}}},
			map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": frame}}}},
			map[string]any{"type": "result", "is_error": false, "result": frame}),
		"codex": teamLines(t,
			map[string]any{"type": "thread.started", "thread_id": "native-codex"},
			map[string]any{"type": "item.completed", "item": map[string]any{"id": "item_1", "type": "command_execution", "command": "/bin/bash -lc 'go build ./...'", "aggregated_output": "", "exit_code": 0, "status": "completed"}},
			map[string]any{"type": "item.completed", "item": map[string]any{"type": "agent_message", "id": "answer", "text": frame}},
			map[string]any{"type": "turn.completed"}),
	}
	argvCheck := map[string]string{"claude": `*" --output-format stream-json "*`, "codex": `*" exec --json "*`}
	// The Codex fake also stands in for `codex sandbox -P :workspace -C DIR --
	// CMD…` (the real sandbox is measured in task_verify-evidence): it logs
	// the call and runs the command.
	sandboxLog := filepath.Join(e.base, "sandbox.log")
	sandbox := map[string]string{"claude": "", "codex": fmt.Sprintf(`case " $* " in *" sandbox -P :workspace -C %s -- "*) printf '%%s\n' "$*" >> %q; while [ "$1" != "--" ]; do shift; done; shift; exec "$@";; esac`, repo, sandboxLog)}
	for engine, events := range streams {
		body := fmt.Sprintf(`#!/bin/sh
%s
case " $* " in %s) ;; *) echo "fake %s: unexpected argv: $*" >&2; exit 2;; esac
cat >/dev/null
i=0; while [ ! -e %q ] && [ $i -lt 400 ]; do sleep 0.05; i=$((i+1)); done
cat <<'EOF'
%sEOF
`, sandbox[engine], argvCheck[engine], engine, gate, events)
		if err := os.WriteFile(filepath.Join(bin, engine), []byte(e.fakeCLI(body)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for i, kv := range e.env {
		if strings.HasPrefix(kv, "PATH=") {
			e.env[i] = "PATH=" + testisolate.Path(bin)
		}
	}
	cfg := `{"tasks":{"maxCPU":1,"maxMem":1},"profiles":[{"name":"CC","command":"claude","engine":"claude"},{"name":"CX","command":"codex","engine":"codex"}]}`
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	t.Parallel()
	loomd := func(args ...string) string {
		t.Helper()
		out, code := e.loomdIn(nil, args...)
		if code != 0 {
			t.Fatalf("argo %v: %d %s", args, code, out)
		}
		return out
	}
	wait := func(id string) providers.TaskMeta {
		t.Helper()
		cmd := exec.Command(e.bin, "task", "wait", id, "--timeout", "20", "--json")
		cmd.Env = e.env
		out, err := cmd.Output()
		var exit *exec.ExitError
		if errors.As(err, &exit) || err != nil {
			t.Fatalf("wait %s: %v %s", id, err, out)
		}
		var metas []providers.TaskMeta
		if err := json.Unmarshal(out, &metas); err != nil || len(metas) != 1 {
			t.Fatalf("wait JSON: %s %v", out, err)
		}
		return metas[0]
	}
	const repoCheck = "sleep 0.5; printf ran >> checked; exit 3"
	checked := filepath.Join(repo, "checked")
	for _, cli := range []string{"CC", "CX"} {
		os.Remove(gate)
		os.Remove(checked)
		loomd("worktree", "setup", "set", repo, "--check", repoCheck)
		id := strings.Fields(loomd("task", "start", "--cli", cli, "--autonomy", "workspace-shell", "-w", repo, "改一下"))[0]
		// The default changes while the worker runs: the task keeps the
		// check it was dispatched with.
		loomd("worktree", "setup", "set", repo, "--check", "exit 0")
		if err := os.WriteFile(gate, nil, 0600); err != nil {
			t.Fatal(err)
		}
		m := wait(id) // exit 0: a failed check does not change the worker's outcome
		if m.Outcome != providers.OutcomeReportedDone || m.CheckSpec == nil || m.CheckSpec.Command != repoCheck || m.CheckSpec.Source != providers.CheckSourceRepo {
			t.Fatalf("%s check spec: %+v %+v", cli, m.CheckSpec, m)
		}
		if m.Check == nil || m.Check.State != providers.CheckStateFailed || m.Check.ExitCode == nil || *m.Check.ExitCode != 3 {
			t.Fatalf("%s: task wait returned before the check was recorded: %+v", cli, m.Check)
		}
		if b, _ := os.ReadFile(checked); string(b) != "ran" {
			t.Fatalf("%s: check ran %q in the task's directory", cli, b)
		}
		// D76: a workspace-shell Codex task's default runs in its sandbox;
		// a Claude task has none to use.
		if b, _ := os.ReadFile(sandboxLog); (cli == "CX") != strings.Contains(string(b), "sandbox -P :workspace -C "+repo+" -- /bin/sh -c "+repoCheck) {
			t.Fatalf("%s sandbox calls: %q", cli, b)
		}
		if len(m.Crosscheck) != 2 || m.Crosscheck[0].Found != providers.CrossOK || m.Crosscheck[1].Found != providers.CrossMissing {
			t.Fatalf("%s crosscheck: %+v", cli, m.Crosscheck)
		}
		if cli == "CC" {
			// A continuation keeps the dispatched check, not today's default.
			next := strings.Fields(loomd("task", "send", id, "-t", "再看看"))[0]
			if n := wait(next); n.CheckSpec == nil || *n.CheckSpec != *m.CheckSpec {
				t.Fatalf("send changed the check: %+v", n.CheckSpec)
			}
		}
		status := loomd("task", "status", id)
		for _, want := range []string{"✓ go build ./...（过程里找到 · 成功）", "✓ go test ./...（过程里没有这条命令）", "自报与过程不一致 1 条", "argo check: failed · " + repoCheck + " · 退出码 3"} {
			if !strings.Contains(status, want) {
				t.Fatalf("%s status lacks %q:\n%s", cli, want, status)
			}
		}
	}
	// --check '' turns the default off, and --again keeps it off (BG33-03).
	os.Remove(checked)
	loomd("worktree", "setup", "set", repo, "--check", repoCheck)
	id := strings.Fields(loomd("task", "start", "--cli", "CC", "--autonomy", "workspace-shell", "-w", repo, "--check", "", "再改一下"))[0]
	off := wait(id)
	again := wait(strings.Fields(loomd("task", "start", "--again", id, "--cli", "CX"))[0])
	for _, m := range []providers.TaskMeta{off, again} {
		if m.CheckSpec == nil || m.CheckSpec.Source != providers.CheckSourceOff || m.Check != nil {
			t.Fatalf("--check '' did not stay off: %+v %+v", m.CheckSpec, m.Check)
		}
	}
	if _, err := os.Stat(checked); !os.IsNotExist(err) {
		t.Fatalf("the default check ran: %v", err)
	}

	// D76: a workspace task may not run commands, so the default waits for
	// the user: wait returns at once, status says 未复核, and loomd task
	// check runs it as the user only with --yes.
	id = strings.Fields(loomd("task", "start", "--cli", "CC", "--autonomy", "workspace", "-w", repo, "改文档"))[0]
	if m := wait(id); m.Check != nil || m.CheckSpec == nil || m.CheckSpec.Source != providers.CheckSourceRepo {
		t.Fatalf("workspace task ran its default: %+v %+v", m.CheckSpec, m.Check)
	}
	if _, err := os.Stat(checked); !os.IsNotExist(err) {
		t.Fatalf("the default ran without confirmation: %v", err)
	}
	if status := loomd("task", "status", id); !strings.Contains(status, "argo check: 未复核（这一档不允许执行命令）· "+repoCheck) {
		t.Fatalf("status:\n%s", status)
	}
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"task", "check", id}, 2, repoCheck},
		{[]string{"task", "check", id, "--yes"}, 1, "argo check: failed · " + repoCheck + " · 退出码 3"},
		{[]string{"task", "check", id, "--yes"}, 1, "没有等待确认的复核"},
	} {
		if out, code := e.loomdIn(nil, c.args...); code != c.code || !strings.Contains(out, c.want) {
			t.Fatalf("%v: %d %s", c.args, code, out)
		}
	}
	if b, _ := os.ReadFile(checked); string(b) != "ran" {
		t.Fatalf("confirmed check ran %q", b)
	}
}

func TestTaskCheckCLIEnforcesCapAndTeamAuthBeforeRefresh(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(base, "runtime"))
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TASK_ID", "")

	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	writeTask := func(id string, meta providers.TaskMeta) {
		t.Helper()
		dir := filepath.Join(tasksDir, id)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(struct {
			Version int `json:"version"`
			providers.TaskMeta
		}{Version: 2, TaskMeta: meta})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}

	state := os.Getenv("XDG_STATE_HOME")
	teamA := model.Manifest{
		ID: "cli-team-a", WorkspaceID: "ws-a", Created: time.Now(),
		Profile: model.Profile{Engine: "codex"}, NativeHome: state,
		RootSessionID: "cli-sess-a", Transcript: filepath.Join(base, "a.jsonl"),
	}
	teamB := model.Manifest{
		ID: "cli-team-b", WorkspaceID: "ws-b", Created: time.Now(),
		Profile: model.Profile{Engine: "codex"}, NativeHome: state,
		RootSessionID: "cli-sess-b", Transcript: filepath.Join(base, "b.jsonl"),
	}
	for _, m := range []model.Manifest{teamA, teamB} {
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Now().UTC()
	secretWD := filepath.Join(base, "team-b-secret-wd")
	if err := os.MkdirAll(secretWD, 0700); err != nil {
		t.Fatal(err)
	}
	const secretCmd = "echo secret-check-token"
	// Foreign Team B task is stale TaskStarting so any accidental RefreshTask would converge it.
	writeTask("tb-stale", providers.TaskMeta{
		ID: "tb-stale", Run: teamB.ID, CLI: "claude", Engine: "claude", Autonomy: providers.AutonomyWorkspace,
		Workdir: secretWD, WriteRoot: secretWD, Status: providers.TaskStarting, Created: now.Add(-time.Hour),
		CheckSpec: &providers.TaskCheckSpec{Command: secretCmd, Source: providers.CheckSourceRepo},
	})
	writeTask("tb-done", providers.TaskMeta{
		ID: "tb-done", Run: teamB.ID, CLI: "claude", Engine: "claude", Autonomy: providers.AutonomyWorkspace,
		Workdir: secretWD, WriteRoot: secretWD, Status: providers.TaskDone, Created: now, Finished: &now,
		Outcome:      providers.OutcomeReportedDone,
		CheckSpec:    &providers.TaskCheckSpec{Command: secretCmd, Source: providers.CheckSourceRepo},
		Coordination: &providers.TaskCoordination{Messages: []providers.TaskMessage{}, NativeComplete: true},
		Report:       &providers.TaskReport{Status: "done", Summary: "ok", Verified: []providers.VerifiedStep{{Cmd: "true", OK: true}}},
	})
	writeTask("ta-done", providers.TaskMeta{
		ID: "ta-done", Run: teamA.ID, CLI: "claude", Engine: "claude", Autonomy: providers.AutonomyWorkspace,
		Workdir: base, WriteRoot: base, Status: providers.TaskDone, Created: now, Finished: &now,
		Outcome:      providers.OutcomeReportedDone,
		CheckSpec:    &providers.TaskCheckSpec{Command: "echo team-a-check", Source: providers.CheckSourceRepo},
		Coordination: &providers.TaskCoordination{Messages: []providers.TaskMessage{}, NativeComplete: true},
		Report:       &providers.TaskReport{Status: "done", Summary: "ok", Verified: []providers.VerifiedStep{{Cmd: "true", OK: true}}},
	})
	// Queued checks on same team A: workspace-shell cancels same-tier checks,
	// and is refused on higher-autonomy (full) checks (BG1-04).
	writeTask("ta-cancel-shell", providers.TaskMeta{
		ID: "ta-cancel-shell", Run: teamA.ID, CLI: "claude", Engine: "claude", Autonomy: providers.AutonomyShell,
		Workdir: base, WriteRoot: base, Status: providers.TaskDone, Created: now, Finished: &now,
		CheckSpec: &providers.TaskCheckSpec{Command: "true", Source: providers.CheckSourceTask},
		Check:     &providers.TaskCheck{Command: "true", State: providers.CheckStateRunning, Queued: &now},
	})
	writeTask("ta-cancel-full", providers.TaskMeta{
		ID: "ta-cancel-full", Run: teamA.ID, CLI: "claude", Engine: "claude", Autonomy: providers.AutonomyFull,
		Workdir: base, WriteRoot: base, Status: providers.TaskDone, Created: now, Finished: &now,
		CheckSpec: &providers.TaskCheckSpec{Command: "true", Source: providers.CheckSourceTask},
		Check:     &providers.TaskCheck{Command: "true", State: providers.CheckStateRunning, Queued: &now},
	})

	// 1) Capped workspace-shell worker on Team A cannot preview or confirm ta-done,
	// cannot cancel a higher-autonomy queued check (ta-cancel-full), and CAN cancel
	// a same-tier queued check (ta-cancel-shell).
	pid := os.Getpid()
	start := providers.ProcessStart(pid)
	writeTask("caller-shell", providers.TaskMeta{
		ID: "caller-shell", Run: teamA.ID, CLI: "codex", Engine: "codex", Autonomy: providers.AutonomyShell,
		Workdir: base, Status: providers.TaskRunning, PID: pid, ProcessStart: start, Created: now,
	})
	for _, args := range [][]string{{"ta-done"}, {"ta-done", "--yes"}} {
		err := taskCheck(args)
		if err == nil || control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "不能确认运行复核命令") {
			t.Fatalf("capped worker taskCheck(%v) = %v (code=%d), want cap refusal", args, err, control.ExitCode(err))
		}
	}
	if err := taskCheck([]string{"cancel", "ta-cancel-full"}); err == nil || control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "取消排队中的复核") {
		t.Fatalf("capped worker task check cancel on AutonomyFull target = %v (code=%d), want autonomy cap refusal", err, control.ExitCode(err))
	}
	if got, err := providers.ReadTaskReadOnly("ta-cancel-full"); err != nil || got.Check == nil || got.Check.State != providers.CheckStateRunning {
		t.Fatalf("refused cancel mutated ta-cancel-full: %+v %v", got.Check, err)
	}
	if err := taskCheck([]string{"cancel", "ta-cancel-shell"}); err != nil {
		t.Fatalf("same-team capped worker task check cancel on same-tier target failed: %v", err)
	}

	// 2) Full-autonomy Team A worker cannot preview, converge, or confirm Team B tasks,
	// can cancel Team A's AutonomyFull queued check, and previewing Team A's own task
	// without --yes still exits with usage code 2.
	writeTask("caller-shell", providers.TaskMeta{
		ID: "caller-shell", Run: teamA.ID, CLI: "codex", Engine: "codex", Autonomy: providers.AutonomyFull,
		Workdir: base, Status: providers.TaskRunning, PID: pid, ProcessStart: start, Created: now,
	})
	if err := taskCheck([]string{"cancel", "ta-cancel-full"}); err != nil {
		t.Fatalf("full-autonomy Team A worker task check cancel on ta-cancel-full failed: %v", err)
	}
	for _, args := range [][]string{{"tb-stale"}, {"tb-done"}, {"tb-done", "--yes"}} {
		err := taskCheck(args)
		if err == nil || control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "caller's team") {
			t.Fatalf("Team A caller taskCheck(%v) = %v (code=%d), want caller's team refusal", args, err, control.ExitCode(err))
		}
	}
	if got, err := providers.ReadTaskReadOnly("tb-stale"); err != nil || got.Status != providers.TaskStarting {
		t.Fatalf("foreign taskCheck converged tb-stale: status=%s err=%v", got.Status, err)
	}
	if err := taskCheck([]string{"ta-done"}); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("authorized preview without --yes got %v (code=%d), want usage code 2", err, control.ExitCode(err))
	}
}
