package providers

// Native state of a hand-started CLI (cli_more 缺口 3). Once DetectManualSession
// has proven the transcript a CLI writes, that transcript — along with its
// native subagents and Claude workflows — is read with the same incremental
// parsers as a managed run's (claudeSession, codexCollector), so the terminal
// shows the CLI's own turn state, members, workflows, and questions instead of
// guessing from output and bells.

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/perfmode"
)

// ManualTails keeps one incremental parser per bound transcript. The zero
// value is ready; loomd keeps one for the process.
type ManualTails struct {
	mu      sync.Mutex
	tails   map[string]*manualTail
	ctx     context.Context
	cancel  context.CancelFunc
	closed  bool
	workers sync.WaitGroup
	// A per-owner record source lets private tests hold actual parser reads.
	reader func(context.Context, *os.File) io.Reader
}

type manualTail struct {
	engine, id            string
	claude                *claudeSession
	claudeSnap            model.Snapshot
	subDirMod             time.Time
	subFiles              []string
	codex                 *codexCollector
	lastSnap              model.Snapshot // immutable deep clone of last committed raw snapshot, guarded by ManualTails.mu
	ready, loading, dirty bool
	unobserved            bool // the first snapshot is ready and has yet to reach a caller
	used                  time.Time
	cancel                context.CancelFunc
}

const (
	maxManualTails    = 256
	ecoMaxManualTails = 32
	manualTailIdle    = 24 * time.Hour
	ecoManualTailIdle = 10 * time.Minute
)

func effectiveMaxManualTails() int {
	return perfmode.Pick(maxManualTails, ecoMaxManualTails)
}

func effectiveManualTailIdle() time.Duration {
	return perfmode.Pick(manualTailIdle, ecoManualTailIdle)
}

// Close stops admission before cancelling and joining every admitted read.
// The zero value is usable, but its owner must Close it. Concurrent Close is safe.
func (t *ManualTails) Close() {
	t.mu.Lock()
	t.closed = true
	if t.cancel != nil {
		t.cancel()
	}
	t.mu.Unlock()
	t.workers.Wait()
}

// Snapshot uses the owner's lifetime. Callers with a shorter observation
// lifetime use SnapshotContext so cancellation also interrupts their parser.
func (t *ManualTails) Snapshot(s ManualSession) (model.Snapshot, bool) {
	return t.SnapshotContext(context.Background(), s)
}

