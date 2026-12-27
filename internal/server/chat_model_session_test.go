package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/sessions"
)

// The card and transcript are read independently. Preserve the actual native
// snapshot's identity, even while the manifest already names a newer session.
func TestChatModelCardSnapshotIdentity(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			m := model.Manifest{ID: "model-snapshot-fixture", RootSessionID: "new-session",
				Profile: model.Profile{Engine: engine, Args: []string{"--model", "saved-selection"}}}
			snap := model.Snapshot{Agents: []model.Agent{{ID: "old-session", Usage: model.Usage{Model: "old-observed"}}}}
			v := buildTeam(m, "current-terminal", snap, time.Now(), "")
			if v.Session != "new-session" || v.ID != "old-session" {
				t.Fatalf("fixture must distinguish binding and snapshot: session=%q id=%q", v.Session, v.ID)
			}
			for _, card := range []any{summarize(v), summarizeMembers(summarize(v))} {
				raw, err := json.Marshal(card)
				if err != nil {
					t.Fatal(err)
				}
				var wire map[string]any
				if err := json.Unmarshal(raw, &wire); err != nil {
					t.Fatal(err)
				}
				if wire["id"] != "old-session" {
					t.Fatalf("model observation lost its native snapshot identity: id=%v, want old-session", wire["id"])
				}
				if wire["modelSelection"] != "saved-selection" || wire["usage"].(map[string]any)["model"] != "old-observed" || wire["terminal"] != "current-terminal" {
					t.Fatalf("model sources changed: %s", raw)
				}
			}
		})
	}
}

// Reuse the private Unix-socket/fake-CLI fixture. These hand-started scripts
// only hold transcript descriptors; no native CLI, account or TCP listener.
func TestChatModelManualSourceWire(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			a := chatModelFixture(t, engine)
			e, cwd := a.e, a.term.CWD
			const id = "11111111-2222-4333-8444-555555555553"
			cli := filepath.Join(e.home, "bin", engine)
			writeExec(t, cli, "#!/bin/sh\nexec 3>>\"$1\"\nprintf 'fixture ready\\n'\nwhile IFS= read -r line; do [ \"$line\" = quit ] && exit 0; done\n")
			var term terminalView
			e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": a.ws, "cwd": cwd}, &term)
			endpoint := "/api/terminals/" + term.ID
			var previous terminalAgentIdentity
			var previousSource string
			for _, label := range []string{"A", "B"} {
				home := filepath.Join(e.home, "native-"+label)
				path := filepath.Join(home, "sessions", "2026", "01", "01", "rollout-"+id+".jsonl")
				records := []map[string]any{
					{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": cwd}},
					{"type": "turn_context", "payload": map[string]any{"model": "model-" + label}},
					{"type": "response_item", "payload": map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "history-" + label}}}},
				}
				if engine == "claude" {
					path = providers.ClaudeTranscriptPath(home, cwd, id)
					records = []map[string]any{
						{"type": "file-history-snapshot", "sessionId": id, "cwd": cwd},
						{"type": "assistant", "uuid": "answer-" + label, "message": map[string]any{"role": "assistant", "model": "model-" + label, "content": []any{map[string]any{"type": "text", "text": "history-" + label}}}},
					}
				}
				var transcript strings.Builder
				for _, record := range records {
					if err := json.NewEncoder(&transcript).Encode(record); err != nil {
						t.Fatal(err)
					}
				}
				write(t, path, transcript.String())
				e.api(http.MethodPost, endpoint+"/input", map[string]any{"data": fmt.Sprintf("%q %q\n", cli, path)}, nil)
				u := waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool {
					return u.Session != nil && u.Session.ID == id && u.Usage != nil && u.Usage.Model == "model-"+label
				})
				// Decode the real card JSON independently of its Go representation.
				raw, err := json.Marshal(u.Session)
				if err != nil {
					t.Fatal(err)
				}
				var binding struct {
					Identity *terminalAgentIdentity
					Source   string
				}
				if err := json.Unmarshal(raw, &binding); err != nil {
					t.Fatal(err)
				}
				wantSource := sessions.SessionSource(sessions.Session{Engine: engine, ID: id, Home: home, Transcript: path})
				if binding.Identity == nil || !binding.Identity.Valid() || binding.Source != wantSource {
					t.Fatalf("MANUAL_MODEL_WIRE: observation lacks its proven process/source: %s", raw)
				}
				if strings.Contains(string(raw), home) {
					t.Fatal("model provenance leaked a native path")
				}
				for _, route := range []string{"/chat", "/chat/navigation"} {
					w := e.do(http.MethodGet, endpoint+route, nil, bearer)
					var page struct {
						Identity terminalAgentIdentity
						Source   string
						Items    []providers.ChatItem
					}
					if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || w.Code != http.StatusOK {
						t.Fatalf("page: %d %s (%v)", w.Code, w.Body, err)
					}
					if !page.Identity.Matches(*binding.Identity) || page.Source != wantSource || len(page.Items) != 1 || page.Items[0].Text != "history-"+label {
						t.Fatalf("MANUAL_MODEL_WIRE: %s read and observation disagree: %s", route, w.Body)
					}
					if strings.Contains(w.Body.String(), home) {
						t.Fatal("chat provenance leaked a native path")
					}
				}
				if label == "B" && (binding.Identity.PID == previous.PID || binding.Source == previousSource || binding.Identity.Session != previous.Session) {
					t.Fatal("fixture did not replace process/home while retaining native ID")
				}
				previous, previousSource = *binding.Identity, binding.Source
				t.Logf("MANUAL_MODEL_WIRE %s/%s source=%s pid=%d model=%s", engine, label, binding.Source, binding.Identity.PID, u.Usage.Model)
				e.api(http.MethodPost, endpoint+"/input", map[string]any{"data": "quit\n"}, nil)
				waitNotUnmanaged(t, e, term.ID)
			}
			for _, route := range []string{"/chat", "/chat?identity=1", "/chat?bounded=1", "/chat/navigation"} {
				w := e.do(http.MethodGet, endpoint+route, nil, bearer)
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"waiting"`) || strings.Contains(w.Body.String(), `"source"`) {
					t.Fatalf("unbound chat must omit source: %d %s", w.Code, w.Body)
				}
				var history struct {
					Identity terminalAgentIdentity
					Source   string
					Exited   bool
					Alive    bool
					Items    []providers.ChatItem
				}
				sep := "?"
				if strings.Contains(route, "?") {
					sep = "&"
				}
				e.api(http.MethodGet, endpoint+route+sep+"session="+id, nil, &history)
				if !history.Identity.Matches(previous) || !history.Exited || history.Alive {
					t.Fatalf("lost read-only history for B on %s: %+v", route, history)
				}
				if route == "/chat?bounded=1" {
					// Bounded pages identify the record by the body and cursor.
					if len(history.Items) != 1 || history.Items[0].Text != "history-B" {
						t.Fatalf("bounded history read the wrong record: %+v", history)
					}
				} else if history.Source != previousSource {
					t.Fatalf("wrong history source on %s: %+v", route, history)
				}
			}
		})
	}
}
