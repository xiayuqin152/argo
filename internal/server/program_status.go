package server

// Terminal-reported program status (UX-C01). A CLI that speaks the Program
// Status Protocol (Claude Code ≥ 2.1.295) reports itself as
//
//	OSC 7501 ; state=<idle|working|blocked|done|clear>:app=…[:id=…][:kind=…][:progress=…][:title=…][:msg=…] ST
//
// once the terminal answered its `OSC 7501 ; ?` probe (the page does, see
// web/js/terminals.js). loomd reads it here, from a read-only attach to the
// terminal's own output, not from ptyd: ptyd keeps running across loomd
// upgrades (D56), so a ptyd parser would only apply after ptyd restarts. The
// same reader tells OSC 9;4 progress apart from OSC 9/99/777 notifications,
// which a running older ptyd still records as notifyAt.
//
// A reader is attached only to terminals whose foreground is a recognised
// Agent CLI (and to engine=other Agents), on the first view that asks, and
// lives as long as the terminal's stream.

import (
	"bytes"
	"encoding/json"
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"

	"loom/internal/ptyd"
)

const (
	// signalReplayWait bounds how long the first view waits for a new
	// reader to read the buffered output; it never delays later views.
	signalReplayWait = 150 * time.Millisecond
	// oscKeep is how much of an OSC payload is kept. The fields used here
	// (state, id, the 9/99/777 forms) come first; 7501's base64 title and
	// msg, which may run to kilobytes, are not needed.
	oscKeep = 256
	// maxSecondaryStatuses bounds per-job secondary OSC 7501 reports kept per
	// terminal so a CLI that never clears old job IDs cannot grow unboundedly.
	maxSecondaryStatuses = 64
)

// termStatus is the CLI's own last report; State is "" when there is none or
// the CLI cleared it. ID is empty for the terminal's primary status and
// non-empty for a per-job secondary status.
type termStatus struct {
	ID    string
	State string // idle | working | blocked | done
	At    time.Time
}

// termSignals is what a terminal's output says. ok is false when no reader
// has read the terminal yet: ptyd's own fields apply then.
type termSignals struct {
	ok        bool
	status    termStatus
	secondary map[string]termStatus // bounded to maxSecondaryStatuses; active secondary jobs by id
	notifyAt  time.Time             // newest OSC 9/99/777 notification, progress excluded
}

func (s *termSignals) applyStatus(st termStatus, at time.Time) {
	if st.ID == "" {
		s.status = termStatus{State: st.State, At: at}
		return
	}
	switch st.State {
	case "working", "blocked":
		if s.secondary == nil {
			s.secondary = map[string]termStatus{}
		}
		if _, exists := s.secondary[st.ID]; !exists && len(s.secondary) >= maxSecondaryStatuses {
			oldestID := ""
			var oldestAt time.Time
			for id, cur := range s.secondary {
				if oldestID == "" || cur.At.Before(oldestAt) || (cur.At.Equal(oldestAt) && id < oldestID) {
					oldestID, oldestAt = id, cur.At
				}
			}
			if oldestID != "" {
				delete(s.secondary, oldestID)
			}
		}
		s.secondary[st.ID] = termStatus{ID: st.ID, State: st.State, At: at}
	case "done", "idle", "":
		delete(s.secondary, st.ID)
		if len(s.secondary) == 0 {
			s.secondary = nil
		}
	}
}

func (s termSignals) clone() termSignals {
	out := s
	if len(s.secondary) > 0 {
		out.secondary = maps.Clone(s.secondary)
	}
	return out
}

// secondaryWorking reports whether any secondary OSC 7501 job (id != "") is
// currently working, along with the newest timestamp among working jobs.
func (s termSignals) secondaryWorking() (time.Time, bool) {
	if !s.ok || len(s.secondary) == 0 {
		return time.Time{}, false
	}
	var latest time.Time
	found := false
	for _, st := range s.secondary {
		if st.State == "working" {
			found = true
			if st.At.After(latest) {
				latest = st.At
			}
		}
	}
	return latest, found
}

// hasWorkingSecondary reports whether any secondary OSC 7501 job is working.
func (s termSignals) hasWorkingSecondary() bool {
	_, ok := s.secondaryWorking()
	return ok
}

