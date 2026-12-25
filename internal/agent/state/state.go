// Package state is the v1.10 Agent state model (docs/api.md「Agent 状态」):
// a run is working, waiting, done or error, with an interrupted mark, derived
// from a providers snapshot, debounced, and ranked for attention.
package state

import (
	"fmt"
	"time"

	"loom/internal/agent/model"
)

type State string

const (
	Working State = "working"
	Waiting State = "waiting" // a question or permission request blocks on the user
	Done    State = "done"
	Error   State = "error"
)

const (
	// ChildTTL is how long a member without lifecycle events keeps its
	// parent working.
	ChildTTL = 5 * time.Minute
	// Debounce is how long working → another state must hold before it shows;
	// waiting and error show at once.
	Debounce = 1500 * time.Millisecond
	// UnreadFor is how long an unseen done run ranks above working ones.
	UnreadFor = 30 * time.Minute
)

// Result is a run's state from its native evidence.
type Result struct {
	State       State
	Interrupted bool
	Upstream    bool      // error came from the model service
	Quota       bool      // error is an exhausted usage quota
	ResetsAt    time.Time // when that quota (or the named account) is back, zero when unknown
	FailKind    string    // model, policy, invalid: a non-upstream error's reason (model.Agent)
	FailNote    string    // the card's sentence for FailKind
	At          time.Time // when the evidence for the state happened; zero when idle
	Background  int
}

// Of derives a run's state from its snapshot. Evidence not after resetAt is
// ignored (the user reset the card).
func Of(s model.Snapshot, resetAt, now time.Time) Result {
	if len(s.Agents) == 0 {
		return Result{State: Done, At: resetAt}
	}
	after := func(t time.Time) bool { return t.After(resetAt) }
	var ask time.Time
	for i := range s.Agents {
		a := &s.Agents[i]
		if !a.OwnsRunner() && a.Ask != nil && !a.Status.Ended() && after(a.Ask.At) && (ask.IsZero() || a.Ask.At.Before(ask)) {
			ask = a.Ask.At
		}
	}
	if !ask.IsZero() {
		return Result{State: Waiting, At: ask}
	}
	lead := &s.Agents[0]
	if lead.Status == model.Failed && after(lead.StatusAt) {
		return Result{State: Error, Upstream: lead.Upstream, Quota: lead.Quota, ResetsAt: lead.QuotaResetsAt, FailKind: lead.FailKind, FailNote: lead.FailNote, At: lead.StatusAt}
	}
	if lead.Status == model.Active && after(lead.StatusAt) {
		return Result{State: Working, At: lead.StatusAt}
	}
	if lead.Status != model.Stopped {
		// Native CLI members keep the lead working until ChildTTL. Detached
		// task runners stay visible on the card but do not occupy its CLI.
		var since time.Time
		for i := 1; i < len(s.Agents); i++ {
			a := &s.Agents[i]
			if a.Status != model.Active || a.OwnsRunner() {
				continue
			}
			last := latest(a.StatusAt, a.Seen, a.ActivityAt, a.HookAt)
			if after(last) && now.Sub(last) < ChildTTL {
				at := a.StatusAt
				if at.IsZero() {
					at = last
				}
				if since.IsZero() || at.Before(since) {
					since = at
				}
			}
		}
		if !since.IsZero() {
			return Result{State: Working, At: latest(since, resetAt)}
		}
		// Running Claude Workflows keep the run working independent of
		// ChildTTL (a workflow phase or script can run silently past 5m).
		var wfSince time.Time
		for _, w := range s.Workflows {
			if w.Status != model.WorkflowRunning {
				continue
			}
			last := latest(w.Started, w.Updated)
			if after(last) {
				started := w.Started
				if started.IsZero() {
					started = last
				}
				if wfSince.IsZero() || started.Before(wfSince) {
					wfSince = started
				}
			}
		}
		if !wfSince.IsZero() {
			return Result{State: Working, At: latest(wfSince, resetAt)}
		}
	}
	// A finished turn is over when its latest subagent or workflow ends, not
	// only when the lead wrote its own final record: a member or workflow can
	// settle after the lead. Keeping the latest end here makes the completed
	// turn compare against SeenAt at the moment the work really finished.
	doneAt := lead.StatusAt
	for i := 1; i < len(s.Agents); i++ {
		a := &s.Agents[i]
		if a.OwnsRunner() || (a.Status != model.Done && !a.Status.Ended()) {
			continue
		}
		if a.StatusAt.After(resetAt) {
			doneAt = latest(doneAt, a.StatusAt)
		}
	}
	for _, w := range s.Workflows {
		if w.Status == model.WorkflowRunning || w.Status == "" {
			continue
		}
		if end := latest(w.Updated, w.Started); end.After(resetAt) {
			doneAt = latest(doneAt, end)
		}
	}
	if lead.Status == model.Unknown || !after(lead.StatusAt) {
		return Result{State: Done, At: latest(resetAt, doneAt)}
	}
	r := Result{State: Done, Interrupted: lead.Interrupted || lead.Status == model.Stopped, At: doneAt}
	bgOwners := 0
	singleIdx := -1
	for i := range s.Agents {
		if len(s.Agents[i].Background) > 0 {
			bgOwners++
			singleIdx = i
		}
	}
	if bgOwners == 1 {
		for _, task := range s.Agents[singleIdx].Background {
			if after(task.Started) {
				r.Background++
			}
		}
	} else if bgOwners > 1 {
		background := map[string]bool{}
		for i := range s.Agents {
			for id, task := range s.Agents[i].Background {
				if after(task.Started) {
					background[id] = true
				}
			}
		}
		r.Background = len(background)
	}
	return r
}