// SnapshotContext starts only cold reads in the background. Incremental reads
// remain synchronous. A loading entry pins its path until its parser exits.
func (t *ManualTails) SnapshotContext(ctx context.Context, s ManualSession) (model.Snapshot, bool) {
	if s.Transcript == "" || s.ID == "" || (s.Engine != "claude" && s.Engine != "codex") {
		return model.Snapshot{}, false
	}
	now, key := time.Now(), s.Engine+"\x00"+s.Transcript
	t.mu.Lock()
	if t.closed || ctx.Err() != nil {
		t.mu.Unlock()
		return model.Snapshot{}, false
	}
	if t.ctx == nil {
		t.ctx, t.cancel = context.WithCancel(context.Background())
		t.tails = map[string]*manualTail{}
	}
	tail := t.tails[key]
	if tail != nil && tail.loading {
		if tail.id != s.ID {
			tail.cancel()
			t.mu.Unlock()
			return model.Snapshot{}, false
		}
		if tail.ready && len(tail.lastSnap.Agents) > 0 {
			cached := tail.lastSnap
			tail.used = now
			tail.unobserved = false
			t.mu.Unlock()
			return settleManualSnapshot(cached, s.Started, s.Engine), true
		}
		t.mu.Unlock()
		return model.Snapshot{}, false
	}
	replace := tail == nil || tail.id != s.ID
	eco := perfmode.IsEco()
	coldReads := 0
	if eco && (replace || !tail.ready) && len(t.tails) >= ecoMaxManualTails {
		// The extra resident slot must not start an extra background parser.
		for _, old := range t.tails {
			if old.loading && !old.ready {
				coldReads++
			}
		}
		if coldReads >= ecoMaxManualTails {
			t.mu.Unlock()
			return model.Snapshot{}, false
		}
	}
	if replace {
		delete(t.tails, key)
		tailIdle := effectiveManualTailIdle()
		tailCap := effectiveMaxManualTails()
		if eco {
			// Leave one slot for a warmup beyond the cold-read limit. An
			// at-capacity refresh can then pick up that result on its next pass.
			tailCap++
		}
		for k, old := range t.tails {
			if !old.loading && now.Sub(old.used) >= tailIdle {
				delete(t.tails, k)
			}
		}
		if len(t.tails) >= tailCap {
			var victim *manualTail
			var victimKey string
			for k, old := range t.tails {
				if !old.loading && (victim == nil || old.evictBefore(victim, eco)) {
					victim, victimKey = old, k
				}
			}
			// If every remaining result is still awaiting its first caller,
			// let the current warmup finish before displacing another one.
			// Once idle, even a full set of abandoned paths can turn over.
			if victim == nil || eco && victim.unobserved && coldReads > 0 {
				t.mu.Unlock()
				return model.Snapshot{}, false
			}
			delete(t.tails, victimKey)
		}
		tail = &manualTail{engine: s.Engine, id: s.ID}
		t.tails[key] = tail
	}
	tail.used, tail.loading = now, true
	cold := !tail.ready
	prevSnap := tail.lastSnap
	forceSnap := cold || tail.dirty || len(prevSnap.Agents) == 0
	reader := t.reader
	var readCtx context.Context
	var cancel context.CancelFunc
	var stop func() bool
	if cold {
		// Detached background warmup: derive from t.ctx only so a returning
		// caller's transient HTTP/RPC context cannot abort warmup, while Close()
		// and identity replacement (tail.cancel()) still cancel it immediately.
		readCtx, cancel = context.WithCancel(t.ctx)
	} else {
		readCtx, cancel = context.WithCancel(ctx)
		stop = context.AfterFunc(t.ctx, cancel)
	}
	tail.cancel = cancel
	t.workers.Add(1) // Admission and Close's closed flag share this mutex.
	t.mu.Unlock()
	read := func() (model.Snapshot, bool) {
		defer t.workers.Done()
		defer func() {
			if stop != nil {
				stop()
			}
			cancel()
		}()
		committed := false
		// Keep the entry pinned even if the parser panics; never swallow a panic.
		defer func() {
			if !committed {
				t.mu.Lock()
				if tail.ready {
					tail.dirty = true
				}
				tail.claudeSnap = model.Snapshot{}
				tail.loading = false
				tail.cancel = nil
				t.mu.Unlock()
			}
		}()
		changed, reset, err := tail.read(readCtx, s.Transcript, reader, forceSnap, len(prevSnap.Tasks))
		canceled := readCtx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
		var raw model.Snapshot
		if !canceled {
			if forceSnap || changed {
				raw = tail.snapshot()
			} else {
				raw = prevSnap
			}
		}
		t.mu.Lock()
		if canceled || readCtx.Err() != nil {
			if cold || reset || t.closed || t.ctx.Err() != nil || ctx.Err() == nil {
				tail.ready = false
				tail.dirty = false
				tail.unobserved = false
				tail.lastSnap = model.Snapshot{}
				tail.claude = nil
				tail.claudeSnap = model.Snapshot{}
				tail.subDirMod = time.Time{}
				tail.subFiles = nil
				tail.codex = nil
			} else {
				tail.dirty = true
				tail.claudeSnap = model.Snapshot{}
			}
			tail.loading = false
			tail.cancel = nil
			committed = true
			t.mu.Unlock()
			return model.Snapshot{}, false
		}
		tail.ready = true
		tail.dirty = false
		tail.unobserved = cold && len(raw.Agents) > 0
		if forceSnap || changed {
			tail.lastSnap = raw
		}
		tail.loading = false
		tail.cancel = nil
		committed = true
		t.mu.Unlock()
		if cold || len(raw.Agents) == 0 {
			return model.Snapshot{}, false
		}
		snap := settleManualSnapshot(raw, s.Started, s.Engine)
		return snap, len(snap.Agents) > 0
	}
	if cold {
		go func() { read() }()
		return model.Snapshot{}, false
	}
	return read()
}