type signalWatch struct {
	ready     chan struct{} // closed once the replay was read (or the reader ended)
	readyOnce sync.Once

	mu      sync.Mutex
	signals termSignals
	owner   string // the CLI process the status belongs to; "" unchecked
}

func (w *signalWatch) markReady() { w.readyOnce.Do(func() { close(w.ready) }) }

// terminalSignals returns what terminal id's output reported. owner names the
// CLI process now in the foreground (pid/start); a status reported for an
// earlier process is dropped when it changes. "" skips that check. wait lets
// the first call wait (bounded) for a new reader's replay; a caller holding a
// lock passes false and gets !ok until the replay is read.
func (s *Server) terminalSignals(id, owner string, wait bool) termSignals {
	s.signalMu.Lock()
	w := s.signalWatch[id]
	if w == nil {
		w = &signalWatch{ready: make(chan struct{}), owner: owner}
		if s.signalWatch == nil {
			s.signalWatch = map[string]*signalWatch{}
		}
		s.signalWatch[id] = w
		s.signalMu.Unlock()
		if !s.goBG(func() { s.readSignals(id, w) }) {
			s.dropSignals(id, w)
			return termSignals{}
		}
	} else {
		s.signalMu.Unlock()
	}
	select {
	case <-w.ready:
	default:
		if !wait {
			return termSignals{}
		}
		t := time.NewTimer(signalReplayWait)
		select {
		case <-w.ready:
			t.Stop()
		case <-t.C:
			return termSignals{}
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if owner != "" && owner != w.owner {
		w.owner, w.signals.status, w.signals.secondary = owner, termStatus{}, nil
	}
	return w.signals.clone()
}

func (s *Server) dropSignals(id string, w *signalWatch) {
	s.signalMu.Lock()
	if s.signalWatch[id] == w {
		delete(s.signalWatch, id)
	}
	s.signalMu.Unlock()
	w.mu.Lock()
	w.signals.secondary = nil
	w.mu.Unlock()
	w.markReady()
}

// readSignals follows the terminal's stream until it ends (terminal exit,
// ptyd restart, Server close). The replay is history without timestamps:
// its last status is dated by the terminal's last output, and its newest
// notification by ptyd's notifyAt unless progress came after it.
func (s *Server) readSignals(id string, w *signalWatch) {
	defer s.dropSignals(id, w)
	stream, info, err := s.PTY.Attach(id)
	if err != nil {
		return
	}
	defer stream.Close()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-s.ctx.Done():
			stream.Close() // unblocks Next
		case <-stop:
		}
	}()
	var sc oscScanner
	var pos, end int64
	prefix := 0
	replaying := false
	var replaySignals termSignals
	hasReplayStatus := false
	var replaySeq int64
	replayNotify := 0 // last notification-family OSC in the replay: 0 none, 1 notify, 2 progress
	finishReplay := func() {
		replaying = false
		// The attach snapshot predates bytes the replay only now delivers:
		// under load a reader can attach after the CLI already printed its
		// question, so info.OutputAt/NotifyAt miss the signals found in the
		// replay. Date those signals from the daemon's current times.
		fresh, err := s.PTY.Get(id)
		if err != nil {
			fresh = info
		}
		w.mu.Lock()
		w.signals.ok = true
		if hasReplayStatus {
			w.signals.status = termStatus{State: replaySignals.status.State, At: fresh.OutputAt}
		}
		if len(replaySignals.secondary) > 0 {
			w.signals.secondary = make(map[string]termStatus, len(replaySignals.secondary))
			for secID, st := range replaySignals.secondary {
				st.At = fresh.OutputAt
				w.signals.secondary[secID] = st
			}
		}
		if replayNotify != 2 {
			w.signals.notifyAt = fresh.NotifyAt
		}
		w.mu.Unlock()
		w.markReady()
	}
	for {
		data, ev, err := stream.Next()
		if err != nil {
			return
		}
		if ev != nil {
			switch ev.Type {
			case "snapshot":
				// The first one starts the replay; a later one follows a gap
				// and its bytes are read as live output.
				sc = oscScanner{}
				pos, prefix = ev.Offset, ev.Prefix
				if !w.isReady() {
					replaying = true
					if ev.End != nil {
						end = *ev.End
					}
					if pos >= end { // nothing buffered (or no boundary to wait for)
						finishReplay()
					}
				}
			case "exit":
				return
			}
			continue
		}
		if prefix > 0 { // mode restore, not part of the stream offsets
			n := min(prefix, len(data))
			data, prefix = data[n:], prefix-n
		}
		now := time.Now()
		sc.feed(data, func(osc []byte) {
			st, notify := parseSignal(osc)
			if replaying {
				if st != nil {
					replaySeq++
					if st.ID == "" {
						hasReplayStatus = true
					}
					replaySignals.applyStatus(*st, time.Unix(0, replaySeq))
				}
				if notify != 0 {
					replayNotify = notify
				}
				return
			}
			if st == nil && notify != 1 {
				return
			}
			w.mu.Lock()
			if st != nil {
				w.signals.applyStatus(*st, now)
			}
			if notify == 1 {
				w.signals.notifyAt = now
			}
			w.mu.Unlock()
		})
		pos += int64(len(data))
		if replaying && pos >= end {
			finishReplay()
		}
	}
}

