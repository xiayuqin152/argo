package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/hostres"
	"loom/internal/paths"
	"loom/internal/procid"
)

// v1.25 item 3: background tasks share a global concurrency limit (default
// 10) and may have per-CLI limits. A task over either limit waits as
// TaskQueued and is started by the first finishing task (or by any `loomd
// task` command). Configuration lives in ~/.config/loom/config.json:
//
//	{"tasks": {"limit": 10, "limits": {"claude": 4, "mycli": 2}, "maxLoad": 0.7,
//	           "checks": 2, "checkWait": "30m", "ageAfter": "15m", "admitGap": "20s"}}
//
// "limits" keys match a task's CLI command or its engine, case-insensitively.
// "maxLoad" (UD-01 step 4, default off) holds new tasks while the 1-minute
// load average per CPU is at or above it; running tasks are never affected.
// A queued task records why it waits in QueueReason/QueueMessage.
//
// "maxCPU" and "maxMem" (FT25-02, 0–1, default 0.75 and 0.50: the user's
// 「CPU 75% 以下、内存 50% 以下」) are the dispatch limits. The machine
// monitor and the status bar draw them as their 「偏高」 line, and admission
// now enforces the same numbers (FT20-02): a new task waits while the
// sampled CPU busy share or the real used memory (total − available, not
// including page cache) is at or above them. The sample is hostres.ReadUsage,
// the monitor's own counters; it is not the load average. A task queued for
// either reason is woken by the same 30 s queue waker, and a machine that
// cannot be sampled queues new work with an explicit reason instead of
// starting blind. Each admission drops the sample, so a batch never starts
// on one reading taken before its first task. Running tasks are never
// affected.
// FT109-01: the queue starts high-priority tasks first (--priority high, or
// a role's default); a normal task queued for ageAfter counts as high. With
// maxLoad on, two admissions are at least admitGap apart, so the 1-minute
// load can show the last one before the gate lets the next in: freed slots
// are handed out one by one, not all at once.
// FT115-01: an Argo check is admitted the same way, with its own limit
// "checks" (taskcheck_queue.go).
const (
	defaultTaskLimit  = 10
	defaultCheckLimit = 2
	defaultAgeAfter   = 15 * time.Minute
	defaultAdmitGap   = 20 * time.Second
	defaultCheckWait  = 30 * time.Minute
	DefaultMaxCPU     = 0.75
	DefaultMaxMem     = 0.50
	// Passive upstream gate defaults: hinting is always on, automatic task
	// admission control is opt-in.
	DefaultUpstreamErrors   = 5
	DefaultUpstreamSessions = 3
	DefaultUpstreamHold     = 10 * time.Minute
	// taskStartupGrace keeps a just-dispatched task counted while its runner is
	// being spawned (the runner publishes its PID under the task lock).
	taskStartupGrace = 2 * time.Second
)

// Queue reasons (TaskMeta.QueueReason). A per-CLI limit is "limit:" plus the
// CLI command or engine the configured limit matched, e.g. "limit:mycli".
const (
	QueueAfter      = "after"
	QueueBackoff    = "backoff" // an automatic continuation waits after an upstream failure
	QueueLimitTotal = "limit:total"
	QueueLoad       = "load"
	QueueGap        = "gap" // the last admission was less than admitGap ago
	// QueueCPU and QueueMem: the machine's sampled CPU busy share or used
	// memory is at or above tasks.maxCPU / tasks.maxMem (FT20-02).
	QueueCPU = "cpu"
	QueueMem = "mem"
	// QueueSample: the machine cannot be sampled, so new work waits instead
	// of starting blind; the queue waker retries every taskLoadRecheck.
	QueueSample = "sample"
	// QueueUpstream: passive native errors have triggered the opt-in upstream
	// admission gate; no new background task starts during the hold.
	QueueUpstream = "upstream"
	// QueueCheck: an Argo check is running in the task's directory (BG55-02).
	QueueCheck = "check"
	// QueueTierReserved: shared global slots are held in reserve for configured
	// frontier/high-rank model tiers so flat L0 fan-out cannot starve deep nodes.
	QueueTierReserved = "reserve:tier"
)

// Task priorities (TaskMeta.Priority); "" is normal.
const PriorityHigh = "high"

// normalPriority checks a --priority / role value and stores normal as "".
func normalPriority(p string) (string, error) {
	switch strings.TrimSpace(p) {
	case "", "normal":
		return "", nil
	case PriorityHigh:
		return PriorityHigh, nil
	}
	return "", fmt.Errorf("优先级 %q 不合法（high 或 normal）", p)
}

// Upstream modes shared by admission and the script gate.
const (
	UpstreamOpen     = "open"
	UpstreamHold     = "hold"
	UpstreamRecovery = "recovery"
)

// UpstreamGate is one passive admission decision. Recovery allows Limit
// background tasks rather than restoring the whole pool at once.
type UpstreamGate struct {
	Allowed bool      `json:"allowed"`
	Mode    string    `json:"mode"`
	Reason  string    `json:"reason,omitempty"`
	Limit   int       `json:"limit"`
	WaitSec int64     `json:"waitSec"`
	RetryAt time.Time `json:"retryAt,omitzero"`
}

var upstreamGate = func() (UpstreamGate, error) { return UpstreamGate{Allowed: true, Mode: UpstreamOpen, Limit: 1}, nil }

// SetUpstreamGate connects the native usage index to admission without an
// import cycle. The daemon installs it at startup; tests install a fixture.
func SetUpstreamGate(fn func() (UpstreamGate, error)) { upstreamGate = fn }

// TaskLoad is one reading of the machine's load for admission.
type TaskLoad struct {
	One  float64 // 1-minute load average
	CPUs int
}

// readTaskLoad is replaced by tests.
var readTaskLoad = func() (TaskLoad, error) {
	l, err := hostres.ReadLoad()
	return TaskLoad{One: l.One, CPUs: runtime.NumCPU()}, err
}

// TaskUsage is one reading of the machine for admission: CPU busy and
// memory used, in percent (hostres.ReadUsage).
type TaskUsage struct {
	CPU, Mem float64
}

// readTaskUsage is replaced by tests.
var readTaskUsage = defaultReadTaskUsage

// taskUsageSampleSpan matches hostres's CPU sampling window. A cached sample
// younger than this is shared by concurrent read-only queries and blocking
// rechecks; any admission invalidates it so the next task never starts on a
// reading taken before the previous task.
const (
	taskUsageSampleSpan = 500 * time.Millisecond
	// taskUsageWarmAge is below hostres's 10s baseline reuse window; warming
	// one second before the window expires keeps the next hostres call from
	// taking a fresh 500ms baseline inside .queue.lock.
	taskUsageWarmAge = 9 * time.Second
)

func defaultSampleHostTaskUsage(ctx context.Context) (TaskUsage, error) {
	u, err := hostres.ReadUsageContext(ctx)
	if err != nil {
		return TaskUsage{}, err
	}
	return TaskUsage{CPU: u.CPUPercent, Mem: u.MemPercent}, nil
}

var (
	// sampleHostTaskUsage is the production hostres call; tests may replace
	// it to observe the cache without touching the machine.
	sampleHostTaskUsage = defaultSampleHostTaskUsage
	taskUsageCache      struct {
		mu    sync.Mutex
		gen   uint64
		at    time.Time
		usage TaskUsage
	}
	taskUsageGate = make(chan struct{}, 1)
)

var (
	defaultTaskUsageReadPC = fmt.Sprintf("%p", defaultReadTaskUsage)
	defaultTaskUsageHostPC = fmt.Sprintf("%p", defaultSampleHostTaskUsage)
)

// taskUsageHooksDefault reports whether neither test hook replaced the
// production reader. Warmup is skipped when either hook is replaced so tests
// keep their own call counts and sampling.
func taskUsageHooksDefault() bool {
	return readTaskUsage != nil && sampleHostTaskUsage != nil &&
		fmt.Sprintf("%p", readTaskUsage) == defaultTaskUsageReadPC &&
		fmt.Sprintf("%p", sampleHostTaskUsage) == defaultTaskUsageHostPC
}

// defaultReadTaskUsage samples CPU/memory through hostres with a short
// process-wide cache shared by concurrent read-only queries and blocking
// rechecks. Admission calls invalidate the cache after every task or check
// admission so the next admission reads the machine again instead of reusing
// a reading taken before the started task. hostres itself reuses a baseline
// for up to 10s, so a call after the 500ms cache window measures without
// sleeping; only a cold baseline or one older than 10s waits 500ms.
func defaultReadTaskUsage(ctx context.Context) (TaskUsage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case taskUsageGate <- struct{}{}:
	case <-ctx.Done():
		return TaskUsage{}, ctx.Err()
	}
	defer func() { <-taskUsageGate }()
	now := time.Now()
	taskUsageCache.mu.Lock()
	if !taskUsageCache.at.IsZero() && now.Sub(taskUsageCache.at) < taskUsageSampleSpan {
		usage := taskUsageCache.usage
		taskUsageCache.mu.Unlock()
		return usage, nil
	}
	gen := taskUsageCache.gen
	taskUsageCache.mu.Unlock()
	usage, err := sampleHostTaskUsage(ctx)
	if err != nil {
		return TaskUsage{}, err
	}
	taskUsageCache.mu.Lock()
	if taskUsageCache.gen == gen {
		taskUsageCache.at = time.Now()
		taskUsageCache.usage = usage
	}
	taskUsageCache.mu.Unlock()
	return usage, nil
}

// invalidateTaskUsageCache drops the cached sample and bumps the generation so
// an in-flight sample started before an admission is never stored afterwards.
func invalidateTaskUsageCache() {
	taskUsageCache.mu.Lock()
	taskUsageCache.gen++
	taskUsageCache.at = time.Time{}
	taskUsageCache.usage = TaskUsage{}
	taskUsageCache.mu.Unlock()
}

func taskUsageWarmDue() bool {
	taskUsageCache.mu.Lock()
	due := taskUsageCache.at.IsZero() || time.Since(taskUsageCache.at) >= taskUsageWarmAge
	taskUsageCache.mu.Unlock()
	return due
}

// warmTaskUsage takes the first hostres CPU baseline before the queue lock
// when dispatch limits are active, queued work exists and tests have not
// replaced either sampling hook. It is called only by real queue-drain entry
// points before they acquire .queue.lock.
func warmTaskUsage(ctx context.Context, caller drainCallerScope) {
	warmTaskUsageOpt(ctx, caller, true)
}

