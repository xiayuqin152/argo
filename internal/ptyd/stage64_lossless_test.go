package ptyd

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"loom/internal/herdrcore"
)

// Regression (H-03): when an orphaned idle ptyd exits because its socket was
// replaced by a new ptyd on the same canonical path, watchIdleUnlinkedSocket
// MUST call CloseDetach() (not Close()) over a real Unix herdr-core socket so
// it never sweeps and kills live terminals owned by the replacement ptyd.
func TestWatchIdleUnlinkedSocketUsesCloseDetachNeverSweepsReplacementTerminals(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	sock := filepath.Join(dir, SocketName)
	hcSock := filepath.Join(dir, "hc-real.sock")
	wantInst := instanceIDForSocket(sock)
	pid := os.Getpid()
	liveTerm := herdrcore.Terminal{
		Address: "t99",
		State:   "live",
		PID:     &pid,
		Labels: map[string]string{
			"argo.owned":    "1",
			"argo.instance": wantInst,
			"argo.id":       "live-on-replacement",
		},
	}

	var killedOrRemoved atomic.Int32
	(&hcPipeServer{reply: func(method string, _ json.RawMessage) any {
		switch method {
		case "terminal.list":
			return herdrcore.ListResult{Terminals: []herdrcore.Terminal{liveTerm}}
		case "terminal.get":
			return liveTerm
		case "terminal.kill", "terminal.rm", "server.stop":
			killedOrRemoved.Add(1)
			return map[string]any{"stopped": true}
		case "doc.get":
			return herdrcore.DocGetResult{}
		}
		return map[string]any{}
	}}).listenUnix(t, hcSock)

	b := newHCBackend("")
	b.sockPath, b.owned, b.resolved = hcSock, false, true
	s := NewServer()
	s.backend = b
	b.BindServer(s)
	s.socketWatchInterval = 15 * time.Millisecond
	if err := s.Listen(sock); err != nil {
		t.Fatal(err)
	}

	serveDone := make(chan error, 1)
	go func() { serveDone <- s.Serve() }()

	if err := os.Remove(sock); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sock, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("Serve returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		s.CloseDetach()
		<-serveDone
		t.Fatal("idle orphaned ptyd did not exit after socket replacement")
	}

	if got := killedOrRemoved.Load(); got != 0 {
		t.Fatalf("idle orphaned ptyd executed %d destructive herdr-core kill/rm/stop calls against replacement ptyd's terminals!", got)
	}
}

