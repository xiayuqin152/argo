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
)

// A failed command is told by what its exit status means, and an action is the
// command as it was run: these tests feed one list of finished commands to
// every source of Agent.Results (a Claude transcript, a Codex rollout, a
// `codex exec --json` stream) and read 原地打转 from the agent each builds.

// shellRun is one finished command: what ran, where, what it printed, how it ended.
type shellRun struct {
	command, cwd, output string
	exit                 int
}

// shellSource builds the agent a CLI's record of those commands yields, and
// the instant to judge it at.
type shellSource struct {
	name   string
	hasCwd bool // the record says where the command ran
	agent  func(t *testing.T, runs []shellRun) (model.Agent, time.Time)
}

func claudeBashRun(sec int, id string, r shellRun) string {
	use := js(object{"type": "assistant", "timestamp": rolloutAt(sec), "cwd": r.cwd, "parent_tool_use_id": nil,
		"message": object{"role": "assistant", "content": []any{object{"type": "tool_use", "id": id, "name": "Bash", "input": object{"command": r.command}}}}})
	content := r.output
	if r.exit != 0 {
		// What the Bash tool writes: a header, then the output when there is any.
		content = strings.TrimSuffix(fmt.Sprintf("Exit code %d\n%s", r.exit, r.output), "\n")
	}
	result := js(object{"type": "user", "timestamp": rolloutAt(sec + 1), "parent_tool_use_id": nil,
		"message": object{"role": "user", "content": []any{object{"type": "tool_result", "tool_use_id": id, "is_error": r.exit != 0, "content": content}}}})
	return use + "\n" + result + "\n"
}

var shellSources = []shellSource{
	{"claude transcript", true, func(t *testing.T, runs []shellRun) (model.Agent, time.Time) {
		var b strings.Builder
		for i, r := range runs {
			b.WriteString(claudeBashRun(3+4*i, fmt.Sprintf("toolu_%d", i), r))
		}
		s := model.Snapshot{Agents: []model.Agent{{ID: "root", Cwd: "/w"}}}
		a := s.Agents[0]
		if err := parseClaude(streamFile(t, b.String()), &a, &s, map[string]string{}); err != nil {
			t.Fatal(err)
		}
		a.Status = model.Active
		return a, resultsNow
	}},
	{"codex rollout", true, func(t *testing.T, runs []shellRun) (model.Agent, time.Time) {
		lines := []string{turnStart(1)}
		for i, r := range runs {
			sec := 3 + 4*i
			lines = append(lines, rawExecCall(sec, fmt.Sprintf("c%d", i), scriptOf(r.command))+rawCommandIn(sec+1, r.command, r.cwd, r.output, r.exit)+rawScriptOutput(sec+2, fmt.Sprintf("c%d", i), "Script completed"))
		}
		a := codexLead(t, lines...)
		a.Status = model.Active
		return a, resultsNow
	}},
	{"codex exec stream", false, func(t *testing.T, runs []shellRun) (model.Agent, time.Time) {
		var a model.Agent
		for i, r := range runs {
			status := "completed"
			if r.exit != 0 {
				status = "failed"
			}
			applyCodexExecEvent(&a, object{"type": "item.completed", "item": object{"type": "command_execution", "id": fmt.Sprintf("c%d", i), "command": "/bin/bash -lc " + shellQuote(r.command), "aggregated_output": r.output, "exit_code": float64(r.exit), "status": status}})
		}
		a.Status = model.Active
		return a, time.Now().Add(time.Minute)
	}},
}

// repeat is n runs of the command with those results.
func repeat(n int, r shellRun) []shellRun {
	var out []shellRun
	for range n {
		out = append(out, r)
	}
	return out
}