// warmTaskUsageForAdmission warms a cold hostres CPU baseline before an
// admission lock when the caller itself is about to admit a new task or check
// (even when no older task is queued yet).
func warmTaskUsageForAdmission(ctx context.Context, caller drainCallerScope) {
	warmTaskUsageOpt(ctx, caller, false)
}

func warmTaskUsageOpt(ctx context.Context, caller drainCallerScope, requireQueued bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil || !taskUsageHooksDefault() || !taskUsageWarmDue() {
		return
	}
	// Do not start a 500ms cold sample under a short poll deadline (such as
	// waitTasks' 100ms ready-peer grace): it would expire ctx before
	// drainTasksLocked can record fast dependency/cancellation transitions.
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < taskUsageSampleSpan+100*time.Millisecond {
		return
	}
	limits, err := loadTaskLimitsForCaller(caller)
	if err != nil || limits.MaxCPU <= 0 && limits.MaxMem <= 0 {
		return
	}
	if requireQueued && !hasQueuedTasks() {
		return
	}
	_, _ = readTaskUsage(ctx)
}

// TaskLimits is the parsed "tasks" section of config.json.
type TaskLimits struct {
	Total        int
	Per          map[string]int
	TierReserved map[string]int
	TierLimits   map[string]int
	// MaxLoad is the load average per CPU at which new tasks wait; 0 is off.
	MaxLoad float64
	// MaxCPU and MaxMem are the dispatch limits (share of all CPUs busy, of
	// memory used), 0–1. LoadTaskLimits always fills them (defaults
	// DefaultMaxCPU/DefaultMaxMem), so admission enforces them for every
	// config; only a zero-value TaskLimits built by a test has them off.
	MaxCPU, MaxMem float64
	// Checks is how many Argo checks run at once (FT115-01).
	Checks int
	// AgeAfter turns a normal queued task high; 0 never.
	AgeAfter time.Duration
	// AdmitGap is the least time between two admissions while MaxLoad is on;
	// 0 is off.
	AdmitGap time.Duration
	// CheckWait is how long a check may wait for its slot before it gives
	// up (BG192-01); 0 waits without a limit.
	CheckWait time.Duration
	// Upstream enables the passive error gate. Errors and Sessions are the
	// multi-session burst threshold; UpstreamHold is both the hold and recovery
	// window. It is off by default.
	Upstream         bool
	UpstreamErrors   int
	UpstreamSessions int
	UpstreamHold     time.Duration
}

// LimitFor returns the per-CLI limit that applies to t and whether it was
// matched by the engine rather than the exact command.
func (l TaskLimits) LimitFor(t TaskMeta) (limit int, byEngine bool, ok bool) {
	for k, v := range l.Per {
		if strings.EqualFold(k, t.CLI) {
			return v, false, true
		}
	}
	for k, v := range l.Per {
		if strings.EqualFold(k, t.Engine) {
			return v, true, true
		}
	}
	return 0, false, false
}

func taskEffectiveRank(t TaskMeta) int {
	if t.TierRank > 0 {
		return t.TierRank
	}
	if t.Model != "" {
		return initialModelTier(t.Model).Rank
	}
	return 0
}

func tierRankAlias(key string) int {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "frontier", "rank:1":
		return 1
	case "rank:2":
		return 2
	case "rank:3":
		return 3
	default:
		return 0
	}
}

func canonicalTierKey(key string) string {
	k := strings.ToLower(strings.TrimSpace(key))
	if r := tierRankAlias(k); r > 0 {
		return fmt.Sprintf("rank:%d", r)
	}
	return k
}

func matchesTierKey(key string, t TaskMeta) bool {
	k := strings.TrimSpace(key)
	if k == "" {
		return false
	}
	if t.Tier != "" && strings.EqualFold(k, t.Tier) {
		return true
	}
	if aliasRank := tierRankAlias(k); aliasRank > 0 {
		return taskEffectiveRank(t) == aliasRank
	}
	return false
}

// TierLimitFor returns the per-tier limit applying to t (exact Tier ID first,
// then canonical rank alias such as "frontier" / "rank:1").
func (l TaskLimits) TierLimitFor(t TaskMeta) (key string, limit int, ok bool) {
	if t.Tier != "" {
		for k, v := range l.TierLimits {
			if strings.EqualFold(k, t.Tier) {
				return k, v, true
			}
		}
	}
	rank := taskEffectiveRank(t)
	if rank > 0 {
		// Deterministic lowest limit if a caller constructed an unparsed struct
		// with both "frontier" and "rank:1".
		bestKey := ""
		bestLim := 0
		for k, v := range l.TierLimits {
			if tierRankAlias(k) == rank {
				if bestKey == "" || v < bestLim || (v == bestLim && k < bestKey) {
					bestKey, bestLim = k, v
				}
			}
		}
		if bestKey != "" {
			return bestKey, bestLim, true
		}
	}
	return "", 0, false
}

func (l TaskLimits) effectiveTierCap(rk string, rv int) int {
	ck := canonicalTierKey(rk)
	for lk, lv := range l.TierLimits {
		if canonicalTierKey(lk) == ck && lv < rv {
			rv = lv
		}
	}
	return rv
}

func (l TaskLimits) neededReservedForOther(active []TaskMeta, t TaskMeta) int {
	if l.Total <= 0 || len(l.TierReserved) == 0 {
		return 0
	}
	rankRem := map[int]int{}
	exactByRankRem := map[int]int{}
	unrankedExactRem := 0
	for rk, rv := range l.TierReserved {
		rv = l.effectiveTierCap(rk, rv)
		if rv <= 0 || matchesTierKey(rk, t) {
			continue
		}
		used := 0
		for _, a := range active {
			if !a.waitingSlot && matchesTierKey(rk, a) {
				used++
			}
		}
		rem := max(0, rv-used)
		if rem == 0 {
			continue
		}
		if ar := tierRankAlias(rk); ar > 0 {
			if rem > rankRem[ar] {
				rankRem[ar] = rem
			}
			continue
		}
		// Infer rank of exact tier ID if known so exact + rank-alias reservations
		// for the same rank coalesce instead of double-stranding slots.
		subRank := initialModelTier(rk).Rank
		if subRank == 0 {
			for _, a := range active {
				if strings.EqualFold(a.Tier, rk) && taskEffectiveRank(a) > 0 {
					subRank = taskEffectiveRank(a)
					break
				}
			}
		}
		if subRank > 0 {
			exactByRankRem[subRank] += rem
		} else {
			unrankedExactRem += rem
		}
	}
	needed := unrankedExactRem
	for r := 1; r <= 3; r++ {
		needed += max(rankRem[r], exactByRankRem[r])
	}
	return needed
}

func slotOccupiedCount(active []TaskMeta) int {
	n := 0
	for _, a := range active {
		if !a.waitingSlot {
			n++
		}
	}
	return n
}

// Fits reports whether one more t may start given the active tasks.
func (l TaskLimits) Fits(active []TaskMeta, t TaskMeta) bool {
	reason, _ := l.limitHold(active, t)
	return reason == ""
}

// limitHold is why the concurrency limits keep t queued, or "" when it fits.
func (l TaskLimits) limitHold(active []TaskMeta, t TaskMeta) (reason, message string) {
	occupied := slotOccupiedCount(active)
	if l.Total > 0 && occupied >= l.Total {
		return QueueLimitTotal, fmt.Sprintf("等总名额（已运行 %d/%d）", occupied, l.Total)
	}
	if tierKey, tierLim, ok := l.TierLimitFor(t); ok {
		sameTier := 0
		for _, a := range active {
			if !a.waitingSlot && matchesTierKey(tierKey, a) {
				sameTier++
			}
		}
		if sameTier >= tierLim {
			return "limit:tier:" + tierKey, fmt.Sprintf("等档位 %s 名额（已运行 %d/%d）", tierKey, sameTier, tierLim)
		}
	}
	if neededOther := l.neededReservedForOther(active, t); neededOther > 0 && occupied+neededOther >= l.Total {
		return QueueTierReserved, fmt.Sprintf("为高阶档位预留名额（已运行 %d/%d，预留 %d）", occupied, l.Total, neededOther)
	}
	limit, byEngine, ok := l.LimitFor(t)
	if !ok {
		return "", ""
	}
	same := 0
	for _, a := range active {
		if a.waitingSlot {
			continue
		}
		if byEngine && strings.EqualFold(a.Engine, t.Engine) || !byEngine && strings.EqualFold(a.CLI, t.CLI) {
			same++
		}
	}
	if same < limit {
		return "", ""
	}
	key := t.CLI
	if byEngine {
		key = t.Engine
	}
	return "limit:" + key, fmt.Sprintf("等 %s 名额（已运行 %d/%d）", key, same, limit)
}

// loadHold is why the load keeps new tasks queued, or "" when it allows them.
func (l TaskLimits) loadHold(load TaskLoad) (reason, message string) {
	if l.MaxLoad <= 0 || load.CPUs <= 0 || load.One/float64(load.CPUs) < l.MaxLoad {
		return "", ""
	}
	return QueueLoad, fmt.Sprintf("负载 %.1f/%d 超过阈值 %.2f", load.One, load.CPUs, l.MaxLoad)
}

// usageHold is why the sampled CPU or memory keeps new work queued, or ""
// when both are below their dispatch limits (the same numbers the monitor
// draws as the 「派活上限」 line). At the limit counts as over.
func (l TaskLimits) usageHold(u TaskUsage) (reason, message string) {
	if l.MaxCPU > 0 && u.CPU >= l.MaxCPU*100 {
		return QueueCPU, fmt.Sprintf("CPU 占用 %.1f%% 超过派活上限 %s", u.CPU, LoadText(l.MaxCPU))
	}
	if l.MaxMem > 0 && u.Mem >= l.MaxMem*100 {
		return QueueMem, fmt.Sprintf("内存占用 %.1f%% 超过派活上限 %s", u.Mem, LoadText(l.MaxMem))
	}
	return "", ""
}

// admission reads the load and CPU/memory sample at most once per queue
// decision, and only when the limits let a task otherwise start; admitted
// drops the sample again, so the next admission of the same decision reads
// the machine after the task just started. It runs under the queue lock,
// which also orders the admissions admitGap spaces out.
type admission struct {
	limits TaskLimits
	load   *TaskLoad
	usage  *TaskUsage
	// usageRead caches a failed sample until an admission: every task still
	// waiting in the same decision gets the same explicit reason instead of
	// a second read.
	usageRead bool
	usageErr  error
	// upstreamRead caches one passive gate decision per admission, just like
	// the CPU/memory sample; admitted drops it for the next task.
	upstreamRead bool
	upstream     *UpstreamGate
	upstreamErr  error
	last         *time.Time // the last admission, read once
}

