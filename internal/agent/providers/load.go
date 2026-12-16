package providers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"loom/internal/agent/ledger"
	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/agent/usage"
	"loom/internal/statefile"
)

var ledgerSyncTextEpoch atomic.Uint64

var _ = statefile.OnTextRewritten(func() {
	ledgerSyncTextEpoch.Add(1)
})

// ledgerSyncCache caches a verified ledger file identity and the NativeIDs
// already persisted in it, so steady-state polls skip LOCK_EX flock and JSON
// unmarshal when neither the ledger file nor the lead's user turns changed.
type ledgerSyncCache struct {
	valid  bool
	epoch  uint64
	run    string
	path   string
	exists bool
	stamp  string
	synced map[string]struct{}
}

// exitFlushGrace allows late-flushed transcript lines written right as an
// exited managed CLI terminates to still be captured before native polling
// freezes on the run's exit cutoff.
const exitFlushGrace = 5 * time.Second

type runtimeFileCache struct {
	valid bool
	path  string
	stamp string
	rt    model.Runtime
}

type statuslineFileCache struct {
	valid  bool
	path   string
	stamp  string
	status usage.Status
}

// runState keeps one run's parsed native state between polls, so each poll
// reads only the records appended since the previous one.
type runState struct {
	semOnce sync.Once
	sem     chan struct{}
	codex   *codexCollector
	claude  *claudeSession
	// external tasks the main agents launched, by task id
	launches        []externalLaunch
	external        map[string]*externalTask
	hooks           hookLog
	tasks           taskMembers
	telemetry       telemetryLog
	autoInputs      autoInputCache
	ledger          ledgerSyncCache
	runtimeCache    runtimeFileCache
	statuslineCache statuslineFileCache
	rebound         time.Time // last Codex process re-check for a /new
	// exitCutoff is runtime.Exited + exitFlushGrace for an ended managed run;
	// once past the cutoff (or after hitting a post-cutoff record), nativeFrozen
	// freezes native transcript/subagent/workflow disk reads so a later manual
	// `claude --resume` or `codex resume` cannot mutate the ended run.
	exitCutoff   time.Time
	nativeFrozen bool
	// keep makes a load refuse to discard the parsed transcript: when the file
	// was replaced, truncated or the run rebound to another session, it sets
	// rebuild and returns, leaving the parser as it was (see Loader.Refresh).
	keep, rebuild bool
	// prompts are LoadTurns' boundaries in order; take receives the lead
	// right after the record of prompts[taken] was applied.
	prompts []string
	take    func(i int, lead model.Agent)
	taken   int
	history map[string]*model.Agent
}

func (st *runState) maxNativeTime() time.Time {
	var latest time.Time
	note := func(t time.Time) {
		if t.After(latest) {
			latest = t
		}
	}
	if st.claude != nil {
		if st.claude.main != nil {
			note(st.claude.main.maxTime)
		}
		for _, sub := range st.claude.subs {
			if sub != nil && sub.file != nil {
				note(sub.file.maxTime)
			}
		}
		for _, run := range st.claude.runs {
			if run != nil && !run.postExit {
				note(run.maxTs)
			}
		}
	}
	if st.codex != nil {
		for _, f := range st.codex.files {
			if f != nil {
				note(f.maxTime)
			}
		}
	}
	return latest
}

// boundary hands take the lead once the next boundary's prompt is its
// latest user turn. Prompts are matched by native id, never by time: two
// prompts can share an instant (queued messages flushed together).
func (st *runState) boundary(lead *model.Agent) {
	for n := len(lead.UserTurns); st.taken < len(st.prompts) && n > 0 && lead.UserTurns[n-1].NativeID == st.prompts[st.taken]; st.taken++ {
		st.take(st.taken, lead.Clone())
	}
}

// mark is the main transcript's record hook; nil outside LoadTurns.
func (st *runState) mark(lead func() *model.Agent) func() {
	if st.take == nil {
		return nil
	}
	return func() { st.boundary(lead()) }
}

