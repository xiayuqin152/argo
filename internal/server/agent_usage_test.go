package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
)

func TestUsageViewCarriesCacheLimitsAndWarningLevels(t *testing.T) {
	t.Parallel()
	u := model.Usage{Context: 800, Window: 1000, Compactions: 2, Source: "statusline",
		Cache:  &model.PromptCache{Warm: true, Observed: true, HitRatio: 0.82, Requests: 5, Misses: 1, MissCause: "ttl"},
		Limits: []model.Limit{{Kind: "five_hour", Percent: 84, ResetsAt: time.Now().Add(time.Hour)}},
	}
	v := usage(u)
	if v.Percent != 80 || v.Level != 0 || v.Compactions != 2 || v.Source != "statusline" {
		t.Fatalf("usage = %+v", v)
	}
	if v.Cache == nil || !v.Cache.Warm || v.Cache.HitRatio != 0.82 || v.Cache.MissCause != "ttl" {
		t.Fatalf("cache = %+v", v.Cache)
	}
	if len(v.Limits) != 1 || v.Limits[0].Kind != "five_hour" || v.Limits[0].Percent != 84 {
		t.Fatalf("limits = %+v", v.Limits)
	}
	// v1.22: over 80% is yellow, near the limit is the stronger level.
	if got := usage(model.Usage{Context: 810, Window: 1000}); got.Level != 1 || got.Percent != 81 {
		t.Fatalf("81%% = %+v", got)
	}
	// Exactly over 80% can round down to 80 and must still be yellow.
	if got := usage(model.Usage{Context: 801, Window: 1000}); got.Level != 1 || got.Percent != 80 {
		t.Fatalf("80.1%% = %+v", got)
	}
	if got := usage(model.Usage{Context: 950, Window: 1000}); got.Level != 2 {
		t.Fatalf("95%% = %+v", got)
	}
	// Missing data stays missing: -1 percent, no cache, no limits.
	if got := usage(model.Usage{Context: 1234}); got.Percent != -1 || got.Level != 0 || got.Cache != nil || got.Limits != nil {
		t.Fatalf("unknown window = %+v", got)
	}
}

// contextPercentCases is shared with web/dev/test/usage.test.mjs, so the
// server's percentage and the page's fallback for a server that omits it
// cannot drift apart. Each case cites where the expected figure comes from.
type contextPercentCase struct {
	Name    string `json:"name"`
	Source  string `json:"source"`
	Context int    `json:"context"`
	Window  int    `json:"window"`
	Percent int    `json:"percent"`
	Level   int    `json:"level"`
}

func loadContextPercentCases(t *testing.T) []contextPercentCase {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "context-percent.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Cases []contextPercentCase `json:"cases"`
	}
	if err := json.Unmarshal(b, &f); err != nil || len(f.Cases) == 0 {
		t.Fatalf("context-percent.json: %v (%d cases)", err, len(f.Cases))
	}
	return f.Cases
}

// TestUsageViewContextPercentMatchesEachCLI: Codex's footer and status line
// derive from TokenUsage::percent_of_context_window_remaining (openai/codex
// codex-rs/protocol/src/protocol.rs, BASELINE_TOKENS = 12000); Claude Code's
// used_percentage counts input tokens only. The user's real Codex session at
// 73,898 / 475,000 showed 16% here and 13% in Codex.
func TestUsageViewContextPercentMatchesEachCLI(t *testing.T) {
	t.Parallel()
	for _, c := range loadContextPercentCases(t) {
		got := usage(model.Usage{Context: c.Context, Window: c.Window, Source: c.Source})
		if got.Percent != c.Percent || got.Level != c.Level {
			t.Errorf("%s: %s %d/%d = %d%% level %d, want %d%% level %d", c.Name, c.Source, c.Context, c.Window, got.Percent, got.Level, c.Percent, c.Level)
		}
	}
}

// TestCodexContextUsedPercentRoundsTheRemainingShare: Codex rounds the share
// that is left and the used share is its complement, so at an exact half the
// two directions part: left 86.5% rounds to 87, used shows 13, whereas
// rounding the used 13.5% itself would give 14.
func TestCodexContextUsedPercentRoundsTheRemainingShare(t *testing.T) {
	t.Parallel()
	// window 12200 → effective 200; context 12027 → used 27, left 173/200 = 86.5%.
	if got := codexContextUsedPercent(12027, 12200); got != 13 {
		t.Fatalf("used share at left 86.5%% = %d, want 13 (Codex rounds the left share)", got)
	}
	if got := usage(model.Usage{Context: 12027, Window: 12200, Source: "codex"}).Percent; got != 13 {
		t.Fatalf("usage() = %d, want 13", got)
	}
}

