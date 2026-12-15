package server

import (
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

// beginStart holds the queue and saves any opening prompt before ptyd publishes the terminal.
func (q *runQueue) beginStart(run, text string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	// Pending worktree launches keep their run ID when a failed launch is retried.
	id := openingPromptID(run)
	if text != "" && indexOf(q.doc.Items, id) < 0 && !slices.Contains(q.doc.Sent, id) {
		it := queueItem{ID: id, Text: text, Submit: true, Source: "quick-command", Created: time.Now().UTC()}
		if err := q.appendItem(run, it); err != nil {
			return err
		}
	}
	q.starting, q.startWaitDone = true, false
	return nil
}

func (q *runQueue) finishStart(ready bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if ready {
		q.starting = false
	}
	q.startWaitDone = q.starting
}

// A failed wait keeps the queue held until the delivery loop sees readiness.
func (s *Server) watchQueueStart(term string, m model.Manifest, q *runQueue, opening bool) {
	s.goBG(func() {
		err := s.waitReady(s.ctx, term, m, opening)
		q.finishStart(err == nil)
		if err != nil {
			log.Printf("agent launch %s: %v; queued messages retained", m.ID, err)
			return
		}
		s.queue.kick(m.ID)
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

// Protected launches hold the existing queue before the terminal is published.
// First instructions (including paste-only forks) persist before readiness.
func (s *Server) launchFirst(term, source string, m model.Manifest, text string, submit, protected bool) error {
	if text == "" {
		return nil
	}
	if protected {
		_, err := s.Deliver(m.ID, text, DeliverOptions{Submit: submit, Source: source, When: "queue"})
		return err
	}
	s.goBG(func() { s.deliverFirstFrom(term, source, m, text, submit) })
	return nil
}
