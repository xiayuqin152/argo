package server

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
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

func TestServerCloseCancelsAndJoinsLinkedWorktrees(t *testing.T) {
	if isolate(t) {
		return
	}

	t.Run("timers armed without StartLinkedWorktrees stop and post-close calls arm nothing", func(t *testing.T) {
		e := newEnv(t)
		// Deliberately do NOT call e.s.StartLinkedWorktrees().
		l := e.s.linked
		l.activityDelay = 80 * time.Millisecond
		var listCalls atomic.Int32
		l.listFn = func(ctx context.Context, common string) (*linkedRepo, error) {
			listCalls.Add(1)
			return &linkedRepo{}, nil
		}
		const common = "/repo/.git"
		const root = "/repo/wt"
		l.mu.Lock()
		l.repos[common] = &linkedRepo{}
		l.byPath[root] = common
		l.mu.Unlock()

		// Arm timers before Close.
		l.touch(root)
		l.filesChanged(root)
		l.mu.Lock()
		armed := len(l.activity)
		l.mu.Unlock()
		if armed != 1 {
			t.Fatalf("expected 1 armed timer before Close, got %d", armed)
		}

		if err := e.s.Close(); err != nil {
			t.Fatal(err)
		}

		// All timers must be stopped and cleared immediately by Close().
		l.mu.Lock()
		left := len(l.activity)
		closed := l.closed
		l.mu.Unlock()
		if !closed || left != 0 {
			t.Fatalf("after Close: closed=%v pending timers=%d, want true/0", closed, left)
		}

		// Post-close touch/filesChanged/refresh/removed must arm no timers and run no git calls.
		l.touch(root)
		l.filesChanged(root)
		l.refresh(common)
		l.removed(root)
		l.mu.Lock()
		postLeft := len(l.activity)
		l.mu.Unlock()
		if postLeft != 0 {
			t.Fatalf("post-close calls armed %d timer(s)", postLeft)
		}

		time.Sleep(150 * time.Millisecond)
		if listCalls.Load() != 0 {
			t.Fatalf("stopped timer or post-close call invoked listFn %d times", listCalls.Load())
		}
	})

	t.Run("in-flight relist and refresh cancel via l.ctx and join before Server.Close returns", func(t *testing.T) {
		for _, mode := range []string{"relist", "refresh"} {
			t.Run(mode, func(t *testing.T) {
				e := newEnv(t)
				l := e.s.linked
				l.activityDelay = 5 * time.Millisecond

				const common = "/repo-inflight/.git"
				const root = "/repo-inflight/wt"
				l.mu.Lock()
				l.repos[common] = &linkedRepo{}
				l.byPath[root] = common
				l.mu.Unlock()

				entered := make(chan struct{})
				var canceled atomic.Bool
				var finished atomic.Bool
				l.listFn = func(ctx context.Context, _ string) (*linkedRepo, error) {
					select {
					case <-entered:
					default:
						close(entered)
					}
					<-ctx.Done()
					canceled.Store(true)
					// Slight delay after cancel to prove Close() actually waits for wg.Done()!
					time.Sleep(25 * time.Millisecond)
					finished.Store(true)
					return nil, ctx.Err()
				}

				var refreshWG sync.WaitGroup
				if mode == "relist" {
					l.touch(root)
				} else {
					refreshWG.Add(1)
					go func() {
						defer refreshWG.Done()
						l.refresh(common)
					}()
				}

				select {
				case <-entered:
				case <-time.After(2 * time.Second):
					t.Fatalf("%s never entered listFn", mode)
				}

				// Concurrently poke touch/filesChanged/refresh around Close() to stress -race.
				var pokeWG sync.WaitGroup
				for range 4 {
					pokeWG.Add(1)
					go func() {
						defer pokeWG.Done()
						l.touch(root)
						l.filesChanged(root)
						l.refresh(common)
					}()
				}

				if err := e.s.Close(); err != nil {
					t.Fatal(err)
				}
				// Close() MUST have cancelled l.ctx AND waited until listFn finished!
				if !canceled.Load() || !finished.Load() {
					t.Fatalf("%s did not cancel and join before Close returned: canceled=%v finished=%v", mode, canceled.Load(), finished.Load())
				}
				pokeWG.Wait()
				refreshWG.Wait()

				l.mu.Lock()
				left := len(l.activity)
				l.mu.Unlock()
				if left != 0 {
					t.Fatalf("post-close activity map not empty: %d", left)
				}
			})
		}
	})
}