// Regression (H-06): attaching with a mismatched SinceEpoch (e.g. "legacy" or
// previous ptyd incarnation's StreamEpoch) MUST reject Resume:true even when
// 0 <= Since <= replay.End(), emitting a clean full reset snapshot instead.
func TestAttachStreamEpochPreventsCrossRestartMidBufferSplice(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	sock := filepath.Join(dir, SocketName)
	srv := NewServer()
	srv.backend = &detachTestBackend{}
	if err := srv.Listen(sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	go srv.Serve()

	cl := &Client{Socket: sock}
	info, err := cl.Create(CreateSpec{WS: "w1", CWD: dir, Command: []string{"/bin/sh"}})
	if err != nil {
		t.Fatal(err)
	}

	srv.mu.Lock()
	term := srv.terms[info.ID]
	srv.mu.Unlock()
	term.mu.Lock()
	term.replay.Write([]byte("hello world redraw stream\r\n"))
	term.vt.Feed([]byte("hello world redraw stream\r\n"))
	wantEpoch := term.streamEpoch
	term.mu.Unlock()
	if wantEpoch == "" {
		t.Fatal("expected non-empty streamEpoch on created terminal")
	}

	since := int64(5)
	s1, _, err := cl.AttachWith(info.ID, AttachOptions{Flow: true, Since: &since, SinceEpoch: "legacy"})
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Close()
	_, ev1, err := s1.Next()
	if err != nil || ev1 == nil || ev1.Type != "snapshot" {
		t.Fatalf("expected snapshot event, got ev=%+v err=%v", ev1, err)
	}
	if ev1.Resume {
		t.Fatalf("attach with mismatched SinceEpoch=\"legacy\" falsely returned Resume=true at offset %d", ev1.Offset)
	}
	if ev1.StreamEpoch != wantEpoch {
		t.Fatalf("StreamEpoch = %q, want %q", ev1.StreamEpoch, wantEpoch)
	}

	s2, _, err := cl.AttachWith(info.ID, AttachOptions{Flow: true, Since: &since, SinceEpoch: wantEpoch})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	_, ev2, err := s2.Next()
	if err != nil || ev2 == nil || ev2.Type != "snapshot" {
		t.Fatalf("expected snapshot event, got ev=%+v err=%v", ev2, err)
	}
	if !ev2.Resume || ev2.Offset != since || ev2.StreamEpoch != wantEpoch {
		t.Fatalf("attach with matching SinceEpoch did not resume: %+v", ev2)
	}
}

// Regression (H-05): unclaimed entries from a failed startup readopt must:
//   (1) return ErrUnavailable (not "terminal not found") on Get and AttachWithContext,
//   (2) block RestartIfIdle with ErrHasTerminals,
//   (3) be excluded from hcBackend.Close() sweep while non-unclaimed terminals ARE swept.
func TestUnclaimedEntriesReturnUnavailableBlockIdleRestartAndSurviveClose(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	sock := filepath.Join(dir, SocketName)
	inst := instanceIDForSocket(sock)
	pid := os.Getpid()

	unclaimedTerm := herdrcore.Terminal{
		Address: "t-unclaimed",
		State:   "live",
		PID:     &pid,
		Labels: map[string]string{
			"argo.owned":    "1",
			"argo.instance": inst,
			"argo.id":       "keep-me",
		},
	}
	sweepTerm := herdrcore.Terminal{
		Address: "t-sweep",
		State:   "live",
		PID:     &pid,
		Labels: map[string]string{
			"argo.owned":    "1",
			"argo.instance": inst,
			"argo.id":       "sweep-me",
		},
	}

	var rpcMu sync.Mutex
	var sweepCalls []string
	var listCalls atomic.Int32
	peer := hcPipe(t, func(method string, raw json.RawMessage) any {
		switch method {
		case "terminal.list":
			listCalls.Add(1)
			return herdrcore.ListResult{Terminals: []herdrcore.Terminal{unclaimedTerm, sweepTerm}}
		case "terminal.get":
			var p struct {
				Terminal string `json:"terminal"`
			}
			_ = json.Unmarshal(raw, &p)
			if p.Terminal == "t-unclaimed" {
				return unclaimedTerm
			}
			return sweepTerm
		case "terminal.kill", "terminal.rm":
			var p struct {
				Terminal string `json:"terminal"`
			}
			_ = json.Unmarshal(raw, &p)
			rpcMu.Lock()
			sweepCalls = append(sweepCalls, method+" "+p.Terminal)
			rpcMu.Unlock()
			return map[string]any{}
		case "doc.get":
			return herdrcore.DocGetResult{}
		}
		return map[string]any{}
	})

	_ = seedHCManifest(t, sock, ManifestEntry{ID: "keep-me", WS: "w1", CWD: dir})
	failOnce := atomic.Bool{}
	failOnce.Store(true)
	dial := func(ctx context.Context, s string) (net.Conn, error) {
		if failOnce.Load() {
			return nil, errors.New("transient herdr-core busy")
		}
		return peer(ctx, s)
	}

	b, opts := newHCPipeBackend(t, dial)
	probe, err := herdrcore.NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	b.probeClient = probe

	srv := NewServer()
	srv.backend = b
	b.BindServer(srv)
	if err := srv.Listen(sock); err != nil {
		t.Fatal(err)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve() }()
	var cleanOnce sync.Once
	shutdown := func() {
		cleanOnce.Do(func() {
			srv.Close()
			<-serveDone
		})
	}
	t.Cleanup(shutdown)

	cl := &Client{Socket: sock}
	if _, gerr := cl.Get("keep-me"); !errors.Is(gerr, ErrUnavailable) || NotFound(gerr) {
		t.Fatalf("Get(unclaimed) = %v, want ErrUnavailable (NOT NotFound)", gerr)
	}
	if _, _, aerr := cl.AttachWithContext(context.Background(), "keep-me", AttachOptions{}); !errors.Is(aerr, ErrUnavailable) || NotFound(aerr) {
		t.Fatalf("AttachWithContext(unclaimed) = %v, want ErrUnavailable (NOT NotFound)", aerr)
	}
	if rerr := cl.RestartIfIdle(func(int) error { t.Fatal("stop called with unclaimed terminal!"); return nil }); !errors.Is(rerr, ErrHasTerminals) {
		t.Fatalf("RestartIfIdle with unclaimed entry = %v, want ErrHasTerminals", rerr)
	}

	failOnce.Store(false)
	srv.stopPersist()
	b.close(func(o herdrcore.ClientOptions) (*herdrcore.Client, error) {
		o.DialFunc = dial
		return herdrcore.NewClient(o)
	})
	shutdown()

	if listCalls.Load() == 0 {
		t.Fatal("expected close sweep to call terminal.list")
	}
	rpcMu.Lock()
	gotSweep := slices.Clone(sweepCalls)
	rpcMu.Unlock()
	wantSweep := []string{"terminal.kill t-sweep", "terminal.rm t-sweep"}
	if !slices.Equal(gotSweep, wantSweep) {
		t.Fatalf("close sweep calls = %v, want %v (unclaimed t-unclaimed must survive untouched)", gotSweep, wantSweep)
	}
}

// Regression (H-15): dropping observation resets cached capability flags and
// SetCapabilitiesObserver fires across real legacy -> upgraded -> downgraded transitions.
func TestObservationResetsCapabilitiesAndNotifiesOnUpgrade(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	sock := filepath.Join(dir, SocketName)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var upgraded atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var hello Request
				if readJSON(c, &hello) != nil {
					return
				}
				up := upgraded.Load()
				pid := 1001
				if up {
					pid = 1002
				}
				if WriteJSON(c, Response{OK: true, Version: Version, PID: pid, DocEvents: up, DetachShutdown: up}) != nil {
					return
				}
				for {
					var req Request
					if readJSON(c, &req) != nil {
						return
					}
					if WriteJSON(c, Response{OK: true, Terminals: []Info{}}) != nil {
						return
					}
				}
			}(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})

	var totalNotified, upgradeNotified atomic.Int32
	cl := &Client{Socket: sock}
	cl.SetCapabilitiesObserver(func(hello Response) {
		totalNotified.Add(1)
		if hello.DocEvents && hello.DetachShutdown {
			upgradeNotified.Add(1)
		}
	})
	stopObs, err := cl.Observe()
	if err != nil {
		t.Fatal(err)
	}
	defer stopObs()

	if totalNotified.Load() != 0 || cl.SupportsDocEvents() || cl.SupportsDetachShutdown() {
		t.Fatalf("legacy phase: notified=%d doc=%v detach=%v", totalNotified.Load(), cl.SupportsDocEvents(), cl.SupportsDetachShutdown())
	}

	// Upgrade daemon capabilities and reconnect via List().
	upgraded.Store(true)
	cl.invalidateObservation()
	if _, err := cl.List(); err != nil {
		t.Fatal(err)
	}
	if totalNotified.Load() != 1 || upgradeNotified.Load() != 1 || !cl.SupportsDocEvents() || !cl.SupportsDetachShutdown() {
		t.Fatalf("upgrade phase: total=%d upgrade=%d doc=%v detach=%v", totalNotified.Load(), upgradeNotified.Load(), cl.SupportsDocEvents(), cl.SupportsDetachShutdown())
	}

	// Verify dropLocked clears observation booleans while handoffActive preserves SupportsDetachShutdown().
	cl.beginHandoff()
	cl.invalidateObservation()
	if o := cl.observationSession(); o != nil {
		o.mu.Lock()
		stale := o.docEvents || o.detachShutdown
		o.mu.Unlock()
		if stale {
			t.Fatal("dropLocked left stale capability booleans on observation")
		}
	}
	if !cl.SupportsDetachShutdown() {
		t.Fatal("expected SupportsDetachShutdown to stay true during active handoff")
	}
	cl.endHandoff()
}

