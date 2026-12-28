package providers

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/logrotate"
)

// MarkInterrupted records evidence that nothing of the run runs any more —
// its PTY exited, or the terminal's foreground process went back to the
// shell — so the lead and every unfinished member become done(interrupted).
// Records with a later timestamp still win.
func MarkInterrupted(run string, at time.Time) error {
	return MarkInterruptedContext(context.Background(), run, at)
}

// MarkInterruptedContext lets a retiring watcher leave the hook lock wait.
func MarkInterruptedContext(ctx context.Context, run string, at time.Time) error {
	return store.WithRunLockContext(ctx, run, func() error { return markInterrupted(run, at) })
}

func markInterrupted(run string, at time.Time) error {
	dir, err := store.Dir(run)
	if err != nil {
		return err
	}
	if _, err := store.Manifest(run); err != nil {
		return err
	}
	line, err := json.Marshal(HookEvent{Received: at.UTC(), Event: interruptedEvent})
	if err != nil {
		return err
	}
	line = append(line, '\n')
	return logrotate.Append(filepath.Join(dir, "events.jsonl"), line, HookEventsLog)
}

// maxTombstones bounds optional ended members, including their ancestry.
// Live members, latest rounds waiting for a reply/continuation, and the real
// ancestors and latest family representatives they need are retained separately.
const maxTombstones = 128

// pruneTombstones projects a bounded history without changing task state. Latest
// families get the optional budget before older executions. Keeping a member
// also keeps its recorded ancestors and their latest rounds: neither a missing
// parent nor a historical round may masquerade as the current family state.
// metadata is from this load's verified reads, never another disk read.
func pruneTombstones(s *model.Snapshot, metadata map[string]TaskMeta, selected string) {
	var ended []int
	for i := 1; i < len(s.Agents); i++ {
		if st := s.Agents[i].Status; st.Ended() || st == model.Done {
			ended = append(ended, i)
		}
	}
	if len(ended) <= maxTombstones {
		return
	}
	byID := make(map[string]int, len(s.Agents))
	latest := make(map[string]int)
	meta := func(i int) (TaskMeta, bool) {
		id, task := strings.CutPrefix(s.Agents[i].ID, "task:")
		t, ok := metadata[id]
		return t, task && ok
	}
	for i, a := range s.Agents {
		byID[a.ID] = i
		if t, ok := meta(i); ok {
			family := FamilyID(t)
			previous, exists := latest[family]
			p, _ := meta(previous)
			if !exists || CompareTaskRounds(t.Created, t.ID, p.Created, p.ID) > 0 {
				latest[family] = i
			}
		}
	}
	representative := make([]int, len(s.Agents))
	for i := range s.Agents {
		representative[i] = i
		if t, ok := meta(i); ok {
			representative[i] = latest[FamilyID(t)]
		}
	}
	keep := make([]bool, len(s.Agents))
	// Commit a whole linked group only if it fits. A rejected candidate visits
	// at most budget+1 nodes, even with deep/cyclic native ancestry. Mandatory
	// groups are visited once in total; optional work is O(maxTombstones * N).
	include := func(start, budget int) int {
		if keep[start] {
			return 0
		}
		group := []int{start}
		seen := map[int]bool{start: true}
		for n := 0; n < len(group); n++ {
			if len(group) > budget {
				return 0
			}
			i := group[n]
			add := func(j int) {
				if !keep[j] && !seen[j] {
					seen[j] = true
					group = append(group, j)
				}
			}
			add(representative[i])
			if a := s.Agents[i]; !a.ParentUnrecorded {
				if parent, ok := byID[a.ParentID]; ok {
					add(parent)
				}
			}
		}
		for _, i := range group {
			keep[i] = true
		}
		return len(group)
	}
	keep[0] = true
	for i, a := range s.Agents[1:] {
		i++
		t, _ := meta(i)
		// Match the team's existing done/blocked waiting lifecycle. An ack is
		// receipt, not an answer; normal unacked results get no exemption.
		waiting := t.Status == TaskDone && t.Outcome == OutcomeBlocked && !t.AutoPending && t.AutoNext == "" && TaskAsk(t) != ""
		if !a.Status.Ended() && a.Status != model.Done || a.ID == selected || representative[i] == i && (waiting || t.AutoPending) {
			include(i, len(s.Agents))
		}
	}
	slices.SortFunc(ended, func(a, b int) int {
		if currentA, currentB := representative[a] == a, representative[b] == b; currentA != currentB {
			if currentA {
				return -1
			}
			return 1
		}
		if c := s.Agents[b].StatusAt.Compare(s.Agents[a].StatusAt); c != 0 {
			return c
		}
		return strings.Compare(s.Agents[b].ID, s.Agents[a].ID)
	})
	budget := maxTombstones
	for _, i := range ended {
		if budget == 0 {
			break
		}
		budget -= include(i, budget)
	}
	coverage := model.MemberRetention{}
	count := 0
	for i := range s.Agents {
		if keep[i] {
			count++
		}
		if i == 0 {
			continue
		}
		if representative[i] == i {
			coverage.Total++
			if keep[i] {
				coverage.Retained++
			}
		} else if !keep[i] {
			coverage.OmittedHistory++
		}
	}
	if count == len(s.Agents) {
		return
	}
	// Do not leave discarded transcripts referenced by the backing array.
	leadHasClaudeOTel := len(s.Agents) > 0 && s.Agents[0].Kind == "claude" && s.Agents[0].Usage.Telemetry != nil
	var pruned model.Usage
	hasPruned := false
	kept := make([]model.Agent, 0, count)
	for i, a := range s.Agents {
		if keep[i] {
			kept = append(kept, a)
			continue
		}
		if i > 0 && !(leadHasClaudeOTel && !a.OwnsRunner()) && a.Usage.Telemetry != nil {
			if pruned.Telemetry == nil {
				pruned.Telemetry = &model.TelemetryUsage{}
			}
			t := a.Usage.Telemetry
			pruned.Telemetry.Requests += t.Requests
			pruned.Telemetry.InputTokens += t.InputTokens
			pruned.Telemetry.OutputTokens += t.OutputTokens
			pruned.Telemetry.CacheReadTokens += t.CacheReadTokens
			pruned.Telemetry.CacheCreationTokens += t.CacheCreationTokens
			if len(a.Usage.ByModel) > 0 {
				for _, part := range a.Usage.ByModel {
					pruned.ByModel.Add(part)
				}
			} else {
				pruned.ByModel.Add(model.ModelTokens{
					Model:      a.Usage.Model,
					Input:      t.InputTokens,
					Output:     t.OutputTokens,
					CacheRead:  t.CacheReadTokens,
					CacheWrite: t.CacheCreationTokens,
				})
			}
			hasPruned = true
		}
	}
	s.Agents = kept
	s.MemberRetention = &coverage
	if hasPruned {
		s.PrunedUsage = &pruned
	}
}

