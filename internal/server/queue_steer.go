package server

// 「插话」 (when "steer", FT75-01). Measured on Claude Code 2.1.289 (composer
// report r6): a paste and Enter while a turn runs is queued by the CLI itself
// and given to the model with the next tool result, without interrupting the
// turn. So while a Claude run works, loomd writes the message at once instead
// of holding it until the turn is done. Unlike "now" it never writes into a
// question waiting on the user, an errored turn, a message the CLI has not
// picked up yet or the user's own draft in the CLI's input box: those queue
// it as usual. The transcript then shows when the model got it.
//
// FT94-01: the same for Codex, measured on 0.163 (composer report r8): a
// paste and Enter in its TUI joins the running turn, while `codex queue` (the
// native queue loomd uses otherwise) waits for the turn to end. Only a Codex
// without approval dialogs takes it: those never reach loomd, swallow a
// paste and take the Enter as an approval (BG29-01).

import (
	"context"
	"errors"
	"log"
	"os"
	"slices"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

const (
	steerKeep  = 5         // marks kept per run
	steerWatch = time.Hour // how long a mark is looked for in the transcript
)

// steerDraftWait bounds how long a working steer waits for the CLI to finish
// consuming an immediately preceding Enter before treating remaining text in
// the input box as a real user draft and falling back to the Argo queue.
var steerDraftWait = 500 * time.Millisecond

type steerMark struct {
	ID     string       `json:"id"`
	Text   string       `json:"text"`
	At     time.Time    `json:"at"`
	Engine string       `json:"engine,omitempty"` // whose record Path is ("" = claude)
	Path   string       `json:"path"`             // the transcript when it was written
	File   transcriptID `json:"file,omitzero"`
	Anchor queueAnchor  `json:"anchor,omitzero"`
	Offset int64        `json:"offset"` // where to read on
	Seen   bool         `json:"seen,omitempty"`

	ItemKey string `json:"item_key,omitempty"` // native record already claimed, including after reload
}

type steerView struct {
	ID   string    `json:"id"`
	At   time.Time `json:"at"`
	Seen bool      `json:"seen"`
}

func steerViews(marks []steerMark) []steerView {
	var out []steerView
	for _, m := range marks {
		out = append(out, steerView{ID: m.ID, At: m.At, Seen: m.Seen})
	}
	return out
}

// steerable refuses 「插话」 for a run whose CLI is neither Claude Code nor
// Codex: no other CLI was measured to take a message mid-turn.
func steerable(run string) error {
	m, err := store.Manifest(run)
	if err != nil {
		return errNoAgent
	}
	if m.Profile.Engine != "claude" && m.Profile.Engine != "codex" {
		return invalid("「插话」只用于 Claude Code 和 Codex")
	}
	return nil
}

// steerHold is why a 「插话」 is queued instead of written ("" to write);
// q is locked and t has no terminal hold.
func steerHold(run string, q *runQueue, t target, now time.Time) string {
	switch {
	case q.starting:
		return startingHold
	case t.engine == "codex" && !dialogsVisible(run):
		return "当前 Codex 可能弹出审批框，无法安全插话"
	case t.view.State == state.Waiting:
		return "Agent 在等你回答"
	case t.view.State == state.Error:
		return "Agent 出错停下了"
	case t.view.State != state.Working:
		return "Agent 没有在工作"
	case q.interrupting:
		return "「打断并发送」还在进行"
	case q.pastedHead() != nil:
		return "上一条还在输入框里没按回车"
	}
	return ""
}

// waitSteerDraft polls the terminal screen under lockSubmit (preserving the
// strict q.mu -> lockSubmit lock ordering) until the CLI's input box is clear
// of any transient post-Enter echo, or falls back to an Argo queue hold if a
// permission dialog, TUI dialog, or user draft stays present past
// steerDraftWait. Returns "" immediately on the fast path when clear.
func (h *queueHub) waitSteerDraft(ctx context.Context, t target) string {
	if (t.engine != "claude" && t.engine != "codex") || t.info.ID == "" {
		return ""
	}
	deadline := time.Now().Add(steerDraftWait)
	for {
		unlock, err := h.s.lockSubmitContext(ctx, t.info.ID)
		if err != nil {
			return err.Error()
		}
		screen, err := h.s.screenContext(ctx, t.info.ID)
		unlock()
		if err != nil {
			return ""
		}
		if t.engine == "claude" && providers.ClaudePermissionShown(screen.Lines) {
			return "终端里有权限框还没回答"
		}
		if providers.DialogShown(t.engine, screen.Lines) {
			return dialogWait
		}
		if !providers.ComposerDraftFull(t.engine, screen.Lines, screen.CursorX, screen.CursorY, screen.CursorHidden, screen.DimRows) {
			return ""
		}
		if !time.Now().Before(deadline) {
			return "终端输入框里有你还没发出的内容；发出或清空后再自动送达"
		}
		if err := h.s.sleepContext(ctx, 25*time.Millisecond); err != nil {
			return err.Error()
		}
	}
}

// A steer in a cleared composer has no rollout until Codex binds the
// replacement. Apply the same rule at write time and on later polls.
func steerTranscript(m model.Manifest, clear *codexClear) string {
	if m.Profile.Engine != "codex" {
		return providers.RunTranscript(m)
	}
	b := providers.BindExplicit(m)
	if clear.blocks(m, b) {
		return ""
	}
	return b.Transcript
}

// Record the transcript boundary only after the complete steer was written.
func (q *runQueue) recordSteer(it queueItem, engine, path string, offset int64) {
	m := steerMark{ID: it.ID, Text: it.Text, At: time.Now().UTC(), Engine: engine, Path: path, Offset: offset}
	// Reuse the boundary from the actual submit. The response (or a
	// replacement file) can already be present when the write returns.
	if in := q.doc.SubmittedInput; it.Submit && in != nil {
		m.Path, m.File, m.Offset, m.Anchor = in.Path, in.File, in.Offset, in.Anchor
	} else {
		m.File, m.Anchor = statStamp(path).transcriptID(), queueAnchorAt(path, offset)
	}
	q.doc.Steers = append(q.doc.Steers, m)
	if n := len(q.doc.Steers); n > steerKeep {
		q.doc.Steers = q.doc.Steers[n-steerKeep:]
	}
}

// steerPending reports a mark still looked for; q is locked.
func (q *runQueue) steerPending(now time.Time) bool {
	for _, m := range q.doc.Steers {
		if !m.Seen && now.Sub(m.At) < steerWatch {
			return true
		}
	}
	return false
}

// Each response belongs to the oldest eligible steer with that text. Codex
// can also log a UserMessage for it, so keep using only the response for text
// steers and only the typed UserMessage for an image-only steer.
func scanSteers(engine, path string, marks []steerMark, pending []int) error {
	st, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	stamp := stampFromInfo(st)
	start := st.Size()
	var checked queueAnchor // consecutive steers often share one boundary
	var eligible []int
	for _, i := range pending {
		m := &marks[i]
		if !m.Anchor.hasDelta(&m.File, m.Offset, stamp) || m.Anchor != checked && !m.Anchor.matches(path) {
			continue
		}
		checked = m.Anchor
		eligible = append(eligible, i)
		start = min(start, m.Offset)
	}
	if len(eligible) == 0 {
		return nil
	}
	pending = eligible
	items := providers.CodexQueueItems{}
	for _, m := range marks {
		if m.Path == path && m.ItemKey != "" && (m.File == (transcriptID{}) || m.File == stamp.transcriptID()) {
			items[m.ItemKey] = true
		}
	}
	left := len(pending)
	claim := func(pos int64, key, text string) bool {
		for _, i := range pending {
			m := &marks[i]
			if !m.Seen && pos >= m.Offset && strings.TrimSpace(m.Text) == text {
				m.Seen, m.ItemKey = true, key
				left--
				break
			}
		}
		return left == 0
	}
	var next int64
	if engine == "claude" {
		next, err = providers.ScanClaudePrompts(path, start, func(pos int64, id, text string, _ bool) bool {
			if id != "" {
				if items[id] {
					return false
				}
				items[id] = true
			}
			return claim(pos, id, text)
		})
	} else {
		next, err = items.Scan(path, start, func(e providers.CodexQueueEvent) bool {
			text := e.Kind == "response" && e.Text != ""
			imageOnly := e.Kind == "prompt" && e.Text == "" && e.Image
			return (text || imageOnly) && claim(e.Offset, e.ItemKey(), e.Text)
		})
	}
	if err != nil {
		return err
	}
	var nextAnchor queueAnchor
	var haveNextAnchor bool
	for _, i := range pending {
		if next > marks[i].Offset {
			marks[i].Offset = next
			if !marks[i].Seen {
				if !haveNextAnchor {
					nextAnchor = queueAnchorAt(path, next)
					haveNextAnchor = true
				}
				marks[i].Anchor = nextAnchor
			}
		}
	}
	return nil
}

// seeSteers reads on in the transcripts of run's pending marks and tells the
// pages when one reached the model.
func (h *queueHub) seeSteers(run string, terms map[string]ptyd.Info) {
	q, err := h.get(run)
	if err != nil {
		return
	}
	defer h.release(run, q)
	now := time.Now()
	q.mu.Lock()
	before := slices.Clone(q.doc.Steers)
	clear := q.doc.CodexClear
	q.mu.Unlock()

	var resolvedPath, resolvedEngine string
	if slices.ContainsFunc(before, func(m steerMark) bool {
		return !m.Seen && now.Sub(m.At) < steerWatch && (m.Path == "" || m.Engine != "codex")
	}) {
		if manifest, err := store.Manifest(run); err == nil {
			resolvedPath = steerTranscript(manifest, clear)
			resolvedEngine = manifest.Profile.Engine
		}
	}
	marks := slices.Clone(before)
	type source struct{ engine, path string }
	groups := map[source][]int{}
	for i := range marks {
		m := &marks[i]
		if m.Seen || now.Sub(m.At) >= steerWatch {
			continue
		}
		engine := m.Engine
		if engine == "" {
			engine = resolvedEngine
		}
		if engine == "" {
			engine = "claude"
		}
		// A steer can precede the first record. Once bound, keep watching
		// its own transcript even if the CLI switches sessions.
		if resolvedPath != "" && m.Path != resolvedPath && (m.Path == "" || engine != "codex" && m.File == (transcriptID{})) {
			m.Path, m.Offset = resolvedPath, 0
		}
		if m.Path == "" {
			continue
		}
		if engine != "codex" && engine != "claude" {
			continue
		}
		key := source{engine, m.Path}
		groups[key] = append(groups[key], i)
	}
	for src, pending := range groups {
		if err := scanSteers(src.engine, src.path, marks, pending); err != nil {
			log.Printf("queue %s: steer transcript: %v", run, err)
			for _, i := range pending {
				marks[i] = before[i]
			}
		}
	}
	if slices.Equal(before, marks) {
		return
	}
	q.mu.Lock()
	// Each claim depends on the entire pending order. Retry a stale
	// snapshot next poll rather than applying individual claims twice.
	if q.doc.CodexClear != clear || !slices.Equal(q.doc.Steers, before) {
		q.mu.Unlock()
		return
	}
	q.doc.Steers = marks
	if err := q.save(run); err != nil {
		log.Printf("queue %s: %v", run, err)
	}
	q.mu.Unlock()
	for i, m := range marks {
		if m.Seen && !before[i].Seen {
			h.changed(run, terms)
			break
		}
	}
}
