package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/argocli"
	"loom/internal/codexqueue"
)

// The fake provider's transcript lives in the native session layout so the
// real session library, occupancy checks and HTTP resume launcher can read it.
func resumableNativeHistory(t *testing.T, outcome string) (*codexAgent, terminalAgentIdentity, DeliverResult, *atomic.Int32) {
	t.Helper()
	c := startCodexAgent(t, true, func(tm *Timing) { tm.QueueEvery = time.Hour })
	m, err := store.Manifest(c.run)
	if err != nil {
		t.Fatal(err)
	}
	c.thread = store.UUID()
	c.transcript = filepath.Join(providers.NativeHome(m), "sessions", "2026", "11", "16", "rollout-"+c.thread+".jsonl")
	if err := os.MkdirAll(filepath.Dir(c.transcript), 0700); err != nil {
		t.Fatal(err)
	}
	c.record("session_meta", map[string]any{"id": c.thread, "cwd": m.CWD})
	c.record("response_item", map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "synthetic earlier turn"}}})
	if err := store.Write(c.run, "binding.json", providers.Binding{SessionID: c.thread, Transcript: c.transcript}); err != nil {
		t.Fatal(err)
	}
	c.working()
	c.waitState("working")
	_, original, _ := mobileChatIdentity(t, c)
	calls := &atomic.Int32{}
	text := "synthetic restored handoff " + outcome + "\n" + strings.Repeat("原文", 400)
	c.e.s.Native = nativeHandoffFunc(func(_ context.Context, input NativeMessage) (bool, error) {
		calls.Add(1)
		if input.Run != c.run || input.Target == nil || !input.Target.Matches(original) || input.Text != text {
			t.Error("native handoff changed the original destination or body")
		}
		if outcome == nativeUnknown {
			return true, fmt.Errorf("%w: synthetic lost receipt", codexqueue.ErrOutcomeUnknown)
		}
		return true, nil
	})
	var handoff DeliverResult
	w := c.e.do(http.MethodPost, "/api/agents/"+c.run+"/queue", map[string]any{"text": text, "submit": true, "source": "ios", "target": original}, bearer,
		func(r *http.Request) { r.Header.Set(attemptHeader, "restore-history-"+outcome) })
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &handoff) != nil {
		t.Fatalf("original handoff HTTP %d", w.Code)
	}
	if handoff.Delivered || handoff.Item == nil || handoff.Item.Native == nil || handoff.Item.Native.State != outcome || calls.Load() != 1 || c.ptyInput() != "" {
		t.Fatalf("original handoff: %+v native=%d", handoff, calls.Load())
	}
	return c, original, handoff, calls
}

