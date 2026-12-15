package usagestats

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

func claudeUpstreamError(id, stamp, model, text string) string {
	return line(map[string]any{
		"type": "assistant", "timestamp": stamp, "cwd": "/work/upstream", "uuid": "u-" + id, "isApiErrorMessage": true,
		"message": map[string]any{"id": id, "model": model, "role": "assistant", "content": []any{map[string]any{"type": "text", "text": text}}},
	})
}

func TestUpstreamStatusAcrossEnginesAndBurstLifecycle(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	now := fixedNow()
	opts := Options{
		StateFile: filepath.Join(t.TempDir(), "usage.json"), Location: fixedNow().Location(), Now: func() time.Time { return now },
		Homes: []Home{
			{Path: claude, Engine: "claude", Label: "Claude Code", Wrappers: []Wrapper{{Name: "Shared CC", Command: "sharedcc", Models: []string{"vendor/*"}}}},
			{Path: codex, Engine: "codex", Label: "Codex"},
		},
	}
	const noEligible = "API Error: 503 no eligible upstream account"
	for i, sid := range []string{
		"aaaaaaaa-0000-0000-0000-000000000001",
		"aaaaaaaa-0000-0000-0000-000000000002",
		"aaaaaaaa-0000-0000-0000-000000000003",
	} {
		path := filepath.Join(claude, "projects", "-work-upstream", sid+".jsonl")
		stamp := now.Add(-time.Duration(i+1) * time.Minute).Format(time.RFC3339)
		writeFile(t, path,
			claudeUpstreamError("msg-"+sid+"-a", stamp, "vendor/model-a", noEligible)+
				claudeUpstreamError("msg-"+sid+"-b", stamp, "vendor/model-a", noEligible))
		if i == 0 {
			// A duplicate in this file and another copy in a fork count once.
			appendFile(t, path, claudeUpstreamError("msg-"+sid+"-a", stamp, "vendor/model-a", noEligible))
			writeFile(t, filepath.Join(claude, "projects", "-work-upstream", "fork.jsonl"), claudeUpstreamError("msg-"+sid+"-a", stamp, "vendor/model-a", noEligible))
			appendFile(t, path, claudeRecord("success-1", now.Add(-20*time.Minute).Format(time.RFC3339), "/work/upstream", "vendor/model-a", 10, 2, 0, 0))
		}
	}
	rollout := filepath.Join(codex, "sessions", "2026", "11", "02", "rollout-2026-11-02T10-00-00-019a2b3c-4d5e-7f60-8a9b-0c1d2e3f4a5b.jsonl")
	writeFile(t, rollout,
		codexTurn(now.Add(-30*time.Minute).Format(time.RFC3339), "/work/upstream", "vendor/model-b")+
			codexTokens(now.Add(-29*time.Minute).Format(time.RFC3339), 20, 0, 3)+
			line(map[string]any{"type": "event_msg", "timestamp": now.Add(-2 * time.Minute).Format(time.RFC3339), "payload": map[string]any{"type": "task_complete", "turn_id": "turn-1", "error": map[string]any{"message": "exceeded retry limit, last status: 429 Too Many Requests"}}})+
			line(map[string]any{"type": "event_msg", "timestamp": now.Add(-time.Minute).Format(time.RFC3339), "payload": map[string]any{"type": "task_complete", "turn_id": "turn-2", "error": map[string]any{"message": "400 invalid request"}}}))

	svc, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	status := svc.UpstreamStatus(1)
	if status.Requests != 2 || status.Errors != 7 || status.ErrorRate < 77.7 || status.ErrorRate > 77.8 {
		t.Fatalf("totals: %+v", status)
	}
	if status.Burst == nil || status.Burst.Kind != providers.UpstreamNoEligible || status.Burst.Errors != 6 || status.Burst.Sessions != 3 || !strings.Contains(status.Burst.Text, "3 个会话") {
		t.Fatalf("burst: %+v", status.Burst)
	}
	if got := svc.Attention(); got == nil || got.Text != status.Burst.Text {
		t.Fatalf("attention: %+v", got)
	}
	byKind := map[string]int{}
	for _, r := range status.ByKind {
		byKind[r.Name] = r.Errors
	}
	if byKind[providers.UpstreamNoEligible] != 6 || byKind[providers.UpstreamRateLimit] != 1 || len(byKind) != 2 {
		t.Fatalf("by kind: %+v", status.ByKind)
	}
	byCLI := map[string]UpstreamRank{}
	for _, r := range status.ByCLI {
		byCLI[r.Name] = r
	}
	if byCLI["Shared CC"].Errors != 6 || byCLI["Shared CC"].Sessions != 3 || byCLI["Codex"].Errors != 1 {
		t.Fatalf("by cli: %+v", status.ByCLI)
	}
	byModel := map[string]UpstreamRank{}
	for _, r := range status.ByModel {
		byModel[r.Name] = r
	}
	if byModel["vendor/model-a"].Errors != 6 || byModel["vendor/model-b"].Errors != 1 {
		t.Fatalf("by model: %+v", status.ByModel)
	}
	hourErrors := 0
	for _, h := range status.Hourly {
		hourErrors += h.Errors
	}
	if len(status.Hourly) != 24 || hourErrors != 7 {
		t.Fatalf("hourly: %+v", status.Hourly)
	}

	// Incremental append counts a new native id once; cache reload preserves it.
	appendFile(t, rollout, line(map[string]any{"type": "event_msg", "timestamp": now.Format(time.RFC3339), "payload": map[string]any{"type": "task_complete", "turn_id": "turn-3", "error": map[string]any{"message": "503 the upstream request failed"}}}))
	scan(t, svc)
	if got := svc.UpstreamStatus(1).Errors; got != 8 {
		t.Fatalf("after append: %d", got)
	}
	if err := svc.Flush(); err != nil {
		t.Fatal(err)
	}
	svc2, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc2)
	if got := svc2.UpstreamStatus(1).Errors; got != 8 {
		t.Fatalf("after cache reload: %d", got)
	}

	now = now.Add(11 * time.Minute)
	if got := svc2.UpstreamStatus(1).Burst; got != nil {
		t.Fatalf("expired burst: %+v", got)
	}
}

