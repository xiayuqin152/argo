package providers

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
)

// Codex results (gaps.md 3): the tool results of a Codex rollout feed
// Agent.Results the way Claude's tool_result does, so 「疑似原地打转」 and
// 「巡视」 judge a Codex session by the same rules. The lines below keep the
// field order of a real codex-cli 0.163 rollout (timestamp, ordinal and type
// first, then the payload's own type), so the reader's skip of undecoded tool
// output runs as it does on a real file; the instants count seconds from
// 2026-01-01 00:00:00 UTC.

func rolloutAt(sec int) string {
	return time.Date(2026, 1, 1, 0, 0, sec, 0, time.UTC).Format(time.RFC3339Nano)
}

func js(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// rawExecCall is a code-mode exec call: a script calling tools.
func rawExecCall(sec int, id, input string) string {
	return fmt.Sprintf(`{"timestamp":%s,"ordinal":%d,"type":"response_item","payload":{"type":"custom_tool_call","call_id":%s,"name":"exec","input":%s}}`+"\n", js(rolloutAt(sec)), sec, js(id), js(input))
}

// rawScriptOutput is that call's output: the status line first, then one
// text per command the script ran.
func rawScriptOutput(sec int, id, status string) string {
	return fmt.Sprintf(`{"timestamp":%s,"ordinal":%d,"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":%s,"output":[{"type":"input_text","text":%s},{"type":"input_text","text":"{\"exit_code\":0,\"output\":\"x\"}"}]}}`+"\n", js(rolloutAt(sec)), sec, js(id), js(status+"\nWall time 0.1 seconds\nOutput:\n"))
}

// rawCommand is the CommandExecution item a command of a script ends in.
func rawCommand(sec int, command string, exit int) string {
	return rawCommandIn(sec, command, "/w", "FAIL x", exit)
}

// rawCommandIn is the same item run in cwd, with the output it printed.
func rawCommandIn(sec int, command, cwd, output string, exit int) string {
	status := "completed"
	if exit != 0 {
		status = "failed"
	}
	return fmt.Sprintf(`{"timestamp":%s,"ordinal":%d,"type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"exec-%d","command":%s,"cwd":%s,"status":%s,"aggregated_output":%s,"exit_code":%d,"duration":{"secs":0,"nanos":1000}}}}`+"\n", js(rolloutAt(sec)), sec, sec, js([]string{"/bin/bash", "-lc", command}), js("file://"+cwd), js(status), js(output), exit)
}

func scriptOf(command string) string {
	return fmt.Sprintf("const r = await tools.exec_command({cmd:%s}); text(r.output)", js(command))
}

func patchScript(file string) string {
	return fmt.Sprintf("const patch = %s; await tools.apply_patch(patch)", js("*** Begin Patch\n*** Update File: "+file+"\n@@\n-a\n+b\n*** End Patch"))
}

func turnStart(sec int) string {
	return encoded0(native("event_msg", object{"type": "task_started", "turn_id": "t1"}, sec)) + encoded0(userText("修一下", sec))
}

func encoded0(r any) string {
	b, err := json.Marshal(r)
	if err != nil {
		panic(err)
	}
	return string(b) + "\n"
}

// codexLead parses the lines as a root thread's rollout and returns its agent.
func codexLead(t *testing.T, lines ...string) model.Agent {
	t.Helper()
	path := filepath.Join(t.TempDir(), "root.jsonl")
	if err := os.WriteFile(path, []byte(encoded(t, codexMeta("root", "", ""))+strings.Join(lines, "")), 0600); err != nil {
		t.Fatal(err)
	}
	c := newCodexCollector(model.Agent{ID: "root", Status: model.Unknown})
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	return *c.agents["root"]
}

var resultsNow = time.Date(2026, 1, 1, 0, 5, 0, 0, time.UTC)

// A script running a command: the command's exit code is the result, the
// script's own "Script completed" adds none (it would end the loop at once).
func codexCommandRun(sec int, id, command string, exit int) string {
	return rawExecCall(sec, id, scriptOf(command)) + rawCommand(sec+1, command, exit) + rawScriptOutput(sec+2, id, "Script completed")
}

func TestCodexFailingCommandsFeedLoopDetection(t *testing.T) {
	t.Parallel()
	const test, other = "go test ./x", "make lint"
	for _, tc := range []struct {
		name string
		exit []int // the exit codes of `go test ./x`, in order; -1 is a successful other command
		loop bool
	}{
		{"five failures are not a loop", []int{1, 1, 1, 1, 1}, false},
		{"six failures are", []int{1, 1, 1, 1, 1, 1}, true},
		{"a success in between starts over", []int{1, 1, 1, 0, 1, 1, 1}, false},
		{"other commands in between do not", []int{1, 1, -1, 1, 1, -1, 1, 1, 1, 1}, true},
		{"six failures after a success are", []int{0, 1, 1, 1, 1, 1, 1}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := []string{turnStart(1)}
			for i, exit := range tc.exit {
				id, sec := fmt.Sprintf("c%d", i), 3+4*i
				if exit < 0 {
					lines = append(lines, codexCommandRun(sec, id, other, 0))
					continue
				}
				lines = append(lines, codexCommandRun(sec, id, test, exit))
			}
			a := codexLead(t, lines...)
			s := state.Stuckness(a, resultsNow)
			if s.Suspected != tc.loop {
				t.Fatalf("stuck %+v, want loop=%v (results %+v)", s, tc.loop, a.Results)
			}
			if !tc.loop {
				return
			}
			if s.Reason != "loop" || s.Action != describeCommand(test) || s.Failures < state.LoopFailures {
				t.Fatalf("loop: %+v", s)
			}
			if len(s.Recent) != state.LoopRecent || s.Recent[0].Error != "退出码 1" {
				t.Fatalf("recent failures %+v: the exit code is the line shown", s.Recent)
			}
		})
	}
}