func (a *admission) upstreamStatus() (UpstreamGate, error) {
	if !a.limits.Upstream {
		return UpstreamGate{Allowed: true, Mode: UpstreamOpen, Limit: a.limits.Total}, nil
	}
	if !a.upstreamRead {
		a.upstreamRead = true
		gate, err := upstreamGate()
		if err != nil {
			a.upstreamErr = err
		} else {
			a.upstream = &gate
		}
	}
	if a.upstreamErr != nil {
		return UpstreamGate{}, a.upstreamErr
	}
	return *a.upstream, nil
}

func (a *admission) hold(ctx context.Context, active []TaskMeta, t TaskMeta) (reason, message string, err error) {
	if t.NotBefore != nil && time.Now().Before(*t.NotBefore) {
		return QueueBackoff, fmt.Sprintf("上游中断，%s 后自动续跑（第 %d/%d 次）", t.NotBefore.Local().Format("15:04:05"), t.AutoRound, t.AutoLimit), nil
	}
	if reason, message = a.limits.limitHold(active, t); reason != "" {
		return reason, message, nil
	}
	gate, err := a.upstreamStatus()
	if err != nil {
		return "", "", err
	}
	if gate.Mode == UpstreamRecovery && slotOccupiedCount(active) >= gate.Limit {
		return QueueUpstream, gate.Reason, nil
	}
	return a.gate(ctx)
}

// gate is the machine-wide part of admission, shared by tasks and checks:
// the load (when tasks.maxLoad is on), then the sampled CPU and memory, then
// the spacing after the last admission (a load that is still low may not
// show it yet).
func (a *admission) gate(ctx context.Context) (reason, message string, err error) {
	upstream, err := a.upstreamStatus()
	if err != nil {
		return "", "", err
	}
	if upstream.Mode == UpstreamHold {
		return QueueUpstream, upstream.Reason, nil
	}
	if a.limits.MaxLoad > 0 {
		if a.load == nil {
			load, lerr := readTaskLoad()
			if lerr != nil {
				return "", "", fmt.Errorf("tasks.maxLoad 已开启，但%w", lerr)
			}
			a.load = &load
		}
		if reason, message = a.limits.loadHold(*a.load); reason != "" {
			return reason, message, nil
		}
	}
	if a.limits.MaxCPU > 0 || a.limits.MaxMem > 0 {
		if !a.usageRead {
			usage, uerr := readTaskUsage(ctx)
			if err := ctx.Err(); err != nil {
				return "", "", err
			}
			a.usageRead = true
			if uerr != nil {
				a.usageErr = uerr
			} else {
				a.usage = &usage
			}
		}
		if a.usageErr != nil {
			return QueueSample, fmt.Sprintf("无法采样 CPU/内存占用，暂不放行：%v", a.usageErr), nil
		}
		if reason, message = a.limits.usageHold(*a.usage); reason != "" {
			return reason, message, nil
		}
	}
	if a.limits.MaxLoad > 0 {
		if since := time.Since(a.lastAdmitted()); a.limits.AdmitGap > 0 && since < a.limits.AdmitGap {
			return QueueGap, fmt.Sprintf("上一次放行在 %s 前，两次放行至少隔 %s（等负载读数跟上）", since.Round(time.Second), a.limits.AdmitGap), nil
		}
	}
	return "", "", nil
}

// admitted records an admission (a task or check start) for the spacing and
// drops the CPU/memory sample, so the next admission in this decision reads
// the machine again: a batch must not start on one reading from before the
// first task. The task has started by then: a record that cannot be written
// is logged and the time is kept for the rest of this decision, never an
// error that would end the drain (BG192-02). Other processes (the queue
// waker, a finishing runner) read only the file: while it cannot be written
// they do not see this admission, so the spacing is best-effort then; the
// limits and maxLoad still hold.
func (a *admission) admitted() {
	invalidateTaskUsageCache()
	a.usage, a.usageRead, a.usageErr = nil, false, nil
	a.upstream, a.upstreamRead, a.upstreamErr = nil, false, nil
	if a.limits.MaxLoad <= 0 || a.limits.AdmitGap <= 0 {
		return
	}
	now := time.Now()
	a.last = &now
	if err := writeAdmitted(now); err != nil {
		fmt.Fprintln(os.Stderr, "argo task: record admission:", err)
	}
}

func writeAdmitted(now time.Time) error {
	path, err := admittedPath()
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(now.UTC().Format(time.RFC3339Nano)), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (a *admission) lastAdmitted() time.Time {
	if a.last == nil {
		var last time.Time
		if path, err := admittedPath(); err == nil {
			if b, err := os.ReadFile(path); err == nil {
				last, _ = time.Parse(time.RFC3339Nano, strings.TrimSpace(string(b)))
			}
		}
		a.last = &last
	}
	return *a.last
}

// admittedPath is tasks/.admitted, the time of the last admission.
func admittedPath() (string, error) {
	dir, err := TasksDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, ".admitted"), nil
}

// queueRank orders queued work: 0 for high priority (or a normal task that
// waited ageAfter), 1 for normal.
func (l TaskLimits) queueRank(priority string, since, now time.Time) int {
	if priority == PriorityHigh || l.AgeAfter > 0 && now.Sub(since) >= l.AgeAfter {
		return 0
	}
	return 1
}

func defaultTaskLimits() TaskLimits {
	return TaskLimits{Total: defaultTaskLimit, Per: map[string]int{}, TierReserved: map[string]int{}, TierLimits: map[string]int{}, MaxCPU: DefaultMaxCPU, MaxMem: DefaultMaxMem, Checks: defaultCheckLimit, AgeAfter: defaultAgeAfter, AdmitGap: defaultAdmitGap, CheckWait: defaultCheckWait,
		UpstreamErrors: DefaultUpstreamErrors, UpstreamSessions: DefaultUpstreamSessions, UpstreamHold: DefaultUpstreamHold}
}

const (
	taskLimitsStatStableAge = 100 * time.Millisecond
	taskQueueLimitsCacheCap = 64
)

type taskQueueLimitsEntry struct {
	stamp  string
	limits TaskLimits
}

var taskLimitsCache = struct {
	sync.Mutex
	byPath map[string]taskQueueLimitsEntry
}{byPath: map[string]taskQueueLimitsEntry{}}

func taskQueueCloneLimits(l TaskLimits) TaskLimits {
	if len(l.Per) == 0 {
		l.Per = map[string]int{}
	} else {
		l.Per = maps.Clone(l.Per)
	}
	if len(l.TierReserved) == 0 {
		l.TierReserved = map[string]int{}
	} else {
		l.TierReserved = maps.Clone(l.TierReserved)
	}
	if len(l.TierLimits) == 0 {
		l.TierLimits = map[string]int{}
	} else {
		l.TierLimits = maps.Clone(l.TierLimits)
	}
	return l
}

// LoadTaskLimits reads the "tasks" section; a missing section is the default.
func LoadTaskLimits() (TaskLimits, error) {
	path, err := ConfigPath()
	if err != nil {
		return defaultTaskLimits(), err
	}
	return loadTaskLimitsFromPath(path)
}

func loadTaskLimitsForCaller(caller drainCallerScope) (TaskLimits, error) {
	if !caller.restricted || !caller.hasEnclosingEnv {
		return LoadTaskLimits()
	}
	path, err := configPathFromEnv(caller.enclosingConfig, caller.enclosingHome)
	if err != nil {
		return defaultTaskLimits(), err
	}
	return loadTaskLimitsFromPath(path)
}

func loadTaskLimitsFromPath(path string) (TaskLimits, error) {
	out := defaultTaskLimits()
	info, statErr := os.Stat(path)
	if errors.Is(statErr, os.ErrNotExist) {
		taskLimitsCache.Lock()
		delete(taskLimitsCache.byPath, path)
		taskLimitsCache.Unlock()
		return out, nil
	}
	now := time.Now()
	stable := statErr == nil && info.Mode().IsRegular() &&
		now.Sub(info.ModTime()) >= taskLimitsStatStableAge &&
		now.Sub(taskMetaCtime(info)) >= taskLimitsStatStableAge
	var stamp string
	if stable {
		stamp = taskFileStamp(info)
		taskLimitsCache.Lock()
		if ent, ok := taskLimitsCache.byPath[path]; ok && ent.stamp == stamp {
			cached := taskQueueCloneLimits(ent.limits)
			taskLimitsCache.Unlock()
			return cached, nil
		}
		taskLimitsCache.Unlock()
	} else {
		taskLimitsCache.Lock()
		delete(taskLimitsCache.byPath, path)
		taskLimitsCache.Unlock()
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		taskLimitsCache.Lock()
		delete(taskLimitsCache.byPath, path)
		taskLimitsCache.Unlock()
		return out, nil
	}
	if err != nil {
		return out, err
	}
	var top struct {
		Tasks json.RawMessage `json:"tasks"`
	}
	if len(strings.TrimSpace(string(b))) > 0 {
		if err := json.Unmarshal(b, &top); err != nil {
			return out, fmt.Errorf("读取 %s 失败：%v", path, err)
		}
	}
	parsed, err := parseTaskLimits(path, top.Tasks)
	if err != nil {
		return parsed, err
	}
	if stable {
		taskLimitsCache.Lock()
		if len(taskLimitsCache.byPath) >= taskQueueLimitsCacheCap {
			clear(taskLimitsCache.byPath)
		}
		taskLimitsCache.byPath[path] = taskQueueLimitsEntry{stamp: stamp, limits: taskQueueCloneLimits(parsed)}
		taskLimitsCache.Unlock()
	}
	return parsed, nil
}

