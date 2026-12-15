package schedule

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/apierr"
	"loom/internal/paths"
	"loom/internal/statefile"
)

// Options wires the scheduler to the daemon. Tests replace Now, PollInterval
// and the runners with deterministic fakes.
type Options struct {
	StateFile    string // empty: $XDG_STATE_HOME/loom/scheduled_tasks.json
	Now          func() time.Time
	TickInterval time.Duration
	PollInterval time.Duration
	Validate     Validator
	Precheck     Prechecker
	Agent        AgentRunner
	Shell        ShellRunner
}

type Service struct {
	opts Options
	mu   sync.Mutex
	doc  savedState
	// prechecks holds process-local environment results; checks never rewrite
	// the user's schedule state file.
	prechecks map[string]precheckRecord
	// untext unregisters reloadText.
	untext func()
	// inflight maps an item to its current running round; it is rebuilt from
	// the ledger on restart so a task that survived the daemon still blocks a
	// new round.
	inflight map[string]string
	// unknown maps an item to the round awaiting a status probe on restart.
	// A transient task-store/ptyd read failure keeps the round pending. It
	// stays "running" and keeps its concurrency slot while a bounded reconcile
	// retries with backoff. An authoritative ended or not-found observation
	// settles it; exhausting the retries records an explicit unknown ending and
	// releases the slot so the user can handle the target manually.
	unknown map[string]string
	// seen is the plan-time idempotency ledger. The cursor prevents a slot
	// from being evaluated twice in normal operation, but Update resets the
	// cursor when an item is re-enabled or its cron changes; after a clock
	// rollback that reset can put an already-recorded plan back in the
	// cursor's future. The plan key still refuses to dispatch it again.
	seen map[string]bool
	// invalid maps an item ID to the reason it is not run. It is memory only:
	// a state file written by an older daemon may contain an item this one
	// refuses (for example an enabled cron that never fires), and one bad item
	// must not keep the whole daemon from starting. The file is left as is so
	// the user can fix or delete the item, and the page shows the reason.
	invalid map[string]string
	// bootNotices are emitted once per process through the existing notice
	// channel. They are not persisted, so the state file stays untouched.
	bootNotices []Notice
	subs        map[chan Notice]struct{}
	// nexts caches each item's next slot. Tick is per second; without the
	// cache every enabled item would walk its calendar (up to the five-year
	// horizon) once a second while nothing was due.
	nexts map[string]nextSlot
	// readOnly is why the state file must not be replaced (BG178-01): the
	// scheduler then runs no loop, since no round could be recorded.
	readOnly string
	// saveTries counts ledger writes attempted; tests assert a read-only
	// service attempts none.
	saveTries int
	// nextScans counts cache fills. Tests assert a warm cache does no work
	// instead of timing the scan.
	nextScans int
	// trash holds items deleted less than UndoWindow ago (FT46-05). The item
	// is already gone from the file; its runs stay until Tick purges them, so
	// Restore can put the item back with its ID, cursor and history. It is
	// memory only: after a restart New drops the runs of items no longer listed.
	trash map[string]deletedItem
	// unsaved holds endings from restart probes and failed watcher writes
	// (BG483-02). Keep the slot until the ledger records the result.
	unsaved []finishedRound
	// missedUntil holds the cutoff for missed-slot bookkeeping until it is
	// saved. Tick must apply the catch-up policy before processing live slots.
	missedUntil map[string]time.Time
	// A target returned by a runner already exists, even when recording its
	// ID failed. Keep it in memory and retry the write on an otherwise idle Tick.
	targetDirty bool

	ctx             context.Context
	cancel          context.CancelFunc
	started, closed bool
	wg              sync.WaitGroup
}

// UndoWindow is how long a deleted item can be restored. The page's undo
// toast stays 10 s but pauses while hovered or focused, so the server keeps
// the item longer than any button the user can still click.
const UndoWindow = time.Minute

type deletedItem struct {
	item      Item
	index     int
	cursor    time.Time
	hasCursor bool
	until     time.Time
}

// finishedRound is one round result waiting to be written.
type finishedRound struct {
	runID   string
	status  RunStatus
	summary string
	failure error
	at      time.Time
}

// nextSlot is one item's cached first scheduled minute after cursor.
type nextSlot struct {
	expr   string
	cursor time.Time
	at     time.Time
	ok     bool
}

func (n nextSlot) matches(expr string, cursor time.Time) bool {
	return n.expr == expr && n.cursor.Equal(cursor) && n.cursor.Location() == cursor.Location()
}

// Snapshot is the settings page's list response.
type Snapshot struct {
	Timezone string     `json:"timezone"`
	Now      time.Time  `json:"now"`
	Items    []ItemView `json:"items"`
	// ReadOnly says why nothing runs or saves until loomd restarts.
	ReadOnly string `json:"readOnly,omitempty"`
}

func New(o Options) (*Service, error) {
	if o.StateFile == "" {
		dir, err := paths.StateDir()
		if err != nil {
			return nil, err
		}
		o.StateFile = filepath.Join(dir, "scheduled_tasks.json")
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.TickInterval <= 0 {
		o.TickInterval = time.Second
	}
	if o.PollInterval <= 0 {
		o.PollInterval = time.Second
	}
	s := &Service{opts: o, inflight: map[string]string{}, unknown: map[string]string{}, seen: map[string]bool{}, nexts: map[string]nextSlot{}, prechecks: map[string]precheckRecord{},
		invalid: map[string]string{}, subs: map[chan Notice]struct{}{}, trash: map[string]deletedItem{}, missedUntil: map[string]time.Time{}}
	doc, found, readOnly, err := loadState(o.StateFile)
	if err != nil {
		return nil, fmt.Errorf("读取定时任务状态失败：%w", err)
	}
	s.doc, s.readOnly = doc, readOnly
	if found {
		if s.doc.Items == nil {
			s.doc.Items = []Item{}
		}
		if s.doc.Runs == nil {
			s.doc.Runs = []Run{}
		}
		if s.doc.Cursors == nil {
			s.doc.Cursors = map[string]time.Time{}
		}
		if s.doc.Notices == nil {
			s.doc.Notices = []Notice{}
		}
		for _, item := range s.doc.Items {
			if err := validateItem(item, o.Now()); err != nil {
				// A state file written by an older daemon may hold a single item
				// this one rejects (for example an enabled "0 0 31 2 *" that
				// never fires). Keep the daemon and every other task running;
				// surface this item as invalid until the user fixes or deletes it.
				s.invalid[item.ID] = err.Error()
			}
		}
		s.startupNoticesLocked(o.Now())
		// Runs of an item deleted just before a restart lost their undo
		// window with the process; drop them here, the next save persists it.
		listed := map[string]bool{}
		for _, item := range s.doc.Items {
			listed[item.ID] = true
		}
		s.doc.Runs = slices.DeleteFunc(s.doc.Runs, func(r Run) bool { return !listed[r.ItemID] })
	}
	s.indexRunsLocked()
	s.ctx, s.cancel = context.WithCancel(context.Background())
	unreload, unlock := statefile.OnTextRewritten(s.reloadText), statefile.LockText(stateKind.Name, s.lockText)
	s.untext = func() { unreload(); unlock() }
	return s, nil
}

// indexRunsLocked restores the slot owners and plan keys from the ledger.
func (s *Service) indexRunsLocked() {
	for _, r := range s.doc.Runs {
		s.seen[planKey(r)] = true
		if r.Status == RunRunning {
			// Start probes these outside mu. A manual run must not steal the
			// slot before the probe returns.
			s.inflight[r.ItemID] = r.ID
			s.unknown[r.ItemID] = r.ID
		}
	}
}

func (s *Service) Start() {
	s.mu.Lock()
	if s.started || s.closed || s.readOnly != "" {
		// Read-only: no round could be recorded, so none is reconciled,
		// marked missed or dispatched until loomd restarts (BG178-01).
		s.mu.Unlock()
		return
	}
	s.started = true
	// Publish the downtime boundary before an injected Tick or a concurrent
	// edit can run. Status probes and actual launches stay outside mu.
	s.queueMissedLocked(s.opts.Now())
	s.wg.Add(1)
	s.mu.Unlock()
	go s.run()
}

func (s *Service) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.cancel()
	s.mu.Unlock()
	s.wg.Wait()
	s.mu.Lock()
	// Dispatch can finish during shutdown. Preserve its target for the next
	// daemon if storage recovered before another tick could retry the write.
	if s.targetDirty {
		if err := s.saveLocked(s.doc); err != nil {
			log.Printf("schedule: 关闭时保存运行目标失败: %v", err)
		}
	}
	s.mu.Unlock()
	if s.untext != nil {
		s.untext()
	}
}

