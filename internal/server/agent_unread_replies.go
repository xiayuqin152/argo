package server

import (
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
)

// unreadReplyCount counts the lead's final replies completed after the user
// last saw or reset the run. It is only meaningful on a done, unread card: the
// existing done/unread/attention state is never changed here, and an
// unconfirmed count returns 0 so callers keep the unread signal without
// inventing an exact number.
//
// The count uses only the parsed snapshot: each genuine user turn is split by
// the same helper as the answer view, so tool steps, commentary/progress,
// duplicate streaming segments and several segments of one answer stay one
// reply per turn. A full bounded window whose oldest item is not before the
// boundary, an unknown entry owner, or a truncated step window makes the count
// unconfirmed.
func unreadReplyCount(m model.Manifest, snap model.Snapshot, v teamView, seenAt, resetAt time.Time) int {
	if v.State != state.Done || !v.Unread || m.Profile.Engine == "other" || v.autoContinueHeld || len(snap.Agents) == 0 {
		return 0
	}
	lead := snap.Agents[0]
	if lead.ParentID != "" || lead.OwnsRunner() || lead.AutoContinueHeld {
		return 0
	}
	base := maxTime(seenAt, resetAt)
	if m.Resume {
		// A resumed run reads the whole native session from its start; only
		// replies after this run began are candidates for its unread preview.
		floor := maxTime(m.Created, snap.Launched)
		if floor.IsZero() {
			if base.IsZero() {
				return 0
			}
		} else {
			base = maxTime(base, floor)
		}
	}
	if !snap.Cleared.IsZero() {
		base = maxTime(base, snap.Cleared)
	}
	if to := v.HandedTo; to != nil && !to.At.IsZero() {
		base = maxTime(base, to.At)
	}
	// A full window whose oldest item is not before the boundary may have
	// dropped unread items after it. Mirror turnWindow's conservative test.
	if len(lead.Entries) >= model.MaxEntries && !lead.Entries[0].Time.Before(base) {
		return 0
	}
	if len(lead.UserTurns) >= model.MaxUserTurns && !lead.UserTurns[0].Time.Before(base) {
		return 0
	}

	// splitTurn attributes owned records by pointer. A time-only record could
	// otherwise be attributed to several prompts. Keep just the unread flag
	// whenever a candidate cannot be assigned to exactly one visible turn.
	candidates := make(map[*model.PromptRef]bool)
	for i := range lead.Entries {
		e := &lead.Entries[i]
		if e.Role != "assistant" || e.Commentary || !e.Time.After(base) {
			continue
		}
		if e.Owner == nil || e.Owner.Detached {
			return 0
		}
		candidates[e.Owner] = true
	}
	count := 0
	for k := 0; k <= len(lead.UserTurns) && len(candidates) != 0; k++ {
		a := lead
		if k < len(lead.UserTurns) {
			if !candidates[lead.UserTurns[k].Owner] {
				continue
			}
			if k+1 < len(lead.UserTurns) || lead.Unindexed != nil {
				a.UserTurns, a.Unindexed = lead.UserTurns[:k+1], nil
				a.Status, a.Interrupted = model.Unknown, false
			}
		} else if a.Unindexed == nil || !candidates[a.Unindexed.Owner] {
			break
		}
		delete(candidates, a.LatestPrompt().Owner)
		_, _, answer, final := splitTurn(a, false)
		if !final || len(answer) == 0 {
			continue
		}
		last := &answer[len(answer)-1]
		if !last.Time.After(base) {
			continue
		}
		if len(lead.Steps) >= model.MaxSteps && entryBefore(last, &lead.Steps[0]) {
			return 0 // older steps after the answer may have been dropped
		}
		count++
	}
	if len(candidates) != 0 {
		return 0 // a turn is outside the retained window
	}
	return count
}
