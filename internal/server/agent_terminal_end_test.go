package server

import (
	"encoding/json"
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/browser"
	"loom/internal/ptyd"
	"loom/internal/restore"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Exercise late release observations and both terminal-close entrypoints.
// Legacy metadata still uses current terminal identity; new metadata can
// reject an advanced launch even before the new PTY has been created.
func TestAgentTerminalEndRejectsOldLaunch(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, path := range []string{"poll", "close", "workspace-close", "launch-gap", "legacy-launch-gap"} {
		t.Run(path, func(t *testing.T) {
			e := newEnvWith(t, Timing{PollEvery: time.Hour, QueueEvery: time.Hour})
			root, _ := e.repos()
			ws := e.workspace(root)
			m := model.Manifest{ID: store.NewID(), WorkspaceID: ws, CWD: root, LaunchID: "current", Profile: model.Profile{Engine: "other"}}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			meta := agentMeta{Run: m.ID}
			if path == "launch-gap" {
				meta.Launch = "previous"
			}
			if path == "legacy-launch-gap" {
				at := time.Now().UTC()
				if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: "previous", Exited: &at}); err != nil {
					t.Fatal(err)
				}
			}
			raw, _ := json.Marshal(meta)
			old, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/cat"}, EndedAgent: raw})
			if err != nil {
				t.Fatal(err)
			}
			if path != "launch-gap" && path != "legacy-launch-gap" {
				raw, _ := json.Marshal(agentMeta{Run: m.ID, Launch: m.LaunchID})
				if _, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/cat"}, Agent: raw}); err != nil {
					t.Fatal(err)
				}
			}
			ends, terminals := 0, 0
			e.s.OnAgentTerminalClosed = func(string, string) { ends++ }
			e.s.OnTerminalClosed = func(string, string) { terminals++ }
			switch path {
			case "close":
				e.api(http.MethodDelete, "/api/terminals/"+old.ID, nil, nil)
			case "workspace-close":
				if err := e.s.closeTerminal(old); err != nil {
					t.Fatal(err)
				}
			default:
				e.s.agentTerminalEnded(old, false)
			}
			if ends != 0 {
				t.Fatalf("old %s ended current run %d times", path, ends)
			}
			if (path == "close" || path == "workspace-close") && terminals != 1 {
				t.Fatalf("terminal resources not closed: %d", terminals)
			}
		})
	}
}

func TestAgentRestartClosingOldShellKeepsCurrentResources(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour})
	fakeAgent(t, e)
	root, _ := e.repos()
	ws := e.workspace(root)
	m := model.Manifest{ID: store.NewID(), WorkspaceID: ws, CWD: root, LaunchID: store.UUID(), RootSessionID: store.UUID(), NativeHome: filepath.Join(e.home, ".claude"), Profile: model.Profile{Name: "Fake CC", Engine: "claude", Command: "fakecc", NativeHome: filepath.Join(e.home, ".claude")}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	write(t, providers.ClaudeTranscriptPath(m.NativeHome, m.CWD, m.RootSessionID), `{"type":"user","cwd":`+strconvQuote(root)+`,"message":{"role":"user","content":"old task"}}`+"\n")
	now, code := time.Now().UTC(), 0
	if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: m.LaunchID, Started: now.Add(-time.Minute), Exited: &now, ExitCode: &code, EndReason: model.EndExit}); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(agentMeta{Run: m.ID, Profile: m.Profile.Name, Engine: m.Profile.Engine})
	old, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/sh"}, EndedAgent: raw, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	rs := restore.New(restore.Options{PTY: func() *ptyd.Client { return e.s.PTY }, WS: e.s.WS, Launch: e.s.LaunchAgent, WithManifest: e.s.WithManifest})
	e.s.ReopenAgent, e.s.AgentResumable = rs.Reopen, restore.Resumable
	w := e.do(http.MethodPost, "/api/agents/"+m.ID+"/restart", map[string]any{}, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("restart: %d %s", w.Code, w.Body)
	}
	var res restartResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Old != "" || res.Terminal.ID == old.ID || res.Terminal.Agent == nil {
		t.Fatalf("unexpected restart %+v", res)
	}
	browserDir := filepath.Join(e.home, "browser-fixture")
	browserPath := filepath.Join(browserDir, "tabs.json")
	catalog, _ := json.Marshal(map[string]any{"version": 1, "next": 2, "tabs": []browser.Tab{{ID: "t1", WS: ws, Owner: "agent:" + m.ID, URL: "https://example.test/active-task", Created: time.Now().UTC().Format(time.RFC3339)}}})
	write(t, browserPath, string(catalog))
	hub, err := browser.New(browser.Options{Layout: browser.Layout{State: browserDir}})
	if err != nil {
		t.Fatal(err)
	}
	defer hub.Close()
	calls := []string{}
	e.s.OnAgentTerminalClosed = func(ws, run string) { calls = append(calls, run); hub.AgentTerminalClosed(ws, run) }
	w = e.do(http.MethodDelete, "/api/terminals/"+old.ID, nil, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("delete old shell: %d %s", w.Code, w.Body)
	}
	live, err := e.s.agentTerminal(m.ID)
	if err != nil || !live.Alive || live.ID != res.Terminal.ID {
		t.Fatalf("current Agent lost: %+v %v", live, err)
	}
	t.Logf("oldShell=%s restartedTerminal=%s currentAlive=%v runEndCallbacks=%v", old.ID, live.ID, live.Alive, calls)
	after, err := os.ReadFile(browserPath)
	if err != nil {
		t.Fatal(err)
	}
	var saved struct{ Tabs []browser.Tab }
	if err := json.Unmarshal(after, &saved); err != nil {
		t.Fatal(err)
	}
	t.Logf("active Agent browser tabs before=1 after=%d", len(saved.Tabs))
	if len(calls) != 0 || len(saved.Tabs) != 1 {
		t.Fatal("closing the retained old shell ends the live run's browser tabs and phone activity")
	}
}
