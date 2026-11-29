package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/state"
	"loom/internal/sessions"
)

func TestExternalCacheAndRegistryWorkReachAttention(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "cache")
	ws := e.workspace(root)
	file := filepath.Join(e.home, "cache-transcript.jsonl")
	now := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	id := "cache-external"
	b, _ := json.Marshal(map[string]any{"type": "assistant", "sessionId": id, "uuid": "a1", "timestamp": now.Format(time.RFC3339Nano), "message": map[string]any{"role": "assistant", "content": "Finished.", "stop_reason": "end_turn", "usage": map[string]any{"input_tokens": 1000, "cache_read_input_tokens": 411_000}}})
	write(t, file, string(b)+"\n")
	row := sessions.External{Engine: "claude", ID: id, CWD: root, Transcript: file, Live: true}
	publish := func(r sessions.External) attentionAgent {
		t.Helper()
		e.s.external.mu.Lock()
		e.s.external.report = sessions.ExternalReport{Supported: true, Sessions: []sessions.External{r}}
		e.s.external.ready = true
		e.s.external.subs = map[chan struct{}]string{make(chan struct{}): ws}
		e.s.external.mu.Unlock()
		a, q, err := e.s.externalAttention()
		if err != nil || len(a) != 1 {
			t.Fatal(a, q, err)
		}
		if a[0].CacheTokens != 412_000 || a[0].CacheTTLSeconds != 300 || !a[0].CacheExpiresAt.Equal(now.Add(5*time.Minute)) {
			t.Fatalf("cache projection lost: %+v", a[0])
		}
		if r.Status == "waiting" && len(q) != 1 {
			t.Fatal("waiting cache row missing", q)
		}
		return a[0]
	}
	for _, status := range []string{"idle", "busy", "shell", "waiting"} {
		row.Status = status
		// Registry status is authoritative even without timestamps or when
		// its status timestamp precedes the final assistant record.
		for _, statusAt := range []time.Time{{}, now.Add(-time.Minute)} {
			row.StatusAt = statusAt
			e.s.external.observeReply(context.Background(), &row)
			a := publish(row)
			if status == "busy" || status == "shell" {
				if row.TurnState == "done" || row.Reply != "" || a.State == state.Done {
					t.Fatalf("registry work completed: %+v %+v", row, a)
				}
			} else if status == "idle" && a.State != state.Done {
				t.Fatal("idle lost native completion", a)
			}
		}
	}
	// A read failure preserves the last known estimate and reports the error.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	e.s.external.observeReply(context.Background(), &row)
	if row.ReadError == "" || row.CacheTokens != 412_000 {
		t.Fatal(row)
	}
	publish(row)
}
