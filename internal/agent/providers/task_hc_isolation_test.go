package providers

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func envSliceMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			m[k] = v
		}
	}
	return m
}

func envFileMap(t *testing.T, path string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read env log %s: %v", path, err)
	}
	return envSliceMap(strings.Split(strings.TrimSpace(string(b)), "\n"))
}

// Regression for providers-task-runner-striptaskhc-poisons-queued-full-tasks:
// a non-full task runner (`argo task _run`) must keep ARGO_HC_SOCKET /
// ARGO_HERDR_CORE_* and omit ARGO_HC_DISABLED on the trusted runner itself so
// draining a queued AutonomyFull task (via drainAfterRun) never poisons it,
// while still enforcing hostenv.StripTaskHC on the non-full task's own worker
// CLI child.
func TestNonFullRunnerDoesNotPoisonQueuedFullTask(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	t.Setenv("ARGO_HC_SOCKET", "/tmp/test-argo-hc.sock")
	t.Setenv("ARGO_HERDR_CORE_SEED", "/tmp/test-hc-seed")
	t.Setenv("ARGO_HC_DISABLED", "")
	t.Setenv("HC_TERMINAL_ID", "pane-caller")
	t.Setenv("HC_SOCKET", "/tmp/pane-hc.sock")
	t.Setenv("HC_SESSION", "pane-sess")
	t.Setenv("LOOM_RUN_ID", "caller-run")
	t.Setenv("LOOM_TERMINAL_ID", "caller-term")

	envDir := t.TempDir()
	gateFile := filepath.Join(envDir, "release")
	startedFile := filepath.Join(envDir, "t1.started")
	doneReport := strings.ReplaceAll(reportBlock, `"ok":false`, `"ok":true`)
	streamOut := filepath.Join(envDir, "claude.jsonl")
	if err := os.WriteFile(streamOut, []byte(jsonLines(t, claudeStream(doneReport, false)...)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_HC_ENV_DIR", envDir)
	taskTestScript(t, filepath.Join(dir, "dscc"), `cat >/dev/null
sid=""; prev=""
for a in "$@"; do
	case "$prev" in --session-id|--resume) sid="$a";; esac
	prev="$a"
done
env | grep -E '^(ARGO_HC_|ARGO_HERDR_CORE_|HC_|LOOM_)' > "$TEST_HC_ENV_DIR/$LOOM_TASK_ID.env" || true
if [ ! -e "`+startedFile+`" ]; then
	: > "`+startedFile+`"
	while [ ! -e "`+gateFile+`" ]; do sleep 0.02; done
fi
sed "s/__SID__/$sid/g" "`+streamOut+`"`)
	runner := testRunner(t, dir)

	// Start a non-full task t1, wait until t1's worker is running, queue an
	// AutonomyFull task t2 behind it (--after t1), and only then release t1.
	// Polling ReadTask (without waitTasks/tryDrainQueue) guarantees t1's own
	// finishing runner drains and spawns t2 via drainAfterRun().
	w1, w2 := t.TempDir(), t.TempDir()
	t1, err := StartTaskSpec(TaskSpec{
		CLI: "dscc", Autonomy: AutonomyShell, Name: "nonfull", Workdir: w1, Prompt: "first",
	}, runner)
	if err != nil {
		t.Fatalf("start t1: %v", err)
	}
	awaitTaskCondition(t, func() bool {
		_, err := os.Stat(startedFile)
		return err == nil
	})
	t2, err := StartTaskSpec(TaskSpec{
		CLI: "dscc", Autonomy: AutonomyFull, Name: "full-queued", Workdir: w2, Prompt: "second", After: []string{t1.ID},
	}, runner)
	if err != nil {
		t.Fatalf("start t2: %v", err)
	}
	if t2.Status != TaskQueued {
		t.Fatalf("expected t2 to be queued behind running t1, got %s", t2.Status)
	}
	if err := os.WriteFile(gateFile, []byte("go\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	awaitTaskCondition(t, func() bool {
		return mustRead(t, t1.ID).Status == TaskDone
	})
	awaitTaskCondition(t, func() bool {
		m := mustRead(t, t2.ID)
		return m.Status == TaskDone || m.BlockedReason != ""
	})
	if got2 := mustRead(t, t2.ID); got2.Status != TaskDone || got2.Outcome != OutcomeReportedDone {
		t.Fatalf("t2 did not finish cleanly after t1's runner drained it: %+v", got2)
	}

	e1 := envFileMap(t, filepath.Join(envDir, t1.ID+".env"))
	if e1["ARGO_HC_DISABLED"] != "1" {
		t.Fatalf("non-full task t1 worker missing ARGO_HC_DISABLED=1: %v", e1)
	}
	for _, forbidden := range []string{"ARGO_HC_SOCKET", "ARGO_HERDR_CORE_SEED", "HC_TERMINAL_ID", "HC_SOCKET", "HC_SESSION"} {
		if v, ok := e1[forbidden]; ok {
			t.Fatalf("non-full task t1 worker leaked %s=%q", forbidden, v)
		}
	}

	e2 := envFileMap(t, filepath.Join(envDir, t2.ID+".env"))
	if v, ok := e2["ARGO_HC_DISABLED"]; ok && v != "" {
		t.Fatalf("queued full task t2 was poisoned with ARGO_HC_DISABLED=%q: %v", v, e2)
	}
	if e2["ARGO_HC_SOCKET"] != "/tmp/test-argo-hc.sock" || e2["ARGO_HERDR_CORE_SEED"] != "/tmp/test-hc-seed" {
		t.Fatalf("queued full task t2 lost herdr-core env: %v", e2)
	}
	for _, forbidden := range []string{"HC_TERMINAL_ID", "HC_SOCKET", "HC_SESSION", "LOOM_RUN_ID", "LOOM_TERMINAL_ID"} {
		if v, ok := e2[forbidden]; ok {
			t.Fatalf("queued full task t2 leaked %s=%q", forbidden, v)
		}
	}
}

func TestEnsureQueueWakerStripsCallerAndHCVars(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	envLog := filepath.Join(dir, "waker.env")
	wakerBin := taskTestScript(t, filepath.Join(dir, "fake-waker"), `env | grep -E '^(ARGO_HC_|ARGO_HERDR_CORE_|HC_|LOOM_)' > "`+envLog+`" || true`)

	t.Setenv("ARGO_HC_SOCKET", "/tmp/waker-hc.sock")
	t.Setenv("ARGO_HERDR_CORE_SEED", "/tmp/waker-seed")
	t.Setenv("ARGO_HC_DISABLED", "")
	t.Setenv("HC_TERMINAL_ID", "pane-w")
	t.Setenv("HC_SOCKET", "/tmp/pane-w.sock")
	t.Setenv("LOOM_TASK_ID", "caller-task")
	t.Setenv("LOOM_RUN_ID", "caller-run")
	t.Setenv("LOOM_RUN_DIR", "/tmp/caller-run")
	t.Setenv("LOOM_LAUNCH_ID", "caller-launch")
	t.Setenv("LOOM_TERMINAL_ID", "caller-term")

	if err := ensureQueueWaker(TaskMeta{ID: "q", Executable: wakerBin}); err != nil {
		t.Fatalf("ensureQueueWaker: %v", err)
	}
	awaitTaskCondition(t, func() bool {
		info, err := os.Stat(envLog)
		return err == nil && info.Size() > 0
	})
	awaitNoWaker(t)

	got := envFileMap(t, envLog)
	if got["ARGO_HC_SOCKET"] != "/tmp/waker-hc.sock" || got["ARGO_HERDR_CORE_SEED"] != "/tmp/waker-seed" {
		t.Fatalf("waker lost herdr-core config: %v", got)
	}
	for _, forbidden := range []string{
		"HC_TERMINAL_ID", "HC_SOCKET", "ARGO_HC_DISABLED",
		"LOOM_TASK_ID", "LOOM_RUN_ID", "LOOM_RUN_DIR", "LOOM_LAUNCH_ID", "LOOM_TERMINAL_ID",
	} {
		if v, ok := got[forbidden]; ok && v != "" {
			t.Fatalf("ensureQueueWaker leaked %s=%q", forbidden, v)
		}
	}
}

func TestDetachedTaskRunnerEnvOperatorVsTaskScopedHCDisabled(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	now := time.Now().UTC()
	writeTaskFixture(t, TaskMeta{
		ID: "restricted-caller", CLI: "dscc", Engine: "claude", Autonomy: AutonomyShell,
		Workdir: t.TempDir(), Status: TaskRunning, Created: now, Outcome: OutcomeRunning,
	}, "p")
	writeTaskFixture(t, TaskMeta{
		ID: "full-caller", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: t.TempDir(), Status: TaskRunning, Created: now, Outcome: OutcomeRunning,
	}, "p")

	// 1) Operator-set ARGO_HC_DISABLED=1 (uncapped caller) must be preserved.
	opEnv := detachedTaskRunnerEnv([]string{
		"PATH=/bin",
		"HC_TERMINAL_ID=pane-1",
		"ARGO_HC_SOCKET=/tmp/op.sock",
		"ARGO_HC_DISABLED=1",
	})
	if !slices.Contains(opEnv, "ARGO_HC_DISABLED=1") || !slices.Contains(opEnv, "ARGO_HC_SOCKET=/tmp/op.sock") {
		t.Fatalf("operator-set ARGO_HC_DISABLED not preserved: %v", opEnv)
	}
	if slices.Contains(opEnv, "HC_TERMINAL_ID=pane-1") {
		t.Fatalf("HC_TERMINAL_ID survived detachedTaskRunnerEnv: %v", opEnv)
	}

	// 2) Full-autonomy task caller with operator-set ARGO_HC_DISABLED=1 preserves it.
	fullEnv := detachedTaskRunnerEnv([]string{
		"PATH=/bin",
		"LOOM_TASK_ID=full-caller",
		"ARGO_HC_DISABLED=1",
	})
	if !slices.Contains(fullEnv, "ARGO_HC_DISABLED=1") || slices.Contains(fullEnv, "LOOM_TASK_ID=full-caller") {
		t.Fatalf("full caller detachedTaskRunnerEnv = %v", fullEnv)
	}

	// 3) Restricted task caller's inherited task-scoped ARGO_HC_DISABLED=1 is
	// dropped so unrelated queued AutonomyFull tasks / wakers are not poisoned.
	restrictedEnv := detachedTaskRunnerEnv([]string{
		"PATH=/bin",
		"LOOM_TASK_ID=restricted-caller",
		"ARGO_HC_DISABLED=1",
	})
	if slices.Contains(restrictedEnv, "ARGO_HC_DISABLED=1") || slices.Contains(restrictedEnv, "LOOM_TASK_ID=restricted-caller") {
		t.Fatalf("restricted caller leaked task-scoped ARGO_HC_DISABLED or LOOM_TASK_ID: %v", restrictedEnv)
	}
}

// Regression for providers-checkprocess-missing-striptaskhc-isolation-bypass:
// checkProcess must apply hostenv.StripTaskHC(cmd.Env, t.Autonomy == AutonomyFull),
// and ConfirmTaskCheck / StartTaskMutation must strip HC_* pane vars on their
// detached _check / _mutate runners.
func TestCheckProcessEnforcesStripTaskHC(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	t.Setenv("HC_TERMINAL_ID", "pane-1")
	t.Setenv("HC_TERMINAL_SOCKET", "/tmp/pane-term.sock")
	t.Setenv("HC_SCOPE", "scope-1")
	t.Setenv("HC_SOCKET", "/tmp/live-hc.sock")
	t.Setenv("HC_SESSION", "default")
	t.Setenv("ARGO_HC_SOCKET", "/tmp/live-argo-hc.sock")
	t.Setenv("ARGO_HERDR_CORE_SEED", "/tmp/live-seed")
	t.Setenv("ARGO_HC_DISABLED", "")

	for _, autonomy := range []string{AutonomyReadonly, AutonomyWorkspace, AutonomyShell} {
		cmd, err := checkProcess(TaskMeta{
			ID: "chk-" + autonomy, CLI: "dscc", Engine: "claude", Autonomy: autonomy, Workdir: dir,
		}, "true")
		if err != nil {
			t.Fatalf("%s checkProcess: %v", autonomy, err)
		}
		got := envSliceMap(cmd.Env)
		if got["ARGO_HC_DISABLED"] != "1" {
			t.Fatalf("%s checkProcess missing ARGO_HC_DISABLED=1: %v", autonomy, got)
		}
		for _, forbidden := range []string{"HC_TERMINAL_ID", "HC_TERMINAL_SOCKET", "HC_SCOPE", "HC_SOCKET", "HC_SESSION", "ARGO_HC_SOCKET", "ARGO_HERDR_CORE_SEED"} {
			if v, ok := got[forbidden]; ok {
				t.Fatalf("%s checkProcess leaked %s=%q", autonomy, forbidden, v)
			}
		}
	}

	fullCmd, err := checkProcess(TaskMeta{
		ID: "chk-full", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull, Workdir: dir,
	}, "true")
	if err != nil {
		t.Fatalf("full checkProcess: %v", err)
	}
	fullEnv := envSliceMap(fullCmd.Env)
	if v, ok := fullEnv["ARGO_HC_DISABLED"]; ok && v != "" {
		t.Fatalf("full checkProcess unexpectedly disabled HC: %q", v)
	}
	if fullEnv["ARGO_HC_SOCKET"] != "/tmp/live-argo-hc.sock" || fullEnv["ARGO_HERDR_CORE_SEED"] != "/tmp/live-seed" {
		t.Fatalf("full checkProcess lost herdr-core config: %v", fullEnv)
	}
	for _, forbidden := range []string{"HC_TERMINAL_ID", "HC_TERMINAL_SOCKET", "HC_SCOPE", "HC_SOCKET", "HC_SESSION"} {
		if v, ok := fullEnv[forbidden]; ok {
			t.Fatalf("full checkProcess leaked %s=%q", forbidden, v)
		}
	}
}

func TestConfirmTaskCheckAndMutationStripHCAndIsolateRestrictedChecks(t *testing.T) {
	if isolate(t) {
		return
	}
	r := newMutationRepo(t)
	t.Setenv("HC_TERMINAL_ID", "pane-confirm")
	t.Setenv("HC_SOCKET", "/tmp/live-hc.sock")
	t.Setenv("HC_SESSION", "live-sess")
	t.Setenv("ARGO_HC_SOCKET", "/tmp/live-argo-hc.sock")
	t.Setenv("ARGO_HERDR_CORE_SEED", "/tmp/live-seed")
	t.Setenv("ARGO_HC_DISABLED", "")
	t.Setenv("LOOM_RUN_ID", "caller-run")

	runnerEnvLog := filepath.Join(filepath.Dir(r.runner), "runner-hc.env")
	wrappedRunner := taskTestScript(t, filepath.Join(filepath.Dir(r.runner), "runner-wrap"), `env | grep -E '^(ARGO_HC_|ARGO_HERDR_CORE_|HC_|LOOM_)' > "`+runnerEnvLog+`" || true
exec "`+r.runner+`" "$@"`)

	// 1) ConfirmTaskCheck on a restricted workspace task.
	checkEnvLog := filepath.Join(filepath.Dir(r.runner), "confirmed-check.env")
	checkCmd := `env | grep -E '^(ARGO_HC_|ARGO_HERDR_CORE_|HC_|LOOM_)' > "` + checkEnvLog + `" || true`
	done := time.Now().UTC()
	checkDir := t.TempDir()
	writeTaskFixture(t, TaskMeta{
		ID: "confirm-hc", CLI: "dscc", Engine: "claude", Autonomy: AutonomyWorkspace,
		Workdir: checkDir, WriteRoot: checkDir, Status: TaskDone, Created: done, Finished: &done,
		Outcome:      OutcomeReportedDone,
		CheckSpec:    &TaskCheckSpec{Command: checkCmd, Source: CheckSourceRepo},
		Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
		Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: checkCmd, OK: true}}},
	}, "p")
	if _, err := ConfirmTaskCheck("confirm-hc", checkCmd, wrappedRunner); err != nil {
		t.Fatalf("ConfirmTaskCheck: %v", err)
	}
	awaitTaskCondition(t, func() bool {
		c := mustRead(t, "confirm-hc").Check
		return c != nil && c.State != checkRunning
	})

	chkRunnerEnv := envFileMap(t, runnerEnvLog)
	if chkRunnerEnv["ARGO_HC_SOCKET"] != "/tmp/live-argo-hc.sock" || chkRunnerEnv["ARGO_HERDR_CORE_SEED"] != "/tmp/live-seed" {
		t.Fatalf("_check runner lost ARGO_HC_SOCKET/SEED needed for DrainQueue: %v", chkRunnerEnv)
	}
	for _, forbidden := range []string{"HC_TERMINAL_ID", "HC_SOCKET", "HC_SESSION", "LOOM_RUN_ID", "ARGO_HC_DISABLED"} {
		if v, ok := chkRunnerEnv[forbidden]; ok && v != "" {
			t.Fatalf("_check runner leaked %s=%q", forbidden, v)
		}
	}
	chkChildEnv := envFileMap(t, checkEnvLog)
	if chkChildEnv["ARGO_HC_DISABLED"] != "1" {
		t.Fatalf("confirmed check child missing ARGO_HC_DISABLED=1: %v", chkChildEnv)
	}
	for _, forbidden := range []string{"HC_TERMINAL_ID", "HC_SOCKET", "HC_SESSION", "ARGO_HC_SOCKET", "ARGO_HERDR_CORE_SEED"} {
		if v, ok := chkChildEnv[forbidden]; ok {
			t.Fatalf("confirmed check child leaked %s=%q", forbidden, v)
		}
	}

	// 2) StartTaskMutation on a restricted workspace-shell task.
	_ = os.Remove(runnerEnvLog)
	mutEnvLog := filepath.Join(filepath.Dir(r.runner), "mutation-check.env")
	mutCmd := `env | grep -E '^(ARGO_HC_|ARGO_HERDR_CORE_|HC_|LOOM_)' > "` + mutEnvLog + `" || true
grep -q fixed 'impl/v?.txt'`
	real, _ := filepath.EvalSymlinks(r.wt)
	writeTaskFixture(t, TaskMeta{
		ID: "mutate-hc", CLI: "dscc", Engine: "claude", Autonomy: AutonomyShell,
		Workdir: real, Status: TaskDone, Created: done, Finished: &done, Outcome: OutcomeReportedDone,
		CheckSpec: &TaskCheckSpec{Command: mutCmd, Source: CheckSourceTask},
		Worktree:  &TaskWorktree{Repo: r.repo, Branch: "feat", Base: "master", BaseCommit: r.base, Path: r.wt},
	}, "p")
	offer := OfferMutation(mustRead(t, "mutate-hc"))
	if offer.Reason != "" {
		t.Fatalf("OfferMutation: %+v", offer)
	}
	if _, err := StartTaskMutation("mutate-hc", offer.Command, offer.Commit, wrappedRunner); err != nil {
		t.Fatalf("StartTaskMutation: %v", err)
	}
	awaitTaskCondition(t, func() bool {
		m := MutationView(mustRead(t, "mutate-hc"))
		return m != nil && m.State != MutationRunning
	})

	mutRunnerEnv := envFileMap(t, runnerEnvLog)
	for _, forbidden := range []string{"HC_TERMINAL_ID", "HC_SOCKET", "HC_SESSION", "LOOM_RUN_ID"} {
		if v, ok := mutRunnerEnv[forbidden]; ok && v != "" {
			t.Fatalf("_mutate runner leaked %s=%q", forbidden, v)
		}
	}
	mutChildEnv := envFileMap(t, mutEnvLog)
	if mutChildEnv["ARGO_HC_DISABLED"] != "1" {
		t.Fatalf("mutation check child missing ARGO_HC_DISABLED=1: %v", mutChildEnv)
	}
	for _, forbidden := range []string{"HC_TERMINAL_ID", "HC_SOCKET", "HC_SESSION", "ARGO_HC_SOCKET", "ARGO_HERDR_CORE_SEED"} {
		if v, ok := mutChildEnv[forbidden]; ok {
			t.Fatalf("mutation check child leaked %s=%q", forbidden, v)
		}
	}
}
