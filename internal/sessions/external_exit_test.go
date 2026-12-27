package sessions

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/procid"
)

func TestExternalRetainsObservedExitBeyondOldTranscript(t *testing.T) {
	ix, home, _ := newIndex(t)
	now := time.Now().UTC()
	cwd := "/work/worker"
	path := liveRecord(t, filepath.Join(home, ".claude"), cwd, sidBusy, "worker")
	old := now.Add(-45 * time.Minute)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	register(t, filepath.Join(home, ".claude"), 101, map[string]any{"sessionId": sidBusy, "cwd": cwd, "procStart": "s101", "updatedAt": old.UnixMilli(), "statusUpdatedAt": old.UnixMilli(), "status": "busy", "entrypoint": "sdk-cli"})
	table := fakeProcesses(t, procid.Info{PID: 101, PPID: 1, PGID: 101, Session: 101, Name: "claude", Start: "s101"})
	src := NewLive(ix)
	rep, err := src.External(context.Background(), nil, now)
	if err != nil || len(rep.Sessions) != 1 || !rep.Sessions[0].Live {
		t.Fatal("worker was not observed", rep, err)
	}
	delete(table, 101)
	endedAt := now.Add(5 * time.Second)
	rep, err = src.External(context.Background(), nil, endedAt)
	if err != nil || len(rep.Sessions) != 1 || rep.Sessions[0].Live || !rep.Sessions[0].EndedAt.Equal(endedAt) || rep.Sessions[0].Transcript != path || rep.Sessions[0].Entrypoint != "sdk-cli" {
		t.Fatal("observed exit lost its identity or timestamp", rep, err)
	}
	rep, err = src.External(context.Background(), nil, endedAt.Add(20*time.Minute))
	if err != nil || len(rep.Sessions) != 1 || !rep.Sessions[0].EndedAt.Equal(endedAt) {
		t.Fatal("exit retention slid on observation", rep, err)
	}
	// The record's age does not reset the in-memory exit; the exit's own
	// retention expires. A daemon restart has no remembered process evidence.
	rep, err = src.External(context.Background(), nil, endedAt.Add(RecentlyEnded+time.Second))
	if err != nil || len(rep.Sessions) != 0 {
		t.Fatal("exit survived the retention window", rep, err)
	}
	fresh := NewLive(ix)
	rep, err = fresh.External(context.Background(), nil, endedAt)
	if err != nil || len(rep.Sessions) != 0 {
		t.Fatal("restart invented observed exits", rep, err)
	}
	// A resumed/adopted session has a new Argo owner and withdraws the old row.
	row := External{Engine: "claude", ID: sidBusy, Home: filepath.Join(home, ".claude"), Live: true, Transcript: path}
	src.recent = map[sourceKey]External{row.sourceKey(): row}
	rep, err = src.External(context.Background(), []providers.ArgoSession{{Engine: "claude", ID: sidBusy, Active: true}}, endedAt)
	if err != nil || len(rep.Sessions) != 0 || len(src.recent) != 0 {
		t.Fatal("resumed worker retained external ownership", rep, err)
	}
}

func TestExternalRebindingInALiveCLIDoesNotInventAnExit(t *testing.T) {
	ix, home, _ := newIndex(t)
	now := time.Now().UTC()
	cwd := "/work/worker"
	nativeHome := filepath.Join(home, ".claude")
	first := liveRecord(t, nativeHome, cwd, sidBusy, "first")
	second := liveRecord(t, nativeHome, cwd, sidIdle, "second")
	fakeProcesses(t, procid.Info{PID: 101, PPID: 1, PGID: 101, Session: 101, Name: "claude", Start: "s101"})
	set := func(id string) {
		fields := map[string]any{"sessionId": id, "cwd": cwd, "procStart": "s101", "updatedAt": now.UnixMilli()}
		if id == sidIdle {
			fields["waitingFor"] = "new native binding"
		} // force a changed registry size, even on one filesystem mtime tick
		register(t, filepath.Join(home, ".claude"), 101, fields)
	}
	set(sidBusy)
	src := NewLive(ix)
	if _, err := src.External(context.Background(), nil, now); err != nil {
		t.Fatal(err)
	}
	set(sidIdle)
	rep, err := src.External(context.Background(), nil, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rep.Sessions {
		if !r.EndedAt.IsZero() {
			t.Fatalf("a session switch became an exit: %+v", r)
		}
	}
	if _, retained := src.recent[sourceKey{"claude", sidBusy, nativeHome, first}]; retained {
		t.Fatal("old binding retained after a live /clear")
	}
	if r, ok := src.recent[sourceKey{"claude", sidIdle, nativeHome, second}]; !ok || !r.Live {
		t.Fatal("new native session did not replace the binding")
	}
}