// The step a command's call opened ends with the command, as a Claude step
// ends with its tool_result.
func TestCodexCommandResultEndsItsStep(t *testing.T) {
	t.Parallel()
	a := codexLead(t, turnStart(1), codexCommandRun(3, "c1", "go test ./x", 2))
	if len(a.Results) != 1 || !a.Results[0].Failed || a.Results[0].Text != describeCommand("go test ./x") {
		t.Fatalf("results %+v", a.Results)
	}
	last := a.Steps[len(a.Steps)-1]
	if !last.Ended || !last.Failed {
		t.Fatalf("step %+v did not end failed", last)
	}
}

// A script that ran no command (an apply_patch) ends only in its output,
// whose first line says how. A script that did run commands is judged by them:
// a "Script failed" after a successful command adds no result.
func TestCodexScriptStatusIsTheResultOfACommandlessScript(t *testing.T) {
	t.Parallel()
	patch := func(sec int, status string) string {
		id := fmt.Sprintf("p%d", sec)
		return rawExecCall(sec, id, patchScript("/w/x.go")) + rawScriptOutput(sec+1, id, status)
	}
	lines := []string{turnStart(1)}
	for i := 0; i < 6; i++ {
		lines = append(lines, patch(3+3*i, "Script failed"))
	}
	a := codexLead(t, lines...)
	s := state.Stuckness(a, resultsNow)
	if !s.Suspected || s.Reason != "loop" || s.Action != "改 x.go" || s.Failures != 6 {
		t.Fatalf("six failed patches: %+v (results %+v)", s, a.Results)
	}

	lines = []string{turnStart(1)}
	for i, status := range []string{"Script failed", "Script failed", "Script failed", "Script completed", "Script failed", "Script failed", "Script failed", "Script running with cell ID 7"} {
		lines = append(lines, patch(3+3*i, status))
	}
	a = codexLead(t, lines...)
	if s := state.Stuckness(a, resultsNow); s.Suspected {
		t.Fatalf("a success between the failures, and a script still running, are not a loop: %+v", s)
	}
	if n := len(a.Results); n != 7 {
		t.Fatalf("a script still running has no result yet: %d results %+v", n, a.Results)
	}

	a = codexLead(t, turnStart(1), rawExecCall(3, "c1", scriptOf("make b"))+rawCommand(4, "make b", 0)+rawScriptOutput(5, "c1", "Script failed"))
	if len(a.Results) != 1 || a.Results[0].Failed {
		t.Fatalf("the command ended 0; the script's status line is not a second result: %+v", a.Results)
	}
}

