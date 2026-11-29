package providers

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
)

// waitManual polls a ManualTails until its first background read finished.
func waitManual(t *testing.T, tails *ManualTails, s ManualSession) model.Snapshot {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if snap, ok := tails.Snapshot(s); ok {
			return snap
		}
		if time.Now().After(deadline) {
			t.Fatal("the first read never finished")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// cli_more 缺口 3: a bound manual transcript goes through the managed parsers:
// the first read in the background (not ready meanwhile), then only appended
// records, and a replaced transcript from its start.
func TestManualTailsReadTheBoundTranscript(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	writeLines(t, path, claudeRec("user", at(1), object{"role": "user", "content": "hi"}, nil), claudeToolUse(at(2), "bash-1"))
	var tails ManualTails
	t.Cleanup(tails.Close)
	s := ManualSession{Engine: "claude", ID: "s", Transcript: path}
	if _, ok := tails.Snapshot(s); ok {
		t.Fatal("the first read must not run inline")
	}
	snap := waitManual(t, &tails, s)
	if lead := snap.Agents[0]; lead.Status != model.Active || lead.Ask != nil {
		t.Fatalf("running turn: %+v", lead)
	}
	ask := claudeAssistant(at(3), "tool_use", object{"type": "tool_use", "id": "ask-1", "name": "AskUserQuestion",
		"input": object{"questions": []any{object{"question": "选哪个？", "options": []any{object{"label": "A"}, object{"label": "B"}}}}}})
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(encoded(t, ask))
	f.Close()
	snap, ok := tails.Snapshot(s)
	if !ok || snap.Agents[0].Ask == nil || snap.Agents[0].Ask.Text != "选哪个？" || len(snap.Agents[0].Ask.Options) != 2 {
		t.Fatalf("appended question: %v %+v", ok, snap.Agents)
	}
	// Records before the CLI process started belong to an earlier process.
	s.Started = time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC)
	if snap, _ = tails.Snapshot(s); snap.Agents[0].Ask != nil || snap.Agents[0].Status == model.Active {
		t.Fatalf("an earlier process's turn is still open: %+v", snap.Agents[0])
	}
	s.Started = time.Time{}
	// Replaced by a shorter transcript: read again from its start.
	writeLines(t, path, claudeRec("user", at(1), object{"role": "user", "content": "hi"}, nil), claudeText(at(4)))
	if snap, ok = tails.Snapshot(s); !ok || snap.Agents[0].Ask != nil || snap.Agents[0].Status == model.Active {
		t.Fatalf("after truncation: %v %+v", ok, snap.Agents[0])
	}

	codex := filepath.Join(dir, "rollout.jsonl")
	writeLines(t, codex, codexMeta("root", "", ""), call("q1", "request_user_input", object{"questions": []any{object{"question": "继续？", "options": []any{"是", "否"}}}}, 1))
	cs := ManualSession{Engine: "codex", ID: "root", Transcript: codex}
	snap = waitManual(t, &tails, cs)
	if a := snap.Agents[0].Ask; a == nil || a.Text != "继续？" || len(a.Options) != 2 {
		t.Fatalf("codex question: %+v", snap.Agents)
	}
}
