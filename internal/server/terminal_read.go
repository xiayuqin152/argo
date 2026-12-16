package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"loom/internal/agent/handoff"
	"loom/internal/agent/model"
	"loom/internal/control"
	"loom/internal/ptyd"
	"loom/internal/redact"
)

// FT107-01: an Agent (a lead, mostly) reads and waits on the other terminals
// of its workspace — `loomd terminal list|read|wait`. Everything here is
// read-only: the screen comes from ptyd's existing screen op, the recent
// output from an attach that never writes, and no method sends input. A
// caller only sees the terminals of its verified workspace (run, terminal or
// recorded task team), and every text that leaves goes through redact.Text first.

const (
	// readDefaultLines and readMaxLines bound `terminal read`.
	readDefaultLines = 200
	readMaxLines     = 2000
	// readMaxBytes bounds the text of one answer; the newest part is kept.
	readMaxBytes = 256 << 10
	// waitDefault is under the 2-minute default of the Agent CLIs' shell
	// tool, so a plain `loomd terminal wait` is never killed by it.
	waitDefault = 100 * time.Second
	waitMax     = 30 * time.Minute
	waitPoll    = 500 * time.Millisecond
	// waitMaxPattern bounds a --for text: regular expression.
	waitMaxPattern = 1024
	// replayWait bounds reading one terminal's buffered output.
	replayWait = 5 * time.Second
	// maxPendingEscape is how far back an unterminated escape sequence at
	// the end of the output is looked for (OSC titles and links are long).
	maxPendingEscape = 4096
	// maxPendingLine bounds the unfinished output a mark stays before: a
	// program that never ends its line still moves the mark on.
	maxPendingLine = 64 << 10
	// maxPendingBlock bounds how long an unended private key block holds the
	// mark: a key is a few KiB.
	maxPendingBlock = 8 << 10
	// waitContext is how much of the lines a text wait already looked at
	// goes with the next look, for a pattern over several lines.
	waitContext = 8 << 10
)

// errNoTerminal is the answer for an unknown id and for another workspace's
// terminal alike, so a caller cannot probe which ids exist elsewhere.
func errNoTerminal(id string) error {
	return &control.Error{Msg: fmt.Sprintf("拒绝访问：没有终端 %s，或它不在调用方所在的工作区", model.OneLine(id)), Code: control.CodeFailed}
}

// RegisterTerminalReadControl adds terminal.list, terminal.read and
// terminal.wait to the control socket.
func (s *Server) RegisterTerminalReadControl(c *control.Server) {
	c.Handle("terminal.list", func(ctx context.Context, req control.Request) (any, error) {
		return s.terminalReadList(ctx, req)
	})
	c.Handle("terminal.read", func(ctx context.Context, req control.Request) (any, error) {
		var p TerminalReadParams
		if err := decodeControl(req, &p); err != nil {
			return nil, err
		}
		return s.terminalRead(ctx, req, p)
	})
	c.Handle("terminal.wait", func(ctx context.Context, req control.Request) (any, error) {
		var p TerminalWaitParams
		if err := decodeControl(req, &p); err != nil {
			return nil, err
		}
		return s.terminalWait(ctx, req, p)
	})
}

func decodeControl(req control.Request, v any) error {
	if len(req.Params) == 0 {
		return nil
	}
	if err := json.Unmarshal(req.Params, v); err != nil {
		return &control.Error{Msg: "参数无效：" + err.Error(), Code: control.CodeUsage}
	}
	return nil
}

func readUsage(format string, args ...any) error {
	return &control.Error{Msg: fmt.Sprintf(format, args...), Code: control.CodeUsage}
}

// callerWorkspace is the workspace the caller's run, terminal or task team is bound to
// (CallerWorkspace, the rule loomd browser and loomd index use; the control
// gate has already checked that the claims belong to the calling process).
// A caller with none of these identities has no workspace to read in.
func (s *Server) callerWorkspace(ctx context.Context, req control.Request) (string, error) {
	if req.Run == "" && req.Terminal == "" && req.TaskRun == "" {
		return "", &control.Error{Msg: "拒绝访问：读取终端需要可信的 LOOM_TERMINAL_ID / LOOM_RUN_ID 或后台任务所属团队。执行命令请用原生 shell 工具；读取任务输出用 argo task read <id>，不要新建终端重试", Code: control.CodeFailed}
	}
	ws, err := s.CallerWorkspace(ctx, control.Caller{Run: req.Run, Terminal: req.Terminal, TaskRun: req.TaskRun}, "")
	if err != nil {
		return "", &control.Error{Msg: "拒绝访问：" + err.Error(), Code: control.CodeFailed, Err: err}
	}
	return ws, nil
}

