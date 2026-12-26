package ptyd

import (
	"bytes"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unsafe"
)

// vt follows a terminal's output just far enough to know three things: the
// DEC private modes a reattaching view must restore, where the stream is at
// a safe boundary (not inside an escape sequence or a UTF-8 character), and
// the OSC strings ptyd consumes (0/2 titles, 7 working directory).
//
// Every checkpointEvery bytes it records a checkpoint at the next safe
// boundary with the modes in effect there; a replay starts at a checkpoint
// and is preceded by those modes, so it neither starts mid-sequence nor
// draws on the wrong screen.
type vt struct {
	state  int
	utf8   int // continuation bytes still expected
	modes  modeSet
	pos    int64 // stream offset after the last byte fed
	lastCP int64
	cps    []checkpoint
	// seqStart is where the currently open escape sequence or multi-byte
	// character started, and lastSeqEnd is where the last completed one
	// ended. While the stream is safe, every byte offset in
	// [lastSeqEnd, pos] is a ground single-byte boundary.
	seqStart   int64
	lastSeqEnd int64
	sizes      []Geometry // PTY dimensions at byte boundaries, retained with replay
	// modeChanges records every tracked-mode change with its stream offset,
	// so any replay offset has the exact modes in effect there.
	modeChanges []modePoint
	// modePoints records alternate-screen transitions with their stream
	// offset, so a search result can tell whether it was produced there.
	modePoints []modePoint

	csiPrivate bool
	csiInter   byte
	csiParams  []byte
	csiLong    bool
	osc        []byte
	oscLong    bool

	// Results of the last Feed, for the caller to take.
	title    string
	hasTitle bool
	titleEnd int64 // stream offset just after the title's sequence
	cwd      string
	marks    []oscMark // OSC 133 command boundaries, in stream order (blocks.go)
	lastCwd  string    // the latest OSC 7 directory of the whole stream
	// Generic agent status signals (docs/api.md v1.21): terminal notifications
	// (OSC 9/99/777 notify) and BEL. They are consumed as evidence only and
	// never written into the output stream.
	notifyText string
	hasNotify  bool
	hasBell    bool
}

type checkpoint struct {
	off   int64
	modes modeSet
}

const (
	vtGround = iota
	vtEsc
	vtEscInter
	vtCSI
	vtOSC
	vtOSCEsc
	vtString // DCS, SOS, PM, APC: skipped until ST
	vtStringEsc
)

const (
	checkpointEvery = 16 << 10
	maxCSIParams    = 64
	maxOSC          = maxTitle + 16
)

// trackedModes are the DEC private modes kept across reattach, alternate
// screens first so the rest apply to the right screen.
var trackedModes = [...]int{1049, 1047, 47, 1, 25, 1000, 1002, 1003, 1006, 2004,
	1004, 7, 1007, 1005, 1015, 1016, 2026, 66, 12}

// modeSet has bit i set when trackedModes[i] is on.
type modeSet uint32

// A fresh terminal shows the cursor (25), wraps lines (7) and blinks it (12,
// the page's cursorBlink); everything else starts off.
var defaultModes = modeBit(25) | modeBit(7) | modeBit(12)

// altModes are the DEC private modes that select an alternate screen. Only a
// change of this bit is recorded for search: full-screen programs toggle
// cursor visibility (25) on nearly every frame, and that history would grow
// without bound inside the replay window.
var altModes = modeBit(1049) | modeBit(1047) | modeBit(47)

func modeBit(mode int) modeSet {
	for i, m := range trackedModes {
		if m == mode {
			return 1 << i
		}
	}
	return 0
}

// Map lists every tracked mode, e.g. {"1049": true, "25": true, ...}.
func (m modeSet) Map() map[string]bool {
	out := make(map[string]bool, len(trackedModes))
	for i, mode := range trackedModes {
		out[strconv.Itoa(mode)] = m&(1<<i) != 0
	}
	return out
}

