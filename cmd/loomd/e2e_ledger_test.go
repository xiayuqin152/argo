package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeLedgerRun creates an Argo run with a native Claude transcript holding
// two real user messages. `loomd ledger list` must reuse that parser instead
// of keeping a second transcript reader.
func writeLedgerRun(t *testing.T, e *e2e, run string) {
	t.Helper()
	native := filepath.Join(e.base, "native")
	if err := os.MkdirAll(native, 0700); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(native, "lead.jsonl")
	at := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	records := []map[string]any{
		{"type": "user", "uuid": "u1", "timestamp": at.Format(time.RFC3339), "cwd": e.base, "sessionId": run, "message": map[string]any{"role": "user", "content": "先实现订单导出，再补测试"}},
		{"type": "assistant", "uuid": "a1", "timestamp": at.Add(time.Second).Format(time.RFC3339), "cwd": e.base, "sessionId": run, "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "好"}}}},
		{"type": "user", "uuid": "u2", "timestamp": at.Add(2 * time.Minute).Format(time.RFC3339), "cwd": e.base, "sessionId": run, "message": map[string]any{"role": "user", "content": "把帮助文档也更新一下"}},
	}
	var b strings.Builder
	for _, rec := range records {
		line, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(transcript, []byte(b.String()), 0600); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(e.state, "loom", "sessions", run)
	if err := os.MkdirAll(runDir, 0700); err != nil {
		t.Fatal(err)
	}
	manifest := map[string]any{
		"version": 1, "id": run, "created": at.Format(time.RFC3339), "cwd": e.base, "leader": true,
		"profile":         map[string]any{"name": "CC", "engine": "claude", "command": "claude"},
		"root_session_id": run, "transcript": transcript,
	}
	buf, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "manifest.json"), append(buf, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestE2ELedger(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	run := "20261102-090000-ledger"
	writeLedgerRun(t, e, run)

	type list struct {
		Run   string `json:"run"`
		Open  int    `json:"open"`
		Items []struct {
			ID       string `json:"id"`
			Summary  string `json:"summary"`
			Status   string `json:"status"`
			Evidence string `json:"evidence"`
			Reason   string `json:"reason"`
		} `json:"items"`
	}
	out, code := e.loomdIn(nil, "ledger", "list", "--run", run, "--json")
	if code != 0 {
		t.Fatalf("list: %d %s", code, out)
	}
	var got list
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Items) != 2 || got.Open != 2 || got.Items[0].Summary != "先实现订单导出，再补测试" {
		t.Fatalf("items: %+v", got)
	}
	// Re-reading the same transcript (the post-compaction path) must not duplicate.
	out, _ = e.loomdIn(nil, "ledger", "list", "--run", run, "--json")
	var again list
	if err := json.Unmarshal([]byte(out), &again); err != nil || len(again.Items) != 2 {
		t.Fatalf("duplicate after replay: %s", out)
	}

	// Status constraints hold at the command layer too.
	if out, code := e.loomdIn(nil, "ledger", "set", "1", "--status", "done", "--run", run); code == 0 {
		t.Fatalf("done without evidence: %s", out)
	}
	if out, code := e.loomdIn(nil, "ledger", "set", "1", "--status", "declined", "--run", run); code == 0 {
		t.Fatalf("declined without reason: %s", out)
	}
	// A lead may not act on another run through --run.
	if out, code := e.loomdIn([]string{"LOOM_RUN_ID=other"}, "ledger", "set", "1", "--status", "done", "--evidence", "x", "--run", run); code == 0 {
		t.Fatalf("cross-run identity accepted: %s", out)
	}
	if out, code := e.loomdIn(nil, "ledger", "set", "1", "--status", "done", "--evidence", "go test ./...", "--run", run); code != 0 {
		t.Fatalf("set done: %d %s", code, out)
	}
	for _, flag := range []string{"--evidence", "--task", "--reason", "--by"} {
		if out, code := e.loomdIn(nil, "ledger", "set", "1", "--status", "doing", flag, "2", "--run", run); code == 0 || !strings.Contains(out, flag) || strings.Contains(out, "已更新") {
			t.Fatalf("doing with %s must fail explicitly: %d %s", flag, code, out)
		}
	}
	out, code = e.loomdIn(nil, "ledger", "list", "--run", run, "--json")
	if err := json.Unmarshal([]byte(out), &got); code != 0 || err != nil || got.Items[0].Status != "done" || got.Items[0].Evidence != "go test ./..." {
		t.Fatalf("rejected changes lost completion evidence: %d %s, err=%v", code, out, err)
	}

	// UD-12: a greeting is dismissed with a reason and leaves the 待办 count.
	if out, code := e.loomdIn(nil, "ledger", "set", "2", "--status", "dismissed", "--run", run); code == 0 {
		t.Fatalf("dismissed without reason: %s", out)
	}
	if out, code := e.loomdIn(nil, "ledger", "set", "2", "--status", "dismissed", "--reason", "问候", "--run", run); code != 0 || !strings.Contains(out, "待办 0") {
		t.Fatalf("dismiss: %d %s", code, out)
	}
	if out, code := e.loomdIn(nil, "ledger", "list", "--run", run); code != 0 || !strings.Contains(out, "2 [dismissed]") || !strings.Contains(out, "原因：问候") {
		t.Fatalf("dismissed item not listed with its reason: %s", out)
	}
	if out, code := e.loomdIn(nil, "ledger", "set", "2", "--status", "open", "--run", run); code != 0 {
		t.Fatalf("reopen: %d %s", code, out)
	}

	if out, code := e.loomdIn(nil, "ledger", "split", "2", "-t", "更新帮助文档", "-t", "更新截图", "--run", run); code != 0 {
		t.Fatalf("split: %d %s", code, out)
	}
	out, _ = e.loomdIn(nil, "ledger", "list", "--open", "--run", run, "--json")
	var open list
	if err := json.Unmarshal([]byte(out), &open); err != nil {
		t.Fatal(err)
	}
	if len(open.Items) != 2 || open.Items[0].ID != "2.1" || open.Items[1].ID != "2.2" {
		t.Fatalf("open after split: %+v", open)
	}
	if out, _ := e.loomdIn(nil, "ledger", "list", "--run", run); !strings.Contains(out, "被取代") && !strings.Contains(out, "[superseded]") {
		t.Fatalf("split parent not retained: %s", out)
	}
}
