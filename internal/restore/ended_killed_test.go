package restore

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/ptyd"
)

func getEnded(t *testing.T, f *endedFixture) endedView {
	t.Helper()
	w := httptest.NewRecorder()
	f.s.listEnded(w, httptest.NewRequest(http.MethodGet, "/api/restore/ended?ws="+f.ws.ID, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var v endedView
	json.Unmarshal(w.Body.Bytes(), &v)
	return v
}

// FT47-04: the list carries the host's memory now only when it offers an
// Agent the system killed; a ptyd restart says nothing about memory.
func TestEndedListCarriesMemoryOnlyForKilledAgents(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	avail := 6.5
	reads := 0
	f.s.o.Memory = func() *model.EndMemory { reads++; return &model.EndMemory{AvailablePercent: &avail} }
	f.run(t, "a-restart", f.ws.ID, "claude", "sid-a", model.EndPTYDRestart, time.Hour, 1)
	if v := getEnded(t, f); v.Memory != nil || reads != 0 {
		t.Fatalf("restart only: memory %+v, %d reads", v.Memory, reads)
	}
	f.run(t, "b-kill", f.ws.ID, "claude", "sid-b", model.EndSignal(9), time.Hour, 2)
	v := getEnded(t, f)
	if v.Count != 2 || v.Memory == nil || v.Memory.AvailablePercent == nil || *v.Memory.AvailablePercent != avail {
		t.Fatalf("with a killed Agent: %+v", v)
	}
}

// A failed restart leaves the killed Agent's old output replayable. A
// successful retry leaves just the new terminal for that run.
func TestReopenKilledAgentClosesItsExitedTerminal(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	f.run(t, "a-kill", f.ws.ID, "claude", "sid-a", model.EndOOM, time.Hour, 1)
	pty := f.s.o.PTY()
	meta := func(run, launch string) json.RawMessage {
		b, _ := json.Marshal(agentMeta{Run: run, Launch: launch, Engine: "claude"})
		return b
	}
	dead, err := pty.Create(ptyd.CreateSpec{WS: f.ws.ID, CWD: f.root, Command: []string{"/bin/sh", "-c", "echo old-agent-output"}, Cols: 80, Rows: 24, Agent: meta("a-kill", "L-a-kill")})
	if err != nil {
		t.Fatal(err)
	}
	other, err := pty.Create(ptyd.CreateSpec{WS: f.ws.ID, CWD: f.root, Command: []string{"/bin/true"}, Cols: 80, Rows: 24, Agent: meta("b-other", "L-b-other")})
	if err != nil {
		t.Fatal(err)
	}
	waitExited(t, pty, dead.ID, other.ID)
	fail := true
	f.s.o.Launch = func(m model.Manifest, cli, ws, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		command := []string{"/bin/sleep", "30"}
		if fail {
			command = []string{filepath.Join(f.root, "missing-agent")}
		}
		return pty.Create(ptyd.CreateSpec{WS: ws, CWD: cwd, Command: command, Cols: 80, Rows: 24, Agent: meta(m.ID, m.LaunchID)})
	}
	if res := postEnded(t, f, map[string]any{"ws": f.ws.ID}); len(res.Failed) != 1 || len(res.Restored) != 0 || res.Failed[0].Code != "exec_not_found" {
		t.Fatalf("failed launch: %+v", res)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, _, err := pty.AttachWithContext(ctx, dead.ID, ptyd.AttachOptions{})
	if err != nil {
		t.Fatalf("attach to old replay after failed launch: %v", err)
	}
	defer stream.Close()
	var replay strings.Builder
	for {
		data, event, err := stream.Next()
		if err != nil {
			t.Fatalf("read old replay after failed launch: %v", err)
		}
		replay.Write(data)
		if event != nil && event.Type == "exit" {
			break
		}
	}
	if !strings.Contains(replay.String(), "old-agent-output") {
		t.Fatalf("old replay after failed launch: %q", replay.String())
	}
	if v := getEnded(t, f); v.Count != 1 || v.Agents[0].TerminalFrom != dead.ID {
		t.Fatalf("offered after the failed launch: %+v", v)
	}
	fail = false
	res := postEnded(t, f, map[string]any{"ws": f.ws.ID})
	if len(res.Restored) != 1 || len(res.Failed) != 0 || res.Restored[0].TerminalFrom != dead.ID {
		t.Fatalf("retry: %+v", res)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		ids := map[string][]string{}
		list, err := pty.List()
		if err != nil {
			t.Fatal(err)
		}
		for _, info := range list {
			if a := agentOf(ptyd.ManifestEntry{Agent: info.Agent}); a != nil {
				ids[a.Run] = append(ids[a.Run], info.ID)
			}
		}
		if len(ids["a-kill"]) == 1 && ids["a-kill"][0] == res.Restored[0].ID {
			if len(ids["b-other"]) != 1 {
				t.Fatalf("another run's exited terminal was closed: %v", ids)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("terminals of the reopened run: %v (new %s)", ids["a-kill"], res.Restored[0].ID)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestCloseExitedOnlyForRestoredRuns(t *testing.T) {
	restored := json.RawMessage(`{"run":"restored"}`)
	failed := json.RawMessage(`{"run":"failed"}`)
	before := []ptyd.Info{
		{ID: "old-restored", WS: "ws", Agent: restored},
		{ID: "old-failed", WS: "ws", Agent: failed},
		{ID: "live-restored", WS: "ws", Agent: restored, Alive: true},
		{ID: "outside-ws", WS: "other", Agent: restored},
	}
	var closed []string
	kill := func(id string) error {
		closed = append(closed, id)
		return nil
	}
	closeExited("ws", before, nil, kill)
	if len(closed) != 0 {
		t.Fatalf("closed terminals without a successful restart: %v", closed)
	}
	closeExited("ws", before, map[string]bool{"restored": true}, kill)
	if len(closed) != 1 || closed[0] != "old-restored" {
		t.Fatalf("closed terminals after a partial restart: %v", closed)
	}
}

func waitExited(t *testing.T, pty *ptyd.Client, ids ...string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for _, id := range ids {
		for {
			info, err := pty.Get(id)
			if err != nil {
				t.Fatal(err)
			}
			if !info.Alive {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("terminal %s still alive", id)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}