// wait-like calls are what a 巡视 counts; handing out work ends it.
func TestCodexWaitsMakeAPatrol(t *testing.T) {
	t.Parallel()
	callOut := func(sec int, id, name string, in object, out string) string {
		return encoded0(call(id, name, in, sec)) + encoded0(native("response_item", object{"type": "function_call_output", "call_id": id, "output": out}, sec+1))
	}
	lines := []string{turnStart(1), callOut(3, "s1", "spawn_agent", object{"task_name": "/root/w1", "message": "run it"}, `{"agent_id":"w1"}`)}
	// Two waits for sub-Agents, a sleep, and two `sleep 30` commands.
	lines = append(lines,
		callOut(10, "w1", "wait_agent", object{"timeout_ms": 30000}, `{"status":{}}`),
		callOut(13, "w2", "wait_agent", object{"timeout_ms": 30000}, `{"status":{}}`),
		callOut(16, "z1", "sleep", object{"duration_ms": 30000}, "Wall time: 30.0 seconds\nSleep completed."),
		rawExecCall(19, "e1", scriptOf("sleep 30"))+rawCommand(20, "sleep 30", 0)+rawScriptOutput(21, "e1", "Script completed"),
		rawExecCall(22, "e2", scriptOf("sleep 30"))+rawCommand(23, "sleep 30", 0)+rawScriptOutput(24, "e2", "Script completed"))
	a := codexLead(t, lines...)
	p, ok := state.Patrolling(a, resultsNow)
	if !ok || p.Waits != 5 || !p.Since.Equal(time.Date(2026, 1, 1, 0, 0, 11, 0, time.UTC)) {
		t.Fatalf("patrol %+v %v (results %+v)", p, ok, a.Results)
	}
	if s := state.Stuckness(a, resultsNow); s.Suspected {
		t.Fatalf("a waiting agent is not looping: %+v", s)
	}

	// Sending work to a worker ends it; five more waits begin another.
	more := append(lines, callOut(30, "m1", "send_message", object{"target": "/root/w1", "message": "again"}, `{"ok":true}`))
	if _, ok := state.Patrolling(codexLead(t, more...), resultsNow); ok {
		t.Fatal("a send_message hands out work: the patrol is over")
	}
	// A dispatch that failed handed out nothing.
	failed := append(lines, callOut(30, "m2", "send_message", object{"target": "/root/w1", "message": "again"}, `{"error":"no such agent"}`))
	if _, ok := state.Patrolling(codexLead(t, failed...), resultsNow); !ok {
		t.Fatal("a failed send_message is not a dispatch")
	}
}

// A call's own error field is its structured failure; a dispatch that failed
// is a broken attempt, not a patrol's end.
func TestCodexCallErrorFailsItsResult(t *testing.T) {
	t.Parallel()
	lines := []string{turnStart(1)}
	for i := 0; i < 6; i++ {
		id := fmt.Sprintf("s%d", i)
		lines = append(lines,
			encoded0(call(id, "spawn_agent", object{"task_name": "/root/w", "message": "go"}, 3+2*i)),
			encoded0(native("response_item", object{"type": "function_call_output", "call_id": id, "output": `{"error":"thread limit reached"}`}, 4+2*i)))
	}
	a := codexLead(t, lines...)
	s := state.Stuckness(a, resultsNow)
	if !s.Suspected || s.Reason != "loop" || s.Action != "派出 /root/w" || s.Recent[0].Error != "thread limit reached" {
		t.Fatalf("stuck %+v (results %+v)", s, a.Results)
	}
	for _, r := range a.Results {
		if r.Dispatch {
			t.Fatalf("a failed spawn is no dispatch: %+v", r)
		}
	}
}

func TestCodexFunctionCallOutputObjectResults(t *testing.T) {
	t.Parallel()
	parsers := []struct {
		name  string
		parse func(*codexCollector, string, string) error
	}{
		{"wire", (*codexCollector).parse},
		{"generic", codexParseReference},
	}
	cases := []struct {
		name      string
		output    any
		failed    bool
		errorText string
		bound     bool
	}{
		{"native object error", object{"error": "thread limit reached"}, true, "thread limit reached", false},
		{"structured object error message", object{"error": object{"code": -32602, "message": "thread limit reached"}}, true, "thread limit reached", false},
		{"string error keeps its behavior", `{"error":"thread limit reached"}`, true, "thread limit reached", false},
		{"null error is not a failure", object{"error": nil, "agent_id": "child"}, false, "", true},
		{"false bool error is not a failure", object{"error": false, "agent_id": "child"}, false, "", true},
		{"empty string error is not a failure", object{"error": "   ", "agent_id": "child"}, false, "", true},
		{"empty object error is not a failure", object{"error": object{}, "agent_id": "child"}, false, "", true},
		{"native object agent ID binds the call", object{"agent_id": "child"}, false, "", true},
		{"string agent ID keeps its binding", `{"agent_id":"child"}`, false, "", true},
		{"array text is not a structured error", []any{object{"type": "output_text", "text": `{"error":"display only"}`}}, false, "", false},
		{"quoted", js(`{"error":"display only"}`), false, "", false},
		{"empty output keeps its behavior", "", false, "", false},
	}
	for _, parser := range parsers {
		for _, tc := range cases {
			t.Run(parser.name+"/"+tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "root.jsonl")
				writeLines(t, path,
					codexMeta("root", "", ""),
					native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1),
					call("s1", "spawn_agent", object{"task_name": "/root/worker", "message": "go"}, 2),
					native("response_item", object{"type": "function_call_output", "call_id": "s1", "output": tc.output}, 3))
				c := newCodexCollector(model.Agent{ID: "root", Status: model.Unknown})
				if err := parser.parse(c, path, "root"); err != nil {
					t.Fatal(err)
				}
				a := c.agents["root"]
				if len(a.Results) != 1 {
					t.Fatalf("results %+v", a.Results)
				}
				r := a.Results[0]
				if r.Failed != tc.failed || r.Dispatch == tc.failed || r.Error != tc.errorText {
					t.Errorf("result %+v, want failed=%v dispatch=%v error=%q", r, tc.failed, !tc.failed, tc.errorText)
				}
				task := c.tasks["delegate:s1"]
				if task == nil {
					t.Fatal("spawn did not create its task")
				}
				if failed := task.Status == model.Failed; failed != tc.failed {
					t.Errorf("task %+v, want failed=%v", task, tc.failed)
				}
				child, bound := c.agents["child"]
				if bound != tc.bound {
					t.Errorf("child binding=%v, want %v", bound, tc.bound)
				}
				if tc.bound && bound {
					if child.ParentID != "root" || task.Owner != "child" || c.links[task.ID].Child != "child" || len(c.assignments["child"]) != 1 {
						t.Errorf("incomplete binding: child=%+v task=%+v link=%+v assignments=%+v", child, task, c.links[task.ID], c.assignments["child"])
					}
				}
			})
		}
	}
}