// Restore is the sequence that takes a freshly reset terminal to m.
func (m modeSet) Restore() []byte {
	var out []byte
	for i, mode := range trackedModes {
		bit := modeSet(1 << i)
		if m&bit == defaultModes&bit {
			continue
		}
		final := byte('l')
		if m&bit != 0 {
			final = 'h'
		}
		out = append(out, "\x1b[?"...)
		out = strconv.AppendInt(out, int64(mode), 10)
		out = append(out, final)
	}
	return out
}

func newVT() *vt {
	return &vt{
		modes: defaultModes,
		cps:   []checkpoint{{0, defaultModes}},
		sizes: []Geometry{{Cols: 80, Rows: 24}},
		modeChanges: []modePoint{
			{0, defaultModes},
		},
		modePoints: []modePoint{
			{0, defaultModes},
		},
	}
}

// Resize records the same boundary at which live clients receive a resize.
// Resizes that land on one output boundary replace each other: only the last
// one applies to the bytes that follow it, so the history stays bounded.
func (v *vt) Resize(cols, rows int) {
	g := Geometry{Offset: v.pos, Cols: cols, Rows: rows}
	if len(v.sizes) == 0 {
		v.sizes = append(v.sizes, g)
		return
	}
	last := len(v.sizes) - 1
	if v.sizes[last].Cols == cols && v.sizes[last].Rows == rows {
		return
	}
	if v.sizes[last].Offset == v.pos {
		v.sizes[last] = g
		return
	}
	v.sizes = append(v.sizes, g)
}

// GeometryFrom returns dimensions at off and the subsequent resize boundaries.
func (v *vt) GeometryFrom(off int64) (Geometry, []Geometry) {
	if len(v.sizes) == 0 {
		return Geometry{}, nil
	}
	i := 0
	for i+1 < len(v.sizes) && v.sizes[i+1].Offset <= off {
		i++
	}
	return v.sizes[i], append([]Geometry(nil), v.sizes[i+1:]...)
}

// Safe reports whether the stream is between sequences and characters.
func (v *vt) Safe() bool { return v.state == vtGround && v.utf8 == 0 }

// Feed scans the next output bytes.
func (v *vt) Feed(p []byte) {
	v.hasTitle, v.title, v.cwd, v.marks = false, "", "", v.marks[:0]
	v.hasNotify, v.notifyText, v.hasBell = false, "", false
	const (
		hiBits uint64 = 0x8080808080808080
		loBits uint64 = 0x0101010101010101
		escPat uint64 = 0x1b1b1b1b1b1b1b1b
		belPat uint64 = 0x0707070707070707
	)
	for i := 0; i < len(p); {
		if v.state == vtGround && v.utf8 == 0 {
			if rem := v.lastCP + checkpointEvery - v.pos; rem > 0 {
				s := p[i : i+int(min(int64(len(p)-i), rem))]
				j := 0
				if len(s) >= 16 {
					// Align to an 8-byte boundary before word-wise SWAR scanning
					// so every uint64 load is naturally aligned and checkptr-clean.
					if mis := int(uintptr(unsafe.Pointer(&s[0])) & 7); mis != 0 {
						align := 8 - mis
						for ; j < align; j++ {
							c := s[j]
							if c >= 0x80 || c == 0x1b || c == 0x07 {
								goto scalarTail
							}
						}
					}
					words := unsafe.Slice((*uint64)(unsafe.Pointer(&s[j])), (len(s)-j)/8)
					for _, w := range words {
						x1 := w ^ escPat
						x2 := w ^ belPat
						if (w|((x1-loBits)&^x1)|((x2-loBits)&^x2))&hiBits != 0 {
							break
						}
						j += 8
					}
				}
			scalarTail:
				for ; j < len(s); j++ {
					c := s[j]
					if c >= 0x80 || c == 0x1b || c == 0x07 {
						break
					}
				}
				if j > 0 {
					v.pos += int64(j)
					i += j
					if v.pos-v.lastCP >= checkpointEvery {
						v.cps = append(v.cps, checkpoint{v.pos, v.modes})
						v.lastCP = v.pos
					}
					if i == len(p) || j == len(s) {
						continue
					}
				}
			}
		}
		wasSafe := v.Safe()
		v.step(p[i])
		v.pos++
		i++
		if nowSafe := v.Safe(); nowSafe != wasSafe {
			if nowSafe {
				v.lastSeqEnd = v.pos
			} else {
				v.seqStart = v.pos - 1
			}
		}
		if v.pos-v.lastCP >= checkpointEvery && v.Safe() {
			v.cps = append(v.cps, checkpoint{v.pos, v.modes})
			v.lastCP = v.pos
		}
	}
}

