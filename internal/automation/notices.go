package automation

import (
	"context"
	"errors"
	"log"
	"time"

	"loom/internal/agent/store"
)

// Notice levels (FT126-03): an error needs the user; info is a record of
// what automation did. Notices written before levels existed were all
// errors, so an empty level reads as error.
const (
	LevelError = "error"
	LevelInfo  = "info"
)

type Notice struct {
	ID     string        `json:"id"`
	Level  string        `json:"level"`
	Kind   string        `json:"kind,omitempty"` // "review": one finished cross-review round
	Title  string        `json:"title"`
	Body   string        `json:"body"`
	At     time.Time     `json:"at"`
	Review *ReviewNotice `json:"review,omitempty"`
}

// ReviewNotice is one finished round: where its line notes are and who can
// receive them. Text is the bounded handoff message; it stays in the state
// file and never goes to the page (public strips it).
type ReviewNotice struct {
	WS       string         `json:"ws"`
	Repo     string         `json:"repo"`
	Branch   string         `json:"branch"`
	Run      string         `json:"run"`
	Member   string         `json:"member"`
	Chain    string         `json:"chain"`
	Revision string         `json:"revision"`
	TaskID   string         `json:"taskId"`
	Round    int            `json:"round"`
	Counts   map[string]int `json:"counts"`
	Note     string         `json:"note,omitempty"` // the most severe finding's line note
	HandedAt *time.Time     `json:"handedAt,omitempty"`
	Text     string         `json:"text,omitempty"`
}

func newNotice(title, body string) Notice {
	return Notice{ID: store.NewID(), Level: LevelError, Title: title, Body: body, At: time.Now().UTC()}
}

// public is the notice as the page sees it.
func (n Notice) public() Notice {
	if n.Review != nil {
		r := *n.Review
		r.Text = ""
		n.Review = &r
	}
	return n
}

func publicNotices(list []Notice) []Notice {
	out := make([]Notice, len(list))
	for i, n := range list {
		out[i] = n.public()
	}
	return out
}

func (d *savedState) addNotice(n Notice) {
	d.Notices = append(d.Notices, n)
	if len(d.Notices) > 50 {
		d.Notices = d.Notices[len(d.Notices)-50:]
	}
}

// publishLocked also carries updates: the page shows a known id again only
// in its records list, never as a second toast.
func (s *Service) publishLocked(n Notice) {
	n = n.public()
	for ch := range s.subs {
		select {
		case ch <- n:
		default: // notices also remain in the persistent status/history
		}
	}
}

func (s *Service) reportError(ctx context.Context, title string, err error) {
	if err == nil || ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return
	}
	log.Printf("automation: %s: %v", title, err)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.doc.Notices {
		if n.Title == title && n.Body == err.Error() {
			return
		}
	}
	next := s.doc.clone()
	n := newNotice(title, err.Error())
	next.addNotice(n)
	if err := s.saveLocked(next); err != nil {
		log.Printf("automation: 保存通知失败: %v", err)
		return
	}
	s.publishLocked(n)
}
