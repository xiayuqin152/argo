package providers

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/apierr"
)

// ERR-余: a failed execution keeps its raw reasons in Error (what `loomd
// task` prints and Leader Agents read) and gets one Chinese line and a code
// for the page, from how the CLI ended.
func TestTaskFailureSummary(t *testing.T) {
	run := func(script string) error { return exec.Command("/bin/sh", "-c", script).Run() }
	for _, c := range []struct {
		name          string
		wait, stream  error
		summary, code string
	}{
		{"exit status", run("exit 3"), nil, "任务异常结束（退出码 3）", "task_exit"},
		{"killed", run("kill -KILL $$"), nil, "任务被系统结束（signal: killed，可能是内存不足）", "task_killed"},
		{"other signal", run("kill -TERM $$"), nil, "任务被信号结束（terminated）", "task_signal"},
		{"start failure", errors.New("fork/exec: resource temporarily unavailable"), nil, "任务没能正常结束", "task_failed"},
		{"event stream", nil, &fs.PathError{Op: "read", Path: "/t/events.jsonl", Err: fs.ErrPermission}, "读取任务事件流失败", "task_stream"},
		{"CLI said failed", nil, nil, "CLI 报告这次执行失败", "task_failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if s, code := taskFailure(c.wait, c.stream); s != c.summary || code != c.code {
				t.Fatalf("%v/%v → %q %q", c.wait, c.stream, s, code)
			}
		})
	}
}

// finishTask writes the summary beside the raw reasons, and a later clean
// finish clears both: a summary never outlives the text it describes.
func TestFinishTaskSummaryFollowsError(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	meta := TaskMeta{ID: "exit", CLI: "codex", Engine: "codex", Status: TaskRunning, Created: time.Now()}
	dir := writeTaskFixture(t, meta, "x")
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(jsonLines(t, object{"type": "turn.failed", "error": object{"message": "503 upstream unavailable"}})), 0600); err != nil {
		t.Fatal(err)
	}
	finishTask(&meta, exec.Command("/bin/sh", "-c", "exit 1").Run())
	if meta.Status != TaskFailed || !strings.Contains(meta.Error, "503 upstream unavailable") || !strings.Contains(meta.Error, "exit status 1") ||
		meta.ErrorSummary != "任务异常结束（退出码 1）" || meta.ErrorCode != "task_exit" {
		t.Fatalf("%+v", meta)
	}
	os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(jsonLines(t, object{"type": "turn.completed"})), 0600)
	meta.Status = TaskRunning
	finishTask(&meta, nil)
	if meta.Error != "" || meta.ErrorSummary != "" || meta.ErrorCode != "" {
		t.Fatalf("stale failure after a clean finish: %+v", meta)
	}
}

// Ownership refusals keep the English text the CLI prints and give the
// error response a Chinese next step; errors.Is still sees the sentinel.
func TestOwnershipRefusalsAreReadable(t *testing.T) {
	writer := TaskMeta{ID: "t-1", Status: TaskRunning, Autonomy: AutonomyFull, WriteRoot: "/repo", Workdir: "/repo"}
	conflict := checkTaskOwnership([]TaskMeta{writer}, TaskMeta{ID: "t-2", WriteRoot: "/repo"})
	session := checkTaskOwnership([]TaskMeta{{ID: "t-3", Status: TaskRunning, Engine: "claude", SessionID: "s", Autonomy: AutonomyReadonly}}, TaskMeta{ID: "t-4", Engine: "claude", SessionID: "s"})
	for _, c := range []struct {
		err            error
		raw, sum, code string
	}{
		{conflict, "write_conflict: checkout /repo is owned by task t-1 (running); use a separate worktree", "仓库 /repo 正被任务 t-1 使用，请改用独立工作树", "write_conflict"},
		{session, "session_busy: native session is owned by task t-3 (running)", "这个会话正被后台任务 t-3 使用，请等它结束或先停止任务", "session_busy"},
	} {
		b := apierr.BodyOf(fmt.Errorf("运行失败：%w", c.err))
		if c.err == nil || c.err.Error() != c.raw || b.Error != "运行失败："+c.sum || b.Detail != c.raw || b.Code != c.code {
			t.Errorf("%v → %+v", c.err, b)
		}
	}
	if !errors.Is(session, ErrTaskSessionBusy) {
		t.Fatal("session refusal no longer is ErrTaskSessionBusy")
	}
}