// Prune forgets checkpoints before stream offset start.
func (v *vt) Prune(start int64) {
	k := 0
	for k+1 < len(v.sizes) && v.sizes[k+1].Offset <= start {
		k++
	}
	if k > 0 {
		v.sizes = append(v.sizes[:0], v.sizes[k:]...)
	}
	i := 0
	for i < len(v.cps) && v.cps[i].off < start {
		i++
	}
	if i > 0 {
		v.cps = append(v.cps[:0], v.cps[i:]...)
	}
	// Keep the last mode change before start: it still describes the modes at
	// the new replay boundary.
	m := 0
	for m+1 < len(v.modeChanges) && v.modeChanges[m+1].off <= start {
		m++
	}
	if m > 0 {
		v.modeChanges = append(v.modeChanges[:0], v.modeChanges[m:]...)
	}
	// Keep the last alternate-screen change before start for search results.
	j := 0
	for j+1 < len(v.modePoints) && v.modePoints[j+1].off <= start {
		j++
	}
	if j > 0 {
		v.modePoints = append(v.modePoints[:0], v.modePoints[j:]...)
	}
}

// setModes updates the tracked modes and records the change at stream offset
// off in modeChanges; alternate-screen transitions are also recorded in
// modePoints for search.
func (v *vt) setModes(modes modeSet, off int64) {
	if modes == v.modes {
		return
	}
	wasAlt := v.modes&altModes != 0
	v.modes = modes
	last := len(v.modeChanges) - 1
	if last >= 0 && v.modeChanges[last].off == off {
		v.modeChanges[last].modes = modes
	} else {
		v.modeChanges = append(v.modeChanges, modePoint{off, modes})
	}
	if (modes&altModes != 0) == wasAlt {
		return
	}
	last = len(v.modePoints) - 1
	if last >= 0 && v.modePoints[last].off == off {
		v.modePoints[last].modes = modes
		return
	}
	v.modePoints = append(v.modePoints, modePoint{off, modes})
}

// ReplayPoint is the oldest checkpoint at or after start. When none remains:
//   - while the stream is safe, every offset in [lastSeqEnd, pos] is a ground
//     single-byte boundary, so a replay starts at max(start, lastSeqEnd) with
//     the exact modes there;
//   - while an escape sequence or character is still open, a replay may only
//     start at a safe offset before its start (safeOff < seqStart); otherwise
//     the whole retained window is inside the open sequence and the current
//     position is returned as a fallback that callers withhold.
func (v *vt) ReplayPoint(start int64) checkpoint {
	for _, cp := range v.cps {
		if cp.off >= start {
			return cp
		}
	}
	if v.Safe() {
		if off := max(start, v.lastSeqEnd); off < v.pos {
			return checkpoint{off, v.modesAt(off)}
		}
		return checkpoint{v.pos, v.modes}
	}
	if safeOff := max(start, v.lastSeqEnd); safeOff < v.seqStart {
		return checkpoint{safeOff, v.modesAt(safeOff)}
	}
	return checkpoint{v.pos, v.modes}
}

// modesAt returns the exact tracked modes in effect at stream offset off.
func (v *vt) modesAt(off int64) modeSet {
	i := sort.Search(len(v.modeChanges), func(i int) bool { return v.modeChanges[i].off > off }) - 1
	if i < 0 {
		return defaultModes
	}
	return v.modeChanges[i].modes
}