// reloadText takes the state file back after the purge of internal data
// rewrote the prompts in it (BG123-01); the purge changed only strings, so
// the file equals s.doc otherwise, and the next save must not undo it.
func (s *Service) reloadText() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reloadTextLocked()
}

// lockText is the service's LockText: the purge rewrites the file while no
// save of the service can run, and the service takes it back before one can.
func (s *Service) lockText(path string, fn func() error) error {
	if path != s.opts.StateFile {
		return fn()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := fn(); err != nil {
		return err
	}
	s.reloadTextLocked()
	return nil
}

func (s *Service) reloadTextLocked() {
	doc, found, _, err := loadState(s.opts.StateFile)
	if err != nil || !found || doc.Items == nil || doc.Runs == nil || doc.Cursors == nil {
		return
	}
	// The text rewrite read the last committed ledger. A launch since then
	// may still be waiting for its target ID to reach disk.
	if s.targetDirty {
		for i := range doc.Runs {
			r := &doc.Runs[i]
			if r.Status == RunRunning && r.TaskID == "" && r.TerminalID == "" {
				if cur, err := s.runByIDLocked(r.ID); err == nil {
					r.TaskID, r.TerminalID = cur.TaskID, cur.TerminalID
				}
			}
		}
	}
	s.doc = doc
}

func (s *Service) run() {
	defer s.wg.Done()
	s.resumeRounds()
	ticker := time.NewTicker(s.opts.TickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.Tick(s.opts.Now())
		}
	}
}

// pendingStart is a round recorded as running whose dispatch happens after
// the ledger write and outside the lock.
type pendingStart struct {
	item  Item
	runID string
}

// Tick processes one clock observation. It is exported so the acceptance
// tests can drive the scheduler with an injected clock instead of waiting for
// a wall-clock minute.
func (s *Service) Tick(now time.Time) {
	s.mu.Lock()
	if s.closed || s.readOnly != "" {
		s.mu.Unlock()
		return
	}
	s.advanceAndUnlock(now, true)
}

// advanceLocked applies queued results, downtime and (on a live Tick) new
// slots in that order. All slot changes take effect in the same ledger write.
func (s *Service) advanceLocked(now time.Time, live bool) []pendingStart {
	next := s.doc
	cloned := false
	ensureNext := func() *savedState {
		if !cloned {
			next = s.doc.clone()
			cloned = true
		}
		return &next
	}
	var starts []pendingStart
	var purged []string
	firstRun, firstNotice := len(s.doc.Runs), len(s.doc.Notices)
	if live && s.hasExpiredTrashLocked(now) {
		purged = s.purgeTrashLocked(ensureNext(), now)
		firstRun = len(next.Runs)
	}
	// A result can free its item's slot for a catch-up or a live round
	// in the same write. Leave inflight unchanged until it succeeds.
	var freed map[string]bool
	if len(s.unsaved) > 0 {
		st := ensureNext()
		freed = map[string]bool{}
		for _, f := range s.unsaved {
			s.finishRun(st, f.runID, f.status, f.summary, f.failure, f.at)
			freed[f.runID] = true
		}
	}
	var lines []string
	for _, item := range s.doc.Items {
		if !item.Enabled {
			continue
		}
		if s.invalid[item.ID] != "" {
			continue // explicit invalid item; never dispatch it
		}
		if s.unknown[item.ID] != "" {
			continue // liveness unproven after restart; reconcile owns this item
		}
		cutoff, pending := s.missedUntil[item.ID]
		if !live && !pending {
			continue
		}
		// The ledger preserves the instant and its old offset. Cron follows
		// the scheduler clock's timezone, including its calendar transitions.
		cursor := s.doc.Cursors[item.ID].In(now.Location())
		if !pending && !cursor.IsZero() {
			if cached, ok := s.nexts[item.ID]; ok && cached.matches(item.Cron, cursor) {
				if !cached.ok || now.Before(cached.at) {
					continue // fast path: cached and not due; skip cron parse & state clone
				}
			}
		}
		c, err := ParseCron(item.Cron)
		if err != nil {
			continue // saved items are validated; never execute a broken expression
		}
		if cursor.IsZero() {
			cursor = now
			if pending {
				cursor = cutoff.In(now.Location())
			}
			ensureNext().Cursors[item.ID] = cursor
			_, _ = s.nextSlotLocked(c, item, cursor)
		}
		owner := s.inflight[item.ID]
		busy := owner != "" && !freed[owner]
		if pending {
			// Retry the original downtime window, even if the first live
			// slot is already due by the time storage recovers.
			if last, _, missed, ok := c.Latest(cursor.In(cutoff.Location()), cutoff); ok {
				cursor = last.In(now.Location())
				st := ensureNext()
				st.Cursors[item.ID] = cursor
				_, _ = s.nextSlotLocked(c, item, cursor)
				start, line := s.recordMissedLocked(st, item, last, missed+1, busy, now)
				if start != nil {
					starts = append(starts, *start)
					busy = true
				}
				if line != "" {
					lines = append(lines, line)
				}
			}
		}
		if !live {
			continue
		}
		slot, found := s.nextSlotLocked(c, item, cursor)
		if !found || now.Before(slot.at) {
			continue // cached: nothing is due, so do not scan the calendar
		}
		last, prior, missed, ok := c.Latest(cursor, now)
		if !ok {
			continue
		}
		st := ensureNext()
		if missed > 0 && !s.seen[planKey(Run{ItemID: item.ID, Plan: prior, Trigger: TriggerSchedule})] {
			run := Run{ID: store.NewID(), ItemID: item.ID, Plan: prior, Trigger: TriggerSchedule, Status: RunMissed,
				Summary: fmt.Sprintf("错过 %d 轮（最近计划 %s）", missed, prior.In(now.Location()).Format("01-02 15:04")),
				Started: now}
			finished := now
			run.Finished = &finished
			st.Runs = append(st.Runs, run)
		}
		st.Cursors[item.ID] = last
		_, _ = s.nextSlotLocked(c, item, last) // cache the slot after the advance
		key := planKey(Run{ItemID: item.ID, Plan: last, Trigger: TriggerSchedule})
		if s.seen[key] {
			// Already recorded at this plan time. The cursor alone is not
			// enough after a clock rollback plus an edit that reset it.
			continue
		}
		if busy {
			run := Run{ID: store.NewID(), ItemID: item.ID, Plan: last, Trigger: TriggerSchedule, Status: RunSkipped,
				Summary: "上一轮仍在运行，跳过本轮", Started: now}
			finished := now
			run.Finished = &finished
			st.Runs = append(st.Runs, run)
			continue
		}
		run := Run{ID: store.NewID(), ItemID: item.ID, Plan: last, Trigger: TriggerSchedule, Status: RunRunning, Started: now}
		st.Runs = append(st.Runs, run)
		starts = append(starts, pendingStart{item: item, runID: run.ID})
	}
	if len(lines) > 0 {
		next.Notices = append(next.Notices, Notice{ID: store.NewID(), Title: fmt.Sprintf("%d 个定时任务错过了", len(lines)), Body: strings.Join(lines, "；"), At: now.UTC()})
	}
	if cloned || s.targetDirty {
		if err := s.saveLocked(next); err != nil {
			log.Printf("schedule: 保存调度状态失败，下次调度时重试: %v", err)
			return nil
		}
	}
	// Undo restores the old cursor, so keep its cutoff. Items awaiting a
	// status probe also retain theirs until reconciliation can apply it.
	for id := range s.missedUntil {
		if _, deleted := s.trash[id]; !deleted && s.unknown[id] == "" {
			delete(s.missedUntil, id)
		}
	}
	for _, id := range purged {
		delete(s.trash, id)
		delete(s.inflight, id)
		delete(s.unknown, id)
		delete(s.invalid, id)
		delete(s.missedUntil, id)
	}
	for _, f := range s.unsaved {
		s.clearInflightLocked(f.runID)
	}
	s.unsaved = nil
	for _, n := range next.Notices[firstNotice:] {
		s.publishLocked(n)
	}
	for _, run := range next.Runs[firstRun:] {
		s.seen[planKey(run)] = true
	}
	for _, p := range starts {
		s.inflight[p.item.ID] = p.runID
	}
	return starts
}