// Regression (H-02 / Finding [2], [9], [19]): verify .argo-hc-start.lock HotRestart
// protection, handoff marker token rollback on RemoteError refusal, and ShellEnv sanitization.
func TestStartLockHeldHandoffMarkerRollbackAndShellEnvSanitize(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	hcSock := filepath.Join(dir, "default.sock")
	lockFile, err := os.OpenFile(herdrcore.StartLockPath(hcSock), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if !herdrcore.StartLockHeld(hcSock) {
		t.Fatal("expected StartLockHeld=true while LOCK_EX is held on .argo-hc-start.lock")
	}
	_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
	if herdrcore.StartLockHeld(hcSock) {
		t.Fatal("expected StartLockHeld=false after LOCK_UN")
	}

	// Refused detach-shutdown (*RemoteError) must clear its own handoff marker.
	pSock := filepath.Join(dir, SocketName)
	ln, err := net.Listen("unix", pSock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var hello Request
		_ = readJSON(conn, &hello)
		_ = WriteJSON(conn, Response{OK: true, Version: Version, PID: 7777, DocEvents: true, DetachShutdown: true})
		var req Request
		_ = readJSON(conn, &req)
		_ = WriteJSON(conn, Response{Error: `unknown op "detach-shutdown"`})
	}()
	cl := &Client{Socket: pSock}
	if err := cl.DetachShutdownPID(context.Background(), 7777); err == nil {
		t.Fatal("expected RemoteError refusal")
	}
	if ConsumeLosslessHandoff(pSock, 7777, time.Minute) {
		t.Fatal("refused DetachShutdownPID left stale handoff marker on disk")
	}

	// ShellEnv sanitizer strips credentials while preserving worktree/browser vars.
	gotEnv := sanitizeManifestShellEnv([]string{
		"ARGO_PORT=19000",
		"BROWSER=/usr/bin/open",
		"GITHUB_TOKEN=secret-val",
		"OPENAI_API_KEY=sk-123",
		"MY_SECRET=nope",
		"malformed_no_eq",
	})
	if !slices.Equal(gotEnv, []string{"ARGO_PORT=19000", "BROWSER=/usr/bin/open"}) {
		t.Fatalf("sanitizeManifestShellEnv = %v", gotEnv)
	}
}
