package supervise

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
	// Forged Status.Supervisor matching serve's supervisor from a different
	// kernel-verified socket peer must be rejected and blame req.Peer, not
	// st.Supervisor.
	spoof := reportReq(t, Status{Supervisor: 4242, Restarts: 99})
	spoof.Peer = 7777
	if _, err := s.report(context.Background(), spoof); err == nil {
		t.Fatal("accepted a forged report from a mismatched socket peer")
	} else if control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "pid 7777") || strings.Contains(err.Error(), "pid 4242") {
		t.Fatalf("unexpected peer-mismatch error: %v (code %d)", err, control.ExitCode(err))
	}
	if v := s.View(); v.Status == nil || v.Status.Restarts != 2 {
		t.Fatalf("view overwritten by spoofed peer: %+v", v)
	}
	// Matching kernel-verified socket peer succeeds.
	matching := reportReq(t, Status{Supervisor: 4242, Restarts: 3})
	matching.Peer = 4242
	if _, err := s.report(context.Background(), matching); err != nil {
		t.Fatalf("matching peer rejected: %v", err)
	}
	if v := s.View(); v.Status == nil || v.Status.Restarts != 3 {
		t.Fatalf("view after matching peer: %+v", v)
	}
	direct := NewService(dir, 0)
	if _, err := direct.report(context.Background(), reportReq(t, Status{Supervisor: 0})); err == nil {
		t.Fatal("an unsupervised serve accepted a report")
	}
	directPeer := reportReq(t, Status{Supervisor: 0})
	directPeer.Peer = 7777
	if _, err := direct.report(context.Background(), directPeer); err == nil || !strings.Contains(err.Error(), "pid 7777") {
		t.Fatalf("unsupervised serve peer error = %v, want pid 7777", err)
	}
}

// Report must not attach inherited outer LOOM_* caller claims, and a real
// control socket call whose kernel peer differs from Service.supervisor must
// still fail closed in Service.report even without a gate.
func TestReportOmitsAmbientClaimsAndChecksSocketPeer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sdir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "supervise")
	me := os.Getpid()

	srv := control.NewServer()
	var seen control.Request
	srv.SetGate(func(_ int, req *control.Request) error {
		seen = *req
		return nil
	})
	svc := NewService(sdir, me)
	svc.RegisterControl(srv)
	sock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Listen(sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	t.Setenv("LOOM_RUN_ID", "outer-run")
	t.Setenv("LOOM_TERMINAL_ID", "outer-term")
	t.Setenv("LOOM_TASK_ID", "outer-task")

	if err := Report(context.Background(), Status{Supervisor: me, Serve: me, Restarts: 5}); err != nil {
		t.Fatalf("Report with inherited LOOM_* env failed: %v", err)
	}
	if seen.Run != "" || seen.Terminal != "" || seen.Task != "" {
		t.Fatalf("Report attached ambient caller claims: %+v", seen)
	}
	if v := svc.View(); v.Status == nil || v.Status.Restarts != 5 {
		t.Fatalf("view after Report: %+v", v)
	}

	// Verify defense-in-depth when a real socket caller spoofs Status.Supervisor
	// against a Service supervised by a different PID (no ControlGate).
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	otherPID := me + 1
	srv2 := control.NewServer()
	svc2 := NewService(sdir, otherPID)
	svc2.RegisterControl(srv2)
	if err := srv2.Listen(sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv2.Close() })

	err = Report(context.Background(), Status{Supervisor: otherPID, Serve: me, Restarts: 99})
	if err == nil {
		t.Fatal("spoofed socket Report bypassed Service.report peer check")
	}
	if control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), fmt.Sprintf("pid %d", me)) {
		t.Fatalf("spoofed socket Report error = %v (code %d), want pid %d", err, control.ExitCode(err), me)
	}
	if v := svc2.View(); v.Status != nil {
		t.Fatalf("spoofed socket Report overwrote view: %+v", v)
	}
}

// Notify must not attach inherited outer LOOM_* caller claims that ControlGate
// would reject as mismatched run/terminal/task identity.
func TestNotifyOmitsAmbientClaims(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	srv := control.NewServer()
	var seen control.Request
	var gotParams map[string]string
	srv.SetGate(func(_ int, req *control.Request) error {
		seen = *req
		if req.Run != "" || req.Terminal != "" || req.Task != "" {
			return &control.Error{Msg: "unexpected ambient caller claim", Code: control.CodeUsage}
		}
		return nil
	})
	srv.Handle("ui.notify", func(_ context.Context, req control.Request) (any, error) {
		if err := json.Unmarshal(req.Params, &gotParams); err != nil {
			return nil, err
		}
		return map[string]bool{"ok": true}, nil
	})
	sock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Listen(sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	t.Setenv("LOOM_RUN_ID", "outer-run")
	t.Setenv("LOOM_TERMINAL_ID", "outer-term")
	t.Setenv("LOOM_TASK_ID", "outer-task")

	if err := Notify(context.Background(), Event{ID: "ev-crash-1", Kind: KindCrash, Message: "serve crashed"}); err != nil {
		t.Fatalf("Notify with inherited LOOM_* env failed: %v", err)
	}
	if seen.Method != "ui.notify" || seen.Run != "" || seen.Terminal != "" || seen.Task != "" {
		t.Fatalf("Notify attached ambient caller claims: %+v", seen)
	}
	if gotParams["id"] != "ev-crash-1" || gotParams["body"] != "serve crashed" || gotParams["title"] != "argo serve 已自动重启" {
		t.Fatalf("Notify params = %+v", gotParams)
	}
}

// Without a report the view falls back to the recorded events.
func TestViewReadsRecordedEvents(t *testing.T) {
	sup := newRecordingSupervisor(t)
	dir := sup.o.StateDir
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
