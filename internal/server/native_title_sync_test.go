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
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/herdrcore"
	"loom/internal/ptyd"
)

func lastJSONLine(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[len(lines)-1]) == "" {
		t.Fatalf("%s is empty", path)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &out); err != nil {
		t.Fatalf("unmarshal last line of %s (%q): %v", path, lines[len(lines)-1], err)
	}
	return out
}

func TestNativeTitleSyncManagedRenameRoutes(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		engine string
		route  string // "agent" or "terminal"
	}{
		{"claude", "agent"},
		{"claude", "terminal"},
		{"codex", "agent"},
		{"codex", "terminal"},
	} {
		t.Run(tc.engine+"/"+tc.route, func(t *testing.T) {
			e := newEnvWith(t, Timing{LoadEvery: time.Nanosecond, PollEvery: 10 * time.Millisecond})
			root := sessionRoot(t, e, "native-sync")
			ws := e.workspace(root)
			sid := "a1111111-2222-4333-8444-666666666666"
			home := filepath.Join(e.home, "."+tc.engine)
			var transcript, nativeFile string
			if tc.engine == "claude" {
				transcript = writeClaudeSession(t, e.home, root, sid, "initial prompt", "自动标题")
				nativeFile = transcript
			} else {
				transcript = filepath.Join(home, "sessions", "2026", "12", "01", "rollout-"+sid+".jsonl")
				b, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": sid, "cwd": root}})
				turn, _ := json.Marshal(map[string]any{"type": "response_item", "timestamp": "2026-12-01T00:00:01Z", "payload": map[string]any{
					"type": "message", "role": "user", "content": []map[string]string{{"type": "input_text", "text": "initial prompt"}},
				}})
				write(t, transcript, string(b)+"\n"+string(turn)+"\n")
				nativeFile = filepath.Join(home, "session_index.jsonl")
			}

			m := model.Manifest{
				Version: 1, ID: store.NewID(), WorkspaceID: ws, CWD: root,
				Created: time.Now(), RootSessionID: sid, Transcript: transcript, NativeHome: home,
				Profile: model.Profile{Name: tc.engine, Engine: tc.engine, Command: tc.engine},
			}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			// Capture any PTY stdin written to prove nothing is typed into the PTY.
			ptyLog := filepath.Join(e.home, "pty-input.log")
			meta, _ := json.Marshal(agentMeta{Run: m.ID, Profile: tc.engine, Engine: tc.engine})
			info, err := e.s.PTY.Create(ptyd.CreateSpec{
				WS:      ws,
				CWD:     root,
				Command: []string{"/bin/sh", "-c", "cat > " + ptyLog},
				Agent:   meta,
			})
			if err != nil {
				t.Fatal(err)
			}

			endpoint := "/api/agents/" + m.ID
			if tc.route == "terminal" {
				endpoint = "/api/terminals/" + info.ID
			}

			// 1. Rename automatically writes native record without typing into PTY.
			e.api(http.MethodPut, endpoint, map[string]any{"title": "  新会话名 v1  "}, nil)
			stayLog(t, ptyLog, "", 120*time.Millisecond)

			rec := lastJSONLine(t, nativeFile)
			if tc.engine == "claude" {
				if rec["type"] != "custom-title" || rec["customTitle"] != "新会话名 v1" || rec["sessionId"] != sid {
					t.Fatalf("claude native record = %+v", rec)
				}
			} else {
				if rec["id"] != sid || rec["thread_name"] != "新会话名 v1" || rec["updated_at"] == "" {
					t.Fatalf("codex native record = %+v", rec)
				}
			}

			// 2. applyHerdrAppTitleEvent must NOT echo back to native file.
			beforeHerdr, err := os.ReadFile(nativeFile)
			if err != nil {
				t.Fatal(err)
			}
			e.s.applyHerdrAppTitleEvent(ptyd.Event{Type: "title", ID: info.ID, Title: "Persona 端改名"})
			afterHerdr, err := os.ReadFile(nativeFile)
			if err != nil {
				t.Fatal(err)
			}
			if string(afterHerdr) != string(beforeHerdr) {
				t.Fatalf("applyHerdrAppTitleEvent echoed back into native file")
			}

			// Restore Argo title so clear test matches native file.
			e.api(http.MethodPut, endpoint, map[string]any{"title": "新会话名 v1"}, nil)

			// 3. Clearing title clears native record when it still matches Argo's previous manual title.
			var otherCodexLine string
			if tc.engine == "codex" {
				otherCodexLine = `{"id":"0199ffff-0000-7000-8000-000000000099","thread_name":"其他 Codex 会话","updated_at":"2026-12-01T00:00:00Z"}`
				f, err := os.OpenFile(nativeFile, os.O_APPEND|os.O_WRONLY, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				_, err = f.WriteString(otherCodexLine + "\n")
				f.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			e.api(http.MethodPut, endpoint, map[string]any{"title": ""}, nil)
			if tc.engine == "claude" {
				rec = lastJSONLine(t, nativeFile)
				if rec["type"] != "custom-title" || rec["customTitle"] != "" || rec["sessionId"] != sid {
					t.Fatalf("claude clear record = %+v", rec)
				}
			} else {
				rawIdx, err := os.ReadFile(nativeFile)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(rawIdx), sid) {
					t.Fatalf("codex clear left session %s in session_index.jsonl: %s", sid, string(rawIdx))
				}
				if !strings.Contains(string(rawIdx), otherCodexLine+"\n") {
					t.Fatalf("codex clear did not preserve other session verbatim: %s", string(rawIdx))
				}
			}

			// 4. Clearing must NOT clobber a newer title set directly by the CLI.
			e.api(http.MethodPut, endpoint, map[string]any{"title": "Argo 旧名"}, nil)
			f, err := os.OpenFile(nativeFile, os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			if tc.engine == "claude" {
				_, err = f.WriteString(`{"type":"custom-title","customTitle":"CLI 新名","sessionId":"` + sid + `"}` + "\n")
			} else {
				_, err = f.WriteString(`{"id":"` + sid + `","thread_name":"CLI 新名","updated_at":"2026-12-01T01:00:00Z"}` + "\n")
			}
			f.Close()
			if err != nil {
				t.Fatal(err)
			}
			sizeWithCLI, _ := os.Stat(nativeFile)
			e.api(http.MethodPut, endpoint, map[string]any{"title": ""}, nil)
			sizeAfterClear, _ := os.Stat(nativeFile)
			if sizeAfterClear.Size() != sizeWithCLI.Size() {
				t.Fatalf("clear clobbered newer CLI native title: before=%d after=%d", sizeWithCLI.Size(), sizeAfterClear.Size())
			}
		})
	}
}

func TestNativeTitleSyncManagedClaudeAfterClear(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Nanosecond, PollEvery: 10 * time.Millisecond})
	root := sessionRoot(t, e, "after-clear")
	ws := e.workspace(root)
	home := filepath.Join(e.home, ".claude")

	sidA := "b1111111-2222-4333-8444-aaaaaaaaaaaa"
	sidB := "b2222222-2222-4333-8444-bbbbbbbbbbbb"
	trA := writeClaudeSession(t, e.home, root, sidA, "session A prompt", "会话 A")
	trB := writeClaudeSession(t, e.home, root, sidB, "session B prompt", "会话 B")

	beforeA, err := os.ReadFile(trA)
	if err != nil {
		t.Fatal(err)
	}

	m := model.Manifest{
		Version: 1, ID: store.NewID(), WorkspaceID: ws, CWD: root,
		Created: time.Now(), RootSessionID: sidA, Transcript: trA, NativeHome: home,
		Profile: model.Profile{Name: "claude", Engine: "claude", Command: "claude"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	// Simulate /clear moving binding.json to session B (even with transcript_path omitted).
	if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: sidB}); err != nil {
		t.Fatal(err)
	}

	e.api(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": "清空后的新标题"}, nil)

	afterA, err := os.ReadFile(trA)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterA) != string(beforeA) {
		t.Fatalf("rename after /clear modified old session A transcript")
	}
	recB := lastJSONLine(t, trB)
	if recB["type"] != "custom-title" || recB["customTitle"] != "清空后的新标题" || recB["sessionId"] != sidB {
		t.Fatalf("session B did not receive native title: %+v", recB)
	}
}

