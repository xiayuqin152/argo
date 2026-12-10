package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestRunHTTPServerWaitsForInFlightHandlerOnSignalAndUpgrade(t *testing.T) {
	for _, mode := range []string{"signal", "upgrade"} {
		t.Run(mode, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()

			var tornDown atomic.Bool
			handlerEntered := make(chan struct{})
			releaseHandler := make(chan struct{})
			handlerDone := make(chan bool, 1)

			srv := &http.Server{
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					close(handlerEntered)
					<-releaseHandler
					handlerDone <- tornDown.Load()
					w.WriteHeader(http.StatusOK)
				}),
				ReadHeaderTimeout: 5 * time.Second,
			}

			signals := make(chan os.Signal, 1)
			upgraded := make(chan restartServe, 1)
			ready := make(chan struct{})
			serveDone := make(chan error, 1)

			go func() {
				defer tornDown.Store(true)
				serveDone <- runHTTPServer(
					srv,
					ln,
					2*time.Second,
					func(context.Context) error { return nil },
					func() { close(ready) },
					signals,
					upgraded,
				)
			}()

			<-ready

			client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
			reqDone := make(chan error, 1)
			go func() {
				resp, err := client.Get("http://" + ln.Addr().String() + "/slow")
				if err != nil {
					reqDone <- err
					return
				}
				resp.Body.Close()
				reqDone <- nil
			}()

			<-handlerEntered

			if mode == "signal" {
				signals <- syscall.SIGTERM
			} else {
				upgraded <- restartServe{exe: "/tmp/new-argo", confirm: "ok"}
			}

			// Wait briefly to confirm runHTTPServer stays blocked while the handler
			// is still active instead of returning as soon as srv.Serve sees ErrServerClosed.
			select {
			case err := <-serveDone:
				t.Fatalf("runHTTPServer returned early while handler still in flight: %v", err)
			case <-time.After(100 * time.Millisecond):
			}

			close(releaseHandler)

			if sawTornDown := <-handlerDone; sawTornDown {
				t.Fatal("backing services were torn down while HTTP handler was still running")
			}
			if err := <-reqDone; err != nil {
				t.Fatalf("in-flight HTTP request failed during graceful shutdown: %v", err)
			}

			err = <-serveDone
			if mode == "signal" {
				if err != nil {
					t.Fatalf("signal shutdown returned error: %v", err)
				}
			} else {
				var r *restartServe
				if !errors.As(err, &r) || r.exe != "/tmp/new-argo" || r.confirm != "ok" {
					t.Fatalf("upgrade shutdown returned %v, want *restartServe", err)
				}
			}
		})
	}
}

func TestRunHTTPServerServeErrorReturnsWithoutBlockingWatcher(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// Close before Serve so Serve returns a non-ErrServerClosed error immediately.
	ln.Close()

	srv := &http.Server{Handler: http.NotFoundHandler()}
	signals := make(chan os.Signal, 1)
	upgraded := make(chan restartServe, 1)

	done := make(chan error, 1)
	go func() {
		done <- runHTTPServer(
			srv,
			ln,
			200*time.Millisecond,
			func(context.Context) error { return nil },
			nil,
			signals,
			upgraded,
		)
	}()

	select {
	case err := <-done:
		if err == nil || errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("got %v, want non-ErrServerClosed error", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runHTTPServer hung on Serve error")
	}
}