func (v *vt) step(c byte) {
	switch v.state {
	case vtGround:
		switch {
		case c == 0x1b:
			v.utf8 = 0
			v.state = vtEsc
		case c == 0x07:
			// BEL is the portable completion/attention signal. Inside an OSC
			// it is that sequence's terminator, handled in vtOSC instead.
			v.hasBell = true
			v.utf8 = 0
		case c < 0x80:
			v.utf8 = 0
		case c < 0xc0: // continuation
			if v.utf8 > 0 {
				v.utf8--
			}
		case c < 0xe0:
			v.utf8 = 1
		case c < 0xf0:
			v.utf8 = 2
		case c < 0xf8:
			v.utf8 = 3
		default:
			v.utf8 = 0
		}
	case vtEsc:
		switch {
		case c == '[':
			v.state, v.csiPrivate, v.csiInter, v.csiParams, v.csiLong = vtCSI, false, 0, v.csiParams[:0], false
		case c == ']':
			v.state, v.osc, v.oscLong = vtOSC, v.osc[:0], false
		case c == 'P' || c == 'X' || c == '^' || c == '_':
			v.state = vtString
		case c == 'c': // RIS
			v.setModes(defaultModes, v.pos+1)
			v.state = vtGround
		case c >= 0x20 && c <= 0x2f:
			v.state = vtEscInter
		case c == 0x1b:
		default:
			v.state = vtGround
		}
	case vtEscInter:
		switch {
		case c >= 0x20 && c <= 0x2f:
		case c == 0x1b:
			v.state = vtEsc
		default:
			v.state = vtGround
		}
	case vtCSI:
		switch {
		case c >= 0x30 && c <= 0x3f:
			if c == '?' && len(v.csiParams) == 0 && !v.csiPrivate {
				v.csiPrivate = true
			} else if len(v.csiParams) < maxCSIParams {
				v.csiParams = append(v.csiParams, c)
			} else {
				v.csiLong = true
			}
		case c >= 0x20 && c <= 0x2f:
			v.csiInter = c
		case c >= 0x40 && c <= 0x7e:
			v.dispatchCSI(c)
			v.state = vtGround
		case c == 0x1b:
			v.state = vtEsc
		case c == 0x18 || c == 0x1a:
			v.state = vtGround
		}
	case vtOSC:
		switch {
		case c == 0x07:
			v.dispatchOSC()
			v.state = vtGround
		case c == 0x1b:
			v.state = vtOSCEsc
		case c == 0x18 || c == 0x1a:
			v.discardCommandOSC()
			v.state = vtGround
		case len(v.osc) < maxOSC:
			v.osc = append(v.osc, c)
		default:
			v.oscLong = true
		}
	case vtOSCEsc:
		if c == '\\' {
			v.dispatchOSC()
			v.state = vtGround
			return
		}
		v.discardCommandOSC()
		v.state = vtEsc
		v.step(c)
	case vtString:
		switch c {
		case 0x1b:
			v.state = vtStringEsc
		case 0x18, 0x1a:
			v.state = vtGround
		}
	case vtStringEsc:
		if c == '\\' {
			v.state = vtGround
			return
		}
		v.state = vtEsc
		v.step(c)
	}
}

var (
	osc133E        = []byte("133;E")
	osc133EPrefix  = []byte("133;E;")
	osc133StatePre = []byte("133;LoomCommandTextState;")
	osc9ProgPrefix = []byte("4;")
	osc777Notify   = []byte("notify")
	osc777NotifyP  = []byte("notify;")
)

