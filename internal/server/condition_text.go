package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"loom/internal/agent/handoff"
	"loom/internal/ptyd"
	"loom/internal/redact"
)

var errConditionGap = errors.New("终端输出已不连续或超过安全缓冲上限")
var errConditionContent = errors.New("条件文字已清理或修改，已停止观察与投递")

// Purge can run while the daemon is stopped. A digest (not another copy of
// the text) detects a rewritten definition/context even on that cold load.
func conditionContent(it terminalWake) [32]byte {
	b, _ := json.Marshal([]string{it.Text, it.Condition.Kind, it.Condition.Pattern, it.Condition.Context})
	return sha256.Sum256(b)
}

// Only offsets and masked context are durable; raw output stays in ptyd.
// Every target shares one bounded replay per pass, even with several waits.
type conditionReplay struct {
	replay
	epoch string
	end   int64
	more  bool
	open  bool
}

func (s *Server) readConditionReplay(id string, since int64, limit int) (conditionReplay, error) {
	stream, info, err := s.PTY.AttachWith(id, ptyd.AttachOptions{Since: &since})
	if err != nil {
		return conditionReplay{}, err
	}
	defer stream.Close()
	timer := time.AfterFunc(replayWait, func() { stream.Close() })
	defer timer.Stop()
	var r conditionReplay
	var end int64
	prefix, started := 0, false
	for {
		data, ev, err := stream.Next()
		if err != nil {
			return r, fmt.Errorf("读取条件输出：%w", err)
		}
		if ev != nil {
			if ev.Type == "gap" {
				return r, errConditionGap
			}
			if ev.Type == "snapshot" && !started {
				if ev.End == nil {
					return r, errors.New("终端服务未提供输出界限")
				}
				started = true
				r.epoch = ev.StreamEpoch
				if r.epoch == "" {
					r.epoch = "legacy"
				}
				r.from, r.end, prefix, r.open = ev.Offset, *ev.End, ev.Prefix, info.Alive
				end = min(r.end, r.from+int64(limit))
				r.more = end < r.end
				if limit == 0 || r.from >= end {
					break
				}
			}
			continue
		}
		if !started {
			continue
		}
		if prefix > 0 {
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
	return r, nil
}

func (s *Server) startConditionText(c *wakeCondition, now time.Time) error {
	var mark, r conditionReplay
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		mark, err = s.readConditionReplay(c.Terminal, -1, 0)
		if err != nil {
			return err
		}
		from := max(mark.from, mark.end-readMaxBytes)
		r, err = s.readConditionReplay(c.Terminal, from, readMaxBytes)
		if err != nil {
			return err
		}
		if r.epoch == mark.epoch {
			break
		}
	}
	if r.epoch != mark.epoch || r.from > mark.end || r.from+int64(len(r.raw)) < mark.end {
		return errConditionGap
	}
	reg := newReplay(r.from, r.raw[:mark.end-r.from], true)
	// Preserve the old unfinished line as redaction context, never as a
	// match. Its raw text is reread from ptyd, never stored in the document.
	if conditionTextOverflow(reg.raw) {
		return invalid("当前终端行或密钥块超过安全缓冲，请在输出换行后登记")
	}
	c.Since, c.Offset, c.PendingEnd, c.PendingAt, c.StreamEpoch = mark.end, reg.mark, mark.end, now.UTC(), mark.epoch
	return nil
}

func conditionTextOverflow(raw []byte) bool {
	if p := bytes.LastIndexByte(raw, 0x1b); p >= 0 && len(raw)-p > maxPendingEscape && !escapeDone(raw[p:]) {
		return true
	}
	block := redact.OpenBlock(raw)
	return len(raw)-(bytes.LastIndexByte(raw, '\n')+1) > maxPendingLine || block >= 0 && len(raw)-block > maxPendingBlock
}

var conditionRegexCache = struct {
	mu sync.Mutex
	m  map[string]*regexp.Regexp
}{m: map[string]*regexp.Regexp{}}

func compileConditionPattern(pattern string) (*regexp.Regexp, error) {
	if pattern == "" || len(pattern) > waitMaxPattern {
		return nil, errors.New("invalid condition pattern")
	}
	conditionRegexCache.mu.Lock()
	if re, ok := conditionRegexCache.m[pattern]; ok {
		conditionRegexCache.mu.Unlock()
		return re, nil
	}
	conditionRegexCache.mu.Unlock()

	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	conditionRegexCache.mu.Lock()
	if len(conditionRegexCache.m) >= 64 {
		clear(conditionRegexCache.m)
	}
	conditionRegexCache.m[pattern] = re
	conditionRegexCache.mu.Unlock()
	return re, nil
}

func scanConditionText(c *wakeCondition, r conditionReplay, now time.Time) string {
	if c.StreamEpoch != "" && r.epoch != "" && r.epoch != c.StreamEpoch {
		return "gap"
	}
	if r.from > c.Offset || r.end < c.Offset {
		return "gap"
	}
	if c.Offset > r.from+int64(len(r.raw)) {
		return "" // another wait's earlier slice owns this pass's budget
	}
	raw := r.raw[c.Offset-r.from:]
	if conditionTextOverflow(raw) {
		return "gap"
	}
	re, err := compileConditionPattern(c.Pattern)
	if err != nil {
		return "invalid"
	}
	part := newReplay(c.Offset, raw, r.open || r.more)
	newText := handoff.TerminalAfter(part.done(), int(max(int64(0), c.Since-part.from)))
	text := c.Context + newText
	if newText != "" && re.MatchString(text) {
		return "met"
	}
	c.Context = string(lastWholeLines([]byte(text), waitContext))
	c.Offset = part.mark
	if r.end != c.PendingEnd {
		c.PendingEnd, c.PendingAt = r.end, now.UTC()
	} else if !r.more && now.Sub(c.PendingAt) >= time.Second && len(part.pending()) > 0 && redact.OpenBlock(part.pending()) < 0 {
		pending := handoff.TerminalAfter(part.pending(), int(max(int64(0), c.Since-part.mark)))
		if pending != "" && re.MatchString(c.Context+pending) {
			return "met"
		}
	}
	return ""
}

// Output events only invalidate the shared observer. One stream per target,
// never per wait; it neither writes nor requests a screen repaint. Replays
// are scanned separately within the shared 256 KiB budget and durable mark.
type conditionOutput struct {
	stream *ptyd.Stream
	closed atomic.Bool
}

func (c *conditionHub) syncText(items []terminalWake, streams map[string]*conditionOutput) {
	var want map[string]int64
	for _, it := range items {
		if it.Source == conditionSource && it.Status == "observing" && it.Condition.Kind == "text" {
			if want == nil {
				want = map[string]int64{}
			}
			id := it.Condition.Terminal
			if old, ok := want[id]; !ok || it.Condition.Offset < old {
				want[id] = it.Condition.Offset
			}
		}
	}
	for id, out := range streams {
		if _, ok := want[id]; !ok || out.closed.Load() {
			out.stream.Close()
			delete(streams, id)
		}
	}
	if c.pty == nil {
		return
	}
	for id, offset := range want {
		if streams[id] != nil {
			continue
		}
		stream, _, err := c.pty.AttachWith(id, ptyd.AttachOptions{Since: &offset})
		if err != nil {
			continue // the shared timer bounds reconnects and deadlines
		}
		out := &conditionOutput{stream: stream}
		streams[id] = out
		if !c.s.goBG(func() {
			defer stream.Close()
			defer out.closed.Store(true)
			var notified time.Time
			for {
				data, ev, err := stream.Next()
				if err != nil {
					c.kick()
					return
				}
				if len(data) > 0 || ev != nil && (ev.Type == "exit" || ev.Type == "gap") {
					if time.Since(notified) >= 100*time.Millisecond {
						notified = time.Now()
						c.kick()
					}
				}
			}
		}) {
			stream.Close()
		}
	}
}

func validateConditionPattern(kind, pattern string) error {
	if kind != "text" {
		if pattern != "" {
			return invalid("只有 text 条件可带 pattern")
		}
		return nil
	}
	if pattern == "" || len(pattern) > waitMaxPattern {
		return invalid("text 的 RE2 正则不能为空，最长 %d 字节", waitMaxPattern)
	}
	if _, err := regexp.Compile(pattern); err != nil {
		return invalid("RE2 正则无效：%v", err)
	}
	return nil
}

// A purge must stop a condition whose instruction or pattern was rewritten;
// resuming with a changed pattern or cached context would change its meaning.
func (h *terminalWakes) stopRewrittenConditions(before []terminalWake) {
	old := map[string]terminalWake{}
	for _, it := range before {
		old[it.ID] = it
	}
	items, err := h.snapshot()
	if err != nil {
		return
	}
	now, dirty := time.Now().UTC(), false
	for i := range items {
		it := &items[i]
		was, ok := old[it.ID]
		if ok && it.Source == conditionSource && conditionPending(*it) && (it.Text != was.Text || it.Condition.Pattern != was.Condition.Pattern || it.Condition.Context != was.Condition.Context) {
			it.Status, it.FinishedAt, it.Reason = "cancelled", now, "条件文字已清理，已停止观察与投递"
			it.Condition.Context = ""
			dirty = true
		}
	}
	if dirty {
		if err := h.save(items, now); err != nil {
			// Keep the refusal visible to the observer; do not rearm old text.
			h.mu.Lock()
			h.loadErr = fmt.Errorf("清理后停止条件：%w", err)
			h.mu.Unlock()
		}
		if h.s != nil {
			for _, it := range items {
				if it.FinishedAt.Equal(now) {
					h.changed(it.Terminal)
				}
			}
		}
	}
}
