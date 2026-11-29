package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/testisolate"
)

func TestE2ETaskSendRoundName(t *testing.T) {
	e := newE2E(t)
	bin := filepath.Join(e.base, "bin")
	for i, kv := range e.env {
		if strings.HasPrefix(kv, "PATH=") {
			e.env[i] = "PATH=" + testisolate.Path(bin)
		}
	}
	e.env = append(e.env, "LOOM_CLI_PATH="+bin)
	cfg := `{"tasks":{"maxCPU":1,"maxMem":1},"profiles":[{"name":"CC","command":"claude","engine":"claude"}]}`
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	frame := e2eTaskFrame("result", map[string]any{"report": e2eTaskReport()})
	fixture := filepath.Join(e.base, "response.jsonl")
	events := teamLines(t,
		map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": frame}}}},
		map[string]any{"type": "result", "is_error": false, "result": frame})
	if err := os.WriteFile(fixture, []byte(events), 0600); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("#!/bin/sh\ncat >/dev/null\ncat %q\n", fixture)
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	t.Parallel()
	var ids []string
	t.Cleanup(func() {
		for _, id := range ids {
			e.loomdIn(nil, "task", "stop", id)
			e.loomdIn(nil, "task", "wait", id, "--process-only", "--timeout", "5")
		}
	})
	wait := func(id string) map[string]any {
		t.Helper()
		if out, code := e.loomdIn(nil, "task", "wait", id, "--timeout", "10"); code != 0 {
			t.Fatalf("wait %s: %d %s", id, code, out)
		}
		return taskJSON(t, e, id)
	}
	send := func(args ...string) map[string]any {
		t.Helper()
		out, code := e.loomdIn(nil, append([]string{"task", "send"}, args...)...)
		if code != 0 {
			t.Fatalf("send %v: %d %s", args, code, out)
		}
		id := strings.Fields(out)[0]
		ids = append(ids, id)
		return wait(id)
	}

	out, code := e.loomdIn(nil, "task", "start", "--cli", "CC", "--autonomy", "readonly", "--name", "family-title", "-w", e.base, "first prompt")
	if code != 0 {
		t.Fatalf("start: %d %s", code, out)
	}
	firstID := strings.Fields(out)[0]
	ids = append(ids, firstID)
	first := wait(firstID)
	second := send(firstID, "--round-name", "round-two", "-t", "second prompt")
	if second["name"] != "round-two" || second["task_id"] != first["task_id"] || second["prev"] != firstID || second["session_id"] != first["session_id"] || second["resume"] != true || second["autonomy"] != first["autonomy"] {
		t.Fatalf("named send: first=%+v second=%+v", first, second)
	}
	if got := taskJSON(t, e, firstID); got["name"] != "family-title" {
		t.Fatalf("historical title changed: %+v", got)
	}
	third := send(second["id"].(string), "-t", "third prompt")
	if third["name"] != "round-two" || third["prev"] != second["id"] || third["task_id"] != first["task_id"] || third["session_id"] != first["session_id"] {
		t.Fatalf("default send: %+v", third)
	}
	fourth := send("--name", "family-title", "--round-name", "round-four", "-t", "fourth prompt")
	if fourth["name"] != "round-four" || fourth["prev"] != third["id"] || fourth["task_id"] != first["task_id"] || fourth["session_id"] != first["session_id"] {
		t.Fatalf("send by family name: %+v", fourth)
	}

	out, code = e.loomdIn(nil, "task", "board", firstID, "--json")
	var rows []struct {
		Family     string `json:"family"`
		Name       string `json:"name"`
		FamilyName string `json:"familyName"`
		Latest     string `json:"latest"`
		Rounds     int    `json:"rounds"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &rows) != nil || len(rows) != 1 || rows[0].Name != "round-four" || rows[0].FamilyName != "family-title" || rows[0].Latest != fourth["id"] || rows[0].Rounds != 4 {
		t.Fatalf("board: %d %s %+v", code, out, rows)
	}
	for _, name := range []string{"family-title", "round-four"} {
		out, code = e.loomdIn(nil, "task", "status", "--name", name, "--json")
		var got map[string]any
		if code != 0 || json.Unmarshal([]byte(out), &got) != nil || got["id"] != fourth["id"] {
			t.Fatalf("status --name %s: %d %s", name, code, out)
		}
	}
	out, code = e.loomdIn(nil, "task", "send", "--help")
	if code != 0 || !strings.Contains(out, "round-name") || !strings.Contains(out, "act on the latest round of the task family with this name") {
		t.Fatalf("send help: %d %s", code, out)
	}
}
