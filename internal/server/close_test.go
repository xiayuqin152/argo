package server

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"
)

// goroutinesIn lists the stacks of live goroutines that mention any of marks.
func goroutinesIn(marks ...string) []string {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	var found []string
	for _, g := range strings.Split(string(buf), "\n\n") {
		for _, m := range marks {
			if strings.Contains(g, m) {
				found = append(found, g)
				break
			}
		}
	}
	return found
}

// 审计（测试稳定性）：Server.Close 返回之后，它启动的 poller、队列投递循环、
// 订阅 goroutine 一个都不能还在跑，否则它们会读到下一个测试的状态。
// poll 间隔取 1ms，使 poller 在 Close 时几乎总在一轮迭代中间。
func TestServerCloseJoinsItsBackgroundGoroutines(t *testing.T) {
	if isolate(t) {
		return
	}
	marks := []string{"(*agentHub).poll", "(*queueHub).start", "SubscribeAgentSnapshots", "(*Server).OnAgentState"}
	for i := 0; i < 15; i++ {
		e := newEnvWith(t, Timing{PollEvery: time.Millisecond, QueueEvery: time.Millisecond, LoadEvery: time.Millisecond})
		ctx, cancel := context.WithCancel(context.Background())
		if _, err := e.s.SubscribeAgentSnapshots(ctx); err != nil {
			t.Fatal(err)
		}
		stop := e.s.OnAgentState(func(ws, run, state string, _ time.Time) {})
		for deadline := time.Now().Add(3 * time.Second); len(goroutinesIn("(*agentHub).poll")) == 0; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the agent poll never started")
			}
		}
		if err := e.s.Close(); err != nil {
			t.Fatal(err)
		}
		if left := goroutinesIn(marks...); len(left) > 0 {
			t.Fatalf("round %d: %d background goroutines survived Server.Close:\n%s", i, len(left), strings.Join(left, "\n\n"))
		}
		// A second Close is harmless and a later subscribe starts nothing.
		if err := e.s.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.SubscribeAgentSnapshots(ctx); err == nil {
			t.Fatal("a closed Server accepted a subscription")
		}
		stop()
		cancel()
		if left := goroutinesIn(marks...); len(left) > 0 {
			t.Fatalf("round %d: goroutines after late subscribe:\n%s", i, strings.Join(left, "\n\n"))
		}
	}
}

// Auto-continue retry timers run their callback as a Server goroutine: one
// that fires after Close must not touch the closed Server.
func TestContinueRetryAfterCloseDoesNotRun(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	e.s.StartAutoContinue()
	if err := e.s.Close(); err != nil {
		t.Fatal(err)
	}
	ran := make(chan struct{}, 1)
	e.s.continues.after(time.Millisecond, func() { ran <- struct{}{} })
	select {
	case <-ran:
		t.Fatal("a retry timer ran after Server.Close")
	case <-time.After(100 * time.Millisecond):
	}
}