func TestUpstreamErrorsSurviveForkAndSeparateHomes(t *testing.T) {
	base := t.TempDir()
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	const sid = "aaaaaaaa-0000-0000-0000-000000000001"
	stamp := fixedNow().Add(-time.Minute).Format(time.RFC3339)
	const text = "API Error: 503 no eligible upstream account"
	first := filepath.Join(a, "projects", "-w", sid+".jsonl")
	writeFile(t, first, claudeUpstreamError("one", stamp, "m", text))
	writeFile(t, filepath.Join(b, "projects", "-w", sid+".jsonl"), claudeUpstreamError("two", stamp, "m", text))
	writeFile(t, filepath.Join(b, "projects", "-w", sid, "subagents", "a.jsonl"), claudeUpstreamError("one", stamp, "m", text))
	svc, err := New(Options{StateFile: filepath.Join(base, "state", "usage.json"), Location: fixedNow().Location(), Now: fixedNow,
		Homes: []Home{{Path: a, Engine: "claude", Label: "A"}, {Path: b, Engine: "claude", Label: "B"}}})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	if got := svc.upstreamStatus(1, time.Hour, 2, 2); got.Errors != 2 || got.ByKind[0].Sessions != 2 || got.Burst == nil || svc.upstreamBurst(time.Hour, 2, 2) == nil {
		t.Errorf("independent error sessions across homes: %+v burst=%v", got.ByKind, got.Burst)
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	again, err := New(svc.opts)
	if err != nil {
		t.Fatal(err)
	}
	scan(t, again)
	if got := again.UpstreamStatus(1); got.Errors != 2 || len(got.ByCLI) != 1 || got.ByCLI[0].Name != "B" || got.ByCLI[0].Sessions != 1 {
		t.Errorf("surviving error copy: %+v", got.ByCLI)
	}
}