func TestNativeTitleSyncManagedReboundHome(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			s, _, sid, m, _ := savedLaunchFixture(t, engine)
			s.ctx = t.Context()
			s.nativeTitles = newNativeTitleSyncer(s)
			read := func(path string) string {
				t.Helper()
				b, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return string(b)
			}
			newHome := t.TempDir()
			rel, err := filepath.Rel(m.NativeHome, m.Transcript)
			if err != nil {
				t.Fatal(err)
			}
			newTranscript := filepath.Join(newHome, rel)
			write(t, newTranscript, read(m.Transcript))
			if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: sid, Transcript: newTranscript}); err != nil {
				t.Fatal(err)
			}
			oldTitleFile, newTitleFile := m.Transcript, newTranscript
			idKey, titleKey := "sessionId", "customTitle"
			if engine == "codex" {
				oldTitleFile = filepath.Join(m.NativeHome, "session_index.jsonl")
				if target, ok := resolveManagedNativeTitleTarget(m, ""); ok {
					t.Fatalf("a foreign rollout alone authorized a rename: %+v", target)
				}
				m.NativeHome = newHome
				newTitleFile = filepath.Join(newHome, "session_index.jsonl")
				idKey, titleKey = "id", "thread_name"
				for _, file := range []string{oldTitleFile, newTitleFile} {
					write(t, file, `{"id":"`+sid+`","thread_name":"same old title"}`+"\n")
				}
			}
			original := read(oldTitleFile)
			const renamed = "New title in bound home"
			m.Title = renamed
			if err := store.Write(m.ID, "manifest.json", m); err != nil {
				t.Fatal(err)
			}
			s.syncManagedNativeTitle(m, "", renamed, 0)
			if got := lastJSONLine(t, newTitleFile); got[idKey] != sid || got[titleKey] != renamed {
				t.Fatalf("new native source did not receive the rename: %+v", got)
			}
			if got := read(oldTitleFile); got != original {
				t.Fatalf("rename changed the original native source: %q", got)
			}
			m.Title = ""
			if err := store.Write(m.ID, "manifest.json", m); err != nil {
				t.Fatal(err)
			}
			s.syncManagedNativeTitle(m, renamed, "", 0)
			if engine == "claude" {
				if got := lastJSONLine(t, newTitleFile); got[idKey] != sid || got[titleKey] != "" {
					t.Fatalf("new Claude source did not receive a clear: %+v", got)
				}
			} else if got := read(newTitleFile); strings.Contains(got, sid) {
				t.Fatalf("new Codex source still holds the cleared title: %q", got)
			}
			if got := read(oldTitleFile); got != original {
				t.Fatalf("clear changed the original native source: %q", got)
			}
			if err := store.WriteFile(m.ID, "binding.json", []byte(`{"session_id":`)); err != nil {
				t.Fatal(err)
			}
			if target, ok := resolveManagedNativeTitleTarget(m, ""); ok {
				t.Fatalf("unreadable binding resolved a native write target: %+v", target)
			}
		})
	}
}