// readableTerminal is terminal id when it is in the caller's workspace.
func (s *Server) readableTerminal(ctx context.Context, req control.Request, id string) (ptyd.Info, error) {
	if id == "" {
		return ptyd.Info{}, readUsage("需要终端 id（argo terminal list 列出）")
	}
	ws, err := s.callerWorkspace(ctx, req)
	if err != nil {
		return ptyd.Info{}, err
	}
	info, err := s.PTY.GetContext(ctx, id)
	if ctx.Err() != nil {
		return ptyd.Info{}, ctx.Err()
	}
	if err == nil {
		info = s.resolveExternalTerminal(info, ws)
	}
	if err != nil || info.WS != ws {
		return ptyd.Info{}, errNoTerminal(id)
	}
	return info, nil
}

// TerminalReadRow is one terminal of `loomd terminal list`.
type TerminalReadRow struct {
	ID       string           `json:"id"`
	Title    string           `json:"title"`
	CLI      string           `json:"cli,omitempty"` // the Agent's profile or the recognised CLI; empty for a shell
	Status   string           `json:"status"`
	CWD      string           `json:"cwd"`
	Alive    bool             `json:"alive"`
	ExitCode *int             `json:"exitCode,omitempty"`
	Creator  *terminalCreator `json:"creator,omitempty"`
	Self     bool             `json:"self,omitempty"` // the caller's own terminal
}

// TerminalReadList is the answer of terminal.list.
type TerminalReadList struct {
	WS        string            `json:"ws"`
	Terminals []TerminalReadRow `json:"terminals"`
}

func (s *Server) terminalReadList(ctx context.Context, req control.Request) (TerminalReadList, error) {
	ws, err := s.callerWorkspace(ctx, req)
	if err != nil {
		return TerminalReadList{}, err
	}
	list, pid, err := s.PTY.ListWithPIDContext(ctx)
	if err != nil {
		return TerminalReadList{}, err
	}
	out := TerminalReadList{WS: ws, Terminals: []TerminalReadRow{}}
	cache := newSetupSummaryCache()
	matcher := s.terminalListMatcher(list)
	wait := time.Now().Add(listLoadWait)
	for _, info := range list {
		if err := ctx.Err(); err != nil {
			return TerminalReadList{}, err
		}
		info = matcher.resolve(info, ws)
		if info.WS != ws {
			continue
		}
		v := s.terminalViewBase(ctx, info, pid, cache, wait)
		if err := ctx.Err(); err != nil {
			return TerminalReadList{}, err
		}
		state, _, _ := terminalIdle(v)
		row := TerminalReadRow{ID: v.ID, Title: redact.Text(v.Title), Status: state, CWD: v.CwdNow, Alive: v.Alive, ExitCode: v.ExitCode, Creator: v.Creator, Self: v.ID == req.Terminal}
		switch {
		case v.Agent != nil:
			row.CLI = v.Agent.Profile
		case v.Unmanaged != nil:
			row.CLI = firstText(v.Unmanaged.Name, v.Unmanaged.Engine)
		}
		out.Terminals = append(out.Terminals, row)
	}
	return out, nil
}

// terminalIdle is the terminal's status word and whether it is idle: an
// Agent waits for the user or finished its turn (or ended), by the Agent
// state machine — never by guessing from the screen. agent is false for a
// terminal with no Agent in it, where idle has no meaning.
func terminalIdle(v terminalView) (state string, idle, agent bool) {
	switch {
	case !v.Alive:
		return "exited", false, v.Agent != nil || v.Unmanaged != nil
	case v.Agent != nil:
		st := v.Agent.Status
		return string(st), st == model.Waiting || st == model.Done || st.Ended(), true
	case v.Unmanaged != nil:
		st := firstText(v.Unmanaged.State, "unknown")
		return st, st == "waiting" || st == "done", true
	}
	return "running", false, false
}

