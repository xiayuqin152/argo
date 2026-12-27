package providers

import (
	"context"
	"testing"
	"time"
)

func TestLoadTaskLimitsUpstreamDefaultsAndValidation(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	limits, err := LoadTaskLimits()
	if err != nil || limits.Upstream || limits.UpstreamErrors != DefaultUpstreamErrors || limits.UpstreamSessions != DefaultUpstreamSessions || limits.UpstreamHold != DefaultUpstreamHold {
		t.Fatalf("defaults: %+v %v", limits, err)
	}
	writeTaskConfig(t, `{"tasks":{"upstream":true,"upstreamErrors":8,"upstreamSessions":4,"upstreamHold":"15m"}}`)
	limits, err = LoadTaskLimits()
	if err != nil || !limits.Upstream || limits.UpstreamErrors != 8 || limits.UpstreamSessions != 4 || limits.UpstreamHold.Minutes() != 15 {
		t.Fatalf("configured: %+v %v", limits, err)
	}
	for _, bad := range []string{
		`{"tasks":{"upstreamErrors":0}}`,
		`{"tasks":{"upstreamSessions":-1}}`,
		`{"tasks":{"upstreamHold":"0s"}}`,
		`{"tasks":{"upstreamHold":"soon"}}`,
	} {
		writeTaskConfig(t, bad)
		if _, err := LoadTaskLimits(); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestUpstreamQueueWakerKeepsScheduledRetry(t *testing.T) {
	taskTestEnvironment(t)
	writeTaskFixture(t, TaskMeta{ID: "upstream-queued", CLI: "fake-cc", Engine: "claude", Status: TaskQueued, QueueReason: QueueUpstream, QueueMessage: "上游异常，暂缓 2 秒", Created: time.Now()}, "prompt")
	if got := timeHeldRecorded(); got == nil || got.ID != "upstream-queued" {
		t.Fatalf("upstream hold was not kept for the waker: %+v", got)
	}
	old := upstreamGate
	t.Cleanup(func() { upstreamGate = old })
	retry := time.Now().Add(2 * time.Second)
	upstreamGate = func() (UpstreamGate, error) {
		return UpstreamGate{Allowed: false, Mode: UpstreamHold, Reason: "上游异常，暂缓 2 秒", RetryAt: retry}, nil
	}
	a := admission{limits: TaskLimits{Upstream: true}}
	if at := timedHold(TaskMeta{}, QueueUpstream, &a); !at.Equal(retry) {
		t.Fatalf("upstream retry at %v, want %v", at, retry)
	}
}

func TestAdmissionUsesUpstreamHoldAndRecoveryLimit(t *testing.T) {
	old := upstreamGate
	t.Cleanup(func() { upstreamGate = old })
	called := 0
	gate := UpstreamGate{Allowed: false, Mode: UpstreamHold, Limit: 0, Reason: "上游异常，暂缓 10 分钟"}
	upstreamGate = func() (UpstreamGate, error) {
		called++
		return gate, nil
	}
	task := TaskMeta{CLI: "fake-cc", Engine: "claude"}

	// When Upstream is disabled in authoritative limits, upstreamStatus must
	// short-circuit without calling upstreamGate.
	off := admission{limits: TaskLimits{Total: 10, Upstream: false}}
	if reason, _, err := off.hold(context.Background(), nil, task); reason != "" || err != nil {
		t.Fatalf("upstream disabled hold: %q %v", reason, err)
	}
	if called != 0 {
		t.Fatalf("upstreamGate called %d times while limits.Upstream=false, want 0", called)
	}

	a := admission{limits: TaskLimits{Total: 10, Upstream: true}}
	if reason, message, err := a.hold(context.Background(), nil, task); reason != QueueUpstream || message != gate.Reason || err != nil {
		t.Fatalf("hold: %q %q %v", reason, message, err)
	}

	gate = UpstreamGate{Allowed: true, Mode: UpstreamRecovery, Limit: 1, Reason: "上游恢复中，后台任务限 1 个并发"}
	a = admission{limits: TaskLimits{Total: 10, Upstream: true}}
	if reason, _, err := a.hold(context.Background(), []TaskMeta{task}, task); reason != QueueUpstream || err != nil {
		t.Fatalf("recovery with active task: %q %v", reason, err)
	}
	a = admission{limits: TaskLimits{Total: 10, Upstream: true}}
	if reason, _, err := a.hold(context.Background(), nil, task); reason != "" || err != nil {
		t.Fatalf("recovery with a free slot: %q %v", reason, err)
	}

	gate = UpstreamGate{Allowed: true, Mode: UpstreamOpen, Limit: 1}
	a.admitted() // drops the cached recovery decision
	if reason, _, err := a.hold(context.Background(), nil, task); reason != "" || err != nil {
		t.Fatalf("open: %q %v", reason, err)
	}
}
