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
	"context"
	"encoding/binary"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"loom/internal/procid"
	"loom/internal/ptyd"
)

const (
	// signalReplayWait bounds how long the first view waits for a new
	// reader to read the buffered output; it never delays later views.
	signalReplayWait = 150 * time.Millisecond
	// oscKeep is how much of an OSC payload is kept. 8 KiB accommodates JSON
	// 7501 reports carrying metadata/messages before falling back to prefix
	// recovery when very large base64 title/msg fields exceed the cap.
	oscKeep = 8 << 10
	// maxSecondaryStatuses bounds per-job secondary OSC 7501 reports kept per
	// terminal so a CLI that never clears old job IDs cannot grow unboundedly.
	maxSecondaryStatuses = 64
)

// termStatus is the CLI's own last report; State is "" when there is none or
// the CLI cleared it. ID is empty for the terminal's primary status and
// non-empty for a per-job secondary status.
type termStatus struct {
	ID         string
	State      string // idle | working | blocked | done
	At         time.Time
	Replayed   bool  // At is an estimate for buffered output, not the event time.
	DoneOffset int64 // one-based position of this turn's first done/idle report
}

// termSignals is what a terminal's output says. ok is false when no reader
// has read the terminal yet: ptyd's own fields apply then.
type termSignals struct {
	ok                bool
	final             bool // exit and a matching output-end have both arrived
	daemon            string
	status            termStatus
	secondary         map[string]termStatus // bounded to maxSecondaryStatuses; active secondary jobs by id
	secondaryWorkAt   time.Time             // cached newest At among working secondary jobs
	hasSecondaryWork  bool                  // cached whether any secondary job is working
	secondaryBlockAt  time.Time             // cached newest At among blocked secondary jobs
	hasSecondaryBlock bool                  // cached whether any secondary job is blocked
	notifyAt          time.Time             // newest OSC 9/99/777 notification, progress excluded
}

func (s *termSignals) recomputeSecondary() {
	var latestWork, latestBlock time.Time
	hasWork, hasBlock := false, false
	for _, st := range s.secondary {
		switch st.State {
		case "working":
			if !hasWork || st.At.After(latestWork) {
				latestWork = st.At
				hasWork = true
			}
		case "blocked":
			if !hasBlock || st.At.After(latestBlock) {
				latestBlock = st.At
				hasBlock = true
			}
		}
	}
	s.secondaryWorkAt = latestWork
	s.hasSecondaryWork = hasWork
	s.secondaryBlockAt = latestBlock
	s.hasSecondaryBlock = hasBlock
}

func (s *termSignals) clearSecondary() {
	s.secondary = nil
	s.secondaryWorkAt = time.Time{}
	s.hasSecondaryWork = false
	s.secondaryBlockAt = time.Time{}
	s.hasSecondaryBlock = false
}

