//go:build linux

package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/fetch"
	"loom/internal/rgdist"
)

type dependencyHealth struct {
	RG            bool                              `json:"rg"`
	Installations map[string]DependencyInstallation `json:"installations"`
}

func waitRG(t *testing.T, e *env, state string) dependencyHealth {
	t.Helper()
	var h dependencyHealth
	for end := time.Now().Add(45 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		e.api("GET", "/api/health", nil, &h)
		if h.Installations["rg"].State == state {
			return h
		}
	}
	t.Fatalf("rg never became %s: %+v", state, h)
	return h
}

func isolateDependencies(t *testing.T, e *env) {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", filepath.Join(e.home, "data"))
	t.Setenv("PATH", t.TempDir())
	for _, key := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(key, "")
	}
	e.s.RG = FindRG
}

func rgArchive(t *testing.T) ([]byte, string) {
	t.Helper()
	release, err := rgdist.For(runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	tw := tar.NewWriter(gz)
	body := []byte("#!/bin/sh\nprintf 'ripgrep fixture\\n'\n")
	if err := tw.WriteHeader(&tar.Header{Name: "ripgrep-" + rgdist.Version + "-" + release.Triple + "/rg", Mode: 0755, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(out.Bytes())
	release.SHA256 = hex.EncodeToString(sum[:])
	old := rgdist.Releases
	rgdist.Releases = map[string]rgdist.Release{runtime.GOARCH: release}
	t.Cleanup(func() { rgdist.Releases = old })
	return out.Bytes(), rgdist.URLBase + rgdist.Tarball(release)
}

type archiveTransport func(*http.Request) (*http.Response, error)

func (f archiveTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Intercept every download, including unexpected startup dependencies.
func mockRGDownload(t *testing.T, target string, download archiveTransport) {
	t.Helper()
	old := fetch.Client
	t.Cleanup(func() { fetch.Client = old })
	fetch.Client = func(_ func(*http.Request) (*url.URL, error)) *http.Client {
		return &http.Client{Transport: archiveTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet || r.URL.String() != target {
				err := fmt.Errorf("unexpected download: %s %s", r.Method, r.URL)
				t.Error(err)
				return nil, err
			}
			return download(r)
		})}
	}
}

func TestBackgroundDependencies(t *testing.T) {
	if isolate(t) {
		return
	}
	var e *env
	var root, ws string
	if testing.Short() {
		e = newHandlerEnv(t, New)
	} else {
		e = newEnv(t)
		root, _ = e.repos()
		ws = e.workspace(root)
	}
	isolateDependencies(t, e)
	rg, target := rgArchive(t)
	defer e.s.Close()
	size := int64(len(rg))
	gate, release := io.Pipe()
	defer gate.Close()
	defer release.Close()
	var requests atomic.Int32
	mockRGDownload(t, target, func(*http.Request) (*http.Response, error) {
		if requests.Add(1) == 1 {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
		}
		// Hold back the final byte so health can observe a partial download.
		body := io.MultiReader(bytes.NewReader(rg[:len(rg)-1]), gate, bytes.NewReader(rg[len(rg)-1:]))
		return &http.Response{StatusCode: http.StatusOK, ContentLength: size, Body: io.NopCloser(body)}, nil
	})
	e.s.StartDependencies()
	failed := waitRG(t, e, "failed")
	msg := failed.Installations["rg"].Error
	if !strings.Contains(msg, "HTTP 503") || !strings.Contains(msg, "设置 → 网络") || !strings.Contains(msg, "argo setup --proxy") {
		t.Fatalf("missing actionable error: %+v", failed)
	}
	// Calling startup again does not silently retry failures.
	e.s.StartDependencies()
	if requests.Load() != 1 {
		t.Fatal("startup retried a failed job")
	}
	retry := e.do("POST", "/api/dependencies/rg/retry", nil, bearer)
	if retry.Code != http.StatusAccepted {
		t.Fatalf("retry: %d %s", retry.Code, retry.Body)
	}
	downloading := waitRG(t, e, "downloading")
	for end := time.Now().Add(5 * time.Second); downloading.Installations["rg"].Done == 0 && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
		e.api("GET", "/api/health", nil, &downloading)
	}
	progress := downloading.Installations["rg"]
	if progress.Done != size-1 || progress.Total != size || downloading.RG {
		t.Fatalf("no live progress: %+v", downloading)
	}
	if !testing.Short() {
		// A paused download must not block terminal creation or queries.
		var term terminalView
		e.api("POST", "/api/terminals", map[string]any{"ws": ws, "cwd": root, "context": "root:" + root, "command": []string{"/bin/sh", "-c", "printf background-ready; exec /bin/sleep 30"}}, &term)
		defer e.api("DELETE", "/api/terminals/"+term.ID, nil, nil)
		e.api("GET", "/api/terminals/"+term.ID, nil, &term)
		if !term.Alive {
			t.Fatal("terminal unavailable during download")
		}
	}
	release.Close()
	ready := waitRG(t, e, "ready")
	if !ready.RG || requests.Load() != 2 {
		t.Fatalf("not installed after retry: %+v; downloads=%d", ready, requests.Load())
	}
	if ready.Installations["rg"].Done != size {
		t.Fatal("completed bytes lost")
	}
	if _, err := os.Stat(filepath.Join(e.home, ".local", "bin", "rg")); err != nil {
		t.Fatal(err)
	}
}

func TestDependencyRetrySingleFlight(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newHandlerEnv(t, New)
	isolateDependencies(t, e)
	rg, target := rgArchive(t)
	gate := make(chan struct{})
	var once sync.Once
	attempts := make(chan struct{}, 64)
	var count atomic.Int32
	mockRGDownload(t, target, func(r *http.Request) (*http.Response, error) {
		count.Add(1)
		attempts <- struct{}{}
		select {
		case <-gate:
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(rg))}, nil
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	})
	defer e.s.Close()
	defer once.Do(func() { close(gate) })
	var wg sync.WaitGroup
	for range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := e.do("POST", "/api/dependencies/rg/retry", nil, bearer)
			if w.Code != 202 {
				t.Errorf("retry: %d %s", w.Code, w.Body)
			}
		}()
	}
	wg.Wait()
	select {
	case <-attempts:
	case <-time.After(5 * time.Second):
		t.Fatal("download never started")
	}
	select {
	case <-attempts:
		t.Fatalf("concurrent retries started %d downloads", count.Load())
	case <-time.After(300 * time.Millisecond):
	}
	once.Do(func() { close(gate) })
	waitRG(t, e, "ready")
	if count.Load() != 1 {
		t.Fatalf("downloads=%d", count.Load())
	}
	// Neither request parameters, non-fixed targets nor unauthenticated
	// callers can influence installer URLs, hashes, argv or the filesystem.
	for _, tc := range []struct {
		path   string
		body   any
		opts   []reqOpt
		status int
	}{
		{"/api/dependencies/rg/retry", nil, nil, 401},
		{"/api/dependencies/vscode/retry", nil, []reqOpt{bearer}, 404},
		{"/api/dependencies/shell/retry", nil, []reqOpt{bearer}, 404},
		{"/api/dependencies/rg/retry?url=evil", nil, []reqOpt{bearer}, 400},
		{"/api/dependencies/rg/retry", map[string]any{"url": "evil"}, []reqOpt{bearer}, 400},
		{"/api/dependencies/rg/retry", map[string]any{}, []reqOpt{bearer}, 400},
		{"/api/dependencies/rg/retry", nil, []reqOpt{bearer, origin("http://evil.invalid")}, 403},
	} {
		if w := e.do("POST", tc.path, tc.body, tc.opts...); w.Code != tc.status {
			t.Errorf("%s: %d %s", tc.path, w.Code, w.Body)
		}
	}
	e.do("POST", "/api/dependencies/rg/retry", nil, bearer)
	if count.Load() != 1 {
		t.Fatal("ready dependency was downloaded again")
	}
}

func TestDependencyDownloadStopsWhenServerCloses(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newHandlerEnv(t, New)
	isolateDependencies(t, e)
	started, stopped := make(chan struct{}), make(chan struct{})
	_, target := rgArchive(t)
	mockRGDownload(t, target, func(r *http.Request) (*http.Response, error) {
		close(started)
		<-r.Context().Done()
		close(stopped)
		return nil, r.Context().Err()
	})
	defer e.s.Close()
	e.s.StartDependencies()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("not started")
	}
	done := make(chan struct{})
	go func() { e.s.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not cancel and join download")
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream did not observe cancellation")
	}
	var h dependencyHealth
	e.api("GET", "/api/health", nil, &h)
	if h.Installations["rg"].State != "failed" {
		t.Fatalf("download after shutdown: %+v", h)
	}
}
