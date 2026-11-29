package gateway

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Refusal kinds: the reasons a connection was turned away before it
// authenticated. They key the per-source counts of the settings page
// (GET /api/gateway/refusals) and order the log summary.
const (
	RefusalTLS       = "tls"       // TLS handshake failed
	RefusalNoHeader  = "no_header" // no header line before the deadline or EOF
	RefusalMalformed = "malformed" // header is not JSON
	RefusalAuth      = "auth"      // unknown or revoked device, wrong token
	RefusalPair      = "pair"      // wrong, expired or exhausted pairing code
	RefusalBusy      = "busy"      // pre-auth slots of this address or of all addresses taken
	RefusalBanned    = "banned"    // closed at accept: the address is banned
)

var refusalOrder = []string{RefusalTLS, RefusalNoHeader, RefusalMalformed, RefusalAuth, RefusalPair, RefusalBusy, RefusalBanned}

var refusalLabel = map[string]string{
	RefusalTLS:       "TLS handshake failed",
	RefusalNoHeader:  "no header",
	RefusalMalformed: "malformed header",
	RefusalAuth:      "bad device credentials",
	RefusalPair:      "pairing",
	RefusalBusy:      "too many unauthenticated connections",
	RefusalBanned:    "closed while banned",
}

const (
	// RefusalLogWindow merges the log lines of one source: within a window
	// the first refusal of each kind is logged as it happens, the rest are
	// counted and logged as one summary line when the window ends.
	RefusalLogWindow = time.Minute
	// RefusalKeep is how long a quiet source stays on the settings page.
	RefusalKeep = 24 * time.Hour
	// MaxRefusalSources bounds the table; the source refused longest ago
	// that is not banned makes room for a new one, so a banned source stays
	// on the settings page where it can be unbanned.
	MaxRefusalSources = 256
)

type refusalSource struct {
	key         string
	counts      map[string]int // since first, for the settings page
	first, last time.Time

	// current log window
	start      time.Time
	window     map[string]int
	logged     map[string]bool
	suppressed int
}

// refusals counts refused connections per source address (ipKey) for the
// log and the settings page.
type refusals struct {
	mu  sync.Mutex
	src map[string]*refusalSource
}

func newRefusals() *refusals { return &refusals{src: map[string]*refusalSource{}} }

// add records one refusal of kind from ip. first is true when this is the
// first refusal of kind in the source's current window: the caller logs it
// in full. summary is a line closing the source's previous window, if that
// window had refusals that were not logged. banned reports the sources
// (ipKey) to keep when the table is full.
func (r *refusals) add(ip, kind string, now time.Time, banned func(key string) bool) (first bool, summary string) {
	key := ipKey(ip)
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.src[key]
	if s == nil {
		if len(r.src) >= MaxRefusalSources {
			r.evictOldest(banned)
		}
		s = &refusalSource{key: key, counts: map[string]int{}, first: now}
		r.src[key] = s
	}
	s.counts[kind]++
	s.last = now
	if !s.start.IsZero() && now.Sub(s.start) >= RefusalLogWindow {
		summary = s.closeWindow()
	}
	if s.start.IsZero() {
		s.start, s.window, s.logged = now, map[string]int{}, map[string]bool{}
	}
	s.window[kind]++
	if !s.logged[kind] {
		s.logged[kind] = true
		return true, summary
	}
	s.suppressed++
	return false, summary
}

// evictOldest drops the source refused longest ago that is not banned; when
// all are banned, the oldest of them.
func (r *refusals) evictOldest(banned func(key string) bool) {
	var old, oldBanned *refusalSource
	for _, s := range r.src {
		if banned(s.key) {
			if oldBanned == nil || s.last.Before(oldBanned.last) {
				oldBanned = s
			}
		} else if old == nil || s.last.Before(old.last) {
			old = s
		}
	}
	if old == nil {
		old = oldBanned
	}
	delete(r.src, old.key)
}

// closeWindow ends the current log window and returns its summary line, or
// "" when every refusal in it was already logged.
func (s *refusalSource) closeWindow() string {
	line := ""
	if s.suppressed > 0 {
		total := 0
		var parts []string
		for _, k := range refusalOrder {
			if n := s.window[k]; n > 0 {
				total += n
				parts = append(parts, fmt.Sprintf("%s %d", refusalLabel[k], n))
			}
		}
		line = fmt.Sprintf("gateway: %s refused %d times since %s (the first of each reason is logged above): %s",
			s.key, total, s.start.Format("15:04:05"), strings.Join(parts, ", "))
	}
	s.start, s.window, s.logged, s.suppressed = time.Time{}, nil, nil, 0
	return line
}

// flush closes the windows that ended by now (all of them when all is
// set) and returns their summary lines.
func (r *refusals) flush(now time.Time, all bool) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var lines []string
	for _, s := range r.src {
		if s.start.IsZero() || (!all && now.Sub(s.start) < RefusalLogWindow) {
			continue
		}
		if line := s.closeWindow(); line != "" {
			lines = append(lines, line)
		}
	}
	sort.Strings(lines)
	return lines
}

// prune drops sources quiet for RefusalKeep unless keep reports them (a
// ban still running).
func (r *refusals) prune(now time.Time, keep func(key string) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, s := range r.src {
		if now.Sub(s.last) >= RefusalKeep && s.start.IsZero() && !keep(key) {
			delete(r.src, key)
		}
	}
}

// RefusalSource is one refused address on the settings page.
type RefusalSource struct {
	Address     string         `json:"address"` // IPv4, or an IPv6 /64
	Counts      map[string]int `json:"counts"`  // by Refusal* kind
	Total       int            `json:"total"`
	First       time.Time      `json:"first"`
	Last        time.Time      `json:"last"`
	Banned      bool           `json:"banned"`
	BannedUntil time.Time      `json:"bannedUntil,omitzero"`
}

func (r *refusals) list() []RefusalSource {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]RefusalSource, 0, len(r.src))
	for _, s := range r.src {
		v := RefusalSource{Address: s.key, Counts: map[string]int{}, First: s.first.UTC(), Last: s.last.UTC()}
		for k, n := range s.counts {
			v.Counts[k] = n
			v.Total += n
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Last.Equal(out[j].Last) {
			return out[i].Last.After(out[j].Last)
		}
		return out[i].Address < out[j].Address
	})
	return out
}
