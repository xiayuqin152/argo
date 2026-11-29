package server

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

// waitFirstRead starts run's first transcript read and waits for it. Listings
// (/api/attention, /api/agents, the poll) skip a run whose first read is still
// going after listLoadWait/firstLoadWait and report it later, which a busy
// machine reaches; a test that expects a run in the next listing waits here.
func waitFirstRead(t *testing.T, h *agentHub, run string) {
	t.Helper()
	entry, err := h.entry(run)
	if err != nil {
		t.Fatal(err)
	}
	h.readAll(entry)
	select {
	case <-entry.ready:
	case <-time.After(5 * time.Second):
		t.Fatalf("first transcript read of %s did not finish", run)
	}
}

// A long-lived Codex rollout is parsed from offset 0 on the first view. That
// read must not run in the serial Agent poll: while it is in flight the other
// Agents' state updates have to keep flowing.
func TestFirstLoadOfAHugeRolloutDoesNotBlockOtherAgents(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	writeRun := func(id string) model.Manifest {
		t.Helper()
		dir := t.TempDir()
		path := filepath.Join(dir, "rollout.jsonl")
		body := `{"type":"session_meta","payload":{"id":"` + id + `","session_id":"` + id + `"}}` + "\n" +
			`{"timestamp":"2026-11-01T10:00:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t1"}}` + "\n" +
			`{"timestamp":"2026-11-01T10:00:01Z","type":"event_msg","payload":{"type":"task_complete","last_agent_message":"done"}}` + "\n"
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		m := model.Manifest{ID: store.NewID(), RootSessionID: id, Transcript: path, NativeHome: dir, Profile: model.Profile{Engine: "codex"}}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	big := writeRun("01a08f44-4c96-7df0-9d4a-e4d99c22aea8")
	small := writeRun("01b08f44-4c96-7df0-9d4a-e4d99c22aea9")

	// Hold the big run's first read in flight, as a multi-gigabyte rollout
	// would, and let the test drive the poll.
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	old := wholeLoad.Load()
	t.Cleanup(func() { wholeLoad.Store(old) })
	held := func(l *providers.Loader, m model.Manifest) model.Snapshot {
		if m.ID == big.ID {
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
		}
		return defaultWholeLoad(l, m)
	}
	wholeLoad.Store(&held)

	h := e.s.agents
	ready := func(run string) bool { return h.ensureLoadedBy(run, time.Now().Add(firstLoadWait)) }
	start := time.Now()
	if ready(big.ID) {
		t.Fatal("the big run was reported ready before its read finished")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("starting the background read blocked for %s", elapsed)
	}
	<-started
	// The same poll iteration still serves the other run: its own first read
	// is small and finishes while the big read is held.
	waitReady := func(run string) {
		t.Helper()
		deadline := time.Now().Add(time.Second)
		for !ready(run) {
			if time.Now().After(deadline) {
				t.Fatalf("run %s never became ready while the big read was held", run)
			}
			time.Sleep(time.Millisecond)
		}
	}
	smallStart := time.Now()
	waitReady(small.ID)
	if elapsed := time.Since(smallStart); elapsed > time.Second {
		t.Fatalf("the small run waited %s for the big read", elapsed)
	}
	if v, err := h.team(small.ID, ""); err != nil || v.State != "done" {
		t.Fatalf("small run view: %+v %v", v.View, err)
	}
	// A second need must not start a second read of the held run.
	if ready(big.ID) {
		t.Fatal("the big run became ready while its read was held")
	}
	unblock()
	waitReady(big.ID)
	if v, err := h.team(big.ID, ""); err != nil || v.State != "done" {
		t.Fatalf("big run view: %+v %v", v.View, err)
	}
}
