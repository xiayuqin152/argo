package state

import (
	"time"

	"loom/internal/agent/model"
)

// StuckAfter is how long a tool call may stay open, or an active agent may
// stay silent, before the run is marked 「疑似卡住」 (v1.22 卡住检测).
const StuckAfter = 10 * time.Minute

// StuckGrace is how long a call may run past the time it declared (a Bash
// timeout, sleep N, a wait's --timeout) before it is suspected (EX1-02).
const StuckGrace = time.Minute

// StuckAt is how long an open call may run before 「疑似卡住」: StuckAfter,
// or its declared time plus StuckGrace when that is longer.
func StuckAt(expect time.Duration) time.Duration {
	return max(StuckAfter, expect+StuckGrace)
}

// AttentionStuck ranks a suspected stuck run just below error: waiting 5 >
// error 4 > stuck 3 > done unseen 2 > working 1 > idle 0.
const AttentionStuck = 3

// Busy is the tool call an agent started and has not finished.
type Busy struct {
	Tool     string
	Activity string // what it does, as the providers describe it
	Since    time.Time
	Seconds  int
	Count    int // open calls in total; Busy is the oldest timed one
	// Untimed is a hand-off (a member's assignment, a question): it is shown
	// with its elapsed time but never becomes 「疑似卡住」.
	Untimed bool
	// Expect is the time the call declared, Sleep the sleep it starts with;
	// see model.ToolCall.
	Expect, Sleep time.Duration
}

// LoopFailures and LoopWindow define 「原地打转」 (FT7-03): the same action
// failing LoopFailures times within LoopWindow, with no new user prompt and
// no success of that action in between.
const (
	LoopFailures = 6
	LoopWindow   = 30 * time.Minute
)

// Stuck is the v1.22 卡住检测 result for one agent.
type Stuck struct {
	Suspected bool
	// Reason is "tool" (open call too long), "loop" (the same action keeps
	// failing) or "silent" (no hook, no output).
	Reason  string
	Since   time.Time
	Seconds int
	Busy    *Busy // the open call, also while it is still young
	// Action and Failures name a loop: what keeps failing and how often.
	Action   string
	Failures int
	Recent   []Failure // its last LoopRecent failures, oldest first
}

// Stuckness reports how an agent looks at now. A waiting agent is not stuck
// (the user is the one not answering); neither is a finished one. An open
// tool call always yields Busy so the card can show what runs and for how
// long, and becomes a suspected stuck at StuckAt(its declared time). An
// action that keeps failing is a loop (FT7-03). Without an open call, a
// working agent that showed no hook and no native output for
// StuckAfter is suspected of being stuck in silence.
func Stuckness(a model.Agent, now time.Time) Stuck {
	if a.Status != model.Active || a.Ask != nil {
		return Stuck{}
	}
	if len(a.Open) > 0 {
		// A delegated member, a background task or a question lasts as long
		// as the work it hands off: show it, but never call it stuck. Each
		// timed call has its own limit; the first overdue one is the stuck
		// tool, else the oldest timed call is shown.
		timed, found, overdue := a.Open[0], false, false
		for _, o := range a.Open {
			if o.Untimed {
				continue
			}
			if !found {
				timed, found = o, true
			}
			if !o.At.IsZero() && now.Sub(o.At) >= StuckAt(o.Expect) {
				timed, overdue = o, true
				break
			}
		}
		b := &Busy{Tool: timed.Name, Activity: timed.Activity, Since: timed.At, Count: len(a.Open), Untimed: timed.Untimed, Expect: timed.Expect, Sleep: timed.Sleep}
		if !timed.At.IsZero() && now.After(timed.At) {
			b.Seconds = int(now.Sub(timed.At) / time.Second)
		}
		s := Stuck{Busy: b}
		if overdue {
			s.Suspected, s.Reason, s.Since, s.Seconds = true, "tool", timed.At, b.Seconds
		} else if loop, ok := looping(a, now); ok {
			loop.Busy = b
			return loop
		}
		return s
	}
	if loop, ok := looping(a, now); ok {
		return loop
	}
	last := latestNonZero(a.Seen, a.ActivityAt, a.HookAt, a.StatusAt)
	if last.IsZero() || !now.After(last) {
		return Stuck{}
	}
	seconds := int(now.Sub(last) / time.Second)
	if time.Duration(seconds)*time.Second < StuckAfter {
		return Stuck{}
	}
	return Stuck{Suspected: true, Reason: "silent", Since: last, Seconds: seconds}
}

