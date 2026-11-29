package usagestats

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

type scanObservation struct {
	phase scanPhase
	gen   *scanGeneration
}
type scanBarrier struct {
	entered, release       chan struct{}
	enterOnce, releaseOnce sync.Once
}

func (b *scanBarrier) open() { b.releaseOnce.Do(func() { close(b.release) }) }

type scanCall struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// Each fixture owns every barrier and call from construction until Cleanup.
// The observer only pauses lifecycle boundaries; cancellation still returns
// through the real scanner, including its production state cleanup.
type gateScanHarness struct {
	t           *testing.T
	svc         *Service
	claude      string
	events      chan scanObservation
	mu          sync.Mutex
	calls       []*scanCall
	barriers    []*scanBarrier
	pauses      map[scanPhase]*scanBarrier
	counts      map[scanPhase]int
	owner       *scanBarrier
	cleanupOnce sync.Once
}

func newGateScanHarness(t *testing.T, config string) *gateScanHarness {
	t.Helper()
	h := &gateScanHarness{t: t, events: make(chan scanObservation, 32), pauses: map[scanPhase]*scanBarrier{}, counts: map[scanPhase]int{}}
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	writeFile(t, filepath.Join(base, "config", "loom", "config.json"), config)
	h.claude = filepath.Join(base, "claude")
	if err := os.MkdirAll(h.claude, 0700); err != nil {
		t.Fatal(err)
	}
	svc, err := New(Options{StateFile: filepath.Join(base, "usage.json"), UserHome: base, Location: fixedNow().Location(), Now: fixedNow, Homes: []Home{{Path: h.claude, Engine: "claude", Label: "Claude Code"}}})
	if err != nil {
		t.Fatal(err)
	}
	h.svc = svc
	svc.scanObserve = h.observe
	h.owner = h.pause(scanClaimed)
	// Registered after TempDir/Setenv, so calls join before fixture paths and
	// process environment are restored. No goroutine starts during construction.
	t.Cleanup(h.cleanup)
	return h
}

func (h *gateScanHarness) pause(phase scanPhase) *scanBarrier {
	b := &scanBarrier{entered: make(chan struct{}), release: make(chan struct{})}
	h.mu.Lock()
	h.pauses[phase] = b
	h.barriers = append(h.barriers, b)
	h.mu.Unlock()
	return b
}

func (h *gateScanHarness) observe(ctx context.Context, phase scanPhase, gen *scanGeneration) {
	h.mu.Lock()
	b := h.pauses[phase]
	h.counts[phase]++
	h.mu.Unlock()
	select {
	case h.events <- scanObservation{phase, gen}:
	default:
		select {
		case h.events <- scanObservation{phase, gen}:
		case <-ctx.Done():
		}
	}
	if b != nil {
		b.enterOnce.Do(func() { close(b.entered) })
		select {
		case <-b.release:
		case <-ctx.Done():
		}
	}
}

func (h *gateScanHarness) start(ctx context.Context, run func(context.Context) error) <-chan error {
	ctx, cancel := context.WithCancel(ctx)
	call := &scanCall{cancel: cancel, done: make(chan struct{})}
	h.mu.Lock()
	h.calls = append(h.calls, call)
	h.mu.Unlock()
	result := make(chan error, 1)
	go func() { defer close(call.done); defer cancel(); result <- run(ctx) }()
	return result
}
func (h *gateScanHarness) startScan(ctx context.Context) <-chan error {
	return h.start(ctx, h.svc.Scan)
}
func (h *gateScanHarness) startUI(ctx context.Context) <-chan error {
	return h.start(ctx, func(ctx context.Context) error { h.svc.EnsureFresh(ctx); return nil })
}
func (h *gateScanHarness) startGate(ctx context.Context) <-chan error {
	return h.start(ctx, func(ctx context.Context) error { _, err := h.svc.gate(ctx); return err })
}
func (h *gateScanHarness) waitEntered() { h.waitSignal(h.owner.entered, "scan owner was not claimed") }
func (h *gateScanHarness) waitSignal(done <-chan struct{}, message string) {
	h.t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		h.t.Fatal(message)
	}
}
func (h *gateScanHarness) result(done <-chan error) error {
	h.t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		h.t.Fatal("fixture call did not return")
		return nil
	}
}
func (h *gateScanHarness) next(phase scanPhase) *scanGeneration {
	h.t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case event := <-h.events:
			if event.phase == phase {
				return event.gen
			}
		case <-deadline.C:
			h.t.Fatalf("no %s lifecycle handshake", phase)
			return nil
		}
	}
}
func (h *gateScanHarness) cleanup() {
	h.cleanupOnce.Do(func() {
		h.mu.Lock()
		calls := append([]*scanCall(nil), h.calls...)
		barriers := append([]*scanBarrier(nil), h.barriers...)
		h.mu.Unlock()
		for _, call := range calls {
			call.cancel()
		}
		for _, b := range barriers {
			b.open()
		}
		for i, call := range calls {
			select {
			case <-call.done:
			case <-time.After(5 * time.Second):
				h.t.Errorf("fixture call %d did not join during cleanup", i)
			}
		}
	})
}