func TestNativeTitleSyncDelayedWatcher(t *testing.T) {
	if isolate(t) {
		return
	}

	t.Run("claude_supersede", func(t *testing.T) {
		e := newEnvWith(t, Timing{LoadEvery: time.Nanosecond, PollEvery: 10 * time.Millisecond})
		e.s.nativeTitles.pollEvery = 25 * time.Millisecond
		e.s.nativeTitles.maxWait = 5 * time.Second

		root := sessionRoot(t, e, "delayed-claude")
		ws := e.workspace(root)
		home := filepath.Join(e.home, ".claude")
		sid := "c1111111-2222-4333-8444-111111111111"
		tr := filepath.Join(home, "projects", providers.ClaudeProjectPath(root), sid+".jsonl")

		m := model.Manifest{
			Version: 1, ID: store.NewID(), WorkspaceID: ws, CWD: root,
			Created: time.Now(), RootSessionID: sid, Transcript: tr, NativeHome: home,
			Profile: model.Profile{Name: "claude", Engine: "claude", Command: "claude"},
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		meta, _ := json.Marshal(agentMeta{Run: m.ID, Profile: "claude", Engine: "claude"})
		if _, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/sh", "-c", "sleep 60"}, Agent: meta}); err != nil {
			t.Fatal(err)
		}

		// Rename twice BEFORE Claude creates its transcript.
		e.api(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": "旧待写入名"}, nil)
		e.api(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": "最终待写入名"}, nil)

		// Transcript must NOT be fabricated before Claude writes it.
		time.Sleep(80 * time.Millisecond)
		if _, err := os.Stat(tr); !os.IsNotExist(err) {
			t.Fatalf("watcher fabricated transcript before Claude created it: err=%v", err)
		}

		// Now Claude writes its first turn; watcher must flush ONLY the latest title.
		write(t, tr, `{"type":"user","sessionId":"`+sid+`","cwd":"`+root+`","message":{"role":"user","content":"first"}}`+"\n")
		eventually(t, "delayed claude title flush", func() bool {
			b, err := os.ReadFile(tr)
			return err == nil && strings.Contains(string(b), `"customTitle":"最终待写入名"`)
		})
		raw, _ := os.ReadFile(tr)
		if strings.Contains(string(raw), "旧待写入名") {
			t.Fatalf("superseded pending title should not be written: %s", string(raw))
		}
	})

	t.Run("claude_clear_cancels", func(t *testing.T) {
		e := newEnvWith(t, Timing{LoadEvery: time.Nanosecond, PollEvery: 10 * time.Millisecond})
		e.s.nativeTitles.pollEvery = 25 * time.Millisecond
		e.s.nativeTitles.maxWait = 5 * time.Second

		root := sessionRoot(t, e, "delayed-cancel")
		ws := e.workspace(root)
		home := filepath.Join(e.home, ".claude")
		sid := "c2222222-2222-4333-8444-222222222222"
		tr := filepath.Join(home, "projects", providers.ClaudeProjectPath(root), sid+".jsonl")

		m := model.Manifest{
			Version: 1, ID: store.NewID(), WorkspaceID: ws, CWD: root,
			Created: time.Now(), RootSessionID: sid, Transcript: tr, NativeHome: home,
			Profile: model.Profile{Name: "claude", Engine: "claude", Command: "claude"},
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		meta, _ := json.Marshal(agentMeta{Run: m.ID, Profile: "claude", Engine: "claude"})
		if _, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/sh", "-c", "sleep 60"}, Agent: meta}); err != nil {
			t.Fatal(err)
		}

		e.api(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": "将被取消的名"}, nil)
		e.api(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": ""}, nil)

		initial := `{"type":"user","sessionId":"` + sid + `","cwd":"` + root + `","message":{"role":"user","content":"first"}}` + "\n"
		write(t, tr, initial)
		time.Sleep(120 * time.Millisecond)
		if got, _ := os.ReadFile(tr); string(got) != initial {
			t.Fatalf("cleared pending title still wrote to transcript: %s", string(got))
		}
	})

	t.Run("codex_delayed_binding", func(t *testing.T) {
		e := newEnvWith(t, Timing{LoadEvery: time.Nanosecond, PollEvery: 10 * time.Millisecond})
		e.s.nativeTitles.pollEvery = 25 * time.Millisecond
		e.s.nativeTitles.maxWait = 5 * time.Second

		root := sessionRoot(t, e, "delayed-codex")
		ws := e.workspace(root)
		home := filepath.Join(e.home, ".codex")
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}

		// Live Codex run before its first turn (no RootSessionID yet).
		m := model.Manifest{
			Version: 1, ID: store.NewID(), WorkspaceID: ws, CWD: root,
			Created: time.Now(), NativeHome: home,
			Profile: model.Profile{Name: "codex", Engine: "codex", Command: "codex"},
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		meta, _ := json.Marshal(agentMeta{Run: m.ID, Profile: "codex", Engine: "codex"})
		if _, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/sh", "-c", "sleep 60"}, Agent: meta}); err != nil {
			t.Fatal(err)
		}

		e.api(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": "Codex 首轮前改名"}, nil)
		idxPath := filepath.Join(home, "session_index.jsonl")
		time.Sleep(80 * time.Millisecond)
		if _, err := os.Stat(idxPath); !os.IsNotExist(err) {
			t.Fatalf("session_index.jsonl should not exist before thread binding")
		}

		// Codex binds its thread ID via binding.json.
		sid := "0199cccc-0000-7000-8000-000000000033"
		if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: sid}); err != nil {
			t.Fatal(err)
		}
		eventually(t, "delayed codex title flush", func() bool {
			b, err := os.ReadFile(idxPath)
			return err == nil && strings.Contains(string(b), `"thread_name":"Codex 首轮前改名"`) && strings.Contains(string(b), sid)
		})
	})
}

func TestNativeTitleSyncUnmanagedTerminalRename(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	bin := filepath.Join(e.home, "bin")

	// --- Unmanaged Codex ---
	codexSID := "01a191b3-fd10-7ea1-8ee9-e6ed61769977"
	rollout := filepath.Join(e.home, ".codex", "sessions", "2026", "12", "01", "rollout-"+codexSID+".jsonl")
	write(t, rollout, strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"` + codexSID + `","cwd":"` + a + `"}}`,
		`{"type":"event_msg","timestamp":"2026-12-01T00:00:01Z","payload":{"type":"token_count","info":{"last_token_usage":{"total_tokens":40200},"model_context_window":200000}}}`,
	}, "\n")+"\n")
	codexIdx := filepath.Join(e.home, ".codex", "session_index.jsonl")
	otherCodex := `{"id":"01a191b3-fd10-7ea1-8ee9-e6ed61769900","thread_name":"保留的其他手动 Codex","updated_at":"2026-12-01T00:00:00Z"}`
	write(t, codexIdx, otherCodex+"\n"+`{"id":"`+codexSID+`","thread_name":"初始手动 Codex"}`+"\n")
	writeExec(t, filepath.Join(bin, "codex"), "#!/bin/sh\nexec 3>>\"$HOME/.codex/sessions/2026/12/01/rollout-$1.jsonl\"\nwhile :; do sleep 1; done\n")

	var codexTerm terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": a}, &codexTerm)
	e.api(http.MethodPost, "/api/terminals/"+codexTerm.ID+"/input", map[string]any{
		"data": filepath.Join(bin, "codex") + " " + codexSID + "\n",
	}, nil)
	waitUnmanaged(t, e, codexTerm.ID, func(u *terminalUnmanaged) bool {
		return u.Engine == "codex" && u.Session != nil && u.Session.ID == codexSID
	})

	e.api(http.MethodPut, "/api/terminals/"+codexTerm.ID, map[string]any{"title": "手动 Codex 新名"}, nil)
	rec := lastJSONLine(t, codexIdx)
	if rec["id"] != codexSID || rec["thread_name"] != "手动 Codex 新名" {
		t.Fatalf("unmanaged codex rename did not sync to session_index.jsonl: %+v", rec)
	}
	e.api(http.MethodPut, "/api/terminals/"+codexTerm.ID, map[string]any{"title": ""}, nil)
	rawIdx, err := os.ReadFile(codexIdx)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawIdx), codexSID) {
		t.Fatalf("unmanaged codex clear left session %s in session_index.jsonl: %s", codexSID, string(rawIdx))
	}
	if !strings.Contains(string(rawIdx), otherCodex+"\n") {
		t.Fatalf("unmanaged codex clear did not preserve other session: %s", string(rawIdx))
	}

	// --- Unmanaged Claude ---
	claudeSID := "d1111111-2222-4333-8444-888888888888"
	claudeTr := writeClaudeSession(t, e.home, a, claudeSID, "手敲 claude 问题", "初始手动 Claude")
	writeExec(t, filepath.Join(bin, "claude"), "#!/bin/sh\nexec 3>>\""+claudeTr+"\"\nwhile :; do sleep 1; done\n")

	var claudeTerm terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": a}, &claudeTerm)
	e.api(http.MethodPost, "/api/terminals/"+claudeTerm.ID+"/input", map[string]any{
		"data": filepath.Join(bin, "claude") + "\n",
	}, nil)
	waitUnmanaged(t, e, claudeTerm.ID, func(u *terminalUnmanaged) bool {
		return u.Engine == "claude" && u.Session != nil && u.Session.ID == claudeSID
	})

	e.api(http.MethodPut, "/api/terminals/"+claudeTerm.ID, map[string]any{"title": "手动 Claude 新名"}, nil)
	rec = lastJSONLine(t, claudeTr)
	if rec["type"] != "custom-title" || rec["customTitle"] != "手动 Claude 新名" || rec["sessionId"] != claudeSID {
		t.Fatalf("unmanaged claude rename did not sync to transcript: %+v", rec)
	}
	e.api(http.MethodPut, "/api/terminals/"+claudeTerm.ID, map[string]any{"title": ""}, nil)
	rec = lastJSONLine(t, claudeTr)
	if rec["type"] != "custom-title" || rec["customTitle"] != "" || rec["sessionId"] != claudeSID {
		t.Fatalf("unmanaged claude clear did not clear transcript: %+v", rec)
	}
}

func assertNativeTitleSyncerClean(t *testing.T, n *nativeTitleSyncer, runID string) {
	t.Helper()
	eventually(t, "nativeTitleSyncer cleanup", func() bool {
		n.mu.Lock()
		defer n.mu.Unlock()
		return n.pending[runID] == nil && !n.watching[runID] && n.active[runID] == 0 && n.latestGen[runID] == 0 && len(n.pendingPrev[runID]) == 0
	})
}

func TestNativeTitleSyncOutOfOrderRapidABClearAndHerdrCancel(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Nanosecond, PollEvery: 10 * time.Millisecond})
	e.s.nativeTitles.pollEvery = 25 * time.Millisecond
	e.s.nativeTitles.maxWait = 5 * time.Second
	root := sessionRoot(t, e, "race-sync")
	ws := e.workspace(root)
	home := filepath.Join(e.home, ".claude")

	// 1. Out-of-order syncManaged calls after sequential renames R1("Title A") -> R2("Title B") (T03).
	sid1 := "e1111111-2222-4333-8444-111111111111"
	tr1 := writeClaudeSession(t, e.home, root, sid1, "p1", "自动1")
	m1 := model.Manifest{
		Version: 1, ID: store.NewID(), WorkspaceID: ws, CWD: root,
		Created: time.Now(), RootSessionID: sid1, Transcript: tr1, NativeHome: home,
		Profile: model.Profile{Name: "claude", Engine: "claude", Command: "claude"},
	}
	if err := store.Create(m1); err != nil {
		t.Fatal(err)
	}
	mA, oldA, genA, err := e.s.agents.rename(m1.ID, "Title A", true)
	if err != nil {
		t.Fatal(err)
	}
	mB, oldB, genB, err := e.s.agents.rename(m1.ID, "Title B", true)
	if err != nil {
		t.Fatal(err)
	}
	// Deliver R2 before R1: R1 must be ignored as superseded.
	e.s.syncManagedNativeTitle(mB, oldB, "Title B", genB)
	e.s.syncManagedNativeTitle(mA, oldA, "Title A", genA)
	rec := lastJSONLine(t, tr1)
	if rec["customTitle"] != "Title B" {
		t.Fatalf("out-of-order rename overwrote Title B with %+v", rec)
	}
	assertNativeTitleSyncerClean(t, e.s.nativeTitles, m1.ID)

	// 2. Rapid A -> B -> "" where B is superseded on runLocks while A is writing (T15 + T08/T24).
	sid2 := "e2222222-2222-4333-8444-222222222222"
	tr2 := writeClaudeSession(t, e.home, root, sid2, "p2", "自动2")
	m2 := model.Manifest{
		Version: 1, ID: store.NewID(), WorkspaceID: ws, CWD: root,
		Created: time.Now(), RootSessionID: sid2, Transcript: tr2, NativeHome: home,
		Profile: model.Profile{Name: "claude", Engine: "claude", Command: "claude"},
	}
	if err := store.Create(m2); err != nil {
		t.Fatal(err)
	}
	e.api(http.MethodPut, "/api/agents/"+m2.ID, map[string]any{"title": "Title A"}, nil)
	if got := lastJSONLine(t, tr2)["customTitle"]; got != "Title A" {
		t.Fatalf("expected Title A on disk, got %v", got)
	}
	// Hold runLocks so B and "" queue behind it and B is superseded before writing.
	unlock := e.s.nativeTitles.runLocks.lock(m2.ID)
	mB2, oldB2, genB2, err := e.s.agents.rename(m2.ID, "Title B", true)
	if err != nil {
		unlock()
		t.Fatal(err)
	}
	mC2, oldC2, genC2, err := e.s.agents.rename(m2.ID, "", true)
	if err != nil {
		unlock()
		t.Fatal(err)
	}
	doneB := make(chan struct{})
	doneC := make(chan struct{})
	go func() { e.s.syncManagedNativeTitle(mB2, oldB2, "Title B", genB2); close(doneB) }()
	go func() { e.s.syncManagedNativeTitle(mC2, oldC2, "", genC2); close(doneC) }()
	time.Sleep(30 * time.Millisecond)
	unlock()
	<-doneB
	<-doneC
	rec = lastJSONLine(t, tr2)
	if rec["type"] != "custom-title" || rec["customTitle"] != "" {
		t.Fatalf("rapid A -> B -> \"\" left stale title on disk: %+v", rec)
	}
	assertNativeTitleSyncerClean(t, e.s.nativeTitles, m2.ID)

	// 3. Herdr inbound rename cancels an active watchRun without writing stale ArgoDraft (T03 + T19 + T08/T24).
	sid3 := "e3333333-2222-4333-8444-333333333333"
	tr3 := filepath.Join(home, "projects", providers.ClaudeProjectPath(root), sid3+".jsonl")
	m3 := model.Manifest{
		Version: 1, ID: store.NewID(), WorkspaceID: ws, CWD: root,
		Created: time.Now(), RootSessionID: sid3, Transcript: tr3, NativeHome: home,
		Profile: model.Profile{Name: "claude", Engine: "claude", Command: "claude"},
	}
	if err := store.Create(m3); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(agentMeta{Run: m3.ID, Profile: "claude", Engine: "claude"})
	info, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/sh", "-c", "sleep 60"}, Agent: meta})
	if err != nil {
		t.Fatal(err)
	}
	e.api(http.MethodPut, "/api/agents/"+m3.ID, map[string]any{"title": "ArgoDraft"}, nil)
	e.s.applyHerdrAppTitleEvent(ptyd.Event{Type: "title", ID: info.ID, Title: "PersonaName"})
	initial := `{"type":"user","sessionId":"` + sid3 + `","cwd":"` + root + `","message":{"role":"user","content":"first"}}` + "\n"
	write(t, tr3, initial)
	assertNativeTitleSyncerClean(t, e.s.nativeTitles, m3.ID)
	time.Sleep(80 * time.Millisecond)
	if got, _ := os.ReadFile(tr3); string(got) != initial {
		t.Fatalf("cancelled watchRun wrote stale title after Herdr rename: %s", string(got))
	}
}

func TestNativeTitleSyncMidWriteRetry(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Nanosecond, PollEvery: 10 * time.Millisecond})
	e.s.nativeTitles.pollEvery = 30 * time.Millisecond
	e.s.nativeTitles.maxWait = 5 * time.Second
	root := sessionRoot(t, e, "midwrite-retry")
	ws := e.workspace(root)
	home := filepath.Join(e.home, ".claude")
	sid := "e4444444-2222-4333-8444-444444444444"
	tr := filepath.Join(home, "projects", providers.ClaudeProjectPath(root), sid+".jsonl")

	// Recent partial line (no trailing '\n') triggers ErrNativeTranscriptMidWrite on initial attempt.
	partial := `{"type":"user","sessionId":"` + sid + `","cwd":"` + root + `","message":{"role":"user","content":"streaming"}}`
	write(t, tr, partial)
	m := model.Manifest{
		Version: 1, ID: store.NewID(), WorkspaceID: ws, CWD: root,
		Created: time.Now(), RootSessionID: sid, Transcript: tr, NativeHome: home,
		Profile: model.Profile{Name: "claude", Engine: "claude", Command: "claude"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	// Rename while mid-write (even without a live PTY, T05/T14/T20 allow mid-write retry).
	e.api(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": "写完后重试"}, nil)

	// CLI finishes the line with '\n'.
	f, err := os.OpenFile(tr, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("\n")
	f.Close()

	eventually(t, "mid-write rename retry", func() bool {
		b, err := os.ReadFile(tr)
		return err == nil && strings.Contains(string(b), `"customTitle":"写完后重试"`)
	})

	// Now simulate a recent partial line before a CLEAR request (T05/T14/T20).
	f, err = os.OpenFile(tr, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"assistant","sessionId":"` + sid + `"}`)
	f.Close()

	e.api(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": ""}, nil)

	f, err = os.OpenFile(tr, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("\n")
	f.Close()

	eventually(t, "mid-write clear retry", func() bool {
		b, err := os.ReadFile(tr)
		return err == nil && strings.Contains(string(b), `"customTitle":""`)
	})
	assertNativeTitleSyncerClean(t, e.s.nativeTitles, m.ID)
}

func TestNativeTitleSyncFrozenExitedRunClear(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Nanosecond, PollEvery: 10 * time.Millisecond})
	root := sessionRoot(t, e, "frozen-exited")
	ws := e.workspace(root)
	home := filepath.Join(e.home, ".claude")
	sid := "e5555555-2222-4333-8444-555555555555"
	tr := writeClaudeSession(t, e.home, root, sid, "首条提问", "自动标题")
	exited := time.Now().Add(-30 * time.Second)
	m := model.Manifest{
		Version: 1, ID: store.NewID(), WorkspaceID: ws, CWD: root, LaunchID: "L1",
		Created: exited.Add(-time.Minute), RootSessionID: sid, Transcript: tr, NativeHome: home,
		Profile: model.Profile{Name: "claude", Engine: "claude", Command: "claude"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: "L1", Started: exited.Add(-time.Minute), Exited: &exited}); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(agentMeta{Run: m.ID, Launch: "L1", Profile: "claude", Engine: "claude"})
	if _, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/sh", "-c", "exit 0"}, Agent: meta}); err != nil {
		t.Fatal(err)
	}

	// Rename, then load GET /api/agents/{run} so the Loader freezes with Title=="临时名".
	e.api(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": "临时名"}, nil)
	var before teamView
	e.api(http.MethodGet, "/api/agents/"+m.ID, nil, &before)
	if before.Title != "临时名" {
		t.Fatalf("frozen before clear title = %q, want 临时名", before.Title)
	}

	// Clear manual title: frozen Loader must reflect Argo's clear and restore ai-title (T09).
	e.api(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": ""}, nil)
	var after teamView
	e.api(http.MethodGet, "/api/agents/"+m.ID, nil, &after)
	if after.Title != "自动标题" {
		t.Fatalf("frozen after clear title = %q, want 自动标题", after.Title)
	}
}

func TestNativeTitleSyncLivenessRestartAndDeadRun(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Nanosecond, PollEvery: 10 * time.Millisecond})
	e.s.nativeTitles.pollEvery = 25 * time.Millisecond
	e.s.nativeTitles.maxWait = 5 * time.Second
	root := sessionRoot(t, e, "liveness")
	ws := e.workspace(root)
	home := filepath.Join(e.home, ".claude")

	// 1. Dead/never-started Claude run with pre-assigned RootSessionID must NOT leak a 5-min watcher (T17).
	sidDead := "e6666666-2222-4333-8444-666666666661"
	trDead := filepath.Join(home, "projects", providers.ClaudeProjectPath(root), sidDead+".jsonl")
	mDead := model.Manifest{
		Version: 1, ID: store.NewID(), WorkspaceID: ws, CWD: root, LaunchID: "L1",
		Created: time.Now(), RootSessionID: sidDead, Transcript: trDead, NativeHome: home,
		Profile: model.Profile{Name: "claude", Engine: "claude", Command: "claude"},
	}
	if err := store.Create(mDead); err != nil {
		t.Fatal(err)
	}
	e.api(http.MethodPut, "/api/agents/"+mDead.ID, map[string]any{"title": "死进程改名"}, nil)
	assertNativeTitleSyncerClean(t, e.s.nativeTitles, mDead.ID)

	// 2. Restarted/reopened run (new LaunchID L2, runtime.json still has L1 Exited) must NOT falsely exit (T17).
	sidRestart := "e6666666-2222-4333-8444-666666666662"
	trRestart := filepath.Join(home, "projects", providers.ClaudeProjectPath(root), sidRestart+".jsonl")
	exited := time.Now().Add(-10 * time.Second)
	mRestart := model.Manifest{
		Version: 1, ID: store.NewID(), WorkspaceID: ws, CWD: root, LaunchID: "L2",
		Created: time.Now(), RootSessionID: sidRestart, Transcript: trRestart, NativeHome: home,
		Profile: model.Profile{Name: "claude", Engine: "claude", Command: "claude"},
	}
	if err := store.Create(mRestart); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(mRestart.ID, "runtime.json", model.Runtime{LaunchID: "L1", Started: exited.Add(-time.Minute), Exited: &exited}); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(agentMeta{Run: mRestart.ID, Launch: "L2", Profile: "claude", Engine: "claude"})
	if _, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/sh", "-c", "sleep 60"}, Agent: meta}); err != nil {
		t.Fatal(err)
	}
	if managedRunExited(mRestart) {
		t.Fatalf("managedRunExited returned true for new launch L2 when runtime.json belongs to L1")
	}
	e.api(http.MethodPut, "/api/agents/"+mRestart.ID, map[string]any{"title": "重启后待写入"}, nil)
	write(t, trRestart, `{"type":"user","sessionId":"`+sidRestart+`","cwd":"`+root+`","message":{"role":"user","content":"restarted"}}`+"\n")
	eventually(t, "restarted run delayed flush", func() bool {
		b, err := os.ReadFile(trRestart)
		return err == nil && strings.Contains(string(b), `"customTitle":"重启后待写入"`)
	})
	assertNativeTitleSyncerClean(t, e.s.nativeTitles, mRestart.ID)
}

