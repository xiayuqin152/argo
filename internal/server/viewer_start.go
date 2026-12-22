package server

import (
	"context"
	"errors"
	"log"
	"slices"
	"time"

	"loom/internal/agent/model"
	"loom/internal/ptyd"
)

var errViewerStart = errors.New("受保护的 Codex 启动未就绪，待发消息保留")

type cliReadyClock struct {
	protected       bool
	start, deadline time.Time
}

func newCLIReadyClock(info ptyd.Info, now time.Time) cliReadyClock {
	c := cliReadyClock{protected: !info.ViewerDeadline.IsZero(), start: now, deadline: now.Add(forkReadyTimeout)}
	if c.protected {
		c.start, c.deadline = info.CLIStartedAt, info.ViewerDeadline
		if !c.start.IsZero() {
			c.deadline = c.start.Add(forkReadyTimeout)
		}
	}
	return c
}

func (c *cliReadyClock) started(at time.Time) {
	if c.protected && c.start.IsZero() && !at.IsZero() {
		c.start, c.deadline = at, at.Add(forkReadyTimeout)
	}
}

func openingPromptID(run string) string { return "opening-" + run }

func (it queueItem) hasContent() bool { return it.Text != "" || len(it.Images) > 0 }

// beginStart holds the queue and saves any opening prompt before ptyd publishes the terminal.
func (q *runQueue) beginStart(run string, opening queueItem) error {
	_, err := q.beginStartLaunch(run, "", opening)
	return err
}

// beginStartLaunch holds the queue, saves any opening prompt before ptyd
// publishes the terminal, cancels any prior launch's readiness watcher, and
// returns the bound startup generation for launch.
func (q *runQueue) beginStartLaunch(run, launch string, opening queueItem) (uint64, error) {
	q.mu.Lock()
	// Pending worktree launches keep their run ID when a failed launch is retried.
	id := openingPromptID(run)
	if opening.hasContent() && !q.doc.OpeningWithdrawn && indexOf(q.doc.Items, id) < 0 && !slices.Contains(q.doc.Sent, id) && !q.isHiddenID(id) {
		opening.ID, opening.Created = id, time.Now().UTC()
		if err := q.appendItem(run, opening); err != nil {
			q.mu.Unlock()
			return 0, err
		}
	}
	prevCancel := q.startCancel
	q.startCancel = nil
	q.startGen++
	gen := q.startGen
	q.starting = true
	q.startWaitDone = false
	q.startLaunch = launch
	q.startReady = false
	q.mu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
	return gen, nil
}

func (q *runQueue) finishStart(ready bool) {
	q.mu.Lock()
	gen := q.startGen
	q.mu.Unlock()
	q.finishStartGen(gen, ready)
}

func (q *runQueue) finishStartGen(gen uint64, ready bool) bool {
	q.mu.Lock()
	if q.startGen != gen {
		q.mu.Unlock()
		return false
	}
	prevCancel := q.startCancel
	q.startCancel = nil
	if ready {
		q.starting = false
		q.startReady = true
	}
	q.startWaitDone = q.starting
	q.mu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
	return true
}

// A failed wait keeps the queue held until the delivery loop sees readiness.
func (s *Server) watchQueueStart(term string, m model.Manifest, q *runQueue, opening bool) {
	q.mu.Lock()
	gen := q.startGen
	if q.startLaunch == "" && m.LaunchID != "" {
		q.startLaunch = m.LaunchID
	}
	q.mu.Unlock()
	s.watchQueueStartGen(term, m, q, opening, gen)
}

func (s *Server) watchQueueStartGen(term string, m model.Manifest, q *runQueue, opening bool, gen uint64) {
	ctx, cancel := context.WithCancel(s.launchContext())
	q.mu.Lock()
	if q.startGen != gen || !q.starting {
		q.mu.Unlock()
		cancel()
		return
	}
	prevCancel := q.startCancel
	q.startCancel = cancel
	q.mu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
	s.goBG(func() {
		defer cancel()
		err := s.waitReady(ctx, term, m, opening)
		if !q.finishStartGen(gen, err == nil) {
			return
		}
		if err != nil {
			log.Printf("agent launch %s: %v; queued messages retained", m.ID, err)
			return
		}
		if s.queue != nil {
			s.queue.kick(m.ID)
		}
	})
}

// viewerIntent is checked before a caller records a run or ends an old CLI.
func (s *Server) viewerIntent(engine string, requested bool) (bool, error) {
	if !requested || engine != "codex" {
		return false, nil
	}
	if err := s.PTY.RequireViewer(); err != nil {
		return false, err
	}
	return true, nil
}
