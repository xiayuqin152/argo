package state

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func TestStucknessOpenToolAndSilence(t *testing.T) {
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	active := model.Agent{Status: model.Active, StatusAt: now.Add(-time.Minute), Seen: now.Add(-time.Minute)}

	if s := Stuckness(model.Agent{Status: model.Done}, now); s.Suspected || s.Busy != nil {
		t.Fatalf("finished agent looks stuck: %+v", s)
	}
	if s := Stuckness(model.Agent{Status: model.Waiting, Ask: &model.Ask{}}, now); s.Suspected || s.Busy != nil {
		t.Fatalf("waiting agent looks stuck: %+v", s)
	}

	// An open call is shown at once with its elapsed time, and suspected at
	// StuckAfter.
	for _, tc := range []struct {
		age       time.Duration
		suspected bool
	}{{9 * time.Minute, false}, {10 * time.Minute, true}, {11 * time.Minute, true}} {
		a := active
		a.Open = []model.ToolCall{{ID: "t1", Name: "Bash", Activity: "跑测试", At: now.Add(-tc.age)}}
		s := Stuckness(a, now)
		if s.Busy == nil || s.Busy.Tool != "Bash" || s.Busy.Seconds != int(tc.age/time.Second) {
			t.Fatalf("busy = %+v", s.Busy)
		}
		if s.Suspected != tc.suspected || (tc.suspected && (s.Reason != "tool" || !s.Since.Equal(now.Add(-tc.age)))) {
			t.Fatalf("age %s: %+v", tc.age, s)
		}
	}

	// No open call: no hook and no output for StuckAfter is silent stuck.
	a := active
	a.StatusAt = now.Add(-20 * time.Minute)
	a.Seen = now.Add(-11 * time.Minute)
	a.ActivityAt = now.Add(-20 * time.Minute)
	a.HookAt = now.Add(-12 * time.Minute)
	if s := Stuckness(a, now); !s.Suspected || s.Reason != "silent" || s.Seconds != 11*60 || s.Busy != nil {
		t.Fatalf("silent stuck = %+v", s)
	}
	a.HookAt = now.Add(-time.Minute) // a hook is evidence of life
	if s := Stuckness(a, now); s.Suspected {
		t.Fatalf("recent hook still stuck: %+v", s)
	}
	a.HookAt = now.Add(-11 * time.Minute)
	a.Seen = now.Add(-time.Second)
	if s := Stuckness(a, now); s.Suspected {
		t.Fatalf("recent output still stuck: %+v", s)
	}
	// A delegated member lasts as long as its assignment: shown, not stuck.
	a = active
	a.Open = []model.ToolCall{{ID: "agent", Name: "Agent", Activity: "分派任务", At: now.Add(-30 * time.Minute), Untimed: true}}
	if s := Stuckness(a, now); s.Busy == nil || s.Busy.Tool != "Agent" || s.Suspected {
		t.Fatalf("long delegation = %+v", s)
	}

	// A stuck member outranks its activity text: the oldest open call is the
	// one reported.
	a.Open = []model.ToolCall{{ID: "a", Name: "Bash", At: now.Add(-12 * time.Minute)}, {ID: "b", Name: "Read", At: now.Add(-time.Second)}}
	s := Stuckness(a, now)
	if s.Busy == nil || s.Busy.Tool != "Bash" || s.Busy.Count != 2 || !s.Suspected {
		t.Fatalf("parallel calls = %+v", s)
	}
	// An untimed call does not hide a timed one.
	a.Open = []model.ToolCall{{ID: "agent", Name: "Agent", At: now.Add(-time.Minute), Untimed: true}, {ID: "bash", Name: "Bash", At: now.Add(-12 * time.Minute)}}
	if s := Stuckness(a, now); s.Busy == nil || s.Busy.Tool != "Bash" || !s.Suspected {
		t.Fatalf("timed call behind a delegation = %+v", s)
	}
}

