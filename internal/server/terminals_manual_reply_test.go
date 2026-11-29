package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/agent/providers"
	"loom/internal/agent/state"
)

func TestTerminalUnmanagedNodejs(t *testing.T) {
	if isolate(t) {
		return
	}
	node, err := exec.LookPath("nodejs")
	if err != nil {
		t.Skip("nodejs not installed")
	}
	e := newEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	cli := filepath.Join(e.home, "node_modules", "@anthropic-ai", "claude-code", "cli.js")
	write(t, cli, `process.stdin.setRawMode(true);
process.stdin.setEncoding('utf8');
const draw = (text) => process.stdout.write('\x1b[2J\x1b[H' + text + '\r\n❯ ');
draw('Continue?');
process.stdout.write('\x1b]7501;state=blocked:app=claude-code\x1b\\');
process.stdin.on('data', (data) => { if (data.includes('\r')) draw('✻ Working (esc to interrupt)'); });
`)
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": strconv.Quote(node) + " " + strconv.Quote(cli) + "\n"}, nil)
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Engine == "claude" && u.State == "waiting" })
	if !manualAPIState(t, e, term.ID, state.Waiting) {
		t.Fatal("nodejs Claude missing from terminal list/attention")
	}
	start := time.Now()
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "continue", "submit": true}, nil)
	for !manualAPIState(t, e, term.ID, state.Working) {
		if time.Since(start) >= 2*time.Second {
			t.Fatal("nodejs reply did not reach working within 2s")
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Logf("nodejs official Claude entrypoint: waiting -> working in %s", time.Since(start).Round(time.Millisecond))
}

// Run the existing status CLI in a private HOME, ptyd and HTTP server. It
// deliberately draws Working without a new OSC or transcript record: that
// models the window before a real CLI flushes its next native user/turn event.
func TestTerminalUnmanagedReplyState(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"codex", "claude"} {
		for _, wrapped := range []bool{false, true} {
			for _, source := range []string{"transcript", "notification", "blocked"} {
				for _, input := range []string{"keyboard", "paste", "composer"} {
					launch := "direct"
					if wrapped {
						launch = "wrapper"
					}
					t.Run(strings.Join([]string{engine, launch, source, input}, "/"), func(t *testing.T) {
						e := newEnv(t)
						root, _ := e.repos()
						ws := e.workspace(root)
						bin := filepath.Join(e.home, "bin")
						writeExec(t, filepath.Join(bin, engine), fakeStatusCLI)
						command := filepath.Join(bin, engine)
						if wrapped {
							command = filepath.Join(bin, "agent-wrapper")
							writeExec(t, command, "#!/bin/sh\n\"$HOME/bin/$HAND_ENGINE\"\n")
						}
						const sid = "21111111-2222-4333-8444-555555555555"
						transcript := filepath.Join(e.home, ".codex", "sessions", "rollout-"+sid+".jsonl")
						if engine == "claude" {
							transcript = filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(root), sid+".jsonl")
						}
						env := "HAND_ENGINE=" + engine + " "
						if source == "transcript" {
							write(t, transcript, "")
							env += "HAND_TRANSCRIPT=" + transcript + " "
						}
						var term terminalView
						e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &term)
						post := func(text string) {
							e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": text + "\n"}, nil)
						}
						post(env + command)
						waitScreen(t, e, term.ID, "PSREADY")
						if source == "transcript" {
							appendManualTurn(t, transcript, engine, sid, root, "question")
						} else if source == "blocked" {
							post("blocked-question")
						} else {
							post("question")
						}
						waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool {
							return u.State == "waiting" && (source != "transcript" || u.Session != nil && u.Ask != nil)
						})
						if !manualAPIState(t, e, term.ID, state.Waiting) {
							t.Fatal("unanswered question did not reach both waiting views")
						}
						before, err := e.s.PTY.Get(term.ID)
						if err != nil {
							t.Fatal(err)
						}
						started := time.Now()
						if input == "composer" {
							e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "work-silent", "submit": true}, nil)
						} else {
							conn, _, err := e.dial("/api/terminals/"+term.ID+"/io", nil)
							if err != nil {
								t.Fatal(err)
							}
							defer conn.CloseNow()
							ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
							defer cancel()
							go func() {
								for {
									if _, _, err := conn.Read(ctx); err != nil {
										return
									}
								}
							}()
							frames := strings.Split("work-silent", "")
							if input == "paste" {
								frames = []string{pasteStart + "work-silent" + pasteEnd}
							}
							for _, frame := range append(frames, "\r") {
								if err := conn.Write(ctx, websocket.MessageBinary, []byte(frame)); err != nil {
									t.Fatal(err)
								}
							}
						}
						for !manualAPIState(t, e, term.ID, state.Working) {
							if time.Since(started) >= 2*time.Second {
								t.Fatal("/api/attention and /api/terminals did not both become working within 2s")
							}
							time.Sleep(20 * time.Millisecond)
						}
						if elapsed := time.Since(started); elapsed >= 2*time.Second {
							t.Fatalf("reply took %s, want <2s", elapsed)
						} else {
							t.Logf("/api/attention + /api/terminals = working after %s", elapsed.Round(time.Millisecond))
						}
						after, err := e.s.PTY.Get(term.ID)
						if err != nil || !after.InputAt.After(before.InputAt) {
							t.Fatalf("%s did not advance InputAt: before=%s after=%s err=%v", input, before.InputAt, after.InputAt, err)
						}
						// Working is already reported on the first key, while the
						// rest of a typed or pasted message and its Enter may still be
						// queued behind the socket. The CLI drawing its answer is the
						// proof it consumed the line; a later REST write must not land
						// in the middle of it.
						waitScreen(t, e, term.ID, "esc to interrupt")
						if source == "transcript" {
							appendManualTurn(t, transcript, engine, sid, root, "working")
							if !manualAPIState(t, e, term.ID, state.Working) {
								t.Fatal("new native user/turn record did not retain working")
							}
							appendManualTurn(t, transcript, engine, sid, root, "done")
							if !manualAPIState(t, e, term.ID, state.Done) {
								t.Fatal("new native completion did not replace working")
							}
						} else if source == "blocked" {
							post("idle-silent")
							waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.State == "done" })
						}
						post("permission")
						waitScreen(t, e, term.ID, "Esc to cancel")
						waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.State == "waiting" })
						if input == "composer" {
							w := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "work-silent", "submit": true}, bearer)
							if w.Code != http.StatusConflict {
								t.Fatalf("composer wrote to permission dialog: %d %s", w.Code, w.Body)
							}
						} else {
							data := "\x1b[B"
							if input == "paste" {
								data = pasteStart + "unused draft" + pasteEnd
							}
							e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": data}, nil)
						}
						if !manualAPIState(t, e, term.ID, state.Waiting) {
							t.Fatal("input cleared a permission dialog that is still open")
						}
					})
				}
			}
		}
	}
}

