package server

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/ptyd"
)

// A released shell keeps the run's read-only records available. Operations
// that would type into the old CLI still end as exited, never as shell input.
func TestReleasedShellReadPathsRemainAvailable(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: time.Hour})
	root, _ := e.repos()
	ws := e.workspace(root)
	sid := store.UUID()
	m := model.Manifest{ID: store.NewID(), WorkspaceID: ws, CWD: root, LaunchID: store.UUID(), RootSessionID: sid,
		NativeHome: filepath.Join(e.home, "native"), Profile: model.Profile{Name: "Fake", Engine: "claude", Command: "fake-cc"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	transcript := providers.ClaudeTranscriptPath(m.NativeHome, m.CWD, sid)
	write(t, transcript, `{"type":"user","cwd":`+strconvQuote(root)+`,"message":{"role":"user","content":"继续这个任务"}}`+"\n")
	now, code := time.Now().UTC(), 0
	if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: m.LaunchID, Started: now.Add(-time.Minute), Exited: &now, ExitCode: &code, EndReason: model.EndExit}); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(agentMeta{Run: m.ID, Profile: m.Profile.Name, Engine: m.Profile.Engine})
	info, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/sh"}, EndedAgent: raw, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.s.PTY.Kill(info.ID) })

	resume, err := e.s.claimResume(m.ID, resumeClaim{})
	if err != nil || resume.Sent || resume.Reason != "exited" {
		t.Fatalf("resume after release: %+v %v", resume, err)
	}
	if got := e.s.continues.sendContinue(m.ID, teamView{}, "must-not-write"); got.Sent || got.Reason != "exited" {
		t.Fatalf("automatic continue after release: %+v", got)
	}
	noticeWS := ""
	e.s.ContinueNotice = func(ws, run, status, body string) { noticeWS = ws }
	e.s.continues.notice(m.ID, "stopped", "done")
	if noticeWS != ws {
		t.Fatalf("continue notice workspace = %q, want %q", noticeWS, ws)
	}
	if w := e.do(http.MethodGet, "/api/agents/"+m.ID+"/continue", nil, bearer); w.Code != http.StatusOK {
		t.Fatalf("continue view after release: %d %s", w.Code, w.Body)
	}
	for range 2 {
		if w := e.do(http.MethodPut, "/api/agents/"+m.ID+"/continue", map[string]any{"plan": true}, bearer); w.Code != http.StatusOK {
			t.Fatalf("continue setting after release: %d %s", w.Code, w.Body)
		}
		if w := e.do(http.MethodPost, "/api/agents/"+m.ID+"/continue/cancel", nil, bearer); w.Code != http.StatusOK {
			t.Fatalf("continue cancel after release: %d %s", w.Code, w.Body)
		}
	}
	if w := e.do(http.MethodPut, "/api/agents/"+m.ID+"/continue", map[string]any{"plan": true}, bearer); w.Code != http.StatusOK {
		t.Fatalf("continue setting before control cancel: %d %s", w.Code, w.Body)
	}
	cs := control.NewServer()
	e.s.RegisterContinueControl(cs)
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.Listen(socket); err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var controlResult struct {
		Action string            `json:"action"`
		Status map[string]string `json:"status"`
	}
	if err := control.Call(ctx, "agent.continue", map[string]string{"run": m.ID, "action": "cancel"}, &controlResult); err != nil || controlResult.Action != "cancel" || controlResult.Status["plan"] != "stopped" {
		t.Fatalf("control continue cancel: %+v %v", controlResult, err)
	}

	var exported exportView
	e.api(http.MethodGet, "/api/agents/"+m.ID+"/export", nil, &exported)
	if exported.Run != m.ID || len(exported.Turns) == 0 {
		t.Fatalf("export after release: %+v", exported)
	}
	src, _, _, err := e.s.forkSource(m.ID)
	if err != nil || src.ID != info.ID {
		t.Fatalf("fork source after release: %+v %v", src, err)
	}
	if got := e.s.handoffSource(m.ID, src, root); !got.Closed || got.Transcript != transcript {
		t.Fatalf("handoff source after release: %+v", got)
	}

	if _, err := e.s.trust.add(m.ID, trustNotice{Path: root, CWD: root, At: now}); err != nil {
		t.Fatal(err)
	}
	events, unsubscribe := e.s.agents.subscribe()
	defer unsubscribe()
	for {
		select {
		case <-events.C:
			continue
		default:
		}
		break
	}
	if w := e.do(http.MethodPost, "/api/agents/"+m.ID+"/trust-notice/seen", nil, bearer); w.Code != http.StatusOK {
		t.Fatalf("trust notice seen: %d %s", w.Code, w.Body)
	}
	for deadline := time.Now().Add(3 * time.Second); ; {
		select {
		case ev := <-events.C:
			if ev.Run == m.ID && ev.WS == ws && ev.Revision == "" {
				return
			}
		case <-time.After(time.Until(deadline)):
			t.Fatal("trust notice event lost the released run's workspace")
		}
	}
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