// TestUsageViewCarriesCompactionNote: an unknown (-1) count keeps its reason
// so the popover can explain the dash instead of presenting a bare unknown.
func TestUsageViewCarriesCompactionNote(t *testing.T) {
	t.Parallel()
	v := usage(model.Usage{Compactions: -1, CompactionNote: "首次全量扫描达到上限（2s 或 64MB），未读完整个会话文件", Source: "codex"})
	if v.Compactions != -1 || v.CompactionNote == "" {
		t.Fatalf("compaction note lost: %+v", v)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"compactionNote":`) {
		t.Fatalf("note missing from JSON: %s", b)
	}
	// A known count carries no note.
	if got := usage(model.Usage{Compactions: 3, Source: "codex"}); got.Compactions != 3 || got.CompactionNote != "" {
		t.Fatalf("known count = %+v", got)
	}
}

func TestBusyStuckReportsLeadToolAndMemberSilence(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	lead := model.Agent{ID: "lead", Status: model.Active, StatusAt: now.Add(-time.Minute), Open: []model.ToolCall{{ID: "c1", Name: "Bash", Activity: "跑测试", At: now.Add(-11 * time.Minute)}}}
	member := model.Agent{ID: "w", ParentID: "lead", Name: "worker", Status: model.Active, StatusAt: now.Add(-time.Minute)}
	snap := model.Snapshot{Agents: []model.Agent{lead, member}}
	busy, stuck := busyStuck(snap, now)
	if busy == nil || busy.Tool != "Bash" || busy.Activity != "跑测试" || busy.Seconds != 660 || busy.Agent != "" {
		t.Fatalf("busy = %+v", busy)
	}
	if stuck == nil || !stuck.Suspected || stuck.Reason != "tool" || stuck.Agent != "" {
		t.Fatalf("stuck = %+v", stuck)
	}

	// A lead waiting on its member (a hand-off) shows the member's stuck
	// call, with the member's name, not the lead's hand-off.
	handoff := lead
	handoff.Open = []model.ToolCall{{ID: "h1", Name: "Agent", Activity: "派出 worker", At: now.Add(-20 * time.Minute), Untimed: true}}
	slow := member
	slow.Open = []model.ToolCall{{ID: "c2", Name: "Bash", Activity: "$ make e2e", At: now.Add(-12 * time.Minute)}}
	busy, stuck = busyStuck(model.Snapshot{Agents: []model.Agent{handoff, slow}}, now)
	if busy == nil || busy.Agent != "worker" || busy.Tool != "Bash" || busy.Untimed || stuck == nil || stuck.Agent != "worker" || stuck.Reason != "tool" {
		t.Fatalf("member stuck behind a hand-off: %+v %+v", busy, stuck)
	}

	// Without an open call a silent member is stuck, and it is reported with
	// its member name.
	lead.Open = nil
	lead.StatusAt = now.Add(-time.Minute)
	lead.HookAt = now.Add(-time.Minute)
	member.StatusAt = now.Add(-20 * time.Minute)
	member.Seen = now.Add(-20 * time.Minute)
	busy, stuck = busyStuck(model.Snapshot{Agents: []model.Agent{lead, member}}, now)
	if busy != nil || stuck == nil || stuck.Reason != "silent" || stuck.Agent != "worker" {
		t.Fatalf("member silent stuck: %+v %+v", busy, stuck)
	}
}

func TestBuildTeamAndCardShowUsageAndStuck(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	m := model.Manifest{ID: "run", CWD: "/repo", Profile: model.Profile{Name: "claude", Engine: "claude", Command: "claude"}}
	snap := model.Snapshot{Revision: "rev", Agents: []model.Agent{{
		ID: "lead", Status: model.Active, StatusAt: now.Add(-time.Minute), Activity: "跑测试", ActivityAt: now.Add(-time.Minute),
		Usage: model.Usage{Context: 900, Window: 1000, Compactions: 3, Cache: &model.PromptCache{HitRatio: 0.9}, Limits: []model.Limit{{Kind: "five_hour", Percent: 82}}},
		Open:  []model.ToolCall{{ID: "c1", Name: "Bash", Activity: "跑测试", At: now.Add(-11 * time.Minute)}},
	}}}
	v := buildTeam(m, "t1", snap, now, "")
	if v.Usage.Percent != 90 || v.Usage.Level != 1 || v.Usage.Compactions != 3 || v.Usage.Cache == nil || len(v.Usage.Limits) != 1 {
		t.Fatalf("team usage = %+v", v.Usage)
	}
	if v.Busy == nil || v.Busy.Tool != "Bash" || v.Stuck == nil || !v.Stuck.Suspected {
		t.Fatalf("team stuck = %+v %+v", v.Busy, v.Stuck)
	}
	card := summarize(v)
	if card.Usage.Percent != 90 || card.Busy == nil || card.Stuck == nil {
		t.Fatalf("card = %+v", card)
	}
	// The stuck run ranks below error but above a plain working one.
	attention := state.AttentionStuck
	if attention >= state.Attention(state.Error, false, now, now) || attention <= state.Attention(state.Working, false, now, now) {
		t.Fatal("stuck attention is not between error and working")
	}
}

// A tool call open for longer than StuckAfter ranks the working run as stuck
// (after error, before done-unread and working) on the real card, and its
// PostToolUse brings it back to working. A hand-off never does.
func TestStuckRunRanksAfterErrorThroughTheAPI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	write(t, filepath.Join(bin, "fakecc"), "#!/bin/sh\nexec sleep 60\n")
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[{"name":"Fake CC","engine":"claude","command":"fakecc"}]}`)
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": m.RootSessionID, "source": "startup"})
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": m.RootSessionID})
	waitCard(t, e, ws, run, func(c agentCard) bool { return c.State == state.Working && c.Attention == 1 })

	// An event written 11 minutes ago, as the hook would have written it.
	appendEvent := func(ev providers.HookEvent) {
		t.Helper()
		dir, err := store.Dir(run)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(ev)
		f, err := os.OpenFile(filepath.Join(dir, "events.jsonl"), os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-11 * time.Minute).UTC()
	appendEvent(providers.HookEvent{Received: old, Event: "PreToolUse", SessionID: m.RootSessionID, Tool: "Agent", ToolUseID: "hand-off", Activity: "派出 审查"})
	c := waitCard(t, e, ws, run, func(c agentCard) bool { return c.Busy != nil })
	if c.Attention != 1 || c.Stuck != nil || !c.Busy.Untimed || c.Busy.Seconds < 600 {
		t.Fatalf("a long hand-off is not stuck: attention %d %+v %+v", c.Attention, c.Busy, c.Stuck)
	}
	appendEvent(providers.HookEvent{Received: old, Event: "PreToolUse", SessionID: m.RootSessionID, Tool: "Bash", ToolUseID: "slow", Activity: "go test ./..."})
	c = waitCard(t, e, ws, run, func(c agentCard) bool { return c.Stuck != nil })
	if c.State != state.Working || c.Attention != state.AttentionStuck || c.Stuck.Reason != "tool" || c.Busy == nil || c.Busy.Tool != "Bash" || c.Busy.Untimed {
		t.Fatalf("stuck card: attention %d %+v %+v %+v", c.Attention, c.View, c.Busy, c.Stuck)
	}
	// FT146-02: the Mac's update reminder reads the suspicion from the
	// attention snapshot, with the time it started.
	stuckSince := func() time.Time {
		var snap struct {
			Agents []struct {
				Run        string    `json:"run"`
				StuckSince time.Time `json:"stuckSince"`
			} `json:"agents"`
		}
		e.api(http.MethodGet, "/api/attention", nil, &snap)
		for _, a := range snap.Agents {
			if a.Run == run {
				return a.StuckSince
			}
		}
		t.Fatalf("run %s missing from attention", run)
		return time.Time{}
	}
	if got := stuckSince(); !got.Equal(c.Stuck.Since) || got.IsZero() {
		t.Fatalf("attention stuckSince = %v, want %v", got, c.Stuck.Since)
	}
	sendHook(t, map[string]any{"hook_event_name": "PostToolUse", "session_id": m.RootSessionID, "tool_name": "Bash", "tool_use_id": "slow"})
	c = waitCard(t, e, ws, run, func(c agentCard) bool { return c.Stuck == nil })
	if got := stuckSince(); !got.IsZero() {
		t.Fatalf("stuckSince after the call ended: %v", got)
	}
	if c.Attention != 1 || c.Busy == nil || c.Busy.Tool != "Agent" {
		t.Fatalf("after PostToolUse: attention %d %+v %+v", c.Attention, c.Busy, c.Stuck)
	}
}

// EX1-02: the page gets the declared time and the starting sleep in seconds,
// so it can count down and apply the same stuck limit.
func TestBusyViewCarriesDeclaredWait(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(newBusyView(&state.Busy{Tool: "Bash", Activity: "等待 5 分", Expect: 30 * time.Minute, Sleep: 5 * time.Minute}, ""))
	if err != nil || !strings.Contains(string(b), `"expect":1800,"sleep":300`) {
		t.Fatalf("busy JSON = %s %v", b, err)
	}
	if b, _ := json.Marshal(newBusyView(&state.Busy{Tool: "Read"}, "")); strings.Contains(string(b), "expect") || strings.Contains(string(b), "sleep") {
		t.Fatalf("undeclared call JSON = %s", b)
	}
}

// FT7-03: a loop reaches the card with what keeps failing and how often, and
// a failed step is marked fail whatever its text says.
func TestLoopReachesTheCardAndTheSteps(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	var results []model.ToolResult
	for i := range 7 {
		results = append(results, model.ToolResult{Text: "跑测试 ./x", At: now.Add(time.Duration(i-20) * time.Minute), Failed: true})
	}
	a := model.Agent{ID: "lead", Status: model.Active, StatusAt: now, Seen: now, Results: results}
	_, stuck := busyStuck(model.Snapshot{Agents: []model.Agent{a}}, now)
	b, _ := json.Marshal(stuck)
	if !strings.Contains(string(b), `"reason":"loop"`) || !strings.Contains(string(b), `"action":"跑测试 ./x","failures":7`) {
		t.Fatalf("stuck JSON = %s", b)
	}
	steps := recentSteps([]model.Entry{{Text: "跑测试 ./x", Failed: true}, {Text: "改 y.go"}}, 8)
	if steps[1].Mark != "fail" || steps[0].Mark != "edit" {
		t.Fatalf("steps = %+v", steps)
	}
}

// FT173-01: the lead's 巡视 reaches the team view and the card; a member's
// waits do not (the 「停止巡视」 message goes to the lead's terminal).
func TestTeamAndCardShowTheLeadsPatrol(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC)
	var waits []model.ToolResult
	for _, m := range []int{25, 20, 15, 10, 5} {
		waits = append(waits, model.ToolResult{Text: "等待 5 分", At: now.Add(-time.Duration(m) * time.Minute), Wait: true})
	}
	m := model.Manifest{ID: "run", CWD: "/repo", Profile: model.Profile{Name: "claude", Engine: "claude", Command: "claude"}}
	lead := model.Agent{ID: "lead", Status: model.Active, StatusAt: now, Seen: now, Results: waits}
	member := model.Agent{ID: "m", ParentID: "lead", Name: "worker", Status: model.Active, StatusAt: now, Seen: now, Results: waits}
	v := buildTeam(m, "t1", model.Snapshot{Agents: []model.Agent{lead, member}}, now, "")
	want := patrolView{Waits: 5, Since: now.Add(-25 * time.Minute), Seconds: 25 * 60}
	if v.Patrol == nil || *v.Patrol != want || v.Stuck != nil {
		t.Fatalf("team patrol = %+v stuck %+v", v.Patrol, v.Stuck)
	}
	if card := summarize(v); card.Patrol == nil || *card.Patrol != want {
		t.Fatalf("card patrol = %+v", card.Patrol)
	}
	if v := buildTeam(m, "t1", model.Snapshot{Agents: []model.Agent{{ID: "lead", Status: model.Active, StatusAt: now, Seen: now}, member}}, now, ""); v.Patrol != nil {
		t.Fatalf("a member's waits made the lead patrol: %+v", v.Patrol)
	}
}