func (t *manualTail) evictBefore(other *manualTail, eco bool) bool {
	if !eco {
		return t.used.Before(other.used)
	}
	// Give a completed background read a chance to reach its caller. Among
	// equally eligible tails, evict the most recently used: an ordered poll
	// has passed that path, while the least recently used one is likely next.
	if t.unobserved != other.unobserved {
		return !t.unobserved
	}
	return t.used.After(other.used)
}

// read keeps the managed parser's incremental offsets and truncated-file
// retry. Context checks are cooperative; an OS read itself is not interrupted.
func (t *manualTail) read(ctx context.Context, path string, reader func(context.Context, *os.File) io.Reader, forceSnap bool, prevTasks int) (changed, reset bool, err error) {
	root := model.Agent{ID: t.id, Name: "Lead", Kind: t.engine, Status: model.Unknown, Source: path}
	switch t.engine {
	case "claude":
		changed = forceSnap
		if t.claude == nil {
			t.claude = newClaudeSession(path, root, time.Time{})
			t.subDirMod, t.subFiles = time.Time{}, nil
			changed = true
			reset = true
		}
		t.claude.readContext, t.claude.readSource = ctx, reader
		defer func() {
			if t.claude != nil {
				t.claude.readContext, t.claude.readSource = nil, nil
			}
		}()
		beforeOffset := t.claude.main.jsonl.offset
		t.claude.main.jsonl.ctx, t.claude.main.jsonl.reader = ctx, reader
		err = t.claude.main.parse(&t.claude.root, &t.claude.base, t.claude.links, time.Time{})
		if errors.Is(err, errTruncated) {
			t.claude = newClaudeSession(path, root, time.Time{})
			t.subDirMod, t.subFiles = time.Time{}, nil
			t.claude.readContext, t.claude.readSource = ctx, reader
			t.claude.main.jsonl.ctx, t.claude.main.jsonl.reader = ctx, reader
			reset = true
			err = t.claude.main.parse(&t.claude.root, &t.claude.base, t.claude.links, time.Time{})
			changed = true
		} else if t.claude.main.jsonl.offset != beforeOffset {
			changed = true
		}
		if ctx != nil && ctx.Err() != nil {
			return false, reset, ctx.Err()
		}
		if len(t.claude.base.Tasks) != prevTasks || len(t.claude.runs) > 0 || len(t.claude.main.workflowRuns) > 0 || len(t.subFiles) > 0 {
			changed = true
		}
		if !changed {
			sessionDir := filepath.Join(filepath.Dir(path), strings.TrimSuffix(filepath.Base(path), ".jsonl"))
			subDir := filepath.Join(sessionDir, "subagents")
			if info, statErr := os.Stat(subDir); statErr == nil && info.IsDir() {
				changed = true
			}
		}
		if changed {
			t.claudeSnap = t.buildClaudeSnapshot(path)
		}
		if ctx != nil && ctx.Err() != nil {
			return false, reset, ctx.Err()
		}
		return changed, reset, err
	case "codex":
		return t.readCodex(ctx, path, reader, root, forceSnap)
	}
	return false, false, nil
}