func TestNativeTitleSyncCorruptBindingFailsClosed(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Nanosecond, PollEvery: 10 * time.Millisecond})
	root := sessionRoot(t, e, "corrupt-binding")
	ws := e.workspace(root)
	home := filepath.Join(e.home, ".claude")
	sidA := "e7777777-2222-4333-8444-777777777771"
	trA := writeClaudeSession(t, e.home, root, sidA, "old session A", "会话 A")
	beforeA, err := os.ReadFile(trA)
	if err != nil {
		t.Fatal(err)
	}
	m := model.Manifest{
		Version: 1, ID: store.NewID(), WorkspaceID: ws, CWD: root,
		Created: time.Now(), RootSessionID: sidA, Transcript: trA, NativeHome: home,
		Profile: model.Profile{Name: "claude", Engine: "claude", Command: "claude"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	dir, err := store.Dir(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "binding.json"), []byte(`{"session_id":`), 0o600); err != nil {
		t.Fatal(err)
	}
	e.api(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": "不该写旧会话"}, nil)
	afterA, err := os.ReadFile(trA)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterA) != string(beforeA) {
		t.Fatalf("corrupt binding.json fell back to pre-/clear RootSessionID transcript: %s", string(afterA))
	}
}

func TestNativeTitleSyncResumeExplicitTitleAndAdoptPinned(t *testing.T) {
	if isolate(t) {
		return
	}
	// 1. Resume with explicit Title: &"" clears native title; explicit Title: &"新标题" updates it (T16).
	e := newEnvWith(t, Timing{LoadEvery: time.Nanosecond, PollEvery: 10 * time.Millisecond})
	fakeAgent(t, e)
	root := sessionRoot(t, e, "resume-title")
	ws := e.workspace(root)
	home := filepath.Join(e.home, ".claude")
	sid := "e8888888-2222-4333-8444-888888888881"
	tr := writeClaudeSession(t, e.home, root, sid, "最初提问", "自动标题")

	exited := time.Now().Add(-30 * time.Second)
	oldM := model.Manifest{
		Version: 1, ID: store.NewID(), WorkspaceID: ws, CWD: root, LaunchID: "L1",
		Created: exited.Add(-time.Minute), RootSessionID: sid, Transcript: tr, NativeHome: home,
		Profile: model.Profile{Name: "Fake CC", Engine: "claude", Command: "claude"},
	}
	if err := store.Create(oldM); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(oldM.ID, "runtime.json", model.Runtime{LaunchID: "L1", Started: exited.Add(-time.Minute), Exited: &exited}); err != nil {
		t.Fatal(err)
	}
	// Rename old run so both manifest.Title and native transcript hold "旧手动名".
	e.api(http.MethodPut, "/api/agents/"+oldM.ID, map[string]any{"title": "旧手动名"}, nil)
	if got := lastJSONLine(t, tr)["customTitle"]; got != "旧手动名" {
		t.Fatalf("setup native title = %v", got)
	}

	// Resume with explicit empty title: clears native custom-title instead of resurrecting "旧手动名".
	var resumed terminalView
	e.api(http.MethodPost, "/api/sessions/"+sid+"/resume", map[string]any{
		"ws": ws, "engine": "claude", "profile": "Fake CC", "title": "", "awaitViewer": true,
	}, &resumed)
	rec := lastJSONLine(t, tr)
	if rec["type"] != "custom-title" || rec["customTitle"] != "" {
		t.Fatalf("resume with title=\"\" did not clear native title: %+v", rec)
	}
	// Close resumed terminal so we can resume again with an explicit new title.
	e.api(http.MethodDelete, "/api/terminals/"+resumed.ID, nil, nil)
	var resumed2 terminalView
	e.api(http.MethodPost, "/api/sessions/"+sid+"/resume", map[string]any{
		"ws": ws, "engine": "claude", "profile": "Fake CC", "title": "恢复新标题", "awaitViewer": true,
	}, &resumed2)
	rec = lastJSONLine(t, tr)
	if rec["type"] != "custom-title" || rec["customTitle"] != "恢复新标题" {
		t.Fatalf("resume with explicit new title did not sync native title: %+v", rec)
	}
	e.api(http.MethodDelete, "/api/terminals/"+resumed2.ID, nil, nil)
}

