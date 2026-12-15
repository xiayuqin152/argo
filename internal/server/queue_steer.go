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
	ID     string    `json:"id"`
	Text   string    `json:"text"`
	At     time.Time `json:"at"`
	Engine string    `json:"engine,omitempty"` // whose record Path is ("" = claude)
	Path   string    `json:"path"`             // the transcript when it was written
	Offset int64     `json:"offset"`           // where to read on
	Seen   bool      `json:"seen,omitempty"`

	ItemKey string `json:"item_key,omitempty"` // Codex record already claimed, including after reload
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
		return "这个 Codex 会弹审批框（loom 看不到），插话会落在审批框上"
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
func (h *queueHub) waitSteerDraft(t target) string {
	if (t.engine != "claude" && t.engine != "codex") || t.info.ID == "" {
		return ""
	}
	deadline := time.Now().Add(steerDraftWait)
	for {
		unlock := h.s.lockSubmit(t.info.ID)
		screen, err := resumeScreen(h.s, t.info.ID)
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
		if !h.s.sleep(25 * time.Millisecond) {
			return "Argo 正在退出"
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
	if clear.blocks(b.SessionID, m.LaunchID) {
		return ""
	}
	return b.Transcript
}

// steer writes it into t's working CLI and remembers where its transcript
// ends, so a later look can tell when the model got the text; q is locked.
func (h *queueHub) steer(run string, q *runQueue, t target, it queueItem) (DeliverResult, error) {
	m, err := store.Manifest(run)
	if err != nil {
		return DeliverResult{}, markNotSent(errNoAgent)
	}
	path := steerTranscript(m, q.doc.CodexClear)
	var offset int64
	if st, err := os.Stat(path); err == nil {
		offset = st.Size()
	}
	if err := h.writePTY(q, t, it, it.attempt != nil || indexOf(q.doc.Items, it.ID) >= 0, true); err != nil {
		if err == errPasted {
			return DeliverResult{Pasted: true, Item: q.pastedHead(), Note: errPasted.msg, Queue: h.view(run, q, t)}, nil
		}
		if errors.Is(err, errDialog) {
			// The dialog came up meanwhile: no Enter went out, the message waits.
			return h.enqueue(run, q, t, it, "没有插话：终端里有权限框还没回答，已排队")
		}
		var notAt errNotAtPrompt
		if errors.As(err, &notAt) { // another dialog on screen (D69): nothing written
			return h.enqueue(run, q, t, it, "没有插话："+notAt.msg+"，已排队")
		}
		var noEnter errNoEnter
		if errors.As(err, &noEnter) { // pasted, then a dialog: no Enter, not sent again
			q.doc.Notice = noEnter.msg
			if err := q.completePTY(run, it, false, noEnter.msg); err != nil {
				return DeliverResult{}, markMaybeSent(err)
			}
			heldErr := error(errHeld{noEnter.msg})
			if noEnter.dialog {
				heldErr = withCode(heldErr, "dialog_enter")
			}
			return DeliverResult{}, markMaybeSent(heldErr)
		}
		return DeliverResult{}, err
	}
	q.doc.Steers = append(q.doc.Steers, steerMark{ID: it.ID, Text: it.Text, At: time.Now().UTC(), Engine: m.Profile.Engine, Path: path, Offset: offset})
	if n := len(q.doc.Steers); n > steerKeep {
		q.doc.Steers = q.doc.Steers[n-steerKeep:]
	}
	if err := q.completePTYWithOffset(run, it, true, "", offset, path != ""); err != nil {
		return DeliverResult{}, err
	}
	return DeliverResult{Delivered: true, Steered: true, Item: &it, Queue: h.view(run, q, t)}, nil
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
func scanCodexSteers(path string, marks []steerMark, pending []int) error {
	st, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	start := st.Size()
	for _, i := range pending {
		if marks[i].Offset > st.Size() {
			marks[i].Offset = 0
		}
		start = min(start, marks[i].Offset)
	}
	if start == st.Size() {
		return nil
	}
	items := providers.CodexQueueItems{}
	for _, m := range marks {
		if m.Path == path && m.ItemKey != "" {
			items[m.ItemKey] = true
		}
	}
	left := len(pending)
	next, err := items.Scan(path, start, func(e providers.CodexQueueEvent) bool {
		text := e.Kind == "response" && e.Text != ""
		imageOnly := e.Kind == "prompt" && e.Text == "" && e.Image
		if !text && !imageOnly {
			return false
		}
		for _, i := range pending {
			m := &marks[i]
			if !m.Seen && e.Offset >= m.Offset && strings.TrimSpace(m.Text) == e.Text {
				m.Seen, m.ItemKey = true, e.ItemKey()
				left--
				break
			}
		}
		return left == 0
	})
	if err != nil {
		return err
	}
	for _, i := range pending {
		marks[i].Offset = max(marks[i].Offset, next)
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
	codex := map[string][]int{}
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
		// A Codex rollout belongs to one thread. Resolve a missing path
		// lazily, but never claim a response from a replacement thread.
		if resolvedPath != "" && m.Path != resolvedPath && (m.Path == "" || engine != "codex") {
			m.Path, m.Offset = resolvedPath, 0
		}
		if m.Path == "" {
			continue
		}
		if engine == "codex" {
			codex[m.Path] = append(codex[m.Path], i)
			continue
		}
		if strings.TrimSpace(m.Text) == "" {
			m.Seen, m.Offset, err = providers.SawAnyPrompt(engine, m.Path, m.Offset)
		} else {
			m.Seen, m.Offset, err = providers.SawPrompt(engine, m.Path, m.Offset, m.Text)
		}
		if err != nil {
			log.Printf("queue %s: steer transcript: %v", run, err)
			*m = before[i]
		}
	}
	for path, pending := range codex {
		if err := scanCodexSteers(path, marks, pending); err != nil {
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
