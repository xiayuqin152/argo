package sessions

import (
	"context"
	"io"
	"os"
	"sync"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/procid"
)

// ExternalProcessFixture feeds the real shared scanner a single synthetic
// process and a proven binding. It never enumerates the developer's CLIs.
// Exported only in the test build for the scanner -> server -> notify test.
func ExternalProcessFixture(t *testing.T, session providers.ManualSession) func(bool) {
	t.Helper()
	fakeProcesses(t, procid.Info{PID: 61, PPID: 1, PGID: 61, Name: "codex", Argv: []string{"codex"}, Start: "fixture-start"})
	list, bind := listPIDs, bindSession
	session.PID = 61
	available := true
	listPIDs = func() (procid.Listing, bool) {
		if !available {
			return procid.Listing{}, false
		}
		return list()
	}
	bindSession = func(engine string, processes []providers.ForegroundProcess) (providers.ManualSession, bool) {
		return session, engine == "codex" && len(processes) == 1 && processes[0].PID == 61
	}
	t.Cleanup(func() { listPIDs, bindSession = list, bind })
	return func(ok bool) { available = ok }
}

// ExternalColdFixture isolates the real Live/server pipeline to one registry
// and blocks only the private transcript's actual Index reader.
func ExternalColdFixture(t *testing.T, home, id, cwd string) (<-chan struct{}, func()) {
	t.Helper()
	fakeProcesses(t, procid.Info{PID: 101, PPID: 1, PGID: 101, Session: 101, Name: "claude", Start: "s101"})
	liveRecord(t, home, cwd, id, "complete title")
	started, release := make(chan struct{}), make(chan struct{})
	old := recordReader
	var admission sync.Once
	recordReader = func(f *os.File) io.Reader {
		first := false
		admission.Do(func() { first = true })
		if !first {
			return f
		}
		return &coldRecordReader{ctx: context.Background(), file: f, started: started, release: release}
	}
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(func() { unblock(); recordReader = old })
	return started, unblock
}

func ExternalRegistration(t *testing.T, home, id, cwd, status, question string, at int64) {
	register(t, home, 101, map[string]any{"sessionId": id, "procStart": "s101", "cwd": cwd, "status": status, "waitingFor": question, "statusUpdatedAt": at, "updatedAt": at})
}
