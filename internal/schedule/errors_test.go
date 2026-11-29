package schedule

import (
	"errors"
	"testing"
	"time"

	"loom/internal/apierr"
)

// ERR-余: a failed round keeps the error response form — the Chinese summary
// the page and the notice show, the original text and the code — both when
// the task fails and when it cannot start.
func TestFailedRoundKeepsSummaryDetailAndCode(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.PollInterval = time.Millisecond })
	item := f.create(agentItem("巡检"))
	f.enable(item.ID)
	ch, unsubscribe := f.svc.Subscribe(t.Context())
	defer unsubscribe()
	f.svc.Tick(f.clk.Now().Add(time.Minute))
	waitFor(t, "task started", func() bool { return f.agent.count() == 1 })
	f.agent.set("task-1", AgentState{Ended: true, Failed: true, Outcome: "failed",
		Error: "TypeError: x；exit status 1", ErrorSummary: "任务异常结束（退出码 1）", ErrorCode: "task_exit"})
	waitFor(t, "run failed", func() bool {
		runs, _ := f.svc.Runs(item.ID, 10)
		return len(runs) > 0 && runs[0].Status == RunFailed
	})
	runs, _ := f.svc.Runs(item.ID, 10)
	if r := runs[0]; r.Error != "任务异常结束（退出码 1）" || r.ErrorDetail != "TypeError: x；exit status 1" || r.ErrorCode != "task_exit" {
		t.Fatalf("run = %+v", r)
	}
	select {
	case n := <-ch:
		if n.Body != "任务异常结束（退出码 1）" {
			t.Fatalf("notice body = %q", n.Body)
		}
	case <-time.After(time.Second):
		t.Fatal("no failure notice")
	}

	f.agent.mu.Lock()
	f.agent.err = apierr.Wrap(errors.New("write_conflict: checkout /repo is owned by task t-9 (running); use a separate worktree"), "write_conflict", "仓库 /repo 正被任务 t-9 使用，请改用独立工作树")
	f.agent.mu.Unlock()
	if _, err := f.svc.RunNow(item.ID); err == nil {
		t.Fatal("start error not returned")
	}
	runs, _ = f.svc.Runs(item.ID, 10)
	if r := runs[0]; r.Error != "仓库 /repo 正被任务 t-9 使用，请改用独立工作树" || r.ErrorCode != "write_conflict" || r.ErrorDetail == "" {
		t.Fatalf("start failure = %+v", r)
	}
}
