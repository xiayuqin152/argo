package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/testisolate"
)

// afterFake installs a claude fake whose prompt decides the outcome:
// case:fail exits 1 with an error result, case:slow never finishes, case:text
// only writes prose (no result frame), anything else emits a valid
// reported_done frame. case:escalate first tries to start a full task from
// the worker's own shell, with and without its LOOM_TASK_ID, then a
// workspace one (sub-agents, BG78-01) without it, and appends
// each exit code and message to $ESCALATE_OUT.
func afterFake(t *testing.T, bin string) {
	t.Helper()
	okFrame := e2eTaskFrame("result", map[string]any{"report": e2eTaskReport()})
	okEvents := teamLines(t,
		map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": okFrame}}}},
		map[string]any{"type": "result", "is_error": false, "result": okFrame})
	body := `#!/bin/sh
input=$(cat)
case "$input" in
  *case:slow*) exec sleep 60;;
  *case:fail*) echo '{"type":"result","is_error":true,"result":"boom"}'; exit 1;;
  *case:text*) echo '{"type":"result","is_error":false,"result":"先汇报一下进度"}'; exit 0;;
  *case:escalate*)
    "$LOOMD_BIN" task start --cli CC --autonomy full -w "$PWD" up >> "$ESCALATE_OUT" 2>&1; echo "rc=$?" >> "$ESCALATE_OUT"
    env -u LOOM_TASK_ID "$LOOMD_BIN" task start --cli CC --autonomy full -w "$PWD" up >> "$ESCALATE_OUT" 2>&1; echo "rc=$?" >> "$ESCALATE_OUT"
    env -u LOOM_TASK_ID "$LOOMD_BIN" task start --cli CC --autonomy workspace -w "$PWD" up >> "$ESCALATE_OUT" 2>&1; echo "rc=$?" >> "$ESCALATE_OUT";;
esac
cat <<'EOF'
` + okEvents + `EOF
`
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
}

func TestE2ETaskAfterDependencies(t *testing.T) {
	e := newE2E(t)
	bin := filepath.Join(e.base, "bin")
	afterFake(t, bin)
	t.Parallel()
	for i, kv := range e.env {
		if strings.HasPrefix(kv, "PATH=") {
			e.env[i] = "PATH=" + testisolate.Path(bin)
		}
	}
	e.env = append(e.env, "LOOM_CLI_PATH="+bin)
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(`{"tasks":{"maxCPU":1,"maxMem":1},"profiles":[{"name":"CC","command":"claude","engine":"claude"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	firstID := func(out string) string { return strings.TrimSpace(strings.SplitN(out, "\n", 2)[0]) }
	start := func(prompt string, after ...string) string {
		t.Helper()
		args := []string{"task", "start", "--cli", "CC", "--autonomy", "readonly", "-w", e.base}
		if len(after) > 0 {
			args = append(args, "--after", strings.Join(after, ","))
		}
		args = append(args, prompt)
		out, code := e.loomdIn(nil, args...)
		if code != 0 {
			t.Fatalf("start %q: %d %s", prompt, code, out)
		}
		return firstID(out)
	}
	waitCode := func(id string, extra ...string) (string, int) {
		t.Helper()
		args := append([]string{"task", "wait", id, "--timeout", "10", "--json"}, extra...)
		return e.loomdIn(nil, args...)
	}
	status := func(id string) struct {
		Status        string `json:"status"`
		Outcome       string `json:"outcome"`
		BlockedReason string `json:"blocked_reason"`
		After         []string
	} {
		t.Helper()
		out, code := e.loomdIn(nil, "task", "status", id, "--json")
		if code != 0 {
			t.Fatalf("status: %d %s", code, out)
		}
		var v struct {
			Status        string `json:"status"`
			Outcome       string `json:"outcome"`
			BlockedReason string `json:"blocked_reason"`
			After         []string
		}
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}

	// Success chain: a satisfied prerequisite starts the dependent at once.
	a := start("first")
	if out, code := waitCode(a); code != 0 {
		t.Fatalf("first: %d %s", code, out)
	}
	b := start("second", a)
	if out, code := waitCode(b); code != 0 {
		t.Fatalf("dependent: %d %s", code, out)
	}
	if s := status(b); s.Status != "done" || s.Outcome != "reported_done" || len(s.After) != 1 || s.After[0] != a {
		t.Fatalf("dependent status: %+v", s)
	}

	// Failure propagation: the dependent becomes blocked, not failed, and
	// `task wait` reports exit 3.
	f := start("case:fail")
	if out, code := waitCode(f); code != 1 {
		t.Fatalf("failing prerequisite: %d %s", code, out)
	}
	d := start("blocked by failure", f)
	out, code := waitCode(d)
	if code != 3 || !strings.Contains(out, "exit 3") {
		t.Fatalf("blocked wait: %d %s", code, out)
	}
	s := status(d)
	if s.Status != "queued" || s.Outcome != "blocked" || !strings.Contains(s.BlockedReason, f) {
		t.Fatalf("failure propagation: %+v", s)
	}
	if out, code := e.loomdIn(nil, "task", "status", d); code != 0 || !strings.Contains(out, "blocked:") {
		t.Fatalf("blocked status text: %d %s", code, out)
	}

	// Cancellation propagation and queued-as-continuing semantics.
	slow := start("case:slow")
	pending := start("blocked by cancellation", slow)
	out, code = waitCode(pending, "--timeout", "1")
	if code != 124 || !strings.Contains(out, "exit 124") {
		t.Fatalf("queued dependent should continue: %d %s", code, out)
	}
	if out, code := e.loomdIn(nil, "task", "stop", slow); code != 0 {
		t.Fatalf("stop: %s", out)
	}
	if out, code := waitCode(slow); code != 1 {
		t.Fatalf("cancelled prerequisite: %d %s", code, out)
	}
	out, code = waitCode(pending)
	if code != 3 {
		t.Fatalf("cancel propagation: %d %s", code, out)
	}
	if s := status(pending); !strings.Contains(s.BlockedReason, "cancelled") {
		t.Fatalf("cancel reason: %+v", s)
	}

	// Unknown and duplicate prerequisites are rejected before creation.
	if out, code := e.loomdIn(nil, "task", "start", "--cli", "CC", "-w", e.base, "--after", "t-does-not-exist", "x"); code == 0 || !strings.Contains(out, "不存在") {
		t.Fatalf("unknown prerequisite: %d %s", code, out)
	}
	if out, code := e.loomdIn(nil, "task", "start", "--cli", "CC", "-w", e.base, "--after", a+","+a, "x"); code == 0 || !strings.Contains(out, "重复") {
		t.Fatalf("duplicate prerequisite: %d %s", code, out)
	}
}
