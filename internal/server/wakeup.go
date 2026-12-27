package server

// A turn that ended with ScheduleWakeup (FT99-02) while its CLI keeps running:
// the agent agreed to come back at a time of its own. Its state stays done (the turn did complete),
// but until then the run counts neither as 「完成」 to look at nor as needing
// the user: the card says when it continues, the Mac shell sends no
// 「完成了」. wakeupGrace after the agreed time with nothing new, the existing
// stuck rule takes over (Stuck reason "wakeup").

import (
	"strings"
	"time"

	"loom/internal/agent/state"
	"loom/internal/notify"
)

// wakeupGrace is how long past the agreed time a run may stay quiet.
const wakeupGrace = 5 * time.Minute

// wakeupPromptMax is how much of the prompt's first sentence the card quotes.
const wakeupPromptMax = 60

// wakeupView is the agreed wakeup on a card.
type wakeupView struct {
	At      time.Time `json:"at"`
	Prompt  string    `json:"prompt,omitempty"` // its first sentence
	Overdue bool      `json:"overdue,omitempty"`
}

// applyWakeup sets the card's wakeup and what it changes in the counts. An
// optional resetAt ignores a wakeup scheduled at or before the user's reset.
func applyWakeup(v *teamView, now time.Time, resetAt ...time.Time) {
	w := v.lastWake
	// Only a CLI that still runs can wake up (BG118-01): a -p worker that
	// scheduled a wakeup and exited just completed.
	if w == nil || v.State != state.Done || v.Interrupted || v.processExited || !v.endedAt.IsZero() {
		return
	}
	if len(resetAt) > 0 && !resetAt[0].IsZero() && !w.At.After(resetAt[0]) {
		return
	}
	v.Wakeup = &wakeupView{At: w.At, Prompt: notify.Summary(firstSentence(w.Prompt), wakeupPromptMax)}
	if now.After(w.At.Add(wakeupGrace)) {
		v.Wakeup.Overdue = true
		v.Stuck = &stuckView{Suspected: true, Reason: "wakeup", Since: w.At, Seconds: int(now.Sub(w.At) / time.Second)}
		v.Attention = state.AttentionStuck
		return
	}
	v.Unread, v.Attention = false, 1 // it continues by itself, as if working
}

// firstSentence is text up to its first sentence end or line break.
func firstSentence(text string) string {
	text = strings.TrimSpace(text)
	if i := strings.IndexAny(text, "。！？!?\n"); i >= 0 {
		text = text[:i]
	}
	if i := strings.Index(text, ". "); i >= 0 {
		text = text[:i]
	}
	return strings.TrimSpace(text)
}