// EX1-02: a call that declared a longer time (a Bash timeout, sleep N, a
// wait's --timeout) is suspected only past that time plus StuckGrace.
func TestStucknessWaitsForTheDeclaredTime(t *testing.T) {
	now := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	active := model.Agent{Status: model.Active, StatusAt: now, Seen: now}
	for _, tc := range []struct {
		expect, age time.Duration
		suspected   bool
	}{
		{2 * time.Minute, 10 * time.Minute, true}, // a short limit keeps StuckAfter
		{30 * time.Minute, 20 * time.Minute, false},
		{30 * time.Minute, 30*time.Minute + 59*time.Second, false},
		{30 * time.Minute, 31 * time.Minute, true},
	} {
		a := active
		a.Open = []model.ToolCall{{ID: "w", Name: "Bash", At: now.Add(-tc.age), Expect: tc.expect, Sleep: time.Minute}}
		s := Stuckness(a, now)
		if s.Suspected != tc.suspected || s.Busy == nil || s.Busy.Expect != tc.expect || s.Busy.Sleep != time.Minute {
			t.Errorf("expect %s age %s: %+v busy %+v", tc.expect, tc.age, s, s.Busy)
		}
	}
	// A long declared wait does not hide a younger call that is overdue.
	a := active
	a.Open = []model.ToolCall{{ID: "wait", Name: "Bash", At: now.Add(-20 * time.Minute), Expect: time.Hour}, {ID: "test", Name: "Bash", Activity: "跑测试", At: now.Add(-12 * time.Minute)}}
	if s := Stuckness(a, now); !s.Suspected || s.Busy.Activity != "跑测试" || s.Seconds != 12*60 {
		t.Fatalf("overdue call behind a long wait = %+v busy %+v", s, s.Busy)
	}
}

