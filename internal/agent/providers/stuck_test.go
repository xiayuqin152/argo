package providers

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
)

func TestHooksOpenAndCloseToolCalls(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "stuck-run")
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
	hook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "root", "tool_name": "Bash", "tool_use_id": "c1", "tool_input": map[string]any{"command": "go test ./..."}})
	s := team(m)
	a := s.Agents[0]
	if len(a.Open) != 1 || a.Open[0].ID != "c1" || a.Open[0].Name != "Bash" || a.Open[0].Activity != "跑测试" {
		t.Fatalf("open call = %+v", a.Open)
	}
	if st := state.Stuckness(a, time.Now()); st.Busy == nil || st.Busy.Tool != "Bash" || st.Suspected {
		t.Fatalf("fresh call = %+v", st)
	}
	hook(t, map[string]any{"hook_event_name": "PostToolUse", "session_id": "root", "tool_name": "Bash", "tool_use_id": "c1"})
	if len(team(m).Agents[0].Open) != 0 {
		t.Fatal("PostToolUse did not close the call")
	}
	// A delegated member is shown with its elapsed time but is never a stuck
	// tool: it lasts as long as the work it hands off.
	hook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "root", "tool_name": "Agent", "tool_use_id": "a1"})
	if a := team(m).Agents[0]; len(a.Open) != 1 || !a.Open[0].Untimed {
		t.Fatalf("delegated call = %+v", a.Open)
	}
	if st := state.Stuckness(team(m).Agents[0], time.Now().Add(20*time.Minute)); st.Busy == nil || st.Busy.Tool != "Agent" || st.Suspected {
		t.Fatalf("a long delegation is stuck: %+v", st)
	}
	hook(t, map[string]any{"hook_event_name": "PostToolUse", "session_id": "root", "tool_name": "Agent", "tool_use_id": "a1"})
	// Stop ends the turn: any unfinished call is gone.
	hook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "root", "tool_name": "Bash", "tool_use_id": "c2", "tool_input": map[string]any{"command": "sleep 1000"}})
	hook(t, map[string]any{"hook_event_name": "Stop", "session_id": "root"})
	if len(team(m).Agents[0].Open) != 0 {
		t.Fatal("Stop left a tool call open")
	}
}

func TestCodexTokenCountCarriesNativeRateLimits(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "root.jsonl")
	writeLines(t, path, codexMeta("root", "", ""),
		native("event_msg", object{"type": "token_count", "info": object{
			"last_token_usage": object{"total_tokens": 1234}, "model_context_window": 4000,
		}, "rate_limits": object{
			"primary":   object{"used_percent": 42, "window_minutes": 300, "resets_in_seconds": 60},
			"secondary": object{"used_percent": 71, "window_minutes": 10080},
		}}, 2))
	c := newCodexCollector(model.Agent{ID: "root", Status: model.Unknown})
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	a := c.agents["root"]
	if a.Usage.Context != 1234 || a.Usage.Window != 4000 {
		t.Fatalf("usage = %+v", a.Usage)
	}
	if len(a.Usage.Limits) != 2 || a.Usage.Limits[0].Kind != "five_hour" || a.Usage.Limits[0].Percent != 42 || a.Usage.Limits[1].Kind != "seven_day" {
		t.Fatalf("limits = %+v", a.Usage.Limits)
	}
}

func TestLaunchArgsAddsSessionStatusLineForNativeClaude(t *testing.T) {
	if isolate(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := hookRun(t, "launch-status")
	bin := t.TempDir()
	cli := filepath.Join(bin, "claude")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\necho claude\n"), 0755); err != nil {
		t.Fatal(err)
	}
	m.Profile.Command = cli
	m.Profile.Args = []string{"--model", "a-model"}
	args, err := LaunchArgs(m, "/example/bin/argo")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	if !strings.HasPrefix(joined, "--model a-model") || !strings.Contains(joined, "--settings ") || !strings.Contains(joined, "--plugin-dir") {
		t.Fatalf("args = %q", args)
	}
	dir, err := store.Dir(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "statusline-settings.json"))
	if err != nil || !strings.Contains(string(b), "/example/bin/argo") || !strings.Contains(string(b), "statusline") {
		t.Fatalf("session statusLine settings = %s %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "settings.json")); !os.IsNotExist(err) {
		t.Fatal("the launch wrote the user's ~/.claude/settings.json")
	}
}

// EX1-02: a Bash call's timeout parameter (ms, a number or a string) and what
// its command sleeps or waits reach the open call, so a long declared wait is
// not 「疑似卡住」 until it overruns; a background call declares nothing.
func TestHooksOpenBashCallsWithTheirDeclaredTime(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "wait-run")
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
	for _, tc := range []struct {
		input          map[string]any
		activity       string
		expect, sleep  time.Duration
		at, stuckAfter time.Duration
	}{
		{map[string]any{"command": "gemcc-task wait task_1", "timeout": 1_800_000.0}, "等 worker task_1", 30 * time.Minute, 0, 30 * time.Minute, 31 * time.Minute},
		{map[string]any{"command": "sleep 900", "timeout": "600000"}, "等待 15 分", 15 * time.Minute, 15 * time.Minute, 15 * time.Minute, 16 * time.Minute},
		{map[string]any{"command": "go test ./...", "timeout": 60_000.0}, "跑测试", time.Minute, 0, 9 * time.Minute, 10 * time.Minute},
		{map[string]any{"command": "sleep 900", "timeout": 1_200_000.0, "run_in_background": true}, "等待 15 分", 0, 0, 9 * time.Minute, 10 * time.Minute},
	} {
		hook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "root", "tool_name": "Bash", "tool_use_id": "c", "tool_input": tc.input})
		a := team(m).Agents[0]
		if len(a.Open) != 1 || a.Open[0].Activity != tc.activity || a.Open[0].Expect != tc.expect || a.Open[0].Sleep != tc.sleep {
			t.Fatalf("%v: open = %+v", tc.input, a.Open)
		}
		start := a.Open[0].At
		if st := state.Stuckness(a, start.Add(tc.at)); st.Suspected {
			t.Errorf("%v: suspected at %s", tc.input, tc.at)
		}
		if st := state.Stuckness(a, start.Add(tc.stuckAfter)); !st.Suspected {
			t.Errorf("%v: not suspected at %s", tc.input, tc.stuckAfter)
		}
		hook(t, map[string]any{"hook_event_name": "PostToolUse", "session_id": "root", "tool_name": "Bash", "tool_use_id": "c"})
	}
}

