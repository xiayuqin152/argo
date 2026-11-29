package server

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
)

// FT89-02: a fresh Agent's composer asks whether a pasted resume command
// names a session on this host, and what resuming it would answer now.
func TestResumeCheckForAPastedCommand(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	bin := filepath.Join(filepath.Dir(e.home), "bin")
	write(t, filepath.Join(bin, "claude"), "#!/bin/sh\nexec sleep 60\n")
	if err := os.Chmod(filepath.Join(bin, "claude"), 0755); err != nil {
		t.Fatal(err)
	}
	root := sessionRoot(t, e, "api")
	ws := e.workspace(root)
	otherWS := e.workspace(sessionRoot(t, e, "other"))
	id := "5f0c6a7e-8989-4000-8000-000000000002"
	writeClaudeSession(t, e.home, root, id, "继续这个任务", "原生标题")
	var fresh terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": "Fake CC"}, &fresh)
	waitExec(t, e, fresh.ID)
	check := func(ws, run, engine, sid string) resumeCheck {
		t.Helper()
		var out resumeCheck
		e.api(http.MethodGet, "/api/sessions/"+sid+"/resume-check?ws="+ws+"&run="+run+"&engine="+engine, nil, &out)
		return out
	}

	got := check(ws, fresh.Agent.Run, "claude", id)
	wantTitle := model.FormatAutoTitle("原生标题", time.Date(2026, 10, 31, 9, 0, 0, 0, time.UTC), "test", time.Local)
	if !got.Fresh || !got.Found || got.Refusal != "" || got.Session == nil ||
		got.Session.Title != wantTitle || got.Session.CWD != root || got.Session.Context != "root:"+root {
		t.Fatalf("found session: %+v %+v", got, got.Session)
	}
	for _, c := range []struct{ engine, id string }{{"codex", id}, {"claude", "5f0c6a7e-8989-4000-8000-00000000ffff"}} {
		if got := check(ws, fresh.Agent.Run, c.engine, c.id); !got.Fresh || got.Found || got.Session != nil {
			t.Fatalf("%s %s is not on this host: %+v", c.engine, c.id, got)
		}
	}
	// The refusals are resumeSession's own: another workspace, another writer.
	if got := check(otherWS, fresh.Agent.Run, "claude", id); !got.Found || got.Refusal != sessionOutsideWorkspace {
		t.Fatalf("other workspace: %+v", got)
	}
	var resumed terminalView
	e.api(http.MethodPost, "/api/sessions/"+id+"/resume", map[string]any{"ws": ws}, &resumed)
	waitExec(t, e, resumed.ID)
	// The session's CLI is now the resuming run's, as the library says.
	if got := check(ws, fresh.Agent.Run, "claude", id); got.Refusal == "" || got.Terminal != resumed.ID || got.Session.Profile != resumed.Agent.Profile {
		t.Fatalf("held by an Argo terminal: %+v %+v", got, got.Session)
	}
	// An Agent that already has a user message is never offered anything.
	talked := "5f0c6a7e-8989-4000-8000-000000000003"
	write(t, filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(root), talked+".jsonl"),
		`{"type":"user","uuid":"u1","sessionId":"`+talked+`","cwd":"`+root+`","timestamp":"2026-10-31T09:00:00Z","message":{"role":"user","content":"先看日志"}}`+"\n"+
			`{"type":"assistant","uuid":"a1","sessionId":"`+talked+`","cwd":"`+root+`","timestamp":"2026-10-31T09:00:01Z","message":{"role":"assistant","content":"看完了"}}`+"\n"+
			`{"type":"system","subtype":"turn_duration","uuid":"s1","sessionId":"`+talked+`","timestamp":"2026-10-31T09:00:02Z"}`+"\n")
	var busy terminalView
	e.api(http.MethodPost, "/api/sessions/"+talked+"/resume", map[string]any{"ws": ws}, &busy)
	waitExec(t, e, busy.ID)
	waitCard(t, e, ws, busy.Agent.Run, func(c agentCard) bool { return c.State == state.Done })
	if got := check(ws, busy.Agent.Run, "claude", id); got.Fresh || got.Found || got.Session != nil {
		t.Fatalf("Agent with a conversation: %+v", got)
	}
	// BG130-01: a prompt submitted to the Agent (its turn is running, the
	// transcript has no user record yet) ends "fresh" too; the page asks
	// before closing it.
	var started terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": root, "profile": "Fake CC"}, &started)
	waitExec(t, e, started.ID)
	sm, err := store.Manifest(started.Agent.Run)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", sm.ID)
	t.Setenv("LOOM_LAUNCH_ID", sm.LaunchID)
	sendHook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": sm.RootSessionID, "source": "startup"})
	if got := check(ws, sm.ID, "claude", talked); !got.Fresh {
		t.Fatalf("a started CLI without a prompt is still fresh: %+v", got)
	}
	sendHook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": sm.RootSessionID})
	waitCard(t, e, ws, sm.ID, func(c agentCard) bool { return c.State == state.Working })
	if got := check(ws, sm.ID, "claude", talked); got.Fresh || got.Found {
		t.Fatalf("Agent working on a prompt: %+v", got)
	}
	if w := e.do(http.MethodGet, "/api/sessions/"+id+"/resume-check?ws="+ws+"&run="+fresh.Agent.Run+"&engine=gemini", nil, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown engine: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodGet, "/api/sessions/"+id+"/resume-check?ws="+ws+"&run=nope&engine=claude", nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown run: %d %s", w.Code, w.Body)
	}
}

