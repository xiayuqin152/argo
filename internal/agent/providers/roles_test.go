package providers

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Fake agent CLIs for the v1.23 orchestration: they record their arguments
// and stdin, print a scripted event stream and exit with a scripted code. No
// real agent CLI runs.

const reportBlock = "```argo-task\n{\"v\":1,\"kind\":\"result\",\"report\":{\"status\":\"done\",\"summary\":\"已实现 /export\",\"changed\":[\"be/export.go\"],\"commits\":[\"3f2a9c1\"],\"verified\":[{\"cmd\":\"go test ./...\",\"ok\":true},{\"cmd\":\"go vet ./...\",\"ok\":false}],\"assumptions\":[\"CSV 用 UTF-8\"],\"blockers\":[]}}\n```"

func jsonLines(t *testing.T, events ...any) string {
	t.Helper()
	var b strings.Builder
	for _, e := range events {
		line, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// fakeCLI writes an executable that records "$@" to rec/args-<n> and stdin
// to rec/stdin-<n>, prints out (with __SID__ replaced by the value after
// --session-id or --resume, or codex's resumed id), writes reply to the file
// after -o, then sleeps and exits with code.
func fakeCLI(t *testing.T, path, rec, out, reply string, sleep string, code int) {
	t.Helper()
	if err := os.MkdirAll(rec, 0700); err != nil {
		t.Fatal(err)
	}
	script := `n=$(ls "` + rec + `" | grep -c '^args-')
printf '%s\n' "$@" > "` + rec + `/args-$n"
cat > "` + rec + `/stdin-$n"
sid=""; prev=""; outfile=""; last2=""; last1=""
for a in "$@"; do
  case "$prev" in --session-id|--resume) sid="$a";; -o) outfile="$a";; esac
  prev="$a"; last2="$last1"; last1="$a"
done
[ "$1" = exec ] && [ "$2" = resume ] && sid="$last2"
[ -n "$sid" ] || sid=th-1
if [ -n "$outfile" ]; then cat > "$outfile" <<'LOOM_REPLY'
` + reply + `
LOOM_REPLY
fi
sed "s/__SID__/$sid/g" <<'LOOM_OUT'
` + out + `LOOM_OUT
` + sleep + `
exit ` + strconv.Itoa(code)
	taskTestScript(t, path, script)
}

func recorded(t *testing.T, rec, kind string, n int) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(rec, kind+"-"+strconv.Itoa(n)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func argList(t *testing.T, rec string, n int) []string {
	return strings.Split(strings.TrimRight(recorded(t, rec, "args", n), "\n"), "\n")
}

var runnerScriptSeq atomic.Int32

// testRunner is a runner script executing this test binary's
// TestTaskRunnerProcess, so StartTaskSpec's detached runner is real. Each
// call gets its own file: a shell reads its script while it runs, so
// rewriting the path of a runner that is still starting can truncate it; the
// runner then exits silently and the task stays starting until StartTimeout.
func testRunner(t *testing.T, dir string) string {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_TASK_TEST_RUNNER", "1")
	t.Setenv("TASK_TEST_EXECUTABLE", binary)
	name := "runner-" + strconv.Itoa(int(runnerScriptSeq.Add(1)))
	return taskTestScript(t, filepath.Join(dir, name), `exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)
}

func writeRoles(t *testing.T, roles []Role) {
	t.Helper()
	if err := SaveRoles(roles); err != nil {
		t.Fatal(err)
	}
}

func claudeStream(result string, isError bool) []any {
	return []any{
		object{"type": "system", "subtype": "init", "session_id": "__SID__", "model": "fake-model"},
		object{"type": "assistant", "session_id": "__SID__", "message": object{"content": []any{object{"type": "text", "text": "开始实现"}, object{"type": "tool_use", "name": "Bash", "input": object{"command": "go test ./..."}}}}},
		object{"type": "user", "session_id": "__SID__", "message": object{"content": []any{object{"type": "tool_result", "content": "ok  \tloom\t0.1s", "is_error": false}}}},
		object{"type": "assistant", "session_id": "__SID__", "message": object{"id": "final-answer", "content": []any{object{"type": "text", "text": result}}}},
		object{"type": "result", "subtype": "success", "session_id": "__SID__", "is_error": isError, "result": result, "duration_ms": 1500.0},
	}
}

func TestRoleTable(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	roles, custom, err := LoadRoles()
	if err != nil || custom || len(roles) != 5 || roles[0].Name != "coder" || roles[2].Name != "reviewer" || roles[2].Autonomy != AutonomyReadonly || roles[4].Name != "sub-leader" || roles[4].Autonomy != AutonomyFull || roles[0].CLI == roles[2].CLI {
		t.Fatalf("defaults: %+v %v %v", roles, custom, err)
	}
	for _, bad := range [][]Role{
		{{Name: "", CLI: "codex", Autonomy: AutonomyFull}},
		{{Name: "a b", CLI: "codex", Autonomy: AutonomyFull}},
		{{Name: "-x", CLI: "codex", Autonomy: AutonomyFull}},
		{{Name: "a", CLI: "codex", Autonomy: "root"}},
		{{Name: "a", CLI: "", Autonomy: AutonomyFull}},
		{{Name: "a", CLI: "codex", Autonomy: AutonomyFull, Desc: "two\nlines"}},
		{{Name: "a", CLI: "codex", Autonomy: AutonomyFull}, {Name: "A", CLI: "dscc", Autonomy: AutonomyFull}},
	} {
		if err := SaveRoles(bad); err == nil {
			t.Fatalf("invalid roles saved: %+v", bad)
		}
	}
	want := []Role{{Name: "tester", CLI: "Claude Code", Desc: "专门跑测试", Autonomy: AutonomyWorkspace}}
	writeRoles(t, want)
	path, _ := RolesPath()
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("roles.json mode: %v %v", info, err)
	}
	roles, custom, err = LoadRoles()
	if err != nil || !custom || !slices.Equal(roles, want) {
		t.Fatalf("saved roles: %+v %v %v", roles, custom, err)
	}
	if r, err := FindRole("TESTER"); err != nil || r.Name != "tester" {
		t.Fatalf("find: %+v %v", r, err)
	}
	if _, err := FindRole("coder"); err == nil || !strings.Contains(err.Error(), "tester") {
		t.Fatalf("unknown role: %v", err)
	}
	// The lead prompt lists the current table.
	lead, _, err := leadPrompt("/x/argo")
	if err != nil || !strings.Contains(lead, "tester → Claude Code（claude）") || !strings.Contains(lead, "自主级别 workspace：专门跑测试") || strings.Contains(lead, "coder →") {
		t.Fatalf("lead prompt roles: %v\n%s", err, lead)
	}
	if err := os.WriteFile(path, []byte(`{"roles":[{"name":"x","cli":"codex","autonomy":"god"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadRoles(); err == nil {
		t.Fatal("an invalid roles.json was accepted")
	}
	if lead, _, _ := leadPrompt("/x/argo"); !strings.Contains(lead, "团队角色表读取失败") {
		t.Fatalf("a broken role table is not reported to the lead: %s", lead)
	}
}

const wantReadonlyDenied = "Agent,Task,Edit,MultiEdit,Write,NotebookEdit"

func TestAutonomyArgs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		engine, level string
		resume        bool
		want          []string
	}{
		{"claude", AutonomyFull, false, []string{"--permission-mode", "bypassPermissions"}},
		{"claude", AutonomyWorkspace, true, []string{"--permission-mode", "acceptEdits"}},
		{"codex", AutonomyFull, true, []string{"--dangerously-bypass-approvals-and-sandbox"}},
		{"codex", AutonomyReadonly, false, append([]string{"--sandbox", "read-only"}, codexNoAgentConfig...)},
		{"codex", AutonomyWorkspace, false, []string{"--sandbox", "workspace-write"}},
		{"codex", AutonomyReadonly, true, append([]string{"-c", `sandbox_mode="read-only"`}, codexNoAgentConfig...)},
	}
	for _, c := range cases {
		if got, err := AutonomyArgs(c.engine, c.level, c.resume); err != nil || !slices.Equal(got, c.want) {
			t.Fatalf("%s/%s/%v = %q %v", c.engine, c.level, c.resume, got, err)
		}
	}
	got, err := AutonomyArgs("claude", AutonomyReadonly, false)
	// BG78-01: readonly has no sub-agents either, so any task may start one.
	if err != nil || len(got) != 6 || got[4] != "--disallowedTools" || got[5] != wantReadonlyDenied {
		t.Fatalf("claude readonly denied tools: %q %v", got, err)
	}
	if got[1] != "dontAsk" || got[2] != "--allowedTools" || !strings.Contains(got[3], "Read,") || !strings.Contains(got[3], "Bash(git diff:*)") || slices.ContainsFunc(strings.Split(got[3], ","), func(tool string) bool {
		return tool == "Edit" || tool == "Write" || tool == "Bash" || tool == "MultiEdit"
	}) {
		t.Fatalf("claude readonly: %q %v", got, err)
	}
	if _, err := AutonomyArgs("claude", "root", false); err == nil {
		t.Fatal("unknown level accepted")
	}
}

// The result frame is read by parseTaskFrame (the entry taskstream uses); a
// reply without a valid result frame yields no report.
func TestParseTaskFrameResultReport(t *testing.T) {
	t.Parallel()
	frame, err := parseTaskFrame(reportBlock)
	if err != nil || frame == nil || frame.Kind != "result" {
		t.Fatalf("frame: %+v %v", frame, err)
	}
	r := frame.Report
	if r.Status != "done" || r.Summary != "已实现 /export" || !slices.Equal(r.Changed, []string{"be/export.go"}) || len(r.Verified) != 2 || !r.Verified[0].OK || r.Verified[1].OK || r.Blockers == nil {
		t.Fatalf("report: %+v", r)
	}
	for _, text := range []string{"没有汇报", "```json\n{\"status\":\"done\"}\n```", reportBlock + "\nextra prose", "```argo-task\n{\"v\":1,\"kind\":\"result\",\"report\":{\"status\":\"ok\"}}\n```"} {
		if f, err := parseTaskFrame(text); err == nil && f != nil && f.Kind == "result" {
			t.Fatalf("accepted invalid report %q", text)
		}
	}
}

func TestTaskInputCarriesRoleAndCompletionRequirements(t *testing.T) {
	t.Parallel()
	in := TaskInput(Role{Name: "reviewer", Desc: "只读审查"}, TaskMeta{Autonomy: AutonomyReadonly}, "审一下 diff")
	for _, want := range []string{"你的角色：reviewer（只读审查）", "只读。不要修改", "审一下 diff", "完成要求", "普通信息缺口", "中文总结", "argo-task", `"status":"partial"`, "verified"} {
		if !strings.Contains(in, want) {
			t.Fatalf("input lacks %q:\n%s", want, in)
		}
	}
	more := TaskInput(Role{Name: "coder"}, TaskMeta{Autonomy: AutonomyFull, Resume: true}, "修一下空指针")
	if strings.Contains(more, "你的角色") || !strings.Contains(more, "追加指令") || !strings.Contains(more, "完成要求") {
		t.Fatalf("continuation input:\n%s", more)
	}
	for _, text := range []string{in, more} {
		if !strings.Contains(text, "每轮最多提交一次 result") || !strings.Contains(text, "最后一条 assistant 消息") {
			t.Fatal("missing end-of-round result instructions")
		}
	}
}

type tasker struct{ t *testing.T }

// await waits for a started task and reaps its detached runner.
func (k tasker) await(meta TaskMeta, err error) TaskMeta {
	t := k.t
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if meta.RunnerPID <= 0 {
			return
		}
		_ = syscall.Kill(meta.RunnerPID, syscall.SIGKILL)
		_, _ = syscall.Wait4(meta.RunnerPID, nil, syscall.WNOHANG, nil)
	})
	done, err := waitTask(meta.ID, 8*time.Second)
	if err != nil {
		log, _ := os.ReadFile(filepath.Join(mustTaskDir(t, meta.ID), "runner.log"))
		t.Fatalf("wait %s: %v\n%s", meta.ID, err, log)
	}
	_, _ = syscall.Wait4(meta.RunnerPID, nil, 0, nil)
	return done
}

func TestRoleTaskOnClaudeReportsAndResumes(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	rec := filepath.Join(dir, "rec")
	fakeCLI(t, filepath.Join(dir, "claude"), rec, jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	writeRoles(t, []Role{{Name: "reviewer", CLI: "Claude Code", Desc: "只读审查 diff", Autonomy: AutonomyReadonly}})
	runner := testRunner(t, dir)
	t.Setenv("LOOM_RUN_ID", "lead-run")
	done := tasker{t}.await(StartTaskSpec(TaskSpec{Role: "reviewer", Name: "审查", Workdir: dir, Prompt: "审一下 /tmp/export.diff"}, runner))
	if done.Status != TaskDone || done.Role != "reviewer" || done.Autonomy != AutonomyReadonly || done.CLI != "claude" || done.Run != "lead-run" || done.Report == nil || done.Report.Status != "done" || done.ReportError != "" {
		t.Fatalf("task: %+v", done)
	}
	args := argList(t, rec, 0)
	for _, want := range []string{"--print", "--output-format", "stream-json", "--verbose", "--permission-mode", "dontAsk", "--allowedTools", "--session-id", done.SessionID} {
		if !slices.Contains(args, want) {
			t.Fatalf("args lack %q: %q", want, args)
		}
	}
	if slices.Contains(args, "--dangerously-skip-permissions") || slices.Contains(args, "bypassPermissions") {
		t.Fatalf("a readonly role ran with full permissions: %q", args)
	}
	if stdin := recorded(t, rec, "stdin", 0); !strings.Contains(stdin, "你的角色：reviewer") || !strings.Contains(stdin, "审一下 /tmp/export.diff") || !strings.Contains(stdin, "完成要求") {
		t.Fatalf("stdin: %s", stdin)
	}
	if b, _ := os.ReadFile(filepath.Join(mustTaskDir(t, done.ID), "output.md")); string(b) != "开始实现\n\n"+reportBlock {
		t.Fatalf("answer: %q", b)
	}
	text, next, err := TaskTranscript(done, 0)
	if err != nil || next == 0 || !strings.Contains(text, "▶ 会话 "+done.SessionID+" · 模型 fake-model") || !strings.Contains(text, "→ Bash go test ./...") || !strings.Contains(text, "  ← ok") || !strings.Contains(text, "■ 结束，用时 2 秒") {
		t.Fatalf("transcript %d %v:\n%s", next, err, text)
	}
	if more, again, err := TaskTranscript(done, next); err != nil || more != "" || again != next {
		t.Fatalf("transcript from the end: %q %d %v", more, again, err)
	}

	// send: the same native session continues, chained to the original.
	if _, err := SendTask(done.ID, " ", runner); err == nil {
		t.Fatal("an empty instruction was sent")
	}
	t.Setenv("LOOM_RUN_ID", "someone-else")
	sent := tasker{t}.await(SendTask(done.ID, "修一下 go vet 的问题", runner))
	if sent.Prev != done.ID || sent.SessionID != done.SessionID || !sent.Resume || sent.Run != "lead-run" || sent.Role != "reviewer" || sent.Status != TaskDone || sent.ID == done.ID {
		t.Fatalf("sent: %+v", sent)
	}
	args = argList(t, rec, 1)
	if i := slices.Index(args, "--resume"); i < 0 || args[i+1] != done.SessionID || slices.Contains(args, "--session-id") || !slices.Contains(args, "dontAsk") {
		t.Fatalf("send args: %q", args)
	}
	for round := range 2 {
		got := argList(t, rec, round)
		if i := slices.Index(got, "--disallowedTools"); i < 0 || i+1 == len(got) || got[i+1] != wantReadonlyDenied {
			t.Errorf("readonly round %d missing explicit write and delegation denies: %q", round, got)
		}
	}
	if stdin := recorded(t, rec, "stdin", 1); !strings.Contains(stdin, "追加指令") || !strings.Contains(stdin, "修一下 go vet 的问题") || strings.Contains(stdin, "审一下") || !strings.Contains(stdin, "完成要求") {
		t.Fatalf("send stdin: %s", stdin)
	}

	// --again on another CLI: same prompt, chained by Again.
	fakeCLI(t, filepath.Join(dir, "codex"), rec, jsonLines(t, object{"type": "thread.started", "thread_id": "th-again"}, object{"type": "item.completed", "item": object{"type": "agent_message", "text": "没有汇报的回复"}}, object{"type": "turn.completed"}), "没有汇报的回复", "", 0)
	again := tasker{t}.await(AgainTask(done.ID, TaskSpec{CLI: "codex"}, runner))
	if again.Again != done.ID || again.CLI != "codex" || again.Role != "" || again.Autonomy != AutonomyReadonly || again.SessionID != "th-again" || again.Report != nil || !strings.Contains(again.ReportError, "没有 argo-task result 汇报") || again.Status != TaskDone {
		t.Fatalf("again: %+v", again)
	}
	if b, _ := os.ReadFile(filepath.Join(mustTaskDir(t, again.ID), "prompt.md")); string(b) != "审一下 /tmp/export.diff" {
		t.Fatalf("again prompt: %q", b)
	}
}

func TestReadonlyRoleRefusesInheritedWriteTools(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	rec := filepath.Join(dir, "rec")
	fakeCLI(t, filepath.Join(dir, "claude"), rec, jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	writeRoles(t, []Role{{Name: "reviewer", CLI: "Claude Code", Autonomy: AutonomyReadonly}})
	runner := testRunner(t, dir)
	spec := TaskSpec{Role: "reviewer", Workdir: t.TempDir(), Prompt: "review"}
	done := tasker{t}.await(StartTaskSpec(spec, runner))
	if done.Status != TaskDone {
		t.Fatalf("clean role: %+v", done)
	}
	// A runner still injects the selected home after its own environment
	// changes. Check that home even if today's default is clean.
	if err := os.MkdirAll(done.NativeHome, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(done.NativeHome, "settings.json"), []byte(`{"permissions":{"allow":["NotebookEdit"]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if _, err := recordedTaskProfile(done); !errors.Is(err, ErrNotReadonly) {
		t.Fatalf("runner missed recorded home: %v", err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", done.NativeHome)
	if _, err := SendTask(done.ID, "review again", runner); !errors.Is(err, ErrNotReadonly) {
		t.Fatalf("resume with inherited writes: %v", err)
	}
	if _, err := StartTaskSpec(spec, runner); !errors.Is(err, ErrNotReadonly) {
		t.Fatalf("start with inherited writes: %v", err)
	}
	if tasks, err := ListTasks(); err != nil || len(tasks) != 1 || tasks[0].ID != done.ID {
		t.Fatalf("unexpected tasks after refusal: %+v, %v", tasks, err)
	}
}

func TestCodexTaskResumesItsThread(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	state, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stateLink := filepath.Join(dir, "linked-state")
	if err := os.Symlink(state, stateLink); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", stateLink)
	rec := filepath.Join(dir, "rec")
	fakeCLI(t, filepath.Join(dir, "codex"), rec, jsonLines(t,
		object{"type": "thread.started", "thread_id": "th-42"},
		object{"type": "item.started", "item": object{"type": "command_execution", "command": "bash -lc 'go test ./...'"}},
		object{"type": "item.completed", "item": object{"type": "command_execution", "command": "go test", "aggregated_output": "FAIL x", "exit_code": 1.0}},
		object{"type": "item.completed", "item": object{"type": "file_change", "changes": []any{object{"path": "/repo/a.go", "kind": "update"}}}},
		object{"type": "item.completed", "item": object{"type": "agent_message", "text": reportBlock}},
		object{"type": "turn.completed"}), reportBlock, "", 0)
	writeRoles(t, []Role{{Name: "coder", CLI: "Codex", Desc: "实现", Autonomy: AutonomyWorkspace}})
	runner := testRunner(t, dir)
	done := tasker{t}.await(StartTaskSpec(TaskSpec{Role: "coder", Workdir: dir, Prompt: "实现导出"}, runner))
	if done.Status != TaskDone || done.SessionID != "th-42" || done.Report == nil || done.Report.Commits[0] != "3f2a9c1" {
		t.Fatalf("codex task: %+v", done)
	}
	args := argList(t, rec, 0)
	if !slices.Equal(args[:4], []string{"exec", "--json", "--skip-git-repo-check", "--sandbox"}) || args[4] != "workspace-write" || !slices.Contains(args, "-C") || args[len(args)-1] != "-" {
		t.Fatalf("codex args: %q", args)
	}
	text, _, _ := TaskTranscript(done, 0)
	for _, want := range []string{"▶ 会话 th-42", "→ $ bash -lc 'go test ./...'", "  ← ✗ 退出码 1 FAIL x", "→ 改 /repo/a.go", "已实现 /export", "■ 本轮结束"} {
		if !strings.Contains(text, want) {
			t.Fatalf("transcript lacks %q:\n%s", want, text)
		}
	}
	sent := tasker{t}.await(SendTask(done.ID, "再补个测试", runner))
	args = argList(t, rec, 1)
	if sent.Status != TaskDone || sent.SessionID != "th-42" || !slices.Equal(args[:2], []string{"exec", "resume"}) || !slices.Contains(args, `sandbox_mode="workspace-write"`) || slices.Contains(args, "--sandbox") || slices.Contains(args, "-C") || args[len(args)-2] != "th-42" || args[len(args)-1] != "-" {
		t.Fatalf("codex resume: %+v %q", sent, args)
	}
	for i, task := range []TaskMeta{done, sent} {
		args := argList(t, rec, i)
		o := slices.Index(args, "-o")
		want := filepath.Join(state, "loom", "tasks", task.ID, "output.md")
		if o < 0 || o+1 >= len(args) || args[o+1] != want {
			t.Errorf("codex round %d: want -o %q, got %q", i+1, want, args)
		}
	}
}

func TestGatewayFailuresAreMarked(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	rec := filepath.Join(dir, "rec")
	runner := testRunner(t, dir)
	fakeCLI(t, filepath.Join(dir, "claude"), rec, jsonLines(t, object{"type": "result", "is_error": true, "result": "API Error: 401 {\"error\":\"invalid token\"}"}), "", "", 1)
	failed := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "claude", Workdir: dir, Prompt: "x"}, runner))
	if failed.Status != TaskFailed || !failed.Gateway || !strings.Contains(failed.Error, "API Error: 401") || !strings.Contains(failed.Error, "exit status 1") {
		t.Fatalf("401: %+v", failed)
	}
	// is_error with exit 0 is still a failure.
	fakeCLI(t, filepath.Join(dir, "claude"), rec, jsonLines(t, object{"type": "result", "is_error": true, "result": "upstream said no"}), "", "", 0)
	failed = tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "claude", Workdir: dir, Prompt: "x"}, runner))
	if failed.Status != TaskFailed || failed.Gateway || !strings.Contains(failed.Error, "upstream said no") {
		t.Fatalf("is_error: %+v", failed)
	}
	fakeCLI(t, filepath.Join(dir, "codex"), rec, jsonLines(t, object{"type": "thread.started", "thread_id": "th"}, object{"type": "turn.failed", "error": object{"message": "unexpected status 503 Service Unavailable"}}), "", "", 1)
	failed = tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "codex", Workdir: dir, Prompt: "x"}, runner))
	if failed.Status != TaskFailed || !failed.Gateway || !strings.Contains(failed.Error, "503") {
		t.Fatalf("503: %+v", failed)
	}
	fakeCLI(t, filepath.Join(dir, "claude"), rec, "", "", "echo 'getaddrinfo ENOTFOUND relay.example.com' >&2", 2)
	failed = tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "claude", Workdir: dir, Prompt: "x"}, runner))
	if failed.Status != TaskFailed || !failed.Gateway || !strings.Contains(failed.Error, "ENOTFOUND") {
		t.Fatalf("ENOTFOUND: %+v", failed)
	}
	// An ordinary failure is not the gateway's.
	fakeCLI(t, filepath.Join(dir, "claude"), rec, "", "", "echo 'panic: nil map' >&2", 1)
	failed = tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "claude", Workdir: dir, Prompt: "x"}, runner))
	if failed.Status != TaskFailed || failed.Gateway || !strings.Contains(failed.Error, "panic: nil map") {
		t.Fatalf("plain failure: %+v", failed)
	}
}

// recordScopeProbeCompletion records the end of the real, once-only probe.
// Tests can check the start clock's ordering without racing a short deadline.
func recordScopeProbeCompletion(t *testing.T) *time.Time {
	t.Helper()
	old := scopeProbe
	probe := newScopeProbe()
	var completed time.Time
	scopeProbe = sync.OnceValue(func() string {
		why := probe()
		completed = time.Now().UTC()
		return why
	})
	t.Cleanup(func() { scopeProbe = old })
	return &completed
}

func TestStartingTaskCrashesAfterTimeout(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	// A host whose scope probe is slow (a loaded machine, int45 LD run):
	// it is not the task's startup and must not use up StartTimeout.
	taskTestScript(t, filepath.Join(dir, "systemd-run"), `sleep 0.5; echo "Failed to connect to bus: No medium found" >&2; exit 1`)
	taskTestScript(t, filepath.Join(dir, "claude"), "exit 0")
	probeCompleted := recordScopeProbeCompletion(t)
	// A runner that never starts the CLI.
	runner := taskTestScript(t, filepath.Join(dir, "stuck-runner"), "exec sleep 30")
	meta, err := StartTaskSpec(TaskSpec{CLI: "claude", Workdir: dir, Prompt: "x"}, runner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(meta.RunnerPID, syscall.SIGKILL)
		_, _ = syscall.Wait4(meta.RunnerPID, nil, 0, nil)
	})
	if probeCompleted.IsZero() || meta.Created.Before(*probeCompleted) {
		t.Fatalf("start clock %v includes the scope probe ending at %v", meta.Created, probeCompleted)
	}
	// Expire the recorded clock explicitly, independently of how long the
	// scheduler took to return from StartTaskSpec.
	if _, err := updateTask(meta.ID, func(cur *TaskMeta) bool {
		cur.Created = time.Now().UTC().Add(-StartTimeout - time.Second)
		return true
	}); err != nil {
		t.Fatal(err)
	}
	done, err := RefreshTask(meta.ID)
	if err != nil || done.Status != TaskCrashed || done.ErrorCode != "cli_start_timeout" || !strings.Contains(done.Error, "没有启动") || !taskProcessAlive(meta.RunnerPID) {
		t.Fatalf("stuck start: %+v %v", done, err)
	}
	// An unassigned caller is rejected; the genuine late runner sees the end and
	// does not start the CLI.
	if err := RunTask(meta.ID); err == nil {
		t.Fatal("unassigned caller accepted on timed-out task")
	}
	if _, err := updateTask(meta.ID, func(cur *TaskMeta) bool {
		cur.RunnerPID = os.Getpid()
		cur.RunnerStart = ProcessStart(os.Getpid())
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if err := RunTask(meta.ID); err != nil {
		t.Fatal(err)
	}
	if after, _ := ReadTask(meta.ID); after.Status != TaskCrashed || after.PID != 0 {
		t.Fatalf("late runner started the CLI: %+v", after)
	}
}

// The queue's dispatch (claimAndSpawn) stamps Dispatched, which starts the
// same clock: a waker's first, slow scope probe must come before it.
func TestQueuedTaskDispatchDoesNotCountTheScopeProbe(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	taskTestScript(t, filepath.Join(dir, "claude"), "exit 0")
	load := loadEnv(t, dir, `{"tasks":{"maxLoad":0.5}}`)
	writeTestLoad(t, load, 30, 48)
	runner := taskTestScript(t, filepath.Join(dir, "stuck-runner"), "exec sleep 30")
	queued, err := StartTaskSpec(TaskSpec{CLI: "claude", Workdir: dir, Prompt: "x"}, runner)
	if err != nil || queued.Status != TaskQueued {
		t.Fatalf("queued: %+v %v", queued, err)
	}
	// A new process (the waker) on a loaded host: a fresh, slow probe.
	taskTestScript(t, filepath.Join(dir, "systemd-run"), `sleep 0.5; echo "Failed to connect to bus: No medium found" >&2; exit 1`)
	probeCompleted := recordScopeProbeCompletion(t)
	t.Cleanup(func() {
		if fresh, err := ReadTask(queued.ID); err == nil && fresh.RunnerPID > 0 {
			_ = syscall.Kill(fresh.RunnerPID, syscall.SIGKILL)
			_, _ = syscall.Wait4(fresh.RunnerPID, nil, 0, nil)
		}
	})
	writeTestLoad(t, load, 1, 48)
	if err := DrainQueue(); err != nil {
		t.Fatal(err)
	}
	fresh := mustRead(t, queued.ID)
	if fresh.Status != TaskStarting || fresh.RunnerPID <= 0 || fresh.Dispatched == nil {
		t.Fatalf("not dispatched: %+v", fresh)
	}
	if probeCompleted.IsZero() || fresh.Dispatched.Before(*probeCompleted) {
		t.Fatalf("dispatch clock %v includes the scope probe ending at %v", fresh.Dispatched, probeCompleted)
	}
}

func TestWaitTasksTimesOutWhileAnyRuns(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	runner := testRunner(t, dir)
	fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "rec"), jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	quick := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "claude", Workdir: dir, Prompt: "quick"}, runner))
	fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "rec"), "", "", "sleep 30", 0)
	slow, err := StartTaskSpec(TaskSpec{CLI: "claude", Workdir: dir, Prompt: "slow"}, runner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cur, err := ReadTask(slow.ID); err == nil && cur.PID > 0 {
			_ = signalTaskGroup(cur.PID, syscall.SIGKILL)
		}
		_, _ = syscall.Wait4(slow.RunnerPID, nil, 0, nil)
	})
	tasks, err := WaitTasks([]string{quick.ID, slow.ID}, 500*time.Millisecond)
	if !errors.Is(err, ErrWaitTimeout) || len(tasks) != 2 || tasks[0].Status != TaskDone || tasks[1].Ended() {
		t.Fatalf("wait: %+v %v", tasks, err)
	}
	if err := StopTask(slow.ID); err != nil {
		t.Fatal(err)
	}
	tasks, err = WaitTasks([]string{quick.ID, slow.ID}, 15*time.Second)
	if err != nil || tasks[1].Status != TaskCancelled {
		t.Fatalf("after stop: %+v %v", tasks, err)
	}
	fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "rec"), jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	if cont := (tasker{t}).await(SendTask(slow.ID, "继续", runner)); cont.Status != TaskDone || cont.Prev != slow.ID {
		t.Fatalf("a cancelled task with a session was not continued: %+v", cont)
	}
}

func TestSendNeedsAnEndedTaskWithASession(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	writeTaskFixture(t, TaskMeta{ID: "live", CLI: "claude", Engine: "claude", Status: TaskRunning, SessionID: "s", Created: time.Now()}, "x")
	if _, err := SendTask("live", "more", "/bin/false"); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("send to a running task: %v", err)
	}
	writeTaskFixture(t, TaskMeta{ID: "nosession", CLI: "codex", Engine: "codex", Status: TaskFailed, Created: time.Now()}, "x")
	if _, err := SendTask("nosession", "more", "/bin/false"); err == nil || !strings.Contains(err.Error(), "--again") {
		t.Fatalf("send without a session: %v", err)
	}
}

func TestLegacyTaskStatesReadAsTheNewOnes(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	for old, want := range map[string]string{"pending": TaskStarting, "completed": TaskDone, "stopped": TaskCancelled} {
		dir := writeTaskFixture(t, TaskMeta{ID: "legacy", Created: time.Now()}, "x")
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte(`{"id":"legacy","status":"`+old+`"}`), 0600); err != nil {
			t.Fatal(err)
		}
		if got, err := ReadTask("legacy"); err != nil || got.Status != want || got.Autonomy != AutonomyFull {
			t.Fatalf("%s: %+v %v", old, got, err)
		}
	}
}

// BG106-01: 「恢复默认」 renames roles.json to roles.json.bak-<time> instead of
// deleting it; a second reset in the same second keeps both backups, and a
// failed rename leaves roles.json where it was.
func TestResetRolesKeepsABackup(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	if bak, err := ResetRoles(); err != nil || bak != "" {
		t.Fatalf("reset without a custom table: %q %v", bak, err)
	}
	path, _ := RolesPath()
	var backups []string
	for _, name := range []string{"first", "second"} {
		writeRoles(t, []Role{{Name: name, CLI: "codex", Autonomy: AutonomyFull}})
		want, _ := os.ReadFile(path)
		bak, err := ResetRoles()
		if err != nil || filepath.Dir(bak) != filepath.Dir(path) || !strings.HasPrefix(filepath.Base(bak), "roles.json.bak-") {
			t.Fatalf("reset: %q %v", bak, err)
		}
		if got, err := os.ReadFile(bak); err != nil || string(got) != string(want) {
			t.Fatalf("backup %s: %q %v, want %q", bak, got, err, want)
		}
		backups = append(backups, bak)
	}
	if backups[0] == backups[1] {
		t.Fatalf("the second reset overwrote the first backup: %v", backups)
	}
	if _, custom, err := LoadRoles(); err != nil || custom {
		t.Fatalf("after reset: custom %v %v", custom, err)
	}
	writeRoles(t, []Role{{Name: "kept", CLI: "codex", Autonomy: AutonomyFull}})
	dir := filepath.Dir(path)
	os.Chmod(dir, 0500)
	defer os.Chmod(dir, 0700)
	if _, err := ResetRoles(); err == nil {
		t.Fatal("a reset that could not keep a backup reported success")
	}
	if roles, custom, err := LoadRoles(); err != nil || !custom || roles[0].Name != "kept" {
		t.Fatalf("a failed reset changed the table: %+v %v %v", roles, custom, err)
	}
}

// FT150-02: the lead prompt's hash follows the template (lead.md or the
// built-in one), not the role table, which LeadRolesText gives on its own.
func TestLeadPromptHashAndRolesText(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	builtin, err := LeadPromptHash()
	if err != nil || len(builtin) != 16 {
		t.Fatalf("hash %q %v", builtin, err)
	}
	writeRoles(t, []Role{{Name: "tester", CLI: "Claude Code", Desc: "专门跑测试", Autonomy: AutonomyWorkspace}})
	if again, _ := LeadPromptHash(); again != builtin {
		t.Fatal("a role table change changed the prompt hash")
	}
	if text := LeadRolesText(); !strings.Contains(text, "tester → Claude Code") || strings.Contains(text, "coder →") {
		t.Fatalf("roles text: %s", text)
	}
	path, _ := LeadPromptPath()
	os.MkdirAll(filepath.Dir(path), 0700)
	if err := os.WriteFile(path, []byte("新版 {{roles}} 用 {{loom}}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if edited, _ := LeadPromptHash(); edited == builtin || edited == "" {
		t.Fatalf("lead.md did not change the hash: %q", edited)
	}
	if text, err := LeadPromptFor("/x/argo"); err != nil || !strings.HasPrefix(text, "新版 ") || !strings.Contains(text, "tester → Claude Code") || !strings.HasSuffix(text, "用 /x/argo") {
		t.Fatalf("rendered prompt: %q %v", text, err)
	}
	// FT77-02: an empty lead.md turns the prompt off; there is no version to
	// compare or send, so no hash.
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if off, err := LeadPromptHash(); off != "" || err != nil {
		t.Fatalf("prompt off: %q %v", off, err)
	}
}
