package server

import (
	"encoding/json"
	"errors"
	"net/http"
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