// 「疑似原地打转」 is a command failing again and again, not a command that
// answers 「no」. Exit 1 with nothing printed is the answer of a search that
// found nothing; the same summary over different arguments is a different
// action each time; a command that ran out of the time it was given is not
// done yet. None of it names a command.
// Mutations: key a result by its summary (drop Action), drop the exit-124
// rule, drop the silent-exit-1 rule, or lose the cwd from the action → red.
func TestBenignExitsAreNotALoop(t *testing.T) {
	t.Parallel()
	const diff = "git diff --no-index -- main/src/f%d.ts worktree/src/f%d.ts"
	var diffs []shellRun
	for i := range 6 {
		// Six different file pairs, each differing: exit 1 with the diff printed.
		diffs = append(diffs, shellRun{command: fmt.Sprintf(diff, i, i), cwd: "/w", output: fmt.Sprintf("diff --git a/f%d.ts b/f%d.ts\n-a\n+b\n", i, i), exit: 1})
	}
	var dirs []shellRun
	for i := range 6 {
		dirs = append(dirs, shellRun{command: "go test ./...", cwd: fmt.Sprintf("/w/pkg%d", i), output: "FAIL x", exit: 1})
	}
	var spaced []shellRun
	for i := range 6 {
		spaced = append(spaced, shellRun{command: []string{"go test ./x", "go  test\t./x ", "go test ./x\n"}[i%3], cwd: "/w", output: "FAIL x", exit: 1})
	}
	failing := shellRun{command: "go test ./x", cwd: "/w", output: "FAIL x", exit: 1}
	search := shellRun{command: "rg -n 'Foo' src", cwd: "/w", exit: 1}
	timedOut := shellRun{command: "./wait-for-it.sh 60", cwd: "/w", output: "still waiting", exit: 124}
	for _, tc := range []struct {
		name string
		runs []shellRun
		cwd  bool   // needs a record that says where the command ran
		loop string // the action the loop names; "" for none
	}{
		{"six different file pairs differing (the report's case)", diffs, false, ""},
		{"the same command six times, failing with output", repeat(6, failing), false, describeCommand(failing.command)},
		{"five times is not six", repeat(5, failing), false, ""},
		{"a search that finds nothing six times", repeat(6, search), false, ""},
		{"a search that fails loudly six times", repeat(6, shellRun{command: search.command, cwd: "/w", output: "rg: src: No such file or directory", exit: 1}), false, describeCommand(search.command)},
		{"a command that times out six times", repeat(6, timedOut), false, ""},
		{"timeouts neither count nor end a loop", append(append(repeat(3, failing), repeat(2, timedOut)...), repeat(3, failing)...), false, describeCommand(failing.command)},
		{"a silent no ends its own loop", append(append(repeat(3, failing), shellRun{command: failing.command, cwd: "/w", exit: 1}), repeat(3, failing)...), false, ""},
		{"silence is only exit 1: exit 2 printing nothing is broken", repeat(6, shellRun{command: "./run.sh", cwd: "/w", exit: 2}), false, describeCommand("./run.sh")},
		{"silence is only exit 1: not found prints something", repeat(6, shellRun{command: "nope --x", cwd: "/w", output: "bash: nope: command not found", exit: 127}), false, describeCommand("nope --x")},
		{"the same command in six directories", dirs, true, ""},
		{"spacing is not another action", spaced, false, describeCommand(failing.command)},
	} {
		for _, src := range shellSources {
			if tc.cwd && !src.hasCwd {
				continue
			}
			t.Run(tc.name+"/"+src.name, func(t *testing.T) {
				a, now := src.agent(t, tc.runs)
				s := state.Stuckness(a, now)
				if tc.loop == "" && s.Suspected {
					t.Fatalf("a loop: %+v (results %+v)", s, a.Results)
				}
				if tc.loop != "" && (!s.Suspected || s.Reason != "loop" || s.Action != tc.loop || s.Failures < state.LoopFailures) {
					t.Fatalf("no loop named %q: %+v (results %+v)", tc.loop, s, a.Results)
				}
			})
		}
	}
}

