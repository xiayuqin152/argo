package supervise

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"loom/internal/control"
)

func reportReq(t *testing.T, st Status) control.Request {
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	return control.Request{Method: MethodReport, Params: b}
}

// Only the supervisor named in serve's environment may report; serve run
// directly accepts no report at all.
func TestReportOnlyFromOwnSupervisor(t *testing.T) {
	dir := t.TempDir()
	s := NewService(dir, 4242)
	if _, err := s.report(context.Background(), reportReq(t, Status{Supervisor: 999, Restarts: 7})); err == nil {
		t.Fatal("accepted a report from another pid")
	}
	if v := s.View(); v.Status != nil || !v.Supervised {
		t.Fatalf("view after a foreign report: %+v", v)
	}
	if _, err := s.report(context.Background(), reportReq(t, Status{Supervisor: 4242, Restarts: 2})); err != nil {
		t.Fatal(err)
	}
	if v := s.View(); v.Status == nil || v.Status.Restarts != 2 {
		t.Fatalf("view: %+v", v)
	}
	direct := NewService(dir, 0)
	if _, err := direct.report(context.Background(), reportReq(t, Status{Supervisor: 0})); err == nil {
		t.Fatal("an unsupervised serve accepted a report")
	}
}

// Without a report the view falls back to the recorded events.
func TestViewReadsRecordedEvents(t *testing.T) {
	dir := t.TempDir()
	f := newFixture(t, "ok")
	f.o.StateDir = dir
	sup := &supervisor{o: f.o}
	sup.o.defaults()
	sup.record(Event{Kind: KindRollback, Message: "rolled back"})
	rec := httptest.NewRecorder()
	mux := http.NewServeMux()
	NewService(dir, 0).Register(mux)
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/supervise", nil))
	var v View
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil || v.Supervised || len(v.Events) != 1 || v.Events[0].Kind != KindRollback {
		t.Fatalf("view %s %v", rec.Body, err)
	}
	if info, err := os.Stat(EventsFile(dir)); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("events.jsonl %v %v", info, err)
	}
}

func TestLockIsExclusive(t *testing.T) {
	dir := t.TempDir()
	f, err := Lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if pid, err := RunningPID(dir); err != nil || pid != os.Getpid() {
		t.Fatalf("RunningPID = %d, %v", pid, err)
	}
	if start, err := Start(dir); err != nil || start == "" {
		t.Fatalf("Start = %q, %v", start, err)
	}
	if exe, err := Exec(dir); err != nil || exe == "" {
		t.Fatalf("Exec = %q, %v", exe, err)
	}
	// flock is per open file: a second Lock in this process conflicts too.
	if g, err := Lock(dir); err == nil {
		g.Close()
		t.Fatal("second lock taken")
	}
	f.Close()
	if pid, err := RunningPID(dir); err != nil || pid != 0 {
		t.Fatalf("after unlock: pid=%d, %v", pid, err)
	}
}