func (t *manualTail) buildClaudeSnapshot(path string) model.Snapshot {
	c := t.claude
	if c == nil || c.root.ID == "" {
		return model.Snapshot{}
	}
	snap := model.Snapshot{
		Observed:    true,
		Title:       c.main.claudeTitles.title(),
		TitleManual: c.main.customTitle != "",
		Tasks:       slices.Clone(c.base.Tasks),
	}
	snap.Agents = cloneAgents(c.base.Agents)
	if len(snap.Agents) == 0 {
		snap.Agents = []model.Agent{c.root.Clone()}
	} else {
		snap.Agents[0] = c.root.Clone()
	}
	sessionDir := filepath.Join(filepath.Dir(path), strings.TrimSuffix(filepath.Base(path), ".jsonl"))
	subDir := filepath.Join(sessionDir, "subagents")
	var agentIdx map[string]int
	hasSubDir := false
	if info, err := os.Stat(subDir); err == nil && info.IsDir() {
		hasSubDir = true
		if !info.ModTime().Equal(t.subDirMod) || t.subFiles == nil {
			entries, _ := os.ReadDir(subDir)
			files := make([]string, 0, len(entries))
			for _, e := range entries {
				if !e.IsDir() && strings.HasPrefix(e.Name(), "agent-") && strings.HasSuffix(e.Name(), ".jsonl") {
					files = append(files, e.Name())
				}
			}
			t.subFiles = files
			t.subDirMod = info.ModTime()
		}
		if len(t.subFiles) > 0 {
			agentIdx = claudeBuildAgentIndex(snap.Agents)
			for _, name := range t.subFiles {
				if c.readContext != nil && c.readContext.Err() != nil {
					return model.Snapshot{}
				}
				id := strings.TrimSuffix(strings.TrimPrefix(name, "agent-"), ".jsonl")
				c.readSubIndexed(&snap, agentIdx, id, filepath.Join(subDir, name), t.subDirMod)
			}
			if c.readContext != nil && c.readContext.Err() != nil {
				return model.Snapshot{}
			}
		}
	} else {
		t.subDirMod, t.subFiles = time.Time{}, nil
		c.wfRootMod, c.wfRunIDs = time.Time{}, nil
	}
	if hasSubDir || len(c.main.workflowRuns) > 0 || len(c.runs) > 0 {
		c.readWorkflowsIndexed(&snap, agentIdx, sessionDir)
	}
	if c.readContext != nil && c.readContext.Err() != nil {
		return model.Snapshot{}
	}
	if len(c.runs) > 0 || len(c.main.workflowRuns) > 0 {
		c.settleWorkflows(&snap, nil)
	}
	return snap
}