// BG154-01: a gateway failure is one the endpoint's words say, a status code
// beside 「API Error」/status/HTTP, a resolver or connection error. A line
// number, a test name or a sentence about a status in the task's own text
// is not one.
func TestGatewayErrorNeedsTheEndpointsWords(t *testing.T) {
	for text, want := range map[string]bool{
		`API Error: 401 {"error":"invalid token"}`: true,
		"API Error: 503 no eligible upstream account is currently available; the earliest account is expected to be available at 2026-12-01T00:02:00Z.": true,
		`API Error: 529 {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`:                                                    true,
		"unexpected status 503 Service Unavailable: no eligible upstream account is currently available, url: http://192.0.2.1:9001/v1/responses":        true,
		"unexpected status 401 Unauthorized: invalid api key":                                                                                           true,
		"getaddrinfo ENOTFOUND relay.example.com":                                                                                                       true,
		"internal/server/tree.go:403 返回 403":                                                                                                            false,
		"已修改 handler.go:502 行":                                                                                                                          false,
		"测试 TestUnauthorized 通过":                                                                                                                        false,
		"Selected model is at capacity. Please try a different model.":                                                                                  true,
		"Policy-restricted capacity is unavailable. Please try again later.":                                                                            true,
		"requested model is not available":                                                                                                              false,
		"Your workspace is out of credits. Add credits to continue.":                                                                                    false,
		"Prompt is too long": false,
	} {
		if got := IsGatewayError(text); got != want {
			t.Errorf("%q → %v, want %v", text, got, want)
		}
	}
}

// The worker's own reply is not the endpoint's: a task that quotes
// worktrees.go:403, a test name and even a gateway error it read in a log,
// then runs out of context, failed by itself, and --auto-continue does not
// spend a continuation on it.
func TestTaskReplyIsNotAGatewayError(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	meta := TaskMeta{ID: "long", CLI: "claude", Engine: "claude", Status: TaskRunning, Created: time.Now(), SessionID: "s-1", AutoContinue: 3}
	dir := writeTaskFixture(t, meta, "x")
	events := jsonLines(t,
		object{"type": "assistant", "session_id": "s-1", "message": object{"role": "assistant", "content": []any{object{"type": "text", "text": "server/worktrees.go:403 返回 403；TestUnauthorized 已通过；日志里那条 API Error: 503 已经修了"}}}},
		object{"type": "result", "session_id": "s-1", "is_error": true, "result": "Prompt is too long"})
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(events), 0600); err != nil {
		t.Fatal(err)
	}
	finishTask(&meta, exec.Command("/bin/sh", "-c", "exit 1").Run())
	if meta.Status != TaskFailed || meta.Gateway || autoContinueReason(meta) != "" {
		t.Fatalf("gateway %v, auto-continue %q: %+v", meta.Gateway, autoContinueReason(meta), meta)
	}
}

// retry 保留 runner.log 供诊断，但只有本轮截断重写的 stderr.log
// 可以给新 attempt 分类，并决定是否允许自动续跑。
func TestRetryFailureIgnoresPreviousRunnerLogGateway(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	meta := TaskMeta{ID: "retry-gateway", CLI: "claude", Engine: "claude", Status: TaskRunning, Created: time.Now(), SessionID: "s-1", Attempts: 1, AutoContinue: 3}
	dir := writeTaskFixture(t, meta, "x")
	events := jsonLines(t, object{"type": "result", "session_id": "s-1", "is_error": true, "result": "ordinary failure"})
	for name, body := range map[string]string{
		"events.jsonl": events,
		"stderr.log":   "ordinary failure\n",
		"runner.log":   "API Error: 503 service unavailable\nordinary failure\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	finishTask(&meta, exec.Command("/bin/sh", "-c", "exit 1").Run())
	if meta.Status != TaskFailed || meta.Gateway || autoContinueReason(meta) != "" {
		t.Fatalf("previous retry poisoned current failure: gateway=%v auto=%q meta=%+v", meta.Gateway, autoContinueReason(meta), meta)
	}
}
