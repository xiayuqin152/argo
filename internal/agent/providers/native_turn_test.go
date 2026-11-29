package providers

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func nativeTurnFixture(t *testing.T, engine string) (ManualSession, func(...map[string]any)) {
	t.Helper()
	s := ManualSession{Engine: engine, ID: "5f0c6a7e-3333-4000-8000-000000000122", Transcript: filepath.Join(t.TempDir(), "record.jsonl")}
	appendRecords := func(records ...map[string]any) {
		t.Helper()
		f, err := os.OpenFile(s.Transcript, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		for _, r := range records {
			if err := json.NewEncoder(f).Encode(r); err != nil {
				t.Fatal(err)
			}
		}
	}
	if engine == "codex" {
		appendRecords(map[string]any{"type": "session_meta", "payload": map[string]any{"id": s.ID}})
	}
	return s, appendRecords
}

func TestNativeTurnsBoundedIncrementalAndRotation(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			s, appendRecords := nativeTurnFixture(t, engine)
			now := time.Now().UTC().Truncate(time.Second)
			records := func(role, text, id string, at time.Time, final bool) map[string]any {
				if engine == "claude" {
					stop := ""
					if final {
						stop = "end_turn"
					}
					return map[string]any{"type": role, "uuid": id, "sessionId": s.ID, "timestamp": at.Format(time.RFC3339Nano), "message": map[string]any{"role": role, "content": text, "stop_reason": stop}}
				}
				phase := ""
				if final {
					phase = "final_answer"
				}
				return map[string]any{"type": "response_item", "timestamp": at.Format(time.RFC3339Nano), "payload": map[string]any{"type": "message", "id": id, "role": role, "phase": phase, "content": []any{map[string]any{"type": "output_text", "text": text}}}}
			}
			// Sparse prefix proves that bootstrap is bounded even for giant files.
			f, err := os.OpenFile(s.Transcript, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Seek(64<<20, 0); err != nil {
				t.Fatal(err)
			}
			// O_APPEND ignores Seek for writes: use Truncate to create a sparse body.
			if err := f.Truncate(64 << 20); err != nil {
				t.Fatal(err)
			}
			f.Close()
			appendRecords(records("user", "first prompt", "u1", now, false), records("assistant", strings.Repeat("长回答", 6000), "a1", now.Add(time.Second), true))
			var tails NativeTurns
			lead, err := tails.Snapshot(context.Background(), s)
			if err != nil {
				t.Fatal(err)
			}
			// A Codex tail bootstrap waits for the authoritative task_complete.
			if engine == "codex" {
				appendRecords(map[string]any{"type": "event_msg", "timestamp": now.Add(2 * time.Second).Format(time.RFC3339Nano), "payload": map[string]any{"type": "task_complete"}})
				lead, err = tails.Snapshot(context.Background(), s)
			}
			if err != nil || lead.Status != model.Done {
				t.Fatalf("completion: %s %v", lead.Status, err)
			}
			key := s.Engine + "\x00" + s.ID + "\x00" + s.Transcript
			cached := tails.tails[key]
			read := cached.bytesRead
			if read > NativeTurnBytes+1024 {
				t.Fatalf("unbounded bootstrap: %d", read)
			}
			for i := 0; i < 3; i++ {
				if _, err := tails.Snapshot(context.Background(), s); err != nil {
					t.Fatal(err)
				}
			}
			if tails.tails[key] != cached || tails.tails[key].bytesRead != read {
				t.Fatal("quiet transcript was reread")
			}
			full, err := AnswerTextsTail(context.Background(), engine, s.Transcript, []string{"a1"})
			if err != nil || len(full["a1"]) != len(strings.Repeat("长回答", 6000)) {
				t.Fatal("full answer was clipped", err)
			}
			appendRecords(records("user", "next prompt", "u2", now.Add(3*time.Second), false))
			lead, err = tails.Snapshot(context.Background(), s)
			if err != nil || lead.Status != model.Active || tails.tails[key].bytesRead-read > 1024 {
				t.Fatal("append was not incremental", lead.Status, err)
			}
			// An incomplete record must not announce completion.
			line, _ := json.Marshal(records("assistant", "second answer", "a2", now.Add(4*time.Second), true))
			f, _ = os.OpenFile(s.Transcript, os.O_APPEND|os.O_WRONLY, 0600)
			f.Write(line)
			f.Close()
			lead, _ = tails.Snapshot(context.Background(), s)
			if lead.Status != model.Active {
				t.Fatal("partial record completed a turn")
			}
			f, _ = os.OpenFile(s.Transcript, os.O_APPEND|os.O_WRONLY, 0600)
			f.WriteString("\n")
			f.Close()
			if engine == "codex" {
				appendRecords(map[string]any{"type": "event_msg", "timestamp": now.Add(5 * time.Second).Format(time.RFC3339Nano), "payload": map[string]any{"type": "task_complete"}})
			}
			lead, _ = tails.Snapshot(context.Background(), s)
			if lead.Status != model.Done {
				t.Fatal("complete appended answer missing")
			}
			replacement := s.Transcript + ".new"
			if engine == "codex" {
				b, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": s.ID}})
				os.WriteFile(replacement, append(b, '\n'), 0600)
			} else {
				os.WriteFile(replacement, nil, 0600)
			}
			os.Rename(replacement, s.Transcript)
			appendRecords(records("user", "replacement", "u3", now.Add(6*time.Second), false))
			lead, err = tails.Snapshot(context.Background(), s)
			if err != nil || lead.Status != model.Active || len(lead.UserTurns) != 1 {
				t.Fatal("replacement retained old turn", err)
			}
		})
	}
}

