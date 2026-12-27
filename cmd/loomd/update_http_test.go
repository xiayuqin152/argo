//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"loom/internal/auth"
	"loom/internal/corerelease"
	"loom/internal/fetch"
	"loom/internal/install"
	"loom/internal/preflight"
	"loom/internal/server"
	"loom/internal/statefile"
	"loom/internal/statefile/statefiletest"
	"loom/internal/supervise"
)

const httpUpdateTestToken = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type httpUpdateFixture struct {
	t        *testing.T
	home     string
	stateDir string
	sdir     string
	layout   install.Layout
	updating atomic.Bool
	upgraded chan struct{}
	handler  *argoUpdateHandler
	sessions *auth.Sessions
	wrapped  http.Handler
	host     string
}

func newHTTPUpdateFixture(t *testing.T) *httpUpdateFixture {
	t.Helper()
	home := setupTestHome(t)
	stateDir := filepath.Join(home, "s", "loom")
	sdir := filepath.Join(stateDir, "supervise")
	if err := os.MkdirAll(sdir, 0700); err != nil {
		t.Fatal(err)
	}
	layout := install.Layout{
		Base: filepath.Join(home, "d", "loom", "bin"),
		Link: filepath.Join(home, ".local", "bin", "argo"),
	}
	exe := filepath.Join(layout.Base, "1.0.10-old/argo")
	f := &httpUpdateFixture{
		t:        t,
		home:     home,
		stateDir: stateDir,
		sdir:     sdir,
		layout:   layout,
		upgraded: make(chan struct{}, 1),
		host:     "127.0.0.1:3430",
	}
	h := newArgoUpdateHandler(supervisorInfo{pid: 200, stageUpdates: true}, sdir, &f.updating, f.upgraded)
	h.goos = "linux"
	h.settle = 10 * time.Millisecond
	h.selfPID = func() int { return 100 }
	h.parentPID = func() int { return 200 }
	h.current = func() updateVersion { return updateVersion{Version: "1.0.10", Build: 10, Commit: "abcdef123456"} }
	h.sameFile = func(a, b string) bool { return a != "" && b != "" }
	h.serveImage = func(pid int) string { return fmt.Sprintf("/proc/%d/exe", pid) }
	h.inspect = func(check bool) (updateInstance, error) {
		return updateInstance{
			Dirs: statefile.Dirs{
				State:  stateDir,
				Config: filepath.Join(home, "c", "loom"),
			},
			Layout:          layout,
			PID:             100,
			Start:           "100-start",
			Exe:             exe,
			Supervisor:      200,
			SupervisorStart: "200-start",
		}, nil
	}
	h.compare = func(_ context.Context, _ updateInstance, next updateVersion) (updateVersion, error) {
		cur := h.current()
		return cur, cur.allow(next)
	}
	f.handler = h
	mux := http.NewServeMux()
	h.Register(mux)
	f.sessions = auth.MemorySessions(httpUpdateTestToken)
	f.wrapped = auth.New(httpUpdateTestToken, f.sessions).Wrap(mux)
	return f
}

func (f *httpUpdateFixture) browserHeaders() http.Header {
	f.t.Helper()
	id, err := f.sessions.Issue()
	if err != nil {
		f.t.Fatal(err)
	}
	return http.Header{
		"Cookie":           {auth.CookieName(f.host) + "=" + id},
		"Sec-Fetch-Site":   {"same-origin"},
		"Origin":           {"http://" + f.host},
		auth.PageKeyHeader: {f.sessions.PageKey(id)},
	}
}

func (f *httpUpdateFixture) bearerHeaders() http.Header {
	return http.Header{
		"Authorization": {"Bearer " + httpUpdateTestToken},
	}
}

func (f *httpUpdateFixture) do(method, target string, body io.Reader, hdr http.Header) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(method, "http://"+f.host+target, body)
	req.Host = f.host
	for k, vals := range hdr {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	w := httptest.NewRecorder()
	f.wrapped.ServeHTTP(w, req)
	return w
}

func stubReleaseHTTP(t *testing.T, asset []byte, manifest string, onReq func(req *http.Request, proxy func(*http.Request) (*url.URL, error))) *atomic.Int32 {
	t.Helper()
	var downloads atomic.Int32
	old := fetch.Client
	t.Cleanup(func() { fetch.Client = old })
	fetch.Client = func(proxy func(*http.Request) (*url.URL, error)) *http.Client {
		return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if onReq != nil {
				onReq(req, proxy)
			}
			var payload []byte
			switch {
			case strings.HasSuffix(req.URL.Path, "/latest/download/argo-linux.json"):
				payload = []byte(manifest)
			case strings.HasSuffix(req.URL.Path, "/argo-linux-"+runtime.GOARCH):
				downloads.Add(1)
				payload = asset
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("not found")), Header: make(http.Header)}, nil
			}
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(payload)),
				Body:          io.NopCloser(bytes.NewReader(payload)),
				Header:        make(http.Header),
			}, nil
		})}
	}
	return &downloads
}