// revision fingerprints everything a snapshot is derived from: the read
// position of every native transcript and the hook and runtime files.
func (st *runState) revision(m model.Manifest) string {
	var b strings.Builder
	if st.codex != nil {
		ids := make([]string, 0, len(st.codex.files))
		for id := range st.codex.files {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			f := st.codex.files[id]
			fmt.Fprintf(&b, "%s:%d/%d/%d;", id, f.jsonl.offset, f.jsonl.bad, f.jsonl.oversized)
		}
	}
	if st.claude != nil {
		fmt.Fprintf(&b, "%s:%d;", st.claude.path, st.claude.main.jsonl.offset)
		ids := make([]string, 0, len(st.claude.subs))
		for id := range st.claude.subs {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			fmt.Fprintf(&b, "%s:%d;", id, st.claude.subs[id].file.jsonl.offset)
		}
		st.claude.workflowRevision(&b)
	}
	externalRevision(&b, st.external, st.launches)
	taskRevision(&b, st.tasks)
	fmt.Fprintf(&b, "otel:%d/%d/%d;", st.telemetry.file.offset, st.telemetry.file.bad, st.telemetry.file.oversized)
	return b.String()
}

// fileRevision fingerprints the run's own files. It is taken before they are
// read, so a write racing the read changes the next fingerprint and the
// snapshot is published again.
func fileRevision(m model.Manifest) string {
	var b strings.Builder
	if dir, err := store.Dir(m.ID); err == nil {
		for _, name := range []string{"events.jsonl", "runtime.json", "binding.json", "otel.jsonl", usage.StatusFile, store.AutoInputsFile} {
			if info, err := os.Stat(filepath.Join(dir, name)); err == nil {
				fmt.Fprintf(&b, "%s:%d/%d;", name, info.Size(), info.ModTime().UnixNano())
			}
		}
	}
	return b.String()
}

// Loader owns the incremental parser for one run. Its owner must keep it for
// that run's lifetime; dropping the owner releases parsed transcripts and hooks.
// One-shot callers use Load and retain no process-wide cache.
type Loader struct {
	state runState
}

func (st *runState) semaphore() chan struct{} {
	st.semOnce.Do(func() {
		st.sem = make(chan struct{}, 1)
	})
	return st.sem
}

func (st *runState) Lock() {
	st.semaphore() <- struct{}{}
}

func (st *runState) Unlock() {
	select {
	case <-st.semaphore():
	default:
		panic("providers: unlock of unlocked runState")
	}
}

