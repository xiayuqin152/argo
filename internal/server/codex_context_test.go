package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/restore"
)

func codexContextEnv(t *testing.T) (*env, string, string) {
	t.Helper()
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	write(t, filepath.Join(bin, "codex"), "#!/bin/sh\nexec sleep 60\n")
	if err := os.Chmod(filepath.Join(bin, "codex"), 0755); err != nil {
		t.Fatal(err)
	}
	profiles := []model.Profile{{Name: "Context Codex", Engine: "codex", Command: "codex", Args: []string{"--config=model_context_window=7", "-cmodel_auto_compact_token_limit=5"}},
		{Name: "Context Claude", Engine: "claude", Command: "fakecc"}}
	data, _ := json.Marshal(map[string]any{"profiles": profiles})
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), string(data))
	root := sessionRoot(t, e, "context")
	return e, root, e.workspace(root)
}

func codexContextSession(t *testing.T, home, root, id string) string {
	t.Helper()
	path := filepath.Join(home, "sessions", "2026", "11", "13", "rollout-"+id+".jsonl")
	meta, _ := json.Marshal(map[string]any{"type": "session_meta", "timestamp": "2026-11-13T10:00:00Z", "payload": map[string]any{"id": id, "cwd": root}})
	write(t, path, string(meta)+"\n"+`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"context regression"}]}}`+"\n"+codexComplete)
	return path
}

func contextValue(window, compact int64) *model.CodexContext {
	c := &model.CodexContext{}
	if window > 0 {
		c.WindowTokens = &window
	}
	if compact > 0 {
		c.AutoCompactTokens = &compact
	}
	return c
}

func codexContextRuntime(t *testing.T, e *env, term terminalView) {
	t.Helper()
	waitExec(t, e, term.ID)
	info, err := e.s.PTY.Get(term.ID)
	if err != nil {
		t.Fatal(err)
	}
	m, _ := store.Manifest(term.Agent.Run)
	if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: m.LaunchID, PID: info.PID, ProcessStart: providers.ProcessStart(info.PID), Started: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func TestCodexContextAgentAPI(t *testing.T) {
	if isolate(t) {
		return
	}
	e, root, ws := codexContextEnv(t)
	for _, tc := range []struct {
		name string
		body map[string]any
		want *model.CodexContext
	}{
		{"default", map[string]any{}, nil},
		{"two", map[string]any{"codexContext": contextValue(1200, 900)}, contextValue(1200, 900)},
		{"window", map[string]any{"codexContext": contextValue(1200, 0)}, contextValue(1200, 0)},
		{"compact", map[string]any{"codexContext": contextValue(0, 900)}, contextValue(0, 900)},
		{"clear", map[string]any{"codexContext": nil}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{"ws": ws, "cwd": root, "profile": "Context Codex", "leader": true}
			for k, v := range tc.body {
				body[k] = v
			}
			var term terminalView
			e.api(http.MethodPost, "/api/agents", body, &term)
			waitExec(t, e, term.ID)
			m, err := store.Manifest(term.Agent.Run)
			if err != nil || !m.Leader || !reflect.DeepEqual(m.CodexContext, tc.want) {
				t.Fatalf("create manifest: %+v %v", m, err)
			}
			var detail struct {
				Context *model.CodexContext `json:"codexContext"`
			}
			e.api(http.MethodGet, "/api/agents/"+m.ID, nil, &detail)
			if !reflect.DeepEqual(detail.Context, tc.want) {
				t.Fatalf("detail: %+v", detail)
			}
			joined := strings.Join(term.Command, " ")
			if tc.want != nil && tc.want.WindowTokens != nil && (!strings.Contains(joined, "model_context_window=1200") || strings.Contains(joined, "model_context_window=7")) {
				t.Fatal("launch ignored explicit budget", term.Command)
			}
			e.api(http.MethodDelete, "/api/terminals/"+term.ID, nil, nil)
		})
	}
	for _, tc := range []struct {
		profile string
		leader  bool
		value   any
	}{
		{"Context Codex", false, contextValue(1200, 0)}, {"Context Codex", false, nil},
		{"Context Claude", true, contextValue(1200, 0)}, {"Context Codex", true, map[string]any{"windowTokens": 0}},
		{"Context Codex", true, map[string]any{"autoCompactTokens": -1}}, {"Context Codex", true, map[string]any{"windowTokens": 1.5}},
		{"Context Codex", true, map[string]any{"windowTokens": "123"}}, {"Context Codex", true, map[string]any{"windowTokens": int64(model.MaxContextTokens + 1)}},
	} {
		w := e.do(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": tc.profile, "leader": tc.leader, "codexContext": tc.value}, bearer)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "error") {
			t.Fatalf("invalid create %+v: %d %s", tc, w.Code, w.Body)
		}
	}
	// Pending launch persistence uses the real request struct, so omission
	// and explicit null must survive encoding as different API operations.
	for _, raw := range []string{`{}`, `{"codexContext":null}`, `{"codexContext":{"windowTokens":1200}}`} {
		var before, after agentRequest
		if err := json.Unmarshal([]byte(raw), &before); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(before)
		if err := json.Unmarshal(b, &after); err != nil || !reflect.DeepEqual(before.CodexContext, after.CodexContext) {
			t.Fatalf("pending serialization: %s %+v %v", b, after, err)
		}
		id := store.NewID()
		if err := store.CreatePending(id); err != nil {
			t.Fatal(err)
		}
		rec := pendingLaunch{Version: pendingLaunchVersion, ID: id, State: launchWaiting, Request: before}
		if err := writePending(&rec); err != nil {
			t.Fatal(err)
		}
		loaded := newLaunchHub(e.s)
		loaded.ensureLoaded()
		got := loaded.recs[id]
		if got == nil || !reflect.DeepEqual(got.Request.CodexContext, before.CodexContext) {
			t.Fatalf("pending recovery lost presence: %+v", got)
		}
	}
}