// FT7-03: Claude's tool_result is_error reaches the agent's results and its
// step, so a test that keeps failing between edits is 「原地打转」.
func TestClaudeFailedResultsMakeALoop(t *testing.T) {
	t.Parallel()
	var records []any
	second := 0
	call := func(id, name string, in object, bad bool) {
		second++
		records = append(records, claudeTool(id, name, in, second))
		second++
		records = append(records, claudeResult(id, bad, nil, second))
	}
	for i := range 6 {
		call(fmt.Sprint("t", i), "Bash", object{"command": "cd /repo && go test ./x -run TestY"}, true)
		call(fmt.Sprint("e", i), "Edit", object{"file_path": "/repo/x/y.go", "old_string": "a", "new_string": "b"}, false)
	}
	// A poll whose check fails ("not yet") is a wait, not an attempt.
	for i := range 6 {
		call(fmt.Sprint("w", i), "Bash", object{"command": "sleep 60; grep -q DONE /tmp/x.log"}, true)
	}
	path := filepath.Join(t.TempDir(), "root.jsonl")
	writeLines(t, path, records...)
	s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
	if err := parseClaude(path, &s.Agents[0], &s, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	a := s.Agents[0]
	if len(a.Results) != 18 || a.Results[0].Text != "跑测试 ./x" || !a.Results[0].Failed || a.Results[0].Wait || a.Results[1].Failed || !a.Results[17].Wait {
		t.Fatalf("results = %+v", a.Results)
	}
	// The six identical polls are separate invocations, each with its own result.
	if len(a.Steps) != len(a.Results) {
		t.Fatalf("steps = %+v", a.Steps)
	}
	for i, step := range a.Steps {
		r := a.Results[i]
		if step.Call == nil || step.Call != r.Call || step.Text != r.Text || !step.Ended || step.Failed != r.Failed {
			t.Fatalf("step %d = %+v, result = %+v", i, step, r)
		}
	}
	a.Status = model.Active
	st := state.Stuckness(a, time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC))
	if st.Reason != "loop" || st.Action != "跑测试 ./x" || st.Failures != 6 {
		t.Fatalf("stuck = %+v", st)
	}
}

// FT173-01: Claude's waits between looks are a 巡视; an edit or work handed
// out in between (a subagent, a task started or sent a message) ends it, a
// look at the task list does not, and a failed dispatch handed out nothing.
func TestClaudePatrolEndsOnWork(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		tool   string
		in     object
		failed bool
		patrol bool
	}{
		"a look at the task list": {"Bash", object{"command": "argo task list"}, false, true},
		"an edit":                 {"Edit", object{"file_path": "/repo/x.go", "old_string": "a", "new_string": "b"}, false, false},
		"a subagent":              {"Agent", object{"description": "review", "prompt": "看一下 x"}, false, false},
		"a Workflow":              {"Workflow", object{"script": "export const meta = {name: 'w'}"}, false, false},
		"argo task send":          {"Bash", object{"command": "cd /w && argo task send t1 '继续'"}, false, false},
		"gemcc-task start":     {"Bash", object{"command": "gemcc-task start --name a '改 x'"}, false, false},
		"a failed task send":      {"Bash", object{"command": "argo task send t1 '继续'"}, true, true},
	} {
		var records []any
		second := 0
		call := func(id, tool string, in object, bad bool) {
			second += 60
			records = append(records, claudeTool(id, tool, in, second))
			second += 60
			records = append(records, claudeResult(id, bad, nil, second))
		}
		for i := range 3 {
			call(fmt.Sprint("w", i), "Bash", object{"command": "sleep 60; argo task list"}, false)
		}
		call("x", tc.tool, tc.in, tc.failed)
		for i := 3; i < 5; i++ {
			call(fmt.Sprint("w", i), "Bash", object{"command": "sleep 60; argo task list"}, false)
		}
		path := filepath.Join(t.TempDir(), "root.jsonl")
		writeLines(t, path, records...)
		s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
		if err := parseClaude(path, &s.Agents[0], &s, map[string]string{}); err != nil {
			t.Fatal(err)
		}
		a := s.Agents[0]
		a.Status = model.Active
		p, ok := state.Patrolling(a, a.Results[len(a.Results)-1].At)
		if ok != tc.patrol || ok && p.Waits != 5 {
			t.Errorf("%s: patrol %v %+v, results %+v", name, ok, p, a.Results)
		}
	}
}