func TestHTTPUpdateAuthOriginSessionAgentAndBody(t *testing.T) {
	if server.IsCLIAgent(context.Background()) {
		t.Fatal("IsCLIAgent(Background) = true, want false")
	}

	f := newHTTPUpdateFixture(t)
	// Configure fetchLatest to report "current" so valid POSTs succeed as 200 no-op
	// without setting handingOver=true, letting us test multiple POST auth variants.
	cur := f.handler.current()
	sha := strings.Repeat("a", 64)
	f.handler.fetchLatest = func(context.Context) (corerelease.Release, updateVersion, string, error) {
		return corerelease.Release{Version: "v" + cur.Version, Build: cur.Build, Commit: updateCommit}, cur, sha, nil
	}

	// 1. 401 unauthenticated.
	if w := f.do(http.MethodGet, "/api/runtime/argo", nil, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauth GET = %d, want 401", w.Code)
	}
	if w := f.do(http.MethodPost, "/api/runtime/argo/update", strings.NewReader("{}"), nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauth POST = %d, want 401", w.Code)
	}

	// 2. 403 cross-origin cookie POST.
	evil := f.browserHeaders()
	evil.Set("Origin", "http://evil.example")
	if w := f.do(http.MethodPost, "/api/runtime/argo/update", strings.NewReader("{}"), evil); w.Code != http.StatusForbidden {
		t.Fatalf("evil origin POST = %d %s, want 403", w.Code, w.Body.String())
	}

	// 3. 200 Bearer on GET and POST (empty body and {}).
	if w := f.do(http.MethodGet, "/api/runtime/argo", nil, f.bearerHeaders()); w.Code != http.StatusOK {
		t.Fatalf("bearer GET = %d %s, want 200", w.Code, w.Body.String())
	}
	if w := f.do(http.MethodPost, "/api/runtime/argo/update", nil, f.bearerHeaders()); w.Code != http.StatusOK {
		t.Fatalf("bearer POST empty body = %d %s, want 200", w.Code, w.Body.String())
	}
	if w := f.do(http.MethodPost, "/api/runtime/argo/update", strings.NewReader(" { } \n"), f.bearerHeaders()); w.Code != http.StatusOK {
		t.Fatalf("bearer POST {} = %d %s, want 200", w.Code, w.Body.String())
	}

	// 4. 200 BrowserSession on GET and POST.
	if w := f.do(http.MethodGet, "/api/runtime/argo", nil, f.browserHeaders()); w.Code != http.StatusOK {
		t.Fatalf("browser session GET = %d %s, want 200", w.Code, w.Body.String())
	}
	if w := f.do(http.MethodPost, "/api/runtime/argo/update", strings.NewReader("{}"), f.browserHeaders()); w.Code != http.StatusOK {
		t.Fatalf("browser session POST = %d %s, want 200", w.Code, w.Body.String())
	}

	// 5. 403 IsCLIAgent on both GET and POST.
	f.handler.isAgent = func(context.Context) bool { return true }
	if w := f.do(http.MethodGet, "/api/runtime/argo", nil, f.bearerHeaders()); w.Code != http.StatusForbidden {
		t.Fatalf("agent GET = %d %s, want 403", w.Code, w.Body.String())
	}
	if w := f.do(http.MethodPost, "/api/runtime/argo/update", strings.NewReader("{}"), f.bearerHeaders()); w.Code != http.StatusForbidden {
		t.Fatalf("agent POST = %d %s, want 403", w.Code, w.Body.String())
	}
	f.handler.isAgent = server.IsCLIAgent

	// 6. 400 on strict empty JSON body violations.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"unknown field binary", `{"binary":"/tmp/evil"}`},
		{"unknown field force", `{"force":true}`},
		{"trailing object", `{} {}`},
		{"trailing garbage", `{} junk`},
		{"array", `[]`},
		{"null", `null`},
		{"string", `"hello"`},
		{"malformed", `{`},
		{"oversized", `{"a":"` + strings.Repeat("x", 9000) + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := f.do(http.MethodPost, "/api/runtime/argo/update", strings.NewReader(tc.body), f.bearerHeaders())
			if w.Code != http.StatusBadRequest {
				t.Fatalf("body %s -> %d %s, want 400", tc.name, w.Code, w.Body.String())
			}
		})
	}
}

