package automation

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"
)

// D80 (FT126-01): a failed command in the user's own shell reaches an Agent
// only when the user handed it off: one block (from its menu while it runs)
// or every failure of a terminal. A handed-off block is used once.
const (
	maxHandoffTerminals = 256
	maxHandoffBlocks    = 32
)

type handoff struct {
	All    bool      `json:"all,omitempty"`
	Blocks []int64   `json:"blocks,omitempty"`
	At     time.Time `json:"at"`
}

// HandoffState is one terminal's handoff as the page shows it. Forwarded is
// set when handing off a block whose failure had already come in (BG184-01):
// "sent" (queued for its Agent now), "no-owner" (no single Agent; the
// block keeps 「发给 Agent」) or "error" with Reason when that failure has
// nothing to send (no output, no command text, no branch; BG208-01).
type HandoffState struct {
	Terminal  string  `json:"terminal"`
	All       bool    `json:"all"`
	Blocks    []int64 `json:"blocks"`
	Forwarded string  `json:"forwarded,omitempty"`
	Reason    string  `json:"reason,omitempty"`
}

// BG184-01: the failures of blocks nobody had handed off, newest last, so a
// handoff that comes in after its block failed (the menu was open while the
// command ended) still sends it. Memory only: an old failure is not news
// after a restart.
const maxDropped = 64

type droppedFailures struct {
	keys []string
	evs  map[string]Failure
}

func droppedKey(terminal string, seq int64) string { return key(terminal, fmt.Sprint(seq)) }

func (d *droppedFailures) add(ev Failure) {
	if d.evs == nil {
		d.evs = map[string]Failure{}
	}
	k := droppedKey(ev.Terminal, ev.Seq)
	if _, ok := d.evs[k]; !ok {
		d.keys = append(d.keys, k)
	}
	d.evs[k] = ev
	for len(d.keys) > maxDropped {
		delete(d.evs, d.keys[0])
		d.keys = d.keys[1:]
	}
}

func (d *droppedFailures) take(terminal string, seq int64) (Failure, bool) {
	k := droppedKey(terminal, seq)
	ev, ok := d.evs[k]
	if ok {
		delete(d.evs, k)
		d.keys = slices.DeleteFunc(d.keys, func(x string) bool { return x == k })
	}
	return ev, ok
}

var terminalIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9_.-]{0,63}$`)

func validHandoff(terminal string, seq int64) error {
	if !terminalIDPattern.MatchString(terminal) {
		return errors.New("终端 id 无效")
	}
	if seq < 0 {
		return errors.New("命令块序号无效")
	}
	return nil
}

func (s *Service) Handoff(terminal string) HandoffState {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.doc.Handoffs[terminal]
	return HandoffState{Terminal: terminal, All: h.All, Blocks: append([]int64{}, h.Blocks...)}
}

// SetHandoff turns a block's (seq > 0) or the whole terminal's (seq 0)
// handoff on or off. Entries are replaced, never edited in place, so the
// shallow clone of savedState stays safe.
func (s *Service) SetHandoff(terminal string, seq int64, on bool) (HandoffState, error) {
	if err := validHandoff(terminal, seq); err != nil {
		return HandoffState{}, err
	}
	s.mu.Lock()
	if seq > 0 && on {
		if ev, ok := s.dropped.take(terminal, seq); ok {
			s.mu.Unlock()
			if ev.Error != nil {
				st := s.Handoff(terminal)
				st.Forwarded, st.Reason = "error", ev.Error.Error()
				return st, nil
			}
			outcome, err := s.forward(context.Background(), ev)
			if err != nil {
				return HandoffState{}, err
			}
			st := s.Handoff(terminal)
			st.Forwarded = outcome
			return st, nil
		}
	}
	defer s.mu.Unlock()
	next := s.doc.clone()
	if next.Handoffs == nil {
		next.Handoffs = map[string]handoff{}
	}
	h := next.Handoffs[terminal]
	blocks := slices.DeleteFunc(slices.Clone(h.Blocks), func(b int64) bool { return b == seq })
	if seq == 0 {
		h.All = on
	} else if on {
		blocks = append(blocks, seq)
		slices.Sort(blocks)
		if len(blocks) > maxHandoffBlocks {
			blocks = blocks[len(blocks)-maxHandoffBlocks:]
		}
	}
	h.Blocks, h.At = blocks, time.Now().UTC()
	if !h.All && len(h.Blocks) == 0 {
		delete(next.Handoffs, terminal)
	} else {
		next.Handoffs[terminal] = h
	}
	for len(next.Handoffs) > maxHandoffTerminals {
		oldest := ""
		for id, e := range next.Handoffs {
			if oldest == "" || e.At.Before(next.Handoffs[oldest].At) {
				oldest = id
			}
		}
		delete(next.Handoffs, oldest)
	}
	if err := s.saveLocked(next); err != nil {
		return HandoffState{}, err
	}
	h = next.Handoffs[terminal]
	return HandoffState{Terminal: terminal, All: h.All, Blocks: append([]int64{}, h.Blocks...)}, nil
}

// takeHandoffLocked reports whether a failure of the user's shell block may
// go to an Agent, and uses up a one-block handoff.
func (s *Service) takeHandoffLocked(terminal string, seq int64) (bool, error) {
	h, ok := s.doc.Handoffs[terminal]
	if !ok || terminal == "" {
		return false, nil
	}
	if !slices.Contains(h.Blocks, seq) {
		return h.All, nil
	}
	next := s.doc.clone()
	h.Blocks = slices.DeleteFunc(slices.Clone(h.Blocks), func(b int64) bool { return b == seq })
	if !h.All && len(h.Blocks) == 0 {
		delete(next.Handoffs, terminal)
	} else {
		next.Handoffs[terminal] = h
	}
	return true, s.saveLocked(next)
}