func TestCodexContextSessionAPI(t *testing.T) {
	if isolate(t) {
		return
	}
	e, root, ws := codexContextEnv(t)
	home, id := filepath.Join(e.home, ".codex"), store.UUID()
	path := codexContextSession(t, home, root, id)
	profile, err := findProfile("Context Codex")
	if err != nil {
		t.Fatal(err)
	}
	previous := model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now().Add(-time.Hour), CWD: root, WorkspaceID: ws, Profile: profile,
		NativeHome: home, RootSessionID: id, Transcript: path, Leader: true, CodexContext: contextValue(1200, 900), LaunchID: "previous"}
	if err := store.Create(previous); err != nil {
		t.Fatal(err)
	}
	body := sessionAction{WS: ws, Engine: "codex", Profile: profile.Name}
	plan := func(b sessionAction, fork bool) *sessionPlan {
		t.Helper()
		p, refused := e.s.prepareSession(context.Background(), b, id, fork)
		if refused != nil {
			t.Fatalf("prepare refused: %+v", refused)
		}
		return p
	}
	if p := plan(body, false); !p.m.Leader || !reflect.DeepEqual(p.m.CodexContext, previous.CodexContext) || p.carryLedger != previous.ID {
		t.Fatalf("trusted inheritance: %+v", p)
	}
	var preflight struct {
		Leader  bool                `json:"leader"`
		Context *model.CodexContext `json:"codexContext"`
	}
	q := url.Values{"ws": {ws}, "engine": {"codex"}, "profile": {profile.Name}}
	e.api(http.MethodGet, "/api/sessions/"+id+"/resume-check?"+q.Encode(), nil, &preflight)
	if !preflight.Leader || !reflect.DeepEqual(preflight.Context, previous.CodexContext) {
		t.Fatalf("preflight lost LD options: %+v", preflight)
	}
	for _, value := range []*model.CodexContext{contextValue(2000, 0), contextValue(0, 800), nil} {
		updated := body
		updated.CodexContext = model.CodexContextUpdate{Present: true, Value: value}
		if p := plan(updated, false); !reflect.DeepEqual(p.m.CodexContext, value) {
			t.Fatalf("resume override/clear: %+v", p.m)
		}
	}
	if p := plan(body, true); p.m.Leader || p.m.CodexContext != nil {
		t.Fatalf("fork inherited LD options: %+v", p.m)
	}
	// Historical metadata with the same native ID in another scope must not
	// grant LD options; exercise the resolver through the actual prepare path.
	for _, scope := range []string{"home", "workspace", "engine"} {
		foreign := previous
		switch scope {
		case "home":
			foreign.NativeHome = t.TempDir()
			foreign.Transcript = filepath.Join(foreign.NativeHome, "sessions", "rollout-"+id+".jsonl")
		case "workspace":
			foreign.WorkspaceID = "another-workspace"
		case "engine":
			foreign.Profile.Engine = "claude"
		}
		if err := store.Write(previous.ID, "manifest.json", foreign); err != nil {
			t.Fatal(err)
		}
		if p := plan(body, false); p.m.Leader || p.m.CodexContext != nil {
			t.Fatalf("options crossed %s scope: %+v", scope, p.m)
		}
		rejected := body
		rejected.CodexContext = model.CodexContextUpdate{Present: true, Value: contextValue(2000, 0)}
		if _, refused := e.s.prepareSession(context.Background(), rejected, id, false); refused == nil {
			t.Fatalf("foreign %s made ordinary session eligible", scope)
		}
	}
	if err := store.Write(previous.ID, "manifest.json", previous); err != nil {
		t.Fatal(err)
	}
	// A new native session has no inherited metadata even in the same home.
	otherID := store.UUID()
	codexContextSession(t, home, root, otherID)
	if p, refused := e.s.prepareSession(context.Background(), body, otherID, false); refused != nil || p.m.Leader || p.m.CodexContext != nil {
		t.Fatalf("options crossed session: %+v %+v", p, refused)
	}
	// History POST starts a new run with the explicit clear, and subsequent
	// resume inherits that clear rather than resurrecting an older budget.
	var term terminalView
	e.api(http.MethodPost, "/api/sessions/"+id+"/resume", map[string]any{"ws": ws, "engine": "codex", "profile": profile.Name, "codexContext": nil}, &term)
	waitExec(t, e, term.ID)
	current, err := store.Manifest(term.Agent.Run)
	if err != nil || !current.Leader || current.CodexContext != nil || !strings.Contains(strings.Join(term.Command, " "), "model_context_window=7") {
		t.Fatalf("history clear: %+v %q %v", current, term.Command, err)
	}
	e.api(http.MethodDelete, "/api/terminals/"+term.ID, nil, nil)
	if p := plan(body, false); p.m.CodexContext != nil || !p.m.Leader {
		t.Fatalf("clear resurrected older options: %+v", p.m)
	}
}