// advanceAndUnlock reserves each new round in the ledger under mu, then
// drops the lock before calling a runner. Close waits for the whole batch.
func (s *Service) advanceAndUnlock(now time.Time, live bool) {
	starts := s.advanceLocked(now, live)
	if len(starts) > 0 {
		s.wg.Add(1)
	}
	s.mu.Unlock()
	if len(starts) > 0 {
		defer s.wg.Done()
		for _, p := range starts {
			s.start(p.item, p.runID)
		}
	}
}

func (s *Service) hasExpiredTrashLocked(now time.Time) bool {
	for _, d := range s.trash {
		if !now.Before(d.until) {
			return true
		}
	}
	return false
}

// purgeTrashLocked drops from next the runs of deleted items whose undo
// window has passed and returns their IDs. The caller forgets them only after
// next is saved, so a failed write retries on the following tick.
func (s *Service) purgeTrashLocked(next *savedState, now time.Time) []string {
	var ids []string
	for id, d := range s.trash {
		if !now.Before(d.until) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	gone := map[string]bool{}
	for _, id := range ids {
		gone[id] = true
	}
	next.Runs = slices.DeleteFunc(next.Runs, func(r Run) bool { return gone[r.ItemID] })
	return ids
}

// nextSlotLocked returns the first scheduled minute after cursor, computing
// and caching it once per item, expression and cursor. Tick compares now with
// the cached value, so a per-second tick that is not due does no calendar
// walk at all.
func (s *Service) nextSlotLocked(c Cron, item Item, cursor time.Time) (nextSlot, bool) {
	if n, ok := s.nexts[item.ID]; ok && n.matches(item.Cron, cursor) {
		return n, n.ok
	}
	at, ok := c.Next(cursor)
	s.nextScans++
	n := nextSlot{expr: item.Cron, cursor: cursor, at: at, ok: ok}
	s.nexts[item.ID] = n
	return n, ok
}

// queueMissedLocked keeps each item's original cutoff until its missed
// slots are saved. A later enable or cron change starts a new schedule.
func (s *Service) queueMissedLocked(now time.Time) {
	for _, item := range s.doc.Items {
		if !item.Enabled || s.invalid[item.ID] != "" {
			continue
		}
		if _, pending := s.missedUntil[item.ID]; !pending {
			s.missedUntil[item.ID] = now
		}
	}
}

// recordMissedLocked adds one summary and the optional catch-up round to
// the proposed ledger. The caller advances the cursor even for a known slot.
func (s *Service) recordMissedLocked(next *savedState, item Item, last time.Time, count int, busy bool, now time.Time) (*pendingStart, string) {
	run := Run{ItemID: item.ID, Plan: last, Trigger: TriggerSchedule, Status: RunMissed, Started: now, Finished: &now}
	if s.seen[planKey(run)] {
		return nil, "" // a cursor reset after a clock rollback can bring a slot back
	}
	run.ID = store.NewID()
	run.Summary = fmt.Sprintf("错过 %d 轮（最近计划 %s）", count, last.In(now.Location()).Format("01-02 15:04"))
	outcome := "未补跑"
	var start *pendingStart
	if item.CatchUp {
		catchUp := Run{ID: store.NewID(), ItemID: item.ID, Plan: last, Trigger: TriggerCatchUp, Status: RunRunning, Started: now}
		if busy {
			outcome = "上一轮仍在运行，未补跑"
			catchUp.Status, catchUp.Summary, catchUp.Finished = RunSkipped, outcome, &now
		} else {
			outcome = "已补跑"
			start = &pendingStart{item: item, runID: catchUp.ID}
		}
		run.Summary += "，" + outcome
		next.Runs = append(next.Runs, run, catchUp)
	} else {
		next.Runs = append(next.Runs, run)
	}
	if item.Notify == NotifyOff {
		return start, ""
	}
	return start, fmt.Sprintf("%s（%s）错过 %d 轮，%s", item.Name, shortWhen(last, now), count, outcome)
}

// shortWhen shows a slot as 15:04 on the same local day, else with the date.
func shortWhen(t, now time.Time) string {
	t = t.In(now.Location())
	if y, m, d := t.Date(); y == now.Year() && m == now.Month() && d == now.Day() {
		return t.Format("15:04")
	}
	return t.Format("01-02 15:04")
}

// liveness is what one Status observation proves about a round left running
// by a previous daemon.
type liveness int

const (
	// livenessUnknown: the read failed. Neither survival nor termination is
	// proven, so the round and its concurrency slot must be kept.
	livenessUnknown liveness = iota
	// livenessAlive: an authoritative answer says the task or terminal is
	// still running.
	livenessAlive
	// livenessEnded: an authoritative answer carries the terminal result.
	livenessEnded
	// livenessGone: the target record no longer exists, an authoritative
	// terminal state.
	livenessGone
)

const (
	maxStatusBackoff  = 30 * time.Second
	maxStatusFailures = 10
)

// statusBackoff doubles the poll interval after every failed status read,
// capped at 30 s.
func statusBackoff(poll time.Duration, failures int) time.Duration {
	d := poll
	for i := 0; i < failures && d < maxStatusBackoff; i++ {
		d *= 2
	}
	return min(d, maxStatusBackoff)
}

// statusReadFailure returns a terminal warning only after the retry budget
// is exhausted. Keep the target so a surviving task can be inspected.
func statusReadFailure(run Run, failures int, readErr error) error {
	if failures < maxStatusFailures {
		log.Printf("schedule: 读取运行 %s（目标 %s）状态失败（%d/%d），保留轮次与名额并重试: %v",
			run.ID, run.TaskID+run.TerminalID, failures, maxStatusFailures, readErr)
		return nil
	}
	action := "原终端可能仍在运行，请打开对应终端检查并手动结束"
	if run.TaskID != "" {
		action = fmt.Sprintf("原任务可能仍在运行，请检查并手动结束：argo task stop %s", run.TaskID)
	}
	return fmt.Errorf("连续 %d 次读取运行状态失败，本轮已标为状态未知并释放名额；%s。最后错误：%w",
		maxStatusFailures, action, readErr)
}

// observeRound queries one round's target. A not-found error is an
// authoritative terminal state; every other error means the liveness is
// unknown and the caller must keep the round and its concurrency slot until a
// later retry. Shell adapters already translate a missing terminal into an
// Alive:false state instead of an error.
func (s *Service) observeRound(r Run) (liveness, finishedRound, error) {
	result := finishedRound{runID: r.ID}
	if r.TaskID != "" && s.opts.Agent != nil {
		st, err := s.opts.Agent.Status(r.TaskID)
		switch {
		case errors.Is(err, os.ErrNotExist):
			result.status, result.failure = RunFailed, errors.New("重启后任务或终端记录已不存在")
			return livenessGone, result, nil
		case err != nil:
			return livenessUnknown, result, err
		case st.Ended:
			result.status, result.summary, result.failure = agentOutcome(st)
			return livenessEnded, result, nil
		default:
			return livenessAlive, result, nil
		}
	}
	if r.TerminalID != "" && s.opts.Shell != nil {
		st, err := s.opts.Shell.Status(r.TerminalID)
		if err != nil {
			return livenessUnknown, result, err
		}
		if st.Alive {
			return livenessAlive, result, nil
		}
		result.status, result.summary, result.failure = shellOutcome(st)
		return livenessEnded, result, nil
	}
	// No target was recorded, or the matching runner is not wired in.
	result.status, result.failure = RunFailed, errors.New("Argo 在派发过程中退出，本轮状态未知")
	return livenessGone, result, nil
}

// resumeRounds reconciles rounds left "running" by a previous daemon. A task or
// terminal that survived keeps blocking the next round; a finished or
// not-found one is recorded with its real result. A transient status read
// proves nothing: the round stays "running" with its slot held and a
// reconcile goroutine retries with backoff until the truth is known or the
// bounded retry budget marks the round unknown and releases the slot.
func (s *Service) resumeRounds() {
	type observation struct {
		run    Run
		live   liveness
		result finishedRound
	}
	s.mu.Lock()
	var observed []observation
	for _, r := range s.doc.Runs {
		if r.Status == RunRunning && s.unknown[r.ItemID] == r.ID {
			observed = append(observed, observation{run: r})
		}
	}
	s.mu.Unlock()

	// Probing runners may block. Stage all the observations outside mu,
	// then settle results and missed slots together.
	for i := range observed {
		o := &observed[i]
		o.live, o.result, _ = s.observeRound(o.run)
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	for _, o := range observed {
		if s.unknown[o.run.ItemID] != o.run.ID {
			continue // purged during the probe
		}
		if o.live == livenessUnknown {
			s.wg.Add(1)
			go s.reconcileUnknown(o.run)
			continue
		}
		s.resolveRoundLocked(o.run, o.live, o.result)
	}
	s.advanceAndUnlock(s.opts.Now(), false)
}

// An observed ending releases its slot only after a successful write. A
// surviving target keeps the slot and hands off to the regular watcher.
func (s *Service) resolveRoundLocked(run Run, live liveness, result finishedRound) {
	delete(s.unknown, run.ItemID)
	if live != livenessAlive {
		result.at = s.opts.Now()
		s.unsaved = append(s.unsaved, result)
		return
	}
	s.wg.Add(1)
	if run.TaskID != "" {
		go s.watchAgent(run.ID, run.TaskID)
	} else {
		go s.watchShell(run.ID, run.TerminalID)
	}
}

func waitPoll(ctx context.Context, timer *time.Timer, d time.Duration) bool {
	timer.Reset(d)
	select {
	case <-ctx.Done():
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		return false
	case <-timer.C:
		return true
	}
}

func newStoppedTimer() *time.Timer {
	t := time.NewTimer(0)
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	return t
}

// reconcileUnknown holds the slot through the probe. Once resolved, queue
// the result and the item's missed slots under the same lock so a live Tick
// cannot consume downtime between the two.
func (s *Service) reconcileUnknown(run Run) {
	defer s.wg.Done()
	timer := newStoppedTimer()
	defer timer.Stop()
	for failures := 0; waitPoll(s.ctx, timer, statusBackoff(s.opts.PollInterval, failures)); failures++ {
		live, result, probeErr := s.observeRound(run)
		s.mu.Lock()
		if s.closed || s.unknown[run.ItemID] != run.ID {
			s.mu.Unlock()
			return
		}
		if live == livenessUnknown {
			result.failure = statusReadFailure(run, failures+1, probeErr)
			if result.failure == nil {
				s.mu.Unlock()
				continue
			}
			result.status = RunUnknown
		}
		s.resolveRoundLocked(run, live, result)
		s.advanceAndUnlock(s.opts.Now(), false)
		return
	}
}

func (s *Service) start(item Item, runID string) {
	if s.opts.Validate == nil {
		s.finish(runID, RunFailed, "", errors.New("目标目录校验未接入"), s.opts.Now())
		return
	}
	dir, err := s.opts.Validate.Resolve(item.ProjectID, item.WorkspaceID, item.Dir)
	if err != nil {
		s.finish(runID, RunFailed, "", fmt.Errorf("目标目录不可用：%w", err), s.opts.Now())
		return
	}
	if item.Mode == ModeShell {
		s.cleanupShellTerminals(item.ID, runID)
	}
	// A batch is saved together but dispatched one at a time outside mu.
	// Check ownership after potentially slow validation and terminal cleanup.
	s.mu.Lock()
	held := s.inflight[item.ID] == runID
	_, deleted := s.trash[item.ID]
	s.mu.Unlock()
	if !held {
		return // the round was purged
	}
	if deleted {
		s.finish(runID, RunSkipped, "定时任务已删除，跳过本轮", nil, s.opts.Now())
		return
	}
	name := fmt.Sprintf("定时 · %s", item.Name)
	switch item.Mode {
	case ModeAgent:
		if s.opts.Agent == nil {
			s.finish(runID, RunFailed, "", errors.New("Agent 执行器未接入"), s.opts.Now())
			return
		}
		id, err := s.opts.Agent.Start(AgentSpec{Name: name, Prompt: item.Prompt, Workdir: dir, Role: item.Role, CLI: item.CLI, Autonomy: item.Autonomy})
		if err != nil {
			s.finish(runID, RunFailed, "", err, s.opts.Now())
			return
		}
		if !s.setRunTarget(runID, id, "") {
			// The task exists even if the ledger write failed; keep watching so
			// the user still gets a terminal notice in this process.
			log.Printf("schedule: 记录任务 %s 失败", id)
		}
		s.wg.Add(1)
		go s.watchAgent(runID, id)
	case ModeShell:
		if s.opts.Shell == nil {
			s.finish(runID, RunFailed, "", errors.New("终端执行器未接入"), s.opts.Now())
			return
		}
		id, err := s.opts.Shell.Start(ShellSpec{WS: item.WorkspaceID, CWD: dir, Command: item.Command, Title: name})
		if err != nil {
			s.finish(runID, RunFailed, "", err, s.opts.Now())
			return
		}
		if !s.setRunTarget(runID, "", id) {
			log.Printf("schedule: 记录终端 %s 失败", id)
		}
		s.wg.Add(1)
		go s.watchShell(runID, id)
	default:
		s.finish(runID, RunFailed, "", errors.New("未知执行方式："+string(item.Mode)), s.opts.Now())
	}
}

func (s *Service) setRunTarget(runID, taskID, terminalID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.doc.Runs {
		if s.doc.Runs[i].ID != runID {
			continue
		}
		s.doc.Runs[i].TaskID, s.doc.Runs[i].TerminalID = taskID, terminalID
		s.targetDirty = true
		return s.saveLocked(s.doc) == nil
	}
	return false
}

func (s *Service) watchAgent(runID, taskID string) {
	defer s.wg.Done()
	timer := newStoppedTimer()
	defer timer.Stop()
	failures := 0
	for {
		if !waitPoll(s.ctx, timer, statusBackoff(s.opts.PollInterval, failures)) {
			return // the ledger keeps "running"; resume reconciles next start
		}
		st, err := s.opts.Agent.Status(taskID)
		if errors.Is(err, os.ErrNotExist) {
			// The task record is gone for good: an authoritative ending.
			s.finish(runID, RunFailed, "", errors.New("任务记录已不存在"), s.opts.Now())
			return
		}
		if err != nil {
			failures++
			if failure := statusReadFailure(Run{ID: runID, TaskID: taskID}, failures, err); failure != nil {
				s.finish(runID, RunUnknown, "", failure, s.opts.Now())
				return
			}
			continue
		}
		failures = 0
		if !st.Ended {
			continue
		}
		status, summary, failure := agentOutcome(st)
		s.finish(runID, status, summary, failure, s.opts.Now())
		return
	}
}

// cleanupShellTerminals removes exited terminals left by earlier rounds of the
// same item. It never kills a terminal that is still alive; concurrency policy
// owns that case and skips the new round instead.
func (s *Service) cleanupShellTerminals(itemID, currentRunID string) {
	if s.opts.Shell == nil {
		return
	}
	s.mu.Lock()
	seen := map[string]bool{}
	var ids []string
	for _, run := range s.doc.Runs {
		if run.ItemID != itemID || run.ID == currentRunID || run.TerminalID == "" || seen[run.TerminalID] {
			continue
		}
		seen[run.TerminalID] = true
		ids = append(ids, run.TerminalID)
	}
	s.mu.Unlock()
	for _, id := range ids {
		st, err := s.opts.Shell.Status(id)
		if err != nil {
			log.Printf("schedule: 检查旧终端 %s 失败，保留: %v", id, err)
			continue
		}
		if st.Alive {
			continue
		}
		if err := s.opts.Shell.Kill(id); err != nil {
			log.Printf("schedule: 清理旧终端 %s 失败: %v", id, err)
		}
	}
}

func (s *Service) watchShell(runID, terminalID string) {
	defer s.wg.Done()
	timer := newStoppedTimer()
	defer timer.Stop()
	failures := 0
	for {
		if !waitPoll(s.ctx, timer, statusBackoff(s.opts.PollInterval, failures)) {
			return
		}
		st, err := s.opts.Shell.Status(terminalID)
		if err != nil {
			// A missing terminal already arrives as Alive:false; an error here
			// proves neither survival nor termination.
			failures++
			if failure := statusReadFailure(Run{ID: runID, TerminalID: terminalID}, failures, err); failure != nil {
				s.finish(runID, RunUnknown, "", failure, s.opts.Now())
				return
			}
			continue
		}
		failures = 0
		if st.Alive {
			continue
		}
		status, summary, failure := shellOutcome(st)
		s.finish(runID, status, summary, failure, s.opts.Now())
		return
	}
}

func agentOutcome(st AgentState) (RunStatus, string, error) {
	summary := strings.TrimSpace(st.Summary)
	if summary == "" {
		summary = strings.TrimSpace(st.Outcome)
	}
	if st.Failed {
		switch {
		case st.Error != "" && st.ErrorSummary != "":
			return RunFailed, summary, apierr.Wrap(errors.New(st.Error), st.ErrorCode, st.ErrorSummary)
		case st.Error != "":
			return RunFailed, summary, errors.New(st.Error)
		}
		return RunFailed, summary, errors.New("任务失败：" + st.Outcome)
	}
	return RunDone, summary, nil
}

func shellOutcome(st ShellState) (RunStatus, string, error) {
	if st.ExitCode == nil {
		return RunFailed, "", errors.New("终端已结束，但没有退出码")
	}
	if *st.ExitCode == 0 {
		return RunDone, "退出码 0", nil
	}
	return RunFailed, fmt.Sprintf("退出码 %d", *st.ExitCode), nil
}

func (s *Service) finish(runID string, status RunStatus, summary string, failure error, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.doc.clone()
	notice := s.finishRun(&next, runID, status, summary, failure, at)
	if err := s.saveLocked(next); err != nil {
		log.Printf("schedule: 保存运行结果失败，下次调度时重写: %v", err)
		s.unsaved = append(s.unsaved, finishedRound{runID: runID, status: status, summary: summary, failure: failure, at: at})
		return
	}
	s.clearInflightLocked(runID)
	if notice != nil {
		s.publishLocked(*notice)
	}
}

// clearInflightLocked releases the item's concurrency slot and any retry
// marker only after the finished round was persisted. A failed write keeps both
// closed so the next tick skips rather than dispatching a duplicate round. The
// slot is found by its run ID, not through the ledger (BG483-01).
func (s *Service) clearInflightLocked(runID string) {
	for itemID, id := range s.inflight {
		if id == runID {
			delete(s.inflight, itemID)
		}
	}
	for itemID, id := range s.unknown {
		if id == runID {
			delete(s.unknown, itemID)
		}
	}
}

// finishRun mutates next and returns a notice for done, failed or unknown rounds.
// failure is why the round failed (nil when it did not); the run keeps it
// in the error response form (apierr): summary, original text, code.
func (s *Service) finishRun(next *savedState, runID string, status RunStatus, summary string, failure error, at time.Time) *Notice {
	for i := range next.Runs {
		run := &next.Runs[i]
		if run.ID != runID {
			continue
		}
		if run.Status != RunRunning {
			return nil
		}
		// A test clock or a stepped wall clock must not record an end before
		// the start; the run's own start is the floor.
		if at.Before(run.Started) {
			at = run.Started
		}
		run.Status, run.Summary = status, summary
		run.Error, run.ErrorDetail, run.ErrorCode = "", "", ""
		if failure != nil {
			b := apierr.BodyOf(failure)
			run.Error, run.ErrorDetail, run.ErrorCode = b.Error, b.Detail, b.Code
		}
		run.Finished = &at
		if status != RunDone && status != RunFailed && status != RunUnknown {
			return nil
		}
		if _, deleted := s.trash[run.ItemID]; deleted {
			return nil // recorded for a possible undo; a deleted item does not notify
		}
		name := run.ItemID
		for _, item := range next.Items {
			if item.ID == run.ItemID {
				if !wantsNotice(item, *run) {
					return nil // recorded only: nothing worth a toast (FT55-02)
				}
				name = item.Name
				break
			}
		}
		title := fmt.Sprintf("定时任务「%s」完成", name)
		body := summary
		if status == RunFailed {
			title = fmt.Sprintf("定时任务「%s」失败", name)
			if run.Error != "" {
				body = run.Error
			}
		}
		if status == RunUnknown {
			title = fmt.Sprintf("定时任务「%s」状态未知", name)
			body = run.Error
		}
		if body == "" {
			body = "运行已结束"
		}
		n := Notice{ID: store.NewID(), Title: title, Body: body, At: at.UTC(), ItemID: run.ItemID, RunID: run.ID, TaskID: run.TaskID, TerminalID: run.TerminalID}
		for _, item := range next.Items {
			if item.ID == run.ItemID {
				n.WS = item.WorkspaceID
				break
			}
		}
		next.Notices = append(next.Notices, n)
		return &n
	}
	return nil
}

// wantsNotice decides in loomd, not per page, whether a finished round is
// announced. Unknown always notifies because the target may need manual
// handling. Otherwise "failure" is the round's own result: a non-zero exit code
// for shell, a failed task for an Agent. A manual round always answers the user
// who just started it.
func wantsNotice(item Item, run Run) bool {
	if run.Status == RunUnknown {
		return true // an operational warning that needs a human, not a result preference
	}
	if run.Trigger == TriggerManual {
		return true
	}
	switch item.Notify {
	case NotifyOff:
		return false
	case NotifyFailure:
		return run.Status == RunFailed
	}
	return true
}

func planKey(r Run) string {
	if r.Trigger == TriggerManual {
		return "manual\x00" + r.ID
	}
	// A missed record and its catch-up share a slot. Either one can be
	// the only surviving record after the ledger is trimmed.
	return r.ItemID + "\x00" + r.Plan.UTC().Format(time.RFC3339Nano)
}

func (s *Service) publishLocked(n Notice) {
	for ch := range s.subs {
		select {
		case ch <- n:
		default: // persisted history remains available
		}
	}
}

// startupNoticesLocked adds one in-memory notice when the loaded state has
// invalid items. It is replayed by Notices() like history but deliberately not
// written to the state file, so the daemon never rewrites user data on load.
func (s *Service) startupNoticesLocked(now time.Time) {
	if len(s.invalid) == 0 {
		return
	}
	var lines []string
	for _, item := range s.doc.Items {
		reason, ok := s.invalid[item.ID]
		if !ok {
			continue
		}
		name := item.Name
		if name == "" {
			name = item.ID
		}
		lines = append(lines, fmt.Sprintf("%s（%s）：%s", name, item.Cron, reason))
	}
	title := fmt.Sprintf("%d 个定时任务无效，已跳过", len(lines))
	body := strings.Join(lines, "；") + "。状态文件没有改动；请在「设置 › 定时任务」里编辑或删除这些任务。"
	s.bootNotices = append(s.bootNotices, Notice{ID: store.NewID(), Title: title, Body: body, At: now.UTC()})
}

func validateItem(item Item, now time.Time) error {
	if strings.TrimSpace(item.Name) == "" {
		return errors.New("名称不能为空")
	}
	c, err := ParseCron(item.Cron)
	if err != nil {
		return err
	}
	// An enabled item whose expression never matches burns a calendar scan on
	// every tick and holds the service lock while doing it (e.g. 2 月 31 日).
	if item.Enabled {
		if _, ok := c.Next(now); !ok {
			return errors.New("这个时间表在 5 年内不会触发")
		}
	}
	if item.ProjectID == "" || item.WorkspaceID == "" || item.Dir == "" {
		return errors.New("需要项目、工作区和目录")
	}
	switch item.Notify {
	case NotifyAlways, NotifyFailure, NotifyOff:
	default:
		return fmt.Errorf("通知档位无效：%q", item.Notify)
	}
	switch item.Mode {
	case ModeAgent:
		if item.Role == "" && item.CLI == "" {
			return errors.New("Agent 方式需要选择角色或 CLI")
		}
		if !model.ValidAutonomy(item.Autonomy) {
			return fmt.Errorf("权限级别无效：%q（full、workspace-shell、workspace、readonly）", item.Autonomy)
		}
		if strings.TrimSpace(item.Prompt) == "" {
			return errors.New("Agent 方式需要提示词")
		}
		if item.Command != "" {
			return errors.New("Agent 方式不接受命令")
		}
	case ModeShell:
		if strings.TrimSpace(item.Command) == "" {
			return errors.New("Shell 方式需要命令")
		}
		if item.Role != "" || item.CLI != "" || item.Autonomy != "" || item.Prompt != "" {
			return errors.New("Shell 方式不接受角色、CLI、自主级别或提示词")
		}
	default:
		return fmt.Errorf("未知执行方式：%q", item.Mode)
	}
	return nil
}

func normalizeItem(item *Item) {
	item.Name = strings.TrimSpace(item.Name)
	item.Cron = strings.Join(strings.Fields(item.Cron), " ")
	item.Dir = strings.TrimSpace(item.Dir)
	item.Prompt = strings.TrimSpace(item.Prompt)
	item.Command = strings.TrimSpace(item.Command)
	if item.Mode == ModeAgent && item.Autonomy == "" {
		item.Autonomy = AutonomyReadonly
	}
}

// NextRun is the next scheduled minute for an enabled item.
func (s *Service) nextRunLocked(item Item, cursor, now time.Time) *time.Time {
	if !item.Enabled || s.invalid[item.ID] != "" || s.readOnly != "" {
		return nil // a read-only scheduler runs nothing until restart
	}
	cursor = cursor.In(now.Location())
	base := now
	if cursor.After(base) {
		base = cursor
	}
	if !cursor.IsZero() {
		if cached, ok := s.nexts[item.ID]; ok && cached.matches(item.Cron, cursor) {
			if !base.After(cursor) {
				if !cached.ok {
					return nil
				}
				t := cached.at
				return &t
			}
			if cached.ok && cached.at.After(base) {
				t := cached.at
				return &t
			}
		}
	}
	c, err := ParseCron(item.Cron)
	if err != nil {
		return nil
	}
	if t, ok := c.Next(base); ok {
		return &t
	}
	return nil
}

// Snapshot lists items with the next run and the latest round.
func (s *Service) Snapshot() Snapshot {
	type environmentSample struct {
		item      Item
		key       string
		recordKey string
	}

	// Environment 可能 stat 挂起的网络盘或查询 CLI profile，因此必须在锁外计算。
	// 只有定义和已存预检记录都未变化时才采用采样，避免把旧结果用于新状态。
	s.mu.Lock()
	samples := make(map[string]environmentSample)
	for _, item := range s.doc.Items {
		if record, ok := s.prechecks[item.ID]; ok {
			samples[item.ID] = environmentSample{item: item, recordKey: record.environment}
		}
	}
	s.mu.Unlock()
	for id, sample := range samples {
		sample.key = s.environmentKey(sample.item)
		samples[id] = sample
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opts.Now()
	out := Snapshot{Timezone: now.Location().String(), Now: now, Items: make([]ItemView, 0, len(s.doc.Items)), ReadOnly: s.readOnly}
	for _, item := range s.doc.Items {
		view := ItemView{Item: item, NextRun: s.nextRunLocked(item, s.doc.Cursors[item.ID], now)}
		if reason, ok := s.invalid[item.ID]; ok {
			view.Invalid, view.InvalidReason = true, reason
		}
		sample, sampled := samples[item.ID]
		record, hasPrecheck := s.prechecks[item.ID]
		environmentValid := sampled && hasPrecheck && sample.item == item && sample.recordKey == record.environment
		view.Precheck = s.precheckViewLocked(item, sample.key, environmentValid)
		for i := len(s.doc.Runs) - 1; i >= 0; i-- {
			if s.doc.Runs[i].ItemID == item.ID {
				run := s.doc.Runs[i]
				view.LastRun = &run
				break
			}
		}
		out.Items = append(out.Items, view)
	}
	return out
}

// RunsBetween lists the rounds that overlap [from,to): a finished round in the
// window, a running round started in it, or a planned round whose minute is in
// it. The result is chronological, oldest first, and is a read-only snapshot.
func (s *Service) RunsBetween(from, to time.Time) []Run {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Run{}
	for _, r := range s.doc.Runs {
		if _, deleted := s.trash[r.ItemID]; deleted {
			continue
		}
		at := r.Plan
		switch {
		case r.Finished != nil:
			at = *r.Finished
		case !r.Started.IsZero():
			at = r.Started
		}
		if at.Before(from) || !at.Before(to) {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Plan.Equal(out[j].Plan) {
			return out[i].Plan.Before(out[j].Plan)
		}
		return out[i].Started.Before(out[j].Started)
	})
	return out
}

func (s *Service) Runs(itemID string, limit int) ([]Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	found := false
	for _, item := range s.doc.Items {
		if item.ID == itemID {
			found = true
			break
		}
	}
	if !found {
		return nil, ErrNotFound
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	out := []Run{}
	for i := len(s.doc.Runs) - 1; i >= 0 && len(out) < limit; i-- {
		if s.doc.Runs[i].ItemID == itemID {
			out = append(out, s.doc.Runs[i])
		}
	}
	return out, nil
}

func (s *Service) Run(id string) (Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runByIDLocked(id)
}

func (s *Service) runByIDLocked(id string) (Run, error) {
	for i := len(s.doc.Runs) - 1; i >= 0; i-- {
		if s.doc.Runs[i].ID == id {
			return s.doc.Runs[i], nil
		}
	}
	return Run{}, ErrNotFound
}

func (s *Service) Item(id string) (Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range s.doc.Items {
		if item.ID == id {
			return item, nil
		}
	}
	return Item{}, ErrNotFound
}

func (s *Service) Create(item Item) (Item, error) {
	now := s.opts.Now()
	item.ID = store.NewID()
	item.Enabled = false // every new item starts disabled
	if item.Notify == "" {
		item.Notify = NotifyFailure
	}
	item.Created, item.Updated = now, now
	normalizeItem(&item)
	if err := validateItem(item, now); err != nil {
		return Item{}, fmt.Errorf("%w：%v", ErrInvalid, err)
	}
	dir, check := s.runPrecheck(context.Background(), item)
	if !check.OK {
		return Item{}, &PrecheckError{Operation: "save", Result: check, Target: check.resolveFailed}
	}
	item.Dir = dir
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Item{}, errors.New("调度器已关闭")
	}
	next := s.doc.clone()
	next.Items = append(next.Items, item)
	if err := s.saveLocked(next); err != nil {
		return Item{}, err
	}
	s.rememberPrecheckForLocked(item, check)
	return item, nil
}

// Patch updates only supplied fields.
type Patch struct {
	Name        *string `json:"name,omitempty"`
	Cron        *string `json:"cron,omitempty"`
	ProjectID   *string `json:"projectId,omitempty"`
	WorkspaceID *string `json:"workspaceId,omitempty"`
	Dir         *string `json:"dir,omitempty"`
	Mode        *Mode   `json:"mode,omitempty"`
	Role        *string `json:"role,omitempty"`
	CLI         *string `json:"cli,omitempty"`
	Autonomy    *string `json:"autonomy,omitempty"`
	Prompt      *string `json:"prompt,omitempty"`
	Command     *string `json:"command,omitempty"`
	CatchUp     *bool   `json:"catchUp,omitempty"`
	Notify      *string `json:"notify,omitempty"`
	Enabled     *bool   `json:"enabled,omitempty"`
}

func (s *Service) Update(id string, p Patch) (Item, error) {
	// Read the base under the lock, then run status probes without blocking the
	// scheduler. The final compare refuses to overwrite an edit made meanwhile.
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return Item{}, errors.New("调度器已关闭")
	}
	original, err := s.itemLocked(id)
	s.mu.Unlock()
	if err != nil {
		return Item{}, err
	}
	item := original
	oldCron := item.Cron
	if p.Name != nil {
		item.Name = *p.Name
	}
	if p.Cron != nil {
		item.Cron = *p.Cron
	}
	if p.ProjectID != nil {
		item.ProjectID = *p.ProjectID
	}
	if p.WorkspaceID != nil {
		item.WorkspaceID = *p.WorkspaceID
	}
	if p.Dir != nil {
		item.Dir = *p.Dir
	}
	if p.Mode != nil {
		item.Mode = *p.Mode
	}
	if p.Role != nil {
		item.Role = *p.Role
	}
	if p.CLI != nil {
		item.CLI = *p.CLI
	}
	if p.Autonomy != nil {
		item.Autonomy = *p.Autonomy
	}
	if p.Prompt != nil {
		item.Prompt = *p.Prompt
	}
	if p.Command != nil {
		item.Command = *p.Command
	}
	if p.CatchUp != nil {
		item.CatchUp = *p.CatchUp
	}
	if p.Notify != nil {
		item.Notify = *p.Notify
	}
	if p.Enabled != nil {
		item.Enabled = *p.Enabled
	}
	// Switching execution mode clears the other mode's fields so a partial
	// patch does not force the client to resend every unrelated field.
	if p.Mode != nil && *p.Mode != original.Mode {
		if item.Mode == ModeShell {
			item.Role, item.CLI, item.Autonomy, item.Prompt = "", "", "", ""
		} else {
			item.Command = ""
		}
	}
	normalizeItem(&item)
	if err := validateItem(item, s.opts.Now()); err != nil {
		return Item{}, fmt.Errorf("%w：%v", ErrInvalid, err)
	}
	var check *PrecheckResult
	// An explicit save of execution fields must recheck the current wrapper,
	// even when the values equal the saved ones. Its script may have changed.
	executionSave := p.ProjectID != nil || p.WorkspaceID != nil || p.Dir != nil || p.Mode != nil ||
		p.Role != nil || p.CLI != nil || p.Autonomy != nil || p.Prompt != nil || p.Command != nil
	if executionSave || (!original.Enabled && item.Enabled) {
		dir, result := s.runPrecheck(context.Background(), item)
		if !result.OK {
			return Item{}, &PrecheckError{Operation: "save", Result: result, Target: result.resolveFailed}
		}
		item.Dir = dir
		check = &result
	}
	item.Updated = s.opts.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Item{}, errors.New("调度器已关闭")
	}
	idx := -1
	for i := range s.doc.Items {
		if s.doc.Items[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return Item{}, ErrNotFound
	}
	if s.doc.Items[idx] != original {
		return Item{}, ErrChanged
	}
	next := s.doc.clone()
	next.Items[idx] = item
	// A new expression or a fresh enable starts counting from now, not from an
	// old cursor that could immediately replay a slot.
	reset := item.Cron != oldCron || (!original.Enabled && item.Enabled)
	if reset {
		next.Cursors[id] = s.opts.Now()
	}
	if err := s.saveLocked(next); err != nil {
		return Item{}, err
	}
	if reset || !item.Enabled {
		delete(s.missedUntil, id)
	}
	delete(s.invalid, id)
	if check != nil {
		s.rememberPrecheckForLocked(item, *check)
	}
	return item, nil
}

func (s *Service) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("调度器已关闭")
	}
	next := s.doc.clone()
	idx := -1
	for i := range next.Items {
		if next.Items[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return ErrNotFound
	}
	d := deletedItem{item: next.Items[idx], index: idx, until: s.opts.Now().Add(UndoWindow)}
	d.cursor, d.hasCursor = next.Cursors[id]
	next.Items = slices.Delete(next.Items, idx, idx+1)
	delete(next.Cursors, id)
	// Keep runs, probe ownership and any pending cutoff until purge. Undo
	// restores this cursor, and must neither replay downtime nor run twice.
	if err := s.saveLocked(next); err != nil {
		return err
	}
	s.trash[id] = d
	delete(s.nexts, id)
	delete(s.prechecks, id)
	return nil
}

// Restore undoes a Delete within UndoWindow: the item returns at its old
// position with its ID, enabled state, cursor and run history.
func (s *Service) Restore(id string) (Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Item{}, errors.New("调度器已关闭")
	}
	d, ok := s.trash[id]
	if !ok {
		return Item{}, fmt.Errorf("%w：已超过撤销时间，或已经撤销过", ErrNotFound)
	}
	next := s.doc.clone()
	next.Items = slices.Insert(next.Items, min(d.index, len(next.Items)), d.item)
	if d.hasCursor {
		next.Cursors[id] = d.cursor
	}
	if err := s.saveLocked(next); err != nil {
		return Item{}, err
	}
	delete(s.trash, id)
	return d.item, nil
}