// FT149-03: a resume's SessionStart re-cache record reaches the card's usage
// and the restore service's RunUsage (「全部续接」's cost).
func TestResumeRecacheReachesTheCardAndRunUsage(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	write(t, filepath.Join(filepath.Dir(e.s.Exe), "fakecc"), "#!/bin/sh\nexec sleep 60\n")
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[{"name":"Fake CC","engine":"claude","command":"fakecc"}]}`)
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", run)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": m.RootSessionID, "source": "resume",
		"seconds_since_last_response": 7205, "context_tokens": 480240, "prompt_cache_likely_expired": true, "estimated_cache_write_usd": 1.8009})
	c := waitCard(t, e, ws, run, func(c agentCard) bool { return c.Usage.Recache != nil })
	if r := c.Usage.Recache; r.Tokens != 480240 || r.Idle == nil || *r.Idle != 7205 || r.Expired == nil || !*r.Expired || r.USD == nil || *r.USD != 1.8009 {
		t.Fatalf("card recache = %+v", r)
	}
	u, ok := e.s.RunUsage(run, time.Now().Add(time.Second))
	if !ok || u.Recache == nil || u.Recache.Tokens != 480240 {
		t.Fatalf("RunUsage = %+v %v", u, ok)
	}
	if _, ok := e.s.RunUsage("no-such-run", time.Now()); ok {
		t.Fatal("RunUsage of an unknown run reported a usage")
	}
}