func TestHTTPUpdateUsesConfiguredProxy(t *testing.T) {
	f := newHTTPUpdateFixture(t)
	cfgPath := filepath.Join(f.home, "c", "loom", "config.json")
	statefiletest.Write(t, cfgPath, []byte(`{"network":{"mode":"custom","proxy":"http://127.0.0.1:18889"}}`))

	asset := updateScript(t, updateBuild("1.0.90", 90, updateCommit[:12]))
	digest := fmt.Sprintf("%x", sha256.Sum256(asset))
	manifest := fmt.Sprintf(`{"version":"v1.0.90","build":90,"commit":"%s","sha256":{"%s":"%s"}}`, updateCommit, runtime.GOARCH, digest)

	var proxyHits atomic.Int32
	stubReleaseHTTP(t, asset, manifest, func(req *http.Request, proxy func(*http.Request) (*url.URL, error)) {
		if proxy == nil {
			t.Errorf("missing proxy function for %s", req.URL)
			return
		}
		pu, err := proxy(req)
		if err != nil || pu == nil || pu.String() != "http://127.0.0.1:18889" {
			t.Errorf("proxy(%s) = %v, %v; want http://127.0.0.1:18889", req.URL, pu, err)
			return
		}
		proxyHits.Add(1)
	})

	// GET ?check=1 resolves proxy from config.json.
	w := f.do(http.MethodGet, "/api/runtime/argo?check=1", nil, f.bearerHeaders())
	if w.Code != http.StatusOK {
		t.Fatalf("GET ?check=1 = %d %s", w.Code, w.Body.String())
	}
	var st runtimeArgoStatus
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil || !st.Available || st.LatestSHA256 != digest {
		t.Fatalf("GET ?check=1 status = %+v, err=%v", st, err)
	}
	if proxyHits.Load() != 1 {
		t.Fatalf("proxy hits after GET = %d, want 1", proxyHits.Load())
	}

	// POST /api/runtime/argo/update resolves proxy for both manifest and download.
	f.handler.install = func(_ context.Context, req updateRequest) (string, error) {
		return filepath.Join(f.layout.Base, "1.0.90-"+req.SHA256[:8], "argo"), nil
	}
	w = f.do(http.MethodPost, "/api/runtime/argo/update", strings.NewReader("{}"), f.bearerHeaders())
	if w.Code != http.StatusOK {
		t.Fatalf("POST update = %d %s", w.Code, w.Body.String())
	}
	if proxyHits.Load() != 3 {
		t.Fatalf("proxy hits after POST = %d, want 3 (GET manifest + POST manifest + POST download)", proxyHits.Load())
	}
	select {
	case <-f.upgraded:
	case <-time.After(time.Second):
		t.Fatal("upgraded channel did not fire")
	}
}