func TestRestoredNativeHistoryKeepsOriginalReadOnlySource(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, outcome := range []string{nativeAccepted, nativeUnknown} {
		t.Run(outcome, func(t *testing.T) {
			c, original, handoff, calls := resumableNativeHistory(t, outcome)
			oldURL := "/api/agents/" + c.run + "/queue"
			path, _ := sessionQueuePath(c.run)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var durable sessionQueueDoc
			if json.Unmarshal(before, &durable) != nil || durable.Version != sessionQueueState.Current || len(durable.Items) != 1 || durable.Items[0].Attempt == nil {
				t.Fatal("original session attempt missing")
			}
			terminal, _ := c.e.s.agentTerminal(c.run)
			c.e.api(http.MethodDelete, "/api/terminals/"+terminal.ID, nil, nil)
			var restored terminalView
			c.e.api(http.MethodPost, "/api/sessions/"+c.thread+"/resume", map[string]any{"ws": c.ws, "engine": "codex"}, &restored)
			if restored.Agent == nil || restored.Agent.Run == c.run {
				t.Fatal("resume did not start a distinct managed run")
			}
			run := restored.Agent.Run
			currentURL := "/api/agents/" + run + "/queue"
			assertSource := func() {
				t.Helper()
				for _, suffix := range []string{"", "?bounded=1"} {
					var view queueView
					c.e.api(http.MethodGet, currentURL+suffix, nil, &view)
					if view.Run != run || view.Pending != 0 || len(view.Items)+len(view.Later) != 0 || view.NativeHistory != 1 || len(view.NativeSources) != 1 {
						t.Fatalf("restored queue mixed source history with new sendable entries: %+v", view)
					}
					source := view.NativeSources[0]
					if source.SourceRun != c.run || source.Target != original || source.NativeHistory != 1 {
						t.Fatalf("history source rebound: %+v", source)
					}
				}
				var full queueItemView
				c.e.api(http.MethodGet, oldURL+"/"+handoff.Item.ID, nil, &full)
				if full.Run != c.run || full.WS != c.ws || full.Item.ID != handoff.Item.ID || full.Item.Text != handoff.Item.Text || full.Item.Native.State != outcome || full.Item.Target == nil || *full.Item.Target != original {
					t.Fatalf("full source read lost original body, identity or outcome: %+v", full)
				}
				if w := c.e.do(http.MethodGet, currentURL+"/"+handoff.Item.ID, nil, bearer); w.Code != http.StatusNotFound {
					t.Fatalf("old item became an item of the new run: %d", w.Code)
				}
			}
			assertSource()
			// Reconstruct from durable queues, including older trusted resumes
			// without TeamID. Display must not depend on an in-memory transfer.
			reopenNativeQueue(t, c)
			m, err := store.Manifest(run)
			if err != nil {
				t.Fatal(err)
			}
			m.TeamID = ""
			if err := store.Write(run, "manifest.json", m); err != nil {
				t.Fatal(err)
			}
			assertSource()
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("resume/read rewrote original body/attempt/target metadata: %v", err)
			}
			var cards []agentCard
			c.e.api(http.MethodGet, "/api/agents?ws="+c.ws, nil, &cards)
			found := false
			for _, card := range cards {
				if card.Run == c.run {
					t.Fatal("closed original terminal still has a card")
				}
				if card.Run == run {
					found = card.Queued == 0 && card.NativeHistory == 1
				}
			}
			if !found {
				t.Fatal("current raw/chat card has no history entry")
			}
			// Existing CLI ownership remains exact-run: a resumed Agent may
			// neither read nor hide its predecessor's private body.
			caller := cliCaller{Run: run, Workspace: c.ws, Agent: true}
			for _, action := range []struct{ method, path string }{{http.MethodGet, oldURL}, {http.MethodGet, oldURL + "/" + handoff.Item.ID}} {
				if response := agentCLI(t, c.e, caller, action.method, action.path, nil); response.Status != http.StatusForbidden {
					t.Fatalf("cross-run CLI guard relaxed: %s %s = %d", action.method, action.path, response.Status)
				}
			}
			if _, err := c.e.s.cliRequest(context.Background(), c.e.s.apiMux, argocli.Request{Method: http.MethodDelete, Path: oldURL + "/" + handoff.Item.ID + "/native"}, caller); err == nil {
				t.Fatal("native hide unexpectedly became a CLI route")
			}
			chatCount := func() int {
				t.Helper()
				var page struct {
					Identity terminalAgentIdentity
					Items    []providers.ChatItem
				}
				c.e.api(http.MethodGet, "/api/terminals/"+restored.ID+"/chat", nil, &page)
				if page.Identity.Run != run || page.Identity.Session != original.Session {
					t.Fatal("restored terminal changed native session")
				}
				count := 0
				for _, item := range page.Items {
					if item.Role == "user" && item.Text == handoff.Item.Text {
						count++
					}
				}
				return count
			}
			if chatCount() != 0 {
				t.Fatal("Argo manufactured a native transcript row")
			}
			// Only the private provider fixture appends this record, after
			// acceptance. Production only reads it; the history link is separate.
			c.record("response_item", map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": handoff.Item.Text}}})
			for range 2 {
				if chatCount() != 1 {
					t.Fatal("provider's real record did not appear exactly once")
				}
			}
			sub, unsubscribe := c.e.s.agents.subscribe()
			defer unsubscribe()
			c.e.api(http.MethodDelete, oldURL+"/"+handoff.Item.ID+"/native?bounded=1", nil, nil)
			var view queueView
			c.e.api(http.MethodGet, currentURL+"?bounded=1", nil, &view)
			if view.NativeHistory != 0 || len(view.NativeSources) != 0 || view.Pending != 0 {
				t.Fatalf("hidden original handoff remained visible in successor: %+v", view)
			}
			notified := false
			for len(sub.C) > 0 {
				if event := <-sub.C; event.Run == run && event.WS == c.ws && event.Revision == "" && !event.Removed {
					notified = true
				}
			}
			if !notified {
				t.Fatal("hiding a closed source did not refresh the current terminal badge")
			}
			reopenNativeQueue(t, c)
			c.e.api(http.MethodGet, currentURL, nil, &view)
			if view.NativeHistory != 0 || len(view.NativeSources) != 0 || chatCount() != 1 {
				t.Fatal("reload restored hidden history or duplicated the native record")
			}
			w := c.e.do(http.MethodPost, oldURL+"?bounded=1", map[string]any{"text": handoff.Item.Text, "submit": true, "source": "ios", "target": original}, bearer,
				func(r *http.Request) { r.Header.Set(attemptHeader, "restore-history-"+outcome) })
			var replay DeliverResult
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &replay) != nil || replay.Delivered || replay.Item == nil || replay.Item.ID != handoff.Item.ID || replay.Item.Native.State != outcome || replay.Queue.NativeHistory != 0 || len(replay.Queue.Items) != 0 {
				t.Fatalf("hidden original attempt lost its durable identity/outcome: HTTP %d", w.Code)
			}
			c.e.s.queue.deliverAll()
			if calls.Load() != 1 || c.ptyInput() != "" {
				t.Fatalf("view/resume/hide replayed input: native=%d PTY=%q", calls.Load(), c.ptyInput())
			}
			t.Logf("%s: original ID/target/attempt retained; restored pending=0, history=1; provider chat=0→1; hidden history=0; native calls=1, PTY bytes=0", outcome)
		})
	}
}

