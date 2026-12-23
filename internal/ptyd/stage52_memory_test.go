package ptyd

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"

	"loom/internal/procid"
)

func drainScreenEmuPool() {
	for screenEmuPool.Get() != nil {
	}
}

func drainScreenScratchPool() {
	for screenScratchPool.Get() != nil {
	}
}

func TestTrustObserverReusesScreenEmuPool(t *testing.T) {
	// Pin GC off across the sync.Pool reuse assertions so a background GC cycle
	// cannot clear the pool between release and re-acquire.
	prevGC := debug.SetGCPercent(-1)
	t.Cleanup(func() { debug.SetGCPercent(prevGC) })

	cwd := t.TempDir()
	meta, _ := json.Marshal(map[string]string{"run": "run-pool", "engine": "claude"})
	spec := &TrustSpec{Kind: "claude-trust", Run: "run-pool", Engine: "claude", Path: cwd}
	argv := []string{"/bin/argo", "_agent", "run-pool", "--", "claude"}

	// 1. Verify slot acquisition, slot.resize geometry tracking, and pool reuse
	// across launches. Loop to stay deterministic under -race (where sync.Pool.Put
	// intentionally drops 25% of puts).
	drainScreenEmuPool()
	reused := false
	seenSlots := map[*screenEmuSlot]bool{}
	for i := 0; i < 20; i++ {
		tr, err := newTrustObserver(spec, argv, meta, cwd, 80, 24)
		if err != nil {
			t.Fatal(err)
		}
		if tr.slot == nil || tr.emu == nil || tr.slot.emu != tr.emu {
			t.Fatalf("newTrustObserver did not acquire pooled slot: slot=%v emu=%v", tr.slot, tr.emu)
		}
		if seenSlots[tr.slot] {
			reused = true
		}
		seenSlots[tr.slot] = true
		if i == 0 {
			tr.mu.Lock()
			if dropped := tr.resizeLocked(100, 30); dropped != nil {
				tr.mu.Unlock()
				t.Fatalf("pre-stage resize unexpectedly finished trust: %v", dropped)
			}
			if tr.slot.maxCells != 3000 {
				tr.mu.Unlock()
				t.Fatalf("slot.resize did not record new geometry: maxCells=%d, want 3000", tr.slot.maxCells)
			}
			tr.mu.Unlock()
		}
		tr.close()
		tr.mu.Lock()
		if tr.slot != nil || tr.emu != nil || !tr.closed {
			tr.mu.Unlock()
			t.Fatalf("close() retained slot/emu: slot=%v emu=%v closed=%v", tr.slot, tr.emu, tr.closed)
		}
		tr.mu.Unlock()
	}
	if !reused {
		t.Fatal("expected trustObserver to reuse screenEmuPool slots across close() releases")
	}

	// 2. timeout() finishes and releases slot outside trust.mu back to pool.
	timeoutReused := false
	seenTimeout := map[*screenEmuSlot]bool{}
	for i := 0; i < 20; i++ {
		tr, err := newTrustObserver(spec, argv, meta, cwd, 80, 24)
		if err != nil {
			t.Fatal(err)
		}
		if seenTimeout[tr.slot] {
			timeoutReused = true
		}
		seenTimeout[tr.slot] = true
		tr.timeout()
		tr.mu.Lock()
		if tr.slot != nil || tr.emu != nil || !tr.closed {
			tr.mu.Unlock()
			t.Fatalf("timeout() retained slot/emu")
		}
		tr.mu.Unlock()
	}
	if !timeoutReused {
		t.Fatal("expected timeout() to return trustObserver slots to screenEmuPool")
	}

	// 3. resize() after trustWaitFocus releases slot outside trust.mu.
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer ptmx.Close()
	defer tty.Close()
	term := newTestTerminal(ptmx, Info{Alive: true, CWD: cwd, Cols: 80, Rows: 24, Command: argv}, 1024)
	resizeReused := false
	seenResize := map[*screenEmuSlot]bool{}
	for i := 0; i < 20; i++ {
		tr, err := newTrustObserver(spec, argv, meta, cwd, 80, 24)
		if err != nil {
			t.Fatal(err)
		}
		if seenResize[tr.slot] {
			resizeReused = true
		}
		seenResize[tr.slot] = true
		term.mu.Lock()
		term.meta.Cols, term.meta.Rows = 80, 24
		term.trust = tr
		term.mu.Unlock()
		tr.term = term
		tr.mu.Lock()
		tr.phase = trustWaitFocus
		tr.mu.Unlock()
		if err := term.resize(82, 24); err != nil {
			t.Fatal(err)
		}
		tr.mu.Lock()
		if tr.slot != nil || tr.emu != nil || !tr.closed {
			tr.mu.Unlock()
			t.Fatalf("post-stage resize retained slot/emu")
		}
		tr.mu.Unlock()
	}
	if !resizeReused {
		t.Fatal("expected post-stage resize() to return trustObserver slots to screenEmuPool")
	}

	// 4. observe() accepting composer releases slot outside trust.mu.
	observeReused := false
	seenObserve := map[*screenEmuSlot]bool{}
	for i := 0; i < 20; i++ {
		tr, err := newTrustObserver(spec, argv, meta, cwd, 80, 24)
		if err != nil {
			t.Fatal(err)
		}
		if seenObserve[tr.slot] {
			observeReused = true
		}
		seenObserve[tr.slot] = true
		tr.term = term
		tr.observe(term, []byte("auto mode on\r\n❯ "), 18)
		tr.mu.Lock()
		if tr.slot != nil || tr.emu != nil || tr.phase != trustAccepted {
			tr.mu.Unlock()
			t.Fatalf("composer accept did not finish and detach slot: slot=%v phase=%d", tr.slot, tr.phase)
		}
		tr.mu.Unlock()
	}
	if !observeReused {
		t.Fatal("expected observe() composer accept to return trustObserver slots to screenEmuPool")
	}

	// 5. Panicked emulator in observe() must be discarded, not returned to pool.
	drainScreenEmuPool()
	trPanic, err := newTrustObserver(spec, argv, meta, cwd, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	trPanic.term = term
	trPanic.emu.RegisterCsiHandler('z', func(ansi.Params) bool {
		panic("injected trust panic")
	})
	trPanic.observe(term, []byte("\x1b[z"), 3)
	if got := screenEmuPool.Get(); got != nil {
		t.Fatalf("panicked trustObserver slot was returned to pool: %p", got)
	}

	// 6. Oversized resize (> maxPooledScreenCells) must not be returned to pool.
	drainScreenEmuPool()
	trBig, err := newTrustObserver(spec, argv, meta, cwd, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	trBig.mu.Lock()
	_ = trBig.resizeLocked(300, 300) // 90,000 > 65,536
	trBig.mu.Unlock()
	trBig.close()
	if got := screenEmuPool.Get(); got != nil {
		t.Fatalf("oversized trustObserver slot was returned to pool: %p", got)
	}
}

func TestScreenScratchPoolReusesReplayBufferAndRespectsSizeCap(t *testing.T) {
	prevGC := debug.SetGCPercent(-1)
	t.Cleanup(func() { debug.SetGCPercent(prevGC) })

	// Verify size cap: buffers larger than ReplaySize are rejected on Put.
	drainScreenScratchPool()
	oversized := make([]byte, ReplaySize+1)
	putScreenScratchBuf(&oversized)
	if got := screenScratchPool.Get(); got != nil {
		t.Fatalf("oversized scratch buffer (%d > %d) was pooled", cap(*got.(*[]byte)), ReplaySize)
	}

	// Verify bounded buffers are pooled and reused across rebuilds (both vt and
	// non-vt paths) with parity against RenderScreen.
	line := []byte("\x1b[32mSTEP\x1b[0m build log payload 0123456789abcdef\r\n")
	payloadSize := min(ReplaySize, 256<<10)
	payload := make([]byte, 0, payloadSize)
	for len(payload)+len(line) <= payloadSize {
		payload = append(payload, line...)
	}

	for _, withVT := range []bool{false, true} {
		name := "no_vt"
		if withVT {
			name = "with_vt"
		}
		t.Run(name, func(t *testing.T) {
			term := &terminal{
				meta:   Info{Cols: 80, Rows: 24, Alive: true},
				replay: newRing(ReplaySize),
			}
			if withVT {
				term.vt = newVT()
				term.vt.Resize(80, 24)
			}
			t.Cleanup(term.resetScreen)

			term.replay.Write(payload)
			if withVT {
				term.vt.Feed(payload)
			}

			drainScreenScratchPool()
			first := term.screen()
			want := RenderScreen(payload, 80, 24)
			assertScreenEqual(t, name+"_first", first, want)

			// Loop rebuilds so reuse verification stays deterministic under -race
			// (where sync.Pool.Put intentionally drops 25% of puts).
			seenBackings := map[*byte]bool{}
			reusedBacking := false
			for iter := 0; iter < 24; iter++ {
				cols := 80 + (iter % 2)
				term.mu.Lock()
				term.meta.Cols = cols
				term.mu.Unlock()
				if withVT {
					term.vt.Resize(cols, 24)
				}
				sc := term.screen()
				if sc.Cols != cols {
					t.Fatalf("%s: rebuild cols = %d, want %d", name, sc.Cols, cols)
				}
				if bp, ok := screenScratchPool.Get().(*[]byte); ok && bp != nil {
					if cap(*bp) < len(payload) || cap(*bp) > ReplaySize {
						t.Fatalf("%s: pooled scratch cap = %d, want [%d, %d]", name, cap(*bp), len(payload), ReplaySize)
					}
					ptr := &(*bp)[:cap(*bp)][0]
					if seenBackings[ptr] {
						reusedBacking = true
					}
					seenBackings[ptr] = true
					putScreenScratchBuf(bp)
				}
			}
			if !reusedBacking {
				t.Fatalf("%s: expected screenScratchPool to reuse scratch backing array across rebuilds", name)
			}
		})
	}
}

func withIsolatedScreenEmuCache(t *testing.T, ttl time.Duration, nowFn func() time.Time) {
	t.Helper()
	screenEmuCache.mu.Lock()
	stopIdleSweepLocked()
	prevTTL := screenEmuCache.idleTTL
	prevNow := screenEmuCache.nowFn
	savedOrder := screenEmuCache.order
	screenEmuCache.order = nil
	screenEmuCache.idleTTL = ttl
	screenEmuCache.nowFn = nowFn
	screenEmuCache.mu.Unlock()
	t.Cleanup(func() {
		screenEmuCache.mu.Lock()
		stopIdleSweepLocked()
		clear(screenEmuCache.order)
		screenEmuCache.order = savedOrder
		screenEmuCache.idleTTL = prevTTL
		screenEmuCache.nowFn = prevNow
		if len(screenEmuCache.order) > 0 {
			armIdleSweepLocked(screenCacheNowLocked())
		}
		screenEmuCache.mu.Unlock()
	})
}

func TestScreenIdleEmulatorEvictionPreservesCachedSnapshot(t *testing.T) {
	// Subtest 1: deterministic virtual clock verifies the exact 2-minute TTL,
	// that exact cache hits do NOT extend lastFed, and that evicted terminals
	// continue serving cached st.screen in O(1) with zero rebuild.
	t.Run("deterministic_2m_ttl_and_zero_rebuild_hits", func(t *testing.T) {
		var clockMu sync.Mutex
		now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
		getNow := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		advance := func(d time.Duration) {
			clockMu.Lock()
			now = now.Add(d)
			clockMu.Unlock()
		}

		withIsolatedScreenEmuCache(t, 0, getNow) // defaultScreenEmuIdleTTL (2m)

		term := &terminal{
			meta:   Info{Cols: 60, Rows: 10, Alive: true},
			replay: newRing(ReplaySize),
		}
		t.Cleanup(term.resetScreen)

		term.replay.Write([]byte("idle-check\r\n❯ ready"))
		want := term.screen()

		term.screenState.mu.Lock()
		if term.screenState.emu == nil || !term.screenState.valid || !term.screenState.lastFed.Equal(getNow()) {
			term.screenState.mu.Unlock()
			t.Fatalf("initial screen state incomplete: emu=%v valid=%v lastFed=%v", term.screenState.emu != nil, term.screenState.valid, term.screenState.lastFed)
		}
		initialFed := term.screenState.lastFed
		initialEnd := term.screenState.end
		term.screenState.mu.Unlock()

		// Exact cache hit at +1m59s must keep emu and must NOT extend lastFed.
		advance(1*time.Minute + 59*time.Second)
		hit := term.screen()
		assertScreenEqual(t, "pre_ttl_hit", hit, want)
		term.screenState.mu.Lock()
		if term.screenState.emu == nil || !term.screenState.lastFed.Equal(initialFed) {
			term.screenState.mu.Unlock()
			t.Fatalf("pre-TTL exact hit changed emu/lastFed: emu=%v lastFed=%v want=%v", term.screenState.emu != nil, term.screenState.lastFed, initialFed)
		}
		term.screenState.mu.Unlock()

		// Reaching 2m00s without incremental updates releases st.emu while keeping
		// st.valid, st.end, st.cols, st.rows, and st.screen intact.
		advance(1 * time.Second)
		atTTL := term.screen()
		assertScreenEqual(t, "at_ttl_hit", atTTL, want)
		term.screenState.mu.Lock()
		if term.screenState.emu != nil || term.screenState.emuSlot != nil {
			term.screenState.mu.Unlock()
			t.Fatal("st.emu was not released after 2 minutes without incremental updates")
		}
		if !term.screenState.valid || term.screenState.end != initialEnd || term.screenState.cols != 60 || term.screenState.rows != 10 {
			term.screenState.mu.Unlock()
			t.Fatalf("cached metadata damaged on idle eviction: valid=%v end=%d cols=%d rows=%d",
				term.screenState.valid, term.screenState.end, term.screenState.cols, term.screenState.rows)
		}
		term.screenState.mu.Unlock()

		// Subsequent exact hits serve cached st.screen in O(1) with zero rebuild.
		advance(5 * time.Minute)
		laterHit := term.screen()
		assertScreenEqual(t, "post_evict_hit", laterHit, want)
		term.screenState.mu.Lock()
		if term.screenState.emu != nil || term.screenState.emuSlot != nil {
			term.screenState.mu.Unlock()
			t.Fatal("post-eviction exact cache hit needlessly reallocated emulator")
		}
		term.screenState.mu.Unlock()

		// New bytes arriving after eviction trigger a clean rebuild and fresh lastFed.
		term.replay.Write([]byte(" +new"))
		updated := term.screen()
		if !strings.Contains(strings.Join(updated.Lines, "\n"), "❯ ready +new") {
			t.Fatalf("post-eviction new output did not rebuild: %+v", updated.Lines)
		}
		term.screenState.mu.Lock()
		if term.screenState.emu == nil || !term.screenState.lastFed.Equal(getNow()) {
			term.screenState.mu.Unlock()
			t.Fatalf("post-eviction rebuild did not re-establish emulator/lastFed: emu=%v lastFed=%v", term.screenState.emu != nil, term.screenState.lastFed)
		}
		term.screenState.mu.Unlock()
	})

	// Subtest 2: background timer sweep releases st.emu even when no screen()
	// call ever arrives again, and clean reset stops the idle timer.
	t.Run("background_timer_eviction_and_clean_timer_stop", func(t *testing.T) {
		withIsolatedScreenEmuCache(t, 30*time.Millisecond, nil)

		term := &terminal{
			meta:   Info{Cols: 60, Rows: 10, Alive: true},
			replay: newRing(ReplaySize),
		}
		t.Cleanup(term.resetScreen)

		term.replay.Write([]byte("timer-sweep\r\n❯ idle"))
		want := term.screen()

		deadline := time.Now().Add(3 * time.Second)
		for {
			term.screenState.mu.Lock()
			evicted := term.screenState.emu == nil && term.screenState.emuSlot == nil
			term.screenState.mu.Unlock()
			if evicted {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("background idle sweep timer did not evict idle emulator")
			}
			time.Sleep(5 * time.Millisecond)
		}

		// Cached snapshot stays intact and serves O(1) hit without rebuilding emu.
		afterEvict := term.screen()
		assertScreenEqual(t, "after_timer_evict", afterEvict, want)
		term.screenState.mu.Lock()
		if term.screenState.emu != nil || !term.screenState.valid {
			term.screenState.mu.Unlock()
			t.Fatalf("unexpected state after timer eviction hit: emu=%v valid=%v", term.screenState.emu != nil, term.screenState.valid)
		}
		term.screenState.mu.Unlock()

		term.resetScreen()
		screenEmuCache.mu.Lock()
		remaining := len(screenEmuCache.order)
		timerActive := screenEmuCache.idleTimer != nil
		screenEmuCache.mu.Unlock()
		if remaining != 0 || timerActive {
			t.Fatalf("expected empty screenEmuCache and stopped idle timer, got remaining=%d timerActive=%v", remaining, timerActive)
		}
	})
}

func TestScreenIdleEvictionConcurrentRaceFreeAndCleanShutdown(t *testing.T) {
	withIsolatedScreenEmuCache(t, 10*time.Millisecond, nil)

	runtime.GC()
	before := runtime.NumGoroutine()

	const nTerms = 6
	terms := make([]*terminal, nTerms)
	for i := range terms {
		terms[i] = &terminal{
			meta:   Info{Cols: 40, Rows: 6, Alive: true},
			replay: newRing(ReplaySize),
		}
		terms[i].replay.Write([]byte(fmt.Sprintf("term-%d init", i)))
	}

	var writerWG, readerWG sync.WaitGroup
	stop := make(chan struct{})
	for i := range terms {
		term := terms[i]
		writerWG.Add(1)
		go func(idx int) {
			defer writerWG.Done()
			for step := 0; step < 30; step++ {
				if step%5 == 0 {
					term.replay.Write([]byte(fmt.Sprintf(" s%d", step)))
				}
				sc := term.screen()
				if len(sc.Lines) != 6 {
					t.Errorf("term %d rows = %d, want 6", idx, len(sc.Lines))
					return
				}
				time.Sleep(2 * time.Millisecond)
			}
		}(i)
	}
	for r := 0; r < 3; r++ {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				for _, term := range terms {
					_ = term.screen()
				}
				select {
				case <-stop:
					return
				default:
				}
			}
		}()
	}

	writerWG.Wait()
	close(stop)
	readerWG.Wait()
	for _, term := range terms {
		term.resetScreen()
	}

	runtime.GC()
	time.Sleep(25 * time.Millisecond)
	after := runtime.NumGoroutine()
	if after > before+4 {
		t.Fatalf("goroutines leaked after concurrent idle eviction: before=%d after=%d", before, after)
	}
}

