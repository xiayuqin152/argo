package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The fake CLI owns an actual foreground PTY and transcript descriptor. Each
// step is flushed by that process after terminal input, then projected through
// the normal terminal API. No installed CLI or user account participates.
func TestTerminalManualMetadataLifecycle(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"codex", "claude"} {
		t.Run(engine, func(t *testing.T) {
			e := newEnv(t)
			cwd, _ := e.repos()
			ws := e.workspace(cwd)
			const first = "11111111-2222-4333-8444-555555555551"
			const second = "11111111-2222-4333-8444-555555555552"
			other := "claude"
			if engine == "claude" {
				other = "codex"
			}
			paths := map[string]string{}
			for _, run := range []struct{ engine, id, title string }{{engine, first, "first native"}, {other, second, "second native"}} {
				path := filepath.Join(e.home, ".codex", "sessions", "2026", "11", "14", "rollout-"+run.id+".jsonl")
				meta := map[string]any{"type": "session_meta", "payload": map[string]any{"id": run.id, "cwd": cwd}}
				if run.engine == "claude" {
					path = filepath.Join(e.home, ".claude", "projects", providersProjectPath(cwd), run.id+".jsonl")
					meta = map[string]any{"type": "file-history-snapshot", "sessionId": run.id, "cwd": cwd}
				}
				b, err := json.Marshal(meta)
				if err != nil {
					t.Fatal(err)
				}
				write(t, path, string(b)+"\n")
				paths[run.engine] = path
				if run.engine == "codex" {
					write(t, filepath.Join(e.home, ".codex", "session_index.jsonl"), `{"id":"`+run.id+`","thread_name":"`+run.title+`"}`+"\n")
				} else {
					f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
					if err != nil {
						t.Fatal(err)
					}
					_, err = fmt.Fprintf(f, "{\"type\":\"custom-title\",\"customTitle\":%q}\n", run.title)
					if closeErr := f.Close(); err != nil || closeErr != nil {
						t.Fatalf("title fixture: %v %v", err, closeErr)
					}
				}
				writeExec(t, filepath.Join(e.home, "bin", run.engine), "#!/bin/sh\nexec 3>>\"$1\"\nprintf 'fake CLI ready\\n'\nwhile IFS= read -r step; do\n  [ \"$step\" = quit ] && exit 0\n  cat \"$HOME/$step.jsonl\" >&3\n  if [ \"$step\" = wait ]; then printf '\\033]7501;state=blocked:app=fake\\007'; fi\n  printf 'step flushed\\n'\ndone\n")
			}
			var term terminalView
			e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": cwd}, &term)
			endpoint := "/api/terminals/" + term.ID
			observe := func(stage string) terminalView {
				t.Helper()
				var v terminalView
				e.api(http.MethodGet, endpoint, nil, &v)
				b, err := json.Marshal(map[string]any{"engine": engine, "stage": stage, "terminal": v})
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("MANUAL_METADATA %s", b)
				return v
			}
			input := func(line string) {
				t.Helper()
				e.api(http.MethodPost, endpoint+"/input", map[string]any{"data": line + "\n"}, nil)
			}
			start := func(kind string) {
				t.Helper()
				input(filepath.Join(e.home, "bin", kind) + " " + paths[kind])
			}
			activeEngine := engine
			step := func(name string, records ...map[string]any) {
				t.Helper()
				var lines strings.Builder
				for _, rec := range records {
					rec["timestamp"] = time.Now().UTC().Format(time.RFC3339Nano)
					b, err := json.Marshal(rec)
					if err != nil {
						t.Fatal(err)
					}
					lines.Write(b)
					lines.WriteByte('\n')
				}
				write(t, filepath.Join(e.home, name+".jsonl"), lines.String())
				input(name)
				deadline := time.Now().Add(3 * time.Second)
				for {
					b, err := os.ReadFile(paths[activeEngine])
					if err != nil {
						t.Fatal(err)
					}
					if strings.HasSuffix(string(b), lines.String()) {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("fake CLI did not flush step %s", name)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			if v := observe("shell"); v.Unmanaged != nil {
				t.Fatalf("ordinary shell is an agent: %+v", v)
			}
			start(engine)
			waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Session != nil && u.Session.ID == first })
			if v := observe("launch-unknown"); v.Unmanaged.Usage != nil {
				t.Fatalf("launch invented model/accounting: %+v", v.Unmanaged)
			}
			if engine == "codex" {
				step("first",
					map[string]any{"type": "turn_context", "payload": map[string]any{"model": "model-one"}},
					map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_started"}},
					map[string]any{"type": "event_msg", "payload": map[string]any{"type": "token_count", "info": map[string]any{"last_token_usage": map[string]any{"total_tokens": 42}, "model_context_window": 1000}}},
					map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_complete"}})
			} else {
				step("first", map[string]any{"type": "assistant", "uuid": "a1", "message": map[string]any{"role": "assistant", "model": "model-one", "stop_reason": "end_turn", "usage": map[string]any{"input_tokens": 42}, "content": []any{map[string]any{"type": "text", "text": "finished"}}}})
			}
			waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool {
				return u.Usage != nil && u.Usage.Model == "model-one" && u.State == "done"
			})
			observe("first-model")
			if engine == "codex" {
				step("model", map[string]any{"type": "event_msg", "payload": map[string]any{"type": "thread_settings_applied", "thread_settings": map[string]any{"model": "model-two"}}})
			} else {
				// Model identity belongs to the assistant record even before its
				// token accounting is available; it must not retain model-one.
				step("model", map[string]any{"type": "assistant", "uuid": "a2", "message": map[string]any{"role": "assistant", "model": "model-two", "stop_reason": "end_turn", "content": []any{map[string]any{"type": "text", "text": "finished again"}}}})
			}
			if v := observe("changed-model"); v.Unmanaged.Usage == nil || v.Unmanaged.Usage.Model != "model-two" || v.Unmanaged.Usage.Context != 42 || v.Unmanaged.State != "done" {
				t.Fatalf("current model/accounting/state = %+v / %s", v.Unmanaged.Usage, v.Unmanaged.State)
			}
			question := map[string]any{"questions": []any{map[string]any{"question": "Which option?", "header": "Choice", "id": "choice", "options": []any{map[string]any{"label": "One", "description": "First"}, map[string]any{"label": "Two", "description": "Second"}}}}}
			if engine == "codex" {
				args, err := json.Marshal(question)
				if err != nil {
					t.Fatal(err)
				}
				step("wait", map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_started"}}, map[string]any{"type": "response_item", "payload": map[string]any{"type": "function_call", "name": "request_user_input", "call_id": "q1", "arguments": string(args)}})
			} else {
				step("wait", map[string]any{"type": "assistant", "uuid": "q1", "message": map[string]any{"role": "assistant", "model": "model-two", "stop_reason": "tool_use", "usage": map[string]any{"input_tokens": 43}, "content": []any{map[string]any{"type": "tool_use", "id": "q1", "name": "AskUserQuestion", "input": question}}}})
			}
			waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool {
				return u.State == "waiting" && u.Ask != nil && u.Ask.Text == "Which option?"
			})
			observe("waiting")
			e.api(http.MethodPut, endpoint, map[string]any{"title": "用户手动名"}, nil)
			if v := observe("manual-name"); !v.Pinned || v.Title != "用户手动名" {
				t.Fatalf("manual rename = %+v", v)
			}
			input("quit")
			waitNotUnmanaged(t, e, term.ID)
			observe("exited-to-shell")
			activeEngine = other
			start(other)
			waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool {
				return u.Engine == other && u.Session != nil && u.Session.ID == second && u.Title == "second native"
			})
			v := observe("next-cli")
			if v.Unmanaged.Usage != nil || v.Unmanaged.Ask != nil || v.Unmanaged.State == "waiting" || !v.Pinned || v.Title != "用户手动名" {
				t.Fatalf("next CLI inherited prior metadata or lost manual name: %+v", v)
			}
			e.api(http.MethodPut, endpoint, map[string]any{"title": ""}, nil)
			if v := observe("clear-manual-name"); v.Pinned {
				t.Fatalf("manual pin survived clearing name: %+v", v)
			}
			if other == "codex" {
				step("cold-model", map[string]any{"type": "turn_context", "payload": map[string]any{"model": "model-three"}})
			} else {
				step("cold-model", map[string]any{"type": "assistant", "uuid": "cold", "message": map[string]any{"role": "assistant", "model": "model-three", "stop_reason": "end_turn", "content": []any{map[string]any{"type": "text", "text": "finished"}}}},
					map[string]any{"type": "assistant", "uuid": "synthetic", "message": map[string]any{"role": "assistant", "model": "<synthetic>", "content": []any{map[string]any{"type": "text", "text": "local notice"}}}})
			}
			if v := observe("next-model-only"); v.Unmanaged.Usage == nil || v.Unmanaged.Usage.Model != "model-three" || v.Unmanaged.Usage.Context != 0 || v.Unmanaged.Usage.Window != 0 || v.Unmanaged.Usage.Percent != -1 || v.Unmanaged.Usage.Source != "" || v.Unmanaged.Usage.Telemetry != nil || v.Unmanaged.Usage.Cache != nil {
				t.Fatalf("next model-only CLI invented accounting or lost model: %+v", v.Unmanaged.Usage)
			}
			input("quit")
			waitNotUnmanaged(t, e, term.ID)
			observe("final-shell")
		})
	}
}