func (v *vt) dispatchCSI(final byte) {
	if v.csiLong {
		return
	}
	modes := v.modes
	switch {
	case v.csiPrivate && v.csiInter == 0 && (final == 'h' || final == 'l'):
		n, hasDigit, bad := 0, false, false
		for i := 0; i <= len(v.csiParams); i++ {
			if i == len(v.csiParams) || v.csiParams[i] == ';' {
				if hasDigit && !bad {
					if bit := modeBit(n); bit != 0 {
						if final == 'h' {
							modes |= bit
						} else {
							modes &^= bit
						}
					}
				}
				n, hasDigit, bad = 0, false, false
				continue
			}
			c := v.csiParams[i]
			if c >= '0' && c <= '9' {
				hasDigit = true
				if n <= 10000 {
					n = n*10 + int(c-'0')
				}
			} else {
				bad = true
			}
		}
	case !v.csiPrivate && v.csiInter == '!' && final == 'p': // DECSTR
		modes = modes&^(modeBit(1)|modeBit(66)) | modeBit(25) | modeBit(7)
	}
	v.setModes(modes, v.pos+1)
}

// A discarded E must clear a previous pending command; a discarded source
// mark must clear its claim. Otherwise an incomplete new capture could
// inherit the previous E's complete state. The discarded text is not kept.
func (v *vt) discardCommandOSC() {
	if bytes.Equal(v.osc, osc133E) || bytes.HasPrefix(v.osc, osc133EPrefix) {
		v.marks = append(v.marks, oscMark{kind: 'E', off: v.pos + 1, cwd: v.lastCwd})
	} else if bytes.HasPrefix(v.osc, osc133StatePre) {
		v.marks = append(v.marks, oscMark{kind: 'S', off: v.pos + 1, cwd: v.lastCwd})
	}
}

func (v *vt) dispatchOSC() {
	if v.oscLong {
		v.discardCommandOSC()
		return
	}
	num := v.osc
	var text []byte
	if i := bytes.IndexByte(v.osc, ';'); i >= 0 {
		num, text = v.osc[:i], v.osc[i+1:]
	}
	switch string(num) {
	case "0", "2":
		if len(text) <= maxTitle {
			v.title, v.hasTitle, v.titleEnd = cleanTitle(string(text)), true, v.pos+1
		}
	case "7":
		if dir := osc7Path(string(text)); dir != "" {
			v.cwd, v.lastCwd = dir, dir
		}
	case "133":
		if m, ok := parseMark(string(text), v.pos+1, v.lastCwd); ok {
			v.marks = append(v.marks, m)
		}
	case "9":
		// OSC 9;4;<state>;<percent> is ConEmu's progress report (Claude Code,
		// cargo), not a notification.
		if (len(text) == 1 && text[0] == '4') || bytes.HasPrefix(text, osc9ProgPrefix) {
			return
		}
		v.hasNotify, v.notifyText = true, cleanTitle(string(text))
	case "99":
		v.hasNotify, v.notifyText = true, cleanTitle(string(text))
	case "777":
		// rxvt-unicode's notification form: 777;notify;<title>;<body>.
		if bytes.HasPrefix(text, osc777NotifyP) || bytes.Equal(text, osc777Notify) {
			v.hasNotify, v.notifyText = true, cleanTitle(string(text))
		}
	}
}

// OSC9Progress reports whether the text after "9;" is a progress report
// (9;4[;state[;percent]]) rather than an iTerm2-style notification.
func OSC9Progress(text string) bool {
	return text == "4" || strings.HasPrefix(text, "4;")
}

// osc7Path takes the directory out of OSC 7's file://host/path. The path
// is percent-decoded when it decodes (shells that do not encode it send it
// raw).
func osc7Path(s string) string {
	s = strings.TrimRight(s, "\x00")
	rest, ok := strings.CutPrefix(s, "file://")
	if !ok {
		return ""
	}
	i := strings.IndexByte(rest, '/')
	if i < 0 {
		return ""
	}
	dir := rest[i:]
	if d, err := url.PathUnescape(dir); err == nil {
		dir = d
	}
	if strings.ContainsFunc(dir, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return ""
	}
	return filepath.Clean(dir)
}
