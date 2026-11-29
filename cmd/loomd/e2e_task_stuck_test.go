package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/testisolate"
)

// FT129-02: a running worker that keeps failing the same command shows one
// read-only line in `task status`, `task list` and a timed-out `task wait`
// (exit code unchanged), from serve's 卡住检测; without serve the line is
// left out and nothing fails. The fake prints Claude 2.1.289's real
// stream-json shapes (task_admission-evidence/stream-shape-claude-2.1.289.jsonl):
// timestamped tool_use / tool_result records, is_error on the failure
// and its output after the "Exit code N" line (a command that fails says why).
func TestE2ETaskStuckLine(t *testing.T) {
	e := newE2E(t)
	bin := filepath.Join(e.base, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	release := filepath.Join(e.base, "release")
	fake := `#!/bin/sh
sid=s
while [ $# -gt 0 ]; do [ "$1" = --session-id ] && sid=$2; shift; done
cat > /dev/null
i=0
while [ $i -lt 6 ]; do
  i=$((i+1))
  now=$(date -u +%Y-%m-%dT%H:%M:%S.000Z)
  echo '{"type":"assistant","message":{"id":"m'$i'","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"tool_use","id":"toolu_'$i'","name":"Bash","input":{"command":"go test ./x","description":"run"}}],"stop_reason":null,"usage":{"input_tokens":1,"output_tokens":1}},"parent_tool_use_id":null,"session_id":"'$sid'","uuid":"a'$i'","timestamp":"'$now'"}'
  printf '%s\n' '{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"Exit code 1\nFAIL x","is_error":true,"tool_use_id":"toolu_'$i'"}]},"parent_tool_use_id":null,"session_id":"'$sid'","uuid":"u'$i'","timestamp":"'$now'","tool_use_result":"Error: Exit code 1"}'
done
while [ ! -f "$RELEASE" ]; do sleep 0.05; done
echo '{"type":"result","subtype":"success","is_error":false,"result":"done","session_id":"'$sid'"}'
`
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	for i, kv := range e.env {
		if strings.HasPrefix(kv, "PATH=") {
			e.env[i] = "PATH=" + testisolate.Path(bin)
		}
	}
	e.env = append(e.env, "LOOM_CLI_PATH="+bin, "RELEASE="+release)
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(`{"gateway":{"listen":"127.0.0.1:0"},"tasks":{"maxCPU":1,"maxMem":1},"profiles":[{"name":"CC","command":"claude","engine":"claude"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	e.startDaemon()
	t.Cleanup(func() { os.WriteFile(release, nil, 0600) })
	out, code := e.loomdIn(nil, "task", "start", "--cli", "CC", "--autonomy", "readonly", "-w", e.base, "loop")
	if code != 0 {
		t.Fatalf("start: %d %s", code, out)
	}
	id := strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
	const line = "疑似原地打转：跑测试 ./x 失败 6 次（自 "
	deadline := time.Now().Add(20 * time.Second)
	for {
		out, _ = e.loomdIn(nil, "task", "status", id)
		if strings.Contains(out, line) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("status never showed the loop:\n%s", out)
		}
		time.Sleep(200 * time.Millisecond)
	}
	var status struct {
		Status string `json:"status"`
		Stuck  *struct {
			Reason   string `json:"reason"`
			Failures int    `json:"failures"`
		} `json:"stuck"`
	}
	out, _ = e.loomdIn(nil, "task", "status", id, "--json")
	if err := json.Unmarshal([]byte(out), &status); err != nil || status.Status != "running" || status.Stuck == nil || status.Stuck.Reason != "loop" || status.Stuck.Failures != 6 {
		t.Fatalf("status --json: %v\n%s", err, out)
	}
	if out, code := e.loomdIn(nil, "task", "list"); code != 0 || !strings.Contains(out, id) || !strings.Contains(out, "  "+line) {
		t.Fatalf("list: %d\n%s", code, out)
	}
	if out, code := e.loomdIn(nil, "task", "wait", id, "--timeout", "1"); code != 124 || !strings.Contains(out, line) {
		t.Fatalf("timed-out wait: %d\n%s", code, out)
	}
	if out, code := e.loomdIn(nil, "task", "wait", id, "--any", "--timeout", "1"); code != 124 || !strings.Contains(out, "  "+id+" "+line) {
		t.Fatalf("timed-out wait --any: %d\n%s", code, out)
	}
	// Without serve the line is left out; the commands still work.
	if out, err := e.loomd("stop"); err != nil {
		t.Fatalf("stop: %v %s", err, out)
	}
	if out, code := e.loomdIn(nil, "task", "status", id); code != 0 || strings.Contains(out, "疑似") || !strings.Contains(out, "running") {
		t.Fatalf("status without serve: %d\n%s", code, out)
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if out, code := e.loomdIn(nil, "task", "wait", id, "--process-only", "--timeout", "20"); code != 0 && code != 4 {
		t.Fatalf("wait after release: %d %s", code, out)
	}
}