func (w *signalWatch) isReady() bool {
	select {
	case <-w.ready:
		return true
	default:
		return false
	}
}

// parseSignal reads one OSC payload: a 7501 status report (nil otherwise;
// State "" for clear), and 1 for a notification (OSC 9, 99, 777;notify) or 2
// for OSC 9;4 progress. Reports with a non-empty ID are secondary per-job
// statuses tracked separately in termSignals.secondary.
func parseSignal(osc []byte) (*termStatus, int) {
	num, text, _ := strings.Cut(string(osc), ";")
	switch num {
	case "7501":
		state, id := "", ""
		if strings.HasPrefix(text, "{") {
			var doc struct {
				State string `json:"state"`
				ID    string `json:"id"`
			}
			if json.Unmarshal([]byte(text), &doc) == nil {
				state = doc.State
				id = doc.ID
			}
		} else {
			for _, f := range strings.Split(text, ":") {
				k, v, _ := strings.Cut(f, "=")
				switch k {
				case "state":
					state = v
				case "id":
					id = v
				}
			}
		}
		switch state {
		case "idle", "working", "blocked", "done":
			return &termStatus{ID: id, State: state}, 0
		case "clear":
			return &termStatus{ID: id}, 0
		}
	case "9":
		if ptyd.OSC9Progress(text) {
			return nil, 2
		}
		return nil, 1
	case "99":
		return nil, 1
	case "777":
		if strings.HasPrefix(text, "notify;") || text == "notify" {
			return nil, 1
		}
	}
	return nil, 0
}

// oscScanner finds OSC sequences (ESC ] … BEL or ST) in output that may split
// them anywhere. Only the first oscKeep bytes of a payload are kept.
type oscScanner struct {
	state byte // 0 ground, 1 after ESC, 2 in OSC, 3 ESC inside OSC
	buf   []byte
}

func (sc *oscScanner) feed(p []byte, dispatch func([]byte)) {
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch sc.state {
		case 0:
			j := bytes.IndexByte(p[i:], 0x1b)
			if j < 0 {
				return
			}
			i += j
			sc.state = 1
		case 1:
			if c == ']' {
				sc.state, sc.buf = 2, sc.buf[:0]
			} else if c != 0x1b {
				sc.state = 0
			}
		case 2:
			switch c {
			case 0x07:
				sc.state = 0
				dispatch(sc.buf)
			case 0x1b:
				sc.state = 3
			case 0x18, 0x1a: // CAN, SUB cancel the sequence
				sc.state = 0
			default:
				if len(sc.buf) < oscKeep {
					sc.buf = append(sc.buf, c)
				}
			}
		case 3:
			if c == '\\' {
				sc.state = 0
				dispatch(sc.buf)
			} else {
				// ESC ended the OSC unterminated and starts a new sequence.
				sc.state = 1
				i--
			}
		}
	}
}

// signalOwner identifies a foreground CLI process across pid reuse.
func signalOwner(pid int, start string) string {
	return strconv.Itoa(pid) + "/" + start
}
