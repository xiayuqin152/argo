package providers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"loom/internal/hostenv"
	"loom/internal/paths"
)

// Admission of Argo checks (FT115-01). A default check is usually the
// repository's test command; started the moment a worker reports done it
// stacked on top of the task the freed slot let in. A check now waits for:
//   - a check slot: tasks.checks (default 2) checks run at once, in queue
//     order (priority, then when they began waiting);
//   - the machine-wide gate tasks use (admission.gate): the sampled CPU and
//     memory against tasks.maxCPU/maxMem, admitGap after the last admission
//     and maxLoad, so a check and a newly started task are admitted admitGap
//     apart, whichever comes first.
// Its runner waits; the record says checking with Queued and QueueMessage
// until it is admitted, so `task wait` keeps waiting and the card shows why.
// The check's time limit starts at admission.

// checkQueuePoll is how often a waiting check looks again.
var checkQueuePoll = 2 * time.Second

// A waiting check can be cancelled (BG192-01): CancelTaskCheck (loomd task
// check cancel, the card's button), StopTask on the ended task, a send or
// --again into the same checkout, or tasks.checkWait running out. Its runner
// sees it at its next look and returns without running it.

// ErrCheckNotQueued is a cancel of a check that is not waiting.
var ErrCheckNotQueued = errors.New("复核没有在排队（还没开始或已经在运行、已经结束）")

// errCheckCancelled is the waiting runner's way out.
var errCheckCancelled = errors.New("check cancelled")

// checkQueued reports a check waiting for its slot.
func checkQueued(c *TaskCheck) bool { return c != nil && c.State == checkRunning && c.Started.IsZero() }

// CheckInProgress reports a check that is queued or running and can still run
// (its runner is alive or about to start it). A check whose runner is gone is
// settled, exactly as checkWorktreeChecksIdle decides for reuse; deletion is
// stricter: every in-progress check keeps the checkout.
func CheckInProgress(t TaskMeta) bool { return HasCheck(t) && !CheckSettled(t) }

// CancelTaskCheck cancels id's check while it waits; why ends up in its
// error. A check that already runs is ErrCheckNotQueued.
func CancelTaskCheck(id, why string) (TaskMeta, error) {
	cap, err := callerTaskCapReadOnly()
	if err != nil {
		return TaskMeta{}, err
	}
	auth, err := callerTaskTeamAuth()
	if err != nil {
		return TaskMeta{}, err
	}
	var preTarget TaskMeta
	if auth.scoped {
		preTarget, err = auth.authorizeTaskReadOnly(id)
		if err != nil {
			return TaskMeta{}, err
		}
	} else if cap.restricted() {
		preTarget, err = ReadTaskReadOnly(id)
		if err != nil {
			return TaskMeta{}, err
		}
	}
	if cap.restricted() {
		if err := cap.checkTargetAutonomy("取消排队中的复核", preTarget); err != nil {
			return TaskMeta{}, err
		}
	}
	return cancelTaskCheckWithAuth(id, why, &auth, &cap)
}

// cancelTaskCheck cancels a queued check from already-authorized internal
// queue/continuation paths holding withQueueLock.
func cancelTaskCheck(id, why string) (TaskMeta, error) {
	return cancelTaskCheckWithAuth(id, why, nil, nil)
}

func cancelTaskCheckWithAuth(id, why string, auth *taskTeamAuth, cap *callerCap) (TaskMeta, error) {
	cancelled := false
	var authErr error
	t, err := updateTask(id, func(m *TaskMeta) bool {
		if err := auth.authorizeRun("task", id, m.Run); err != nil {
			authErr = err
			return false
		}
		if err := cap.checkTargetAutonomy("取消排队中的复核", *m); err != nil {
			authErr = err
			return false
		}
		if !checkQueued(m.Check) {
			return false
		}
		now := time.Now().UTC()
		m.Check.State, m.Check.Finished, m.Check.QueueMessage = checkCancelled, &now, ""
		m.Check.Error = firstNonEmpty(why, "已取消：没有运行")
		cancelled = true
		return true
	})
	if authErr != nil {
		return TaskMeta{}, authErr
	}
	if err == nil && !cancelled {
		err = ErrCheckNotQueued
	}
	return t, err
}

func stripTaskCallerEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		key, _, ok := strings.Cut(entry, "=")
		if ok {
			switch key {
			case "LOOM_TASK_ID", "LOOM_RUN_ID", "LOOM_RUN_DIR", "LOOM_LAUNCH_ID", "LOOM_TERMINAL_ID":
				continue
			}
		}
		out = append(out, entry)
	}
	return out
}

func lookupEnvValue(environ []string, name string) string {
	prefix := name + "="
	val := ""
	for _, entry := range environ {
		if v, ok := strings.CutPrefix(entry, prefix); ok {
			val = v
		}
	}
	return val
}

func hcDisabledInEnv(environ []string) bool {
	v := strings.TrimSpace(lookupEnvValue(environ, "ARGO_HC_DISABLED"))
	return v != "" && v != "0" && !strings.EqualFold(v, "false")
}

func stripEnvKey(environ []string, name string) []string {
	prefix := name + "="
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		if strings.HasPrefix(entry, prefix) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func safeSystemPath() string {
	if runtime.GOOS == "darwin" {
		return "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	}
	return "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
}

func allowlistedRunnerEnv(environ []string) []string {
	keys := enclosingWakerKeys()
	env := make([]string, 0, len(keys))
	for _, key := range keys {
		if val := lookupEnvValue(environ, key); val != "" {
			env = append(env, key+"="+val)
		}
	}
	return env
}

func isPrivateOwnedDir(dir string) bool {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	if info.Mode().Perm()&0o002 != 0 {
		return false
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return false
	}
	return true
}

// fallbackRestrictedRunnerEnv builds a minimal safe environment when a
// restricted caller has no live enclosing wrapper/runner ancestor (e.g. a
// reparented restricted task whose runner already exited). It pins PATH to a
// safe system path, only forwards XDG dirs matching the verified state layout,
// and never forwards arbitrary attacker-controlled ambient variables.
func fallbackRestrictedRunnerEnv(environ []string) []string {
	env := make([]string, 0, 20)
	emitted := make(map[string]bool, 20)
	emit := func(key, val string) {
		if val == "" || emitted[key] {
			return
		}
		emitted[key] = true
		env = append(env, key+"="+val)
	}

	home := lookupEnvValue(environ, "HOME")
	if home != "" && filepath.IsAbs(home) {
		emit("HOME", home)
	} else {
		home = ""
	}
	for _, key := range []string{
		"USER",
		"LOGNAME",
		"LANG",
		"LC_ALL",
		"LC_CTYPE",
		"LC_MESSAGES",
		"LC_COLLATE",
		"LC_NUMERIC",
		"LC_TIME",
		"LC_MONETARY",
		"TZ",
		"TERM",
		"ARGO_GO_TEST_OWNER",
		"ARGO_GO_TEST_SCOPE",
	} {
		emit(key, lookupEnvValue(environ, key))
	}
	if tmp := lookupEnvValue(environ, "TMPDIR"); tmp != "" && filepath.IsAbs(tmp) {
		emit("TMPDIR", tmp)
	}
	emit("PATH", safeSystemPath())

	canonHome := ""
	if home != "" {
		canonHome = canonicalPath(home)
	}
	verifiedStateDir, stateErr := paths.StateDir()
	canonVerifiedState := ""
	stateBase := ""
	stateParent := ""
	if stateErr == nil && verifiedStateDir != "" {
		canonVerifiedState = canonicalPath(verifiedStateDir)
		stateBase = filepath.Dir(canonVerifiedState)
		stateParent = filepath.Dir(stateBase)
		if v := lookupEnvValue(environ, "XDG_STATE_HOME"); v != "" && filepath.IsAbs(v) && canonicalPath(filepath.Join(v, "loom")) == canonVerifiedState {
			emit("XDG_STATE_HOME", v)
		} else if os.Getenv("XDG_STATE_HOME") != "" {
			if base := filepath.Dir(verifiedStateDir); filepath.IsAbs(base) {
				emit("XDG_STATE_HOME", base)
			}
		}
	}

	trustedStateRoot := ""
	if stateParent != "" && filepath.Base(stateBase) == "state" &&
		stateParent != "/" && stateParent != canonicalPath(os.TempDir()) &&
		(canonHome == "" || stateParent != canonicalPath(filepath.Join(canonHome, ".local"))) &&
		isPrivateOwnedDir(stateParent) {
		trustedStateRoot = stateParent
	}

	matchesLayout := func(val string, homeSubs, rootSubs []string) bool {
		if val == "" || !filepath.IsAbs(val) {
			return false
		}
		canon := canonicalPath(val)
		if canonHome != "" {
			for _, sub := range homeSubs {
				if canon == canonicalPath(filepath.Join(canonHome, sub)) {
					return true
				}
			}
		}
		if trustedStateRoot != "" {
			for _, sub := range rootSubs {
				if canon == canonicalPath(filepath.Join(trustedStateRoot, sub)) {
					return true
				}
			}
		}
		return false
	}

	configHomeSubs := []string{".config"}
	cacheHomeSubs := []string{".cache"}
	dataHomeSubs := []string{filepath.Join(".local", "share")}
	if runtime.GOOS == "darwin" {
		configHomeSubs = append(configHomeSubs, filepath.Join("Library", "Application Support"))
		cacheHomeSubs = append(cacheHomeSubs, filepath.Join("Library", "Caches"))
		dataHomeSubs = append(dataHomeSubs, filepath.Join("Library", "Application Support"))
	}
	if v := lookupEnvValue(environ, "XDG_CONFIG_HOME"); matchesLayout(v, configHomeSubs, []string{"config"}) {
		emit("XDG_CONFIG_HOME", v)
	}
	if v := lookupEnvValue(environ, "XDG_CACHE_HOME"); matchesLayout(v, cacheHomeSubs, []string{"cache"}) {
		emit("XDG_CACHE_HOME", v)
	}
	if v := lookupEnvValue(environ, "XDG_DATA_HOME"); matchesLayout(v, dataHomeSubs, []string{"share", "data"}) {
		emit("XDG_DATA_HOME", v)
	}
	if v := lookupEnvValue(environ, "XDG_RUNTIME_DIR"); v != "" && filepath.IsAbs(v) {
		canon := canonicalPath(v)
		defaultRuntime := canonicalPath(fmt.Sprintf("/run/user/%d", os.Getuid()))
		if (canon == defaultRuntime && isPrivateOwnedDir(canon)) ||
			(trustedStateRoot != "" && (canon == canonicalPath(filepath.Join(trustedStateRoot, "run")) || canon == canonicalPath(filepath.Join(trustedStateRoot, "runtime")))) {
			emit("XDG_RUNTIME_DIR", v)
		}
	}

	for _, key := range extraEnclosingWakerEnvKeys {
		emit(key, lookupEnvValue(environ, key))
	}
	if testFallbackRunnerEnvHook != nil {
		return testFallbackRunnerEnvHook(environ, env)
	}
	return env
}

// testFallbackRunnerEnvHook is nil in production. Package tests install a hook
// so testisolate's private PATH/XDG fixture directories stay valid for
// TestTaskRunnerProcess without relaxing production fallbackRestrictedRunnerEnv.
var testFallbackRunnerEnvHook func(environ []string, env []string) []string

func shouldSanitizeRunnerDrainTarget(source *TaskMeta, target TaskMeta) bool {
	if source == nil {
		return false
	}
	if target.Autonomy == AutonomyFull || target.Autonomy == "" || !ValidAutonomy(target.Autonomy) {
		return true
	}
	if source.Autonomy == "" || !ValidAutonomy(source.Autonomy) || !autonomyWithin(target.Autonomy, source.Autonomy) {
		return true
	}
	if target.Run != source.Run || target.Team != source.Team {
		return true
	}
	return false
}

func detachedTaskRunnerEnvForTarget(environ []string, caller drainCallerScope, target TaskMeta) []string {
	if !caller.restricted {
		env := detachedTaskRunnerEnv(environ)
		if shouldSanitizeRunnerDrainTarget(caller.runnerSource, target) {
			return allowlistedRunnerEnv(env)
		}
		return env
	}
	return detachedTaskRunnerEnvForCaller(environ, caller)
}

func detachedTaskRunnerEnvForCaller(environ []string, caller drainCallerScope) []string {
	if !caller.restricted {
		env := detachedTaskRunnerEnv(environ)
		if caller.runnerSource != nil {
			return allowlistedRunnerEnv(env)
		}
		return env
	}
	if caller.hasEnclosingEnv {
		return detachedWakerEnvForCaller(environ, caller)
	}
	return fallbackRestrictedRunnerEnv(environ)
}

// enclosingWakerEnvKeys is the strict allowlist of environment variables copied
// via procid.Env from the verified enclosing wrapper/runner process when a
// restricted caller starts a detached task runner (`task _run`, `task _check`)
// or an offline reparented global `task _drain` waker.
// Never forward arbitrary keys from a restricted caller's os.Environ().
var enclosingWakerEnvKeys = []string{
	"HOME",
	"USER",
	"LOGNAME",
	"SHELL",
	"PATH",
	"XDG_STATE_HOME",
	"XDG_CONFIG_HOME",
	"XDG_DATA_HOME",
	"XDG_CACHE_HOME",
	"XDG_RUNTIME_DIR",
	"DBUS_SESSION_BUS_ADDRESS",
	"TMPDIR",
	"TERM",
	"LANG",
	"LC_ALL",
	"LC_CTYPE",
	"LC_MESSAGES",
	"LC_COLLATE",
	"LC_NUMERIC",
	"LC_TIME",
	"LC_MONETARY",
	"TZ",
	"ARGO_HC_SOCKET",
	"ARGO_HERDR_CORE_SEED",
	"ARGO_HERDR_CORE_BIN",
	"ARGO_HC_DISABLED",
	"ARGO_GO_TEST_OWNER",
	"ARGO_GO_TEST_SCOPE",
}

// extraEnclosingWakerEnvKeys is populated only by package tests to allow test
// harness keys from the enclosing ancestor without embedding test-switch names
// in production code.
var extraEnclosingWakerEnvKeys []string

func enclosingWakerKeys() []string {
	if len(extraEnclosingWakerEnvKeys) == 0 {
		return enclosingWakerEnvKeys
	}
	keys := make([]string, 0, len(enclosingWakerEnvKeys)+len(extraEnclosingWakerEnvKeys))
	keys = append(keys, enclosingWakerEnvKeys...)
	keys = append(keys, extraEnclosingWakerEnvKeys...)
	return keys
}

// detachedWakerEnvForCaller builds a strictly allowlisted environment for an
// offline queue waker started on behalf of a restricted caller's own in-scope
// time-held task. Every emitted variable comes solely from the verified
// enclosing wrapper/runner process's environment (procid.Env) and is emitted
// only when present and non-empty, preventing a restricted caller's ambient
// os.Environ() from poisoning unrelated AutonomyFull tasks drained later.
func detachedWakerEnvForCaller(environ []string, caller drainCallerScope) []string {
	if !caller.restricted {
		return detachedTaskRunnerEnv(environ)
	}
	if !caller.hasEnclosingEnv {
		return []string{}
	}
	keys := enclosingWakerKeys()
	env := make([]string, 0, len(keys))
	for _, key := range keys {
		if val := caller.enclosingEnv[key]; val != "" {
			env = append(env, key+"="+val)
		}
	}
	return env
}

// detachedTaskRunnerEnv prepares the environment for a trusted detached Argo
// helper (`task _run`, `task _check`, `task _mutate`, `task _drain`). It strips
// inherited HC_* pane variables and caller LOOM_* identity variables while
// keeping ARGO_HC_SOCKET and ARGO_HERDR_CORE_* intact so finishing non-full
// runners and queue wakers can drain queued AutonomyFull tasks cleanly.
// Untrusted worker and check children enforce per-task herdr-core isolation via
// hostenv.StripTaskHC.
//
// When a restricted background task worker itself invokes a command that drains
// the queue or starts a waker, its inherited ARGO_HC_DISABLED came from
// StripTaskHC(..., false) (task-scoped) rather than the operator; drop it so
// unrelated queued AutonomyFull tasks are not poisoned (non-full tasks always
// re-apply ARGO_HC_DISABLED=1 inside runTaskAttempt and checkProcess).
func detachedTaskRunnerEnv(environ []string) []string {
	claimed := lookupEnvValue(environ, envTaskID)
	env := hostenv.StripHC(stripTaskCallerEnv(environ))
	if hcDisabledInEnv(env) {
		if level, _, err := TaskCapOfReadOnly(os.Getpid(), claimed); err == nil && level != "" && level != AutonomyFull {
			env = stripEnvKey(env, "ARGO_HC_DISABLED")
		}
	}
	return env
}

func isRestrictedOrTeamTask(t TaskMeta) bool {
	return t.Autonomy != AutonomyFull || t.Run != "" || t.Team != ""
}

// drainQueueFromCheck triggers queue draining outside the checking runner's
// process tree: on hosts without systemd user scopes, the check runner's PID
// stays indexed for PID-ancestry autonomy/L3 checks while the check runs, so
// spawning unrelated queued task runners directly as children of this runner
// would falsely cap or mark them ambiguous.
func drainQueueFromCheck() error {
	return drainQueueFromCheckFor("")
}

func drainQueueFromCheckFor(sourceID string) error {
	tasks, err := ListTasks()
	if err != nil {
		return err
	}
	var queued *TaskMeta
	var sourceTask *TaskMeta
	for i := range tasks {
		if sourceID != "" && tasks[i].ID == sourceID {
			sourceTask = &tasks[i]
		}
		if queued == nil && tasks[i].Status == TaskQueued && !tasks[i].Ended() && (tasks[i].BlockedReason == "" || tasks[i].StopRequested) {
			queued = &tasks[i]
		}
	}
	if queued == nil {
		return nil
	}
	restrictedSource := sourceTask == nil || isRestrictedOrTeamTask(*sourceTask)
	if restrictedSource && wakeDaemonQueue(context.Background()) {
		return nil
	}
	dir, err := TasksDir()
	if err != nil {
		return err
	}
	executable, err := taskExecutable(*queued)
	if err != nil {
		return err
	}
	// A short-lived shell forks a detached subshell and exits immediately; the
	// pipe EOF wait guarantees sh has been reaped and the grandchild has been
	// reparented outside this check runner's PID ancestry before execing
	// `task _drain --once`, without contending on .drain.lock.
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	logPath := filepath.Join(dir, ".drain.log")
	sh := exec.Command("/bin/sh", "-c", `(exec 0</dev/null 1>>"$2" 2>&1; IFS= read -r _ <&3 || true; exec 3<&-; exec "$1" task _drain --once) &`, "argo-check-drain", executable, logPath)
	sh.Dir = dir
	if restrictedSource {
		sh.Env = allowlistedRunnerEnv(detachedTaskRunnerEnv(os.Environ()))
	} else {
		sh.Env = detachedTaskRunnerEnv(os.Environ())
	}
	sh.ExtraFiles = []*os.File{r}
	sh.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	runErr := sh.Run()
	_ = r.Close()
	_ = w.Close()
	return runErr
}

// waitCheckSlot blocks until id's check is admitted and returns its start.
// The task queue is drained once, after the admission or while the check
// waits: a free task slot must not wait behind a check, and admitGap spaces
// the two.
func waitCheckSlot(id string) (time.Time, error) {
	drained := false
	drain := func() {
		if !drained {
			drained = true
			if err := drainQueueFromCheckFor(id); err != nil {
				fmt.Fprintln(os.Stderr, "argo task: drain queue:", err)
			}
		}
	}
	for {
		caller, err := resolveDrainCaller()
		if err != nil {
			return time.Time{}, err
		}
		warmTaskUsageForAdmission(context.Background(), caller)
		var started, wake time.Time
		var message string
		err = withQueueLock(func() (err error) {
			started, message, wake, err = admitCheckLockedWithCaller(id, caller)
			return err
		})
		if errors.Is(err, errCheckCancelled) {
			drain()
			return time.Time{}, err
		}
		if err != nil {
			return started, err
		}
		if !started.IsZero() {
			drain()
			return started, nil
		}
		if _, err := updateTask(id, func(m *TaskMeta) bool {
			if !checkQueued(m.Check) || m.Check.QueueMessage == message {
				return false
			}
			m.Check.QueueMessage = message
			return true
		}); err != nil {
			return time.Time{}, err
		}
		drain()
		time.Sleep(min(max(time.Until(wake), 50*time.Millisecond), checkQueuePoll))
	}
}

// admitCheckLocked decides under the queue lock: the start time when id's
// check may start now (recorded on the task), else why not and when to look
// again.
func admitCheckLocked(id string) (started time.Time, message string, wake time.Time, err error) {
	return admitCheckLockedWithCaller(id, drainCallerScope{})
}

func admitCheckLockedWithCaller(id string, caller drainCallerScope) (started time.Time, message string, wake time.Time, err error) {
	limits, err := loadTaskLimitsForCaller(caller)
	if err != nil {
		return time.Time{}, "", time.Time{}, err
	}
	tasks, err := ListTasks()
	if err != nil {
		return time.Time{}, "", time.Time{}, err
	}
	now := time.Now()
	running := 0
	var waiting []TaskMeta
	for _, t := range tasks {
		if t.ID != id {
			continue
		}
		if !checkQueued(t.Check) {
			return time.Time{}, "", time.Time{}, errCheckCancelled
		}
		if q := t.Check.Queued; limits.CheckWait > 0 && q != nil && now.Sub(*q) >= limits.CheckWait {
			if _, err := cancelTaskCheck(id, fmt.Sprintf("排队超过 %s 没能开始，已放弃（没有运行）", limits.CheckWait)); err != nil && !errors.Is(err, ErrCheckNotQueued) {
				return time.Time{}, "", time.Time{}, err
			}
			return time.Time{}, "", time.Time{}, errCheckCancelled
		}
	}
	for _, t := range tasks {
		c := t.Check
		if c == nil || c.State != checkRunning || t.ID != id && !taskRunnerAlive(t) {
			continue
		}
		if c.Started.IsZero() {
			waiting = append(waiting, t)
		} else {
			running++
		}
	}
	since := func(t TaskMeta) time.Time {
		if t.Check.Queued != nil {
			return *t.Check.Queued
		}
		return t.Created
	}
	slices.SortStableFunc(waiting, func(a, b TaskMeta) int {
		if ra, rb := limits.queueRank(a.Priority, since(a), now), limits.queueRank(b.Priority, since(b), now); ra != rb {
			return ra - rb
		}
		return since(a).Compare(since(b))
	})
	ahead := slices.IndexFunc(waiting, func(t TaskMeta) bool { return t.ID == id })
	var why []string
	wake = now.Add(checkQueuePoll)
	if ahead > 0 {
		why = append(why, fmt.Sprintf("前面 %d 个", ahead))
	}
	if running >= limits.Checks {
		why = append(why, fmt.Sprintf("等复核名额（已运行 %d/%d）", running, limits.Checks))
	}
	admit := admission{limits: limits}
	if len(why) == 0 {
		reason, msg, err := admit.gate(context.Background())
		if err != nil {
			return time.Time{}, "", time.Time{}, err
		}
		if reason == QueueGap {
			wake = admit.lastAdmitted().Add(limits.AdmitGap)
		}
		if reason != "" {
			why = append(why, msg)
		}
	}
	if len(why) > 0 {
		return time.Time{}, strings.Join(why, " · "), wake, nil
	}
	started = now.UTC()
	admittedNow := false
	if _, err := updateTask(id, func(m *TaskMeta) bool {
		if !checkQueued(m.Check) {
			return false // cancelled meanwhile
		}
		m.Check.Started, m.Check.QueueMessage = started, ""
		admittedNow = true
		return true
	}); err != nil {
		return time.Time{}, "", time.Time{}, err
	}
	if !admittedNow {
		return time.Time{}, "", time.Time{}, errCheckCancelled
	}
	admit.admitted()
	return started, "", time.Time{}, nil
}