func TestNativeHistorySourcesRequireTrustedResumeScope(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	home, transcript := filepath.Join(e.home, ".codex"), filepath.Join(e.home, ".codex", "sessions", "2026", "rollout-one.jsonl")
	base := model.Manifest{Version: 1, ID: "history-root", Created: time.Now().Add(-time.Hour), WorkspaceID: "ws-one", Profile: model.Profile{Engine: "codex"}, NativeHome: home, RootSessionID: "thread-one", Transcript: transcript}
	if err := store.Create(base); err != nil {
		t.Fatal(err)
	}
	original := terminalAgentIdentity{Run: base.ID, Engine: "codex", Session: "thread-one"}
	q, err := e.s.queue.get(base.ID)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.doc.Items = []queueItem{{ID: "original-handoff", Text: "synthetic private body", Target: &original, Native: &nativeHandoff{State: nativeUnknown, home: home}}}
	err = q.save(base.ID)
	q.mu.Unlock()
	e.s.queue.release(base.ID, q)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*model.Manifest)
		want   bool
	}{
		{"trusted", func(*model.Manifest) {}, true},
		{"historical-team-reconstruction", func(m *model.Manifest) { m.TeamID = "" }, true},
		{"different-session", func(m *model.Manifest) { m.RootSessionID = "thread-two" }, false},
		{"different-workspace", func(m *model.Manifest) { m.WorkspaceID = "ws-two" }, false},
		{"different-home", func(m *model.Manifest) { m.NativeHome = filepath.Join(e.home, "other-codex") }, false},
		{"different-engine", func(m *model.Manifest) { m.Profile.Engine = "claude" }, false},
		{"fork", func(m *model.Manifest) { m.Resume = false; m.ForkSourceID = base.RootSessionID }, false},
		{"future-source", func(m *model.Manifest) { m.Created = base.Created.Add(-time.Minute) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := base
			m.ID, m.Created, m.TeamID, m.Resume = "resume-"+tc.name, base.Created.Add(time.Minute), base.ID, true
			tc.change(&m)
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			got, err := e.s.queue.nativeHistorySources(context.Background(), m.ID)
			if err != nil {
				t.Fatal(err)
			}
			want := []nativeHistorySource{}
			if tc.want {
				want = append(want, nativeHistorySource{SourceRun: base.ID, Target: original, NativeHistory: 1})
			}
			if !reflect.DeepEqual(got, want) && !(len(got) == 0 && len(want) == 0) {
				t.Fatalf("source scope: got %+v, want %+v", got, want)
			}
			if tc.want {
				// A wrapper can resume the same ID in another home. Team
				// membership stays put, the current conversation changes.
				other := providers.Binding{SessionID: m.RootSessionID, Transcript: filepath.Join(t.TempDir(), "sessions", "rollout-one.jsonl")}
				if err := store.Write(m.ID, "binding.json", other); err != nil {
					t.Fatal(err)
				}
				if got, err := e.s.queue.nativeHistorySources(t.Context(), m.ID); err != nil || len(got) != 0 {
					t.Fatalf("previous home's handoff followed a rebound thread: %+v, %v", got, err)
				}
			}
		})
	}
}

