package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/testisolate"
)

func e2eTaskReport() map[string]any {
	return map[string]any{"status": "done", "summary": "fixture complete", "changed": []string{}, "commits": []string{}, "verified": []map[string]any{{"cmd": "fixture check", "ok": true}}, "assumptions": []string{}, "blockers": []string{}}
}

func e2eTaskFrame(kind string, fields map[string]any) string {
	fields["v"], fields["kind"] = 1, kind
	b, _ := json.Marshal(fields)
	return "```argo-task\n" + string(b) + "\n```"
}

// Drive the real binary and detached runners without a server or native
// model. Assertions include JSON stdout on nonzero strict-wait exits.
func TestE2ETaskProtocol(t *testing.T) {
	e := newE2E(t)
	bin, fixtures := filepath.Join(e.base, "bin"), filepath.Join(e.base, "fixtures")
	if err := os.MkdirAll(fixtures, 0700); err != nil {
		t.Fatal(err)
	}
	for i, kv := range e.env {
		if strings.HasPrefix(kv, "PATH=") {
			e.env[i] = "PATH=" + testisolate.Path(bin)
		}
	}
	e.env = append(e.env, "LOOM_CLI_PATH="+bin)
	cfg := `{"tasks":{"maxCPU":1,"maxMem":1},"profiles":[{"name":"CC","command":"claude","engine":"claude"},{"name":"CX","command":"codex","engine":"codex"}]}`
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	for _, engine := range []string{"claude", "codex"} {
		for mode, frame := range map[string]string{
			"done":     e2eTaskFrame("result", map[string]any{"report": e2eTaskReport(), "artifacts": []map[string]string{{"path": "notes.md", "label": "<img src=x onerror=alert(1)>"}}}),
			"question": e2eTaskFrame("question", map[string]any{"summary": "need input", "question": map[string]any{"text": "which output?", "blocking": true}}),
			"blocked":  e2eTaskFrame("blocked", map[string]any{"summary": "missing authorization", "blockers": []string{"needs lead decision"}}),
			"protocol": "```argo-task\n{\"v\":99,\"kind\":\"progress\",\"summary\":\"bad version\"}\n```",
			"bare":     "ordinary assistant text",
		} {
			var events string
			if engine == "claude" {
				events = teamLines(t, map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": frame}}}}, map[string]any{"type": "result", "is_error": false, "result": frame})
			} else {
				events = teamLines(t, map[string]any{"type": "thread.started", "thread_id": "native-codex"}, map[string]any{"type": "item.completed", "item": map[string]any{"type": "agent_message", "id": "answer", "text": frame}}, map[string]any{"type": "turn.completed"})
			}
			if err := os.WriteFile(filepath.Join(fixtures, engine+"-"+mode), []byte(events), 0600); err != nil {
				t.Fatal(err)
			}
		}
		body := fmt.Sprintf(`#!/bin/sh
input=$(cat)
mode=done
for m in question blocked protocol bare slow; do
  if printf '%%s\n' "$input" | grep -qx "case:$m"; then mode="$m"; fi
done
if [ "$mode" = slow ]; then exec sleep 30; fi
cat %q/%s-"$mode"
`, fixtures, engine)
		if err := os.WriteFile(filepath.Join(bin, engine), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Parallel()
	var ids []string
	t.Cleanup(func() {
		for _, id := range ids {
			e.loomdIn(nil, "task", "stop", id)
			e.loomdIn(nil, "task", "wait", id, "--process-only", "--timeout", "5")
		}
	})
	start := func(cli, mode string) string {
		t.Helper()
		out, code := e.loomdIn([]string{"LOOM_RUN_ID=lead"}, "task", "start", "--cli", cli, "--autonomy", "readonly", "-w", e.base, "case:"+mode)
		if code != 0 {
			t.Fatalf("start %s: %d %s", mode, code, out)
		}
		id := strings.Fields(out)[0]
		ids = append(ids, id)
		return id
	}
	wait := func(id string, want int, extra ...string) providers.TaskMeta {
		t.Helper()
		args := append([]string{"task", "wait", id, "--timeout", "5", "--json"}, extra...)
		cmd := exec.Command(e.bin, args...)
		cmd.Env = e.env
		out, err := cmd.Output()
		var exit *exec.ExitError
		code := 0
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if code != want {
			t.Fatalf("wait %s: exit=%d want=%d stdout=%s err=%v", id, code, want, out, err)
		}
		var metas []providers.TaskMeta
		if err := json.Unmarshal(out, &metas); err != nil || len(metas) != 1 {
			t.Fatalf("strict wait JSON: %s %v", out, err)
		}
		return metas[0]
	}
	for _, cli := range []string{"CC", "CX"} {
		for _, scenario := range []struct {
			mode, outcome string
			code          int
		}{
			{"done", providers.OutcomeReportedDone, 0}, {"protocol", providers.OutcomeProtocolError, 1},
			{"bare", providers.OutcomeUnreported, 4}, {"blocked", providers.OutcomeBlocked, 3},
		} {
			id := start(cli, scenario.mode)
			meta := wait(id, scenario.code)
			if meta.Outcome != scenario.outcome {
				t.Fatalf("%s: %+v", scenario.mode, meta)
			}
			if !meta.Ended() {
				wait(id, 0, "--process-only")
			}
		}
	}
	qID := start("CC", "question")
	q := wait(qID, 3)
	wait(qID, 0, "--process-only")
	out, code := e.loomdIn(nil, "task", "events", qID, "--json")
	var events providers.TaskEvents
	if code != 0 || json.Unmarshal([]byte(out), &events) != nil || len(events.Messages) != 1 {
		t.Fatalf("events: %d %s", code, out)
	}
	message := events.Messages[0].ID
	for _, bad := range [][]string{
		{"ack", qID, "--through", message, "--run", "other"},
		{"ack", qID, "--through", qID + ":r0:999", "--run", "lead"},
		{"answer", qID, "--question", "other:r0:1", "-t", "case:done", "--run", "lead"},
	} {
		if out, code := e.loomdIn(nil, append([]string{"task"}, bad...)...); code == 0 {
			t.Fatalf("accepted invalid receipt/answer: %s", out)
		}
	}
	if _, code := e.loomdIn([]string{"LOOM_RUN_ID=other"}, "task", "ack", qID, "--through", message, "--run", "lead"); code == 0 {
		t.Fatal("lead switched run identity")
	}
	if out, code := e.loomdIn(nil, "task", "ack", qID, "--through", message, "--run", "lead"); code != 0 {
		t.Fatalf("ack: %s", out)
	}
	if out, code := e.loomdIn(nil, "task", "status", qID, "--json"); code != 0 || !strings.Contains(out, `"outcome": "blocked"`) {
		t.Fatalf("ack accepted work: %s", out)
	}
	out, code = e.loomdIn(nil, "task", "answer", qID, "--question", message, "-t", "case:done", "--run", "lead")
	if code != 0 {
		t.Fatalf("answer: %s", out)
	}
	next := strings.Fields(out)[0]
	ids = append(ids, next)
	answered := wait(next, 0)
	if answered.Prev != qID || answered.TaskID != q.TaskID || answered.SessionID != q.SessionID || answered.Autonomy != q.Autonomy || answered.Profile != q.Profile {
		t.Fatalf("answer identity changed: %+v", answered)
	}
	home := filepath.Join(e.base, "home", ".claude")
	if q.HomeSource != "native-default" || !sameCanonicalPath(t, q.NativeHome, home) || answered.NativeHome != q.NativeHome || answered.HomeSource != q.HomeSource {
		t.Fatalf("answer home: %q (%s) -> %q (%s)", q.NativeHome, q.HomeSource, answered.NativeHome, answered.HomeSource)
	}
	if out, code := e.loomdIn(nil, "task", "answer", qID, "--question", message, "-t", "case:done", "--run", "lead"); code == 0 {
		t.Fatalf("duplicate answer: %s", out)
	}
	if out, code := e.loomdIn(nil, "task", "list", "--run", "lead", "--json"); code != 0 || !strings.Contains(out, next) {
		t.Fatalf("list: %s", out)
	}
	slow := start("CC", "slow")
	before := time.Now()
	wait(slow, 124, "--timeout", "100ms")
	if time.Since(before) > 2*time.Second {
		t.Fatal("observation timeout waited for worker")
	}
	if _, code := e.loomdIn(nil, "task", "stop", slow); code != 0 {
		t.Fatal("stop failed")
	}
	wait(slow, 1, "--process-only")

	// Resolving to the same default path must not recreate a lost session home.
	if err := os.Rename(home, home+".moved"); err != nil {
		t.Fatal(err)
	}
	if out, code := e.loomdIn(nil, "task", "send", next, "-t", "continue"); code != 1 || !strings.Contains(out, "native_home unavailable") {
		t.Fatalf("send after moving the recorded home: %d %s", code, out)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("expected the recorded home to remain absent, stat: %v", err)
	}
}