// TerminalReadParams asks for a terminal's text. Screen reads what it shows
// now; otherwise the recent output (scrollback included), after Since when
// given (the Mark of an earlier answer).
type TerminalReadParams struct {
	ID     string `json:"id"`
	Lines  int    `json:"lines,omitempty"`
	Screen bool   `json:"screen,omitempty"`
	Since  *int64 `json:"since,omitempty"`
}

// TerminalReadText is the answer of terminal.read.
type TerminalReadText struct {
	ID    string `json:"id"`
	Text  string `json:"text"`
	Lines int    `json:"lines"`
	// Truncated: older lines were left out (--lines or the size bound).
	Truncated bool `json:"truncated,omitempty"`
	// Mark is where this read ended in the output stream; pass it as since
	// to get only what came after. Not set for a screen read.
	Mark *int64 `json:"mark,omitempty"`
	// Gap: part of the output after since already left ptyd's buffer.
	Gap bool `json:"gap,omitempty"`
}

func (s *Server) terminalRead(ctx context.Context, req control.Request, p TerminalReadParams) (TerminalReadText, error) {
	n := p.Lines
	switch {
	case n == 0:
		n = readDefaultLines
	case n < 0 || n > readMaxLines:
		return TerminalReadText{}, readUsage("--lines 必须在 1 到 %d 之间", readMaxLines)
	}
	if p.Screen && p.Since != nil {
		return TerminalReadText{}, readUsage("--screen 读的是当前屏幕，不能和 --since 一起用")
	}
	info, err := s.readableTerminal(ctx, req, p.ID)
	if err != nil {
		return TerminalReadText{}, err
	}
	out := TerminalReadText{ID: info.ID}
	var text string
	if p.Screen {
		sc, err := s.PTY.ScreenContext(ctx, info.ID)
		if err != nil {
			return out, err
		}
		for i := range sc.Lines {
			sc.Lines[i] = strings.TrimRight(sc.Lines[i], " ")
		}
		// Mask the whole screen before keeping its tail: a cut would hide the
		// start of a secret (a PEM header) from the rules.
		text = redact.Text(strings.TrimRight(strings.Join(sc.Lines, "\n"), "\n"))
	} else {
		r, _, err := s.readReplay(ctx, info.ID, p.Since, true)
		if err != nil {
			return out, err
		}
		text, out.Mark, out.Gap = r.text(), &r.mark, p.Since != nil && r.from > *p.Since
	}
	out.Text, out.Lines, out.Truncated = lastLines(text, n, readMaxBytes)
	return out, nil
}

// lastLines keeps the last n lines of text, within max bytes.
func lastLines(text string, n, max int) (string, int, bool) {
	if text == "" {
		return "", 0, false
	}
	if n <= 0 {
		return "", 0, true
	}
	end := len(text)
	start := len(text)
	count := 0
	for count < n {
		nl := strings.LastIndexByte(text[:end], '\n')
		lineStart := nl + 1
		if len(text)-lineStart+1 > max {
			return text[start:], count, true
		}
		start = lineStart
		count++
		if nl < 0 {
			return text[start:], count, false
		}
		end = nl
	}
	return text[start:], count, true
}

// replay is a terminal's buffered output from offset from. The output up to
// mark is done; raw goes on with the line the program is still writing.
type replay struct {
	raw        []byte
	from, mark int64
}

// newReplay is the replay of raw read from offset from. While the terminal
// is open (more output may come) the mark stays before the unfinished last
// line, or an unended private key block (BG223-01; a lone BEGIN line is
// none, BG263-01): the next --since read masks that text whole, where a mark
// inside it would leave each half of a secret too short for the rules. A
// block holds the mark for maxPendingBlock, a line for maxPendingLine.
func newReplay(from int64, raw []byte, open bool) replay {
	raw = raw[:completePrefix(raw)]
	n := len(raw)
	if open {
		n = bytes.LastIndexByte(raw, '\n') + 1
		if p := redact.OpenBlock(raw); p >= 0 {
			if m := bytes.LastIndexByte(raw[:p], '\n') + 1; len(raw)-m <= maxPendingBlock {
				n = m
			}
		}
		if len(raw)-n > maxPendingLine {
			n = len(raw)
		}
	}
	return replay{raw: raw, from: from, mark: from + int64(n)}
}

