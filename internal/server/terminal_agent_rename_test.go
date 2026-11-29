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

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/argocli"
	"loom/internal/ptyd"
)

// Exercise the supported terminal rename route, including the workspace guard,
// against both native providers. All state and processes belong to newEnv.
func TestManagedTerminalRenameUsesAgentTitle(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, fixture := range []struct {
		engine    string
		legacyPin bool
		native    bool
	}{{"claude", false, true}, {"codex", false, true}, {"claude", true, true}, {"codex", true, true}, {"claude", true, false}, {"codex", true, false}} {
		name := fixture.engine
		if fixture.legacyPin {
			name += "/legacy-pin"
		}
		if !fixture.native {
			name += "/fallback"
		}
		t.Run(name, func(t *testing.T) {
			engine := fixture.engine
			nativeTitle := ""
			if fixture.native {
				nativeTitle = "原生自动标题"
			}
			e := newEnvWith(t, Timing{LoadEvery: time.Nanosecond, PollEvery: 10 * time.Millisecond})
			root := sessionRoot(t, e, "terminal-rename")
			ws := e.workspace(root)
			sid := "11111111-2222-4333-8444-666666666666"
			home := filepath.Join(e.home, "."+engine)
			var path string
			if engine == "codex" {
				path = filepath.Join(home, "sessions", "2026", "11", "14", "rollout-"+sid+".jsonl")
				b, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": sid, "cwd": root}})
				turn, _ := json.Marshal(map[string]any{"type": "response_item", "timestamp": "2026-11-14T01:00:00Z", "payload": map[string]any{
					"type": "message", "role": "user", "content": []map[string]string{{"type": "input_text", "text": "synthetic fixture"}},
				}})
				write(t, path, string(b)+"\n"+string(turn)+"\n")
			} else {
				path = writeClaudeSession(t, e.home, root, sid, "synthetic fixture", nativeTitle)
			}
			setNative := func(title string) {
				t.Helper()
				if engine == "codex" {
					b, _ := json.Marshal(map[string]string{"id": sid, "thread_name": title})
					write(t, filepath.Join(home, "session_index.jsonl"), string(b)+"\n")
					return
				}
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				if err := json.NewEncoder(f).Encode(map[string]string{"type": "ai-title", "sessionId": sid, "aiTitle": title}); err != nil {
					t.Fatal(err)
				}
			}
			setNative(nativeTitle)
			m := model.Manifest{Version: 1, ID: store.NewID(), WorkspaceID: ws, CWD: root,
				Created: time.Now(), RootSessionID: sid, Transcript: path, NativeHome: home,
				Profile: model.Profile{Name: engine, Engine: engine, Command: engine}}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			meta, _ := json.Marshal(agentMeta{Run: m.ID, Profile: engine, Engine: engine})
			info, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/sh", "-c", "sleep 60"}, Agent: meta})
			if err != nil {
				t.Fatal(err)
			}
			if fixture.legacyPin {
				if err := e.s.PTY.Rename(info.ID, "旧 PTY 手动名"); err != nil {
					t.Fatal(err)
				}
				info, err = e.s.PTY.Get(info.ID)
				if err != nil {
					t.Fatal(err)
				}
			}
			checkRaw := func() {
				t.Helper()
				if got, err := e.s.PTY.Get(info.ID); err != nil || got.Title != info.Title || got.Pinned != info.Pinned {
					t.Fatal("managed rename changed PTY title/pin")
				}
			}
			endpoint := "/api/terminals/" + info.ID
			check := func(want, manual string) {
				t.Helper()
				var detail teamView
				e.api(http.MethodGet, "/api/agents/"+m.ID, nil, &detail)
				var cards []agentCard
				e.api(http.MethodGet, "/api/agents?ws="+ws, nil, &cards)
				var history []sessionView
				e.api(http.MethodGet, "/api/sessions?ws="+ws, nil, &history)
				saved, err := store.Manifest(m.ID)
				if err != nil || saved.Title != manual || detail.Title != want || len(history) != 1 || history[0].Title != want || len(cards) != 1 || cards[0].Title != want {
					t.Fatalf("resolved title: detail=%q manual=%q cards=%d history=%d err=%v; want=%q manual=%q", detail.Title, saved.Title, len(cards), len(history), err, want, manual)
				}
			}
			wantTitle := nativeTitle
			if !fixture.native {
				var fallback teamView
				e.api(http.MethodGet, "/api/agents/"+m.ID, nil, &fallback)
				wantTitle = fallback.Title
				if wantTitle == "" || wantTitle == info.Title {
					t.Fatalf("missing Agent fallback: title=%q raw PTY=%q", wantTitle, info.Title)
				}
			}
			check(wantTitle, "")
			// Foreign workspace and contradictory query scope must be refused
			// before any Agent title or PTY pin changes.
			for _, attempt := range []struct{ callerWS, query string }{{"other-workspace", ""}, {ws, "?ws=other-workspace"}} {
				out, err := e.s.cliRequest(context.Background(), e.s.apiMux,
					argocli.Request{Method: http.MethodPut, Path: endpoint + attempt.query, Body: json.RawMessage(`{"title":"forbidden"}`)},
					cliCaller{Agent: true, Workspace: attempt.callerWS})
				if err != nil || out.Status != http.StatusForbidden {
					t.Fatalf("workspace guard status=%d err=%v", out.Status, err)
				}
			}
			check(wantTitle, "")
			sub, cancel := e.s.agents.subscribe()
			defer cancel()
			var renamed terminalView
			body, _ := json.Marshal(map[string]string{"title": "  用户手动命名  "})
			out, err := e.s.cliRequest(context.Background(), e.s.apiMux,
				argocli.Request{Method: http.MethodPut, Path: endpoint, Body: body}, cliCaller{Agent: true, Workspace: ws})
			if err != nil || out.Status != http.StatusOK || json.Unmarshal(out.Body, &renamed) != nil || renamed.ID != info.ID || renamed.WS != ws || renamed.Agent == nil || renamed.Agent.Run != m.ID {
				t.Fatalf("terminal response contract changed: status=%d err=%v body=%s", out.Status, err, out.Body)
			}
			if renamed.Title != "用户手动命名" || !renamed.Pinned {
				t.Errorf("rename response title=%q pinned=%v; want accepted Agent title and manual override", renamed.Title, renamed.Pinned)
			}
			checkRaw()
			check("用户手动命名", "用户手动命名")
			// Existing subscribers must get the managed card title, without a
			// terminal rename signal that the managed tab cannot consume.
			timer := time.NewTimer(5 * time.Second)
			defer timer.Stop()
			for received := false; !received; {
				select {
				case ev := <-sub.C:
					received = ev.Run == m.ID && ev.Title == "用户手动命名"
				case <-timer.C:
					t.Fatal("managed title event was not published")
				}
			}
			if fixture.native {
				setNative("后续原生标题")
				wantTitle = "后续原生标题"
			}
			check("用户手动命名", "用户手动命名")
			// Invalid input must leave the accepted Agent title and PTY pin
			// unchanged, following the Agent rename validation rules.
			for _, title := range []string{"two\nlines", strings.Repeat("字", 201)} {
				w := e.do(http.MethodPut, endpoint, map[string]string{"title": title}, bearer)
				if w.Code != http.StatusBadRequest {
					t.Fatalf("invalid managed title returned %d", w.Code)
				}
			}
			check("用户手动命名", "用户手动命名")
			renamed = terminalView{} // false pinned keeps its existing omitempty wire shape
			e.api(http.MethodPut, endpoint, map[string]string{"title": ""}, &renamed)
			if renamed.Title != wantTitle || renamed.Pinned {
				t.Errorf("clear response title=%q pinned=%v; want resolved title=%q and no manual override", renamed.Title, renamed.Pinned, wantTitle)
			}
			check(wantTitle, "")
			// Managed titles have one owner; the raw terminal metadata is not
			// pinned as a second manual title by either rename or clear.
			checkRaw()
		})
	}
}
