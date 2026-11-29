package server

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/workspace"
)

// Consumed by ios/Argo/Verification/run_lifecycle_checks.py --contracts.
// Use production projections of synthetic snapshots, never live sessions or a
// hand-maintained copy of the server's JSON schema. TestMain isolates HOME/XDG.
func TestIOSContractFixture(t *testing.T) {
	at := time.Date(2026, 11, 15, 12, 0, 0, 123456789, time.UTC)
	cwd := t.TempDir()
	manifest := model.Manifest{ID: "20261115-120000-fixture", WorkspaceID: "w1", CWD: cwd,
		Created: at.Add(-time.Hour), Title: "Pinned audit session",
		Profile: model.Profile{Name: "Fixture Codex", Engine: "codex", Command: "fixture-codex"}}
	base := model.Agent{ID: "fixture-root", Status: model.Done, StatusAt: at,
		Seen: at, Started: at.Add(-time.Minute), Task: "Review application behavior",
		UserTurns: []model.Entry{{Text: "Review application behavior"}, {Text: "Inspect deployment metrics"}}}
	type fixture struct {
		Name string    `json:"name"`
		Card agentCard `json:"card"`
		Team teamView  `json:"team"`
	}
	var cases []fixture
	add := func(name string, lead model.Agent, child *model.Agent, seen bool) {
		snapshot := model.Snapshot{Agents: []model.Agent{lead}}
		if child != nil {
			snapshot.Agents = append(snapshot.Agents, *child)
		}
		team := buildTeam(manifest, "fixture-terminal", snapshot, at.Add(time.Minute), "")
		tracker := state.Tracker{}
		if seen {
			tracker.SeenAt = at.Add(time.Second)
		}
		team.View = tracker.Update(state.Of(snapshot, time.Time{}, at.Add(time.Minute)), at.Add(time.Minute))
		team.Asks = currentAsks(team.Asks, snapshot, time.Time{})
		card := summarize(team)
		if card.LatestTitle == "" || card.LatestTitle == card.Title {
			t.Fatal("fixture must distinguish a saved title from its rename suggestion")
		}
		cases = append(cases, fixture{name, card, team})
	}
	add("renamed-completed", base, nil, true)
	add("completed-unread", base, nil, false)
	interrupted := base
	interrupted.Status, interrupted.Interrupted = model.Stopped, true
	add("stopped-seen", interrupted, nil, true)
	interrupted.Status = model.Done
	add("interrupted-unread", interrupted, nil, false)
	working := base
	working.Status = model.Active
	add("working", working, nil, false)
	waiting := base
	waiting.Status = model.Waiting
	waiting.Ask = &model.Ask{ID: "fixture-question", Kind: "question", Text: "Choose a direction", At: at}
	add("waiting", waiting, nil, false)
	child := waiting
	child.ID, child.ParentID = "fixture-child", base.ID
	add("waiting-child", base, &child, false)
	failed := base
	failed.Status = model.Failed
	add("error", failed, nil, false)
	older, newer := cases[0].Card, cases[0].Card
	older.Run, older.Terminal, older.Updated = "20261115-120000-older000", "fixture-older", at.Truncate(time.Second)
	newer.Run, newer.Terminal, newer.Updated = "20261115-120000-newer000", "fixture-newer", at
	newer.Queued = 2
	fixtures := map[string]any{
		"production-agent-cases": cases,
		"production-workspaces":  []workspaceView{view(workspace.Workspace{ID: "w1", Name: "Fixture workspace", Updated: at})},
		"production-projects":    []workspace.Project{{ID: "p1", Name: "Fixture project", Path: cwd}},
		"production-sort-cases":  []agentCard{older, newer},
		"precision-sort-cases":   iosTimeContractFixture(t, manifest, base),
		"native-tool-fixture":    iosToolContractFixture(t),
	}
	encoded, err := json.Marshal(fixtures)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("ARGO_IOS_CONTRACT_FIXTURE=%s", encoded)
}