func TestNativeTurnsReportsMalformedRecords(t *testing.T) {
	s, add := nativeTurnFixture(t, "claude")
	add(map[string]any{"type": "user", "sessionId": s.ID, "uuid": "u", "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "message": map[string]any{"role": "user", "content": "prompt"}})
	f, err := os.OpenFile(s.Transcript, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("{broken\n")
	f.Close()
	var tails NativeTurns
	if _, err := tails.Snapshot(context.Background(), s); err == nil {
		t.Fatal("malformed native record silently ignored")
	}
}

func TestNativeTurnsCachedAfterFailedRead(t *testing.T) {
	for _, mode := range []string{"cold", "replacement", "append", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			s, add := nativeTurnFixture(t, "claude")
			add(map[string]any{"type": "assistant", "sessionId": s.ID, "uuid": "answer", "timestamp": "2026-11-12T00:00:00Z", "message": map[string]any{"role": "assistant", "content": "Finished.", "stop_reason": "end_turn"}})
			good, err := os.ReadFile(s.Transcript)
			if err != nil {
				t.Fatal(err)
			}
			var tails NativeTurns
			if mode == "replacement" || mode == "append" {
				if _, err := tails.Snapshot(context.Background(), s); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "cancelled" {
				cancel()
			} else {
				path := s.Transcript
				if mode == "replacement" {
					path += ".replacement"
				}
				if err := os.WriteFile(path, append(append([]byte(nil), good...), []byte("{broken\n")...), 0600); err != nil {
					t.Fatal(err)
				}
				if path != s.Transcript {
					if err := os.Rename(path, s.Transcript); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := tails.Snapshot(ctx, s); err == nil {
				t.Fatal("failed native read was accepted")
			}
			if lead, ready := tails.Cached(s); ready {
				t.Fatalf("failed %s read published cached state %s", mode, lead.Status)
			}
			if err := os.WriteFile(s.Transcript, good, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := tails.Snapshot(context.Background(), s); err != nil {
				t.Fatal(err)
			}
			if lead, ready := tails.Cached(s); !ready || lead.Status != model.Done {
				t.Fatalf("successful recovery missing: ready=%v status=%s", ready, lead.Status)
			}
		})
	}
}

func TestNativeTurnsCached(t *testing.T) {
	for _, change := range []string{"unchanged", "cold", "session", "engine", "home", "append", "same-size-rewrite", "replacement", "removed", "parser-busy"} {
		t.Run(change, func(t *testing.T) {
			s, add := nativeTurnFixture(t, "claude")
			add(map[string]any{"type": "assistant", "sessionId": s.ID, "uuid": "answer", "timestamp": "2026-11-12T00:00:00Z", "message": map[string]any{"role": "assistant", "content": "Finished.", "stop_reason": "end_turn", "usage": map[string]any{"input_tokens": 17}}})
			var tails NativeTurns
			if change != "cold" {
				if _, err := tails.Snapshot(context.Background(), s); err != nil {
					t.Fatal(err)
				}
			}
			switch change {
			case "session":
				s.ID = "another-session"
			case "engine":
				s.Engine = "codex"
			case "home":
				file := filepath.Join(t.TempDir(), "copy.jsonl")
				data, err := os.ReadFile(s.Transcript)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, data, 0600); err != nil {
					t.Fatal(err)
				}
				s.Transcript = file
			case "append":
				add(map[string]any{"type": "user", "sessionId": s.ID, "message": map[string]any{"role": "user", "content": "next"}})
			case "same-size-rewrite":
				info, err := os.Stat(s.Transcript)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(s.Transcript, info.ModTime(), info.ModTime().Add(time.Second)); err != nil {
					t.Fatal(err)
				}
			case "replacement":
				info, err := os.Stat(s.Transcript)
				if err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(s.Transcript)
				if err != nil {
					t.Fatal(err)
				}
				file := s.Transcript + ".replacement"
				if err := os.WriteFile(file, data, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(file, info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(file, s.Transcript); err != nil {
					t.Fatal(err)
				}
			case "removed":
				if err := os.Remove(s.Transcript); err != nil {
					t.Fatal(err)
				}
			case "parser-busy":
				tails.mu.Lock()
				defer tails.mu.Unlock()
			}
			lead, ready := tails.Cached(s)
			if ready != (change == "unchanged") {
				t.Fatalf("cached readiness after %s = %v", change, ready)
			}
			if ready && (lead.Status != model.Done || lead.Usage.Context != 17 || lead.Usage.Cache == nil) {
				t.Fatalf("verified native result missing: %+v", lead)
			}
			if change == "cold" && len(tails.tails) != 0 {
				t.Fatal("fast cache lookup started a cold reader")
			}
		})
	}
}