// A root saved through a symlink (/home/u → /srv/data/home/u) holds the
// sessions the CLIs record under the resolved path for resume-check as it
// does for POST …/resume: no "outside the workspace" refusal.
func TestResumeCheckMatchesASymlinkedRoot(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	real := sessionRoot(t, e, "srvdata-api")
	link := filepath.Join(e.home, "work", "api-link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	ws := e.workspace(link)
	id := "5f0c6a7e-8989-4000-8000-000000000011"
	writeClaudeSession(t, e.home, real+"/src", id, "继续", "软链会话")
	var fresh terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": link, "profile": "Fake CC"}, &fresh)
	var got resumeCheck
	e.api(http.MethodGet, "/api/sessions/"+id+"/resume-check?ws="+ws+"&run="+fresh.Agent.Run+"&engine=claude", nil, &got)
	if !got.Found || got.Refusal != "" || got.Session.Context != "root:"+link {
		t.Fatalf("symlinked root: %+v %+v", got, got.Session)
	}
}

// FT89-02 「交给这个 Agent 接手」: the session handoff preview also gives the
// first message for the Agent that takes over, composed as a handoff fork's
// is (handoff.Compose), with the user's own words as the instruction.
func TestSessionHandoffMessageForAPastedCommand(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "api")
	ws := e.workspace(root)
	id := "5f0c6a7e-8989-4000-8000-000000000021"
	transcript := writeClaudeSession(t, e.home, root, id, "把发布脚本改成幂等", "发布脚本")
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	var v handoffPreview
	for _, c := range []struct{ prompt, tail string }{
		{"读这个接着做", "\n---\n用户的新指令：读这个接着做"},
		{"", "\n---\n从以上最新进展和当前工作区继续；只在现有信息不足以推进时向用户提问。"},
	} {
		e.api(http.MethodGet, "/api/sessions/"+id+"/handoff?ws="+ws+"&engine=claude&prompt="+url.QueryEscape(c.prompt), nil, &v)
		if v.Text == "" || v.Message != v.Text+c.tail {
			t.Fatalf("prompt %q: message %q", c.prompt, v.Message)
		}
	}
	var plain handoffPreview
	e.api(http.MethodGet, "/api/sessions/"+id+"/handoff?ws="+ws+"&engine=claude", nil, &plain)
	if plain.Message != "" {
		t.Fatalf("a plain preview has no message: %q", plain.Message)
	}
	for _, mode := range []string{"focused", "full"} {
		e.api(http.MethodGet, "/api/sessions/"+id+"/handoff?ws="+ws+"&engine=claude&context="+mode, nil, &v)
		if !v.HasTranscript || !strings.Contains(v.Text, transcript) || strings.Contains(v.Text, "## 终端最后") || (mode == "full") != strings.Contains(v.Text, "先读取完整的原会话记录") {
			t.Fatalf("%s session preview: %+v", mode, v)
		}
	}
}
