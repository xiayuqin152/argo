package server

import (
	"path/filepath"
	"testing"

	"loom/internal/ptyd"
)

func TestServerObservationCloseLeavesSharedClientAndTerminalsAlive(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	client := e.s.PTY
	term, err := client.Create(ptyd.CreateSpec{CWD: e.home, Command: []string{"/bin/cat"}})
	if err != nil {
		t.Fatal(err)
	}
	// Existing tests deliberately replace the exported PTY dependency.
	// Close must still release the observation it originally acquired.
	e.s.PTY = &ptyd.Client{Socket: filepath.Join(e.home, "missing.sock")}
	if err := e.s.Close(); err != nil {
		t.Fatal(err)
	}
	if info, err := client.Get(term.ID); err != nil || !info.Alive {
		t.Fatalf("API Close ended terminal or disabled shared Client: %+v %v", info, err)
	}
	closeObservation, err := client.Observe()
	if err != nil {
		t.Fatalf("original observation owner was not released: %v", err)
	}
	closeObservation()
}

func TestServerObservationEagerFailureAndNilPTY(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	bad := &ptyd.Client{Socket: filepath.Join(e.home, "missing.sock")}
	if s, err := New(testToken, e.s.WS, bad, e.s.Web, "/bin/false"); err == nil {
		s.Close()
		t.Fatal("server construction deferred or swallowed the failed real hello")
	}
	// The index bridge constructs a server without terminal services.
	s, err := New(testToken, e.s.WS, nil, e.s.Web, "/bin/false")
	if err != nil {
		t.Fatalf("nil PTY construction: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}