// Read both presentation sources over HTTP, including attention's aggregates
// and the terminal's question payload, rather than just the pure state helper.
func manualAPIState(t *testing.T, e *env, id string, want state.State) bool {
	t.Helper()
	get := func(path string, out any) {
		req, err := http.NewRequest(http.MethodGet, e.srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		bearer(req)
		resp, err := e.srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: %s", path, resp.Status)
		}
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
	}
	var attention struct {
		Agents  []attentionAgent
		Waiting []attentionQuestion
		Working int
	}
	get("/api/attention", &attention)
	var terminals []terminalView
	get("/api/terminals", &terminals)
	found := false
	for _, term := range terminals {
		if term.ID != id {
			continue
		}
		if term.Unmanaged == nil || term.Unmanaged.State != string(want) || want == state.Working && term.Unmanaged.Ask != nil {
			return false
		}
		found = true
	}
	if !found {
		return false
	}
	for _, agent := range attention.Agents {
		if agent.Terminal != id {
			continue
		}
		if agent.State != want {
			return false
		}
		if want == state.Working {
			return attention.Working == 1 && len(attention.Waiting) == 0 && agent.Asking == "" && !agent.Unread
		}
		if want == state.Waiting {
			return attention.Working == 0 && len(attention.Waiting) == 1
		}
		return attention.Working == 0 && len(attention.Waiting) == 0
	}
	return false
}

func appendManualTurn(t *testing.T, path, engine, sid, cwd, phase string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	write := func(kind string, payload map[string]any) {
		record := map[string]any{"type": kind, "timestamp": time.Now().UTC().Format(time.RFC3339Nano)}
		if engine == "codex" {
			record["payload"] = payload
		} else {
			record["sessionId"], record["cwd"], record["message"] = sid, cwd, payload
		}
		if err := json.NewEncoder(f).Encode(record); err != nil {
			t.Fatal(err)
		}
	}
	if engine == "codex" {
		if phase == "question" {
			write("session_meta", map[string]any{"id": sid, "cwd": cwd})
		}
		if phase != "done" {
			write("event_msg", map[string]any{"type": "task_started", "turn_id": phase})
			write("response_item", map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "不用吧 排队就排队吧"}}})
		}
		if phase != "working" {
			text := "处理完成。"
			if phase == "question" {
				text = "是否同意终止？"
			}
			write("response_item", map[string]any{"type": "message", "role": "assistant", "phase": "final_answer", "content": []any{map[string]any{"type": "output_text", "text": text}}})
			write("event_msg", map[string]any{"type": "task_complete"})
		}
	} else {
		if phase != "done" {
			write("user", map[string]any{"role": "user", "content": "不用吧 排队就排队吧"})
		}
		if phase != "working" {
			text := "处理完成。"
			if phase == "question" {
				text = "是否同意终止？"
			}
			write("assistant", map[string]any{"role": "assistant", "stop_reason": "end_turn", "content": []any{map[string]any{"type": "text", "text": text}}})
		}
	}
}
