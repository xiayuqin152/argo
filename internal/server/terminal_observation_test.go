package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/procid"
	"loom/internal/ptyd"
)

func TestTerminalObservations(t *testing.T) {
	t.Parallel()
	now := time.Now()
	base := ptyd.Info{ID: "t", PID: 1, InputAt: now, OutputAt: now}
	for _, tc := range []struct {
		name   string
		change func(*ptyd.Info)
	}{
		{"input", func(i *ptyd.Info) { i.InputAt = now.Add(time.Second) }},
		{"output", func(i *ptyd.Info) { i.OutputAt = now.Add(time.Second) }},
		{"terminal process", func(i *ptyd.Info) { i.PID++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c terminalObservations
			calls := 0
			load := func(pid int) []providers.ForegroundProcess {
				calls++
				return []providers.ForegroundProcess{{PID: pid, Name: "claude"}}
			}
			c.foreground(base, load)
			c.foreground(base, load)
			if calls != 1 {
				t.Fatalf("quiet terminal rescanned: %d calls", calls)
			}
			changed := base
			tc.change(&changed)
			c.foreground(changed, load)
			if calls != 2 {
				t.Fatalf("changed terminal not rescanned: %d calls", calls)
			}
		})
	}
	t.Run("silent job periodic recheck", func(t *testing.T) {
		var c terminalObservations
		calls := 0
		load := func(int) []providers.ForegroundProcess { calls++; return []providers.ForegroundProcess{{Name: "sh"}} }
		c.foreground(base, load)
		c.entry(base.ID).checked = now.Add(-quietProcessCheck)
		c.foreground(base, load)
		if calls != 2 {
			t.Fatalf("silent job was never rechecked: %d calls", calls)
		}
	})
	t.Run("quiet process exit invalidates immediately", func(t *testing.T) {
		cmd := exec.Command("sleep", "60")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				cmd.Process.Kill()
				cmd.Wait()
			}
		})
		start := providers.ProcessStart(cmd.Process.Pid)
		if start == "" {
			t.Fatal("could not read owned process start")
		}
		var c terminalObservations
		calls := 0
		load := func(int) []providers.ForegroundProcess {
			calls++
			return []providers.ForegroundProcess{{PID: cmd.Process.Pid, Name: "claude", Start: start}}
		}
		c.foreground(base, load)
		cmd.Process.Kill()
		cmd.Wait()
		c.foreground(base, load)
		if calls != 2 {
			t.Fatal("an exited process retained its cached identity")
		}
	})
	t.Run("unreadable tree is retried", func(t *testing.T) {
		var c terminalObservations
		calls := 0
		load := func(int) []providers.ForegroundProcess { calls++; return nil }
		c.foreground(base, load)
		c.foreground(base, load)
		if calls != 2 {
			t.Fatal("unreadable process tree was cached as a result")
		}
	})
	t.Run("closed terminals release observations", func(t *testing.T) {
		var c terminalObservations
		c.entry("a")
		c.entry("b")
		c.keep(map[string]bool{"a": true, "b": false})
		if len(c.terms) != 1 || c.terms["a"] == nil {
			t.Fatal("exit/list pruning retained a closed terminal")
		}
		c.remove("a")
		if len(c.terms) != 0 {
			t.Fatal("explicit deletion retained an observation")
		}
	})
}