func TestHTTPUpdateStatusGet(t *testing.T) {
	t.Run("non-linux unsupported", func(t *testing.T) {
		f := newHTTPUpdateFixture(t)
		f.handler.goos = "darwin"
		w := f.do(http.MethodGet, "/api/runtime/argo?check=1", nil, f.bearerHeaders())
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("status=%d cache=%q body=%s", w.Code, w.Header().Get("Cache-Control"), w.Body.String())
		}
		var st runtimeArgoStatus
		if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
		if st.Supported || st.Supervised || st.CanUpdate || st.Reason == "" {
			t.Fatalf("non-linux status = %+v", st)
		}
	})

	t.Run("unsupervised and replaced image", func(t *testing.T) {
		f := newHTTPUpdateFixture(t)
		f.handler.parent = supervisorInfo{}
		nextVer := updateVersion{Version: "v1.0.90", Build: 90, Commit: updateCommit}
		sha := strings.Repeat("b", 64)
		f.handler.fetchLatest = func(context.Context) (corerelease.Release, updateVersion, string, error) {
			return corerelease.Release{Version: nextVer.Version, Build: nextVer.Build, Commit: nextVer.Commit}, nextVer, sha, nil
		}
		w := f.do(http.MethodGet, "/api/runtime/argo?check=1", nil, f.bearerHeaders())
		var st runtimeArgoStatus
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &st) != nil {
			t.Fatalf("unsupervised GET = %d %s", w.Code, w.Body.String())
		}
		if !st.Supported || st.Supervised || st.CanUpdate || !st.Checked || st.Status != "available" || !st.Available || st.Reason == "" {
			t.Fatalf("unsupervised status = %+v", st)
		}

		// Supervised, but running binary replaced on disk -> canUpdate=false.
		f.handler.parent = supervisorInfo{pid: 200, stageUpdates: true}
		f.handler.sameFile = func(string, string) bool { return false }
		w = f.do(http.MethodGet, "/api/runtime/argo", nil, f.bearerHeaders())
		st = runtimeArgoStatus{}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &st) != nil {
			t.Fatalf("replaced image GET = %d %s", w.Code, w.Body.String())
		}
		if !st.Supported || !st.Supervised || st.CanUpdate || !strings.Contains(st.Reason, "已被替换") {
			t.Fatalf("replaced image status = %+v", st)
		}
	})

	t.Run("without check does not fetch and rolledBack is empty array", func(t *testing.T) {
		f := newHTTPUpdateFixture(t)
		f.handler.fetchLatest = func(context.Context) (corerelease.Release, updateVersion, string, error) {
			t.Fatal("fetchLatest must not be called without ?check=1")
			return corerelease.Release{}, updateVersion{}, "", nil
		}
		f.updating.Store(true)
		w := f.do(http.MethodGet, "/api/runtime/argo", nil, f.bearerHeaders())
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("GET = %d cache=%q body=%s", w.Code, w.Header().Get("Cache-Control"), w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"rolledBack":[]`) {
			t.Fatalf("expected non-null empty rolledBack array, got %s", w.Body.String())
		}
		var st runtimeArgoStatus
		if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
		if !st.Supported || !st.Supervised || !st.CanUpdate || !st.Updating || st.Checked || st.Link != f.layout.Link {
			t.Fatalf("unexpected status: %+v", st)
		}
	})

	t.Run("check current, available, upstream error, rolled_back", func(t *testing.T) {
		f := newHTTPUpdateFixture(t)
		cur := f.handler.current()
		sha := strings.Repeat("c", 64)

		// Current.
		f.handler.fetchLatest = func(context.Context) (corerelease.Release, updateVersion, string, error) {
			return corerelease.Release{Version: "v" + cur.Version, Build: cur.Build, Commit: updateCommit}, cur, sha, nil
		}
		w := f.do(http.MethodGet, "/api/runtime/argo?check=1", nil, f.bearerHeaders())
		var st runtimeArgoStatus
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &st) != nil {
			t.Fatalf("current GET = %d %s", w.Code, w.Body.String())
		}
		if !st.Checked || st.Status != "current" || st.Available || !st.CanUpdate || st.Latest == nil || st.LatestSHA256 != sha {
			t.Fatalf("current status = %+v", st)
		}

		// Upstream error -> still 200 with checkError populated.
		f.handler.fetchLatest = func(context.Context) (corerelease.Release, updateVersion, string, error) {
			return corerelease.Release{}, updateVersion{}, "", errors.New("fetch Argo Linux release manifest: HTTP 503")
		}
		w = f.do(http.MethodGet, "/api/runtime/argo?check=1", nil, f.bearerHeaders())
		st = runtimeArgoStatus{}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &st) != nil {
			t.Fatalf("upstream err GET = %d %s", w.Code, w.Body.String())
		}
		if !st.Checked || !strings.Contains(st.CheckError, "HTTP 503") || st.Available {
			t.Fatalf("upstream err status = %+v", st)
		}

		// Rolled back match.
		badSHA := strings.Repeat("d", 64)
		statefiletest.Write(t, supervise.RolledBackFile(f.sdir), []byte(fmt.Sprintf(`[{"sha256":"%s","exe":"/x/argo","reason":"crash on boot"}]`, badSHA)))
		nextVer := updateVersion{Version: "v1.0.91", Build: 91, Commit: updateCommit}
		f.handler.fetchLatest = func(context.Context) (corerelease.Release, updateVersion, string, error) {
			return corerelease.Release{Version: nextVer.Version, Build: nextVer.Build, Commit: nextVer.Commit}, nextVer, badSHA, nil
		}
		w = f.do(http.MethodGet, "/api/runtime/argo?check=1", nil, f.bearerHeaders())
		st = runtimeArgoStatus{}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &st) != nil {
			t.Fatalf("rolled_back GET = %d %s", w.Code, w.Body.String())
		}
		if !st.BlockedByRollback || st.RollbackReason != "crash on boot" || st.Status != "rolled_back" || st.Available || st.CanUpdate || len(st.RolledBack) != 1 {
			t.Fatalf("rolled_back status = %+v", st)
		}
	})

	t.Run("corrupt rolledback.json fails closed", func(t *testing.T) {
		f := newHTTPUpdateFixture(t)
		statefiletest.Write(t, supervise.RolledBackFile(f.sdir), []byte("[corrupt"))
		for _, path := range []string{"/api/runtime/argo", "/api/runtime/argo?check=1"} {
			w := f.do(http.MethodGet, path, nil, f.bearerHeaders())
			var st runtimeArgoStatus
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &st) != nil {
				t.Fatalf("GET %s = %d %s", path, w.Code, w.Body.String())
			}
			if st.CanUpdate || st.Available || !strings.Contains(st.CheckError, "rolledback.json") || !strings.Contains(st.Reason, "rolledback.json") {
				t.Fatalf("corrupt rolledback.json GET %s = %+v", path, st)
			}
		}
	})
}

func TestHTTPUpdatePostGuardsAndErrors(t *testing.T) {
	t.Run("non-linux and unsupervised return 409", func(t *testing.T) {
		f := newHTTPUpdateFixture(t)
		f.handler.goos = "darwin"
		if w := f.do(http.MethodPost, "/api/runtime/argo/update", nil, f.bearerHeaders()); w.Code != http.StatusConflict {
			t.Fatalf("non-linux POST = %d %s, want 409", w.Code, w.Body.String())
		}
		f.handler.goos = "linux"
		f.handler.parent = supervisorInfo{}
		if w := f.do(http.MethodPost, "/api/runtime/argo/update", nil, f.bearerHeaders()); w.Code != http.StatusConflict {
			t.Fatalf("unsupervised POST = %d %s, want 409", w.Code, w.Body.String())
		}
	})

	t.Run("single-flight returns 409", func(t *testing.T) {
		f := newHTTPUpdateFixture(t)
		entered := make(chan struct{})
		release := make(chan struct{})
		cur := f.handler.current()
		sha := strings.Repeat("e", 64)
		f.handler.fetchLatest = func(context.Context) (corerelease.Release, updateVersion, string, error) {
			close(entered)
			<-release
			return corerelease.Release{Version: "v" + cur.Version, Build: cur.Build, Commit: updateCommit}, cur, sha, nil
		}
		firstDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			firstDone <- f.do(http.MethodPost, "/api/runtime/argo/update", nil, f.bearerHeaders())
		}()
		<-entered
		w2 := f.do(http.MethodPost, "/api/runtime/argo/update", nil, f.bearerHeaders())
		if w2.Code != http.StatusConflict || !strings.Contains(w2.Body.String(), "另一个升级正在进行") {
			t.Fatalf("concurrent POST = %d %s, want 409 另一个升级正在进行", w2.Code, w2.Body.String())
		}
		close(release)
		w1 := <-firstDone
		if w1.Code != http.StatusOK {
			t.Fatalf("first POST = %d %s, want 200", w1.Code, w1.Body.String())
		}
		if f.updating.Load() {
			t.Fatal("updating flag was not released after current no-op")
		}
	})

	t.Run("rollback pre-download 409 and corrupt rolledback.json 500", func(t *testing.T) {
		f := newHTTPUpdateFixture(t)
		badSHA := strings.Repeat("f", 64)
		nextVer := updateVersion{Version: "v1.0.91", Build: 91, Commit: updateCommit}
		f.handler.fetchLatest = func(context.Context) (corerelease.Release, updateVersion, string, error) {
			return corerelease.Release{Version: nextVer.Version, Build: nextVer.Build, Commit: nextVer.Commit, SHA256: map[string]string{runtime.GOARCH: badSHA}}, nextVer, badSHA, nil
		}
		var downloads atomic.Int32
		f.handler.download = func(context.Context, install.Layout, corerelease.Release, updateVersion) (string, func(), preflight.Target, error) {
			downloads.Add(1)
			return "", nil, preflight.Target{}, errors.New("must not download")
		}

		statefiletest.Write(t, supervise.RolledBackFile(f.sdir), []byte(fmt.Sprintf(`[{"sha256":"%s","reason":"crash"}]`, badSHA)))
		w := f.do(http.MethodPost, "/api/runtime/argo/update", nil, f.bearerHeaders())
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "已回滚") || downloads.Load() != 0 {
			t.Fatalf("rollback POST = %d %s downloads=%d, want 409 and 0 downloads", w.Code, w.Body.String(), downloads.Load())
		}
		if f.updating.Load() {
			t.Fatal("updating flag leaked on rollback refusal")
		}

		statefiletest.Write(t, supervise.RolledBackFile(f.sdir), []byte("[corrupt"))
		w = f.do(http.MethodPost, "/api/runtime/argo/update", nil, f.bearerHeaders())
		if w.Code != http.StatusInternalServerError || downloads.Load() != 0 {
			t.Fatalf("corrupt rolledback.json POST = %d %s downloads=%d, want 500 and 0 downloads", w.Code, w.Body.String(), downloads.Load())
		}
		if f.updating.Load() {
			t.Fatal("updating flag leaked on corrupt rolledback.json")
		}
	})

	t.Run("downgrade and same-build mismatch return 409 pre-download", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			next updateVersion
		}{
			{"downgrade", updateVersion{Version: "v1.0.9", Build: 9, Commit: updateCommit}},
			{"same build different commit", updateVersion{Version: "v1.0.10", Build: 10, Commit: strings.Repeat("1", 40)}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newHTTPUpdateFixture(t)
				sha := strings.Repeat("2", 64)
				f.handler.fetchLatest = func(context.Context) (corerelease.Release, updateVersion, string, error) {
					return corerelease.Release{Version: tc.next.Version, Build: tc.next.Build, Commit: tc.next.Commit}, tc.next, sha, nil
				}
				f.handler.download = func(context.Context, install.Layout, corerelease.Release, updateVersion) (string, func(), preflight.Target, error) {
					t.Fatal("download must not run on downgrade/mismatch")
					return "", nil, preflight.Target{}, nil
				}
				w := f.do(http.MethodPost, "/api/runtime/argo/update", nil, f.bearerHeaders())
				if w.Code != http.StatusConflict {
					t.Fatalf("%s POST = %d %s, want 409", tc.name, w.Code, w.Body.String())
				}
			})
		}
	})

	t.Run("502 on upstream manifest, checksum mismatch, and identity mismatch", func(t *testing.T) {
		// Upstream manifest failure.
		f := newHTTPUpdateFixture(t)
		f.handler.fetchLatest = func(context.Context) (corerelease.Release, updateVersion, string, error) {
			return corerelease.Release{}, updateVersion{}, "", errors.New("fetch Argo Linux release manifest: HTTP 502")
		}
		if w := f.do(http.MethodPost, "/api/runtime/argo/update", nil, f.bearerHeaders()); w.Code != http.StatusBadGateway {
			t.Fatalf("manifest error POST = %d %s, want 502", w.Code, w.Body.String())
		}

		// Real downloadVerifiedRelease checksum mismatch -> 502 + no leftover temp dir.
		f = newHTTPUpdateFixture(t)
		goodAsset := updateScript(t, updateBuild("1.0.90", 90, updateCommit[:12]))
		digest := fmt.Sprintf("%x", sha256.Sum256(goodAsset))
		manifest := fmt.Sprintf(`{"version":"v1.0.90","build":90,"commit":"%s","sha256":{"%s":"%s"}}`, updateCommit, runtime.GOARCH, digest)
		stubReleaseHTTP(t, []byte("corrupt-bytes"), manifest, nil)
		if w := f.do(http.MethodPost, "/api/runtime/argo/update", nil, f.bearerHeaders()); w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "sha256") {
			t.Fatalf("checksum mismatch POST = %d %s, want 502", w.Code, w.Body.String())
		}
		if dirs, _ := filepath.Glob(filepath.Join(f.layout.Base, ".update-*")); len(dirs) != 0 {
			t.Fatalf("leaked .update-* dir on checksum failure: %v", dirs)
		}

		// Real downloadVerifiedRelease identity mismatch (binary build 89 vs manifest 90) -> 502 + no leftover temp dir.
		f = newHTTPUpdateFixture(t)
		wrongBuildAsset := updateScript(t, updateBuild("1.0.90", 89, updateCommit[:12]))
		wrongDigest := fmt.Sprintf("%x", sha256.Sum256(wrongBuildAsset))
		manifest = fmt.Sprintf(`{"version":"v1.0.90","build":90,"commit":"%s","sha256":{"%s":"%s"}}`, updateCommit, runtime.GOARCH, wrongDigest)
		stubReleaseHTTP(t, wrongBuildAsset, manifest, nil)
		if w := f.do(http.MethodPost, "/api/runtime/argo/update", nil, f.bearerHeaders()); w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "清单不符") {
			t.Fatalf("identity mismatch POST = %d %s, want 502", w.Code, w.Body.String())
		}
		if dirs, _ := filepath.Glob(filepath.Join(f.layout.Base, ".update-*")); len(dirs) != 0 {
			t.Fatalf("leaked .update-* dir on identity mismatch: %v", dirs)
		}
	})

	t.Run("preflight error 409, disk full 507, and current 200 no-op", func(t *testing.T) {
		f := newHTTPUpdateFixture(t)
		nextTarget := updateBuild("1.0.90", 90, updateCommit[:12])
		nextVer := versionOf(nextTarget)
		sha := strings.Repeat("3", 64)
		f.handler.fetchLatest = func(context.Context) (corerelease.Release, updateVersion, string, error) {
			return corerelease.Release{Version: "v1.0.90", Build: 90, Commit: updateCommit}, nextVer, sha, nil
		}
		f.handler.download = func(context.Context, install.Layout, corerelease.Release, updateVersion) (string, func(), preflight.Target, error) {
			return "/tmp/fake-bin", func() {}, nextTarget, nil
		}

		// *preflight.Error -> 409.
		f.handler.install = func(context.Context, updateRequest) (string, error) {
			return "", &preflight.Error{Code: "ptyd", Msg: "argo 1.0.90 接不回正在运行的终端"}
		}
		if w := f.do(http.MethodPost, "/api/runtime/argo/update", nil, f.bearerHeaders()); w.Code != http.StatusConflict {
			t.Fatalf("preflight error POST = %d %s, want 409", w.Code, w.Body.String())
		}
		if f.updating.Load() {
			t.Fatal("updating flag leaked on preflight refusal")
		}

		// ENOSPC disk full -> 507 via apierr.Write.
		f.handler.install = func(context.Context, updateRequest) (string, error) {
			return "", fmt.Errorf("写入失败：%w", &fs.PathError{Op: "write", Path: f.layout.Base, Err: syscall.ENOSPC})
		}
		w := f.do(http.MethodPost, "/api/runtime/argo/update", nil, f.bearerHeaders())
		if w.Code != http.StatusInsufficientStorage || !strings.Contains(w.Body.String(), `"code":"disk_full"`) {
			t.Fatalf("disk full POST = %d %s, want 507 disk_full", w.Code, w.Body.String())
		}
		if f.updating.Load() {
			t.Fatal("updating flag leaked on disk full")
		}

		// "current" no-op -> 200 without download or handover.
		cur := f.handler.current()
		f.handler.fetchLatest = func(context.Context) (corerelease.Release, updateVersion, string, error) {
			return corerelease.Release{Version: "v" + cur.Version, Build: cur.Build, Commit: updateCommit}, cur, sha, nil
		}
		f.handler.download = func(context.Context, install.Layout, corerelease.Release, updateVersion) (string, func(), preflight.Target, error) {
			t.Fatal("download must not run when already current")
			return "", nil, preflight.Target{}, nil
		}
		w = f.do(http.MethodPost, "/api/runtime/argo/update", nil, f.bearerHeaders())
		var res runtimeArgoUpdateResponse
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &res) != nil {
			t.Fatalf("current POST = %d %s, want 200", w.Code, w.Body.String())
		}
		if res.Status != "current" || res.Restarted || res.Current != cur || res.Target != cur || res.SHA256 != sha || res.Link != f.layout.Link || res.Path != "" {
			t.Fatalf("current POST response = %+v", res)
		}
		if f.updating.Load() || len(f.upgraded) != 0 {
			t.Fatalf("current POST changed state: updating=%v upgraded=%d", f.updating.Load(), len(f.upgraded))
		}
	})
}

func TestHTTPUpdatePreCommitCancelCleanup(t *testing.T) {
	f := newHTTPUpdateFixture(t)
	sha := strings.Repeat("4", 64)
	manifest := fmt.Sprintf(`{"version":"v1.0.90","build":90,"commit":"%s","sha256":{"%s":"%s"}}`, updateCommit, runtime.GOARCH, sha)

	downloadStarted := make(chan struct{})
	old := fetch.Client
	t.Cleanup(func() { fetch.Client = old })
	fetch.Client = func(func(*http.Request) (*url.URL, error)) *http.Client {
		return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/latest/download/argo-linux.json") {
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: int64(len(manifest)),
					Body:          io.NopCloser(strings.NewReader(manifest)),
					Header:        make(http.Header),
				}, nil
			}
			close(downloadStarted)
			<-req.Context().Done()
			return nil, req.Context().Err()
		})}
	}

	var installCalled atomic.Bool
	f.handler.install = func(context.Context, updateRequest) (string, error) {
		installCalled.Store(true)
		return "", nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "http://"+f.host+"/api/runtime/argo/update", strings.NewReader("{}")).WithContext(ctx)
	req.Host = f.host
	req.Header.Set("Authorization", "Bearer "+httpUpdateTestToken)
	w := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		f.wrapped.ServeHTTP(w, req)
	}()

	<-downloadStarted
	// Confirm .update-* directory exists inside layout.Base while download is active.
	if dirs, _ := filepath.Glob(filepath.Join(f.layout.Base, ".update-*")); len(dirs) != 1 {
		t.Fatalf("expected active .update-* dir under %s, got %v", f.layout.Base, dirs)
	}
	cancel()
	<-done

	if dirs, _ := filepath.Glob(filepath.Join(f.layout.Base, ".update-*")); len(dirs) != 0 {
		t.Fatalf("canceled download leaked .update-* dir: %v", dirs)
	}
	if installCalled.Load() {
		t.Fatal("install was called after pre-commit cancellation")
	}
	if f.updating.Load() {
		t.Fatal("updating flag was not reset after pre-commit cancellation")
	}
	if len(f.upgraded) != 0 {
		t.Fatal("upgraded fired after pre-commit cancellation")
	}
	if w.Body.Len() != 0 {
		t.Fatalf("canceled pre-commit request wrote response body: %q", w.Body.String())
	}
}

type trackingResponseWriter struct {
	header   http.Header
	status   int
	body     bytes.Buffer
	writeErr error
	flushed  bool
	flushAt  time.Time
}

func (w *trackingResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *trackingResponseWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}

func (w *trackingResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	return w.body.Write(p)
}

func (w *trackingResponseWriter) Flush() {
	w.flushed = true
	w.flushAt = time.Now()
}

func TestHTTPUpdatePostCommitHandoverInvariantAndSettle(t *testing.T) {
	t.Run("normal response flushes with Content-Length before settle wait", func(t *testing.T) {
		f := newHTTPUpdateFixture(t)
		const settle = 140 * time.Millisecond
		f.handler.settle = settle

		nextTarget := updateBuild("1.0.90", 90, updateCommit[:12])
		nextVer := versionOf(nextTarget)
		sha := strings.Repeat("5", 64)
		wantExe := filepath.Join(f.layout.Base, "1.0.90-"+sha[:8], "argo")
		f.handler.fetchLatest = func(context.Context) (corerelease.Release, updateVersion, string, error) {
			return corerelease.Release{Version: "v1.0.90", Build: 90, Commit: updateCommit}, nextVer, sha, nil
		}
		var cleanCount atomic.Int32
		f.handler.download = func(context.Context, install.Layout, corerelease.Release, updateVersion) (string, func(), preflight.Target, error) {
			return "/tmp/downloaded-argo", func() { cleanCount.Add(1) }, nextTarget, nil
		}
		var gotStage bool
		f.handler.install = func(_ context.Context, req updateRequest) (string, error) {
			gotStage = req.stageUpdates
			return wantExe, nil
		}

		req := httptest.NewRequest(http.MethodPost, "http://"+f.host+"/api/runtime/argo/update", strings.NewReader("{}"))
		req.Host = f.host
		req.Header.Set("Authorization", "Bearer "+httpUpdateTestToken)
		tw := &trackingResponseWriter{}
		f.wrapped.ServeHTTP(tw, req)
		returnedAt := time.Now()

		if !gotStage {
			t.Fatal("install request did not preserve parent.stageUpdates")
		}
		if cleanCount.Load() != 1 {
			t.Fatalf("download cleanup called %d times, want 1", cleanCount.Load())
		}
		if tw.status != http.StatusOK {
			t.Fatalf("status = %d, want 200", tw.status)
		}
		if !tw.flushed {
			t.Fatal("ResponseController.Flush() was not called")
		}
		if tw.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", tw.Header().Get("Cache-Control"))
		}
		if cl := tw.Header().Get("Content-Length"); cl != strconv.Itoa(tw.body.Len()) {
			t.Fatalf("Content-Length = %q, body len = %d", cl, tw.body.Len())
		}
		var res runtimeArgoUpdateResponse
		if err := json.Unmarshal(tw.body.Bytes(), &res); err != nil {
			t.Fatalf("decode response: %v %s", err, tw.body.String())
		}
		if res.Status != "restarted" || !res.Restarted || res.Path != wantExe || res.SHA256 != sha || res.Link != f.layout.Link || res.Target != nextVer {
			t.Fatalf("unexpected response: %+v", res)
		}
		if !f.updating.Load() {
			t.Fatal("updating flag must stay true during handover")
		}
		select {
		case <-f.upgraded:
			t.Fatal("upgraded fired immediately before settle wait")
		default:
		}
		select {
		case <-f.upgraded:
			elapsed := time.Since(returnedAt)
			if elapsed < settle-35*time.Millisecond {
				t.Fatalf("upgraded fired too early: %v < %v", elapsed, settle)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("upgraded did not fire after settle wait")
		}
		if !f.updating.Load() {
			t.Fatal("updating flag must stay true until process exits")
		}
	})

	t.Run("response write error after commit still keeps updating=true and fires upgraded", func(t *testing.T) {
		f := newHTTPUpdateFixture(t)
		f.handler.settle = 40 * time.Millisecond

		nextTarget := updateBuild("1.0.90", 90, updateCommit[:12])
		nextVer := versionOf(nextTarget)
		sha := strings.Repeat("6", 64)
		f.handler.fetchLatest = func(context.Context) (corerelease.Release, updateVersion, string, error) {
			return corerelease.Release{Version: "v1.0.90", Build: 90, Commit: updateCommit}, nextVer, sha, nil
		}
		f.handler.download = func(context.Context, install.Layout, corerelease.Release, updateVersion) (string, func(), preflight.Target, error) {
			return "/tmp/downloaded-argo", func() {}, nextTarget, nil
		}
		f.handler.install = func(context.Context, updateRequest) (string, error) {
			return filepath.Join(f.layout.Base, "1.0.90-"+sha[:8], "argo"), nil
		}

		req := httptest.NewRequest(http.MethodPost, "http://"+f.host+"/api/runtime/argo/update", strings.NewReader("{}"))
		req.Host = f.host
		req.Header.Set("Authorization", "Bearer "+httpUpdateTestToken)
		tw := &trackingResponseWriter{writeErr: errors.New("broken pipe")}
		f.wrapped.ServeHTTP(tw, req)

		if !f.updating.Load() {
			t.Fatal("updating flag must stay true after commit even on response write I/O error")
		}
		select {
		case <-f.upgraded:
		case <-time.After(2 * time.Second):
			t.Fatal("upgraded did not fire after response write I/O error")
		}
	})
}
