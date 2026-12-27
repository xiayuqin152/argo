package ptyd

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/herdrcore"
	"loom/internal/procid"
)

// Regression for ptyd-create-releases-start-gate-before-manifest-flush-and-shutdown-check:
// Non-viewer Server.create() must hold HoldStartGate and register s.creating[id]
// unconditionally so the child remains paused until !s.closed is verified,
// s.terms[id] is registered, s.flushPersist() has written the terminal into
// ptyd-v1-terminals.json, and readLoop/waitLoop/inputLoop are launched.
func TestServerCreateNonViewerHoldsStartGateUntilManifestFlushAndShutdownCheck(t *testing.T) {
	t.Parallel()

	t.Run("non_viewer_holds_gate_until_terms_manifest_flush_and_unblocks_lookup", func(t *testing.T) {
		t.Parallel()

		dir := shortTemp(t)
		sock := filepath.Join(dir, SocketName)
		srv := NewServer()
		if err := srv.Listen(sock); err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer srv.Close()

		// Swap in mockCreateBackend while keeping the live persister from Listen().
		srv.mu.Lock()
		oldBackend := srv.backend
		inStart := make(chan sessionStartSpec, 1)
		proceedStart := make(chan struct{})
		gateReleased := make(chan struct{}, 1)
		var registeredAtGate atomic.Bool
		var manifestHasIDAtGate atomic.Bool
		var sess *mockCreateSession
		srv.backend = &mockCreateBackend{
			startFn: func(spec sessionStartSpec) (ptySession, error) {
				inStart <- spec
				<-proceedStart
				sess = newMockCreateSession(os.Getpid(), func() {
					srv.mu.Lock()
					_, ok := srv.terms[spec.ID]
					srv.mu.Unlock()
					registeredAtGate.Store(ok)

					raw, err := os.ReadFile(PathsFor(sock).Manifest)
					if err == nil {
						var mf manifestFile
						if json.Unmarshal(raw, &mf) == nil {
							for _, entry := range mf.Terminals {
								if entry.ID == spec.ID {
									manifestHasIDAtGate.Store(true)
									break
								}
							}
						}
					}
					gateReleased <- struct{}{}
				})
				return sess, nil
			},
		}
		srv.mu.Unlock()
		if oldBackend != nil {
			oldBackend.Close()
		}

		createRes := make(chan struct {
			term *terminal
			err  error
		}, 1)
		go func() {
			term, err := srv.create(CreateSpec{
				CWD:         dir,
				AwaitViewer: false,
				Command:     []string{"/bin/sh", "-c", "sleep 30"},
			})
			createRes <- struct {
				term *terminal
				err  error
			}{term, err}
		}()

		var spec sessionStartSpec
		select {
		case spec = <-inStart:
		case <-time.After(2 * time.Second):
			t.Fatal("non-viewer create did not reach backend.Start")
		}
		if !spec.HoldStartGate {
			t.Fatal("expected HoldStartGate=true for non-viewer create")
		}

		// Concurrent lookup(spec.ID) while backend.Start is in flight must block on
		// s.creating[spec.ID] instead of failing with "terminal not found".
		lookupRes := make(chan struct {
			term *terminal
			err  error
		}, 1)
		go func() {
			term, err := srv.lookup(spec.ID)
			lookupRes <- struct {
				term *terminal
				err  error
			}{term, err}
		}()
		select {
		case res := <-lookupRes:
			close(proceedStart)
			t.Fatalf("lookup(%s) returned prematurely during non-viewer create: %+v", spec.ID, res)
		case <-time.After(40 * time.Millisecond):
		}

		close(proceedStart)
		res := <-createRes
		if res.err != nil || res.term == nil || res.term.meta.ID != spec.ID {
			t.Fatalf("non-viewer create failed: %+v", res)
		}
		select {
		case <-gateReleased:
		case <-time.After(2 * time.Second):
			t.Fatal("ReleaseStartGate was never called for non-viewer create")
		}
		if !registeredAtGate.Load() {
			t.Fatal("ReleaseStartGate ran before s.terms[id] was registered")
		}
		if !manifestHasIDAtGate.Load() {
			t.Fatalf("ReleaseStartGate ran before %s flushed terminal %s", PathsFor(sock).Manifest, spec.ID)
		}
		select {
		case <-sess.readStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("readLoop did not start")
		}
		select {
		case lres := <-lookupRes:
			if lres.err != nil || lres.term != res.term {
				t.Fatalf("waiting lookup(%s) = (%v, %v), want %v", spec.ID, lres.term, lres.err, res.term)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("waiting lookup did not unblock after non-viewer create finished")
		}
		srv.mu.Lock()
		_, stillCreating := srv.creating[spec.ID]
		srv.mu.Unlock()
		if stillCreating {
			t.Fatalf("s.creating[%s] leaked after create completed", spec.ID)
		}
		res.term.close()
	})

	t.Run("non_viewer_backend_start_error_cleans_creating_and_unblocks_lookup", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		srv := NewServer()
		defer srv.Close()

		inStart := make(chan string, 1)
		proceedStart := make(chan struct{})
		wantErr := errors.New("synthetic start failure")
		srv.mu.Lock()
		srv.backend = &mockCreateBackend{
			startFn: func(spec sessionStartSpec) (ptySession, error) {
				if !spec.HoldStartGate {
					return nil, errors.New("expected HoldStartGate=true")
				}
				inStart <- spec.ID
				<-proceedStart
				return nil, wantErr
			},
		}
		srv.mu.Unlock()

		createErr := make(chan error, 1)
		go func() {
			_, err := srv.create(CreateSpec{
				CWD:         dir,
				AwaitViewer: false,
				Command:     []string{"/bin/sh", "-c", "sleep 30"},
			})
			createErr <- err
		}()

		id := <-inStart
		lookupErr := make(chan error, 1)
		go func() {
			_, err := srv.lookup(id)
			lookupErr <- err
		}()
		time.Sleep(30 * time.Millisecond)

		close(proceedStart)
		if err := <-createErr; !errors.Is(err, wantErr) {
			t.Fatalf("create err = %v, want %v", err, wantErr)
		}
		select {
		case err := <-lookupErr:
			if err == nil {
				t.Fatal("lookup unexpectedly succeeded after backend.Start failed")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("lookup hung after backend.Start failed")
		}
		srv.mu.Lock()
		leaked := len(srv.creating)
		srv.mu.Unlock()
		if leaked != 0 {
			t.Fatalf("leaked %d entries in s.creating after start error", leaked)
		}
	})

	t.Run("non_viewer_racing_shutdown_kills_paused_shell_before_gate_release", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			name   string
			detach bool
		}{
			{name: "Close", detach: false},
			{name: "CloseDetach", detach: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				dir := shortTemp(t)
				sock := filepath.Join(dir, SocketName)
				hcSock := filepath.Join(dir, "race-nonviewer-hc.sock")
				t.Cleanup(func() { stopTestHCSocket(hcSock) })

				marker := filepath.Join(dir, "nonviewer-exec-ran")
				script := filepath.Join(dir, "nonviewer-cmd.sh")
				if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch '"+marker+"'\nsleep 30\n"), 0700); err != nil {
					t.Fatal(err)
				}

				srv := NewServer()
				if err := srv.Listen(sock); err != nil {
					t.Fatalf("Listen: %v", err)
				}

				hcb := newHCBackend(instanceIDForSocket(sock))
				hcb.sockPath = hcSock
				hcb.owned = true
				hcb.resolved = true
				hcb.BindServer(srv)
				wrapped := &raceShutdownBackend{
					inner:        hcb,
					started:      make(chan ptySession, 1),
					releaseStart: make(chan struct{}),
				}
				srv.mu.Lock()
				srv.backend = wrapped
				srv.mu.Unlock()

				serveDone := make(chan struct{})
				go func() {
					defer close(serveDone)
					_ = srv.Serve()
				}()
				t.Cleanup(func() {
					select {
					case <-wrapped.releaseStart:
					default:
						close(wrapped.releaseStart)
					}
					srv.Close()
					<-serveDone
				})

				client := &Client{Socket: sock}
				createErrCh := make(chan error, 1)
				go func() {
					_, err := client.Create(CreateSpec{
						CWD:         dir,
						AwaitViewer: false,
						Command:     []string{script},
					})
					createErrCh <- err
				}()

				var sess ptySession
				select {
				case sess = <-wrapped.started:
				case err := <-createErrCh:
					t.Fatalf("non-viewer Create failed before reaching Start barrier: %v", err)
				case <-time.After(10 * time.Second):
					t.Fatal("non-viewer Create did not finish inner hcBackend.Start")
				}
				pid := sess.PID()
				startTok := procid.Start(pid)
				if pid <= 0 || startTok == "" {
					t.Fatalf("unexpected child pid=%d start=%q", pid, startTok)
				}

				shutdownDone := make(chan struct{})
				go func() {
					defer close(shutdownDone)
					if tc.detach {
						srv.CloseDetach()
					} else {
						srv.Close()
					}
				}()

				deadline := time.Now().Add(3 * time.Second)
				for {
					srv.mu.Lock()
					closed := srv.closed
					srv.mu.Unlock()
					if closed {
						break
					}
					if time.Now().After(deadline) {
						close(wrapped.releaseStart)
						t.Fatal("server never marked s.closed")
					}
					time.Sleep(5 * time.Millisecond)
				}

				close(wrapped.releaseStart)
				select {
				case <-shutdownDone:
				case <-time.After(killGrace + 5*time.Second):
					t.Fatalf("Server.%s stalled", tc.name)
				}
				select {
				case <-serveDone:
				case <-time.After(5 * time.Second):
					t.Fatal("Serve did not return after shutdown")
				}
				if !wrapped.closeCalled.Load() {
					t.Fatal("backend Close/CloseDetach was not called")
				}
				if wrapped.preCloseErr != nil {
					t.Fatal(wrapped.preCloseErr)
				}
				select {
				case err := <-createErrCh:
					if err == nil {
						t.Fatal("non-viewer Create unexpectedly succeeded during shutdown")
					}
				case <-time.After(5 * time.Second):
					t.Fatal("Create client call did not finish")
				}

				if _, err := os.Stat(marker); err == nil {
					t.Fatal("non-viewer command executed because start gate was released before Hangup killed it")
				} else if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("stat marker: %v", err)
				}
				if got := procid.Start(pid); got == startTok {
					t.Fatalf("gated shell pid=%d is still alive after shutdown", pid)
				}

				owned := true
				probe, err := herdrcore.NewClient(herdrcore.ClientOptions{
					Socket:    hcSock,
					Owned:     &owned,
					AutoStart: false,
				})
				if err != nil {
					t.Fatalf("probe client: %v", err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				list, err := probe.TerminalList(ctx, herdrcore.ListParams{All: true})
				if err != nil {
					if tc.detach || !errors.Is(err, herdrcore.ErrNoSocket) {
						t.Fatalf("TerminalList after %s: %v", tc.name, err)
					}
				} else if len(list.Terminals) != 0 {
					t.Fatalf("leaked herdr-core terminals after %s: %+v", tc.name, list.Terminals)
				}
			})
		}
	})

	t.Run("non_viewer_zero_pid_releases_gate_after_hangup_on_closed_server", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		srv := NewServer()

		inStart := make(chan struct{}, 1)
		releaseStart := make(chan struct{})
		sess := &closedCheckSession{mockCreateSession: *newMockCreateSession(0, nil)}

		srv.mu.Lock()
		srv.backend = &mockCreateBackend{
			startFn: func(spec sessionStartSpec) (ptySession, error) {
				if !spec.HoldStartGate {
					return nil, errors.New("expected HoldStartGate=true")
				}
				inStart <- struct{}{}
				<-releaseStart
				return sess, nil
			},
		}
		srv.mu.Unlock()

		errCh := make(chan error, 1)
		go func() {
			_, err := srv.create(CreateSpec{
				CWD:         dir,
				AwaitViewer: false,
				Command:     []string{"/bin/sh", "-c", "sleep 30"},
			})
			errCh <- err
		}()

		<-inStart
		srv.Close()
		close(releaseStart)

		if err := <-errCh; err == nil || !strings.Contains(err.Error(), "shutting down") {
			t.Fatalf("create on closed server = %v, want shutting down", err)
		}
		if !sess.hangupSawClosedExited.Load() {
			t.Fatal("expected exited channel passed to Hangup to be closed immediately for pid<=0")
		}
		if !sess.gateAfterHangup.Load() {
			t.Fatal("ReleaseStartGate ran before Hangup completed")
		}
	})
}