func TestPTYHistorySourcesRequireRecordedScope(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name   string
		change func(*model.Manifest, *model.Manifest, *queueItem)
		want   bool
	}{
		{"trusted", func(*model.Manifest, *model.Manifest, *queueItem) {}, true},
		{"historical-team", func(_, m *model.Manifest, _ *queueItem) { m.TeamID = "" }, true},
		{"recorded-other-home", func(_, m *model.Manifest, it *queueItem) { it.targetHome = m.NativeHome + "-other" }, false},
		{"recorded-different-team", func(old, m *model.Manifest, it *queueItem) {
			it.targetHome = m.NativeHome
			old.NativeHome += "-other"
		}, false},
		{"recorded-at-input", func(old, m *model.Manifest, it *queueItem) {
			it.targetHome, old.NativeHome = m.NativeHome, ""
		}, true},
		{"pending-with-home", func(_, m *model.Manifest, it *queueItem) {
			it.targetHome, it.DeliveryUnknown = m.NativeHome, ""
		}, false},
		{"unrecorded-current-home", func(_, m *model.Manifest, it *queueItem) {
			it.targetHome = m.NativeHome
			m.NativeHome, m.Transcript = "", ""
		}, false},
		{"different-session", func(_, m *model.Manifest, _ *queueItem) { m.RootSessionID = "other" }, false},
		{"different-workspace", func(_, m *model.Manifest, _ *queueItem) { m.WorkspaceID = "other" }, false},
		{"different-engine", func(_, m *model.Manifest, _ *queueItem) { m.Profile.Engine = "codex" }, false},
		{"different-home", func(_, m *model.Manifest, _ *queueItem) { m.NativeHome += "-other" }, false},
		{"missing-original-home", func(old, _ *model.Manifest, _ *queueItem) { old.NativeHome = "" }, false},
		{"missing-current-home", func(_, m *model.Manifest, _ *queueItem) { m.NativeHome = "" }, false},
		{"relative-original-home", func(old, _ *model.Manifest, _ *queueItem) { old.NativeHome = ".claude" }, false},
		{"missing-target", func(_, _ *model.Manifest, it *queueItem) { it.Target = nil }, false},
		{"invalid-target", func(_, _ *model.Manifest, it *queueItem) { it.Target = &terminalAgentIdentity{} }, false},
		{"other-target-run", func(_, _ *model.Manifest, it *queueItem) { it.Target.Run = "other" }, false},
		{"other-target-session", func(_, _ *model.Manifest, it *queueItem) { it.Target.Session = "other" }, false},
		{"other-target-engine", func(_, _ *model.Manifest, it *queueItem) { it.Target.Engine = "codex" }, false},
		{"pending", func(_, _ *model.Manifest, it *queueItem) { it.DeliveryUnknown = "" }, false},
		{"fork", func(_, m *model.Manifest, _ *queueItem) { m.Resume = false; m.ForkSourceID = m.RootSessionID }, false},
		{"future-source", func(old, m *model.Manifest, _ *queueItem) { old.Created = m.Created.Add(time.Minute) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			home := filepath.Join(e.home, ".claude")
			old := model.Manifest{Version: 1, ID: "pty-history-root", Created: time.Now().Add(-time.Hour), WorkspaceID: "ws-one",
				Profile: model.Profile{Engine: "claude", NativeHome: home}, NativeHome: home, RootSessionID: "session-one",
				Transcript: filepath.Join(home, "projects", "synthetic-project", "session-one.jsonl")}
			current := old
			current.ID, current.Created, current.Resume, current.TeamID = "pty-history-resumed", old.Created.Add(time.Minute), true, old.ID
			original := terminalAgentIdentity{Run: old.ID, Engine: "claude", Session: old.RootSessionID}
			target := original
			it := queueItem{ID: "original-unknown", Text: "synthetic private PTY body", Target: &target, DeliveryUnknown: "synthetic lost ACK"}
			tc.change(&old, &current, &it)
			for _, m := range []model.Manifest{old, current} {
				if err := store.Create(m); err != nil {
					t.Fatal(err)
				}
			}
			q, err := e.s.queue.get(old.ID)
			if err != nil {
				t.Fatal(err)
			}
			q.mu.Lock()
			q.doc.Items = []queueItem{it}
			err = q.save(old.ID)
			q.mu.Unlock()
			e.s.queue.release(old.ID, q)
			if err != nil {
				t.Fatal(err)
			}
			got, err := e.s.queue.nativeHistorySources(context.Background(), current.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.want {
				if len(got) != 0 {
					t.Fatalf("unverified scope was linked: %+v", got)
				}
				return
			}
			want := []nativeHistorySource{{SourceRun: old.ID, Target: original, NativeHistory: 1}}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("PTY source scope: got %+v, want %+v", got, want)
			}
		})
	}
}