// UnmanagedEngine recognises an agent CLI typed by hand in an ordinary
// terminal from the terminal's foreground process name (comm or argv[0]): a
// public catalog command, a profile's command, or a detected wrapper name.
// It returns "" for anything else. Engines other than claude/codex are still
// recognised (as "other") so a manually started OpenCode/Gemini/Crush gets a
// basic state from terminal signals; they have no native team view.
func UnmanagedEngine(process string) string {
	return NewProcessClassifier().engine(process)
}

// upstreamError reports that a native error message comes from the model
// service: a rate limit, an overload, exhausted capacity or a cut-off response.
func upstreamError(text string) bool {
	t := strings.ToLower(text)
	for _, k := range []string{"429", "500", "502", "503", "504", "529", "too many requests", "rate limit", "overloaded", "at capacity", "capacity unavailable", "capacity is unavailable", "high demand", "service unavailable", "bad gateway", "stream disconnected", "stream error", "upstream", "usage limit", "quota"} {
		if strings.Contains(t, k) {
			return true
		}
	}
	return false
}

// upstreamFailureKinds are Claude's StopFailure error kinds that come from the
// model service and may clear up on their own. The other kinds (authentication,
// billing, invalid request, model not found, output limit, …) need the user, so
// they are a plain error: automatic 「继续」 cannot fix them.
var upstreamFailureKinds = map[string]bool{
	"rate_limit":   true,
	"overloaded":   true,
	"server_error": true,
	"unknown":      true,
}

func upstreamFailureKind(kind string) bool {
	return upstreamFailureKinds[strings.ToLower(strings.TrimSpace(kind))]
}