// How a result reads, whichever CLI wrote it: a command's exit status 124 is
// still a failure in the record (it did not finish) that waits, and a
// silent 1 is no failure at all. Everything else keeps the CLI's verdict.
func TestCommandResultReadsTheExitStatus(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)
	code := func(n int) *int { return &n }
	for _, tc := range []struct {
		name                   string
		command                string
		end                    commandEnd
		failed, wait, dispatch bool
		errorLine              string
	}{
		{"zero", "go test ./x", commandEnd{Code: code(0)}, false, false, false, ""},
		{"one, said why", "go test ./x", commandEnd{Code: code(1), Failed: true, Reason: "FAIL x"}, true, false, false, "FAIL x"},
		{"one, said nothing", "rg Foo", commandEnd{Code: code(1), Failed: true, Silent: true, Reason: "退出码 1"}, false, false, false, ""},
		{"two, said nothing", "rg Foo", commandEnd{Code: code(2), Failed: true, Silent: true, Reason: "退出码 2"}, true, false, false, "退出码 2"},
		{"timed out", "./wait.sh", commandEnd{Code: code(124), Failed: true, Reason: "退出码 124"}, true, true, false, "退出码 124"},
		{"failed with no code", "go test ./x", commandEnd{Failed: true, Silent: true, Reason: "命令失败"}, true, false, false, "命令失败"},
		{"a dispatch that failed is none", "codex-task start --name a 'go on'", commandEnd{Code: code(2), Failed: true, Reason: "x"}, true, false, false, "x"},
		{"a dispatch", "codex-task start --name a 'go on'", commandEnd{Code: code(0)}, false, false, true, ""},
		{"a sleep", "sleep 30", commandEnd{Code: code(0)}, false, true, false, ""},
	} {
		r := commandResult(tc.command, at, tc.end)
		if r.Failed != tc.failed || r.Wait != tc.wait || r.Dispatch != tc.dispatch || r.Error != tc.errorLine || r.Text != describeCommand(tc.command) || !r.At.Equal(at) || r.Action == "" {
			t.Errorf("%s: %+v", tc.name, r)
		}
	}
	// The action keeps what the summary drops.
	key := func(command, cwd string) string { return commandResult(command, at, commandEnd{Cwd: cwd}).Action }
	if key("git diff a b", "/w") == key("git diff c d", "/w") || key("go test ./x", "/w") == key("go test ./x", "/v") {
		t.Fatal("arguments and directory tell actions apart")
	}
	if key("go test ./x", "/w") != key("  go   test\t./x\n", "/w") {
		t.Fatal("spacing does not")
	}
}

func TestClaudeExit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		text   string
		code   int // -1: none
		silent bool
	}{
		{"Exit code 1", 1, true},
		{"Exit code 1\n", 1, true},
		{"Exit code 12\n \n\t", 12, true},
		{"Exit code 1\nboom", 1, false},
		{"Exit code 124\n[wait] still going", 124, false},
		{"ok", -1, false},
		{"", -1, false},
		{"output\nExit code 1", -1, false},
		{"Exit code x", -1, false},
		{"Exit code 1 and more", -1, false},
		{"Exit code 99999999999999999999", -1, false},
	} {
		code, silent := claudeExit(tc.text)
		if tc.code < 0 && code != nil || tc.code >= 0 && (code == nil || *code != tc.code) || silent != tc.silent {
			t.Errorf("%q: %v %v", tc.text, code, silent)
		}
	}
}

// A rollout's output is cut before it is decoded; what the reader needs of it
// is only whether it was blank, decided on the raw JSON string.
func TestBlankOutput(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]bool{
		"":                      true,
		" ":                     true,
		`\n`:                    true,
		`  \r\n\t `:             true,
		`x`:                     false,
		`\n x`:                  false,
		`\u0020`:                false, // escapes other than \n \r \t are left alone
		`\\n`:                   false,
		`\`:                     false,
		strings.Repeat(" ", 17): false, // an output that long is not an empty command's
		strings.Repeat(" ", 16): true,
		strings.Repeat(`\n`, 8): true,
		strings.Repeat(`\n`, 9): false,
	} {
		if got := blankOutput([]byte(in)); got != want {
			t.Errorf("%q = %v", in, got)
		}
	}
}

// The unmanaged path reads a hand-started terminal's rollout with the same
// collector: six different file pairs differing there are no loop either, and
// six identical failing commands still are.
func TestManualCodexBenignExitIsNoLoop(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		runs []shellRun
		loop bool
	}{
		"six different file pairs": {func() []shellRun {
			var out []shellRun
			for i := range 6 {
				out = append(out, shellRun{command: fmt.Sprintf("git diff --no-index -- a/f%d b/f%d", i, i), cwd: "/w", output: "diff\n", exit: 1})
			}
			return out
		}(), false},
		"six identical failures": {repeat(6, shellRun{command: "go test ./x", cwd: "/w", output: "FAIL x", exit: 1}), true},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rollout.jsonl")
			lines := []string{encoded0(codexMeta("root", "", "")), turnStart(1)}
			for i, r := range tc.runs {
				sec := 3 + 4*i
				lines = append(lines, rawExecCall(sec, fmt.Sprintf("c%d", i), scriptOf(r.command))+rawCommandIn(sec+1, r.command, r.cwd, r.output, r.exit)+rawScriptOutput(sec+2, fmt.Sprintf("c%d", i), "Script completed"))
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
			if s := state.Stuckness(snap.Agents[0], resultsNow); s.Suspected != tc.loop {
				t.Fatalf("stuck %+v, want loop=%v", s, tc.loop)
			}
		})
	}
}