// done is the output up to mark; pending what follows it.
func (r replay) done() []byte    { return r.raw[:r.mark-r.from] }
func (r replay) pending() []byte { return r.raw[r.mark-r.from:] }

// text is the output up to mark as plain text (escape sequences removed,
// redraws collapsed), not yet masked.
func (r replay) text() string { return handoff.TerminalTail(r.done(), math.MaxInt) }

// readReplay reads terminal id's buffered output — after since when it is
// still buffered, else all of it — up to the end ptyd reported when the
// stream opened. The attach never writes and asks for no repaint (no flow
// control). The end is moved back before a character or escape sequence the
// program is still writing. holdPending keeps the mark as newReplay says
// while the attached terminal is alive; false includes an unfinished line
// for handoff. The returned Info belongs to this attach, after any earlier Get.
func (s *Server) readReplay(ctx context.Context, id string, since *int64, holdPending bool) (replay, ptyd.Info, error) {
	stream, info, err := s.PTY.AttachWithContext(ctx, id, ptyd.AttachOptions{Since: since})
	if err != nil {
		return replay{}, ptyd.Info{}, err
	}
	defer stream.Close()
	timer := time.AfterFunc(replayWait, func() { stream.Close() })
	defer timer.Stop()
	var r replay
	var end int64
	prefix, started := 0, false
	for {
		data, ev, err := stream.Next()
		if err != nil {
			if ctx.Err() != nil {
				return replay{}, info, ctx.Err()
			}
			return replay{}, info, fmt.Errorf("读取终端输出失败：%w", err)
		}
		if ev != nil {
			if ev.Type == "snapshot" && !started {
				started = true
				r.from, end, prefix = ev.Offset, ev.Offset, ev.Prefix
				if ev.End != nil {
					end = *ev.End
				}
				if r.from >= end {
					break
				}
				r.raw = make([]byte, 0, min(end-r.from, int64(ptyd.ReplaySize)))
			}
			continue
		}
		if !started {
			continue
		}
		if prefix > 0 { // mode restore, not part of the stream offsets
			k := min(prefix, len(data))
			data, prefix = data[k:], prefix-k
		}
		need := end - r.from - int64(len(r.raw))
		if int64(len(data)) >= need {
			r.raw = append(r.raw, data[:need]...)
			break
		}
		r.raw = append(r.raw, data...)
	}
	return newReplay(r.from, r.raw, holdPending && info.Alive), info, nil
}

// completePrefix is the length of b without a trailing character or escape
// sequence that is not complete yet.
func completePrefix(b []byte) int {
	n := len(b)
	if i := bytes.LastIndexByte(b, 0x1b); i >= 0 && n-i <= maxPendingEscape && !escapeDone(b[i:]) {
		n = i
	}
	for k := 1; k < utf8.UTFMax && k <= n; k++ {
		if utf8.RuneStart(b[n-k]) {
			if !utf8.FullRune(b[n-k : n]) {
				n -= k
			}
			break
		}
	}
	return n
}

// escapeDone reports whether seq (starting with ESC) is a whole sequence.
func escapeDone(seq []byte) bool {
	if len(seq) < 2 {
		return false
	}
	switch seq[1] {
	case '[':
		return bytes.IndexFunc(seq[2:], func(r rune) bool { return r >= 0x40 && r <= 0x7e }) >= 0
	case ']', 'P', 'X', '^', '_':
		return bytes.IndexByte(seq, 0x07) >= 0 || bytes.Contains(seq[2:], []byte("\x1b\\"))
	case '(', ')', '*', '+', '#', '%':
		return len(seq) >= 3
	}
	return true
}

// TerminalWaitParams waits for a terminal: For is exit, idle or text
// (Pattern, an RE2 expression, in output from the start of the line the
// wait starts in, or after Since). Timeout 0 is waitDefault.
type TerminalWaitParams struct {
	ID        string `json:"id"`
	For       string `json:"for"`
	Pattern   string `json:"pattern,omitempty"`
	TimeoutMs int64  `json:"timeoutMs,omitempty"`
	Since     *int64 `json:"since,omitempty"`
}

