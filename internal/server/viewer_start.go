package server

import (
	"errors"
	"log"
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

// Persist the opening message with the existing queue before waiting.
// A timeout leaves the queue held, so failure never becomes permission to type.
func (s *Server) holdViewerStart(term string, m model.Manifest, prompt string) error {
	q, err := s.queue.get(m.ID)
	if err != nil {
		return err
	}
	q.mu.Lock()
	q.starting = true
	q.startWaitDone = false
	q.mu.Unlock()
	s.queue.release(m.ID, q)
	if prompt != "" {
		if _, err := s.Deliver(m.ID, prompt, DeliverOptions{Submit: true, Source: "quick-command", When: "queue"}); err != nil {
			return err
		}
	}
	s.goBG(func() {
		if err := s.waitReady(s.ctx, term, m); err != nil {
			log.Printf("viewer launch %s: %v; queued messages retained", m.ID, err)
			if q, qerr := s.queue.get(m.ID); qerr == nil {
				q.mu.Lock()
				if q.starting {
					q.startWaitDone = true
				}
				q.mu.Unlock()
				s.queue.release(m.ID, q)
			}
			return
		}
		if q, err := s.queue.get(m.ID); err == nil {
			q.mu.Lock()
			q.starting = false
			q.startWaitDone = false
			q.mu.Unlock()
			s.queue.release(m.ID, q)
		}
		s.queue.kick(m.ID)
	})
	return nil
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

// All protected launches already hold the existing queue in launchAgent.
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