// The same commands, run headless (`codex exec --json`) and interactively,
// are the same results: one action either way.
func TestCodexHeadlessAndInteractiveResultsAgree(t *testing.T) {
	t.Parallel()
	steps := []struct {
		command string
		exit    int
	}{
		{"go test ./x", 1},
		{"make build", 0},
		{"sleep 30", 0},
		{"codex-task start --name a 'go on'", 0},
		{"cd /w && go test ./x", 1},
		{"codex-task start --name b 'again'", 2},
	}
	lines := []string{turnStart(1)}
	var headless model.Agent
	for i, s := range steps {
		lines = append(lines, codexCommandRun(3+4*i, fmt.Sprintf("c%d", i), s.command, s.exit))
		status := "completed"
		if s.exit != 0 {
			status = "failed"
		}
		applyCodexExecEvent(&headless, object{"type": "item.completed", "item": object{"type": "command_execution", "id": fmt.Sprintf("c%d", i), "command": "/bin/bash -lc " + shellQuote(s.command), "aggregated_output": "out", "exit_code": float64(s.exit), "status": status}})
	}
	rollout := codexLead(t, lines...)
	shape := func(rs []model.ToolResult) []string {
		var out []string
		for _, r := range rs {
			out = append(out, fmt.Sprintf("%s failed=%v wait=%v dispatch=%v", r.Text, r.Failed, r.Wait, r.Dispatch))
		}
		return out
	}
	got, want := shape(rollout.Results), shape(headless.Results)
	if len(want) != len(steps) || strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("interactive:\n%s\nheadless:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if !rollout.Results[2].Wait || !rollout.Results[3].Dispatch || rollout.Results[5].Dispatch {
		t.Fatalf("flags: %+v", rollout.Results)
	}
}

// A hand-started Codex's transcript is read by ManualTails (the first read in
// the background, then only what is appended) and carries the same results.
func TestManualCodexTranscriptCarriesResults(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	lines := []string{encoded0(codexMeta("root", "", "")), turnStart(1)}
	for i := 0; i < 5; i++ {
		lines = append(lines, codexCommandRun(3+4*i, fmt.Sprintf("c%d", i), "go test ./x", 1))
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "")), 0600); err != nil {
		t.Fatal(err)
	}
	var tails ManualTails
	t.Cleanup(tails.Close)
	session := ManualSession{Engine: "codex", ID: "root", Transcript: path}
	var snap model.Snapshot
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var ok bool
		if snap, ok = tails.Snapshot(session); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first read did not finish")
		}
	}
	if s := state.Stuckness(snap.Agents[0], resultsNow); s.Suspected || len(snap.Agents[0].Results) != 5 {
		t.Fatalf("five failures: %+v, %d results", s, len(snap.Agents[0].Results))
	}
	// The sixth is appended: only it is read, and the loop shows.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(codexCommandRun(23, "c5", "go test ./x", 1)); err != nil {
		t.Fatal(err)
	}
	snap, ok := tails.Snapshot(session)
	if !ok {
		t.Fatal("a later snapshot is ready at once")
	}
	if s := state.Stuckness(snap.Agents[0], resultsNow); !s.Suspected || s.Reason != "loop" || s.Failures != 6 {
		t.Fatalf("six failures: %+v", s)
	}
}
