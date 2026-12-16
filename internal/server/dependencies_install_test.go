package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/rgdist"
	"loom/internal/vscode"
)

type dependencyHealth struct {
	VSCode        bool                              `json:"vscode"`
	RG            bool                              `json:"rg"`
	Installations map[string]DependencyInstallation `json:"installations"`
}

func waitDependency(t *testing.T, e *env, name, state string) dependencyHealth {
	t.Helper()
	var h dependencyHealth
	for end := time.Now().Add(45 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		e.api("GET", "/api/health", nil, &h)
		if h.Installations[name].State == state {
			return h
		}
	}
	t.Fatalf("%s never became %s: %+v", name, state, h)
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
	return out.Bytes(), "/" + rgdist.Tarball(release)
}

func vscodeArchivePath(t *testing.T) string {
	t.Helper()
	layout, err := vscode.DefaultLayout()
	if err != nil {
		t.Fatal(err)
	}
	return "/openvscode-server-" + vscode.Version + "-linux-" + layout.Arch + ".tar.gz"
}

// Local port probes are not downloads and must not trip a gate or cancel it.
func archiveServer(path string, download http.HandlerFunc) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != path {
			http.NotFound(w, r)
			return
		}
		download(w, r)
	}))
}

// Uses the actual pinned VS Code archive over local HTTP, without changing its
// production SHA. The tiny rg archive uses the existing release test seam.
func TestBackgroundDependencies(t *testing.T) {
	if isolate(t) {
		return
	}
	tarball := os.Getenv("LOOM_VSCODE_TARBALL")
	if tarball == "" {
		t.Skip("set LOOM_VSCODE_TARBALL to the pinned release for the real extraction test")
	}
	stat, err := os.Stat(tarball)
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	isolateDependencies(t, e)
	rg, rgPath := rgArchive(t)
	vscodePath := vscodeArchivePath(t)
	releaseDownload := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(releaseDownload) })
	var requests atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == rgPath {
			w.Write(rg)
			return
		}
		if r.URL.Path != vscodePath {
			http.NotFound(w, r)
			return
		}
		if requests.Add(1) == 1 {
			http.Error(w, "upstream unavailable", 503)
			return
		}
		file, err := os.Open(tarball)
		if err != nil {
			t.Error(err)
			return
		}
		defer file.Close()
		w.Header().Set("Content-Length", strconv.FormatInt(stat.Size(), 10))
		io.CopyN(w, file, 65536)
		w.(http.Flusher).Flush()
		select {
		case <-releaseDownload:
		case <-r.Context().Done():
			return
		}
		io.Copy(w, file)
	}))
	defer up.Close()
	defer e.s.Close()
	// Local port probes and unrelated requests are not release downloads.
	for _, probe := range []struct{ method, path string }{
		{http.MethodGet, "/"},
		{http.MethodHead, vscodePath},
		{http.MethodGet, "/ripgrep-unexpected.tar.gz"},
	} {
		req, err := http.NewRequest(probe.method, up.URL+probe.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := up.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s %s: got %d, want 404", probe.method, probe.path, resp.StatusCode)
		}
	}
	if requests.Load() != 0 {
		t.Fatal("unrelated request counted as a download")
	}
	oldVS, oldRG := vscode.URLBase, rgdist.URLBase
	vscode.URLBase, rgdist.URLBase = up.URL+"/", up.URL+"/"
	defer func() { vscode.URLBase, rgdist.URLBase = oldVS, oldRG }()
	e.s.StartDependencies()
	failed := waitDependency(t, e, "vscode", "failed")
	if !strings.Contains(failed.Installations["vscode"].Error, "HTTP 503") || !strings.Contains(failed.Installations["vscode"].Error, "设置 → 网络") || !strings.Contains(failed.Installations["vscode"].Error, "argo setup --proxy") {
		t.Fatalf("missing actionable error: %+v", failed)
	}
	waitDependency(t, e, "rg", "ready")
	// Calling startup again does not silently retry failures.
	e.s.StartDependencies()
	if requests.Load() != 1 {
		t.Fatal("startup retried a failed job")
	}
	retry := e.do("POST", "/api/dependencies/vscode/retry", nil, bearer)
	if retry.Code != 202 {
		t.Fatalf("retry: %d %s", retry.Code, retry.Body)
	}
	downloading := waitDependency(t, e, "vscode", "downloading")
	for end := time.Now().Add(5 * time.Second); downloading.Installations["vscode"].Done == 0 && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
		e.api("GET", "/api/health", nil, &downloading)
	}
	progress := downloading.Installations["vscode"]
	if progress.Done <= 0 || progress.Total != stat.Size() || downloading.VSCode {
		t.Fatalf("no live progress: %+v", downloading)
	}
	// The download is deliberately paused. A real terminal can still be
	// created and queried; neither request needs the release gate to open.
	var term terminalView
	e.api("POST", "/api/terminals", map[string]any{"ws": ws, "cwd": a, "context": "root:" + a, "command": []string{"/bin/sh", "-c", "printf background-ready; exec /bin/sleep 30"}}, &term)
	defer e.api("DELETE", "/api/terminals/"+term.ID, nil, nil)
	e.api("GET", "/api/terminals/"+term.ID, nil, &term)
	if !term.Alive {
		t.Fatal("terminal unavailable during download")
	}
	releaseOnce.Do(func() { close(releaseDownload) })
	ready := waitDependency(t, e, "vscode", "ready")
	if !ready.VSCode || !ready.RG || requests.Load() != 2 {
		t.Fatalf("not installed after retry: %+v; downloads=%d", ready, requests.Load())
	}
	if ready.Installations["vscode"].Done != stat.Size() {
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
	e := newEnv(t)
	isolateDependencies(t, e)
	rg, rgPath := rgArchive(t)
	gate := make(chan struct{})
	var once sync.Once
	attempts := make(chan struct{}, 64)
	var count atomic.Int32
	up := archiveServer(rgPath, func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		attempts <- struct{}{}
		select {
		case <-gate:
			w.Write(rg)
		case <-r.Context().Done():
		}
	})
	defer up.Close()
	defer e.s.Close()
	defer once.Do(func() { close(gate) })
	old := rgdist.URLBase
	rgdist.URLBase = up.URL + "/"
	defer func() { rgdist.URLBase = old }()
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
	waitDependency(t, e, "rg", "ready")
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
	e := newEnv(t)
	isolateDependencies(t, e)
	started, stopped := make(chan struct{}), make(chan struct{})
	up := archiveServer(vscodeArchivePath(t), func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(stopped)
	})
	defer up.Close()
	defer e.s.Close()
	old := vscode.URLBase
	vscode.URLBase = up.URL + "/"
	defer func() { vscode.URLBase = old }()
	if err := e.s.startDependency("vscode"); err != nil {
		t.Fatal(err)
	}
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
	if err := json.Unmarshal(e.do("GET", "/api/health", nil, bearer).Body.Bytes(), &h); err != nil {
		t.Fatal(err)
	}
	if h.Installations["vscode"].State != "failed" {
		t.Fatal(fmt.Sprint(h))
	}
}
