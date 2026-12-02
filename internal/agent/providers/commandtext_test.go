package providers

import (
	"fmt"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func TestExecScriptCommands(t *testing.T) {
	t.Parallel()
	// One exec script, three quote styles and a template value the agent
	// fills in at run time.
	input := "const r = await Promise.allSettled([\n" +
		`  tools.exec_command({cmd:"extcli --json x --branch \"trace/d\"",yield_time_ms:1000}),` + "\n" +
		"  tools.exec_command({cmd:`echo a > m/p.json`}),\n" +
		`  tools.exec_command({cmd:'bash /h/s.sh it',workdir:'/w'}),` + "\n" +
		"  tools.exec_command({cmd:`ls ${dir}`}),\n" +
		`]);text(r)`
	want := "extcli --json x --branch \"trace/d\"\necho a > m/p.json\nbash /h/s.sh it\nls ${dir}"
	if got := execScriptCommands(input); got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

// recordingReader is a CommandReader that writes down what it is handed.
type recordingReader struct {
	mu                sync.Mutex
	started, returned []string
}

func (r *recordingReader) Started(a *model.Agent, call, command string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.started = append(r.started, fmt.Sprintf("%s %s %s %q", a.ID, call, at.UTC().Format("15:04:05"), command))
}

func (r *recordingReader) Returned(a *model.Agent, call string, result func() (bool, string)) {
	failed, out := result()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.returned = append(r.returned, fmt.Sprintf("%s %s %v %q", a.ID, call, failed, out))
}

// BG463-01: the parsers hand every shell command and its result to the
// registered reader and name no tool themselves. Not parallel: the reader
// is process-wide (parallel tests start after this one).
func TestCommandReaderSeesEachEngine(t *testing.T) {
	r := &recordingReader{}
	SetCommandReader(r)
	t.Cleanup(func() { SetCommandReader(nil) })

	use := func(ts, id, name string, in object) object {
		return claudeAssistant(ts, "tool_use", object{"type": "tool_use", "id": id, "name": name, "input": in})
	}
	result := func(ts, id string, isErr bool, content any) object {
		return claudeRec("user", ts, object{"role": "user", "content": []any{object{"type": "tool_result", "tool_use_id": id, "is_error": isErr, "content": content}}}, nil)
	}
	claudeStateOf(t,
		use("2026-11-01T10:00:01.000Z", "b1", "Bash", object{"command": "make x"}),
		result("2026-11-01T10:00:02.000Z", "b1", false, []any{object{"type": "text", "text": "done"}}),
		use("2026-11-01T10:00:03.000Z", "b2", "Bash", object{"command": "false"}),
		result("2026-11-01T10:00:04.000Z", "b2", true, "Exit code 1"),
		use("2026-11-01T10:00:05.000Z", "r1", "Read", object{"file_path": "/x"}))
	if want := []string{`root b1 10:00:01 "make x"`, `root b2 10:00:03 "false"`}; !reflect.DeepEqual(r.started, want) {
		t.Fatalf("claude started %q", r.started)
	}
	if want := []string{`root b1 false "done"`, `root b2 true "Exit code 1"`}; len(r.returned) < 2 || !reflect.DeepEqual(r.returned[:2], want) {
		t.Fatalf("claude returned %q", r.returned)
	}

	r.started, r.returned = nil, nil
	path := filepath.Join(t.TempDir(), "root.jsonl")
	out := func(id, text string, second int) object {
		return native("response_item", object{"type": "custom_tool_call_output", "call_id": id, "output": []any{object{"type": "input_text", "text": text}}}, second)
	}
	writeLines(t, path, codexMeta("root", "", ""),
		execCall("await tools.exec_command({cmd:\"make a\"}); await tools.exec_command({cmd:'make b'})", 1),
		out("cawa", "Script completed\nOutput:\n{\"exit_code\":2,\"output\":\"no\"}", 2),
		call("fc1", "exec_command", object{"cmd": "make c"}, 3),
		native("response_item", object{"type": "function_call_output", "call_id": "fc1", "output": "Process exited with code 0\nOutput:\nok"}, 4),
		call("fc2", "shell", object{"command": []any{"bash", "-lc", "make d"}}, 5),
		native("response_item", object{"type": "function_call_output", "call_id": "fc2", "output": `{"session_id":3}`}, 6))
	c := newCodexCollector(model.Agent{ID: "root"})
	c.parse(path, "root")
	if len(r.started) != 3 || r.started[0] != `root cawa 00:00:01 "make a\nmake b"` || r.started[1] != `root fc1 00:00:03 "make c"` {
		t.Fatalf("codex started %q", r.started)
	}
	failed := map[string]bool{}
	for _, x := range r.returned {
		var id string
		var f bool
		fmt.Sscanf(x, "root %s %t", &id, &f)
		failed[id] = f
	}
	// A non-zero exit failed; exit 0 and a command still running did not.
	if len(failed) != 3 || !failed["cawa"] || failed["fc1"] || failed["fc2"] {
		t.Fatalf("codex returned %q", r.returned)
	}
}

func TestCodexCodeModeCommandReaderSeesOutputAfterCommandExecution(t *testing.T) {
	r := &recordingReader{}
	SetCommandReader(r)
	t.Cleanup(func() { SetCommandReader(nil) })

	path := filepath.Join(t.TempDir(), "codemode.jsonl")
	writeLines(t, path,
		codexMeta("root", "", ""),
		execCall(`await tools.exec_command({cmd:"make build"}); await tools.exec_command({cmd:"make test"})`, 1),
		native("event_msg", object{"type": "item_completed", "item": object{
			"type": "CommandExecution", "id": "cmd1", "command": []any{"/bin/bash", "-lc", "make build"},
			"status": "completed", "exit_code": 0, "aggregated_output": "ok\n",
		}}, 2),
		native("event_msg", object{"type": "item_completed", "item": object{
			"type": "CommandExecution", "id": "cmd2", "command": []any{"/bin/bash", "-lc", "make test"},
			"status": "completed", "exit_code": 0, "aggregated_output": "pass\n",
		}}, 3),
		native("response_item", object{"type": "custom_tool_call_output", "call_id": "cawa", "output": "Script completed\nOutput:\n{\"version\":\"9.9.9\"}"}, 4),
	)
	c := newCodexCollector(model.Agent{ID: "root"})
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	if len(r.started) != 1 || len(r.returned) != 1 {
		t.Fatalf("expected 1 started and 1 returned after CommandExecution items, got started=%q returned=%q", r.started, r.returned)
	}
	if want := `root cawa false "Script completed\nOutput:\n{\"version\":\"9.9.9\"}\n"`; r.returned[0] != want {
		t.Fatalf("returned[0] = %s, want %s", r.returned[0], want)
	}
}