// TerminalWaitResult is the answer of terminal.wait. Met is false when the
// timeout passed (Reason "timeout") or the condition can no longer come
// true (Reason "exited": the terminal ended first).
type TerminalWaitResult struct {
	ID       string `json:"id"`
	Met      bool   `json:"met"`
	Reason   string `json:"reason"` // exit, idle, text, timeout, exited
	State    string `json:"state"`
	ExitCode *int   `json:"exitCode,omitempty"`
	Match    string `json:"match,omitempty"`
	Mark     *int64 `json:"mark,omitempty"`
}

func (s *Server) terminalWait(ctx context.Context, req control.Request, p TerminalWaitParams) (TerminalWaitResult, error) {
	var re *regexp.Regexp
	switch p.For {
	case "exit", "idle":
		if p.Pattern != "" || p.Since != nil {
			return TerminalWaitResult{}, readUsage("只有 --for text: 带正则和 --since")
		}
	case "text":
		if p.Pattern == "" || len(p.Pattern) > waitMaxPattern {
			return TerminalWaitResult{}, readUsage("--for text:<正则> 的正则不能为空，最长 %d 字节", waitMaxPattern)
		}
		var err error
		if re, err = regexp.Compile(p.Pattern); err != nil {
			return TerminalWaitResult{}, readUsage("正则表达式无效：%v", err)
		}
	default:
		return TerminalWaitResult{}, readUsage("--for 只能是 exit、idle 或 text:<正则>")
	}
	timeout := time.Duration(p.TimeoutMs) * time.Millisecond
	switch {
	case p.TimeoutMs == 0:
		timeout = waitDefault
	case p.TimeoutMs < 0 || timeout > waitMax:
		return TerminalWaitResult{}, readUsage("--timeout 必须在 0 到 %s 之间", waitMax)
	}
	info, err := s.readableTerminal(ctx, req, p.ID)
	if err != nil {
		return TerminalWaitResult{}, err
	}
	if p.For == "idle" {
		_, _, agent := terminalIdle(s.terminalViewContext(ctx, info))
		if err := ctx.Err(); err != nil {
			return TerminalWaitResult{}, err
		}
		if !agent {
			return TerminalWaitResult{}, readUsage("终端 %s 里没有识别到 Agent；--for idle 只适用于 Agent，普通终端用 --for exit 或 --for text:<正则>", info.ID)
		}
	}
	var w *textWatch
	if re != nil {
		w = &textWatch{re: re}
		if p.Since != nil {
			w.pos = *p.Since
		} else {
			r, _, err := s.readReplay(ctx, info.ID, nil, true)
			if err != nil {
				return TerminalWaitResult{}, err
			}
			w.pos, w.initial = r.mark, append([]byte(nil), r.pending()...)
		}
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(waitPoll)
	defer tick.Stop()
	for {
		res, lastInfo, done, err := s.waitCheckInfo(ctx, info.ID, p.For, w)
		if err != nil || done {
			return res, err
		}
		select {
		case <-ctx.Done():
			return res, ctx.Err()
		case <-deadline.C:
			if res.State == "" {
				if !lastInfo.Alive {
					res.State = "exited"
				} else {
					res.State, _, _ = terminalIdle(s.terminalViewContext(ctx, lastInfo))
				}
			}
			if err := ctx.Err(); err != nil {
				return res, err
			}
			res.Reason = "timeout"
			return res, nil
		case <-tick.C:
		}
	}
}

// waitCheck looks once; done means the wait is over (met or impossible).
// w is the text being waited for, nil for exit and idle.
func (s *Server) waitCheck(ctx context.Context, id, what string, w *textWatch) (TerminalWaitResult, bool, error) {
	res, _, done, err := s.waitCheckInfo(ctx, id, what, w)
	return res, done, err
}

func (s *Server) waitCheckInfo(ctx context.Context, id, what string, w *textWatch) (TerminalWaitResult, ptyd.Info, bool, error) {
	var info ptyd.Info
	res := TerminalWaitResult{ID: id}
	if w != nil {
		r, current, err := s.readReplay(ctx, id, &w.pos, true)
		if ctx.Err() != nil {
			return res, ptyd.Info{}, false, ctx.Err()
		}
		if err != nil {
			var remote *ptyd.RemoteError
			if errors.As(err, &remote) && remote.Code() == "terminal_not_found" {
				return TerminalWaitResult{}, ptyd.Info{}, false, errNoTerminal(id)
			}
			return res, ptyd.Info{}, false, err
		}
		info = current
		res.ExitCode = info.ExitCode
		if m := w.look(r); m != "" {
			res.Met, res.Reason, res.Match = true, "text", m
		}
		res.Mark = &r.mark
	} else {
		var err error
		info, err = s.PTY.GetContext(ctx, id)
		if ctx.Err() != nil {
			return TerminalWaitResult{}, ptyd.Info{}, false, ctx.Err()
		}
		if err != nil {
			return TerminalWaitResult{}, ptyd.Info{}, false, errNoTerminal(id)
		}
		res.ExitCode = info.ExitCode
	}
	var idle bool
	if !info.Alive {
		res.State = "exited"
	} else if what == "idle" {
		res.State, idle, _ = terminalIdle(s.terminalViewContext(ctx, info))
	}
	done := true
	switch {
	case res.Met:
	case !info.Alive && what == "exit":
		res.Met, res.Reason = true, "exit"
	case !info.Alive:
		res.Reason = "exited"
	case what == "idle" && idle:
		res.Met, res.Reason = true, "idle"
	default:
		done = false
	}
	if done && info.Alive && res.State == "" {
		res.State, _, _ = terminalIdle(s.terminalViewContext(ctx, info))
	}
	if err := ctx.Err(); err != nil {
		return TerminalWaitResult{}, ptyd.Info{}, false, err
	}
	return res, info, done, nil
}

// textWatch is a --for text wait between its looks (BG223-02). A look reads
// only the output after pos — where the last one stopped, a line start — so
// a wait on a busy terminal costs its new output, not a replay of all of it.
type textWatch struct {
	re  *regexp.Regexp
	pos int64
	// context is the end of the lines already looked at (whole lines, at
	// most waitContext), so a pattern over several lines still matches when
	// they come in different looks.
	context []byte
	// pending is the unfinished line after pos at the last look. A line
	// that stopped changing between two looks (a prompt waiting for input)
	// is looked at too; initial, the one there when the wait started, is
	// not new output and only counts once it changes.
	pending, initial []byte
	checkedPending   bool
}

// look matches the pattern in r, the output after w.pos, and moves w on.
// The match is in the masked text, so the wait never confirms a secret.
func (w *textWatch) look(r replay) string {
	pending := r.pending()
	if r.from == w.pos && r.mark == r.from {
		if len(pending) == 0 {
			w.pending = nil
			w.checkedPending = false
			return ""
		}
		if !bytes.Equal(pending, w.pending) {
			w.pending = append([]byte(nil), pending...)
			w.checkedPending = false
			return ""
		}
		if bytes.Equal(pending, w.initial) || w.checkedPending {
			return ""
		}
	}
	gap := r.from != w.pos
	if gap {
		w.context = nil // a gap: the lines before are not next to these
	}
	done := r.done()
	if r.mark > r.from {
		w.initial = nil
	}
	includePending := len(pending) > 0 && bytes.Equal(pending, w.pending) && !bytes.Equal(pending, w.initial)
	size := len(w.context) + len(done)
	if includePending {
		size += len(pending)
	}
	text := make([]byte, 0, size)
	text = append(text, w.context...)
	text = append(text, done...)
	whole := len(text)
	if includePending {
		text = append(text, pending...)
	}
	m := w.re.FindString(handoff.TerminalTail(text, math.MaxInt))
	if gap || r.mark > r.from {
		w.context = lastWholeLines(text[:whole], waitContext)
	}
	w.pos = r.mark
	w.checkedPending = includePending
	if len(pending) == 0 {
		w.pending = nil
	} else if !bytes.Equal(w.pending, pending) {
		w.pending = append([]byte(nil), pending...)
	}
	return m
}

// lastWholeLines is a copy of the end of b (whole lines ending in a
// newline) within max bytes.
func lastWholeLines(b []byte, max int) []byte {
	if len(b) > max {
		b = b[len(b)-max:]
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			return nil
		}
		b = b[i+1:]
	}
	return append([]byte(nil), b...)
}
