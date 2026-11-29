package restore

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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

// A killed Agent's exited terminal is still in ptyd. Reopening its run closes
// it first, so the run ends up with one (live) terminal; a launch that fails
// in between leaves the run offered, and the retry still ends with one.
func TestReopenKilledAgentClosesItsExitedTerminal(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	f.run(t, "a-kill", f.ws.ID, "claude", "sid-a", model.EndOOM, time.Hour, 1)
	pty := f.s.o.PTY()
	meta := func(run string) json.RawMessage {
		b, _ := json.Marshal(agentMeta{Run: run, Engine: "claude"})
		return b
	}
	dead, err := pty.Create(ptyd.CreateSpec{WS: f.ws.ID, CWD: f.root, Command: []string{"/bin/true"}, Cols: 80, Rows: 24, Agent: meta("a-kill")})
	if err != nil {
		t.Fatal(err)
	}
	other, err := pty.Create(ptyd.CreateSpec{WS: f.ws.ID, CWD: f.root, Command: []string{"/bin/true"}, Cols: 80, Rows: 24, Agent: meta("b-other")})
	if err != nil {
		t.Fatal(err)
	}
	waitExited(t, pty, dead.ID, other.ID)
	fail := true
	f.s.o.Launch = func(m model.Manifest, cli, ws, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		if fail {
			return ptyd.Info{}, errors.New("ptyd 没有响应")
		}
		return pty.Create(ptyd.CreateSpec{WS: ws, CWD: cwd, Command: []string{"/bin/sleep", "30"}, Cols: 80, Rows: 24, Agent: meta(m.ID)})
	}
	if res := postEnded(t, f, map[string]any{"ws": f.ws.ID}); len(res.Failed) != 1 {
		t.Fatalf("failed launch: %+v", res)
	}
	if v := getEnded(t, f); v.Count != 1 {
		t.Fatalf("offered after the failed launch: %+v", v)
	}
	fail = false
	res := postEnded(t, f, map[string]any{"ws": f.ws.ID})
	if len(res.Restored) != 1 {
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