func TestManualScreen(t *testing.T) {
	if isolate(t) {
		return
	}
	now := time.Now()
	base := ptyd.Info{ID: "t", PID: 1, Cols: 80, Rows: 24, InputAt: now, OutputAt: now}
	for _, tc := range []struct {
		name   string
		change func(*ptyd.Info)
	}{
		{"input", func(i *ptyd.Info) { i.InputAt = now.Add(time.Second) }},
		{"output", func(i *ptyd.Info) { i.OutputAt = now.Add(time.Second) }},
		{"cols", func(i *ptyd.Info) { i.Cols++ }},
		{"rows", func(i *ptyd.Info) { i.Rows++ }},
		{"process", func(i *ptyd.Info) { i.PID++ }},
		{"another terminal", func(i *ptyd.Info) { i.ID = "another" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := resumeScreen
			defer func() { resumeScreen = old }()
			var calls atomic.Int32
			resumeScreen = func(*Server, string) (ptyd.Screen, error) { calls.Add(1); return ptyd.Screen{}, nil }
			s := new(Server)
			s.manualScreen(base)
			s.manualScreen(base)
			if calls.Load() != 1 {
				t.Fatal("unchanged screen was rebuilt")
			}
			info := base
			tc.change(&info)
			s.manualScreen(info)
			if calls.Load() != 2 {
				t.Fatal("changed screen was not rebuilt")
			}
		})
	}
	t.Run("concurrent display readers share a screen", func(t *testing.T) {
		old := resumeScreen
		defer func() { resumeScreen = old }()
		var calls atomic.Int32
		resumeScreen = func(*Server, string) (ptyd.Screen, error) {
			calls.Add(1)
			return ptyd.Screen{Lines: []string{"screen"}}, nil
		}
		s := new(Server)
		var wg sync.WaitGroup
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				screen, err := s.manualScreen(base)
				if err != nil || len(screen.Lines) != 1 || screen.Lines[0] != "screen" {
					t.Error("shared read returned a different screen")
				}
			}()
		}
		wg.Wait()
		if calls.Load() != 1 {
			t.Fatalf("concurrent display reads rebuilt %d times", calls.Load())
		}
	})
	t.Run("unknown output or errors do not freeze a screen", func(t *testing.T) {
		old := resumeScreen
		defer func() { resumeScreen = old }()
		calls := 0
		resumeScreen = func(*Server, string) (ptyd.Screen, error) { calls++; return ptyd.Screen{}, errors.New("unavailable") }
		s := new(Server)
		s.manualScreen(base)
		s.manualScreen(base)
		if calls != 2 {
			t.Fatal("read error was cached")
		}
		resumeScreen = func(*Server, string) (ptyd.Screen, error) { calls++; return ptyd.Screen{}, nil }
		info := base
		info.OutputAt = time.Time{}
		s.manualScreen(info)
		s.manualScreen(info)
		if calls != 4 {
			t.Fatal("unknown output timestamp was treated as unchanged")
		}
	})
	t.Run("delivery permission guard always reads live screen", func(t *testing.T) {
		old := resumeScreen
		defer func() { resumeScreen = old }()
		screen := ptyd.Screen{Lines: []string{"• Working (esc to interrupt)", "› "}, CursorY: 1}
		calls := 0
		resumeScreen = func(*Server, string) (ptyd.Screen, error) { calls++; return screen, nil }
		s := new(Server)
		s.manualScreen(base)
		screen.Lines = []string{"Do you want to proceed?", "› 1. Yes", "  2. No", "Esc to cancel"}
		if err := s.screenTakesInput(base.ID, "codex", errAgentWaiting); err == nil || calls != 2 {
			t.Fatalf("delivery reused display observation: err=%v calls=%d", err, calls)
		}
	})
	t.Run("manualScreen releases o.mu across resumeScreen IPC and coalesces concurrent reads", func(t *testing.T) {
		old := resumeScreen
		defer func() { resumeScreen = old }()
		started := make(chan struct{})
		release := make(chan struct{})
		calls := 0
		resumeScreen = func(*Server, string) (ptyd.Screen, error) {
			calls++
			select {
			case <-started:
			default:
				close(started)
			}
			<-release
			return ptyd.Screen{Lines: []string{"coalesced"}}, nil
		}
		s := new(Server)
		done1 := make(chan ptyd.Screen, 1)
		done2 := make(chan ptyd.Screen, 1)
		go func() {
			sc, _ := s.manualScreen(base)
			done1 <- sc
		}()
		<-started
		// Concurrent foreground() on the same terminal must NOT stall behind resumeScreen.
		fgDone := make(chan struct{})
		go func() {
			_ = s.terminalObservations.foreground(base, func(int) []providers.ForegroundProcess { return nil })
			close(fgDone)
		}()
		select {
		case <-fgDone:
		case <-time.After(time.Second):
			close(release)
			t.Fatal("o.mu was held across manualScreen resumeScreen IPC")
		}
		go func() {
			sc, _ := s.manualScreen(base)
			done2 <- sc
		}()
		time.Sleep(15 * time.Millisecond)
		close(release)
		sc1, sc2 := <-done1, <-done2
		if calls != 1 || len(sc1.Lines) != 1 || sc1.Lines[0] != "coalesced" || len(sc2.Lines) != 1 || sc2.Lines[0] != "coalesced" {
			t.Fatalf("expected 1 coalesced resumeScreen call, got calls=%d sc1=%+v sc2=%+v", calls, sc1, sc2)
		}
	})
}