func writeThresholdErrors(t *testing.T, claude string, at time.Time) {
	for _, sid := range []string{"aaaaaaaa-0000-0000-0000-0000000000b1", "aaaaaaaa-0000-0000-0000-0000000000b2", "aaaaaaaa-0000-0000-0000-0000000000b3"} {
		writeFile(t, filepath.Join(claude, "projects", "-w", sid+".jsonl"), claudeUpstreamError("msg-"+sid+"-a", at.Format(time.RFC3339), "vendor/model-a", "503 no eligible upstream account")+claudeUpstreamError("msg-"+sid+"-b", at.Format(time.RFC3339), "vendor/model-a", "503 no eligible upstream account"))
	}
}

const optInGateConfig = `{"tasks":{"upstream":true,"upstreamErrors":5,"upstreamSessions":3,"upstreamHold":"10m"}}`

// The observer sits exactly after owner acquisition. In the old implementation
// Scan had taken scanMu here but had not installed its generation yet.
func TestGateBindsToInFlightGenerationAcrossInterleave(t *testing.T) {
	for _, failed := range []bool{false, true} {
		name := "previous-success"
		if failed {
			name = "previous-cancelled"
		}
		t.Run(name, func(t *testing.T) {
			h := newGateScanHarness(t, optInGateConfig)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			seed := h.startScan(ctx)
			h.waitEntered()
			if failed {
				cancel()
			}
			h.owner.open()
			err := h.result(seed)
			if failed && !errors.Is(err, context.Canceled) {
				t.Fatalf("seed cancellation: %v", err)
			}
			if !failed && err != nil {
				t.Fatal(err)
			}
			previous := h.next(scanClaimed)
			if previous == nil { // The baseline hook precedes generation install.
				h.svc.mu.RLock()
				previous = h.svc.scanRun
				h.svc.mu.RUnlock()
			}
			// A real zone change invalidates the published map and marks UI rebuilding.
			h.svc.SetLocation("UTC", time.UTC)
			writeThresholdErrors(t, h.claude, fixedNow().Add(-time.Minute))
			h.owner = h.pause(scanClaimed)
			scanDone := h.startScan(context.Background())
			h.waitEntered()
			waiterCtx, cancelWaiter := context.WithCancel(context.Background())
			waiter := h.startGate(waiterCtx)
			bound := h.next(scanWaiting)
			if bound == nil || bound == previous {
				t.Fatal("waiter bound to completed previous generation during owner registration")
			}
			cancelWaiter()
			if err := h.result(waiter); !errors.Is(err, context.Canceled) {
				t.Fatalf("registration wait cancellation: %v", err)
			}
			h.mu.Lock()
			waits := h.counts[scanWaiting]
			h.mu.Unlock()
			if waits != 1 {
				t.Fatalf("registration waiter busy-spun: %d waits, want 1", waits)
			}
			next := h.startGate(context.Background())
			if gen := h.next(scanWaiting); gen != bound {
				t.Fatal("waiters selected different owner generations")
			}
			h.owner.open()
			if err := h.result(scanDone); err != nil {
				t.Fatal(err)
			}
			select {
			case <-bound.done:
			default:
				t.Fatal("owner completed without closing its generation")
			}
			if err := h.result(next); err != nil {
				t.Fatalf("new owner inherited old error: %v", err)
			}
			g, err := h.svc.Gate()
			if err != nil || g.Mode != providers.UpstreamHold || g.Burst == nil || g.Burst.Sessions != 3 {
				t.Fatalf("published gate: %+v %v", g, err)
			}
		})
	}
}

