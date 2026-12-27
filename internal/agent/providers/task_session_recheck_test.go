package providers

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func TestClaimAndSpawnRechecksSessionOwnership(t *testing.T) {
	if isolate(t) {
		return
	}

	t.Run("external-owner-fails-queued-resume-without-wedging-queue", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		home := filepath.Join(dir, ".claude")
		if err := os.MkdirAll(home, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CLAUDE_CONFIG_DIR", home)
		blockedMarker := filepath.Join(dir, "blocked-ran")
		okMarker := filepath.Join(dir, "ok-ran")
		taskTestScript(t, filepath.Join(dir, "claude"), `case "$LOOM_TASK_ID" in
  q-busy) echo ran > "`+blockedMarker+`" ;;
  q-ok)   echo ran > "`+okMarker+`" ;;
esac`)
		runner := testRunner(t, dir)
		now := time.Now().UTC()
		writeTaskFixture(t, TaskMeta{
			ID: "q-busy", CLI: "claude", Engine: "claude", Profile: "Claude Code",
			Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskQueued, Created: now.Add(-time.Second),
			SessionID: "sess-ext-busy", Resume: true, NativeHome: home, HomeSource: "environment.CLAUDE_CONFIG_DIR",
			ForceShared: true, Origin: TaskOriginSchedule, Executable: runner,
		}, "resume busy")
		writeTaskFixture(t, TaskMeta{
			ID: "q-ok", CLI: "claude", Engine: "claude", Profile: "Claude Code",
			Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskQueued, Created: now,
			SessionID: "sess-fresh-ok", Resume: false, NativeHome: home, HomeSource: "environment.CLAUDE_CONFIG_DIR",
			Executable: runner,
		}, "fresh ok")

		var freshCalls atomic.Int32
		old := RegisterExternalSessionOwner(func(engine, h, sid string, _ func(int) bool) (ExternalSessionError, bool) {
			if sid == "sess-fresh-ok" {
				freshCalls.Add(1)
			}
			if engine == "claude" && sid == "sess-ext-busy" {
				return ExternalSessionError{PID: 4242, Where: OwnerExternal, Evidence: "argv-session"}, true
			}
			return ExternalSessionError{}, false
		})
		t.Cleanup(func() { RegisterExternalSessionOwner(old) })

		if err := DrainQueue(); err != nil {
			t.Fatalf("DrainQueue: %v", err)
		}
		busy := mustRead(t, "q-busy")
		if busy.Status != TaskFailed || busy.ErrorCode != "session_busy" || busy.ErrorSummary == "" || busy.Dispatched != nil {
			t.Fatalf("q-busy = status=%s code=%q summary=%q dispatched=%v err=%q", busy.Status, busy.ErrorCode, busy.ErrorSummary, busy.Dispatched, busy.Error)
		}
		if _, err := os.Stat(blockedMarker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("refused queued resume ran CLI: %v", err)
		}
		// BG20-01: fresh (!Resume) task must never ask CheckExternalSession and must still launch.
		awaitTaskCondition(t, func() bool {
			m := mustRead(t, "q-ok")
			return m.Ended() && !taskRunnerAlive(m)
		})
		if freshCalls.Load() != 0 {
			t.Fatalf("fresh queued task called CheckExternalSession %d times, want 0", freshCalls.Load())
		}
		if _, err := os.Stat(okMarker); err != nil {
			t.Fatalf("later queued task q-ok did not run after q-busy failed: %v", err)
		}
	})

	t.Run("interactive-agent-session-owner-fails-queued-task-unconditionally", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		home := filepath.Join(dir, ".claude")
		if err := os.MkdirAll(home, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CLAUDE_CONFIG_DIR", home)
		ranMarker := filepath.Join(dir, "interactive-ran")
		taskTestScript(t, filepath.Join(dir, "claude"), `echo ran > "`+ranMarker+`"`)
		runner := testRunner(t, dir)

		// Live interactive Agent resumed sess-live-agent via /resume (recorded in explicit binding).
		proc := startTaskTestProcess(t, exec.Command("sleep", "60"))
		m := model.Manifest{
			ID: "live-agent", WorkspaceID: "ws-1", Created: time.Now(),
			Profile: model.Profile{Engine: "claude", Command: "claude"}, NativeHome: home,
			RootSessionID: "sess-initial",
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(m.ID, "runtime.json", model.Runtime{
			PID: proc.cmd.Process.Pid, ProcessStart: ProcessStart(proc.cmd.Process.Pid), Started: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(m.ID, "binding.json", Binding{SessionID: "sess-live-agent", Transcript: filepath.Join(home, "projects", "p", "sess-live-agent.jsonl")}); err != nil {
			t.Fatal(err)
		}

		// ForceShared + TaskOriginSchedule + AutonomyReadonly must NOT bypass session ownership.
		writeTaskFixture(t, TaskMeta{
			ID: "q-agent-busy", CLI: "claude", Engine: "claude", Profile: "Claude Code",
			Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskQueued, Created: time.Now().UTC(),
			SessionID: "sess-live-agent", Resume: true, NativeHome: home, HomeSource: "environment.CLAUDE_CONFIG_DIR",
			ForceShared: true, Origin: TaskOriginSchedule, Executable: runner,
		}, "resume")

		if err := DrainQueue(); err != nil {
			t.Fatalf("DrainQueue: %v", err)
		}
		got := mustRead(t, "q-agent-busy")
		if got.Status != TaskFailed || got.ErrorCode != "session_busy" || got.Dispatched != nil || !strings.Contains(got.Error, "live-agent") {
			t.Fatalf("q-agent-busy = status=%s code=%q dispatched=%v err=%q", got.Status, got.ErrorCode, got.Dispatched, got.Error)
		}
		if _, err := os.Stat(ranMarker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("CLI ran despite live interactive agent session owner: %v", err)
		}
	})

	t.Run("canceled-ctx-exits-before-external-scan", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		home := filepath.Join(dir, ".claude")
		if err := os.MkdirAll(home, 0700); err != nil {
			t.Fatal(err)
		}
		meta := TaskMeta{
			ID: "q-canceled", CLI: "claude", Engine: "claude", Profile: "Claude Code",
			Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskQueued, Created: time.Now().UTC(),
			SessionID: "sess-cancel", Resume: true, NativeHome: home,
		}
		writeTaskFixture(t, meta, "p")

		var calls atomic.Int32
		old := RegisterExternalSessionOwner(func(string, string, string, func(int) bool) (ExternalSessionError, bool) {
			calls.Add(1)
			return ExternalSessionError{PID: 99, Where: OwnerExternal}, true
		})
		t.Cleanup(func() { RegisterExternalSessionOwner(old) })

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := withQueueLock(func() error {
			_, err := claimAndSpawn(ctx, meta)
			return err
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("claimAndSpawn(canceled) got %v, want context.Canceled", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("claimAndSpawn(canceled) called externalSessionOwner %d times, want 0", calls.Load())
		}
		if got := mustRead(t, "q-canceled"); got.Status != TaskQueued {
			t.Fatalf("canceled claimAndSpawn mutated task status to %s", got.Status)
		}
	})
}

func TestRunTaskAttemptRechecksSessionOwnershipBeforeLaunch(t *testing.T) {
	if isolate(t) {
		return
	}

	t.Run("non-alias-resumed-retry-refuses-external-owner", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		home := filepath.Join(dir, ".claude")
		if err := os.MkdirAll(home, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CLAUDE_CONFIG_DIR", home)
		launched := filepath.Join(dir, "launched")
		taskTestScript(t, filepath.Join(dir, "claude"), `echo ran > "`+launched+`"`)
		meta := TaskMeta{
			ID: "retry-ext", CLI: "claude", Engine: "claude", Profile: "Claude Code",
			Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskStarting, Attempts: 1,
			SessionID: "sess-retry-ext", Resume: true, NativeHome: home, HomeSource: "environment.CLAUDE_CONFIG_DIR",
			Created: time.Now().UTC(),
		}
		writeTaskFixture(t, meta, "retry prompt")

		old := RegisterExternalSessionOwner(func(engine, h, sid string, _ func(int) bool) (ExternalSessionError, bool) {
			if engine == "claude" && sid == "sess-retry-ext" {
				return ExternalSessionError{PID: 5150, Where: OwnerExternal, Evidence: "argv-session"}, true
			}
			return ExternalSessionError{}, false
		})
		t.Cleanup(func() { RegisterExternalSessionOwner(old) })

		_, err := runTaskAttempt(t.Context(), meta)
		got := mustRead(t, meta.ID)
		if !errors.Is(err, ErrTaskSessionBusy) || got.Status != TaskFailed || got.ErrorCode != "session_busy" || got.PID != 0 {
			t.Fatalf("retry-ext = err=%v status=%s code=%q pid=%d", err, got.Status, got.ErrorCode, got.PID)
		}
		if _, statErr := os.Stat(launched); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("CLI started despite external session owner: %v", statErr)
		}
	})

	t.Run("non-alias-resumed-retry-refuses-interactive-agent", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		home := filepath.Join(dir, ".claude")
		if err := os.MkdirAll(home, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CLAUDE_CONFIG_DIR", home)
		launched := filepath.Join(dir, "launched")
		taskTestScript(t, filepath.Join(dir, "claude"), `echo ran > "`+launched+`"`)

		proc := startTaskTestProcess(t, exec.Command("sleep", "60"))
		m := model.Manifest{
			ID: "retry-agent", WorkspaceID: "ws-r", Created: time.Now(),
			Profile: model.Profile{Engine: "claude", Command: "claude"}, NativeHome: home,
			RootSessionID: "sess-retry-agent",
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(m.ID, "runtime.json", model.Runtime{
			PID: proc.cmd.Process.Pid, ProcessStart: ProcessStart(proc.cmd.Process.Pid), Started: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}

		meta := TaskMeta{
			ID: "retry-int", CLI: "claude", Engine: "claude", Profile: "Claude Code",
			Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskStarting, Attempts: 1,
			SessionID: "sess-retry-agent", Resume: true, NativeHome: home, HomeSource: "environment.CLAUDE_CONFIG_DIR",
			Created: time.Now().UTC(),
		}
		writeTaskFixture(t, meta, "retry prompt")

		_, err := runTaskAttempt(t.Context(), meta)
		got := mustRead(t, meta.ID)
		if !errors.Is(err, ErrTaskSessionBusy) || got.Status != TaskFailed || got.ErrorCode != "session_busy" || got.PID != 0 {
			t.Fatalf("retry-int = err=%v status=%s code=%q pid=%d", err, got.Status, got.ErrorCode, got.PID)
		}
		if _, statErr := os.Stat(launched); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("CLI started despite interactive agent owner: %v", statErr)
		}
	})

	t.Run("fresh-task-does-not-query-external-owner-and-missing-home-takes-precedence", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		home := filepath.Join(dir, ".claude")
		if err := os.MkdirAll(home, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CLAUDE_CONFIG_DIR", home)
		taskTestScript(t, filepath.Join(dir, "claude"), `exit 0`)

		var calls atomic.Int32
		old := RegisterExternalSessionOwner(func(string, string, string, func(int) bool) (ExternalSessionError, bool) {
			calls.Add(1)
			return ExternalSessionError{PID: 7777, Where: OwnerExternal, Evidence: "argv-session"}, true
		})
		t.Cleanup(func() { RegisterExternalSessionOwner(old) })

		// Fresh (!Resume) task must never ask CheckExternalSession (BG20-01).
		fresh := TaskMeta{
			ID: "fresh-run", CLI: "claude", Engine: "claude", Profile: "Claude Code",
			Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskStarting,
			SessionID: "sess-fresh-no-ext", Resume: false, NativeHome: home, HomeSource: "environment.CLAUDE_CONFIG_DIR",
			Created: time.Now().UTC(),
		}
		writeTaskFixture(t, fresh, "fresh")
		if _, err := runTaskAttempt(t.Context(), fresh); err != nil {
			t.Fatalf("fresh runTaskAttempt failed: %v", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("fresh runTaskAttempt queried externalSessionOwner %d times, want 0", calls.Load())
		}

		// Missing home check must run BEFORE session ownership check (preserving native_home_unavailable).
		missing := filepath.Join(dir, "gone-home")
		meta := TaskMeta{
			ID: "missing-home", CLI: "claude", Engine: "claude", Profile: "Claude Code",
			Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskStarting,
			SessionID: "sess-missing-home", Resume: true, NativeHome: missing, HomeSource: "profile.native_home",
			Created: time.Now().UTC(),
		}
		writeTaskFixture(t, meta, "resume")
		_, err := runTaskAttempt(t.Context(), meta)
		got := mustRead(t, meta.ID)
		if err == nil || got.Status != TaskFailed || got.ErrorCode != "native_home_unavailable" {
			t.Fatalf("missing-home = err=%v status=%s code=%q, want native_home_unavailable", err, got.Status, got.ErrorCode)
		}
	})

	t.Run("alias-phase2-kills-login-shell-before-expansion-on-session-busy", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		home := filepath.Join(dir, "alias-home")
		if err := os.MkdirAll(home, 0700); err != nil {
			t.Fatal(err)
		}
		writeAliasFixture(t, filepath.Join(dir, "config", "loom", "config.json"),
			`{"profiles":[{"name":"Shell","engine":"claude","command":"persona","alias":true}]}`, 0600)
		expanded := filepath.Join(dir, "alias-expanded")
		t.Setenv("SHELL", taskTestScript(t, filepath.Join(dir, "shell"), `export CLAUDE_CONFIG_DIR="`+home+`"
persona() { echo ran > "`+expanded+`"; }
eval "$2"`))

		aliasTrue := true
		meta := TaskMeta{
			ID: "alias-busy", CLI: "persona", Engine: "claude", Profile: "Shell", ProfileAlias: &aliasTrue,
			Autonomy: AutonomyFull, Workdir: dir, Status: TaskStarting, Attempts: 1,
			SessionID: "sess-alias-busy", Resume: true, NativeHome: home, HomeSource: "environment.CLAUDE_CONFIG_DIR",
			Created: time.Now().UTC(),
		}
		writeTaskFixture(t, meta, "resume alias")

		var sawResolvedHome string
		var sawSkipNonNil bool
		old := RegisterExternalSessionOwner(func(engine, h, sid string, skip func(int) bool) (ExternalSessionError, bool) {
			sawResolvedHome = h
			sawSkipNonNil = skip != nil
			if engine == "claude" && sid == "sess-alias-busy" {
				return ExternalSessionError{PID: 8888, Where: OwnerExternal, Evidence: "argv-session"}, true
			}
			return ExternalSessionError{}, false
		})
		t.Cleanup(func() { RegisterExternalSessionOwner(old) })

		_, err := runTaskAttempt(t.Context(), meta)
		got := mustRead(t, meta.ID)
		if !errors.Is(err, ErrTaskSessionBusy) || got.Status != TaskFailed || got.ErrorCode != "session_busy" {
			t.Fatalf("alias-busy = err=%v status=%s code=%q", err, got.Status, got.ErrorCode)
		}
		if !SameSessionDir(sawResolvedHome, home) || !sawSkipNonNil {
			t.Fatalf("alias phase 2 external check: home=%q (want %q), skipNonNil=%v", sawResolvedHome, home, sawSkipNonNil)
		}
		if _, statErr := os.Stat(expanded); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("paused login shell expanded alias despite session_busy: %v", statErr)
		}
	})
}
