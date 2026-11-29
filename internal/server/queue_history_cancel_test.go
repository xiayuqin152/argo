package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/store"
)

func sourceRestoredAgent(t *testing.T) (*codexAgent, terminalView, terminalAgentIdentity, *atomic.Int32) {
	t.Helper()
	c, _, _, calls := resumableNativeHistory(t, nativeAccepted)
	terminal, _ := c.e.s.agentTerminal(c.run)
	c.e.api(http.MethodDelete, "/api/terminals/"+terminal.ID, nil, nil)
	var restored terminalView
	c.e.api(http.MethodPost, "/api/sessions/"+c.thread+"/resume", map[string]any{"ws": c.ws, "engine": "codex"}, &restored)
	if restored.Agent == nil || restored.Agent.Run == c.run {
		t.Fatal("not a distinct resumed run")
	}
	m, err := store.Manifest(restored.Agent.Run)
	if err != nil {
		t.Fatal(err)
	}
	return c, restored, managedOrigin(m), calls
}

func waitHistorySourceLock(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		stack := make([]byte, 256<<10)
		stack = stack[:runtime.Stack(stack, true)]
		if bytes.Contains(stack, []byte("nativeHistorySources")) && bytes.Contains(stack, []byte("(*queueHub).getContext")) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("HTTP handler did not reach held source lock")
}

func withSourceContext(ctx context.Context) reqOpt {
	return func(r *http.Request) { *r = *r.WithContext(ctx) }
}

func TestNativeSourceCanceledPOSTKeepsActualDurableReceipt(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, mode := range []string{"native-accepted", "source-lock"} {
		for _, suffix := range []string{"", "?bounded=1"} {
			t.Run(mode+suffix, func(t *testing.T) {
				c, restored, origin, oldCalls := sourceRestoredAgent(t)
				s := c.e.s
				q, err := s.queue.get(c.run)
				if err != nil {
					t.Fatal(err)
				}
				defer s.queue.release(c.run, q)
				q.mu.Lock()
				q.loaded, q.doc = false, queueDoc{}
				locked := mode == "source-lock"
				if !locked {
					q.mu.Unlock()
				}
				unlock := func() {
					if locked {
						locked = false
						q.mu.Unlock()
					}
				}
				defer unlock()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var calls atomic.Int32
				const text = "synthetic accepted before request cancellation"
				native := nativeHandoffFunc(func(_ context.Context, msg NativeMessage) (bool, error) {
					calls.Add(1)
					if msg.Run != origin.Run || msg.Target == nil || *msg.Target != origin || msg.Text != text {
						t.Error("native destination or body changed")
					}
					if mode == "native-accepted" {
						cancel()
					}
					return true, nil
				})
				s.Native = native
				url := "/api/agents/" + restored.Agent.Run + "/queue"
				body := map[string]any{"text": text, "submit": true, "source": "ios", "when": "now", "target": origin}
				attempt := func(r *http.Request) { r.Header.Set(attemptHeader, "cancel-source-attempt") }
				s.attempts.mu.Lock()
				beforeCache := len(s.attempts.m)
				s.attempts.mu.Unlock()
				done := make(chan *httptest.ResponseRecorder, 1)
				go func() { done <- c.e.do(http.MethodPost, url+suffix, body, bearer, attempt, withSourceContext(ctx)) }()
				if locked {
					waitHistorySourceLock(t)
					cancel()
					unlock()
				}
				select {
				case w := <-done:
					if w.Body.Len() != 0 {
						t.Fatal("canceled POST produced response bytes")
					}
				case <-time.After(3 * time.Second):
					t.Fatal("canceled POST did not finish after releasing source lock")
				}
				q.mu.Lock()
				loaded := q.loaded
				q.mu.Unlock()
				if loaded {
					t.Fatal("canceled POST loaded cold predecessor text")
				}
				s.attempts.mu.Lock()
				afterCache := len(s.attempts.m)
				s.attempts.mu.Unlock()
				if afterCache != beforeCache {
					t.Fatal("canceled decoration retained an empty short-cache outcome")
				}
				path, _ := sessionQueuePath(origin.Run)
				before, err := os.ReadFile(path)
				var doc sessionQueueDoc
				if err != nil || json.Unmarshal(before, &doc) != nil || len(doc.Items) != 1 || doc.Items[0].Attempt == nil || doc.Items[0].Item.Native == nil || doc.Items[0].Item.Native.State != nativeAccepted {
					t.Fatal("cancellation discarded actual durable acceptance")
				}
				id := doc.Items[0].Item.ID
				for round := 0; round < 2; round++ {
					if round == 1 {
						restartQueueHTTPFixture(t, c.e)
						c.e.s.Native = native
					}
					w := c.e.do(http.MethodPost, url+suffix, body, bearer, attempt)
					var result DeliverResult
					if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Item == nil || result.Item.ID != id || result.Item.Text != text || result.Item.Native == nil || result.Item.Native.State != nativeAccepted || result.Delivered || w.Header().Get("X-Loom-Duplicate") != "1" {
						t.Fatalf("recovered POST lost original accepted receipt: HTTP %d", w.Code)
					}
				}
				after, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(before, after) || calls.Load() != 1 || oldCalls.Load() != 1 || c.ptyInput() != "" {
					t.Fatal("canceled/recovered POST changed protected state or repeated input")
				}
				t.Log("CANCELED_POST actual_receipt=accepted empty_short_cache=false original_id_replayed=true reload_replayed=true native_calls=1 cold_sources_loaded=0 pty_bytes=0")
			})
		}
	}
}

func TestNativeSourceAgentsCancellation(t *testing.T) {
	if isolate(t) {
		return
	}
	c, _, _, calls := sourceRestoredAgent(t)
	c.e.api(http.MethodGet, "/api/agents?ws="+c.ws, nil, nil)
	q, err := c.e.s.queue.get(c.run)
	if err != nil {
		t.Fatal(err)
	}
	defer c.e.s.queue.release(c.run, q)
	q.mu.Lock()
	q.loaded, q.doc = false, queueDoc{}
	locked := true
	unlock := func() {
		if locked {
			locked = false
			q.mu.Unlock()
		}
	}
	defer unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- c.e.do(http.MethodGet, "/api/agents?ws="+c.ws, nil, bearer, withSourceContext(ctx)) }()
	waitHistorySourceLock(t)
	cancel()
	unlock()
	select {
	case w := <-done:
		if w.Body.Len() != 0 {
			t.Fatal("canceled agents request produced cards")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("agents request did not finish after source lock released")
	}
	q.mu.Lock()
	loaded := q.loaded
	q.mu.Unlock()
	if loaded || calls.Load() != 1 || c.ptyInput() != "" {
		t.Fatal("canceled agents scan loaded cold text or performed input")
	}
	t.Log("CANCELED_AGENTS source_lock_released=true cold_sources_loaded=0 response_bytes=0")
}