func TestCodexContextRestartAPI(t *testing.T) {
	if isolate(t) {
		return
	}
	e, root, ws := codexContextEnv(t)
	rs := restore.New(restore.Options{PTY: func() *ptyd.Client { return e.s.PTY }, WS: e.s.WS, Launch: e.s.LaunchAgent, WithManifest: e.s.WithManifest})
	e.s.ReopenAgent, e.s.ReopenAgentWithContext, e.s.AgentResumable = rs.Reopen, rs.ReopenWithContext, restore.Resumable
	var first terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": "Context Codex", "leader": true, "codexContext": contextValue(1200, 900)}, &first)
	codexContextRuntime(t, e, first)
	m, _ := store.Manifest(first.Agent.Run)
	id := store.UUID()
	path := codexContextSession(t, m.NativeHome, root, id)
	if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: id, Transcript: path}); err != nil {
		t.Fatal(err)
	}
	// Invalid values fail before ending the user's old terminal.
	w := e.do(http.MethodPost, "/api/agents/"+m.ID+"/restart", map[string]any{"codexContext": map[string]any{"windowTokens": 0}}, bearer)
	if info, _ := e.s.PTY.Get(first.ID); w.Code != http.StatusBadRequest || !info.Alive {
		t.Fatalf("invalid restart killed old process: %d %s", w.Code, w.Body)
	}
	var restarted restartResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/restart", map[string]any{"force": true, "codexContext": contextValue(2000, 0)}, &restarted)
	codexContextRuntime(t, e, restarted.Terminal)
	if saved, _ := store.Manifest(m.ID); restarted.Old != first.ID || !restarted.Resumed || restarted.Terminal.Agent.Run != m.ID || !reflect.DeepEqual(saved.CodexContext, contextValue(2000, 0)) || !strings.Contains(strings.Join(restarted.Terminal.Command, " "), "model_context_window=2000") {
		t.Fatalf("restart options: %+v manifest=%+v", restarted, saved)
	}
	// Launch failure restores metadata in the real restore transaction, then
	// retry with omission continues that saved policy through the old callback.
	failRestore := restore.New(restore.Options{PTY: func() *ptyd.Client { return e.s.PTY }, WS: e.s.WS, WithManifest: e.s.WithManifest,
		Launch: func(model.Manifest, string, string, string, string, int, int, ...bool) (ptyd.Info, error) {
			return ptyd.Info{}, errors.New("isolated failure")
		}})
	e.s.ReopenAgentWithContext = failRestore.ReopenWithContext
	w = e.do(http.MethodPost, "/api/agents/"+m.ID+"/restart", map[string]any{"force": true, "codexContext": nil}, bearer)
	if saved, _ := store.Manifest(m.ID); w.Code < 400 || !reflect.DeepEqual(saved.CodexContext, contextValue(2000, 0)) {
		t.Fatalf("failed restart lost policy: %d %s %+v", w.Code, w.Body, saved)
	}
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/restart", map[string]any{}, &restarted)
	codexContextRuntime(t, e, restarted.Terminal)
	if !strings.Contains(strings.Join(restarted.Terminal.Command, " "), "model_context_window=2000") {
		t.Fatal("retry did not inherit policy", restarted.Terminal.Command)
	}
	e.s.ReopenAgentWithContext = rs.ReopenWithContext
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/restart", map[string]any{"force": true, "codexContext": nil}, &restarted)
	waitExec(t, e, restarted.Terminal.ID)
	if saved, _ := store.Manifest(m.ID); saved.CodexContext != nil || !strings.Contains(strings.Join(restarted.Terminal.Command, " "), "model_context_window=7") {
		t.Fatalf("restart clear: %+v %q", saved, restarted.Terminal.Command)
	}
	for _, tc := range []struct {
		profile string
		leader  bool
	}{{"Context Codex", false}, {"Context Claude", true}} {
		var ordinary terminalView
		e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": tc.profile, "leader": tc.leader}, &ordinary)
		codexContextRuntime(t, e, ordinary)
		other, _ := store.Manifest(ordinary.Agent.Run)
		if other.Profile.Engine == "codex" {
			sid := store.UUID()
			transcript := codexContextSession(t, other.NativeHome, root, sid)
			if err := store.Write(other.ID, "binding.json", providers.Binding{SessionID: sid, Transcript: transcript}); err != nil {
				t.Fatal(err)
			}
		} else {
			writeClaudeSession(t, e.home, root, other.RootSessionID, "test", "test")
		}
		w := e.do(http.MethodPost, "/api/agents/"+other.ID+"/restart", map[string]any{"force": true, "codexContext": nil}, bearer)
		if info, _ := e.s.PTY.Get(ordinary.ID); w.Code != http.StatusBadRequest || !info.Alive {
			t.Fatalf("explicit option on non-Codex/non-LD: %d %s alive=%v", w.Code, w.Body, info.Alive)
		}
	}
}