func TestWalkAncestorsAndAgentMetaCache(t *testing.T) {
	// Spawn shell -> sleep grandchild so we have a real 2-hop process lineage.
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	cmd := exec.Command("/bin/sh", "-c", fmt.Sprintf("sleep 30 & echo $! > %q; wait", pidFile))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if b, err := os.ReadFile(pidFile); err == nil {
			if gp, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && gp > 1 {
				if p, err := os.FindProcess(gp); err == nil {
					_ = p.Kill()
				}
			}
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	var grandPID int
	deadline := time.Now().Add(3 * time.Second)
	for {
		if b, err := os.ReadFile(pidFile); err == nil {
			if gp, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && gp > 1 {
				if _, ok := procid.StatMeta(gp); ok {
					grandPID = gp
					break
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for grandchild process")
		}
		time.Sleep(10 * time.Millisecond)
	}

	shellPID := cmd.Process.Pid
	shellStart := procid.Start(shellPID)
	selfPID := os.Getpid()
	selfStart := procid.Start(selfPID)

	chain := walkAncestors(grandPID)
	if !chain.contains(shellPID, shellStart) || !isDescendantOf(grandPID, shellPID, shellStart) {
		t.Fatalf("grandchild %d not recognized as descendant of shell %d", grandPID, shellPID)
	}
	if !chain.contains(selfPID, selfStart) || !isDescendantOf(grandPID, selfPID, selfStart) {
		t.Fatalf("grandchild %d not recognized as descendant of test process %d", grandPID, selfPID)
	}
	if chain.contains(shellPID, "wrong-start") || isDescendantOf(grandPID, shellPID, "wrong-start") {
		t.Fatal("wrong ancestor start token unexpectedly matched")
	}
	if chain.contains(grandPID, "") || isDescendantOf(grandPID, grandPID, "") {
		t.Fatal("process unexpectedly matched itself as strict ancestor")
	}
	if chain.contains(1, "") || chain.contains(0, "") || isDescendantOf(0, selfPID, "") {
		t.Fatal("invalid PID unexpectedly matched")
	}

	// Verify agentIdentityLocked and endedAgentRunLocked cache parsed runs with
	// zero allocations on repeated hits and immediate invalidation on changes.
	term := &terminal{
		meta: Info{
			ID:         "t-cache",
			Agent:      json.RawMessage(`{"run":"run-1","launch":"launch-1","engine":"claude"}`),
			EndedAgent: json.RawMessage(`{"run":"run-0","launch":"launch-0","engine":"codex"}`),
		},
	}
	term.mu.Lock()
	run, launch := term.agentIdentityLocked()
	ended := term.endedAgentRunLocked()
	if run != "run-1" || launch != "launch-1" || ended != "run-0" {
		term.mu.Unlock()
		t.Fatalf("initial cached identity = (%q, %q, %q), want (run-1, launch-1, run-0)", run, launch, ended)
	}
	allocs := testing.AllocsPerRun(100, func() {
		r, l := term.agentIdentityLocked()
		e := term.endedAgentRunLocked()
		if r != "run-1" || l != "launch-1" || e != "run-0" {
			t.Fatalf("unexpected cached identity: %q %q %q", r, l, e)
		}
	})
	if allocs != 0 {
		term.mu.Unlock()
		t.Fatalf("cached agentIdentityLocked/endedAgentRunLocked allocated %.2f times/op, want 0", allocs)
	}

	// Mutating meta.Agent and meta.EndedAgent invalidates the cache immediately.
	term.meta.EndedAgent = term.meta.Agent
	term.meta.Agent = json.RawMessage(`{"run":"run-2","launch":"launch-2"}`)
	run, launch = term.agentIdentityLocked()
	ended = term.endedAgentRunLocked()
	if run != "run-2" || launch != "launch-2" || ended != "run-1" {
		term.mu.Unlock()
		t.Fatalf("updated cached identity = (%q, %q, %q), want (run-2, launch-2, run-1)", run, launch, ended)
	}

	// Invalid JSON and nil clear cache cleanly.
	term.meta.Agent = json.RawMessage(`not-json`)
	if r, l := term.agentIdentityLocked(); r != "" || l != "" {
		term.mu.Unlock()
		t.Fatalf("invalid JSON returned (%q, %q), want empty", r, l)
	}
	term.meta.Agent = nil
	term.meta.EndedAgent = nil
	if r, l := term.agentIdentityLocked(); r != "" || l != "" {
		term.mu.Unlock()
		t.Fatalf("nil Agent returned (%q, %q), want empty", r, l)
	}
	if e := term.endedAgentRunLocked(); e != "" {
		term.mu.Unlock()
		t.Fatalf("nil EndedAgent returned %q, want empty", e)
	}
	term.mu.Unlock()
}