func TestNativeTitleSyncAdoptPinnedTitle(t *testing.T) {
	if isolate(t) {
		return
	}
	// adoptTerminal preserves pinned unmanaged title in adopted manifest.Title (T16).
	rig := newHandRig(t, fastTiming())
	termID, _ := rig.start(" --resume " + rig.id)
	rig.e.api(http.MethodPut, "/api/terminals/"+termID, map[string]any{"title": "转托管保留名"}, nil)
	var adopted adoptView
	rig.e.api(http.MethodPost, "/api/terminals/"+termID+"/adopt", map[string]any{"awaitViewer": true}, &adopted)
	if adopted.Agent == nil || adopted.Agent.Run == "" {
		t.Fatalf("adopt did not return managed agent: %+v", adopted)
	}
	am, err := store.Manifest(adopted.Agent.Run)
	if err != nil {
		t.Fatal(err)
	}
	if am.Title != "转托管保留名" {
		t.Fatalf("adopted manifest.Title = %q, want 转托管保留名", am.Title)
	}
}

func TestNativeTitleSyncUnmanagedFreshBindingAndNormalization(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	bin := filepath.Join(e.home, "bin")

	sidA := "01a191b3-fd10-7ea1-8ee9-e6ed61769911"
	sidB := "01a191b3-fd10-7ea1-8ee9-e6ed61769922"
	rolloutA := filepath.Join(e.home, ".codex", "sessions", "2026", "12", "01", "rollout-"+sidA+".jsonl")
	rolloutB := filepath.Join(e.home, ".codex", "sessions", "2026", "12", "01", "rollout-"+sidB+".jsonl")
	for _, pair := range [][2]string{{sidA, rolloutA}, {sidB, rolloutB}} {
		write(t, pair[1], `{"type":"session_meta","payload":{"id":"`+pair[0]+`","cwd":"`+a+`"}}`+"\n")
	}
	codexIdx := filepath.Join(e.home, ".codex", "session_index.jsonl")
	writeExec(t, filepath.Join(bin, "codex"), "#!/bin/sh\nexec 3>>\"$HOME/.codex/sessions/2026/12/01/rollout-$1.jsonl\"\nwhile :; do sleep 1; done\n")

	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": a}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data": filepath.Join(bin, "codex") + " " + sidB + "\n",
	}, nil)
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool {
		return u.Engine == "codex" && u.Session != nil && u.Session.ID == sidB
	})

	// Poison the 5-second manualSession cache with stale sidA under current InputAt (T18).
	info, err := e.s.PTY.Get(term.ID)
	if err != nil {
		t.Fatal(err)
	}
	procs := providers.ForegroundProcesses(info.PID)
	ownerPID, ownerStart := 0, ""
	for _, p := range procs {
		if eng, _ := providers.UnmanagedProcessEngine([]providers.ForegroundProcess{p}); eng == "codex" {
			ownerPID, ownerStart = p.PID, p.Start
			break
		}
	}
	e.s.terminalObservations.noteManualSessionAt(info, "codex", ownerPID, ownerStart, providers.ManualSession{
		Engine: "codex", ID: sidA, Transcript: rolloutA, CWD: a, PID: ownerPID, ProcessStart: ownerStart,
	}, time.Now())

	// Rename with embedded newline: must bypass stale cache (write sidB, NOT sidA) AND normalize "a\nb" -> "a b" (T18 + T22).
	var renamed terminalView
	e.api(http.MethodPut, "/api/terminals/"+term.ID, map[string]any{"title": "a\nb"}, &renamed)
	if renamed.Title != "a b" || !renamed.Pinned {
		t.Fatalf("unmanaged normalized PTY title = (%q, pinned=%v), want (\"a b\", true)", renamed.Title, renamed.Pinned)
	}
	rawIdx, err := os.ReadFile(codexIdx)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawIdx), sidA) {
		t.Fatalf("unmanaged rename used stale 5s cache and wrote to old session A: %s", string(rawIdx))
	}
	rec := lastJSONLine(t, codexIdx)
	if rec["id"] != sidB || rec["thread_name"] != "a b" {
		t.Fatalf("unmanaged rename did not write normalized title to active session B: %+v", rec)
	}

	// Whitespace-only title clears BOTH PTY pin and native index (T22).
	var cleared terminalView
	e.api(http.MethodPut, "/api/terminals/"+term.ID, map[string]any{"title": "   "}, &cleared)
	if cleared.Pinned {
		t.Fatalf("whitespace-only rename left PTY pinned: %+v", cleared)
	}
	rawIdx, err = os.ReadFile(codexIdx)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawIdx), sidB) {
		t.Fatalf("whitespace-only rename did not clear native codex title: %s", string(rawIdx))
	}
}

