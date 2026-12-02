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
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

const (
	steerKeep  = 5         // marks kept per run
	steerWatch = time.Hour // how long a mark is looked for in the transcript
)

type steerMark struct {
	ID     string    `json:"id"`
	Text   string    `json:"text"`
	At     time.Time `json:"at"`
	Engine string    `json:"engine,omitempty"` // whose record Path is ("" = claude)
	Path   string    `json:"path"`             // the transcript when it was written
	Offset int64     `json:"offset"`           // where to read on
	Seen   bool      `json:"seen,omitempty"`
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
	case justSubmitted(q.doc, t, now):
		return "上一条刚发出，Agent 还没开始处理"
	case q.pastedHead() != nil:
		return "上一条还在输入框里没按回车"
	}
	return ""
}

// steer writes it into t's working CLI and remembers where its transcript
// ends, so a later look can tell when the model got the text; q is locked.
func (h *queueHub) steer(run string, q *runQueue, t target, it queueItem) (DeliverResult, error) {
	m, err := store.Manifest(run)
	if err != nil {
		return DeliverResult{}, markNotSent(errNoAgent)
	}
	path := providers.RunTranscript(m)
	var offset int64
	if st, err := os.Stat(path); err == nil {
		offset = st.Size()
	}
	if err := h.write(q, t, it); err != nil {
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
			return DeliverResult{}, markMaybeSent(errHeld{noEnter.msg})
		}
		return DeliverResult{}, err
	}
	q.doc.Steers = append(q.doc.Steers, steerMark{ID: it.ID, Text: it.Text, At: time.Now().UTC(), Engine: m.Profile.Engine, Path: path, Offset: offset})
	if n := len(q.doc.Steers); n > steerKeep {
		q.doc.Steers = q.doc.Steers[n-steerKeep:]
	}
	if err := q.completePTY(run, it, true, ""); err != nil {
		return DeliverResult{}, err
	}
	return DeliverResult{Delivered: true, Steered: true, Item: &it, Queue: h.view(run, q, t)}, nil
}

// steerPending reports a mark still looked for; q is locked.
func (q *runQueue) steerPending(now time.Time) bool {
	for _, m := range q.doc.Steers {
		if !m.Seen && m.Path != "" && now.Sub(m.At) < steerWatch {
			return true
		}
	}
	return false
}

// seeSteers reads on in the transcripts of run's pending marks and tells the
// pages when one reached the model.
func (h *queueHub) seeSteers(run string, terms map[string]ptyd.Info) {
	q, err := h.get(run)
	if err != nil {
		return
	}
	defer h.release(run, q)
	q.mu.Lock()
	now, changed, saw := time.Now(), false, false
	for i := range q.doc.Steers {
		m := &q.doc.Steers[i]
		if m.Seen || m.Path == "" || now.Sub(m.At) >= steerWatch {
			continue
		}
		engine := m.Engine
		if engine == "" {
			engine = "claude"
		}
		seen, next, err := providers.SawPrompt(engine, m.Path, m.Offset, m.Text)
		if err != nil {
			log.Printf("queue %s: steer transcript: %v", run, err)
			continue
		}
		if next != m.Offset || seen {
			m.Offset, m.Seen, changed = next, seen, true
			saw = saw || seen
		}
	}
	if changed {
		if err := q.save(run); err != nil {
			log.Printf("queue %s: %v", run, err)
		}
	}
	q.mu.Unlock()
	if saw {
		h.changed(run, terms)
	}
}
