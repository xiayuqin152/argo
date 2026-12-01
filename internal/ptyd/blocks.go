package ptyd

import (
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Command blocks (docs/api.md v1.22 item 5). The shell integration reports
// the prompt (OSC 133;A), the command line (OSC 133;E;<text>, Loom's own:
// the shells' hooks know it, the output does not), the start of the
// command's output (OSC 133;C) and its end with the exit status
// (OSC 133;D;<code>). ptyd turns these into one record per command with
// stream offsets, so a view can place its marks exactly where they happened,
// both live and in a replay.
//
// The marks come from the terminal's output, which any program can write:
// a block is untrusted evidence. Views and opt-in failure feedback may quote
// it; consumers must never execute the reported command. Command text has no
// control characters and is at most maxBlockCommand bytes.

// Block is one command (or the prompt waiting for the next one).
type Block struct {
	Seq     int64  `json:"seq"`               // 1, 2, … per terminal; a block keeps its seq through its states
	State   string `json:"state"`             // "prompt", "running" or "done"
	Prompt  int64  `json:"prompt,omitempty"`  // stream offset just after OSC 133;A (0: the shell sent none)
	Start   int64  `json:"start,omitempty"`   // … after OSC 133;C, where the command's output begins
	End     int64  `json:"end,omitempty"`     // … after OSC 133;D
	Exit    *int   `json:"exit,omitempty"`    // the exit status OSC 133;D reported
	Command string `json:"command,omitempty"` // the command line, when the shell reported it
	// Empty means unknown (old shell hooks/ptyd); complete attests only to
	// lossless capture of the shell's report, never to its trustworthiness.
	CommandTextState string     `json:"commandTextState,omitempty"` // complete, normalized or truncated
	CWD              string     `json:"cwd,omitempty"`              // the shell's directory (OSC 7) when the command started
	Started          *time.Time `json:"started,omitempty"`          // when ptyd saw OSC 133;C
	Duration         *int64     `json:"durationMs,omitempty"`       // C to D, as seen by ptyd
}

const (
	maxBlocks       = 2000 // records kept per terminal, besides pruning with the replay buffer
	maxBlockCommand = 2048 // bytes of command text kept

	snapshotBlocks    = 1000      // blocks at most in a snapshot
	snapshotTextBytes = 256 << 10 // their command and cwd text at most
)

// oscMark is one OSC 133 sequence: its letter, its argument, the stream
// offset just after it and the shell's directory (OSC 7) at that point.
type oscMark struct {
	kind byte
	arg  string
	off  int64
	cwd  string
}

// parseMark reads the text of an OSC 133 sequence ("A", "C", "D;0", "E;ls").
func parseMark(text string, off int64, cwd string) (oscMark, bool) {
	// Optional companion to E, emitted by our hooks after their capture.
	// Old parsers ignore this named mark without changing E's command text.
	if arg, ok := strings.CutPrefix(text, "LoomCommandTextState;"); ok {
		return oscMark{'S', arg, off, cwd}, true
	}
	if text == "" {
		return oscMark{}, false
	}
	kind, arg := text[0], ""
	if len(text) > 1 {
		if text[1] != ';' {
			return oscMark{}, false
		}
		arg = text[2:]
	}
	switch kind {
	case 'A', 'C', 'D', 'E':
		return oscMark{kind, arg, off, cwd}, true
	}
	return oscMark{}, false // B and anything else carry nothing ptyd uses
}

// blockLog is a terminal's command blocks, oldest first; guarded by
// terminal.mu.
type blockLog struct {
	backing      []Block
	list         []Block
	seq          int64
	command      string // OSC 133;E text waiting for the next C
	captureState string // losses observed by ptyd for that E
	sourceState  string // optional shell capture report following that E
}

func (l *blockLog) drop(n int) {
	if n <= 0 {
		return
	}
	if n >= len(l.list) {
		clear(l.list)
		l.list = l.list[:0]
		return
	}
	clear(l.list[:n])
	l.list = l.list[n:]
}

func (l *blockLog) appendBlock(b Block) *Block {
	if len(l.list) == cap(l.list) {
		n := len(l.list)
		if n <= cap(l.backing)*2/3 && cap(l.backing) > n {
			off := cap(l.backing) - cap(l.list)
			l.backing = l.backing[:cap(l.backing)]
			copy(l.backing, l.list)
			clear(l.backing[max(n, off):])
			l.list = l.backing[:n]
			l.list = append(l.list, b)
			return &l.list[len(l.list)-1]
		}
		if cap(l.list) < cap(l.backing) {
			next := make([]Block, n+1, n+n/2+1)
			copy(next, l.list)
			next[n] = b
			l.backing = next[:cap(next)]
			l.list = next
			return &l.list[n]
		}
		l.list = append(l.list, b)
		l.backing = l.list[:cap(l.list)]
		return &l.list[len(l.list)-1]
	}
	l.list = append(l.list, b)
	return &l.list[len(l.list)-1]
}

func (l *blockLog) commandTextState() string {
	switch {
	case l.captureState == "truncated" || l.sourceState == "truncated":
		return "truncated"
	case l.captureState == "normalized" || l.sourceState == "normalized":
		return "normalized"
	case l.captureState == "complete" && l.sourceState == "complete":
		return "complete"
	default:
		return "" // no source provenance: never infer completeness from length
	}
}

// apply takes one mark and returns the blocks it changed (copies), in order.
func (l *blockLog) apply(m oscMark, now time.Time) []Block {
	var changed []Block
	last := func() *Block {
		if len(l.list) == 0 {
			return nil
		}
		return &l.list[len(l.list)-1]
	}
	switch m.kind {
	case 'E':
		l.command, l.captureState = cleanCommand(m.arg)
		l.sourceState = ""
	case 'S':
		l.sourceState = m.arg
	case 'A':
		b := last()
		if b != nil && b.State == "running" {
			// A new prompt without D: the shell lost track (exec, a crash in
			// a hook). The command is over; its status is unknown.
			b.State, b.End = "done", m.off
			changed = append(changed, b.copy())
		}
		if b != nil && b.State == "prompt" {
			// An empty line, Ctrl+C at the prompt: the same block, now at
			// the newest prompt.
			b.Prompt = m.off
		} else {
			l.seq++
			b = l.appendBlock(Block{Seq: l.seq, State: "prompt", Prompt: m.off})
		}
		l.command, l.captureState, l.sourceState = "", "", ""
		changed = append(changed, b.copy())
	case 'C':
		b := last()
		switch {
		case b != nil && b.State == "running":
			return nil // a repeated C belongs to the running command
		case b == nil || b.State == "done":
			// Output with no prompt mark before it (a shell integration of
			// its own that only sends C and D).
			l.seq++
			b = l.appendBlock(Block{Seq: l.seq})
		}
		at := now.UTC()
		b.State, b.Start, b.Started, b.CWD, b.Command = "running", m.off, &at, m.cwd, l.command
		b.CommandTextState = l.commandTextState()
		l.command, l.captureState, l.sourceState = "", "", ""
		changed = append(changed, b.copy())
	case 'D':
		b := last()
		if b == nil || b.State != "running" {
			return nil // bash reports D at every prompt, also after an empty line
		}
		b.State, b.End = "done", m.off
		if code, err := strconv.Atoi(strings.TrimSpace(m.arg)); err == nil && code >= 0 && code <= 255 {
			b.Exit = &code
		}
		if b.Started != nil {
			ms := max(0, now.Sub(*b.Started).Milliseconds())
			b.Duration = &ms
		}
		changed = append(changed, b.copy())
	}
	if len(l.list) > maxBlocks {
		l.drop(len(l.list) - maxBlocks)
	}
	return changed
}

// prune forgets the blocks that ended before stream offset start (their
// output is no longer in the replay buffer); the newest block stays.
func (l *blockLog) prune(start int64) {
	i := 0
	for i < len(l.list)-1 && l.list[i].last() < start {
		i++
	}
	if i > 0 {
		l.drop(i)
	}
}

type blockMeta struct {
	exit     int
	started  time.Time
	duration int64
}

// since lists copies of the blocks that reach offset start or later, oldest
// first: the newest snapshotBlocks of them, and only as many as keep their
// command and cwd text within snapshotTextBytes, so a snapshot stays far
// below MaxFrame even when every character needs JSON escaping (both come
// from terminal output: a program can report a 4 KiB cwd for every block).
func (l *blockLog) since(start int64) []Block {
	n, text := 0, 0
	i := len(l.list)
	for i > 0 && n < snapshotBlocks {
		b := &l.list[i-1]
		if b.last() < start && b.State == "done" {
			break
		}
		if text += len(b.Command) + len(b.CWD); text > snapshotTextBytes {
			break
		}
		i--
		n++
	}
	if n == 0 {
		return nil
	}
	out := make([]Block, n)
	var meta []blockMeta
	src := l.list[i:]
	for j := range src {
		b := &src[j]
		c := *b
		if b.Exit != nil || b.Started != nil || b.Duration != nil {
			if meta == nil {
				meta = make([]blockMeta, n)
			}
			m := &meta[j]
			if b.Exit != nil {
				m.exit = *b.Exit
				c.Exit = &m.exit
			}
			if b.Started != nil {
				m.started = *b.Started
				c.Started = &m.started
			}
			if b.Duration != nil {
				m.duration = *b.Duration
				c.Duration = &m.duration
			}
		}
		out[j] = c
	}
	return out
}

// last is the block's latest offset.
func (b *Block) last() int64 { return max(b.Prompt, b.Start, b.End) }

func (b *Block) copy() Block {
	c := *b
	if b.Exit != nil {
		v := *b.Exit
		c.Exit = &v
	}
	if b.Started != nil {
		v := *b.Started
		c.Started = &v
	}
	if b.Duration != nil {
		v := *b.Duration
		c.Duration = &v
	}
	return c
}

// cleanCommand makes reported command text safe to show and to quote: valid
// UTF-8, control characters as spaces, at most maxBlockCommand bytes. Record
// losses where they happen; a short UTF-8 prefix can still be truncated.
func cleanCommand(s string) (string, string) {
	original := s
	s = strings.ToValidUTF8(s, "�")
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	state := "complete"
	if s != original {
		state = "normalized"
	}
	if len(s) > maxBlockCommand {
		cut := maxBlockCommand
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut]
		state = "truncated"
	}
	return s, state
}

func isASCIISpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\v' || c == '\f' || c == '\r'
}

// commandWord is the first word a shell command starts with, skipping leading
// VAR=value assignments. It is metadata only: the command text is untrusted
// terminal output and is never executed by ptyd.
func commandWord(command string) string {
	i, n := 0, len(command)
	for i < n {
		for i < n {
			c := command[i]
			if c < utf8.RuneSelf {
				if !isASCIISpace(c) {
					break
				}
				i++
				continue
			}
			r, size := utf8.DecodeRuneInString(command[i:])
			if !unicode.IsSpace(r) {
				break
			}
			i += size
		}
		if i >= n {
			return ""
		}
		start := i
		for i < n {
			c := command[i]
			if c < utf8.RuneSelf {
				if isASCIISpace(c) {
					break
				}
				i++
				continue
			}
			r, size := utf8.DecodeRuneInString(command[i:])
			if unicode.IsSpace(r) {
				break
			}
			i += size
		}
		f := command[start:i]
		if eq := strings.IndexByte(f, '='); eq > 0 {
			ok := true
			for k := 0; k < eq; k++ {
				c := f[k]
				if !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
					ok = false
					break
				}
			}
			if ok {
				continue
			}
		}
		if len(f) > 256 {
			return ""
		}
		return f
	}
	return ""
}

// applyMarksLocked turns the marks of the last Feed into block updates,
// each queued to the attached clients at the offset where it happened.
func (t *terminal) applyMarksLocked(marks []oscMark) []Event {
	return t.applyMarksAtLocked(marks, time.Now())
}

func (t *terminal) applyMarksAtLocked(marks []oscMark, now time.Time) []Event {
	var failures []Event
	if len(marks) == 0 {
		return nil
	}
	for _, m := range marks {
		for _, b := range t.blocks.apply(m, now) {
			if b.State == "running" && b.Command != "" {
				if w := commandWord(b.Command); w != "" {
					t.lastCommand = w
				}
			}
			t.queueAtLocked(m.off, Event{Type: "block", Block: &b})
			if b.State == "done" && b.Exit != nil && *b.Exit != 0 {
				info := t.infoLocked()
				start := max(b.Start, t.replay.Start(), b.End-(64<<10))
				output := t.replay.ReadAt(start, int(b.End-start))
				output = output[leadingUTF8Continuations(output):]
				failures = append(failures, Event{Type: "command_failed", ID: info.ID, Terminal: &info, Block: &b, Output: string(output)})
			}
		}
	}
	return failures
}