func latest(ts ...time.Time) time.Time {
	var out time.Time
	for _, t := range ts {
		if t.After(out) {
			out = t
		}
	}
	return out
}

// View is the state a run shows.
type View struct {
	State       State  `json:"state"`
	Interrupted bool   `json:"interrupted"`
	Text        string `json:"stateText"`
	Background  int    `json:"backgroundCommands,omitempty"`
	Upstream    bool   `json:"upstream,omitempty"`
	Quota       bool   `json:"quota,omitempty"`
	// QuotaResetsAt is when an exhausted quota resets (Quota true), omitted
	// when unknown; the server also writes it as resetsClock in the user's
	// zone (FT100-03).
	QuotaResetsAt  time.Time `json:"quotaResetsAt,omitzero"`
	FailKind       string    `json:"failKind,omitempty"` // model, policy, invalid (FT100-02)
	FailNote       string    `json:"failNote,omitempty"` // the card's sentence for it
	StateStartedAt time.Time `json:"stateStartedAt"`     // zero when the run never did anything
	// ErrorAt is the latest failure evidence, even when a second failure
	// arrives before the UI observed the working state in between. loomd
	// keys a 「续跑」 claim by this value (v1.22 review).
	ErrorAt   time.Time `json:"errorAt,omitzero"`
	Unread    bool      `json:"unread"`
	Attention int       `json:"attention"` // 5 waiting, 4 error, 3 stuck, 2 done unseen < 30 min, 1 working, 0 idle
	// Settling is true while a working → other change waits out Debounce;
	// pollers should look again shortly.
	Settling bool `json:"-"`
}

// Tracker debounces a run's state and remembers when the user saw and reset
// it. SeenAt and ResetAt are what to persist; the zero Tracker is ready.
type Tracker struct {
	SeenAt  time.Time
	ResetAt time.Time

	shown     Result
	since     time.Time
	pending   State
	pendingAt time.Time
}

// Update applies a newly derived state at now and returns what to show.
func (t *Tracker) Update(raw Result, now time.Time) View {
	switch {
	case t.shown.State == "":
		t.show(raw, raw.At)
	case raw.State == t.shown.State:
		if raw.State != Working && raw.At.After(t.shown.At) {
			t.shown.At = raw.At
			t.since = latest(raw.At, t.since)
		}
		t.shown.Interrupted, t.shown.Upstream, t.shown.Quota, t.shown.ResetsAt = raw.Interrupted, raw.Upstream, raw.Quota, raw.ResetsAt
		t.shown.FailKind, t.shown.FailNote = raw.FailKind, raw.FailNote
		t.shown.Background = raw.Background
		t.pending = ""
	case t.shown.State == Working && raw.State != Waiting && raw.State != Error:
		if t.pending != raw.State {
			t.pending, t.pendingAt = raw.State, now
		}
		if now.Sub(t.pendingAt) >= Debounce {
			t.show(raw, latest(raw.At, t.since))
		}
	default:
		t.show(raw, latest(raw.At, t.since))
	}
	v := View{State: t.shown.State, Interrupted: t.shown.Interrupted, Text: Text(t.shown), Background: t.shown.Background, Upstream: t.shown.Upstream, Quota: t.shown.Quota, QuotaResetsAt: t.shown.ResetsAt, FailKind: t.shown.FailKind, FailNote: t.shown.FailNote, StateStartedAt: t.since, Settling: t.pending != ""}
	v.Unread = v.State != Working && !t.since.IsZero() && t.since.After(t.SeenAt)
	v.Attention = Attention(v.State, v.Unread, t.since, now)
	return v
}

func (t *Tracker) show(r Result, since time.Time) {
	t.shown, t.since, t.pending = r, since, ""
}

// Seen clears the unread mark: the user focused the run.
func (t *Tracker) Seen(now time.Time) { t.SeenAt = now }

// Reset is the card's 「重置状态」: the run shows done from now and ignores
// earlier evidence, such as a question nobody can answer any more.
func (t *Tracker) Reset(now time.Time) {
	t.ResetAt, t.SeenAt = now, now
	t.show(Result{State: Done, At: now}, now)
}

// Text is the state's label.
func Text(r Result) string {
	switch r.State {
	case Working:
		return "运行中"
	case Waiting:
		return "等你回答"
	case Error:
		switch r.FailKind {
		case "model":
			return "模型不可用"
		case "policy":
			return "被安全策略拦下"
		}
		if r.Quota {
			return "额度用尽"
		}
		if r.Upstream {
			return "上游出错"
		}
		return "出错"
	}
	if r.Background > 0 {
		return fmt.Sprintf("回合结束 · 后台 %d 个命令运行中", r.Background)
	}
	if r.Interrupted {
		return "已中断"
	}
	if r.At.IsZero() {
		return "空闲"
	}
	return "已完成"
}

// Attention ranks runs for the sidebar, tabs and Dock badge:
// waiting > error > stuck (server, v1.22) > done and unseen within 30 minutes
// > working > idle.
func Attention(s State, unread bool, since, now time.Time) int {
	switch {
	case s == Waiting && unread:
		return 5
	case s == Error:
		return 4
	case s == Done && unread && now.Sub(since) < UnreadFor:
		return 2
	case s == Working:
		return 1
	}
	return 0
}
