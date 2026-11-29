package state

import (
	"testing"
	"time"

	"loom/internal/agent/model"
)

// FT173-01: PatrolWaits waits within PatrolWindow since the latest user
// prompt, with no file edited and no work handed out in between, is 「巡视」.
func TestPatrolling(t *testing.T) {
	now := time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC)
	ago := func(m int) time.Time { return now.Add(-time.Duration(m) * time.Minute) }
	waits := func(minutes ...int) []model.ToolResult {
		var out []model.ToolResult
		for _, m := range minutes {
			out = append(out, model.ToolResult{Text: "等待 5 分", At: ago(m), Wait: true})
		}
		return out
	}
	look := model.ToolResult{Text: "$ argo task list", At: ago(12)}
	cat := func(parts ...[]model.ToolResult) []model.ToolResult {
		var out []model.ToolResult
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	for name, tc := range map[string]struct {
		results []model.ToolResult
		turn    time.Time // the latest user prompt
		change  time.Time // the latest file edit
		agent   func(*model.Agent)
		waits   int // 0: not patrolling
		since   time.Time
	}{
		"five waits":                     {results: waits(25, 20, 15, 10, 5), waits: 5, since: ago(25)},
		"looks between waits":            {results: cat(waits(25, 20, 15), []model.ToolResult{look}, waits(10, 5)), waits: 5, since: ago(25)},
		"counts waits older than window": {results: waits(120, 90, 25, 20, 15, 10, 5), waits: 7, since: ago(120)},
		"four waits":                     {results: waits(20, 15, 10, 5)},
		"fifth is older than the window": {results: waits(31, 20, 15, 10, 5)},
		"plain commands are no waits":    {results: []model.ToolResult{look, look, look, look, look}},
		"a user prompt in between":       {results: waits(25, 20, 15, 10, 5), turn: ago(12)},
		"user prompt before the waits":   {results: waits(25, 20, 15, 10, 5), turn: ago(40), waits: 5, since: ago(25)},
		"a file edited in between":       {results: waits(25, 20, 15, 10, 5), change: ago(12)},
		"work handed out in between":     {results: cat(waits(25, 20, 15), []model.ToolResult{{Text: "派出 review", At: ago(12), Dispatch: true}}, waits(10, 5))},
		"a dispatch that also waits":     {results: cat(waits(25, 20, 15, 10), []model.ToolResult{{Text: "等待 5 分", At: ago(7), Wait: true, Dispatch: true}}, waits(5))},
		"a finished turn":                {results: waits(25, 20, 15, 10, 5), agent: func(a *model.Agent) { a.Status = model.Done }},
		"a question to the user":         {results: waits(25, 20, 15, 10, 5), agent: func(a *model.Agent) { a.Ask = &model.Ask{Kind: "question"} }},
	} {
		a := model.Agent{Status: model.Active, StatusAt: now, Seen: now, Results: tc.results}
		if !tc.turn.IsZero() {
			a.UserTurns = []model.Entry{{Time: tc.turn, Text: "跑完就放着", NativeID: "u"}}
		}
		if !tc.change.IsZero() {
			a.Changes = []model.Change{{Path: "/w/x.go", Kind: "update", At: tc.change}}
		}
		if tc.agent != nil {
			tc.agent(&a)
		}
		p, ok := Patrolling(a, now)
		if ok != (tc.waits > 0) || p.Waits != tc.waits || !p.Since.Equal(tc.since) || p.More {
			t.Errorf("%s: %v %+v", name, ok, p)
		}
		// 巡视 is shown, never counted as stuck.
		if s := Stuckness(a, now); s.Suspected {
			t.Errorf("%s: stuck %+v", name, s)
		}
	}
}

// Results keep the latest model.MaxResults calls: a patrol that began before
// them says its count is a lower bound.
func TestPatrollingBeyondTheKeptResults(t *testing.T) {
	now := time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)
	a := model.Agent{Status: model.Active, UserTurns: []model.Entry{{Time: now.Add(-10 * time.Hour), Text: "跑完就放着"}}}
	for i := 0; i < 90; i++ {
		a.Result(model.ToolResult{Text: "等待 5 分", At: now.Add(time.Duration(i-90) * 5 * time.Minute), Wait: true})
	}
	p, ok := Patrolling(a, now)
	if !ok || p.Waits != model.MaxResults || !p.More || !p.Since.Equal(a.Results[0].At) {
		t.Fatalf("truncated patrol = %v %+v", ok, p)
	}
}