// lock waits in this goroutine. A cancelled private member read must not
// queue behind another scan; background loads retain the blocking path.
func (st *runState) lock(ctx context.Context) bool {
	sem := st.semaphore()
	if ctx == nil {
		sem <- struct{}{}
		return true
	}
	select {
	case <-ctx.Done():
		return false
	default:
	}
	select {
	case sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

// TaskMetadata returns the metadata verified under each task's generation lock
// during this Loader's last load. The caller must pair it with that load's
// snapshot and exclude another load while constructing its view. The map is
// private to the caller; its values are read-only, like the snapshot.
// Failed metadata reads are absent; a paired view must not replace them with
// a later disk read.
func (loader *Loader) TaskMetadata() map[string]TaskMeta {
	state := &loader.state
	state.Lock()
	defer state.Unlock()
	return loader.taskMetadata()
}

// taskMetadata copies the current load's metadata while state is locked.
func (loader *Loader) taskMetadata() map[string]TaskMeta {
	meta := make(map[string]TaskMeta, len(loader.state.tasks.tasks))
	for id, task := range loader.state.tasks.tasks {
		if task.metaRead {
			meta[id] = task.meta
		}
	}
	return meta
}

func Load(m model.Manifest) model.Snapshot {
	var loader Loader
	return loader.Load(m)
}

// LoadTurns reads m's main transcript once, like Load, and hands take the
// lead as the parser held it right after the record of each of prompts (user
// turn native ids, in transcript order) was applied: there the bounded entry
// and step windows end at that prompt (FT93-01 reads earlier turns this way).
// Only transcript records are in it; hooks and telemetry are not applied yet.
func LoadTurns(m model.Manifest, prompts []string, take func(i int, lead model.Agent)) {
	var loader Loader
	loader.state.prompts, loader.state.take = prompts, take
	loader.Load(m)
}

// LoadAnswerTurns groups the lead's records in one pass. A prompt can still
// receive replies after the next input and after leaving the entry window.
func LoadAnswerTurns(m model.Manifest, source string, prompts []model.Entry) map[string]*model.Agent {
	var l Loader
	history := make(map[string]*model.Agent, len(prompts))
	for _, p := range prompts {
		history[p.NativeID] = &model.Agent{}
	}
	l.state.history = history
	s := l.Load(m)
	if len(s.Agents) == 0 || s.Agents[0].Source != source {
		return nil
	}
	// This is a one-shot reader. Publish an unpaired last message just as
	// agentSnapshot does for a live reader at EOF.
	if c := l.state.codex; c != nil && c.files[c.rootID] != nil {
		c.flushAnswer(c.files[c.rootID], c.agents[c.rootID])
	}
	for _, p := range s.Agents[0].UserTurns {
		if a := history[p.NativeID]; a != nil {
			a.UserTurns = []model.Entry{p}
		}
	}
	return history
}

func (loader *Loader) Load(m model.Manifest) model.Snapshot {
	s, _ := loader.load(m, false)
	return s
}

// Refresh reads what was appended since the last load, like Load, but never
// parses a transcript from its first byte again. When the transcript was
// replaced or truncated, or the run is now bound to another session, it returns
// false and keeps its parsed state: the caller reads the whole transcript with a
// new Loader (the same cost as a first load, however large the file is) and
// keeps showing the last snapshot until then. A Loader that has parsed nothing
// yet has nothing to discard and reads normally.
func (loader *Loader) Refresh(m model.Manifest) (model.Snapshot, bool) {
	return loader.load(m, true)
}

// LoadMember reads a task member's complete contents and matching metadata
// under the same Loader lock. It retains the other tasks' metadata for
// membership, parent names and tombstone/card rules.
// This is a member projection only, never a complete team snapshot. A later
// Load/Refresh on this same Loader fills the deferred task contents. Cancellation
// returns no snapshot; completed records remain available to the next read.
func (loader *Loader) LoadMember(ctx context.Context, m model.Manifest, id string) (model.Snapshot, map[string]TaskMeta, error) {
	if err := ctx.Err(); err != nil {
		return model.Snapshot{}, nil, err
	}
	s, metadata, _ := loader.loadFor(ctx, m, false, id)
	if err := ctx.Err(); err != nil {
		return model.Snapshot{}, nil, err
	}
	return s, metadata, nil
}

// ApplyNativeTitle updates a frozen Loader's cached native custom title after
// Argo appends a native title or clear record. Unfrozen loaders pick up the
// record on their next Refresh in transcript order; frozen ended loaders stay
// frozen to external post-exit activity while reflecting Argo's own write.
func (loader *Loader) ApplyNativeTitle(engine, sessionID, title string) {
	state := &loader.state
	state.Lock()
	defer state.Unlock()
	if !state.nativeFrozen {
		return
	}
	clean := model.TitleLine(strings.TrimSpace(title))
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "claude":
		if state.claude != nil && state.claude.main != nil && (sessionID == "" || state.claude.root.ID == "" || state.claude.root.ID == sessionID) {
			state.claude.main.customTitle = clean
		}
	case "codex":
		if state.codex != nil && (sessionID == "" || state.codex.rootID == sessionID) {
			state.codex.title = clean
		}
	}
}

func (loader *Loader) load(m model.Manifest, keep bool) (model.Snapshot, bool) {
	s, _, ok := loader.loadFor(nil, m, keep, "")
	return s, ok
}

func (st *runState) readLaunchRuntimeCached(m model.Manifest) (model.Runtime, error) {
	dir, err := store.Dir(m.ID)
	if err != nil {
		st.runtimeCache = runtimeFileCache{}
		return store.ReadLaunchRuntime(m)
	}
	path := filepath.Join(dir, "runtime.json")
	info, statErr := os.Stat(path)
	if statErr != nil {
		st.runtimeCache = runtimeFileCache{}
		if errors.Is(statErr, os.ErrNotExist) {
			return model.Runtime{}, os.ErrNotExist
		}
		return store.ReadLaunchRuntime(m)
	}
	stamp := taskFileStamp(info)
	if st.runtimeCache.valid && st.runtimeCache.path == path && st.runtimeCache.stamp == stamp {
		if st.runtimeCache.rt.LaunchID != m.LaunchID {
			return model.Runtime{}, os.ErrNotExist
		}
		return st.runtimeCache.rt, nil
	}
	st.runtimeCache = runtimeFileCache{}
	rt, err := store.ReadWrapperProcess(m.ID)
	if err != nil {
		return model.Runtime{}, err
	}
	if after, err := os.Stat(path); err == nil && taskFileStamp(after) == stamp {
		st.runtimeCache = runtimeFileCache{valid: true, path: path, stamp: stamp, rt: rt}
	}
	if rt.LaunchID != m.LaunchID {
		return model.Runtime{}, os.ErrNotExist
	}
	return rt, nil
}

func (st *runState) applyStatuslineCached(m model.Manifest, u *model.Usage, now time.Time) {
	dir, err := store.Dir(m.ID)
	if err != nil {
		st.statuslineCache = statuslineFileCache{}
		return
	}
	path := filepath.Join(dir, usage.StatusFile)
	info, statErr := os.Stat(path)
	if statErr != nil {
		st.statuslineCache = statuslineFileCache{}
		return
	}
	stamp := taskFileStamp(info)
	if st.statuslineCache.valid && st.statuslineCache.path == path && st.statuslineCache.stamp == stamp {
		usage.ApplyStatus(st.statuslineCache.status, u, now)
		return
	}
	st.statuslineCache = statuslineFileCache{}
	var status usage.Status
	if store.Read(m.ID, usage.StatusFile, &status) != nil {
		return
	}
	if after, err := os.Stat(path); err == nil && taskFileStamp(after) == stamp {
		st.statuslineCache = statuslineFileCache{valid: true, path: path, stamp: stamp, status: status}
	}
	usage.ApplyStatus(status, u, now)
}

func (loader *Loader) loadFor(ctx context.Context, m model.Manifest, keep bool, member string) (model.Snapshot, map[string]TaskMeta, bool) {
	if m.Demo {
		return Demo(m), nil, true
	}
	state := &loader.state
	if !state.lock(ctx) {
		return model.Snapshot{}, nil, false
	}
	defer state.Unlock()
	if ctx != nil && ctx.Err() != nil {
		return model.Snapshot{}, nil, false
	}
	state.tasks.detail, state.tasks.ctx = member, ctx
	defer func() { state.tasks.detail, state.tasks.ctx = "", nil }()
	state.keep, state.rebuild = keep, false
	state.hooks.compactOnly = true
	for _, task := range state.tasks.tasks {
		task.metaRead = false
	}
	if state.external == nil {
		state.external = map[string]*externalTask{}
	}
	s := model.Snapshot{Updated: time.Now(), Agents: []model.Agent{{ID: m.RootSessionID, Name: "Lead", Kind: m.Profile.Engine, Status: model.Unknown}}}
	if !m.Resume {
		// A resumed run's manifest created time is the resume time, not the
		// native session's creation; only the records may date it.
		s.Created = m.Created
	}
	if s.Agents[0].ID == "" {
		s.Agents[0].ID = "main"
	}
	files := fileRevision(m)
	runtime, runtimeErr := state.readLaunchRuntimeCached(m)
	var exitCutoff time.Time
	if runtimeErr == nil && runtime.Exited != nil && !runtime.Exited.IsZero() {
		exitCutoff = runtime.Exited.Add(exitFlushGrace)
	}
	reopened := !state.exitCutoff.IsZero() && exitCutoff.IsZero()
	cutoffChanged := !exitCutoff.IsZero() && !state.exitCutoff.IsZero() && !exitCutoff.Equal(state.exitCutoff)
	lateCutoff := state.exitCutoff.IsZero() && !exitCutoff.IsZero() && state.maxNativeTime().After(exitCutoff)
	if reopened || cutoffChanged || lateCutoff {
		if state.keep && (state.claude != nil || state.codex != nil) {
			state.rebuild = true
			return model.Snapshot{}, nil, false
		}
		state.claude = nil
		state.codex = nil
		state.nativeFrozen = false
	}
	if exitCutoff.IsZero() {
		state.nativeFrozen = false
	}
	state.exitCutoff = exitCutoff
	switch m.Profile.Engine {
	case "claude":
		loadClaude(m, &s, state, ctx)
	case "codex":
		loadCodex(m, &s, state, ctx)
	}
	if ctx != nil && ctx.Err() != nil {
		return model.Snapshot{}, nil, false
	}
	if m.Profile.Engine == "claude" {
		state.applyStatuslineCached(m, &s.Agents[0].Usage, time.Now())
	}
	markQuota(&s.Agents[0], m.Profile.Engine)
	if state.rebuild {
		return model.Snapshot{}, nil, false
	}
	if !exitCutoff.IsZero() && !state.nativeFrozen {
		if time.Now().After(exitCutoff) ||
			(state.claude != nil && state.claude.main != nil && state.claude.main.pastCutoff) ||
			(state.codex != nil && state.codex.rootPastCutoff()) {
			state.nativeFrozen = true
		}
	}
	if runtimeErr == nil {
		settleBeforeLaunch(&s, runtime.Started)
	}
	if !state.loadTelemetry(m, &s) {
		return model.Snapshot{}, nil, false
	}
	marked := state.markAutoInputs(m, &s)
	// A team run records every real user turn as it is parsed, so the ledger
	// is durable even when no team card is open. NativeID dedup makes this
	// cheap on every poll and stable across context compactions. A 「继续」
	// Argo typed is not a requirement; while the record that says which ones
	// are Argo's cannot be read, nothing is added (the turns are still there
	// when it can).
	if m.Leader && len(s.Agents) > 0 {
		if !marked {
			state.ledger = ledgerSyncCache{}
			s.Warnings = append(s.Warnings, "需求台账暂停同步：分不清哪些「继续」是 Argo 自动发的")
		} else if err := state.syncLedger(m.ID, s.Agents[0].UserTurns); err != nil {
			s.Warnings = append(s.Warnings, "需求台账同步失败："+model.OneLine(err.Error()))
		}
	}
	// Codex can update session_index.jsonl while its transcript stays quiet.
	// Title and its native provenance are inputs to the cached team view too.
	s.Revision = state.revision(m) + files + fmt.Sprintf("title:%q/%t;", s.Title, s.TitleManual)
	if runtimeErr == nil {
		s.EndReason, s.EndMemory = runtime.EndReason, runtime.EndMemory
		s.Launched, s.Ended = runtime.Started, runtime.EndTime()
		if runtime.Exited != nil {
			s.ProcessExited = true
			s.ExitCode = runtime.ExitCode
			for i := range s.Agents {
				s.Agents[i].Background = nil
			}
			cleanEnd := runtime.EndReason == "" || runtime.EndReason == model.EndExit || runtime.EndReason == model.EndUserClose
			prevStatus := s.Agents[0].Status
			switch {
			case runtime.ExitCode != nil && *runtime.ExitCode != 0:
				s.Agents[0].Status = model.Failed
				if !runtime.Exited.IsZero() && runtime.Exited.After(s.Agents[0].StatusAt) {
					s.Agents[0].StatusAt = *runtime.Exited
				}
			case cleanEnd && !s.Agents[0].PTYInterrupted && (prevStatus == model.Done || prevStatus == model.Complete):
				s.Agents[0].Status = model.Complete
			default:
				s.Agents[0].Status = model.Stopped
				if !runtime.Exited.IsZero() && runtime.Exited.After(s.Agents[0].StatusAt) && (!cleanEnd || prevStatus != model.Unknown || s.Agents[0].PTYInterrupted) {
					s.Agents[0].StatusAt = *runtime.Exited
				}
			}
			// A Workflow run without a summary died with the CLI (FT99-01).
			for i := range s.Workflows {
				if s.Workflows[i].Status == model.WorkflowRunning {
					s.Workflows[i].Status = model.WorkflowStopped
				}
			}
			// The lead's process tree took its native members with it; an
			// external task runs on in its own runner and keeps its state.
			for i := 1; i < len(s.Agents); i++ {
				if a := &s.Agents[i]; !a.Status.Ended() && !a.OwnsRunner() {
					endAt := *runtime.Exited
					if a.Started.After(endAt) {
						endAt = a.Started
					}
					a.Status, a.StatusAt = model.Stopped, endAt
				}
			}
			for i := range s.Tasks {
				if t := &s.Tasks[i]; !t.Status.Ended() {
					endAt := *runtime.Exited
					if t.StatusAt.After(endAt) {
						endAt = t.StatusAt
					}
					t.Status, t.StatusAt = model.Stopped, endAt
				}
			}
		}
		if runtime.Error != "" {
			s.Warnings = append(s.Warnings, runtime.Error)
		}
	}
	// A question ends with the agent that asked it; nobody can answer an
	// agent that completed, failed or stopped.
	for i := range s.Agents {
		if s.Agents[i].Status.Ended() {
			s.Agents[i].Ask = nil
			s.Agents[i].Compacting = false
			s.Agents[i].CompactingAt = time.Time{}
		}
	}
	metadata := loader.taskMetadata()
	pruneTombstones(&s, metadata, member)
	return s, metadata, true
}

// settleBeforeLaunch drops what the native records of an earlier process left
// open. A resumed or restored session replays its whole transcript, and one
// that ended mid-turn (a crash, a reboot) ends with a working agent and maybe a
// question nobody asked this process; the new CLI sits at its prompt. Evidence
// of the current launch is not before it began, so it is kept.
func settleBeforeLaunch(s *model.Snapshot, launched time.Time) {
	if launched.IsZero() {
		return
	}
	for i := range s.Agents {
		a := &s.Agents[i]
		// A background task's runner is not a child of the CLI that was
		// relaunched: it kept running, and its own record says so.
		if a.OwnsRunner() {
			continue
		}
		for id, task := range a.Background {
			if task.Started.Before(launched) {
				delete(a.Background, id)
			}
		}
		if a.Status == model.Active && a.StatusAt.Before(launched) {
			a.Status, a.StatusAt, a.Interrupted = model.Stopped, launched, true
			a.Open, a.Compacting, a.CompactingAt = nil, false, time.Time{}
		}
		if a.Compacting && (a.CompactingAt.IsZero() || a.CompactingAt.Before(launched)) {
			a.Compacting, a.CompactingAt = false, time.Time{}
		}
		if a.Ask != nil && a.Ask.At.Before(launched) {
			a.Ask = nil
		}
	}
	var settledWF map[string]bool
	for i := range s.Workflows {
		w := &s.Workflows[i]
		if w.Status != model.WorkflowRunning {
			continue
		}
		last := w.Updated
		if w.Started.After(last) {
			last = w.Started
		}
		if !last.IsZero() && last.Before(launched) {
			w.Status = model.WorkflowStopped
			if settledWF == nil {
				settledWF = map[string]bool{}
			}
			settledWF[w.ID] = true
		}
	}
	if len(settledWF) > 0 {
		for i := range s.Agents {
			a := &s.Agents[i]
			if settledWF[a.Workflow] && !a.Status.Ended() {
				a.Status, a.StatusAt = model.Stopped, launched
				a.Open, a.Compacting, a.CompactingAt, a.Ask = nil, false, time.Time{}, nil
			}
		}
	}
}

func Demo(m model.Manifest) model.Snapshot {
	now := time.Now()
	ago := func(minutes int) time.Time { return now.Add(-time.Duration(minutes) * time.Minute) }
	if m.ForkRunID != "" {
		return model.Snapshot{Observed: true, Source: "演示数据 · 不调用模型", Updated: time.Now(), Agents: []model.Agent{
			{ID: "branch-lead", Name: "新任务主会话", Kind: "codex", Status: model.Active, Started: ago(13), StatusAt: ago(1), Task: "沿用原有背景检查异常处理", Entries: []model.Entry{{Role: "新任务", Text: "沿用原有背景，检查异常处理与错误提示。"}}},
			{ID: "error_handling", ParentID: "branch-lead", Name: "异常处理", Kind: "explorer", Status: model.Complete, Started: ago(12), StatusAt: ago(4), Task: "检查连接失败与错误提示的处理逻辑", Entries: []model.Entry{{Role: "任务分派", Text: "只读检查连接失败、权限错误与重试行为，列出具体问题。"}, {Role: "结果", Text: "已整理错误处理需要覆盖的场景。"}}},
			{ID: "branch_tests", ParentID: "branch-lead", Name: "用例设计", Kind: "worker", Status: model.Active, Started: ago(6), StatusAt: ago(1), Task: "为新的异常处理任务设计测试用例", Entries: []model.Entry{{Role: "任务分派", Text: "根据异常处理结论设计测试用例，保持与原主会话的任务分开。"}}},
		}, Tasks: []model.Task{
			{ID: "branch-1", DisplayID: "D1", Title: "检查异常处理", Owner: "error_handling", Status: model.Complete, Description: "只读检查连接失败、权限错误与重试行为，列出具体问题。"},
			{ID: "branch-2", DisplayID: "D2", Title: "设计错误场景用例", Owner: "branch_tests", Status: model.Active, Description: "根据异常处理结论设计测试用例，保持与原主会话的任务分开。"},
		}}
	}
	return model.Snapshot{Observed: true, Source: "演示数据 · 不调用模型", Updated: time.Now(), Agents: []model.Agent{
		{ID: "lead", Name: "原始主会话", Kind: "codex", Status: model.Active, Started: ago(26), StatusAt: ago(1), Seen: ago(0), Task: "构建终端多 Agent 工作台", Activity: "$ go test ./internal/tui/...", ActivityAt: ago(0), Usage: model.Usage{Context: 152_000, Window: 258_400, Compactions: 1, At: ago(0)}, Entries: []model.Entry{{Role: "任务", Text: "构建一个能看见每个子 Agent、分派任务与进度的终端工作台。"}, {Role: "主 Agent", Text: "布局与原生接口检查已分别分派，我负责汇总结果。"}}},
		{ID: "design", ParentID: "lead", Name: "终端布局", Kind: "worker", Status: model.Active, Started: ago(18), StatusAt: ago(2), Seen: ago(0), Task: "设计侧栏与多聊天分屏，明确显示任务归属", Activity: "改 dashboard.go", ActivityAt: ago(0), Usage: model.Usage{Context: 96_000, Window: 258_400}, Changes: []model.Change{{Path: "internal/tui/dashboard.go", Kind: "update", Added: 120, Removed: 41, Edits: 3, At: ago(1)}, {Path: "internal/tui/style.go", Kind: "update", Added: 12, Removed: 2, Edits: 1, At: ago(6)}}, Entries: []model.Entry{{Role: "任务分派", Text: "设计紧凑的团队侧栏与多聊天分屏，明确显示子 Agent、任务概要及归属。"}, {Role: "进展", Text: "正在调整窄屏布局与任务概要显示。"}}},
		{ID: "adapters", ParentID: "lead", Name: "原生接口", Kind: "explorer", Status: model.Complete, Started: ago(25), StatusAt: ago(14), Seen: ago(14), Task: "核对 Codex 与 Claude 的原生事件格式", Usage: model.Usage{Context: 61_000, Window: 258_400}, Changes: []model.Change{{Path: "internal/providers/codex.go", Kind: "update", Added: 48, Removed: 9, Edits: 2, At: ago(15)}, {Path: "internal/tui/dashboard.go", Kind: "update", Added: 6, Removed: 2, Edits: 1, At: ago(16)}}, Entries: []model.Entry{{Role: "任务分派", Text: "核对 Codex 与 Claude 的原生事件格式，确认父子关系和真实任务状态。"}, {Role: "结果", Text: "已确认各会话通过自身的原生记录绑定，保留原有模型与线路。"}}},
		{ID: "verification", ParentID: "lead", Name: "界面验证", Kind: "worker", Status: model.Active, Started: ago(9), StatusAt: ago(5), Seen: ago(3), Task: "等布局完成后验证缩放、重连与任务切换", Activity: "向你提问", ActivityAt: ago(3), Ask: &model.Ask{Kind: "question", Text: "布局已经可以验证了吗？验证会在 120 列和 200 列下各缩放一次并重连。", Options: []string{"开始验证", "再等等"}, At: ago(3)}, Usage: model.Usage{Context: 38_000, Window: 258_400}, Entries: []model.Entry{{Role: "任务分派", Text: "等布局完成后验证缩放、重连与任务切换，检查主会话之间的任务隔离。"}, {Role: "状态", Text: "正在等待布局完成，任务尚未完成。"}}},
	}, Tasks: []model.Task{
		{ID: "1", Title: "核对原生事件", Owner: "adapters", Status: model.Complete, Description: "核对 Codex 与 Claude 的原生事件格式，确认父子关系和真实任务状态。"},
		{ID: "2", Title: "设计侧栏与分屏", Owner: "design", Status: model.Active, Description: "设计紧凑的团队侧栏与多聊天分屏，明确显示子 Agent、任务概要及归属。"},
		{ID: "3", Title: "验证界面切换", Owner: "verification", Status: model.Pending, BlockedBy: []string{"2"}, Description: "等布局完成后验证缩放、重连与任务切换，检查主会话之间的任务隔离。"},
	}}
}

// markAutoInputs reads the prompts Argo typed into the run (FT50-01) and marks
// the lead's matching user turns; false when the record cannot be read. The
// turns then stay unmarked rather than guessed. The record is parsed again
// only when the file changes: it keeps the run's whole history.
func (st *runState) markAutoInputs(m model.Manifest, s *model.Snapshot) bool {
	inputs, err := st.autoInputs.read(m.ID)
	if err != nil {
		s.Warnings = append(s.Warnings, "Argo 自动续跑记录读取失败："+model.OneLine(err.Error()))
		return false
	}
	s.AutoInputs = inputs
	if len(s.Agents) > 0 {
		lead := &s.Agents[0]
		lead.UserTurns = model.MarkAutoTurns(lead.UserTurns, inputs)
		if c := st.claude; c != nil && len(c.main.resumePrompts) > 0 {
			for _, turn := range lead.UserTurns {
				if turn.Auto == nil && c.main.resumePrompts[turn.NativeID] {
					// Commit the release to the incremental parser as well.
					lead.AutoContinueHeld, c.root.AutoContinueHeld = false, false
					break
				}
			}
			clear(c.main.resumePrompts)
		}
	}
	return true
}

// userOwnTurns drops the turns Argo typed itself.
func userOwnTurns(turns []model.Entry) []model.Entry {
	var out []model.Entry
	for i := range turns {
		if turns[i].Auto != nil {
			continue
		}
		if out == nil {
			out = make([]model.Entry, 0, len(turns)-i)
		}
		out = append(out, turns[i])
	}
	return out
}

type ledgerFileState struct {
	exists    bool
	cacheable bool
	stamp     string
}

func statLedgerFile(path string, now time.Time) ledgerFileState {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return ledgerFileState{exists: false, cacheable: true}
	}
	if err != nil || !info.Mode().IsRegular() {
		return ledgerFileState{}
	}
	if now.Sub(info.ModTime()) < taskLimitsStatStableAge || now.Sub(taskMetaCtime(info)) < taskLimitsStatStableAge {
		return ledgerFileState{exists: true, cacheable: false, stamp: taskFileStamp(info)}
	}
	return ledgerFileState{exists: true, cacheable: true, stamp: taskFileStamp(info)}
}

