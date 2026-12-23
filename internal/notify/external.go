package notify

import (
	"encoding/json"
	"sort"
	"strings"
	"time"
)

// ExternalSession is one conversation running outside Argo (UD-01), as the
// notification service sees it. cmd/loomd adapts sessions.External so this
// package does not depend on the session scanner. WS/WSName/Level are filled
// when the session's directory belongs to a workspace; an unmapped session
// is not sent (there is no workspace to link back to).
type ExternalSession struct {
	Engine string
	ID     string
	Source string // opaque native record identity, independent of the deep link
	CLI    string
	Title  string
	CWD    string
	// Status/WaitingFor are the CLI's own words; only "waiting" is a
	// notification (there is no error state to observe).
	Status     string
	WaitingFor string
	StatusAt   time.Time
	Live       bool
	WS         string
	WSName     string
	Level      string
}

// externalSeen remembers one live session's last observed state so a
// repeated observation (or a registry heartbeat carrying the same status
// time) is not announced again. at is the waiting episode's identity.
type externalSeen struct {
	status string
	at     time.Time
	seenAt time.Time
}

const (
	externalSeenTTL = 30 * time.Minute
	maxExternalSeen = 2000
)

// externalLoop polls the external-session source while at least one target
// exists. The first poll only records what is already there; the service's
// startup baseline then suppresses waits that began before it, exactly like
// the managed-Agent path.
func (s *Service) externalLoop() {
	s.PollExternalOnce()
	t := time.NewTicker(s.opts.ExternalInterval)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			s.PollExternalOnce()
		}
	}
}

// PollExternalOnce is one observation of the sessions running outside Argo.
// A session entering waiting sends agent.question through the same targets
// as a managed Agent. The native source and status time identify one wait.
func (s *Service) PollExternalOnce() {
	if s.opts.External == nil {
		return
	}
	list, err := s.opts.External(s.ctx)
	if err != nil {
		s.opts.Logf("notify: 读取外部会话失败：%v", err)
		return
	}
	now := s.now()
	s.externalMu.Lock()
	next := s.externalSeen
	var messages []Message
	for _, x := range list {
		if !x.Live || x.Engine == "" || x.ID == "" {
			continue
		}
		key := x.Engine + "\x00" + x.ID + "\x00" + x.Source
		p, seen := next[key]
		// An initial native parse may still be running. Unknown state is not
		// evidence that a previously observed question ended.
		if x.Status == "" {
			if seen {
				p.seenAt = now
				next[key] = p
			}
			continue
		}
		at := x.StatusAt
		if x.Status == "waiting" && at.IsZero() {
			// No status time: the episode's identity is when this waiting
			// state was first observed. The very first observation stays
			// baseline, so a restart cannot replay an existing wait.
			if seen && p.status == "waiting" {
				at = p.at
			} else if seen {
				at = now
			}
		}
		if x.Status == "waiting" {
			newEpisode := !seen || !sameTime(p.at, at)
			next[key] = externalSeen{status: x.Status, at: at, seenAt: now}
			if !newEpisode || at.IsZero() || at.Before(s.started) {
				continue
			}
			messages = append(messages, s.externalQuestion(x, at))
			continue
		}
		// Retain the last waiting identity through a short disappearance or
		// an intervening busy/unknown observation. A later native StatusAt
		// still opens a new episode.
		next[key] = externalSeen{status: x.Status, at: p.at, seenAt: now}
	}
	// Refresh the rows we just observed before expiring absent ones. An
	// arbitrarily long read outage must not age out a still-live episode.
	for key, p := range next {
		if now.Sub(p.seenAt) >= externalSeenTTL {
			delete(next, key)
		}
	}
	if len(next) > maxExternalSeen {
		keys := make([]string, 0, len(next))
		for key := range next {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(i, j int) bool {
			if a, b := next[keys[i]].seenAt, next[keys[j]].seenAt; !a.Equal(b) {
				return a.Before(b)
			}
			return keys[i] < keys[j]
		})
		for _, key := range keys[:len(keys)-maxExternalSeen] {
			delete(next, key)
		}
	}
	s.externalSeen = next
	s.externalMu.Unlock()
	for _, m := range messages {
		s.dispatch(m)
	}
}

func sameTime(a, b time.Time) bool {
	if a.IsZero() || b.IsZero() {
		return a.IsZero() == b.IsZero()
	}
	return a.Equal(b)
}

func (s *Service) externalQuestion(x ExternalSession, at time.Time) Message {
	name := strings.TrimSpace(x.Title)
	if name == "" {
		name = strings.TrimSpace(x.CLI)
	}
	if name == "" {
		name = x.Engine
	}
	body := strings.TrimSpace(x.WaitingFor)
	if body == "" {
		body = "问题内容见会话"
	}
	body += "\n请在启动它的终端里回答"
	info := AgentInfo{WS: x.WS, WSName: x.WSName, Run: externalRun(x.Engine, x.ID), Title: name, Notify: x.Level}
	msg := s.agentMessage(EventAgentQuestion, info, "等你回答", body, at)
	msg.ID = eventIdentity(msg.ID, x.Source)
	return msg
}

// externalRun is the same identity the page's attention list uses for a
// session outside Argo, so a deep link and the timeline can point at it.
func externalRun(engine, id string) string {
	b, _ := json.Marshal([]string{engine, id})
	return "external:" + string(b)
}
