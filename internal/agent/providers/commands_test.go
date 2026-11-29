package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func commandList(cs []model.Command) string {
	var out []string
	for _, c := range cs {
		code := "-"
		if c.ExitCode != nil {
			code = itoa(*c.ExitCode)
		}
		out = append(out, c.Command+"|"+code+"|"+map[bool]string{true: "failed", false: "ok"}[c.Failed]+"|"+map[bool]string{true: "done", false: "running"}[c.Done])
	}
	return strings.Join(out, "\n")
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func codexAgentOf(t *testing.T, path string) model.Agent {
	t.Helper()
	meta, err := readCodexMeta(path)
	if err != nil {
		t.Fatal(err)
	}
	id := str(meta["id"])
	c := newCodexCollector(model.Agent{ID: id})
	if err := c.parse(path, id); err != nil {
		t.Fatal(err)
	}
	return *c.agents[id]
}

// FT48-02: both CLIs' commands land in one structure, from real
// transcripts. Codex code mode runs two commands from one exec script in
// parallel; each CommandExecution is its own command with its exit code,
// cwd and duration, never the script. Mutations: drop the Codex case, read
// the exec script instead, or lose the cwd/duration → red.
func TestCommandsFromRealTranscripts(t *testing.T) {
	t.Parallel()
	s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
	root := s.Agents[0]
	if err := parseClaude(filepath.Join("testdata", "claude-checks.jsonl"), &root, &s, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if got := commandList(root.Commands); got != "go test ./x|-|ok|done\nmake lint|-|failed|done" {
		t.Fatalf("claude:\n%s", got)
	}
	if got := commandList(codexAgentOf(t, filepath.Join("testdata", "codex-checks.jsonl")).Commands); got != "go test ./x|1|failed|done\nmake lint|2|failed|done" {
		t.Fatalf("codex exec_command:\n%s", got)
	}
	a := codexAgentOf(t, filepath.Join("testdata", "codex-code-mode.jsonl"))
	if got := commandList(a.Commands); got != "make lint|2|failed|done\ngo vet ./x|1|failed|done" {
		t.Fatalf("codex code mode:\n%s", got)
	}
	for _, c := range a.Commands {
		if !strings.HasPrefix(c.Cwd, "/") || strings.HasPrefix(c.Cwd, "file:") || c.Duration <= 0 || c.At.IsZero() {
			t.Fatalf("codex fields: %+v", c)
		}
	}
	if a.LastCheck == nil || a.LastCheck.Label != "go vet" || a.LastCheck.OK {
		t.Fatalf("code mode last check: %+v", a.LastCheck)
	}
}

// The command records carry their whole output in the rollout (hundreds of
// MB in real ones); the transcript reader cuts it before decoding. Escaped
// quotes, backslashes and multibyte text must not end it early, and the
// output may be the item's last field. Mutations: no trim on the Codex
// reader, end the string at an escaped quote, or keep the comma before a
// trailing output → red. A blank output is the one that stays (the reader
// asks whether the command said nothing); any other is gone.
func TestCodexCommandRecordsDropTheirOutput(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("testdata", "codex-code-mode.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	meta, err := readCodexMeta(filepath.Join("testdata", "codex-code-mode.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	id := str(meta["id"])
	for _, tc := range []struct {
		output string
		silent bool // the reader keeps a blank output: the command said nothing
	}{
		{"", true},
		{`  \n\t`, true},
		{`say \"hi\" \\ done`, false},
		{"多字节 输出\\n第二行", false},
		{strings.Repeat("x", 100000), false},
		{strings.Repeat(" ", 100000) + "x", false},
		{` x`, false},
	} {
		output := tc.output
		for _, last := range []bool{false, true} {
			line := `{"timestamp":"2026-11-06T01:00:00.000Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"exec-x","command":["/bin/bash","-lc","go test ./x"],"cwd":"file:///repo","status":"failed","aggregated_output":"` + output + `","exit_code":1}}}`
			if last {
				line = strings.Replace(line, `"aggregated_output":"`+output+`","exit_code":1}`, `"exit_code":1,"aggregated_output":"`+output+`"}`, 1)
			}
			path := filepath.Join(t.TempDir(), "rollout.jsonl")
			if err := os.WriteFile(path, append(src, line+"\n"...), 0o600); err != nil {
				t.Fatal(err)
			}
			c := newCodexCollector(model.Agent{ID: id})
			if err := c.parse(path, id); err != nil {
				t.Fatalf("%.20q last=%v: %v", output, last, err)
			}
			if got := commandList(c.agents[id].Commands); !strings.HasSuffix(got, "\ngo test ./x|1|failed|done") {
				t.Fatalf("%.20q last=%v:\n%s", output, last, got)
			}
			// What the Codex reader hands to the decoder.
			reader := jsonlFile{path: path, trim: c.files[id].jsonl.trim}
			seen := false
			_ = reader.read(nil, func(o object) {
				item := obj(nested(o["payload"], "item"))
				if item["id"] != "exec-x" {
					return
				}
				seen = true
				if _, kept := item["aggregated_output"]; kept != tc.silent || commandSilent(item) != tc.silent {
					t.Fatalf("%.20q last=%v: output kept=%v silent=%v, want %v", output, last, kept, commandSilent(item), tc.silent)
				}
			})
			if !seen {
				t.Fatalf("%.20q last=%v: record not read", output, last)
			}
		}
	}
}

// A Claude background start's result only says it started: the command
// stays running, so it is neither a last check nor a crosscheck result.
// Mutation: end a background command on its start result → red.
func TestCommandsBackground(t *testing.T) {
	a := &model.Agent{}
	var tools streamTools
	for _, l := range strings.Split(strings.TrimSpace(claudeBash("bg", "go test ./x", false, true)), "\n") {
		var o object
		if err := json.Unmarshal([]byte(l), &o); err != nil {
			t.Fatal(err)
		}
		tools.apply(o, "claude")
		for _, part := range arr(nested(o["message"], "content")) {
			if cmd, ok := claudeBashCommand(obj(part), time.Time{}, ""); ok {
				a.Commands.Start(cmd)
			} else if cmd := claudeBashResult(a.Commands, obj(part), time.Time{}); cmd != nil {
				noteCheck(a, *cmd)
			}
		}
	}
	if got := commandList(a.Commands); got != "go test ./x|-|ok|running" || a.LastCheck != nil {
		t.Fatalf("%s %+v", got, a.LastCheck)
	}
	if got := result(tools.Commands[0]); got != CrossUnknown {
		t.Fatalf("crosscheck result %s", got)
	}
}

// BG92-01: the 64-command bound is the Agent snapshot's only. A task's
// crosscheck sees every command of its execution, so a verification
// followed by 70 more commands is still found, for both engines.
// Mutation: bound the task stream like the snapshot → red.
func TestCrosscheckKeepsEveryCommand(t *testing.T) {
	var claude, codex strings.Builder
	claude.WriteString(claudeBash("v", "go test ./x", false, false))
	codex.WriteString(`{"type":"item.completed","item":{"id":"v","type":"command_execution","command":"/bin/bash -lc 'go test ./x'","exit_code":0,"status":"completed"}}` + "\n")
	for i := range 70 {
		claude.WriteString(claudeBash("c"+itoa(i), "git show HEAD~"+itoa(i), false, false))
		codex.WriteString(`{"type":"item.completed","item":{"id":"c` + itoa(i) + `","type":"command_execution","command":"/bin/bash -lc 'git show'","exit_code":0,"status":"completed"}}` + "\n")
	}
	for engine, text := range map[string]string{"claude": claude.String(), "codex": codex.String()} {
		if got := crosscheckOf(t, streamFile(t, text), engine, "go test ./x"); strings.Join(got, ",") != CrossOK {
			t.Fatalf("%s: %v", engine, got)
		}
	}
	s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
	a := s.Agents[0]
	if err := parseClaude(streamFile(t, claude.String()), &a, &s, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if len(a.Commands) != 64 || a.Commands[63].Command != "git show HEAD~69" {
		t.Fatalf("snapshot: %d commands", len(a.Commands))
	}
}

// FT29-02 reads the same structure from a task's own codex exec --json
// stream: a code-mode exec's two parallel commands are matched one by one.
func TestCrosscheckCodeModeStream(t *testing.T) {
	got := crosscheckIn(t, filepath.Join("testdata", "codex-code-mode-exec.jsonl"), "codex", "/tmp", "make lint", "go vet ./x")
	if strings.Join(got, ",") != "failed,failed" {
		t.Fatalf("%v", got)
	}
}