func (s *termSignals) applyStatus(st termStatus, at time.Time) {
	st.At = at
	if st.ID == "" {
		if st.DoneOffset != 0 && s.status.DoneOffset != 0 {
			// Repeated done/idle reports stay on the first completion offset.
			// An idle redraw must not move a completion past a reset.
			st.DoneOffset = s.status.DoneOffset
			if st.State == "idle" {
				st.At = s.status.At
			}
		}
		s.status = st
		if st.State == "" {
			s.clearSecondary()
		}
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
		s.secondary[st.ID] = st
		s.recomputeSecondary()
	case "done", "idle", "":
		delete(s.secondary, st.ID)
		if len(s.secondary) == 0 {
			s.clearSecondary()
		} else {
			s.recomputeSecondary()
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

// snapshot returns a lock-free copy carrying the cached secondary summaries
// without cloning the secondary map.
func (s termSignals) snapshot() termSignals {
	out := s
	out.secondary = nil
	return out
}

// secondaryWorking reports whether any secondary OSC 7501 job (id != "") is
// currently working, along with the newest timestamp among working jobs.
func (s termSignals) secondaryWorking() (time.Time, bool) {
	if !s.ok {
		return time.Time{}, false
	}
	if s.hasSecondaryWork {
		return s.secondaryWorkAt, true
	}
	if len(s.secondary) == 0 {
		return time.Time{}, false
	}
	var latest time.Time
	found := false
	for _, st := range s.secondary {
		if st.State == "working" {
			if !found || st.At.After(latest) {
				latest = st.At
				found = true
			}
		}
	}
	return latest, found
}

// secondaryBlocked reports whether any secondary OSC 7501 job (id != "") is
// currently blocked, along with the newest timestamp among blocked jobs.
func (s termSignals) secondaryBlocked() (time.Time, bool) {
	if !s.ok {
		return time.Time{}, false
	}
	if s.hasSecondaryBlock {
		return s.secondaryBlockAt, true
	}
	if len(s.secondary) == 0 {
		return time.Time{}, false
	}
	var latest time.Time
	found := false
	for _, st := range s.secondary {
		if st.State == "blocked" {
			if !found || st.At.After(latest) {
				latest = st.At
				found = true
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
	daemon  string // ptyd process identity owning this stream's byte offsets
}

func (w *signalWatch) snapshotLocked() termSignals {
	out := w.signals.snapshot()
	out.daemon = w.daemon
	return out
}

func ptyDaemonIdentity(pid int) string {
	if pid <= 0 {
		return ""
	}
	if start := procid.Start(pid); start != "" {
		return strconv.Itoa(pid) + "/" + start
	}
	return strconv.Itoa(pid)
}

func ptyStreamIdentity(terminal, daemon string, pid int) string {
	if terminal == "" {
		return ""
	}
	if daemon == "" {
		daemon = ptyDaemonIdentity(pid)
	}
	if daemon == "" {
		return terminal
	}
	return terminal + "\x00" + daemon
}

type finalSignals struct {
	id, owner string
	signals   termSignals
}

// A completed stream is immutable. A detail read and the event poll must
// both see the same tail, regardless of which reader arrives first.
func (s *Server) finalSignalsLocked(id, owner string) termSignals {
	for i, last := range s.signalFinal {
		if last.id == id {
			if owner == "" || owner == last.owner {
				return last.signals
			}
			s.signalFinal = slices.Delete(s.signalFinal, i, i+1)
			break
		}
	}
	return termSignals{}
}

// A listing may see process exit either side of the reader's detach.
// An exited run must never start another reader or infer done from silence.
func (s *Server) completedSignals(id string) termSignals {
	s.signalMu.Lock()
	defer s.signalMu.Unlock()
	if w := s.signalWatch[id]; w != nil {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.signals.final {
			return w.snapshotLocked()
		}
		return termSignals{}
	}
	return s.finalSignalsLocked(id, "")
}

func (w *signalWatch) markReady() { w.readyOnce.Do(func() { close(w.ready) }) }

// terminalSignals returns what terminal id's output reported. owner names the
// CLI process now in the foreground (pid/start); a status reported for an
// earlier process is dropped when it changes. "" skips that check. wait lets
// the first call wait (bounded) for a new reader's replay; a caller holding a
// lock passes false and gets !ok until the replay is read.
func (s *Server) terminalSignals(id, owner string, wait bool) termSignals {
	return s.terminalSignalsContext(context.Background(), id, owner, wait)
}

func (s *Server) terminalSignalsContext(ctx context.Context, id, owner string, wait bool) termSignals {
	s.signalMu.Lock()
	w := s.signalWatch[id]
	if w == nil {
		if last := s.finalSignalsLocked(id, owner); last.final {
			s.signalMu.Unlock()
			return last
		}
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
		select {
		case <-w.ready:
		case <-ctx.Done():
			return termSignals{}
		case <-time.After(signalReplayWait):
			return termSignals{}
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	// During a gap the replacement snapshot still belongs to the previous
	// owner. Check it once it is published, just like the initial replay.
	if w.signals.ok && owner != "" && owner != w.owner {
		w.owner, w.signals = owner, termSignals{ok: true}
	}
	return w.snapshotLocked()
}

func (s *Server) dropSignals(id string, w *signalWatch) {
	s.signalMu.Lock()
	w.mu.Lock()
	if s.signalWatch[id] == w {
		delete(s.signalWatch, id)
		if w.signals.final {
			next := finalSignals{id, w.owner, w.snapshotLocked()}
			if len(s.signalFinal) >= defaultClosedCachedRuns {
				drop := len(s.signalFinal) - defaultClosedCachedRuns + 1
				kept := copy(s.signalFinal, s.signalFinal[drop:])
				clear(s.signalFinal[kept:])
				s.signalFinal = s.signalFinal[:kept]
			}
			s.signalFinal = append(s.signalFinal, next)
		}
	}
	if !w.signals.final {
		w.signals = termSignals{}
	}
	w.mu.Unlock()
	s.signalMu.Unlock()
	w.markReady()
}

// readSignals follows the terminal's stream until it ends (output completion,
// ptyd restart, Server close). The replay is history without timestamps:
// its last status is dated by the terminal's last output, and its newest
// notification by ptyd's notifyAt unless progress came after it.
func (s *Server) readSignals(id string, w *signalWatch) {
	defer s.dropSignals(id, w)
	stream, info, err := s.PTY.AttachWithContext(s.ctx, id, ptyd.AttachOptions{})
	if err != nil {
		return
	}
	defer stream.Close()
	daemon := ptyDaemonIdentity(stream.PID())
	w.mu.Lock()
	w.daemon = daemon
	w.mu.Unlock()
	w.follow(stream.NextInto, func() ptyd.Info {
		fresh, err := s.PTY.GetContext(s.ctx, id)
		if err != nil {
			return info
		}
		return fresh
	})
}

func (w *signalWatch) follow(next func([]byte) ([]byte, *ptyd.Event, error), current func() ptyd.Info) {
	var sc oscScanner
	bindingStart := int64(-1)
	var prefix int
	var end int64
	var outputEndSupported bool
	var exitOwner string
	signals := &w.signals
	var replay *termSignals
	var ignoreNotifyAt bool // progress or a timestamp from the previous binding
	var outputAt, notifyAt time.Time
	buf := make([]byte, 0, 64<<10)
	var statuses []termStatus
	for {
		data, ev, err := next(buf)
		if err != nil {
			return
		}
		if ev != nil {
			switch ev.Type {
			case "agent-released", "agent-attached":
				// A handoff preserves stream offsets, not partial OSCs, jobs
				// or the previous CLI's reports, even across a later replay.
				bindingStart = sc.pos
				sc.reset()
				sc.pos = bindingStart
				w.mu.Lock()
				*signals = termSignals{ok: replay == nil}
				w.mu.Unlock()
				if replay != nil {
					replay, ignoreNotifyAt = &termSignals{ok: true}, true
				}
				continue
			case "exit":
				if !outputEndSupported || ev.Code != nil && *ev.Code != 0 {
					return
				}
				// Keep the last published state visible while draining. A
				// delayed tail can still end in an output-error or a gap.
				if signals == &w.signals {
					w.mu.Lock()
					tail := w.signals.clone()
					exitOwner, signals = w.owner, &tail
					w.mu.Unlock()
				}
				continue
			case "output-end":
				if signals != &w.signals && outputEndSupported && prefix == 0 && sc.pos >= end && ev.End != nil && *ev.End == sc.pos {
					w.mu.Lock()
					if w.owner == exitOwner && signals.ok {
						w.signals = signals.snapshot()
						w.signals.final = true
					}
					w.mu.Unlock()
				}
				return
			case "output-error":
				return
			case "gap":
				outputEndSupported = false
				continue
			case "snapshot":
				outputEndSupported = ev.OutputEndSupported && ev.End != nil
				sc.reset()
				sc.pos, prefix, end = ev.Offset, ev.Prefix, ev.Offset
				if ev.End != nil {
					end = *ev.End
				}
				// A gap replaces even a partially read replay. A resume
				// continues the existing jobs and primary status.
				w.mu.Lock()
				if !ev.Resume {
					*signals = termSignals{}
				}
				if !signals.ok {
					replay, ignoreNotifyAt = &termSignals{ok: true}, bindingStart >= 0
				}
				w.mu.Unlock()
				if replay == nil && end > sc.pos {
					fresh := current()
					outputAt, notifyAt = fresh.OutputAt, fresh.NotifyAt
				}
			default:
				continue
			}
		}
		if prefix > 0 { // mode restore, not part of the stream offsets
			n := min(prefix, len(data))
			data, prefix = data[n:], prefix-n
		}
		statuses = statuses[:0]
		var note time.Time
		var setNote bool
		sc.feed(data, func(osc []byte) {
			if sc.start < bindingStart {
				return
			}
			st, hasStatus, notify := parseSignal(osc)
			if st.ID == "" && (st.State == "done" || st.State == "idle") {
				st.DoneOffset = sc.start + 1
			}
			// The refresh covers the entire frame, including live progress.
			if replay != nil && notify != 0 {
				ignoreNotifyAt = notify == 2
			}
			// A report that began in history can finish in a live frame.
			st.Replayed = sc.start < end
			if st.Replayed && replay != nil {
				if hasStatus {
					// Preserve stream order for bounded job eviction until
					// the daemon supplies the replay's display timestamp.
					replay.applyStatus(st, time.Unix(0, sc.start))
				}
				return
			}
			if hasStatus {
				statuses = append(statuses, st)
			}
			if notify == 1 {
				setNote = true
				if st.Replayed {
					note = notifyAt
				} else {
					note = time.Now()
				}
			} else if notify == 2 && st.Replayed {
				// Progress can finish one frame after the refresh that
				// provisionally picked up an old ptyd's NotifyAt.
				setNote, note = true, time.Time{}
			}
		})
		finished := replay != nil && sc.pos >= end
		if !finished && len(statuses) == 0 && !setNote {
			continue
		}

		now := time.Now()
		if finished {
			// Attach info may predate the buffered reports. Date history
			// before applying any live reports from the same frame.
			fresh := current()
			outputAt, notifyAt = fresh.OutputAt, fresh.NotifyAt
			if replay.status.Replayed {
				replay.status.At = outputAt
			}
			for id, st := range replay.secondary {
				st.At = outputAt
				replay.secondary[id] = st
			}
			replay.recomputeSecondary()
			if !ignoreNotifyAt {
				replay.notifyAt = notifyAt
			}
		}
		w.mu.Lock()
		if finished {
			*signals = *replay
			replay = nil
		}
		for _, st := range statuses {
			at := now
			if st.Replayed {
				at = outputAt
			}
			if signals != &w.signals && st.DoneOffset != 0 && signals.status.DoneOffset != 0 {
				// Exit-tail redraws must not redate a completion from before exit.
				at = signals.status.At
			}
			signals.applyStatus(st, at)
		}
		if setNote {
			signals.notifyAt = note
		}
		w.mu.Unlock()
		clear(statuses)
		if finished {
			w.markReady()
		}
	}
}

// parseSignal reads one OSC payload: a 7501 status report (hasStatus false
// otherwise; State "" for clear), and 1 for a notification (OSC 9, 99,
// 777;notify) or 2 for OSC 9;4 progress. Reports with a non-empty ID are
// secondary per-job statuses tracked separately in termSignals.secondary.
func parseSignal(osc []byte) (termStatus, bool, int) {
	var num, text []byte
	if semi := bytes.IndexByte(osc, ';'); semi >= 0 {
		num, text = osc[:semi], osc[semi+1:]
	} else {
		num = osc
	}
	switch string(num) {
	case "7501":
		truncated := len(osc) > oscKeep
		if len(text) > 0 && text[0] == '{' {
			if truncated {
				text = text[:oscKeep-len("7501;")]
			}
			var doc struct {
				State string `json:"state"`
				ID    string `json:"id"`
			}
			if json.Unmarshal(text, &doc) == nil {
				st, ok := mapProgramStatus(doc.ID, doc.State)
				return st, ok, 0
			}
			if truncated {
				if st, ok := parseTruncatedJSONStatus(text); ok {
					return st, true, 0
				}
			}
			return termStatus{}, false, 0
		}
		var stateBytes, idBytes []byte
		rest := text
		for {
			var field []byte
			if colon := bytes.IndexByte(rest, ':'); colon >= 0 {
				field, rest = rest[:colon], rest[colon+1:]
			} else {
				field, rest = rest, nil
			}
			k, v, _ := bytes.Cut(field, []byte("="))
			if truncated && rest == nil {
				// As for JSON, never promote a job with a partial ID
				// to the terminal's primary status.
				if string(k) == "id" {
					return termStatus{}, false, 0
				}
				break
			}
			switch string(k) {
			case "state":
				stateBytes = v
			case "id":
				idBytes = v
			}
			if rest == nil {
				break
			}
		}
		st, ok := mapProgramStatus(string(idBytes), string(stateBytes))
		return st, ok, 0
	case "9":
		if (len(text) == 1 && text[0] == '4') || (len(text) >= 2 && text[0] == '4' && text[1] == ';') {
			return termStatus{}, false, 2
		}
		return termStatus{}, false, 1
	case "99":
		return termStatus{}, false, 1
	case "777":
		if string(text) == "notify" || (len(text) >= 7 && string(text[:7]) == "notify;") {
			return termStatus{}, false, 1
		}
	}
	return termStatus{}, false, 0
}

func mapProgramStatus(id, rawState string) (termStatus, bool) {
	switch rawState {
	case "idle":
		return termStatus{ID: id, State: "idle"}, true
	case "working":
		return termStatus{ID: id, State: "working"}, true
	case "blocked":
		return termStatus{ID: id, State: "blocked"}, true
	case "done":
		return termStatus{ID: id, State: "done"}, true
	case "clear":
		return termStatus{ID: id}, true
	}
	return termStatus{}, false
}

type jsonLexStatus byte

const (
	jsonLexOK jsonLexStatus = iota
	jsonLexTruncated
	jsonLexError
)

const maxJSONSkipDepth = 64

// parseTruncatedJSONStatus recovers top-level "state" and "id" from a JSON
// OSC 7501 payload that was truncated at oscKeep. Any syntax error before EOF
// rejects the entire payload so malformed JSON is never misread.
func parseTruncatedJSONStatus(b []byte) (termStatus, bool) {
	i := skipJSONWS(b, 0)
	if i >= len(b) || b[i] != '{' {
		return termStatus{}, false
	}
	i = skipJSONWS(b, i+1)
	if i >= len(b) || b[i] == '}' {
		return termStatus{}, false
	}
	var rawState, id string
	for {
		key, next, st := readJSONString(b, i)
		if st == jsonLexError {
			return termStatus{}, false
		}
		if st == jsonLexTruncated {
			break
		}
		i = skipJSONWS(b, next)
		if i >= len(b) {
			if key == "state" || key == "id" {
				return termStatus{}, false
			}
			break
		}
		if b[i] != ':' {
			return termStatus{}, false
		}
		i = skipJSONWS(b, i+1)
		if i >= len(b) {
			if key == "state" || key == "id" {
				return termStatus{}, false
			}
			break
		}
		if key == "state" || key == "id" {
			if b[i] == '"' {
				val, vNext, vSt := readJSONString(b, i)
				if vSt != jsonLexOK {
					// Reject syntax errors and truncated state/id values so a
					// partial id never turns a secondary report into primary.
					return termStatus{}, false
				}
				if key == "state" {
					rawState = val
				} else {
					id = val
				}
				i = vNext
			} else if b[i] == 'n' {
				vNext, vSt := skipJSONLiteral(b, i, "null")
				if vSt != jsonLexOK {
					return termStatus{}, false
				}
				if key == "state" {
					rawState = ""
				} else {
					id = ""
				}
				i = vNext
			} else {
				return termStatus{}, false
			}
		} else {
			vNext, vSt := skipJSONValue(b, i, 0)
			if vSt == jsonLexError {
				return termStatus{}, false
			}
			if vSt == jsonLexTruncated {
				break
			}
			i = vNext
		}
		i = skipJSONWS(b, i)
		if i >= len(b) {
			break
		}
		if b[i] == ',' {
			i = skipJSONWS(b, i+1)
			if i >= len(b) {
				break
			}
			continue
		}
		if b[i] == '}' {
			i = skipJSONWS(b, i+1)
			if i < len(b) {
				return termStatus{}, false
			}
			break
		}
		return termStatus{}, false
	}
	return mapProgramStatus(id, rawState)
}

func skipJSONWS(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

func isJSONHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func skipJSONString(b []byte, i int) (int, bool, jsonLexStatus) {
	if i >= len(b) || b[i] != '"' {
		return i, false, jsonLexError
	}
	i++
	escaped := false
	for i < len(b) {
		c := b[i]
		if c < 0x20 {
			return i, escaped, jsonLexError
		}
		if c == '"' {
			return i + 1, escaped, jsonLexOK
		}
		if c == '\\' {
			escaped = true
			i++
			if i >= len(b) {
				return len(b), escaped, jsonLexTruncated
			}
			switch b[i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i++
			case 'u':
				for k := 1; k <= 4; k++ {
					if i+k >= len(b) {
						return len(b), escaped, jsonLexTruncated
					}
					if !isJSONHex(b[i+k]) {
						return i + k, escaped, jsonLexError
					}
				}
				i += 5
			default:
				return i, escaped, jsonLexError
			}
			continue
		}
		i++
	}
	return len(b), escaped, jsonLexTruncated
}

func readJSONString(b []byte, i int) (string, int, jsonLexStatus) {
	next, escaped, st := skipJSONString(b, i)
	if st != jsonLexOK {
		return "", next, st
	}
	if !escaped {
		return string(b[i+1 : next-1]), next, jsonLexOK
	}
	var s string
	if json.Unmarshal(b[i:next], &s) != nil {
		return "", i, jsonLexError
	}
	return s, next, jsonLexOK
}

func skipJSONLiteral(b []byte, i int, lit string) (int, jsonLexStatus) {
	for k := 0; k < len(lit); k++ {
		if i+k >= len(b) {
			return len(b), jsonLexTruncated
		}
		if b[i+k] != lit[k] {
			return i + k, jsonLexError
		}
	}
	return i + len(lit), jsonLexOK
}

func skipJSONNumber(b []byte, i int) (int, jsonLexStatus) {
	if i >= len(b) {
		return i, jsonLexTruncated
	}
	if b[i] == '-' {
		i++
		if i >= len(b) {
			return len(b), jsonLexTruncated
		}
	}
	if b[i] == '0' {
		i++
	} else if b[i] >= '1' && b[i] <= '9' {
		i++
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	} else {
		return i, jsonLexError
	}
	if i >= len(b) {
		return len(b), jsonLexTruncated
	}
	if b[i] == '.' {
		i++
		if i >= len(b) {
			return len(b), jsonLexTruncated
		}
		if b[i] < '0' || b[i] > '9' {
			return i, jsonLexError
		}
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
		if i >= len(b) {
			return len(b), jsonLexTruncated
		}
	}
	if b[i] == 'e' || b[i] == 'E' {
		i++
		if i >= len(b) {
			return len(b), jsonLexTruncated
		}
		if b[i] == '+' || b[i] == '-' {
			i++
			if i >= len(b) {
				return len(b), jsonLexTruncated
			}
		}
		if b[i] < '0' || b[i] > '9' {
			return i, jsonLexError
		}
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
		if i >= len(b) {
			return len(b), jsonLexTruncated
		}
	}
	return i, jsonLexOK
}

func skipJSONValue(b []byte, i, depth int) (int, jsonLexStatus) {
	i = skipJSONWS(b, i)
	if i >= len(b) {
		return len(b), jsonLexTruncated
	}
	switch b[i] {
	case '"':
		next, _, st := skipJSONString(b, i)
		return next, st
	case '{':
		if depth >= maxJSONSkipDepth {
			return i, jsonLexError
		}
		i = skipJSONWS(b, i+1)
		if i >= len(b) {
			return len(b), jsonLexTruncated
		}
		if b[i] == '}' {
			return i + 1, jsonLexOK
		}
		for {
			i = skipJSONWS(b, i)
			if i >= len(b) {
				return len(b), jsonLexTruncated
			}
			next, _, st := skipJSONString(b, i)
			if st != jsonLexOK {
				return next, st
			}
			i = skipJSONWS(b, next)
			if i >= len(b) {
				return len(b), jsonLexTruncated
			}
			if b[i] != ':' {
				return i, jsonLexError
			}
			next, st = skipJSONValue(b, i+1, depth+1)
			if st != jsonLexOK {
				return next, st
			}
			i = skipJSONWS(b, next)
			if i >= len(b) {
				return len(b), jsonLexTruncated
			}
			if b[i] == ',' {
				i++
				continue
			}
			if b[i] == '}' {
				return i + 1, jsonLexOK
			}
			return i, jsonLexError
		}
	case '[':
		if depth >= maxJSONSkipDepth {
			return i, jsonLexError
		}
		i = skipJSONWS(b, i+1)
		if i >= len(b) {
			return len(b), jsonLexTruncated
		}
		if b[i] == ']' {
			return i + 1, jsonLexOK
		}
		for {
			next, st := skipJSONValue(b, i, depth+1)
			if st != jsonLexOK {
				return next, st
			}
			i = skipJSONWS(b, next)
			if i >= len(b) {
				return len(b), jsonLexTruncated
			}
			if b[i] == ',' {
				i++
				continue
			}
			if b[i] == ']' {
				return i + 1, jsonLexOK
			}
			return i, jsonLexError
		}
	case 't':
		return skipJSONLiteral(b, i, "true")
	case 'f':
		return skipJSONLiteral(b, i, "false")
	case 'n':
		return skipJSONLiteral(b, i, "null")
	default:
		if b[i] == '-' || (b[i] >= '0' && b[i] <= '9') {
			return skipJSONNumber(b, i)
		}
		return i, jsonLexError
	}
}

// oscScanner finds OSC sequences (ESC ] … BEL or ST) in output that may split
// them anywhere. Keep one byte past oscKeep to distinguish a full payload
// from a truncated prefix.
type oscScanner struct {
	pos, start int64 // next stream offset and the opening ESC of the current OSC
	state      byte  // 0 ground, 1 after ESC, 2 in OSC, 3 ESC inside OSC
	buf        []byte
}

func (sc *oscScanner) reset() {
	*sc = oscScanner{buf: sc.buf[:0]}
}

func (sc *oscScanner) feed(p []byte, dispatch func([]byte)) {
	base := sc.pos
	sc.pos += int64(len(p))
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
				sc.start = base + int64(i) - 1
				sc.state, sc.buf = 2, sc.buf[:0]
			} else if c != 0x1b {
				sc.state = 0
			}
		case 2:
			start := i
			for i < len(p) {
				for i+8 <= len(p) {
					w := binary.LittleEndian.Uint64(p[i:])
					if (w-0x2020202020202020)&^w&0x8080808080808080 != 0 {
						break
					}
					i += 8
				}
				for i < len(p) {
					b := p[i]
					if b == 0x07 || b == 0x1b || b == 0x18 || b == 0x1a {
						goto endOSC
					}
					i++
					if b < 0x20 && i+8 <= len(p) {
						break
					}
				}
			}
		endOSC:
			if n := i - start; n > 0 && len(sc.buf) < oscKeep+1 {
				if rem := oscKeep + 1 - len(sc.buf); n > rem {
					n = rem
				}
				sc.buf = append(sc.buf, p[start:start+n]...)
			}
			if i >= len(p) {
				return
			}
			switch p[i] {
			case 0x07:
				sc.state = 0
				dispatch(sc.buf)
			case 0x1b:
				sc.state = 3
			case 0x18, 0x1a: // CAN, SUB cancel the sequence
				sc.state = 0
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