// parseTaskLimits reads a raw "tasks" section of the config file at path
// (named in errors) over the defaults.
func parseTaskLimits(path string, raw json.RawMessage) (TaskLimits, error) {
	out := defaultTaskLimits()
	if len(raw) == 0 || string(raw) == "null" {
		return out, nil
	}
	var cfg struct {
		Limit        *int           `json:"limit"`
		Limits       map[string]int `json:"limits"`
		TierReserved map[string]int `json:"tierReserved"`
		TierLimits   map[string]int `json:"tierLimits"`
		MaxLoad      *float64       `json:"maxLoad"`
		MaxCPU    *float64       `json:"maxCPU"`
		MaxMem    *float64       `json:"maxMem"`
		Checks    *int           `json:"checks"`
		AgeAfter  *string        `json:"ageAfter"`
		AdmitGap  *string        `json:"admitGap"`
		CheckWait *string        `json:"checkWait"`
		Upstream  *bool          `json:"upstream"`
		Errors    *int           `json:"upstreamErrors"`
		Sessions  *int           `json:"upstreamSessions"`
		Hold      *string        `json:"upstreamHold"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return out, fmt.Errorf("%s 里的 \"tasks\" 格式不对：%v", path, err)
	}
	if cfg.Limit != nil {
		if *cfg.Limit < 1 {
			return out, fmt.Errorf("%s 里的 tasks.limit 必须是正整数", path)
		}
		out.Total = *cfg.Limit
	}
	if cfg.MaxLoad != nil {
		if *cfg.MaxLoad < 0 {
			return out, fmt.Errorf("%s 里的 tasks.maxLoad 不能是负数（0 表示不检查负载）", path)
		}
		out.MaxLoad = *cfg.MaxLoad
	}
	for _, f := range []struct {
		name string
		v    *float64
		out  *float64
	}{{"maxCPU", cfg.MaxCPU, &out.MaxCPU}, {"maxMem", cfg.MaxMem, &out.MaxMem}} {
		if f.v == nil {
			continue
		}
		if *f.v <= 0 || *f.v > 1 {
			return out, fmt.Errorf("%s 里的 tasks.%s 必须在 0 到 1 之间（例如 0.75 表示 75%%）", path, f.name)
		}
		*f.out = *f.v
	}
	if cfg.Checks != nil {
		if *cfg.Checks < 1 {
			return out, fmt.Errorf("%s 里的 tasks.checks 必须是正整数", path)
		}
		out.Checks = *cfg.Checks
	}
	for _, d := range []struct {
		name string
		in   *string
		out  *time.Duration
	}{{"ageAfter", cfg.AgeAfter, &out.AgeAfter}, {"admitGap", cfg.AdmitGap, &out.AdmitGap}, {"checkWait", cfg.CheckWait, &out.CheckWait}} {
		if d.in == nil {
			continue
		}
		v, err := time.ParseDuration(strings.TrimSpace(*d.in))
		if err != nil || v < 0 {
			return out, fmt.Errorf("%s 里的 tasks.%s 必须是时长，例如 \"15m\"、\"20s\"（\"0s\" 表示关闭）", path, d.name)
		}
		*d.out = v
	}
	if cfg.Upstream != nil {
		out.Upstream = *cfg.Upstream
	}
	if cfg.Errors != nil {
		if *cfg.Errors < 1 {
			return out, fmt.Errorf("%s 里的 tasks.upstreamErrors 必须是正整数", path)
		}
		out.UpstreamErrors = *cfg.Errors
	}
	if cfg.Sessions != nil {
		if *cfg.Sessions < 1 {
			return out, fmt.Errorf("%s 里的 tasks.upstreamSessions 必须是正整数", path)
		}
		out.UpstreamSessions = *cfg.Sessions
	}
	if cfg.Hold != nil {
		v, err := time.ParseDuration(strings.TrimSpace(*cfg.Hold))
		if err != nil || v <= 0 {
			return out, fmt.Errorf("%s 里的 tasks.upstreamHold 必须是正时长，例如 \"10m\"", path)
		}
		out.UpstreamHold = v
	}
	seen := map[string]string{}
	for name, limit := range cfg.Limits {
		if strings.TrimSpace(name) == "" {
			return out, fmt.Errorf("%s 里的 tasks.limits 不能有空键", path)
		}
		if limit < 1 {
			return out, fmt.Errorf("%s 里的 tasks.limits[%q] 必须是正整数", path, name)
		}
		lower := strings.ToLower(name)
		if prev, ok := seen[lower]; ok {
			return out, fmt.Errorf("%s 里的 tasks.limits 键 %q 与 %q 重复", path, name, prev)
		}
		seen[lower] = name
		out.Per[name] = limit
	}
	seenTierLim := map[string]string{}
	for name, limit := range cfg.TierLimits {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			return out, fmt.Errorf("%s 里的 tasks.tierLimits 不能有空键", path)
		}
		if limit < 1 {
			return out, fmt.Errorf("%s 里的 tasks.tierLimits[%q] 必须是正整数", path, name)
		}
		ck := canonicalTierKey(trimmed)
		if prev, ok := seenTierLim[ck]; ok {
			return out, fmt.Errorf("%s 里的 tasks.tierLimits 键 %q 与 %q 重复", path, name, prev)
		}
		seenTierLim[ck] = trimmed
		out.TierLimits[trimmed] = limit
	}
	seenReserved := map[string]string{}
	reservedSum := 0
	for name, count := range cfg.TierReserved {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			return out, fmt.Errorf("%s 里的 tasks.tierReserved 不能有空键", path)
		}
		if count < 1 {
			return out, fmt.Errorf("%s 里的 tasks.tierReserved[%q] 必须是正整数", path, name)
		}
		ck := canonicalTierKey(trimmed)
		if prev, ok := seenReserved[ck]; ok {
			return out, fmt.Errorf("%s 里的 tasks.tierReserved 键 %q 与 %q 重复", path, name, prev)
		}
		for lk, lv := range out.TierLimits {
			if canonicalTierKey(lk) == ck && count > lv {
				return out, fmt.Errorf("%s 里的 tasks.tierReserved[%q]（%d）不能超过 tasks.tierLimits[%q]（%d）", path, name, count, lk, lv)
			}
		}
		seenReserved[ck] = trimmed
		out.TierReserved[trimmed] = count
		reservedSum += count
	}
	if out.Total > 0 && reservedSum > out.Total {
		return out, fmt.Errorf("%s 里的 tasks.tierReserved 预留总和（%d）不能超过 tasks.limit（%d）", path, reservedSum, out.Total)
	}
	return out, nil
}

// lockQueue serialises queue decisions across runner processes with a file
// lock in the tasks directory and returns its release. Closing the file drops
// the flock; the caller must keep it only for the critical section.
func lockQueue() (release func(), err error) {
	f, err := flockQueue(".queue.lock", syscall.LOCK_EX)
	if err != nil {
		return nil, err
	}
	return func() { f.Close() }, nil
}

func flockQueue(name string, mode int) (*os.File, error) {
	dir, err := TasksDir()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), mode)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// withQueueLock runs fn under lockQueue.
func withQueueLock(fn func() error) error {
	release, err := lockQueue()
	if err != nil {
		return err
	}
	defer release()
	return fn()
}

// taskActive reports whether a task still occupies a concurrency slot. A
// runner that died without recording a terminal state stops counting after
// the startup grace, so it cannot block the queue forever.
func taskActive(t TaskMeta, now time.Time) bool {
	if t.Ended() || (t.Status != TaskStarting && t.Status != TaskRunning) {
		return false
	}
	if taskOwnerAlive(t) {
		return true
	}
	return now.Sub(taskStartupTime(t)) < taskStartupGrace
}

func activeTasks(tasks []TaskMeta, now time.Time) []TaskMeta {
	active := make([]TaskMeta, 0, len(tasks))
	for _, t := range tasks {
		if taskActive(t, now) {
			t.waitingSlot = taskWaitingLeaseAlive(t)
			active = append(active, t)
		}
	}
	return active
}

// drainCallerScope captures the calling process's verified task/Agent boundary
// resolved before acquiring .queue.lock (keeping lock hierarchy intact).
// Unaffiliated operators, loomd serve, finishing runners, and queue wakers
// have restricted=false and drain the full queue with their own environment.
// Restricted/team-scoped background tasks and interactive Agents may only
// admit/spawn in-scope queued tasks (within autonomy cap and team), wake the
// host queue waker ONLY for their own in-scope time-held queued tasks (via
// loomd serve's task.wake-queue RPC when live, or a sanitized reparented
// runner-scoped waker when offline with a verified enclosing env), and have
// dangerous hijack env vars stripped plus enclosing XDG_CONFIG_HOME/HOME/PATH
// restored from procid.Env.
type drainCallerScope struct {
	restricted      bool
	runnerSource    *TaskMeta
	kernelVerified  bool
	capLevel        string
	team            taskTeamAuth
	taskID          string
	taskFamilyID    string
	hasTaskTeam     bool
	taskTeam        string
	hasEnclosingEnv bool
	enclosingEnv    map[string]string
	enclosingConfig string
	enclosingHome   string
	enclosingPath   string
}

func isTrustedActiveEndedRunnerSelf(self int) (bool, error) {
	if os.Getenv(envTaskID) != "" || os.Getenv("LOOM_RUN_ID") != "" {
		return false, nil
	}
	if cgroupTask(self) != "" {
		return false, nil
	}
	peerRuns, err := agentRunsFromPeer(self, true)
	if err != nil {
		return false, err
	}
	if len(peerRuns) > 0 {
		return false, nil
	}
	owners, err := verifiedTaskCapOwners(self)
	if err != nil {
		return false, err
	}
	if len(owners) == 0 {
		return false, nil
	}
	selfStart := ProcessStart(self)
	for _, o := range owners {
		if o.pid != self || !o.entry.ended {
			return false, nil
		}
		isCheckRunner := o.entry.checkActive && o.entry.runnerPID == self && (selfStart == "" || o.entry.runnerStart == selfStart)
		isMutRunner := o.entry.mutationActive && o.entry.mutationRunnerPID == self && (selfStart == "" || o.entry.mutationRunnerStart == selfStart)
		if !isCheckRunner && !isMutRunner {
			return false, nil
		}
	}
	return true, nil
}

func resolveDrainCaller() (drainCallerScope, error) {
	id, err := CallerIdentityReadOnly()
	if err != nil {
		return drainCallerScope{}, err
	}
	teamAuth, err := callerTaskTeamAuth()
	if err != nil {
		return drainCallerScope{}, err
	}
	restricted := teamAuth.scoped || id.TaskID != "" || id.RunID != "" || (id.Limit != "" && id.Limit != AutonomyFull)
	if !restricted {
		return drainCallerScope{}, nil
	}
	// A trusted ended-task check/mutation runner itself (os.Getpid() == RunnerPID,
	// outside any argo-task-* scope and with no LOOM_* caller vars or enclosing
	// Agent run) may drain the full queue; its child check/mutation commands have
	// pid != RunnerPID (plus argo-task-* cgroup and LOOM_TASK_ID) and remain capped.
	if trusted, terr := isTrustedActiveEndedRunnerSelf(os.Getpid()); terr != nil {
		return drainCallerScope{}, terr
	} else if trusted {
		return drainCallerScope{}, nil
	}
	scope := drainCallerScope{
		restricted:     true,
		kernelVerified: teamAuth.scoped,
		capLevel:       id.Limit,
		team:           teamAuth,
		taskID:         id.TaskID,
	}
	if id.TaskID != "" {
		if t, rerr := ReadTaskReadOnly(id.TaskID); rerr == nil {
			scope.hasTaskTeam = true
			scope.taskTeam = t.Team
			scope.taskFamilyID = firstNonEmpty(t.TaskID, t.ID)
			if !scope.team.scoped {
				scope.team = taskTeamAuth{run: t.Run, scoped: true}
			}
		} else if !errors.Is(rerr, os.ErrNotExist) {
			return drainCallerScope{}, rerr
		}
	} else if id.RunID != "" && !scope.team.scoped {
		scope.team = taskTeamAuth{run: id.RunID, scoped: true}
	}

	enclosingKeys := enclosingWakerKeys()
	applyEnclosingEnv := func(env map[string]string) {
		scope.hasEnclosingEnv = true
		scope.enclosingEnv = env
		scope.enclosingConfig = env["XDG_CONFIG_HOME"]
		scope.enclosingHome = env["HOME"]
		scope.enclosingPath = env["PATH"]
	}
	self := os.Getpid()
	ancestors := collectPeerAncestors(self)
	for _, a := range ancestors {
		if a.pid == self {
			continue
		}
		if a.wrapperRun == "" && a.runnerID == "" {
			continue
		}
		env, ok := procid.Env(a.pid, a.start, enclosingKeys...)
		if !ok {
			return drainCallerScope{}, fmt.Errorf("无法读取上层进程 %d 的配置环境", a.pid)
		}
		applyEnclosingEnv(env)
		break
	}
	if !scope.hasEnclosingEnv {
		if owners, _, lerr := taskCapIdx.lookup(self, true); lerr == nil {
			for _, o := range owners {
				if o.pid == self {
					continue
				}
				start := ProcessStart(o.pid)
				if start == "" {
					continue
				}
				if env, ok := procid.Env(o.pid, start, enclosingKeys...); ok {
					applyEnclosingEnv(env)
					break
				}
			}
		}
	}
	if !scope.hasEnclosingEnv {
		if ancInfo, cerr := callerAncestors(self); cerr == nil {
			ancByPID := make(map[int]int, len(ancInfo))
			for i, p := range ancInfo {
				ancByPID[p.PID] = i
			}
			scopeCandidates := collectTermScopeCandidates(self, ancByPID)
			for _, c := range scopeCandidates {
				if c.wrapperRun == "" {
					continue
				}
				env, ok := procid.Env(c.info.PID, c.info.Start, enclosingKeys...)
				if !ok {
					return drainCallerScope{}, fmt.Errorf("无法读取上层进程 %d 的配置环境", c.info.PID)
				}
				applyEnclosingEnv(env)
				break
			}
			if !scope.hasEnclosingEnv && id.RunID != "" {
				if rt, rerr := readWrapperProcessCached(id.RunID); rerr == nil && rt.alive() {
					for _, c := range scopeCandidates {
						if c.info.PID == rt.PID && c.info.Start == rt.ProcessStart {
							if env, ok := procid.Env(c.info.PID, c.info.Start, enclosingKeys...); ok {
								applyEnclosingEnv(env)
							}
							break
						}
					}
				}
			}
		}
	}
	if !scope.hasEnclosingEnv {
		stateDir, stateErr := paths.StateDir()
		canonState := ""
		if stateErr == nil && stateDir != "" {
			canonState = canonicalPath(stateDir)
		}
		tryVerifiedProcessEnv := func(pid int, wantStart string, checkArgv func([]string) bool) bool {
			if pid <= 1 || pid == self || wantStart == "" || canonState == "" {
				return false
			}
			info, ok := procid.Stat(pid)
			if !ok || info.Start != wantStart || !checkArgv(info.Argv) {
				return false
			}
			env, ok := procid.Env(pid, wantStart, enclosingKeys...)
			if !ok {
				return false
			}
			ancState, err := stateDirFromEnv(env)
			if err != nil || canonicalPath(ancState) != canonState {
				return false
			}
			applyEnclosingEnv(env)
			return true
		}
		if id.TaskID != "" {
			if t, rerr := ReadTaskReadOnly(id.TaskID); rerr == nil && t.RunnerPID > 1 && t.RunnerStart != "" {
				tryVerifiedProcessEnv(t.RunnerPID, t.RunnerStart, func(argv []string) bool {
					rid, ok := taskRunnerArgv(argv)
					return ok && rid == id.TaskID
				})
			}
		}
		if !scope.hasEnclosingEnv && id.RunID != "" {
			if rt, rerr := readWrapperProcessCached(id.RunID); rerr == nil && rt.alive() {
				tryVerifiedProcessEnv(rt.PID, rt.ProcessStart, func(argv []string) bool {
					run, ok := agentWrapperRun(argv)
					return ok && run == id.RunID
				})
			}
		}
	}
	return scope, nil
}

func (c *drainCallerScope) canDrainTask(t TaskMeta) bool {
	if c == nil || !c.restricted {
		return true
	}
	if c.capLevel != "" && c.capLevel != AutonomyFull {
		if t.Autonomy == "" || !ValidAutonomy(t.Autonomy) || !autonomyWithin(t.Autonomy, c.capLevel) {
			return false
		}
	}
	if err := c.team.authorizeRun("task", t.ID, t.Run); err != nil {
		return false
	}
	if c.hasTaskTeam && t.Run == "" && t.Team != c.taskTeam {
		return false
	}
	if c.taskID != "" && t.Run == "" && c.taskTeam == "" {
		if t.ID != c.taskID &&
			(t.ParentTaskID == nil || *t.ParentTaskID != c.taskID) &&
			(c.taskFamilyID == "" || t.TaskID != c.taskFamilyID) {
			return false
		}
	}
	return true
}

func hasQueuedTasks() bool {
	queued, err := scanTaskRecordsQueued()
	if err != nil {
		return false
	}
	return queued
}

// drainQueueAfterRunner drains the queue when a `task _run` or `task _check`
// finishes. For restricted (below AutonomyFull) or team-scoped tasks, it
// prefers waking a live daemon first so unrelated AutonomyFull or other-team
// tasks are spawned under the daemon's clean environment; offline, it forces
// strict allowlist sanitization of any spawned runner or waker environment.
func drainQueueAfterRunner(sourceTask TaskMeta) error {
	if !isRestrictedOrTeamTask(sourceTask) {
		return DrainQueue()
	}
	if hasQueuedTasks() && wakeDaemonQueue(context.Background()) {
		return nil
	}
	caller, err := resolveDrainCaller()
	if err != nil {
		return err
	}
	if !caller.restricted {
		src := sourceTask
		caller.runnerSource = &src
	}
	warmTaskUsage(context.Background(), caller)
	var wakeTarget *TaskMeta
	drainErr := withQueueLock(func() error {
		held, _, err := drainQueueLockedWithCaller(context.Background(), caller)
		if !caller.restricted {
			return wakeQueueLockedWithCaller(held, err, caller)
		}
		wakeTarget = selectWakeTargetLocked(held, err, caller)
		return err
	})
	if wakeTarget != nil {
		return errors.Join(drainErr, wakeQueueForRestrictedCaller(context.Background(), *wakeTarget, caller))
	}
	return drainErr
}

// DrainQueue starts queued tasks in creation order while a slot is free.
// It is safe to call from any loomd process and from a finishing runner.
// When the load, a CPU/memory sample or a backoff holds a task back it makes
// sure a queue waker is running.
func DrainQueue() error {
	caller, err := resolveDrainCaller()
	if err != nil {
		return err
	}
	warmTaskUsage(context.Background(), caller)
	var wakeTarget *TaskMeta
	drainErr := withQueueLock(func() error {
		held, _, err := drainQueueLockedWithCaller(context.Background(), caller)
		if !caller.restricted {
			return wakeQueueLockedWithCaller(held, err, caller)
		}
		wakeTarget = selectWakeTargetLocked(held, err, caller)
		return err
	})
	if wakeTarget != nil {
		return errors.Join(drainErr, wakeQueueForRestrictedCaller(context.Background(), *wakeTarget, caller))
	}
	return drainErr
}

// A waiter can still observe results while another process owns the queue.
func tryDrainQueue(ctx context.Context) (bool, error) {
	caller, err := resolveDrainCaller()
	if err != nil {
		return false, err
	}
	warmTaskUsage(ctx, caller)
	f, ok, err := tryQueueFile(".queue.lock")
	if err != nil || !ok {
		return false, err
	}
	held, _, err := drainQueueLockedWithCaller(ctx, caller)
	if waitInterrupted(ctx, err) {
		// A partial drain may already have queued work for a timed retry.
		// A failure starting its waker is distinct from the interruption.
		recorded := timeHeldRecordedForCaller(caller)
		if !caller.restricted {
			wakeErr := wakeQueueLockedWithCaller(recorded, nil, caller)
			f.Close()
			return false, wakeErr
		}
		f.Close()
		if recorded != nil {
			return false, wakeQueueForRestrictedCaller(ctx, *recorded, caller)
		}
		return false, nil
	}
	if !caller.restricted {
		wakeErr := wakeQueueLockedWithCaller(held, err, caller)
		f.Close()
		return true, wakeErr
	}
	wakeTarget := selectWakeTargetLocked(held, err, caller)
	f.Close()
	if wakeTarget != nil {
		return true, errors.Join(err, wakeQueueForRestrictedCaller(ctx, *wakeTarget, caller))
	}
	return true, err
}

func selectWakeTargetLocked(held *TaskMeta, err error, caller drainCallerScope) *TaskMeta {
	if err != nil {
		return timeHeldRecordedForCaller(caller)
	}
	if held != nil && caller.canDrainTask(*held) {
		return held
	}
	return nil
}

func wakeQueueLocked(held *TaskMeta, err error) error {
	return wakeQueueLockedWithCaller(held, err, drainCallerScope{})
}

func wakeQueueLockedWithCaller(held *TaskMeta, err error, caller drainCallerScope) error {
	if caller.restricted {
		return err
	}
	startWaker := func(target TaskMeta) error {
		if caller.runnerSource != nil {
			_, werr := ensureQueueWakerWithExecutable("", target, allowlistedRunnerEnv(detachedTaskRunnerEnv(os.Environ())))
			return werr
		}
		return ensureQueueWakerUnlocked(target)
	}
	if err != nil {
		// A failed drain still leaves a waker for a task that only time
		// releases; it retries the drain (TA-1).
		if recorded := timeHeldRecordedForCaller(caller); recorded != nil {
			return errors.Join(err, startWaker(*recorded))
		}
		return err
	}
	if held == nil {
		return nil
	}
	return startWaker(*held)
}

// A stop writer may exit before reaching the direct parent. Follow only
// verified automatic edges in the queue-locked snapshot, stopping at a manual
// continuation or a changed identity.
func automaticAncestorCancelled(t TaskMeta, byID map[string]TaskMeta) bool {
	for {
		parent := byID[t.Prev]
		if !isAutomaticSuccessor(parent, t) {
			return false
		}
		if parent.StopRequested || parent.AutoError == autoCancelled {
			return true
		}
		t = parent
	}
}

// drainQueueLocked returns a task that only time can release (the load, a
// CPU/memory sample or an automatic continuation's backoff), if any, and
// when to look again.
func drainQueueLocked(ctx context.Context) (*TaskMeta, time.Time, error) {
	return drainQueueLockedWithCaller(ctx, drainCallerScope{})
}

func drainQueueLockedWithCaller(ctx context.Context, caller drainCallerScope) (*TaskMeta, time.Time, error) {
	tasks, err := ListTasks()
	if err != nil {
		return nil, time.Time{}, err
	}
	return drainTasksLockedWithCaller(ctx, tasks, caller)
}

func drainTasksLocked(ctx context.Context, tasks []TaskMeta) (*TaskMeta, time.Time, error) {
	return drainTasksLockedWithCaller(ctx, tasks, drainCallerScope{})
}

func drainTasksLockedWithCaller(ctx context.Context, tasks []TaskMeta, caller drainCallerScope) (*TaskMeta, time.Time, error) {
	var queued []TaskMeta
	prerequisites := map[string]bool{}
	for _, t := range tasks {
		if t.Status == TaskQueued && !t.Ended() && caller.canDrainTask(t) {
			queued = append(queued, t)
			for _, id := range t.After {
				prerequisites[id] = true
			}
		}
	}
	if len(queued) == 0 {
		return nil, time.Time{}, nil
	}
	// 前置的 runner 消失后，不会再有收尾 runner 触发 drain。
	// 在依赖与名额决策前先收敛它；下面的 QueueAfter 定时复查会持续观察。
	for i := range tasks {
		t := &tasks[i]
		if !prerequisites[t.ID] || t.Ended() || t.Status == TaskQueued {
			continue
		}
		fresh, err := RefreshTaskContext(ctx, t.ID)
		if err != nil {
			var incomplete taskCleanupIncompleteError
			if !errors.As(err, &incomplete) || fresh.Ended() {
				return nil, time.Time{}, err
			}
		}
		*t = fresh
	}
	// Only a queue needs the limits: a runner finishing on a machine whose
	// config cannot be read must not block on it.
	limits, err := loadTaskLimitsForCaller(caller)
	if err != nil {
		return nil, time.Time{}, err
	}
	admit := admission{limits: limits}
	var held *TaskMeta
	var wake time.Time
	now := time.Now()
	active := activeTasks(tasks, now)
	byID := make(map[string]TaskMeta, len(tasks))
	var checking []checkClaim // tasks whose unsettled Argo check holds an overlapping checkout
	for _, t := range tasks {
		byID[t.ID] = t
		if t.Ended() && !(t.Worktree != nil && t.Worktree.RemovedAt != nil) && HasCheck(t) && !CheckSettled(t) {
			checking = append(checking, newCheckClaim(t))
		}
	}
	sort.SliceStable(queued, func(i, j int) bool {
		ri, rj := limits.queueRank(queued[i].Priority, queued[i].Created, now), limits.queueRank(queued[j].Priority, queued[j].Created, now)
		return ri < rj || ri == rj && queued[i].Created.Before(queued[j].Created)
	})
	for _, t := range queued {
		if err := ctx.Err(); err != nil {
			return nil, time.Time{}, err
		}
		if t.StopRequested || automaticAncestorCancelled(t, byID) {
			updated, err := updateTaskContext(ctx, t.ID, func(cur *TaskMeta) bool {
				if cur.Status != TaskQueued {
					return false
				}
				cur.cancelBeforeLaunch()
				return true
			})
			if err != nil {
				return nil, time.Time{}, err
			}
			byID[updated.ID] = updated
			continue
		}
		// Dependencies gate a queued task. A terminal prerequisite that is not
		// reported_done turns this task into a blocked queue item; its descendants
		// see that blocked outcome in turn.
		if t.BlockedReason != "" {
			continue
		}
		reason, message := "", ""
		if len(t.After) > 0 {
			ready, blocked := afterState(t, byID)
			if blocked != "" {
				updated, err := updateTaskContext(ctx, t.ID, func(cur *TaskMeta) bool {
					if cur.Ended() || cur.Status != TaskQueued || cur.BlockedReason != "" {
						return false
					}
					cur.BlockedReason = blocked
					cur.QueueReason, cur.QueueMessage = "", ""
					return true
				})
				if err != nil {
					return nil, time.Time{}, err
				}
				byID[updated.ID] = updated
				continue
			}
			if !ready {
				reason, message = QueueAfter, "等前置任务完成："+strings.Join(pendingAfter(t, byID), ", ")
			}
		}
		// A check must not share its checkout with a new CLI round (BG55-02);
		// the check's runner drains the queue when it ends.
		if reason == "" {
			if id := matchingCheckClaim(checking, t); id != "" {
				reason, message = QueueCheck, "等任务 "+id+" 的 Argo 复核结束"
			}
		}
		// Every queued task is checked, even after the global limit is
		// reached, so each one records why it waits. A per-CLI limit may
		// still let a later task of another CLI start.
		if reason == "" {
			if reason, message, err = admit.hold(ctx, active, t); err != nil {
				return nil, time.Time{}, err
			}
		}
		if reason != "" {
			if at := timedHold(t, reason, &admit); !at.IsZero() {
				if held == nil {
					held = &t
				}
				if wake.IsZero() || at.Before(wake) {
					wake = at
				}
			}
			if err := noteQueueReason(ctx, t, reason, message); err != nil {
				return nil, time.Time{}, err
			}
			continue
		}
		started, err := claimAndSpawnWithCaller(ctx, t, caller)
		if err != nil {
			return nil, time.Time{}, err
		}
		if started.Status == TaskStarting {
			active = append(active, started)
			admit.admitted()
		}
	}
	return held, wake, nil
}

// timedHold is when a task held for reason should be looked at again, or zero
// when another task's end or a command releases it.
func timedHold(t TaskMeta, reason string, a *admission) time.Time {
	switch reason {
	case QueueAfter, QueueLoad, QueueCPU, QueueMem, QueueSample:
		return time.Now().Add(taskLoadRecheck)
	case QueueBackoff:
		return *t.NotBefore
	case QueueGap:
		return a.lastAdmitted().Add(a.limits.AdmitGap)
	case QueueUpstream:
		gate, err := a.upstreamStatus()
		if err == nil && !gate.RetryAt.IsZero() {
			return gate.RetryAt
		}
		return time.Now().Add(taskLoadRecheck)
	}
	return time.Time{}
}

// pendingAfter lists the prerequisites that have not reported_done yet.
func pendingAfter(t TaskMeta, byID map[string]TaskMeta) []string {
	var out []string
	for _, id := range t.After {
		if byID[id].Outcome != OutcomeReportedDone {
			out = append(out, id)
		}
	}
	return out
}

// noteQueueReason records why a queued task still waits; it writes only
// when the reason changed.
func noteQueueReason(ctx context.Context, t TaskMeta, reason, message string) error {
	if t.QueueReason == reason && t.QueueMessage == message {
		return nil
	}
	_, err := updateTaskContext(ctx, t.ID, func(cur *TaskMeta) bool {
		if cur.Ended() || cur.Status != TaskQueued || cur.QueueReason == reason && cur.QueueMessage == message {
			return false
		}
		cur.QueueReason, cur.QueueMessage = reason, message
		return true
	})
	return err
}

// tryQueueFile returns ok=false on contention without waiting.
func tryQueueFile(name string) (*os.File, bool, error) {
	f, err := flockQueue(name, syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, false, nil
	}
	return f, err == nil, err
}

// ensureQueueWaker starts `argo task _drain` (RunQueueWaker) unless one is
// running. It runs under the queue lock for unrestricted callers, and a waker
// decides to exit under the same lock, so a task the load holds back always
// has a waker that will see it. Two wakers started back to back settle on one:
// the second cannot take the lock and exits.
func ensureQueueWaker(t TaskMeta) error {
	caller, err := resolveDrainCaller()
	if err != nil {
		return err
	}
	if caller.restricted {
		return wakeQueueForRestrictedCaller(context.Background(), t, caller)
	}
	return ensureQueueWakerUnlocked(t)
}

func ensureQueueWakerUnlocked(t TaskMeta) error {
	_, err := ensureQueueWakerWithExecutable("", t, detachedTaskRunnerEnv(os.Environ()))
	return err
}

func ensureQueueWakerWithExecutable(executable string, t TaskMeta, env []string) (bool, error) {
	f, ok, err := tryQueueFile(".drain.lock")
	if err != nil || !ok {
		return false, err
	}
	f.Close() // the waker takes it again
	dir, err := TasksDir()
	if err != nil {
		return false, err
	}
	if executable == "" {
		executable, err = taskExecutable(t)
		if err != nil {
			return false, err
		}
	}
	log, err := os.OpenFile(filepath.Join(dir, ".drain.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return false, err
	}
	defer log.Close()
	waker := exec.Command(executable, "task", "_drain")
	waker.Env = env
	inScope(waker, runnerScopeUnit("drain"))
	waker.Dir = dir
	waker.Stdout, waker.Stderr = log, log
	waker.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := waker.Start(); err != nil {
		return false, fmt.Errorf("启动排队检查进程失败：%w", err)
	}
	go func() { _ = waker.Wait() }() // see spawnTaskRunner
	return true, nil
}

func spawnQueueDrainOnceWithExecutable(executable string, env []string) error {
	dir, err := TasksDir()
	if err != nil {
		return err
	}
	log, err := os.OpenFile(filepath.Join(dir, ".drain.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer log.Close()
	drain := exec.Command(executable, "task", "_drain", "--once")
	drain.Env = env
	inScope(drain, runnerScopeUnit("drain-once"))
	drain.Dir = dir
	drain.Stdout, drain.Stderr = log, log
	drain.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := drain.Start(); err != nil {
		return fmt.Errorf("启动单次队列排空进程失败：%w", err)
	}
	go func() { _ = drain.Wait() }() // see spawnTaskRunner
	return nil
}

func wakeQueueIPCContext(ctx context.Context) (context.Context, context.CancelFunc) {
	const defaultTimeout = 10 * time.Second
	const interruptedTimeout = 2 * time.Second
	if ctx == nil {
		return context.WithTimeout(context.Background(), defaultTimeout)
	}
	if ctx.Err() != nil {
		return context.WithTimeout(context.Background(), interruptedTimeout)
	}
	if deadline, ok := ctx.Deadline(); ok {
		rem := time.Until(deadline)
		if rem <= 0 {
			return context.WithTimeout(context.Background(), interruptedTimeout)
		}
		if rem < defaultTimeout {
			return context.WithTimeout(ctx, rem)
		}
	}
	return context.WithTimeout(ctx, defaultTimeout)
}

func wakeDaemonQueue(ctx context.Context) bool {
	stateDir, err := paths.StateDir()
	if err != nil {
		return false
	}
	if _, statErr := os.Lstat(filepath.Join(stateDir, "control.sock")); statErr != nil {
		return false
	}
	ipcCtx, cancel := wakeQueueIPCContext(ctx)
	defer cancel()
	var res struct {
		Woken bool `json:"woken"`
	}
	if err := control.CallWithoutClaims(ipcCtx, "task.wake-queue", nil, &res); err != nil {
		return false
	}
	return res.Woken
}

func tryWakeQueueViaDaemon(ctx context.Context, caller drainCallerScope) (handled bool, err error) {
	stateDir, err := paths.StateDir()
	if err != nil {
		return false, nil
	}
	if _, statErr := os.Lstat(filepath.Join(stateDir, "control.sock")); statErr != nil {
		return false, nil
	}
	ipcCtx, cancel := wakeQueueIPCContext(ctx)
	defer cancel()
	call := control.Call
	if caller.kernelVerified {
		call = control.CallWithoutClaims
	}
	if err := call(ipcCtx, "task.wake-queue", nil, nil); err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) {
			return false, nil
		}
		if strings.Contains(err.Error(), "未知方法") {
			return false, nil
		}
		if ctx != nil && ctx.Err() != nil && errors.Is(err, os.ErrDeadlineExceeded) {
			return true, ctx.Err()
		}
		return true, err
	}
	return true, nil
}

// wakeQueueForRestrictedCaller starts a clean queue waker on behalf of a
// restricted/team-scoped caller whose own in-scope task is time-held. It MUST
// be called after releasing .queue.lock so the daemon RPC cannot AB-BA
// deadlock or stall .queue.lock across IPC timeouts. When serve is running, it
// delegates to task.wake-queue so the waker inherits the daemon's clean env
// and process ancestry; offline, it requires a verified enclosing wrapper/runner
// env, sanitizes the environment, wraps in argo-runner-drain-*.scope, and
// reparents outside the caller's PID ancestry before execing `task _drain`.
func wakeQueueForRestrictedCaller(ctx context.Context, held TaskMeta, caller drainCallerScope) error {
	if !caller.canDrainTask(held) {
		return nil
	}
	if handled, err := tryWakeQueueViaDaemon(ctx, caller); handled {
		return err
	}
	if !caller.hasEnclosingEnv {
		return nil
	}
	return ensureQueueWakerReparented(held, caller)
}

func lookExecutableInPath(name, pathList string) string {
	for _, dir := range filepath.SplitList(pathList) {
		if dir == "" {
			dir = "."
		}
		candidate := filepath.Join(dir, name)
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
			continue
		}
		return candidate
	}
	return ""
}

func trustedSystemdRun(caller drainCallerScope) string {
	if !caller.restricted {
		bin, err := exec.LookPath("systemd-run")
		if err != nil {
			return ""
		}
		return bin
	}
	var pathList string
	if caller.hasEnclosingEnv {
		pathList = caller.enclosingPath
	} else {
		pathList = safeSystemPath()
	}
	if pathList == "" {
		return ""
	}
	return lookExecutableInPath("systemd-run", pathList)
}

func scopeProbeForCaller(caller drainCallerScope) string {
	if !caller.restricted {
		return scopeProbe()
	}
	realBin := trustedSystemdRun(caller)
	if realBin == "" {
		return "没有 systemd-run"
	}
	ambientBin, err := exec.LookPath("systemd-run")
	if err == nil && canonicalPath(ambientBin) == canonicalPath(realBin) {
		return scopeProbe()
	}
	// Ambient PATH points systemd-run at a different (possibly poisoned) path
	// or omits it; probe only the trusted binary directly with sanitized env.
	probe := exec.Command(realBin, "--user", "--scope", "--quiet", "--collect", "--", "true")
	probe.Env = detachedTaskRunnerEnvForCaller(os.Environ(), caller)
	if err := probe.Run(); err != nil {
		return "systemd 用户实例不可用：" + err.Error()
	}
	return ""
}

func resolveExecutableForCaller(executable string, caller drainCallerScope) (string, error) {
	if filepath.IsAbs(executable) || !caller.restricted {
		return executable, nil
	}
	var pathList string
	if caller.hasEnclosingEnv {
		pathList = caller.enclosingPath
	} else {
		pathList = safeSystemPath()
	}
	if pathList != "" {
		if resolved := lookExecutableInPath(executable, pathList); resolved != "" {
			return resolved, nil
		}
	}
	return "", fmt.Errorf("找不到可执行文件 %s", executable)
}

// inScopeForCaller wraps cmd in a systemd user scope without trusting a
// restricted caller's ambient PATH for systemd-run lookup.
func inScopeForCaller(cmd *exec.Cmd, unit string, caller drainCallerScope) (string, string) {
	if !caller.restricted {
		return inScope(cmd, unit)
	}
	if cmd.Err != nil {
		return "", cmd.Err.Error()
	}
	realBin := trustedSystemdRun(caller)
	if realBin == "" {
		return "", "没有 systemd-run"
	}
	if why := scopeProbeForCaller(caller); why != "" {
		return "", why
	}
	program := cmd.Path
	if !filepath.IsAbs(program) && cmd.Dir != "" {
		program = filepath.Join(cmd.Dir, program)
	}
	if _, err := exec.LookPath(program); err != nil {
		return "", err.Error()
	}
	args := []string{realBin, "--user", "--scope", "--quiet", "--collect", "--unit=" + unit, "--", cmd.Path}
	cmd.Args = append(args, cmd.Args[1:]...)
	cmd.Path = realBin
	return unit, ""
}

func ensureQueueWakerReparented(t TaskMeta, caller drainCallerScope) error {
	if caller.restricted && !caller.hasEnclosingEnv {
		return nil
	}
	f, ok, err := tryQueueFile(".drain.lock")
	if err != nil || !ok {
		return err
	}
	f.Close() // the waker takes it again
	dir, err := TasksDir()
	if err != nil {
		return err
	}
	executable, err := taskExecutable(t)
	if err != nil {
		return err
	}
	if filepath.IsAbs(executable) {
		if _, err := exec.LookPath(executable); err != nil {
			return fmt.Errorf("启动排队检查进程失败：%w", err)
		}
	} else if caller.hasEnclosingEnv && caller.enclosingPath != "" {
		resolved := lookExecutableInPath(executable, caller.enclosingPath)
		if resolved == "" {
			return fmt.Errorf("启动排队检查进程失败：找不到 %s", executable)
		}
		executable = resolved
	} else if _, err := exec.LookPath(executable); err != nil {
		return fmt.Errorf("启动排队检查进程失败：%w", err)
	}
	logPath := filepath.Join(dir, ".drain.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	_ = logFile.Close()
	// A short-lived shell forks a detached subshell and exits immediately; the
	// pipe EOF wait guarantees sh has been reaped and the grandchild has been
	// reparented outside the restricted caller's PID ancestry before execing
	// `task _drain`, while inScopeForCaller places it in argo-runner-drain-*.scope
	// on systemd hosts without trusting caller PATH.
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	sh := exec.Command("/bin/sh", "-c", `(exec 0</dev/null 1>>"$2" 2>&1; IFS= read -r _ <&3 || true; exec 3<&-; exec "$1" task _drain) &`, "argo-queue-waker", executable, logPath)
	sh.Dir = dir
	sh.Env = detachedWakerEnvForCaller(os.Environ(), caller)
	sh.ExtraFiles = []*os.File{r}
	sh.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	inScopeForCaller(sh, runnerScopeUnit("drain"), caller)
	runErr := sh.Run()
	_ = r.Close()
	_ = w.Close()
	if runErr != nil {
		return fmt.Errorf("启动排队检查进程失败：%w", runErr)
	}
	return nil
}

// WakeQueueForPeer verifies read-only on disk that the ControlGate-authenticated
// peer has at least one in-scope time-held queued task, then ensures a queue
// waker is running using the daemon's own clean environment, process ancestry,
// and install-resolved executable (ignoring any task-recorded executable path).
func WakeQueueForPeer(peerTask, peerTaskRun, peerRun string, isAgent bool, executable string) (bool, error) {
	var scope drainCallerScope
	if isAgent || peerTask != "" || peerTaskRun != "" || peerRun != "" {
		if peerTask == "" && peerTaskRun == "" && peerRun == "" {
			return false, errors.New("Agent 调用方没有可信的任务或团队身份")
		}
		scope.restricted = true
		narrowCap := func(level string) {
			if !ValidAutonomy(level) {
				return
			}
			if scope.capLevel == "" {
				scope.capLevel = level
			} else if combined := stricterAutonomy(scope.capLevel, level); combined != scope.capLevel {
				scope.capLevel = combined
			}
		}
		if peerTask != "" {
			callerTask, err := ReadTaskReadOnly(peerTask)
			if err != nil {
				return false, err
			}
			scope.taskID = callerTask.ID
			scope.hasTaskTeam = true
			scope.taskTeam = callerTask.Team
			scope.taskFamilyID = firstNonEmpty(callerTask.TaskID, callerTask.ID)
			if callerTask.Autonomy != "" {
				if !ValidAutonomy(callerTask.Autonomy) {
					return false, fmt.Errorf("任务 %s 自主级别无效：%q", firstNonEmpty(callerTask.ID, peerTask), callerTask.Autonomy)
				}
				narrowCap(callerTask.Autonomy)
			}
			run := firstNonEmpty(peerTaskRun, callerTask.Run)
			scope.team = taskTeamAuth{run: run, scoped: true}
			if run != "" {
				m, err := store.ManifestReadOnly(run)
				if err != nil {
					if !errors.Is(err, os.ErrNotExist) {
						return false, err
					}
				} else if m.Autonomy != "" && m.Autonomy != AutonomyFull {
					if !ValidAutonomy(m.Autonomy) {
						return false, fmt.Errorf("Agent %s 自主级别无效：%q", run, m.Autonomy)
					}
					narrowCap(m.Autonomy)
				}
			}
		} else {
			run := firstNonEmpty(peerRun, peerTaskRun)
			m, err := store.ManifestReadOnly(run)
			if err != nil {
				return false, err
			}
			scope.team = taskTeamAuth{run: run, scoped: true}
			if m.Autonomy != "" && m.Autonomy != AutonomyFull {
				if !ValidAutonomy(m.Autonomy) {
					return false, fmt.Errorf("Agent %s 自主级别无效：%q", run, m.Autonomy)
				}
				narrowCap(m.Autonomy)
			}
		}
	}
	tasks, _, err := scanTaskRecords(true, taskScanLenient)
	if err != nil {
		return false, err
	}
	var held *TaskMeta
	for i := range tasks {
		eligible := isTimeHeldTask(tasks[i])
		if !scope.restricted {
			eligible = eligible || (tasks[i].Status == TaskQueued && !tasks[i].Ended() && tasks[i].BlockedReason == "")
		}
		if eligible && scope.canDrainTask(tasks[i]) {
			held = &tasks[i]
			break
		}
	}
	if held == nil {
		return false, nil
	}
	exe := executable
	if exe == "" {
		exe, err = taskExecutable(TaskMeta{})
		if err != nil {
			return false, err
		}
	}
	env := detachedTaskRunnerEnv(os.Environ())
	woken, err := ensureQueueWakerWithExecutable(exe, *held, env)
	if err != nil {
		return false, err
	}
	if woken {
		return true, nil
	}
	if !scope.restricted {
		// .drain.lock is already held by a sleeping global waker (up to 30s).
		// Spawn a detached daemon-env one-shot drain so slot-waiting and
		// unrelated queued tasks start immediately under the daemon's clean
		// operator environment without falling back to a stripped runner env.
		if err := spawnQueueDrainOnceWithExecutable(exe, env); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// RunQueueWaker is `loomd task _drain`: while the load, a CPU/memory sample
// or a backoff holds a queued task back, it drains the queue again when the
// earliest of them is due (at most taskLoadRecheck apart). It exits once
// nothing waits for time or the tasks directory is gone. A failed round (a
// record being rewritten, a config written in place) is logged and retried
// while a task is still recorded as waiting for time (TA-1). Only one runs
// per tasks directory.
func RunQueueWaker() error {
	caller, err := resolveDrainCaller()
	if err != nil {
		return err
	}
	if caller.restricted {
		return errors.New("后台任务或 Agent 不能直接启动全局排队调度器")
	}
	f, ok, err := tryQueueFile(".drain.lock")
	if err != nil || !ok {
		return err
	}
	dir, err := TasksDir()
	if err != nil {
		f.Close()
		return err
	}
	for {
		// withQueueLock would recreate a removed tasks directory.
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			f.Close()
			return nil
		}
		done := false
		wake := time.Now().Add(taskLoadRecheck)
		warmTaskUsage(context.Background(), caller)
		err := withQueueLock(func() error {
			held, at, err := drainQueueLocked(context.Background())
			if err != nil {
				held = timeHeldRecorded()
			} else {
				wake = at
			}
			// Give the lock up while still holding the queue lock, so a task
			// queued right after this decision starts a new waker.
			if held == nil {
				done = true
				f.Close()
			}
			return err
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, time.Now().Format(time.RFC3339), "argo task _drain:", err)
		}
		if done {
			return err
		}
		time.Sleep(min(max(time.Until(wake), 50*time.Millisecond), taskLoadRecheck))
	}
}

func isTimeHeldTask(t TaskMeta) bool {
	return t.Status == TaskQueued && !t.Ended() && (t.QueueReason == QueueAfter || t.QueueReason == QueueLoad || t.QueueReason == QueueBackoff || t.QueueReason == QueueGap || t.QueueReason == QueueCPU || t.QueueReason == QueueMem || t.QueueReason == QueueSample || t.QueueReason == QueueUpstream)
}

// timeHeldRecorded finds a readable queued task whose recorded reason only
// time can release; it is what keeps a waker alive when a drain fails.
func timeHeldRecorded() *TaskMeta {
	return timeHeldRecordedForCaller(drainCallerScope{})
}

func timeHeldRecordedForCaller(caller drainCallerScope) *TaskMeta {
	tasks, _ := ListTasksLenient() // the broken records are the drain's error
	for i, t := range tasks {
		if isTimeHeldTask(t) && caller.canDrainTask(t) {
			return &tasks[i]
		}
	}
	return nil
}

// claimAndSpawn marks a queued task pending and starts its runner. It runs
// under the queue lock, so two processes cannot claim the same task.
func claimAndSpawn(ctx context.Context, t TaskMeta) (TaskMeta, error) {
	return claimAndSpawnWithCaller(ctx, t, drainCallerScope{})
}

func claimAndSpawnWithCaller(ctx context.Context, t TaskMeta, caller drainCallerScope) (TaskMeta, error) {
	if err := ctx.Err(); err != nil {
		return t, err
	}
	// Interactive writers or session owners may have arrived while this task was queued.
	var launchErr error
	if !t.ForceShared && t.Origin != TaskOriginSchedule {
		launchErr = checkInteractiveWriters(t)
	}
	if launchErr == nil {
		launchErr = checkTaskSessionOwnership(t)
	}
	if launchErr == nil {
		scopeProbeForCaller(caller) // before Dispatched starts the StartTimeout clock, as in StartTaskSpec
	}
	// A waiter may abandon lock acquisition. Once claimed, publish the
	// dispatch with its runner PID or its failure under the same lock.
	lock, err := lockTaskFile(ctx, t.ID, syscall.LOCK_EX)
	if err != nil {
		return t, err
	}
	defer lock.Close()
	cur, err := ReadTask(t.ID)
	if err != nil || cur.Status != TaskQueued {
		return cur, err
	}
	if err := ctx.Err(); err != nil {
		return cur, err
	}
	cur.QueueReason, cur.QueueMessage = "", ""
	if launchErr == nil {
		now := time.Now().UTC()
		cur.Status, cur.Dispatched = TaskStarting, &now
		started, err := spawnTaskRunnerLockedWithCaller(cur, caller)
		if err == nil {
			return started, nil
		}
		launchErr = err
	}
	// A failed launch does not occupy a slot or wedge later queue items.
	cur.recordFailure(launchErr)
	return cur, writeTask(cur)
}

// afterState decides whether a dependent task may run. reported_done is the
// only success; a terminal prerequisite with any other outcome blocks the
// dependent task with an explicit reason. Running/queued prerequisites wait.
func afterState(t TaskMeta, byID map[string]TaskMeta) (ready bool, blocked string) {
	waiting := false
	for _, id := range t.After {
		dep, ok := byID[id]
		if !ok {
			return false, fmt.Sprintf("前置任务 %s 不存在，本任务不运行", id)
		}
		switch dep.Outcome {
		case OutcomeReportedDone:
		case OutcomeRunning, "":
			waiting = true
		case OutcomeFailed, OutcomeCancelled:
			return false, fmt.Sprintf("前置任务 %s 已 %s，本任务不运行", id, dep.Outcome)
		case OutcomeBlocked:
			return false, fmt.Sprintf("前置任务 %s 已阻塞，本任务不运行", id)
		case OutcomePartial, OutcomeUnreported, OutcomeProtocolError:
			return false, fmt.Sprintf("前置任务 %s 未 reported_done（%s），本任务不运行", id, dep.Outcome)
		case OutcomeUnsupported:
			return false, fmt.Sprintf("前置任务 %s 使用不支持的协议，本任务不运行", id)
		default:
			waiting = true
		}
	}
	return !waiting, ""
}

// validateTaskAfter rejects unknown, duplicate and cyclic prerequisites. A
// task can only depend on executions that already exist, but an existing
// graph may already contain a cycle; walking from next catches it.
func validateTaskAfter(tasks []TaskMeta, next TaskMeta) error {
	byID := make(map[string]TaskMeta, len(tasks)+1)
	for _, t := range tasks {
		byID[t.ID] = t
	}
	key := next.ID
	if key == "" {
		key = "\x00next"
	}
	seen := map[string]bool{}
	graph := map[string][]string{}
	for _, t := range tasks {
		graph[t.ID] = t.After
	}
	graph[key] = next.After
	for _, id := range next.After {
		if id == "" {
			return errors.New("--after 不能为空")
		}
		if seen[id] {
			return fmt.Errorf("--after 重复：%s", id)
		}
		seen[id] = true
		if id == next.ID && next.ID != "" {
			return fmt.Errorf("任务不能依赖自己：%s", id)
		}
		if _, ok := byID[id]; !ok {
			return fmt.Errorf("前置任务 %s 不存在", id)
		}
	}
	state := map[string]int{}
	var visit func(string) error
	visit = func(id string) error {
		switch state[id] {
		case 1:
			return fmt.Errorf("依赖成环：%s", id)
		case 2:
			return nil
		}
		state[id] = 1
		for _, dep := range graph[id] {
			if _, ok := graph[dep]; !ok {
				continue // a missing node is reported by afterState, not a cycle
			}
			if err := visit(dep); err != nil {
				return err
			}
		}
		state[id] = 2
		return nil
	}
	return visit(key)
}