func (s *Service) resolveTarget(item Item) (string, error) {
	if s.opts.Validate == nil {
		return "", fmt.Errorf("%w：目标目录校验未接入", ErrInvalid)
	}
	dir, err := s.opts.Validate.Resolve(item.ProjectID, item.WorkspaceID, item.Dir)
	if err != nil {
		return "", fmt.Errorf("%w：%v", ErrInvalid, err)
	}
	return dir, nil
}

// RunNow dispatches one manual round and returns after the task or terminal
// was started. A disabled item still runs this once; a running round is a
// conflict.
func (s *Service) RunNow(itemID string) (Run, error) {
	item, err := s.Item(itemID)
	if err != nil {
		return Run{}, err
	}
	_, check := s.runPrecheck(context.Background(), item)
	if !check.OK {
		// A failed manual check belongs to the saved definition, so the list can
		// explain it after a reload. No running round is written first.
		s.mu.Lock()
		if current, err := s.itemLocked(itemID); err == nil && current == item {
			s.rememberPrecheckForLocked(item, check)
		}
		s.mu.Unlock()
		return Run{}, &PrecheckError{Operation: "run", Result: check}
	}
	now := s.opts.Now()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return Run{}, errors.New("调度器已关闭")
	}
	current, err := s.itemLocked(itemID)
	if err != nil {
		s.mu.Unlock()
		return Run{}, err
	}
	if current != item {
		s.mu.Unlock()
		return Run{}, ErrChanged
	}
	if s.inflight[itemID] != "" {
		s.mu.Unlock()
		return Run{}, ErrBusy
	}
	run := Run{ID: store.NewID(), ItemID: item.ID, Plan: now, Trigger: TriggerManual, Status: RunRunning, Started: now}
	next := s.doc.clone()
	next.Runs = append(next.Runs, run)
	if err := s.saveLocked(next); err != nil {
		s.mu.Unlock()
		return Run{}, err
	}
	s.seen[planKey(run)] = true
	s.inflight[itemID] = run.ID
	s.rememberPrecheckForLocked(item, check)
	s.wg.Add(1)
	s.mu.Unlock()
	func() {
		defer s.wg.Done()
		s.start(item, run.ID)
	}()
	updated, err := s.Run(run.ID)
	if err != nil {
		return run, nil
	}
	if updated.Status == RunFailed {
		msg := updated.Error
		if msg == "" {
			msg = "本轮运行失败"
		}
		return updated, errors.New(msg)
	}
	return updated, nil
}

