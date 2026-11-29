package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/state"
)

// codexLoopTemplate is the records of a hand-started Codex turn that ran the
// same failing command `failures` times, each in a code-mode exec script, in
// the field order of a real codex-cli 0.163 rollout. Every record's instant is
// @T@: the fake CLI stamps each as it appends it, because a turn recorded
// before the process launched is settled as interrupted.
func codexLoopTemplate(cwd string, failures int) string {
	js := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	lines := []string{
		`{"timestamp":"@T@","type":"event_msg","payload":{"type":"task_started","turn_id":"t1"}}`,
		`{"timestamp":"@T@","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"修好这个测试"}]}}`,
	}
	for i := 0; i < failures; i++ {
		id := fmt.Sprintf("call-%d", i)
		script := `const r = await tools.exec_command({cmd:"go test ./x"}); text(r.output)`
		lines = append(lines,
			`{"timestamp":"@T@","type":"response_item","payload":{"type":"custom_tool_call","call_id":`+js(id)+`,"name":"exec","input":`+js(script)+`}}`,
			`{"timestamp":"@T@","type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"exec-`+id+`","command":["/bin/bash","-lc","go test ./x"],"cwd":"file://`+cwd+`","status":"failed","aggregated_output":"FAIL","exit_code":1,"duration":{"secs":1,"nanos":0}}}}`,
			`{"timestamp":"@T@","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":`+js(id)+`,"output":[{"type":"input_text","text":"Script completed\nWall time 1.0 seconds\nOutput:\n"}]}}`)
	}
	return strings.Join(lines, "\n") + "\n"
}

// The fake codex binds to its rollout through an open descriptor, then
// appends the template's records one by one, each stamped with its own time.
const fakeCodexAppending = `#!/bin/sh
f="$HOME/.codex/sessions/2026/11/01/rollout-$1.jsonl"
exec 3>>"$f"
while IFS= read -r line; do
  printf '%s\n' "$line" | sed "s/@T@/$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ)/" >> "$f"
done < "$HOME/loop.tpl"
while :; do sleep 1; done
`

// gaps.md 3: a Codex nobody launched through Argo (typed in a terminal) shows
// 「疑似原地打转」 on its row, from the tool results its rollout recorded, the
// same as a managed Agent. The terminal's unmanaged block carries it, ranks it
// below an error, and the menu bar's attention entry names when it began.
func TestTerminalUnmanagedCodexLoopIsSuspected(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	bin := filepath.Join(e.home, "bin")
	sid := "01a191b3-fd10-7ea1-8ee9-e6ed61760099"
	write(t, filepath.Join(e.home, ".codex", "sessions", "2026", "11", "01", "rollout-"+sid+".jsonl"), `{"type":"session_meta","payload":{"id":"`+sid+`","cwd":"`+a+`"}}`+"\n")
	write(t, filepath.Join(e.home, "loop.tpl"), codexLoopTemplate(a, 6))
	writeExec(t, filepath.Join(bin, "codex"), fakeCodexAppending)

	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": a}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": filepath.Join(bin, "codex") + " " + sid + "\n"}, nil)
	got := waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Session != nil && u.Stuck != nil })
	if got.Stuck.Reason != "loop" || got.Stuck.Failures != 6 || got.Stuck.Action != "跑测试 ./x" || len(got.Stuck.Recent) == 0 || got.Stuck.Recent[0].Error != "退出码 1" {
		t.Fatalf("stuck = %+v", got.Stuck)
	}
	if got.State != string(state.Working) || got.Attention != state.AttentionStuck {
		t.Fatalf("a looping Codex still works, ranked after an error: state %q attention %d", got.State, got.Attention)
	}
	var attention struct {
		Agents []attentionAgent `json:"agents"`
	}
	e.api(http.MethodGet, "/api/attention", nil, &attention)
	if len(attention.Agents) != 1 || attention.Agents[0].StuckSince.IsZero() || !attention.Agents[0].StuckSince.Equal(got.Stuck.Since) {
		t.Fatalf("attention: %+v", attention.Agents)
	}
}