func (t *manualTail) readCodex(ctx context.Context, path string, reader func(context.Context, *os.File) io.Reader, root model.Agent, forceSnap bool) (changed, reset bool, err error) {
	changed = forceSnap
	rootDir := filepath.Dir(path)
	home := manualCodexHome(path)
	for attempt := 0; attempt < 2; attempt++ {
		if t.codex == nil {
			t.codex = newCodexCollector(root)
			changed = true
			reset = true
		}
		c := t.codex
		c.readContext, c.readSource = ctx, reader
		var rootDirFiles []string
		rootDirChecked := false
		var fallbackPaths []string
		fallbackListed := false
		fallbackMisses := 0
		now := time.Now()
		prevOrder := len(c.order)
		var firstErr error
		truncated := false
		for i := 0; i < len(c.order); i++ {
			if ctx != nil && ctx.Err() != nil {
				c.readContext, c.readSource = nil, nil
				return false, reset, ctx.Err()
			}
			id := c.order[i]
			a := c.agents[id]
			if a.Source == "" {
				if id == "" || strings.ContainsAny(id, `/\`) {
					continue
				}
				if !rootDirChecked {
					rootDirFiles = c.codexDirJSONL(rootDir)
					rootDirChecked = true
				}
				if found := codexFindTranscriptInDir(rootDir, rootDirFiles, id); found != "" {
					a.Source = found
					delete(c.missing, id)
					changed = true
				} else if lastMiss, missed := c.missing[id]; !missed || now.Sub(lastMiss) >= codexMissingScanTTL {
					if home != "" {
						if fallbackMisses == 0 {
							a.Source = codexFindTranscriptFallback(home, id)
						} else {
							if !fallbackListed {
								fallbackPaths, fallbackListed = codexFallbackTranscripts(home), true
							}
							a.Source = findCodexTranscript(fallbackPaths, id)
						}
						fallbackMisses++
					}
					if a.Source != "" {
						delete(c.missing, id)
						changed = true
					} else {
						if c.missing == nil {
							c.missing = map[string]time.Time{}
						}
						c.missing[id] = now
						continue
					}
				} else {
					continue
				}
			}
			prevOffset := int64(-1)
			if f := c.files[id]; f != nil {
				prevOffset = f.jsonl.offset
			}
			parseErr := c.parse(a.Source, id)
			if ctx != nil && ctx.Err() != nil {
				c.readContext, c.readSource = nil, nil
				return false, reset, ctx.Err()
			}
			if errors.Is(parseErr, errTruncated) {
				truncated = true
				break
			}
			if f := c.files[id]; f != nil && f.jsonl.offset != prevOffset {
				changed = true
			}
			if parseErr != nil && firstErr == nil {
				firstErr = parseErr
			}
		}
		if len(c.order) != prevOrder {
			changed = true
		}
		c.readContext, c.readSource = nil, nil
		if !truncated {
			return changed, reset, firstErr
		}
		t.codex = nil
		changed = true
		reset = true
	}
	return true, reset, errTruncated
}

// manualCodexHome recovers only the home recorded in a rollout path.
// The current process's CODEX_HOME says nothing about a saved file.
func manualCodexHome(rootPath string) string {
	if !strings.HasSuffix(rootPath, ".jsonl") {
		return ""
	}
	dir := filepath.Dir(rootPath)
	for {
		switch filepath.Base(dir) {
		case "sessions", "archived_sessions":
			return filepath.Dir(dir)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// snapshot returns the full observed conversation state: lead, discovered
// subagents, and (for Claude) workflows.
func (t *manualTail) snapshot() model.Snapshot {
	switch {
	case t.claude != nil:
		snap := t.claudeSnap
		t.claudeSnap = model.Snapshot{}
		if len(snap.Agents) == 0 {
			return model.Snapshot{}
		}
		return model.Snapshot{
			Observed:    true,
			Title:       snap.Title,
			TitleManual: snap.TitleManual,
			Agents:      snap.Agents,
			Tasks:       snap.Tasks,
			Workflows:   snap.Workflows,
		}
	case t.codex != nil:
		if len(t.codex.order) == 0 {
			return model.Snapshot{}
		}
		return model.Snapshot{Observed: true, Agents: t.codex.snapshotAgents()}
	}
	return model.Snapshot{}
}

func cloneManualSnapshot(src model.Snapshot) model.Snapshot {
	snap := src
	snap.Agents = cloneAgents(src.Agents)
	if len(src.Tasks) > 0 {
		snap.Tasks = slices.Clone(src.Tasks)
		for i := range snap.Tasks {
			snap.Tasks[i].BlockedBy = slices.Clone(snap.Tasks[i].BlockedBy)
			snap.Tasks[i].Entries = slices.Clone(snap.Tasks[i].Entries)
		}
	}
	if len(src.Workflows) > 0 {
		snap.Workflows = slices.Clone(src.Workflows)
		for i := range snap.Workflows {
			snap.Workflows[i].Phases = slices.Clone(snap.Workflows[i].Phases)
		}
	}
	if len(src.Warnings) > 0 {
		snap.Warnings = slices.Clone(src.Warnings)
	}
	return snap
}

func settleManualSnapshot(src model.Snapshot, started time.Time, engine string) model.Snapshot {
	snap := cloneManualSnapshot(src)
	settleBeforeLaunch(&snap, started)
	if len(snap.Agents) > 0 {
		markQuota(&snap.Agents[0], engine)
	}
	for i := range snap.Agents {
		if snap.Agents[i].Status.Ended() {
			snap.Agents[i].Ask = nil
		}
	}
	return snap
}
