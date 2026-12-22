package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/debate"
	"loom/internal/ptyd"
)

func TestReleasedShellKeepsHistoryButRejectsAgentDelivery(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 10 * time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	m := model.Manifest{ID: store.NewID(), WorkspaceID: ws, CWD: root, LaunchID: store.UUID(), Profile: model.Profile{Name: "Fake", Engine: "other", Command: "fake-cc"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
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
	cleanup := make(chan string, 2)
	e.s.OnAgentTerminalClosed = func(ws, run string) { cleanup <- ws + "/" + run }
	_, unsubscribe := e.s.agents.subscribe()
	defer unsubscribe()
	select {
	case got := <-cleanup:
		if got != ws+"/"+m.ID {
			t.Fatalf("release cleanup: %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Agent→shell did not run the Agent cleanup")
	}

	active, err := e.s.agentTerminals()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := active[m.ID]; ok {
		t.Fatal("released shell is still an active Agent target")
	}
	cards, err := e.s.agentCardTerminals()
	if err != nil || cards[m.ID].ID != info.ID {
		t.Fatalf("released history is not readable: %+v %v", cards, err)
	}
	if source, man, _, err := e.s.forkSource(m.ID); err != nil || source.ID != info.ID || man.ID != m.ID {
		t.Fatalf("released run cannot be read as a fork source: %+v %+v %v", source, man, err)
	}
	if view := e.s.terminalView(info); view.Agent != nil {
		t.Fatalf("released terminal still has managed metadata: %+v", view.Agent)
	}
	if _, ok := e.s.AgentNotice(m.ID); !ok {
		t.Fatal("released Agent is missing from notifications")
	}
	var list []agentCard
	e.api(http.MethodGet, "/api/agents?ws="+ws, nil, &list)
	if len(list) != 1 || list[0].Run != m.ID || list[0].Terminal != info.ID || list[0].ExitCode == nil || *list[0].ExitCode != 0 {
		t.Fatalf("released card: %+v", list)
	}
	if w := e.do(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{"text": "queue-must-not-write", "when": "now", "submit": true}, bearer); w.Code == http.StatusOK {
		t.Fatalf("queue wrote into a released shell: %s", w.Body)
	}
	text := "wake-must-not-write"
	if err := e.s.writeTerminalInput(info.ID, terminalInput{Data: &text, Submit: true, Guard: true, automatic: true}); !errors.Is(err, errWakeClosed) {
		t.Fatalf("automatic wake into a released shell: %v", err)
	}
	if _, err := e.s.debates.snapRun(debate.Side{Run: m.ID}); !errors.Is(err, errDebateGone) {
		t.Fatalf("debate still sees the released shell as a participant: %v", err)
	}
	if _, _, _, _, ok := e.s.AgentSummary(m.ID); !ok {
		t.Fatal("released Agent has no final summary")
	}
	// Closing before or after the poll must run the same idempotent cleanup;
	// the released shell itself is never marked user_close for the old launch.
	if w := e.do(http.MethodDelete, "/api/terminals/"+info.ID, nil, bearer); w.Code != http.StatusOK {
		t.Fatalf("close released shell: %d %s", w.Code, w.Body)
	}
	select {
	case got := <-cleanup:
		if got != ws+"/"+m.ID {
			t.Fatalf("close cleanup: %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("closing a released shell skipped the Agent cleanup")
	}
}

func TestReleasedShellWithUnmanagedCLI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 15 * time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	m := model.Manifest{ID: store.NewID(), WorkspaceID: ws, CWD: root, LaunchID: store.UUID(), Profile: model.Profile{Name: "Fake", Engine: "other", Command: "fake-cc"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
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

	cleanup := make(chan string, 4)
	e.s.OnAgentTerminalClosed = func(ws, run string) { cleanup <- ws + "/" + run }
	sub, unsubscribe := e.s.agents.subscribe()
	defer unsubscribe()

	select {
	case got := <-cleanup:
		if got != ws+"/"+m.ID {
			t.Fatalf("release cleanup: %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Agent→shell did not run the Agent cleanup")
	}

	// Idle released shell is listed with Released: true.
	var list []agentCard
	e.api(http.MethodGet, "/api/agents?ws="+ws, nil, &list)
	if len(list) != 1 || list[0].Run != m.ID || !list[0].Released {
		t.Fatalf("idle released card = %+v, want 1 card with Released=true", list)
	}

	// Start a recognized unmanaged CLI (claude) inside the released shell.
	stopFile := filepath.Join(e.home, "stop-claude")
	cli := filepath.Join(e.home, "bin", "claude")
	writeExec(t, cli, "#!/bin/sh\nwhile [ ! -f \""+stopFile+"\" ]; do sleep 0.05; done\n")
	e.api(http.MethodPost, "/api/terminals/"+info.ID+"/input", map[string]any{"data": cli + "\n"}, nil)
	waitUnmanaged(t, e, info.ID, func(u *terminalUnmanaged) bool { return u.Engine == "claude" })

	// Wait for agentHub.poll to publish {Run, WS, Removed: true}.
	removedCh := make(chan agentEvent, 1)
	go func() {
		for ev := range sub.C {
			if ev.Run == m.ID && ev.Removed {
				removedCh <- ev
				return
			}
		}
	}()
	deadline := time.Now().Add(4 * time.Second)
	for {
		var cur []agentCard
		e.api(http.MethodGet, "/api/agents?ws="+ws, nil, &cur)
		if len(cur) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("superseded released shell still listed in /api/agents: %+v", cur)
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case ev := <-removedCh:
		if ev.WS != ws {
			t.Fatalf("removed event WS = %q, want %q", ev.WS, ws)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("agentHub.poll did not publish Removed event when unmanaged CLI started")
	}

	// GET /api/attention emits ONLY unmanaged:<terminal> (no duplicate managed run).
	var attn struct {
		Agents []struct {
			Run      string `json:"run"`
			Terminal string `json:"terminal"`
		} `json:"agents"`
	}
	e.api(http.MethodGet, "/api/attention", nil, &attn)
	foundUnmanaged := false
	for _, a := range attn.Agents {
		if a.Run == m.ID {
			t.Fatalf("/api/attention included superseded managed run %s: %+v", m.ID, attn.Agents)
		}
		if a.Run == "unmanaged:"+info.ID && a.Terminal == info.ID {
			foundUnmanaged = true
		}
	}
	if !foundUnmanaged {
		t.Fatalf("/api/attention missing unmanaged:%s entry: %+v", info.ID, attn.Agents)
	}

	// streamAgentEvents initial snapshot and resync omit the superseded run.
	snapCtx, snapCancel := context.WithCancel(context.Background())
	snapSub, snapUnsub := e.s.agents.subscribe()
	var snapEvents []agentEvent
	snapDone := make(chan struct{})
	go func() {
		defer close(snapDone)
		e.s.streamAgentEvents(snapCtx, snapSub, ws, func(ev agentEvent) bool {
			snapEvents = append(snapEvents, ev)
			return true
		}, nil)
	}()
	time.Sleep(50 * time.Millisecond)
	snapCancel()
	<-snapDone
	for _, ev := range snapEvents {
		if ev.Run == m.ID && !ev.Removed {
			t.Fatalf("streamAgentEvents initial snapshot included superseded run: %+v", ev)
		}
	}
	known := map[string]string{m.ID: ws}
	resyncEvents := e.s.agents.resync(t.Context(), snapSub, ws, known)
	snapUnsub()
	foundResyncRemoved := false
	for _, ev := range resyncEvents {
		if ev.Run == m.ID && !ev.Removed {
			t.Fatalf("resync included superseded run as active: %+v", ev)
		}
		if ev.Run == m.ID && ev.Removed {
			foundResyncRemoved = true
		}
	}
	if !foundResyncRemoved {
		t.Fatalf("resync did not emit Removed for superseded known run: %+v", resyncEvents)
	}

	// Direct read-by-run paths still succeed while unmanaged CLI is running.
	if w := e.do(http.MethodGet, "/api/agents/"+m.ID, nil, bearer); w.Code != http.StatusOK {
		t.Fatalf("GET /api/agents/%s while superseded: %d %s", m.ID, w.Code, w.Body)
	}
	if source, man, _, err := e.s.forkSource(m.ID); err != nil || source.ID != info.ID || man.ID != m.ID {
		t.Fatalf("forkSource while superseded: %+v %+v %v", source, man, err)
	}
	if _, _, _, _, ok := e.s.AgentSummary(m.ID); !ok {
		t.Fatal("AgentSummary unavailable while superseded")
	}

	// Once unmanaged CLI exits back to /bin/sh, released card reappears and
	// OnAgentTerminalClosed is NOT called a second time.
	if err := os.WriteFile(stopFile, []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(4 * time.Second)
	for {
		var cur []agentCard
		e.api(http.MethodGet, "/api/agents?ws="+ws, nil, &cur)
		if len(cur) == 1 && cur[0].Run == m.ID && cur[0].Released {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("released card did not reappear after unmanaged CLI exited: %+v", cur)
		}
		time.Sleep(25 * time.Millisecond)
	}
	// Let several poll ticks run and ensure no duplicate cleanup fires.
	time.Sleep(100 * time.Millisecond)
	select {
	case dup := <-cleanup:
		t.Fatalf("OnAgentTerminalClosed fired a second time after unmanaged CLI exit: %q", dup)
	default:
	}
}