// Go's own time.Time comparison supplies the expected order. Updated travels
// through buildTeam and summarize before JSON encoding; Swift must retain that
// order even when two instants collide in Foundation Date's Double storage.
func iosTimeContractFixture(t *testing.T, manifest model.Manifest, lead model.Agent) any {
	t.Helper()
	type precisionCase struct {
		Name     string      `json:"name"`
		Cards    []agentCard `json:"cards"`
		Expected []string    `json:"expected"`
		Equal    bool        `json:"equal"`
	}
	cardAt := func(run string, updated time.Time) agentCard {
		m := manifest
		m.ID, m.Created = run, updated.Add(-time.Hour)
		a := lead
		a.Seen, a.StatusAt, a.Started = updated, updated, updated.Add(-time.Minute)
		snapshot := model.Snapshot{Agents: []model.Agent{a}}
		team := buildTeam(m, run+"-terminal", snapshot, updated.Add(time.Minute), "")
		tracker := state.Tracker{SeenAt: updated.Add(time.Hour)}
		team.View = tracker.Update(state.Of(snapshot, time.Time{}, updated.Add(time.Minute)), updated.Add(time.Minute))
		card := summarize(team)
		if !card.Updated.Equal(updated) || card.Attention != 0 {
			t.Fatalf("production timestamp/attention changed for %s", run)
		}
		return card
	}
	pairs := [][3]string{
		{"nano", "2026-11-15T12:00:00.123456788Z", "2026-11-15T12:00:00.123456789Z"},
		{"nano-variable-width", "2026-11-15T12:00:00.9Z", "2026-11-15T12:00:00.900000001Z"},
		{"whole-fraction", "2026-11-15T12:00:00Z", "2026-11-15T12:00:00.000000001Z"},
		{"cross-second", "2026-11-15T12:00:00.999999999Z", "2026-11-15T12:00:01Z"},
		{"cross-second-offset", "2026-11-15T20:00:00.999999999+08:00", "2026-11-15T12:00:01Z"},
		{"cross-second-offset-nano", "2026-11-15T20:00:00.999999999+08:00", "2026-11-15T08:30:01.000000001-03:30"},
		{"cross-minute", "2026-11-15T12:00:59.999999999Z", "2026-11-15T12:01:00Z"},
		{"cross-hour", "2026-11-15T12:59:59.999999999Z", "2026-11-15T13:00:00Z"},
		{"cross-day", "2026-11-15T23:59:59.999999999Z", "2026-11-16T00:00:00Z"},
		{"cross-month", "2026-11-30T23:59:59.999999999Z", "2026-12-01T00:00:00Z"},
		{"cross-year", "2026-12-31T23:59:59.999999999Z", "2027-01-01T00:00:00Z"},
		{"leap-day-start", "2028-02-28T23:59:59.999999999Z", "2028-02-29T00:00:00Z"},
		{"leap-day-end", "2028-02-29T23:59:59.999999999Z", "2028-03-01T00:00:00Z"},
		{"equal-offset", "2026-11-15T20:00:00.123456789+08:00", "2026-11-15T12:00:00.123456789Z"},
		{"equal-negative-offset", "2026-11-15T08:30:00.123456789-03:30", "2026-11-15T12:00:00.123456789Z"},
		{"equal-whole-offset", "2026-11-15T20:00:00+08:00", "2026-11-15T12:00:00Z"},
		{"equal-zero-offset", "2026-11-15T12:00:00.123456789+00:00", "2026-11-15T12:00:00.123456789Z"},
		{"equal-cross-date", "2026-11-16T01:00:00.999999999+14:00", "2026-11-15T23:00:00.999999999+12:00"},
		{"equal-quarter-hour-offset", "2026-11-15T17:45:00.123456789+05:45", "2026-11-15T08:30:00.123456789-03:30"},
		{"zone-1ns", "2026-11-15T20:00:00.123456788+08:00", "2026-11-15T08:30:00.123456789-03:30"},
	}
	var fixtures []precisionCase
	for index, pair := range pairs {
		first, err := time.Parse(time.RFC3339Nano, pair[1])
		if err != nil {
			t.Fatal(err)
		}
		second, err := time.Parse(time.RFC3339Nano, pair[2])
		if err != nil {
			t.Fatal(err)
		}
		runs := []string{pair[0] + "-first", pair[0] + "-second"}
		if index == 0 {
			runs = []string{"20261115-120000-older000", "20261115-120000-newer000"}
		}
		cards := []agentCard{cardAt(runs[0], first), cardAt(runs[1], second)}
		cards[1].Queued = 2
		expected := []string{runs[0], runs[1]}
		if second.After(first) {
			expected[0], expected[1] = expected[1], expected[0]
		}
		fixtures = append(fixtures, precisionCase{pair[0], cards, expected, first.Equal(second)})
	}
	return fixtures
}

func iosToolContractFixture(t *testing.T) map[string][]map[string]any {
	t.Helper()
	records := map[string][]string{
		"claude": {
			`{"type":"assistant","uuid":"calls","message":{"content":[{"type":"tool_use","id":"call_red","name":"Read","input":{"file_path":"red.swift"}},{"type":"tool_use","id":"call_blue","name":"Read","input":{"file_path":"blue.swift"}}]}}`,
			`{"type":"user","uuid":"results","message":{"content":[{"type":"tool_result","tool_use_id":"call_blue","content":"PASS"},{"type":"tool_result","tool_use_id":"call_red","content":"PASS"}]}}`,
		},
		"codex": {
			`{"type":"response_item","payload":{"type":"function_call","call_id":"call_red","name":"exec_command","arguments":"{\"cmd\":\"cat red.swift\"}"}}`,
			`{"type":"response_item","payload":{"type":"function_call","call_id":"call_blue","name":"exec_command","arguments":"{\"cmd\":\"cat blue.swift\"}"}}`,
			`{"type":"response_item","payload":{"type":"function_call_output","call_id":"call_blue","output":{"output":"PASS","metadata":{"exit_code":0}}}}`,
			`{"type":"response_item","payload":{"type":"function_call_output","call_id":"call_red","output":{"output":"PASS","metadata":{"exit_code":0}}}}`,
		},
	}
	result := map[string][]map[string]any{}
	for engine, native := range records {
		for index, raw := range native {
			var record map[string]any
			if err := json.Unmarshal([]byte(raw), &record); err != nil {
				t.Fatal(err)
			}
			for block, item := range providers.ChatRecord(engine, record) {
				item.Offset = int64(index * 100)
				encoded, err := json.Marshal(item)
				if err != nil {
					t.Fatal(err)
				}
				var bounded map[string]any
				if err := json.Unmarshal(encoded, &bounded); err != nil {
					t.Fatal(err)
				}
				bounded["cursor"] = fmt.Sprintf("%d:%d", item.Offset, block)
				result[engine] = append(result[engine], bounded)
			}
		}
		if len(result[engine]) != 4 {
			t.Fatalf("%s: expected two calls and two results, got %d", engine, len(result[engine]))
		}
	}
	return result
}