func TestRenameTerminalRejectsStaleLaunchAndCrossWorkspace(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Nanosecond, PollEvery: 10 * time.Millisecond})
	rootA, rootB := e.repos()
	ws1, ws2 := e.workspace(rootA), e.workspace(rootB)

	sid := "f1111111-2222-4333-8444-555555555555"
	tr := writeClaudeSession(t, e.home, rootB, sid, "initial prompt", "自动标题")
	beforeNative, err := os.ReadFile(tr)
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(e.home, ".claude")
	m := model.Manifest{
		Version: 1, ID: store.NewID(), WorkspaceID: ws2, LaunchID: "launch-current",
		CWD: rootB, Created: time.Now(), Title: "Original",
		RootSessionID: sid, Transcript: tr, NativeHome: home,
		Profile: model.Profile{Name: "claude", Engine: "claude", Command: "claude"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}

	staleMeta, _ := json.Marshal(agentMeta{Run: m.ID, Launch: "launch-old", Profile: "claude", Engine: "claude"})
	staleTerm, err := e.s.PTY.Create(ptyd.CreateSpec{
		WS: ws2, CWD: rootB, Command: []string{"/bin/sh", "-c", "sleep 60"}, Agent: staleMeta, Title: "stale-term",
	})
	if err != nil {
		t.Fatal(err)
	}
	crossWSMeta, _ := json.Marshal(agentMeta{Run: m.ID, Launch: "launch-current", Profile: "claude", Engine: "claude"})
	crossWSTerm, err := e.s.PTY.Create(ptyd.CreateSpec{
		WS: ws1, CWD: rootA, Command: []string{"/bin/sh", "-c", "sleep 60"}, Agent: crossWSMeta, Title: "ws1-term",
	})
	if err != nil {
		t.Fatal(err)
	}
	curMeta, _ := json.Marshal(agentMeta{Run: m.ID, Launch: "launch-current", Profile: "claude", Engine: "claude"})
	curTerm, err := e.s.PTY.Create(ptyd.CreateSpec{
		WS: ws2, CWD: rootB, Command: []string{"/bin/sh", "-c", "sleep 60"}, Agent: curMeta, Title: "cur-term",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Stale launch in same workspace must be rejected with 404.
	if resp := e.do(http.MethodPut, "/api/terminals/"+staleTerm.ID, map[string]any{"title": "hijack-launch"}, bearer); resp.Code != http.StatusNotFound {
		t.Fatalf("stale-launch PUT /api/terminals = %d %s, want 404", resp.Code, resp.Body.String())
	}
	// Terminal in ws1 pointing at a run whose manifest is now in ws2 must be rejected with 404,
	// both over HTTP and from a ws1-scoped argo-cli caller.
	if resp := e.do(http.MethodPut, "/api/terminals/"+crossWSTerm.ID, map[string]any{"title": "hijack-ws"}, bearer); resp.Code != http.StatusNotFound {
		t.Fatalf("cross-workspace PUT /api/terminals = %d %s, want 404", resp.Code, resp.Body.String())
	}
	cliResp := agentCLI(t, e, cliCaller{Terminal: crossWSTerm.ID, Workspace: ws1, Agent: true}, http.MethodPut, "/api/terminals/"+crossWSTerm.ID, map[string]any{"title": "cli-hijack"})
	if cliResp.Status != http.StatusNotFound {
		t.Fatalf("ws1-scoped CLI PUT /api/terminals = %d %s, want 404", cliResp.Status, cliResp.Body)
	}

	gotM, err := store.Manifest(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotM.Title != "Original" {
		t.Fatalf("manifest title mutated by rejected rename: got %q, want Original", gotM.Title)
	}
	afterNative, err := os.ReadFile(tr)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterNative) != string(beforeNative) {
		t.Fatalf("native transcript mutated by rejected rename")
	}
	if info, err := e.s.PTY.Get(staleTerm.ID); err != nil || info.Title != "stale-term" {
		t.Fatalf("stale terminal title mutated: %+v, err=%v", info, err)
	}
	if info, err := e.s.PTY.Get(crossWSTerm.ID); err != nil || info.Title != "ws1-term" {
		t.Fatalf("cross-ws terminal title mutated: %+v, err=%v", info, err)
	}

	// Current launch in current workspace succeeds and syncs native title.
	var renamed terminalView
	e.api(http.MethodPut, "/api/terminals/"+curTerm.ID, map[string]any{"title": "Valid Rename"}, &renamed)
	if renamed.Title != "Valid Rename" || !renamed.Pinned {
		t.Fatalf("valid rename view = %+v", renamed)
	}
	gotM, err = store.Manifest(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotM.Title != "Valid Rename" {
		t.Fatalf("valid rename manifest title = %q, want Valid Rename", gotM.Title)
	}
	rec := lastJSONLine(t, tr)
	if rec["type"] != "custom-title" || rec["customTitle"] != "Valid Rename" {
		t.Fatalf("valid rename native record = %+v", rec)
	}
}

func TestHerdrAppPlainShellTitleRacesAttachAgent(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Nanosecond, PollEvery: 10 * time.Millisecond})
	e.s.nativeTitles.pollEvery = 20 * time.Millisecond
	e.s.nativeTitles.maxWait = 5 * time.Second
	root := sessionRoot(t, e, "shell-attach-race")
	ws := e.workspace(root)
	home := filepath.Join(e.home, ".claude")
	sid := "f2222222-2222-4333-8444-555555555555"
	tr := filepath.Join(home, "projects", providers.ClaudeProjectPath(root), sid+".jsonl")

	m := model.Manifest{
		Version: 1, ID: store.NewID(), WorkspaceID: ws, LaunchID: "launch-attached",
		CWD: root, Created: time.Now(), RootSessionID: sid, Transcript: tr, NativeHome: home,
		Profile: model.Profile{Name: "claude", Engine: "claude", Command: "claude"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(agentMeta{Run: m.ID, Launch: m.LaunchID, Profile: "claude", Engine: "claude"})
	attachedTerm, err := e.s.PTY.Create(ptyd.CreateSpec{
		WS: ws, CWD: root, Command: []string{"/bin/sh", "-c", "sleep 60"}, Agent: meta,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Arm a pending watchRun native title sync before the transcript exists.
	e.api(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": "ArgoDraft"}, nil)

	// A doc title published when the terminal was still a plain shell carries
	// the explicit non-agent sentinel "{}". When applied after an in-place
	// AttachAgent, it must NOT rename the Agent or cancel its native sync.
	e.s.applyHerdrAppTitleEvent(ptyd.Event{
		Type:   "title",
		ID:     attachedTerm.ID,
		Title:  "Stale Shell Title",
		Source: "herdr-app",
		Agent:  json.RawMessage("{}"),
	})

	gotM, err := store.Manifest(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotM.Title != "ArgoDraft" {
		t.Fatalf("plain-shell doc title overwrote newly attached agent manifest: got %q, want ArgoDraft", gotM.Title)
	}

	// Writing the transcript now must still receive the uncancelled ArgoDraft native title.
	initial := `{"type":"user","sessionId":"` + sid + `","cwd":"` + root + `","message":{"role":"user","content":"first"}}` + "\n"
	write(t, tr, initial)
	deadline := time.Now().Add(3 * time.Second)
	for {
		if b, err := os.ReadFile(tr); err == nil && strings.Contains(string(b), "ArgoDraft") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("plain-shell doc title cancelled pending watchRun native title sync")
		}
		time.Sleep(20 * time.Millisecond)
	}
	assertNativeTitleSyncerClean(t, e.s.nativeTitles, m.ID)

	// When the terminal is still a plain shell, the non-agent sentinel "{}"
	// must allow publishing the plain-shell title event.
	shellTerm, err := e.s.PTY.Create(ptyd.CreateSpec{
		WS: ws, CWD: root, Command: []string{"/bin/sh", "-c", "sleep 60"}, Title: "Shell Tab",
	})
	if err != nil {
		t.Fatal(err)
	}
	sub, stop := e.s.agents.subscribeFor(ws, agentFeedEvents)
	defer stop()
	e.s.applyHerdrAppTitleEvent(ptyd.Event{
		Type:   "title",
		ID:     shellTerm.ID,
		Title:  "Shell Tab",
		Source: "herdr-app",
		Agent:  json.RawMessage("{}"),
	})
	select {
	case ev := <-sub.C:
		if ev.Terminal != shellTerm.ID || ev.Title != "Shell Tab" {
			t.Fatalf("plain-shell title event = %+v, want terminal=%s title=Shell Tab", ev, shellTerm.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("plain-shell doc title with non-agent sentinel did not publish agentEvent")
	}
}

// TestNativeTitleSyncDeadManagedCodexRunWithStaleRuntime covers an ended
// managed Codex run whose wrapper runtime was never marked exited (crash/PID
// reuse): the saved verified binding must still be used for native title sync.
func TestNativeTitleSyncDeadManagedCodexRunWithStaleRuntime(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Nanosecond, PollEvery: 10 * time.Millisecond})
	root := sessionRoot(t, e, "dead-managed-codex")
	ws := e.workspace(root)
	home := filepath.Join(e.home, ".codex")
	sid := "e9999999-2222-4333-8444-999999999991"
	rollout := filepath.Join(home, "sessions", "2026", "12", "01", "rollout-"+sid+".jsonl")
	write(t, rollout, `{"type":"session_meta","payload":{"id":"`+sid+`","cwd":"`+root+`"}}`+"\n")
	indexPath := filepath.Join(home, "session_index.jsonl")

	m := model.Manifest{
		Version: 1, ID: store.NewID(), WorkspaceID: ws, CWD: root, LaunchID: "L1",
		Created: time.Now().Add(-time.Minute), RootSessionID: sid, Transcript: rollout, NativeHome: home,
		Profile: model.Profile{Name: "codex", Engine: "codex", Command: "codex"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: sid, Transcript: rollout}); err != nil {
		t.Fatal(err)
	}
	// The launch wrapper is gone even though runtime.json lacks Exited.
	if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: "L1", PID: os.Getpid(), ProcessStart: "not-this-process", Started: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}

	e.api(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": "死托管 Codex 名"}, nil)
	rec := lastJSONLine(t, indexPath)
	if rec["id"] != sid || rec["thread_name"] != "死托管 Codex 名" {
		t.Fatalf("dead managed codex rename did not sync session_index.jsonl: %+v", rec)
	}
	assertNativeTitleSyncerClean(t, e.s.nativeTitles, m.ID)

	e.api(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": ""}, nil)
	raw, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), sid) {
		t.Fatalf("dead managed codex clear left session %s in session_index.jsonl: %s", sid, string(raw))
	}
	assertNativeTitleSyncerClean(t, e.s.nativeTitles, m.ID)
}

// TestNativeTitleSyncExitedUnmanagedTerminalRename verifies that renaming or
// clearing an exited manual CLI tab still updates its native title record
// using the preserved proven binding.
func TestNativeTitleSyncExitedUnmanagedTerminalRename(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	bin := filepath.Join(e.home, "bin")

	waitDead := func(id string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			info, err := e.s.PTY.Get(id)
			if err == nil && !info.Alive {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("terminal %s did not exit: info=%+v err=%v", id, info, err)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}

	// --- Unmanaged Codex ---
	codexSID := "01a191b3-fd10-7ea1-8ee9-e6ed61769988"
	rollout := filepath.Join(e.home, ".codex", "sessions", "2026", "12", "01", "rollout-"+codexSID+".jsonl")
	write(t, rollout, `{"type":"session_meta","payload":{"id":"`+codexSID+`","cwd":"`+a+`"}}`+"\n")
	codexIdx := filepath.Join(e.home, ".codex", "session_index.jsonl")
	write(t, codexIdx, `{"id":"`+codexSID+`","thread_name":"初始手动 Codex","updated_at":"2026-12-01T00:00:00Z"}`+"\n")
	codexExit := filepath.Join(e.home, "exit-codex")
	writeExec(t, filepath.Join(bin, "codex"), "#!/bin/sh\nexec 3>>\"$HOME/.codex/sessions/2026/12/01/rollout-$1.jsonl\"\nwhile [ ! -f \""+codexExit+"\" ]; do sleep 0.05; done\n")

	var codexTerm terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": a}, &codexTerm)
	e.api(http.MethodPost, "/api/terminals/"+codexTerm.ID+"/input", map[string]any{
		"data": filepath.Join(bin, "codex") + " " + codexSID + "\n",
	}, nil)
	waitUnmanaged(t, e, codexTerm.ID, func(u *terminalUnmanaged) bool {
		return u.Engine == "codex" && u.Session != nil && u.Session.ID == codexSID
	})
	write(t, codexExit, "")
	waitNotUnmanaged(t, e, codexTerm.ID)

	// The manual Codex exited while its shell is still open: rename must
	// still sync the preserved native binding.
	e.api(http.MethodPut, "/api/terminals/"+codexTerm.ID, map[string]any{"title": "退出后 Codex 新名"}, nil)
	rec := lastJSONLine(t, codexIdx)
	if rec["id"] != codexSID || rec["thread_name"] != "退出后 Codex 新名" {
		t.Fatalf("exited unmanaged codex rename did not sync: %+v", rec)
	}
	// Close the shell too: clearing on a non-alive terminal must also sync.
	e.api(http.MethodPost, "/api/terminals/"+codexTerm.ID+"/input", map[string]any{"data": "exit\n"}, nil)
	waitDead(codexTerm.ID)
	e.api(http.MethodPut, "/api/terminals/"+codexTerm.ID, map[string]any{"title": ""}, nil)
	rawIdx, err := os.ReadFile(codexIdx)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawIdx), codexSID) {
		t.Fatalf("exited unmanaged codex clear left session %s: %s", codexSID, string(rawIdx))
	}

	// --- Unmanaged Claude ---
	claudeSID := "d2222222-2222-4333-8444-888888888888"
	claudeTr := writeClaudeSession(t, e.home, a, claudeSID, "手敲 claude 问题", "初始手动 Claude")
	claudeExit := filepath.Join(e.home, "exit-claude")
	writeExec(t, filepath.Join(bin, "claude"), "#!/bin/sh\nexec 3>>\""+claudeTr+"\"\nwhile [ ! -f \""+claudeExit+"\" ]; do sleep 0.05; done\n")

	var claudeTerm terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": a}, &claudeTerm)
	e.api(http.MethodPost, "/api/terminals/"+claudeTerm.ID+"/input", map[string]any{
		"data": filepath.Join(bin, "claude") + "\n",
	}, nil)
	waitUnmanaged(t, e, claudeTerm.ID, func(u *terminalUnmanaged) bool {
		return u.Engine == "claude" && u.Session != nil && u.Session.ID == claudeSID
	})
	write(t, claudeExit, "")
	waitNotUnmanaged(t, e, claudeTerm.ID)

	e.api(http.MethodPut, "/api/terminals/"+claudeTerm.ID, map[string]any{"title": "退出后 Claude 新名"}, nil)
	rec = lastJSONLine(t, claudeTr)
	if rec["type"] != "custom-title" || rec["customTitle"] != "退出后 Claude 新名" || rec["sessionId"] != claudeSID {
		t.Fatalf("exited unmanaged claude rename did not sync: %+v", rec)
	}
	e.api(http.MethodPost, "/api/terminals/"+claudeTerm.ID+"/input", map[string]any{"data": "exit\n"}, nil)
	waitDead(claudeTerm.ID)
	e.api(http.MethodPut, "/api/terminals/"+claudeTerm.ID, map[string]any{"title": ""}, nil)
	rec = lastJSONLine(t, claudeTr)
	if rec["type"] != "custom-title" || rec["customTitle"] != "" || rec["sessionId"] != claudeSID {
		t.Fatalf("exited unmanaged claude clear did not clear: %+v", rec)
	}
}

// TestRenameAgentClearSyncsHerdrAppTabTitle verifies that clearing a managed
// Agent's manual title still propagates the resolved title to the herdr-app /
// Persona tab (renameAgent must call PTY.SyncTitle even for an empty fallback).
func TestRenameAgentClearSyncsHerdrAppTabTitle(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "agent-clear-herdr")
	var ws wsView
	e.createProject("agent-herdr-clear", []string{root}, &ws)

	m := model.Manifest{
		Version: 1, ID: store.NewID(), WorkspaceID: ws.ID, CWD: root, LaunchID: "L1",
		Profile: model.Profile{Name: "claude", Engine: "claude", Command: "claude"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(agentMeta{Run: m.ID, Launch: "L1", Profile: "claude", Engine: "claude"})
	info, err := e.s.PTY.Create(ptyd.CreateSpec{
		WS: ws.ID, CWD: root, Command: []string{"/bin/sh", "-c", "sleep 60"}, Agent: meta,
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for info.HCAddr == "" && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
		if cur, err := e.s.PTY.Get(info.ID); err == nil {
			info = cur
		}
	}
	if info.HCAddr == "" {
		t.Fatalf("managed terminal got no herdr-core address: %+v", info)
	}

	sock, isOwned, err := herdrcore.ResolveSocketReadOnly()
	if err != nil || sock == "" {
		t.Fatalf("ResolveSocketReadOnly: sock=%q err=%v", sock, err)
	}
	hcClient, err := herdrcore.NewClient(herdrcore.ClientOptions{
		Socket:    sock,
		Owned:     &isOwned,
		AutoStart: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	tabTitle := func() (string, bool) {
		doc, err := hcClient.DocGet(ctx, herdrcore.HerdrAppDocName)
		if err != nil || doc == nil {
			return "", false
		}
		title, ok := herdrcore.ExtractHerdrAppTabTitles(doc.Value)[info.HCAddr]
		return title, ok
	}
	waitTitle := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			if got, ok := tabTitle(); ok && got == want {
				return
			}
			if time.Now().After(deadline) {
				got, _ := tabTitle()
				t.Fatalf("herdr-app tab title = %q, want %q", got, want)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		if _, ok := tabTitle(); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("herdr-app tab placement did not land for %s", info.HCAddr)
		}
		time.Sleep(25 * time.Millisecond)
	}

	e.api(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": "Herdr 手动名"}, nil)
	waitTitle("Herdr 手动名")

	e.api(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": ""}, nil)
	var team teamView
	e.api(http.MethodGet, "/api/agents/"+m.ID, nil, &team)
	if team.Title == "" || team.Title == "Herdr 手动名" {
		t.Fatalf("unexpected cleared team title: %q", team.Title)
	}
	waitTitle(team.Title)
}