// FT7-03: the same action failing LoopFailures times within LoopWindow, with
// no user prompt and no success of it in between, is 「原地打转」.
func TestStucknessSpotsALoop(t *testing.T) {
	now := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	ago := func(m int) time.Time { return now.Add(-time.Duration(m) * time.Minute) }
	fail := func(text string, minutes ...int) []model.ToolResult {
		var out []model.ToolResult
		for _, m := range minutes {
			out = append(out, model.ToolResult{Text: text, At: ago(m), Failed: true})
		}
		return out
	}
	waits := func(rs []model.ToolResult) []model.ToolResult {
		for i := range rs {
			rs[i].Wait = true
		}
		return rs
	}
	test := "跑测试 ./x"
	ok := model.ToolResult{Text: test, At: ago(13)}
	edit := model.ToolResult{Text: "改 x.go", At: ago(13)}
	cat := func(parts ...[]model.ToolResult) []model.ToolResult {
		var out []model.ToolResult
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	for name, tc := range map[string]struct {
		results  []model.ToolResult
		turn     time.Time // the latest user prompt
		open     []model.ToolCall
		reason   string
		failures int
	}{
		"six failures":                     {results: fail(test, 25, 20, 15, 10, 5, 1), reason: "loop", failures: 6},
		"edits in between still loop":      {results: cat(fail(test, 25, 20, 15), []model.ToolResult{edit}, fail(test, 10, 5, 1)), reason: "loop", failures: 6},
		"five failures":                    {results: fail(test, 20, 15, 10, 5, 1)},
		"one is older than the window":     {results: fail(test, 31, 20, 15, 10, 5, 1)},
		"a user prompt in between":         {results: fail(test, 25, 20, 15, 10, 5, 1), turn: ago(12)},
		"a success in between":             {results: cat(fail(test, 25, 20, 15), []model.ToolResult{ok}, fail(test, 10, 5, 1))},
		"different actions":                {results: cat(fail(test, 25, 20, 15), fail("跑测试 ./y", 10, 5, 1))},
		"a poll that is not done yet":      {results: waits(fail("等待 2 分", 25, 20, 15, 10, 5, 1))},
		"a young open call keeps the loop": {results: fail(test, 25, 20, 15, 10, 5, 1), open: []model.ToolCall{{ID: "c", Name: "Bash", At: ago(0)}}, reason: "loop", failures: 6},
		"an overdue call is the tool":      {results: fail(test, 25, 20, 15, 10, 5, 1), open: []model.ToolCall{{ID: "c", Name: "Bash", At: ago(11)}}, reason: "tool"},
	} {
		a := model.Agent{Status: model.Active, StatusAt: now, Seen: now, Results: tc.results, Open: tc.open}
		if !tc.turn.IsZero() {
			a.UserTurns = []model.Entry{{Time: tc.turn, Text: "再试试别的办法", NativeID: "u"}}
		}
		s := Stuckness(a, now)
		if s.Reason != tc.reason || s.Suspected != (tc.reason != "") || (tc.reason == "loop" && (s.Action != test || s.Failures != tc.failures || !s.Since.Equal(ago(25)) || s.Seconds != 25*60)) {
			t.Errorf("%s: %+v", name, s)
		}
		if len(tc.open) > 0 && s.Busy == nil {
			t.Errorf("%s: the open call is not shown", name)
		}
	}
	// A finished or waiting agent is not looping.
	done := model.Agent{Status: model.Done, Results: fail(test, 25, 20, 15, 10, 5, 1)}
	if s := Stuckness(done, now); s.Suspected {
		t.Fatalf("finished agent loops: %+v", s)
	}
}

// The loop that still runs is reported even after another one was fixed.
func TestStucknessLoopSurvivesAnotherFixedLoop(t *testing.T) {
	now := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	var results []model.ToolResult
	for i := 0; i < 7; i++ {
		results = append(results, model.ToolResult{Text: "A", At: now.Add(time.Duration(i-28) * time.Minute), Failed: true})
	}
	for i := 0; i < 8; i++ {
		results = append(results, model.ToolResult{Text: "B", At: now.Add(time.Duration(i-20) * time.Minute), Failed: true})
	}
	results = append(results, model.ToolResult{Text: "B", At: now.Add(-time.Minute)})
	s := Stuckness(model.Agent{Status: model.Active, StatusAt: now, Seen: now, Results: results}, now)
	if s.Reason != "loop" || s.Action != "A" || s.Failures != 7 {
		t.Fatalf("loop after B was fixed = %+v", s)
	}
}

// An action is what a call was given, not how it is worded: the same summary
// over six different arguments is six actions, each failing once; one action
// worded differently is still one. A success ends only its own action.
// Mutation: key the run by the result's Text → red.
func TestStucknessCountsActionsNotWordings(t *testing.T) {
	now := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	ago := func(m int) time.Time { return now.Add(-time.Duration(m) * time.Minute) }
	r := func(text, action string, failed bool, m int) model.ToolResult {
		return model.ToolResult{Text: text, Action: action, Failed: failed, At: ago(m)}
	}
	var different, same, reworded []model.ToolResult
	for i, m := range []int{25, 20, 15, 10, 5, 1} {
		different = append(different, r("看 git diff", fmt.Sprintf("a%d", i), true, m))
		same = append(same, r("看 git diff", "a", true, m))
		reworded = append(reworded, r(fmt.Sprintf("wording %d", i), "a", true, m))
	}
	for name, tc := range map[string]struct {
		results  []model.ToolResult
		failures int // 0: no loop
		text     string
	}{
		"six arguments are six actions":        {results: different},
		"one action six times":                 {results: same, failures: 6, text: "看 git diff"},
		"one action, however it is worded":     {results: reworded, failures: 6, text: "wording 0"},
		"another action's success is no reset": {results: append(append(append([]model.ToolResult{}, same[:3]...), r("看 git diff", "b", false, 13)), same[3:]...), failures: 6, text: "看 git diff"},
		"its own success starts over":          {results: append(append(append([]model.ToolResult{}, same[:3]...), r("看 git diff", "a", false, 13)), same[3:]...)},
		"no action is known by its text alone": {results: []model.ToolResult{r("x", "", true, 25), r("x", "", true, 20), r("x", "", true, 15), r("x", "", true, 10), r("x", "", true, 5), r("x", "", true, 1)}, failures: 6, text: "x"},
		"an action and a bare text do not mix": {results: []model.ToolResult{r("x", "", true, 25), r("x", "k", true, 20), r("x", "", true, 15), r("x", "k", true, 10), r("x", "", true, 5), r("x", "k", true, 1)}},
	} {
		s := Stuckness(model.Agent{Status: model.Active, StatusAt: now, Seen: now, Results: tc.results}, now)
		if tc.failures == 0 && s.Suspected || tc.failures > 0 && (s.Reason != "loop" || s.Failures != tc.failures || s.Action != tc.text) {
			t.Errorf("%s: %+v", name, s)
		}
	}
}

// FT129-01: a loop carries its last three failures (oldest of them first)
// with what each said, for 「看这几次失败」.
func TestALoopCarriesItsRecentFailures(t *testing.T) {
	now := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	var rs []model.ToolResult
	for i, m := range []int{25, 20, 15, 10, 5, 1} {
		rs = append(rs, model.ToolResult{Text: "跑测试 ./x", At: now.Add(-time.Duration(m) * time.Minute), Failed: true, Error: fmt.Sprintf("--- FAIL: TestX #%d", i)})
	}
	rs = append(rs, model.ToolResult{Text: "改 x.go", At: now.Add(-30 * time.Second), Failed: true, Error: "其他"})
	s := Stuckness(model.Agent{Status: model.Active, StatusAt: now.Add(-30 * time.Minute), Seen: now, Results: rs}, now)
	if s.Reason != "loop" || len(s.Recent) != 3 {
		t.Fatalf("loop %+v", s)
	}
	for i, want := range []string{"#3", "#4", "#5"} {
		if !strings.HasSuffix(s.Recent[i].Error, want) || !s.Recent[i].At.Equal(rs[i+3].At) {
			t.Fatalf("recent %d = %+v", i, s.Recent[i])
		}
	}
}