func hasUnsyncedUserTurn(turns []model.Entry, synced map[string]struct{}) bool {
	for i := range turns {
		t := &turns[i]
		if t.Auto != nil || t.NativeID == "" || strings.TrimSpace(t.Text) == "" {
			continue
		}
		if _, ok := synced[t.NativeID]; !ok {
			return true
		}
	}
	return false
}

func (st *runState) syncLedger(run string, turns []model.Entry) error {
	path, err := ledger.Path(run)
	if err != nil {
		st.ledger = ledgerSyncCache{}
		_, err = ledger.Sync(run, userOwnTurns(turns))
		return err
	}
	epoch := ledgerSyncTextEpoch.Load()
	before := statLedgerFile(path, time.Now())
	if st.ledger.valid &&
		before.cacheable &&
		st.ledger.epoch == epoch &&
		st.ledger.run == run &&
		st.ledger.path == path &&
		st.ledger.exists == before.exists &&
		st.ledger.stamp == before.stamp &&
		!hasUnsyncedUserTurn(turns, st.ledger.synced) {
		return nil
	}
	st.ledger = ledgerSyncCache{}
	l, err := ledger.Sync(run, userOwnTurns(turns))
	if err != nil {
		return err
	}
	after := statLedgerFile(path, time.Now())
	afterEpoch := ledgerSyncTextEpoch.Load()
	if !before.cacheable || !after.cacheable ||
		afterEpoch != epoch ||
		before.exists != after.exists ||
		before.stamp != after.stamp ||
		(!after.exists && len(l.Items) > 0) {
		return nil
	}
	var synced map[string]struct{}
	if len(l.Items) > 0 {
		synced = make(map[string]struct{}, len(l.Items))
		for i := range l.Items {
			if id := l.Items[i].NativeID; id != "" {
				synced[id] = struct{}{}
			}
		}
	}
	st.ledger = ledgerSyncCache{
		valid:  true,
		epoch:  afterEpoch,
		run:    run,
		path:   path,
		exists: after.exists,
		stamp:  after.stamp,
		synced: synced,
	}
	return nil
}

// autoInputCache is the last parsed auto_inputs.jsonl, keyed by its size and
// modification time.
type autoInputCache struct {
	size int64
	mod  time.Time
	list []model.AutoInput
}

func (c *autoInputCache) read(run string) ([]model.AutoInput, error) {
	dir, err := store.Dir(run)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(filepath.Join(dir, store.AutoInputsFile))
	if errors.Is(err, os.ErrNotExist) {
		*c = autoInputCache{}
		return nil, nil
	}
	if err == nil && c.list != nil && info.Size() == c.size && info.ModTime().Equal(c.mod) {
		return c.list, nil
	}
	list, err := store.ReadAutoInputs(run)
	if err != nil {
		*c = autoInputCache{}
		return nil, err
	}
	*c = autoInputCache{list: list}
	if info != nil {
		c.size, c.mod = info.Size(), info.ModTime()
	}
	return list, nil
}