// Preview returns the next scheduled minutes after a reference time.
func (s *Service) Preview(expr string, after time.Time) ([]time.Time, error) {
	c, err := ParseCron(expr)
	if err != nil {
		return nil, fmt.Errorf("%w：%v", ErrInvalid, err)
	}
	now := s.opts.Now()
	if after.IsZero() {
		after = now
	}
	out := make([]time.Time, 0, 5)
	cur := after.In(now.Location())
	for len(out) < 5 {
		next, ok := c.Next(cur)
		if !ok {
			break
		}
		out = append(out, next)
		cur = next
	}
	return out, nil
}

// Subscribe returns the notice stream used by the events WebSocket.
func (s *Service) Subscribe(ctx context.Context) (<-chan Notice, func()) {
	ch := make(chan Notice, 64)
	s.mu.Lock()
	s.subs[ch] = struct{}{}
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		delete(s.subs, ch)
		s.mu.Unlock()
	}
}

// Notices is the persisted history replayed on reconnect, followed by the
// in-memory startup notice for invalid items (state files are never rewritten
// just because this daemon found them invalid).
func (s *Service) Notices() []Notice {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := append([]Notice{}, s.doc.Notices...)
	return append(out, s.bootNotices...)
}

// CleanupInvalid is used by the daemon when a stored expression cannot be
// parsed; it keeps the scheduler from silently ignoring a user-visible item.

// Running is how many scheduled rounds are in flight.
func (s *Service) Running() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.inflight)
}