// looping finds 「原地打转」: an action that failed LoopFailures times in a
// row (other actions may come between, a success of it may not) within
// LoopWindow and since the latest user prompt. An action is a call as it was
// made (ToolResult.Action: arguments and directory), so six different files
// failing the same way are six actions; a result without one is its Text.
// Waits do not count. The longest run wins.
func looping(a model.Agent, now time.Time) (Stuck, bool) {
	if len(a.Results) < LoopFailures {
		return Stuck{}, false
	}
	from := now.Add(-LoopWindow)
	if n := len(a.UserTurns); n > 0 && a.UserTurns[n-1].Time.After(from) {
		from = a.UserTurns[n-1].Time
	}
	failedInWindow := 0
	for i := range a.Results {
		r := &a.Results[i]
		if !r.Wait && r.Failed && !r.At.Before(from) && !r.At.After(now) {
			failedInWindow++
		}
	}
	if failedInWindow < LoopFailures {
		return Stuck{}, false
	}
	type run struct {
		text        string // what the card says it is
		count       int
		since, last time.Time
		recent      []Failure
	}
	runs := map[string]*run{}
	for _, r := range a.Results {
		if r.Wait || r.At.Before(from) || r.At.After(now) {
			continue // a wait that ends "not yet" is not a broken attempt
		}
		key := firstNonEmpty(r.Action, r.Text)
		if !r.Failed {
			delete(runs, key)
			continue
		}
		cur := runs[key]
		if cur == nil {
			cur = &run{text: r.Text, since: r.At}
			runs[key] = cur
		}
		cur.count++
		cur.last = r.At
		cur.recent = append(cur.recent, Failure{At: r.At, Error: r.Error})
		if len(cur.recent) > LoopRecent {
			cur.recent = cur.recent[1:]
		}
	}
	var best string
	var top *run
	for key, r := range runs {
		if top == nil || r.count > top.count || r.count == top.count && (r.last.After(top.last) || r.last.Equal(top.last) && key < best) {
			best, top = key, r
		}
	}
	if top == nil || top.count < LoopFailures {
		return Stuck{}, false
	}
	return Stuck{Suspected: true, Reason: "loop", Since: top.since, Seconds: int(now.Sub(top.since) / time.Second), Action: top.text, Failures: top.count, Recent: top.recent}, true
}

// PatrolWaits and PatrolWindow define 「巡视」 (FT173-01): PatrolWaits waits
// within PatrolWindow, since the latest user prompt, with no file edited and
// no work handed out in between.
const (
	PatrolWaits  = 5
	PatrolWindow = 30 * time.Minute
)

// Patrol is an agent that keeps sleeping and looking at its workers. Cards
// show it beside the state; it is never 「疑似卡住」 and never changes the
// attention order.
type Patrol struct {
	Waits int       // waits since it began
	Since time.Time // the first of them
	// More: the oldest kept result is already part of the patrol, so it
	// began before Since and waited more than Waits times.
	More bool
}

// Patrolling reports a 巡视 at now. It begins after the latest user prompt,
// file edit (Changes) or dispatch, whichever is last; other calls between
// the waits (a look at the task list) do not end it.
func Patrolling(a model.Agent, now time.Time) (Patrol, bool) {
	if a.Status != model.Active || a.Ask != nil || len(a.Results) < PatrolWaits {
		return Patrol{}, false
	}
	winStart := now.Add(-PatrolWindow)
	candWaits := 0
	for i := len(a.Results) - 1; i >= 0; i-- {
		r := &a.Results[i]
		if r.Dispatch {
			break
		}
		if r.Wait && !r.At.After(now) && !r.At.Before(winStart) {
			candWaits++
			if candWaits >= PatrolWaits {
				break
			}
		}
	}
	if candWaits < PatrolWaits {
		return Patrol{}, false
	}
	var from time.Time
	if n := len(a.UserTurns); n > 0 {
		from = a.UserTurns[n-1].Time
	}
	for _, c := range a.Changes {
		from = latestNonZero(from, c.At)
	}
	for _, r := range a.Results {
		if r.Dispatch {
			from = latestNonZero(from, r.At)
		}
	}
	var p Patrol
	recent := 0
	for _, r := range a.Results {
		if !r.Wait || !r.At.After(from) || r.At.After(now) {
			continue
		}
		if p.Waits == 0 {
			p.Since = r.At
		}
		p.Waits++
		if now.Sub(r.At) <= PatrolWindow {
			recent++
		}
	}
	if recent < PatrolWaits {
		return Patrol{}, false
	}
	p.More = len(a.Results) >= model.MaxResults && a.Results[0].At.After(from)
	return p, true
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func latestNonZero(ts ...time.Time) time.Time {
	var out time.Time
	for _, t := range ts {
		if t.After(out) {
			out = t
		}
	}
	return out
}

// LoopRecent is how many of a loop's failures it carries (FT129-01).
const LoopRecent = 3

// Failure is one failed attempt of a looping action.
type Failure struct {
	At    time.Time
	Error string
}