func TestTerminalObservationsManualSession(t *testing.T) {
	t.Parallel()
	now := time.Now()
	base := ptyd.Info{ID: "t-sess", PID: 10, InputAt: now, OutputAt: now}
	session := providers.ManualSession{Engine: "claude", ID: "sess-1", PID: 100}

	t.Run("streaming OutputAt ticks reuse cached binding while process identity is unchanged", func(t *testing.T) {
		var c Server
		calls := 0
		load := func() (providers.ManualSession, bool) {
			calls++
			return session, true
		}
		if got, ok := c.manualSession(base, "claude", 100, "", load); !ok || got.ID != "sess-1" {
			t.Fatalf("initial bind = %+v %v", got, ok)
		}
		for i := 1; i <= 5; i++ {
			streaming := base
			streaming.OutputAt = now.Add(time.Duration(i) * time.Second)
			if got, ok := c.manualSession(streaming, "claude", 100, "", load); !ok || got.ID != "sess-1" {
				t.Fatalf("streaming tick %d = %+v %v", i, got, ok)
			}
		}
		if calls != 1 {
			t.Fatalf("streaming OutputAt invalidated manualSession cache: %d loads, want 1", calls)
		}
	})

	t.Run("input, foreground identity, engine, and quietProcessCheck invalidate cache", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(*terminalObservations, *ptyd.Info, *string, *int, *string)
		}{
			{"input", func(_ *terminalObservations, info *ptyd.Info, _ *string, _ *int, _ *string) {
				info.InputAt = now.Add(time.Second)
			}},
			{"terminal pid", func(_ *terminalObservations, info *ptyd.Info, _ *string, _ *int, _ *string) {
				info.PID++
			}},
			{"engine", func(_ *terminalObservations, _ *ptyd.Info, engine *string, _ *int, _ *string) {
				*engine = "codex"
			}},
			{"foreground pid", func(_ *terminalObservations, _ *ptyd.Info, _ *string, ownerPID *int, _ *string) {
				*ownerPID = 200
			}},
			{"foreground start", func(_ *terminalObservations, _ *ptyd.Info, _ *string, _ *int, ownerStart *string) {
				*ownerStart = "start-2"
			}},
			{"periodic recheck", func(c *terminalObservations, info *ptyd.Info, _ *string, _ *int, _ *string) {
				o := c.entry(info.ID)
				o.mu.Lock()
				o.sessionChecked = time.Now().Add(-quietProcessCheck)
				o.mu.Unlock()
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var c Server
				calls := 0
				load := func() (providers.ManualSession, bool) {
					calls++
					return session, true
				}
				info := base
				engine, ownerPID, ownerStart := "claude", 100, "start-1"
				c.manualSession(info, engine, ownerPID, ownerStart, load)
				tc.mutate(&c.terminalObservations, &info, &engine, &ownerPID, &ownerStart)
				c.manualSession(info, engine, ownerPID, ownerStart, load)
				if calls != 2 {
					t.Fatalf("%s did not invalidate manualSession cache: %d calls", tc.name, calls)
				}
			})
		}
	})

	t.Run("exited bound process invalidates cache immediately", func(t *testing.T) {
		cmd := exec.Command("sleep", "60")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				cmd.Process.Kill()
				cmd.Wait()
			}
		})
		start := providers.ProcessStart(cmd.Process.Pid)
		if start == "" {
			t.Fatal("could not read owned process start")
		}
		var c Server
		calls := 0
		load := func() (providers.ManualSession, bool) {
			calls++
			return providers.ManualSession{Engine: "claude", ID: "sess-live", PID: cmd.Process.Pid, ProcessStart: start}, true
		}
		c.manualSession(base, "claude", cmd.Process.Pid, start, load)
		cmd.Process.Kill()
		cmd.Wait()
		c.manualSession(base, "claude", cmd.Process.Pid, start, load)
		if calls != 2 {
			t.Fatalf("exited bound process retained cached session: %d calls", calls)
		}
	})

	t.Run("o.mu is not held across manualSession load", func(t *testing.T) {
		var c Server
		entered := make(chan struct{})
		release := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			c.manualSession(base, "claude", 100, "", func() (providers.ManualSession, bool) {
				close(entered)
				<-release
				return session, true
			})
		}()
		<-entered
		acquired := make(chan struct{})
		go func() {
			c.terminalObservations.waiting(base.ID, []string{"ask-1"}, nil)
			close(acquired)
		}()
		select {
		case <-acquired:
		case <-time.After(time.Second):
			close(release)
			t.Fatal("o.mu was held across manualSession load()")
		}
		close(release)
		<-done
	})

	t.Run("noteManualSessionAt and clearManualSession guard stale probes", func(t *testing.T) {
		var c Server
		t0 := time.Now()
		c.terminalObservations.noteManualSessionAt(base, "claude", 100, "s1", providers.ManualSession{Engine: "claude", ID: "newer", PID: 100}, t0)

		// A stale probe started BEFORE the newer observation must neither overwrite nor clear it.
		staleStart := t0.Add(-time.Second)
		c.terminalObservations.noteManualSessionAt(base, "claude", 100, "s1", providers.ManualSession{Engine: "claude", ID: "stale", PID: 100}, staleStart)
		c.terminalObservations.clearManualSession(base.ID, staleStart)
		got, ok := c.manualSession(base, "claude", 100, "s1", func() (providers.ManualSession, bool) {
			t.Fatal("stale clear forced a reload")
			return providers.ManualSession{}, false
		})
		if !ok || got.ID != "newer" {
			t.Fatalf("stale probe clobbered newer session: ok=%v got=%+v", ok, got)
		}

		// A fresh probe started AFTER sessionChecked clears the cached session.
		freshStart := time.Now().Add(time.Millisecond)
		c.terminalObservations.clearManualSession(base.ID, freshStart)
		reloaded := false
		_, _ = c.manualSession(base, "claude", 100, "s1", func() (providers.ManualSession, bool) {
			reloaded = true
			return providers.ManualSession{}, false
		})
		if !reloaded {
			t.Fatal("fresh clearManualSession did not invalidate cached session")
		}
	})

	t.Run("claude cache hit refreshes process status and invalidates on sessionId switch", func(t *testing.T) {
		configDir := t.TempDir()
		cwd := t.TempDir()
		cmd := exec.Command("sleep", "60")
		cmd.Dir = cwd
		cmd.Env = append(os.Environ(), "CLAUDE_CONFIG_DIR="+configDir)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				cmd.Process.Kill()
				cmd.Wait()
			}
		})
		pid := cmd.Process.Pid
		start := providers.ProcessStart(pid)
		if start == "" {
			t.Fatal("could not read process start")
		}
		procStart := start
		if runtime.GOOS == "darwin" {
			st, ok := procid.Started(start)
			if !ok {
				t.Fatal("could not decode process start time")
			}
			procStart = st.UTC().Format(time.ANSIC)
		}
		sidA := "11111111-2222-4333-8444-aaaaaaaaaaaa"
		sidB := "11111111-2222-4333-8444-bbbbbbbbbbbb"
		sessFile := filepath.Join(configDir, "sessions", fmt.Sprint(pid)+".json")
		writeSess := func(sid, status string, at time.Time) {
			t.Helper()
			if err := os.MkdirAll(filepath.Dir(sessFile), 0o700); err != nil {
				t.Fatal(err)
			}
			b, err := json.Marshal(map[string]any{
				"pid":             pid,
				"procStart":       procStart,
				"sessionId":       sid,
				"cwd":             cwd,
				"status":          status,
				"statusUpdatedAt": at.UnixMilli(),
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(sessFile, b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		t2 := t1.Add(5 * time.Second)
		writeSess(sidA, "busy", t1)
		procs := []providers.ForegroundProcess{{PID: pid, Start: start, Name: "claude", Argv: []string{"claude"}, CWD: cwd}}

		var c Server
		loads := 0
		load := func() (providers.ManualSession, bool) {
			loads++
			return providers.BindManualSessionWithManaged("claude", procs)
		}
		got, ok := c.manualSession(base, "claude", pid, start, load)
		if !ok || got.ID != sidA || got.ProcessStatus != "busy" || !got.ProcessStatusAt.Equal(t1) || loads != 1 {
			t.Fatalf("initial bind = %+v ok=%v loads=%d", got, ok, loads)
		}
		// Flip busy -> idle in sessions/<pid>.json; cache hit must reflect immediately with 0 loads.
		writeSess(sidA, "idle", t2)
		got, ok = c.manualSession(base, "claude", pid, start, load)
		if !ok || got.ID != sidA || got.ProcessStatus != "idle" || !got.ProcessStatusAt.Equal(t2) || loads != 1 {
			t.Fatalf("busy->idle refresh = %+v ok=%v loads=%d, want idle with loads=1", got, ok, loads)
		}
		// Switch sessionId A -> B; cache must invalidate immediately and trigger load.
		writeSess(sidB, "busy", t2.Add(time.Second))
		got, ok = c.manualSession(base, "claude", pid, start, load)
		if !ok || got.ID != sidB || got.ProcessStatus != "busy" || loads != 2 {
			t.Fatalf("sessionId switch = %+v ok=%v loads=%d, want sidB with loads=2", got, ok, loads)
		}
	})
}

func TestManualScreenFlightIsolationAndMonotonicity(t *testing.T) {
	if isolate(t) {
		return
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	base := ptyd.Info{ID: "t-iso", PID: 1, Cols: 80, Rows: 24, InputAt: now, OutputAt: now}

	for _, wantErr := range []bool{false, true} {
		name := "overlapping K1+K1+K2 success"
		if wantErr {
			name = "overlapping K1+K1+K2 error"
		}
		t.Run(name, func(t *testing.T) {
			old := resumeScreen
			defer func() { resumeScreen = old }()

			k1 := base
			k2 := base
			k2.OutputAt = now.Add(time.Second)

			k1Started := make(chan struct{})
			k1Release := make(chan struct{})
			k2Started := make(chan struct{})
			k2Release := make(chan struct{})
			var call atomic.Int32
			errK1 := errors.New("k1 failed")

			resumeScreen = func(_ *Server, _ string) (ptyd.Screen, error) {
				n := call.Add(1)
				if n == 1 {
					close(k1Started)
					<-k1Release
					if wantErr {
						return ptyd.Screen{}, errK1
					}
					return ptyd.Screen{Lines: []string{"screen-k1"}}, nil
				}
				close(k2Started)
				<-k2Release
				return ptyd.Screen{Lines: []string{"screen-k2"}}, nil
			}

			s := new(Server)
			type res struct {
				sc  ptyd.Screen
				err error
			}
			ch1a := make(chan res, 1)
			ch1b := make(chan res, 1)
			ch2 := make(chan res, 1)

			go func() { sc, err := s.manualScreen(k1); ch1a <- res{sc, err} }()
			<-k1Started
			// Second caller joins K1 flight.
			go func() { sc, err := s.manualScreen(k1); ch1b <- res{sc, err} }()
			time.Sleep(15 * time.Millisecond)
			// Newer key K2 starts and replaces o.screenFlight.
			go func() { sc, err := s.manualScreen(k2); ch2 <- res{sc, err} }()
			<-k2Started

			// Finish K2 FIRST, then finish slower K1 AFTER K2.
			close(k2Release)
			r2 := <-ch2
			if r2.err != nil || len(r2.sc.Lines) != 1 || r2.sc.Lines[0] != "screen-k2" {
				t.Fatalf("K2 result = %+v", r2)
			}
			close(k1Release)
			r1a, r1b := <-ch1a, <-ch1b
			if wantErr {
				if !errors.Is(r1a.err, errK1) || !errors.Is(r1b.err, errK1) {
					t.Fatalf("K1 callers lost error: r1a=%+v r1b=%+v", r1a, r1b)
				}
			} else {
				if r1a.err != nil || len(r1a.sc.Lines) != 1 || r1a.sc.Lines[0] != "screen-k1" {
					t.Fatalf("K1 leader = %+v", r1a)
				}
				if r1b.err != nil || len(r1b.sc.Lines) != 1 || r1b.sc.Lines[0] != "screen-k1" {
					t.Fatalf("K1 waiter got clobbered result: %+v", r1b)
				}
			}
			// Cache must still hold K2 (slower K1 must not overwrite K2).
			if cached, ok := s.peekManualScreen(k2); !ok || len(cached.Lines) != 1 || cached.Lines[0] != "screen-k2" {
				t.Fatalf("K2 cache overwritten after slower K1 finished: ok=%v cached=%+v", ok, cached)
			}
		})
	}

	t.Run("slower older InputAt flight finishing after newer InputAt does not overwrite cache", func(t *testing.T) {
		old := resumeScreen
		defer func() { resumeScreen = old }()
		older := base
		newer := base
		newer.InputAt = now.Add(time.Second)

		olderStarted := make(chan struct{})
		olderRelease := make(chan struct{})
		var n atomic.Int32
		resumeScreen = func(*Server, string) (ptyd.Screen, error) {
			if n.Add(1) == 1 {
				close(olderStarted)
				<-olderRelease
				return ptyd.Screen{Lines: []string{"older-input"}}, nil
			}
			return ptyd.Screen{Lines: []string{"newer-input"}}, nil
		}
		s := new(Server)
		olderDone := make(chan struct{})
		go func() {
			defer close(olderDone)
			_, _ = s.manualScreen(older)
		}()
		<-olderStarted
		sc, err := s.manualScreen(newer)
		if err != nil || len(sc.Lines) != 1 || sc.Lines[0] != "newer-input" {
			t.Fatalf("newer = %+v %v", sc, err)
		}
		close(olderRelease)
		<-olderDone
		if cached, ok := s.peekManualScreen(newer); !ok || len(cached.Lines) != 1 || cached.Lines[0] != "newer-input" {
			t.Fatalf("newer InputAt cache overwritten: ok=%v cached=%+v", ok, cached)
		}
	})

	t.Run("same-timestamp Cols/Rows/PID updates cache and noteLiveScreen repopulates", func(t *testing.T) {
		old := resumeScreen
		defer func() { resumeScreen = old }()
		label := "v1"
		resumeScreen = func(*Server, string) (ptyd.Screen, error) {
			return ptyd.Screen{Lines: []string{label}}, nil
		}
		s := new(Server)
		if _, err := s.manualScreen(base); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name string
			mut  func(ptyd.Info) ptyd.Info
		}{
			{"cols", func(i ptyd.Info) ptyd.Info { i.Cols = 120; return i }},
			{"rows", func(i ptyd.Info) ptyd.Info { i.Rows = 40; return i }},
			{"pid", func(i ptyd.Info) ptyd.Info { i.PID = 99; return i }},
		} {
			label = "updated-" + tc.name
			info := tc.mut(base)
			if _, err := s.manualScreen(info); err != nil {
				t.Fatal(err)
			}
			if cached, ok := s.peekManualScreen(info); !ok || len(cached.Lines) != 1 || cached.Lines[0] != label {
				t.Fatalf("same-timestamp %s did not update cache: ok=%v cached=%+v", tc.name, ok, cached)
			}
			// noteLiveScreen invalidates when screen differs, allowing repopulation.
			s.terminalObservations.noteLiveScreen(info.ID, ptyd.Screen{Lines: []string{"live-diff"}})
			if _, ok := s.peekManualScreen(info); ok {
				t.Fatalf("noteLiveScreen did not clear cache for %s", tc.name)
			}
			label = "repop-" + tc.name
			if _, err := s.manualScreen(info); err != nil {
				t.Fatal(err)
			}
			if cached, ok := s.peekManualScreen(info); !ok || len(cached.Lines) != 1 || cached.Lines[0] != label {
				t.Fatalf("cache did not repopulate after noteLiveScreen for %s: ok=%v cached=%+v", tc.name, ok, cached)
			}
		}
	})

	t.Run("zero OutputAt does not evict or overwrite cached non-zero OutputAt screen", func(t *testing.T) {
		old := resumeScreen
		defer func() { resumeScreen = old }()
		var n atomic.Int32
		resumeScreen = func(*Server, string) (ptyd.Screen, error) {
			if n.Add(1) == 1 {
				return ptyd.Screen{Lines: []string{"cached-valid"}}, nil
			}
			return ptyd.Screen{Lines: []string{"zero-output"}}, nil
		}
		s := new(Server)
		if _, err := s.manualScreen(base); err != nil {
			t.Fatal(err)
		}
		zero := base
		zero.OutputAt = time.Time{}
		if sc, err := s.manualScreen(zero); err != nil || len(sc.Lines) != 1 || sc.Lines[0] != "zero-output" {
			t.Fatalf("zero OutputAt call = %+v %v", sc, err)
		}
		if cached, ok := s.peekManualScreen(base); !ok || len(cached.Lines) != 1 || cached.Lines[0] != "cached-valid" {
			t.Fatalf("zero OutputAt evicted valid cache: ok=%v cached=%+v", ok, cached)
		}
	})
}