func TestGateWaitsOnScanStartedByUIEnsureFresh(t *testing.T) {
	for _, cancelScan := range []bool{false, true} {
		name := "success"
		if cancelScan {
			name = "cancelled"
		}
		t.Run(name, func(t *testing.T) {
			h := newGateScanHarness(t, optInGateConfig)
			writeThresholdErrors(t, h.claude, fixedNow().Add(-time.Minute))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ui := h.startUI(ctx)
			h.waitEntered()
			gate := h.startGate(context.Background())
			h.next(scanWaiting)
			// An additional UI read must return while the owner is paused.
			if err := h.result(h.startUI(context.Background())); err != nil {
				t.Fatal(err)
			}
			if cancelScan {
				cancel()
			}
			h.owner.open()
			h.result(ui)
			err := h.result(gate)
			if cancelScan {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("gate must inherit UI cancellation, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if h.svc.scanInFlight() {
				t.Fatal("terminal scan left UI scanning=true")
			}
		})
	}
}

func TestTwoGatesPropagateSameFailedGeneration(t *testing.T) {
	h := newGateScanHarness(t, optInGateConfig)
	writeThresholdErrors(t, h.claude, fixedNow().Add(-time.Minute))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	scan := h.startScan(ctx)
	h.waitEntered()
	results := h.pause(scanWaited)
	first := h.startGate(context.Background())
	g1 := h.next(scanWaiting)
	second := h.startGate(context.Background())
	if h.next(scanWaiting) != g1 {
		t.Fatal("two waiters did not capture the same generation")
	}
	cancel()
	h.owner.open()
	if err := h.result(scan); !errors.Is(err, context.Canceled) {
		t.Fatalf("scan: %v", err)
	}
	h.waitSignal(results.entered, "waiter did not reach completed-generation barrier")
	// The old waiters have not read their result. Start and finish G2 first.
	h.owner = h.pause(scanClaimed)
	next := h.startScan(context.Background())
	h.waitEntered()
	h.owner.open()
	if err := h.result(next); err != nil {
		t.Fatal(err)
	}
	results.open()
	for i, result := range []<-chan error{first, second} {
		if err := h.result(result); !errors.Is(err, context.Canceled) {
			t.Fatalf("waiter %d lost G1 error after G2: %v", i, err)
		}
	}
	if g, err := h.svc.Gate(); err != nil || g.Mode != providers.UpstreamHold {
		t.Fatalf("G2 gate: %+v %v", g, err)
	}
}

func TestGateReusesFreshSnapshotWithoutAnotherScan(t *testing.T) {
	h := newGateScanHarness(t, optInGateConfig)
	h.owner.open()
	if err := h.result(h.startScan(context.Background())); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	before := h.counts[scanClaimed]
	h.mu.Unlock()
	if _, err := h.svc.Gate(); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	after := h.counts[scanClaimed]
	h.mu.Unlock()
	if before != after {
		t.Fatal("fresh gate started another scan")
	}
}
func TestGateDefaultOffDoesNotScanOrWait(t *testing.T) {
	h := newGateScanHarness(t, `{}`)
	if g, err := h.svc.Gate(); err != nil || !g.Allowed || g.Mode != providers.UpstreamOpen {
		t.Fatalf("default-off: %+v %v", g, err)
	}
	h.mu.Lock()
	count := h.counts[scanClaimed] + h.counts[scanWaiting]
	h.mu.Unlock()
	if count != 0 {
		t.Fatal("default-off scanned or waited")
	}
}
func TestGateWaitCancellationReturnsContextError(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		name := "admission"
		if explicit {
			name = "explicit-scan"
		}
		t.Run(name, func(t *testing.T) {
			h := newGateScanHarness(t, optInGateConfig)
			scan := h.startScan(context.Background())
			h.waitEntered()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			start := h.startGate
			if explicit {
				start = h.startScan
			}
			waiter := start(ctx)
			h.next(scanWaiting)
			cancel()
			if err := h.result(waiter); !errors.Is(err, context.Canceled) {
				t.Fatalf("wait cancellation: %v", err)
			}
			h.owner.open()
			if err := h.result(scan); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestScanCancelledStartupClearsScanning(t *testing.T) {
	h := newGateScanHarness(t, optInGateConfig)
	h.owner.open()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	t.Cleanup(h.svc.Close)
	h.svc.Start(ctx)
	h.svc.Close()
	if h.svc.scanInFlight() {
		t.Fatal("cancelled startup left UI scanning=true without an owner")
	}
}
func TestGateScanHarnessCleanupIsLocal(t *testing.T) {
	first := newGateScanHarness(t, optInGateConfig)
	second := newGateScanHarness(t, optInGateConfig)
	a := first.startScan(context.Background())
	first.waitEntered()
	b := second.startScan(context.Background())
	second.waitEntered()
	first.cleanup()
	first.cleanup()
	if err := first.result(a); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled owned scan: %v", err)
	}
	select {
	case err := <-b:
		t.Fatalf("cleanup stopped unrelated fixture: %v", err)
	default:
	}
	second.owner.open()
	if err := second.result(b); err != nil {
		t.Fatal(err)
	}
}
