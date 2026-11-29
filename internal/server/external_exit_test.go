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

	"loom/internal/agent/state"
	"loom/internal/sessions"
)

func TestExternalWorkerFailureAlertAndResumeCommand(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			e := newEnv(t)
			root := sessionRoot(t, e, "worker's directory")
			ws := e.workspace(root)
			now := time.Now().UTC().Add(time.Second)
			id := "5f0c6a7e-3333-4000-8000-000000000124"
			file := filepath.Join(e.home, ".claude", "projects", strings.ReplaceAll(root, "/", "-"), id+".jsonl")
			if engine == "codex" {
				file = filepath.Join(e.home, ".codex", "sessions", "2026", "11", "11", "rollout-"+id+".jsonl")
			}
			write(t, file, "")
			add := func(r map[string]any, at time.Time) {
				t.Helper()
				r["timestamp"] = at.Format(time.RFC3339Nano)
				f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				if err := json.NewEncoder(f).Encode(r); err != nil {
					t.Fatal(err)
				}
			}
			if engine == "claude" {
				add(map[string]any{"type": "user", "uuid": "u", "sessionId": id, "cwd": root, "message": map[string]any{"role": "user", "content": "work"}}, now)
			} else {
				add(map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": root}}, now)
				add(map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": "t"}}, now)
				add(map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "user", "id": "u1", "content": []any{map[string]any{"type": "input_text", "text": "work"}}}}, now)
			}
			row := sessions.External{Engine: engine, ID: id, CLI: "fake-cc", CWD: root, Transcript: file, Live: true, Home: filepath.Join(e.home, "."+engine), Status: "busy", StatusAt: now}
			// An observed running turn disappears without a completion. Its exit is
			// actionable without claiming an OS exit code or that it was killed.
			row.Live = false
			row.EndedAt = now.Add(time.Second)
			e.s.external.observeReply(context.Background(), &row)
			if !strings.Contains(row.EndedError, "未观察到本轮完成") {
				t.Fatalf("unfinished exit was silent: %+v", row)
			}
			if engine == "claude" {
				add(map[string]any{"type": "assistant", "uuid": "err", "sessionId": id, "cwd": root, "isApiErrorMessage": true, "error": "server_error", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "API Error: 503 upstream token=secret-value"}}}}, now.Add(2*time.Second))
			} else {
				add(map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_complete", "error": map[string]any{"message": "503 upstream token=secret-value"}}}, now.Add(2*time.Second))
			}
			row.EndedAt = now.Add(3 * time.Second)
			e.s.external.observeReply(context.Background(), &row)
			if !strings.Contains(row.EndedError, "503") || strings.Contains(row.EndedError, "secret-value") || row.Reply != "" {
				t.Fatalf("failure evidence/summary: %+v", row)
			}
			// A script that starts and fails between observations can also arrive
			// through the existing index's recently-ended rows.
			indexed := row
			indexed.EndedAt = time.Time{}
			e.s.external.observeReply(context.Background(), &indexed)
			if indexed.EndedError == "" || indexed.EndedAt.IsZero() {
				t.Fatal("short failed script was missed")
			}
			e.s.external.mu.Lock()
			e.s.external.ready = true
			e.s.external.report = sessions.ExternalReport{Sessions: []sessions.External{row}}
			e.s.external.mu.Unlock()
			a, q, err := e.s.externalAttention()
			if err != nil || len(a) != 1 || len(q) != 1 || a[0].State != state.Waiting || !a[0].NotifyNewWaiting || !strings.Contains(q[0].Question, "503") {
				t.Fatal("ended worker missing from needs-you", a, q, err)
			}
			next, nextQ, _ := e.s.externalAttention()
			if nextQ[0].QuestionID != q[0].QuestionID || !next[0].StateStartedAt.Equal(a[0].StateStartedAt) {
				t.Fatal("exit notification identity changed")
			}
			var attention struct {
				Working int                 `json:"working"`
				Waiting []attentionQuestion `json:"waiting"`
			}
			e.api("GET", "/api/attention", nil, &attention)
			if attention.Working != 0 || len(attention.Waiting) != 1 {
				t.Fatal("exit started work or lost attention", attention)
			}
			// Closing and reopening the opt-in group must not announce a
			// retained error as a new first-sight question after the notifier forgot it.
			e.s.external.mu.Lock()
			oldSince := e.s.external.started
			e.s.external.started = row.EndedAt.Add(time.Second)
			e.s.external.mu.Unlock()
			reopened, reopenedQ, _ := e.s.externalAttention()
			if reopened[0].NotifyNewWaiting || reopenedQ[0].QuestionID != q[0].QuestionID {
				t.Fatal("reopened group re-announced the old exit")
			}
			e.s.external.mu.Lock()
			e.s.external.started = oldSince
			e.s.external.mu.Unlock()
			// The read command reuses profile/home validation and shell quoting.
			profile := map[string]any{"name": "Fixture CLI", "engine": engine, "command": "fake-cc", "native_home": row.Home}
			b, _ := json.Marshal(map[string]any{"profiles": []any{profile}})
			write(t, filepath.Join(e.home, "../config/loom/config.json"), string(b))
			var cmd struct {
				Command string `json:"command"`
			}
			url := "/api/sessions/" + id + "/resume-command?ws=" + ws + "&engine=" + engine
			e.api("GET", url, nil, &cmd)
			flag := "--resume"
			env := "CLAUDE_CONFIG_DIR"
			if engine == "codex" {
				flag = "resume"
				env = "CODEX_HOME"
			}
			if !strings.Contains(cmd.Command, flag+" "+id) || !strings.Contains(cmd.Command, env+"="+row.Home) || !strings.HasPrefix(cmd.Command, "cd "+shellQuote([]string{root})+" && env ") {
				t.Fatal("unsafe or incorrect resume command", cmd.Command)
			}
			other := e.workspace(sessionRoot(t, e, "other"))
			if w := e.do("GET", "/api/sessions/"+id+"/resume-command?ws="+other+"&engine="+engine, nil, bearer); w.Code != http.StatusNotFound {
				t.Fatal("resume command escaped workspace scope", w.Code)
			}
			var terms []terminalView
			e.api("GET", "/api/terminals", nil, &terms)
			if len(terms) != 0 {
				t.Fatal("copying resume command launched a terminal")
			}
			backup := file + ".held"
			if err := os.Rename(file, backup); err != nil {
				t.Fatal(err)
			}
			prior := row.EndedError
			e.s.external.observeReply(context.Background(), &row)
			if row.ReadError == "" || row.EndedError != prior {
				t.Fatal("read failure withdrew a known exit alert")
			}
			if err := os.Rename(backup, file); err != nil {
				t.Fatal(err)
			}
			// Recovery/normal completion removes the failure, using the same native
			// ID. It cannot keep an old 503 after a successful later round.
			if engine == "claude" {
				add(map[string]any{"type": "user", "uuid": "u2", "sessionId": id, "cwd": root, "message": map[string]any{"role": "user", "content": "retry"}}, now.Add(4*time.Second))
				add(map[string]any{"type": "assistant", "uuid": "a2", "sessionId": id, "cwd": root, "message": map[string]any{"role": "assistant", "content": "Done successfully.", "stop_reason": "end_turn"}}, now.Add(5*time.Second))
			} else {
				add(map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": "t2"}}, now.Add(4*time.Second))
				add(map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_complete"}}, now.Add(5*time.Second))
			}
			row.Status = "idle"
			row.StatusAt = now.Add(5 * time.Second)
			e.s.external.observeReply(context.Background(), &row)
			if row.EndedError != "" {
				t.Fatal("recovered/normal exit retained failure", row.EndedError)
			}
			if engine == "claude" {
				e.s.external.mu.Lock()
				e.s.external.report = sessions.ExternalReport{Sessions: []sessions.External{row}}
				e.s.external.mu.Unlock()
				normal, questions, err := e.s.externalAttention()
				if err != nil || len(normal) != 1 || len(questions) != 0 || normal[0].LastReply == "" || normal[0].State != state.Done {
					t.Fatal("normal process exit lost its completion reply", normal, questions, err)
				}
			}
		})
	}
}
