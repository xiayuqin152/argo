package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/sessions"
)

func TestExternalReplyCompletionAndNativeAnswer(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			e := newEnv(t)
			root := sessionRoot(t, e, "reply")
			ws := e.workspace(root)
			id := "5f0c6a7e-3333-4000-8000-000000000123"
			now := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
			file := filepath.Join(e.home, ".claude", "projects", strings.ReplaceAll(root, "/", "-"), id+".jsonl")
			if engine == "codex" {
				file = filepath.Join(e.home, ".codex", "sessions", "2026", "11", "11", "rollout-"+id+".jsonl")
			}
			write(t, file, "")
			appendRow := func(typ string, p map[string]any, at time.Time) {
				t.Helper()
				r := map[string]any{"type": typ, "timestamp": at.Format(time.RFC3339Nano)}
				for k, v := range p {
					r[k] = v
				}
				f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				if err := json.NewEncoder(f).Encode(r); err != nil {
					t.Fatal(err)
				}
			}
			user := func(text string, at time.Time) {
				if engine == "claude" {
					appendRow("user", map[string]any{"sessionId": id, "cwd": root, "uuid": at.String(), "message": map[string]any{"role": "user", "content": text}}, at)
				} else {
					appendRow("event_msg", map[string]any{"payload": map[string]any{"type": "task_started", "turn_id": at.String()}}, at)
					appendRow("response_item", map[string]any{"payload": map[string]any{"type": "message", "role": "user", "id": at.String(), "content": []any{map[string]any{"type": "input_text", "text": text}}}}, at)
				}
			}
			answer := func(text string, at time.Time) {
				if engine == "claude" {
					appendRow("assistant", map[string]any{"sessionId": id, "cwd": root, "uuid": at.String(), "message": map[string]any{"role": "assistant", "stop_reason": "end_turn", "content": text}}, at)
				} else {
					appendRow("response_item", map[string]any{"payload": map[string]any{"type": "message", "role": "assistant", "id": at.String(), "phase": "final_answer", "content": []any{map[string]any{"type": "output_text", "text": text}}}}, at)
					appendRow("event_msg", map[string]any{"payload": map[string]any{"type": "task_complete"}}, at.Add(time.Millisecond))
				}
			}
			if engine == "codex" {
				appendRow("session_meta", map[string]any{"payload": map[string]any{"id": id, "cwd": root}}, now)
			}
			user("Please finish", now)
			row := sessions.External{Engine: engine, ID: id, CLI: "fake-cc", CWD: root, Transcript: file, Live: true}
			e.s.external.observeReply(context.Background(), &row)
			if row.TurnState != "working" || row.Reply != "" {
				t.Fatalf("premature completion: %+v", row)
			}
			full := "Completed. token=secret-value\n\n" + strings.Repeat("long answer\n", 2000)
			answer(full, now.Add(time.Second))
			row.Reply = ""
			e.s.external.observeReply(context.Background(), &row)
			if row.TurnState != "done" || row.Reply == "" || strings.Contains(row.Reply, "secret-value") {
				t.Fatalf("missing or unmasked summary: %+v", row)
			}
			e.s.external.mu.Lock()
			e.s.external.ready = true
			e.s.external.report = sessions.ExternalReport{Sessions: []sessions.External{row}}
			e.s.external.mu.Unlock()
			a, q, err := e.s.externalAttention()
			if err != nil || len(a) != 1 || len(q) != 0 || a[0].State != state.Done || a[0].LastReply != row.Reply {
				t.Fatal("completion not in native notification projection", a, q, err)
			}
			// Stable observation / same completion does not get a fresh identity.
			again, _, _ := e.s.externalAttention()
			if !again[0].StateStartedAt.Equal(a[0].StateStartedAt) {
				t.Fatal("completion identity changed")
			}
			var v answerView
			e.api("GET", "/api/sessions/"+id+"/answer?ws="+ws+"&engine="+engine, nil, &v)
			if v.Text != full || !v.Final || v.Prompt == nil {
				t.Fatalf("answer lost native text or turn: %+v", v)
			}
			other := e.workspace(sessionRoot(t, e, "other"))
			path := "/api/sessions/" + id + "/answer?ws=" + other + "&engine=" + engine
			if w := e.do("GET", path, nil, bearer); w.Code != http.StatusNotFound {
				t.Fatal("answer escaped workspace scope", w.Code)
			}
			e.api("GET", path+"&external=1", nil, &v)
			if v.Text != full {
				t.Fatal("explicit external read failed")
			}
			// A new question may still carry the previous native completion.
			row.Status = "waiting"
			row.Reply = ""
			e.s.external.observeReply(context.Background(), &row)
			if row.Reply != "" || row.TurnState == "done" {
				t.Fatal("permission wait announced completed reply")
			}
			row.Status = "busy"
			row.StatusAt = now.Add(10 * time.Second)
			e.s.external.observeReply(context.Background(), &row)
			if row.TurnState == "done" || row.Reply != "" {
				t.Fatal("new registry turn reused old answer")
			}
			row.Status = ""
			row.StatusAt = time.Time{}
			user("New question", now.Add(11*time.Second))
			answer("Do you want me to continue?", now.Add(12*time.Second))
			row.Reply = ""
			e.s.external.observeReply(context.Background(), &row)
			if row.Reply != "" {
				t.Fatal("question treated as completed summary")
			}
			os.Remove(file)
			e.s.external.observeReply(context.Background(), &row)
			if row.ReadError == "" || strings.Contains(row.ReadError, e.home) {
				t.Fatal("missing transcript hidden or path leaked")
			}
		})
	}
}

