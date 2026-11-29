package providers

// Native state of a hand-started CLI (cli_more 缺口 3). Once DetectManualSession
// has proven the transcript a CLI writes, that transcript is read with the
// same incremental parsers as a managed run's (claudeFile, codexCollector), so
// the terminal shows the CLI's own turn state and its question with options
// instead of guessing from output and bells. Only the main conversation is
// read: a manual CLI has no run directory, hooks, tasks or members.

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"loom/internal/agent/model"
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
	engine, id     string
	claude         *claudeSession
	codex          *codexCollector
	ready, loading bool
	used           time.Time
	cancel         context.CancelFunc
}

const (
	maxManualTails = 32
	manualTailIdle = 10 * time.Minute
)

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
// remain synchronous. A loading entry pins its path and capacity until the
// actual parser exits; a full owner leaves new paths for a later observation.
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
		}
		t.mu.Unlock()
		return model.Snapshot{}, false
	}
	if tail == nil || tail.id != s.ID {
		delete(t.tails, key)
		for k, old := range t.tails {
			if !old.loading && now.Sub(old.used) >= manualTailIdle {
				delete(t.tails, k)
			}
		}
		if len(t.tails) >= maxManualTails {
			oldest := ""
			for k, old := range t.tails {
				if !old.loading && (oldest == "" || old.used.Before(t.tails[oldest].used)) {
					oldest = k
				}
			}
			if oldest == "" {
				t.mu.Unlock()
				return model.Snapshot{}, false
			}
			delete(t.tails, oldest)
		}
		tail = &manualTail{engine: s.Engine, id: s.ID}
		t.tails[key] = tail
	}
	tail.used, tail.loading = now, true
	readCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(t.ctx, cancel)
	tail.cancel = cancel
	cold := !tail.ready
	t.workers.Add(1) // Admission and Close's closed flag share this mutex.
	t.mu.Unlock()
	read := func() (model.Snapshot, bool) {
		defer t.workers.Done()
		defer func() { stop(); cancel() }()
		// Keep the entry pinned even if the parser panics; never swallow a panic.
		defer func() { t.mu.Lock(); tail.loading = false; tail.cancel = nil; t.mu.Unlock() }()
		err := tail.read(readCtx, s.Transcript, t.reader)
		t.mu.Lock()
		defer t.mu.Unlock()
		if readCtx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			tail.ready = false
			tail.claude = nil
			tail.codex = nil
			return model.Snapshot{}, false
		}
		tail.ready = true
		snap := tail.snapshot()
		settleBeforeLaunch(&snap, s.Started)
		for i := range snap.Agents {
			if snap.Agents[i].Status.Ended() {
				snap.Agents[i].Ask = nil
			}
		}
		return snap, len(snap.Agents) > 0
	}
	if cold {
		go func() { read() }()
		return model.Snapshot{}, false
	}
	return read()
}

// read keeps the managed parser's incremental offsets and truncated-file
// retry. Context checks are cooperative; an OS read itself is not interrupted.
func (t *manualTail) read(ctx context.Context, path string, reader func(context.Context, *os.File) io.Reader) error {
	root := model.Agent{ID: t.id, Name: "Lead", Kind: t.engine, Status: model.Unknown, Source: path}
	switch t.engine {
	case "claude":
		if t.claude == nil {
			t.claude = newClaudeSession(path, root, time.Time{})
		}
		t.claude.main.jsonl.ctx, t.claude.main.jsonl.reader = ctx, reader
		err := t.claude.main.parse(&t.claude.root, &t.claude.base, t.claude.links, time.Time{})
		if !errors.Is(err, errTruncated) {
			return err
		}
		t.claude = newClaudeSession(path, root, time.Time{})
		t.claude.main.jsonl.ctx, t.claude.main.jsonl.reader = ctx, reader
		return t.claude.main.parse(&t.claude.root, &t.claude.base, t.claude.links, time.Time{})
	case "codex":
		if t.codex == nil {
			t.codex = newCodexCollector(root)
		}
		t.codex.readContext, t.codex.readSource = ctx, reader
		err := t.codex.parse(path, t.id)
		if !errors.Is(err, errTruncated) {
			return err
		}
		t.codex = newCodexCollector(root)
		t.codex.readContext, t.codex.readSource = ctx, reader
		return t.codex.parse(path, t.id)
	}
	return nil
}

// snapshot is the main conversation's state: the lead only.
func (t *manualTail) snapshot() model.Snapshot {
	var lead model.Agent
	switch {
	case t.claude != nil:
		lead = cloneAgents([]model.Agent{t.claude.root})[0]
	case t.codex != nil:
		view := t.codex.clone()
		view.finalize()
		if a := view.agents[t.id]; a != nil {
			lead = a.Clone()
		}
	}
	if lead.ID == "" {
		return model.Snapshot{}
	}
	return model.Snapshot{Observed: true, Agents: []model.Agent{lead}}
}