func TestExternalLiveCachedProjection(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, change := range []string{"unchanged", "busy", "session", "pid", "start", "home", "path", "replacement", "cold"} {
		t.Run(change, func(t *testing.T) {
			e := newEnv(t)
			b := e.s.external
			file := filepath.Join(e.home, "native.jsonl")
			id := "cached-native"
			at := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
			record := map[string]any{"type": "assistant", "sessionId": id, "uuid": "answer", "timestamp": at, "message": map[string]any{"role": "assistant", "content": "Finished.", "stop_reason": "end_turn", "usage": map[string]any{"input_tokens": 17}}}
			data, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			write(t, file, string(data)+"\n")
			row := sessions.External{Engine: "claude", ID: id, PID: 42, ProcessStart: "kernel-start", Home: e.home, Transcript: file, Live: true, Status: "idle"}
			known := row
			if change != "cold" {
				b.observeReply(context.Background(), &known)
				if known.Reply == "" || known.CacheExpiresAt.IsZero() {
					t.Fatalf("native projection did not warm: %+v", known)
				}
			} else {
				known.Reply = "old projection without a current parser"
				known.CacheExpiresAt = time.Now().Add(time.Minute)
			}
			b.report = sessions.ExternalReport{Observation: 1, Supported: true, Sessions: []sessions.External{known}}
			b.subs[make(chan struct{}, 1)] = "fixture"
			switch change {
			case "busy":
				row.Status = "busy"
			case "session":
				row.ID = "another-session"
			case "pid":
				row.PID++
			case "start":
				row.ProcessStart = "restarted"
			case "home":
				row.Home = filepath.Join(e.home, "another-home")
			case "path":
				row.Transcript = file + ".another-home"
				write(t, row.Transcript, string(data)+"\n")
			case "replacement":
				info, err := os.Stat(file)
				if err != nil {
					t.Fatal(err)
				}
				write(t, file+".replacement", string(data)+"\n")
				if err := os.Chtimes(file+".replacement", info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(file+".replacement", file); err != nil {
					t.Fatal(err)
				}
			}
			b.publishLive(sessions.ExternalReport{Observation: 2, Supported: true, Sessions: []sessions.External{row}})
			got, _, _ := b.snapshot()
			r := got.Sessions[0]
			if change == "unchanged" {
				if r.Reply != known.Reply || !r.CacheExpiresAt.Equal(known.CacheExpiresAt) || r.CacheTokens != known.CacheTokens {
					t.Fatalf("unchanged fast publication dropped verified projection: %+v", r)
				}
			} else if r.Reply != "" {
				t.Fatalf("fast publication reused a reply after %s: %+v", change, r)
			}
			if change == "busy" {
				if r.TurnState != "" || r.CacheExpiresAt.IsZero() {
					t.Fatalf("registry must override the cached completion: %+v", r)
				}
			} else if change != "unchanged" && !r.CacheExpiresAt.IsZero() {
				t.Fatalf("fast publication borrowed cache from an unverified source after %s: %+v", change, r)
			}
			if change == "cold" {
				if _, ready := b.turns.Cached(providers.ManualSession{Engine: row.Engine, ID: row.ID, Transcript: row.Transcript}); ready {
					t.Fatal("fast publication started a cold parser")
				}
			}
		})
	}
}
