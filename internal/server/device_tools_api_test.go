package server

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/adbtools"
	"loom/internal/devicetools"
	"loom/internal/fetch"
	"loom/internal/iosscreenshottools"
)

type deviceToolsTransport func(*http.Request) (*http.Response, error)

func (f deviceToolsTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDeviceToolsCheckInstallActivateAndDisable(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv(manifestURLEnv, "https://updates.example/manifest.json")
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	header := &zip.FileHeader{Name: "platform-tools/adb", Method: zip.Deflate}
	header.SetMode(0755)
	file, err := zw.CreateHeader(header)
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(file, "#!/bin/sh\necho fixture\n")
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(archive.Bytes())
	candidate := "99.0.0"
	manifest, _ := json.Marshal(devicetools.Manifest{SchemaVersion: 1, Tools: map[string]devicetools.ManifestTool{"platform-tools": {Version: candidate, Platforms: map[string]devicetools.ManifestArc{devicetools.CurrentPlatform().GOOS + "-" + devicetools.CurrentPlatform().GOARCH: {URL: "https://downloads.example/tool.zip", SHA256: hex.EncodeToString(sum[:]), Size: int64(archive.Len())}}}}})
	old := fetch.Client
	t.Cleanup(func() { fetch.Client = old })
	fetch.Client = func(_ func(*http.Request) (*url.URL, error)) *http.Client {
		return &http.Client{Transport: deviceToolsTransport(func(r *http.Request) (*http.Response, error) {
			var body []byte
			if strings.HasSuffix(r.URL.Path, "manifest.json") {
				body = manifest
			} else {
				body = archive.Bytes()
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header)}, nil
		})}
	}
	if got := e.do("POST", "/api/device-tools/update", nil); got.Code != 401 {
		t.Fatalf("unauthenticated install: %d", got.Code)
	}
	var status struct {
		Tools []deviceToolStatus `json:"tools"`
	}
	e.api("GET", "/api/device-tools?check=1", nil, &status)
	if len(status.Tools) != 3 || status.Tools[2].ID != iosscreenshottools.ID || !status.Tools[0].UpdateAvailable || status.Tools[0].LatestVersion != candidate {
		t.Fatalf("check: %+v", status)
	}
	var installed map[string]any
	e.api("POST", "/api/device-tools/update", nil, &installed)
	path := adbtools.Find()
	if path == "" || path != installed["path"] || !strings.Contains(path, "99.0.0") {
		t.Fatalf("active path: %q %+v", path, installed)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	e.api("PUT", "/api/device-tools/config", map[string]any{"id": "adb", "enabled": false}, nil)
	if adbtools.Find() != "" {
		t.Fatal("disabled adb still resolves")
	}
	if got := e.do("PUT", "/api/device-tools/config", map[string]any{"id": "adb", "enabled": true, "path": "relative/adb"}, bearer); got.Code != 400 {
		t.Fatalf("unsafe path: %d", got.Code)
	}
}

func TestDeviceToolsIOSHostConfigurationAndSelection(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	var status struct {
		Tools []deviceToolStatus `json:"tools"`
	}
	e.api("GET", "/api/device-tools", nil, &status)
	if len(status.Tools) != 3 || status.Tools[2].ID != iosscreenshottools.ID || status.Tools[2].Source != "missing" {
		t.Fatalf("host screenshot tool missing: %+v", status.Tools)
	}
	if got := e.do("POST", "/api/device-tools/update", map[string]any{"id": iosscreenshottools.ID}); got.Code != 401 {
		t.Fatalf("unauthorized install: %d", got.Code)
	}
	if got := e.do("POST", "/api/device-tools/update", map[string]any{"id": "unknown"}, bearer); got.Code != 400 {
		t.Fatalf("unknown tool selected: %d", got.Code)
	}
	if got := e.do("PUT", "/api/device-tools/config", map[string]any{"id": iosscreenshottools.ID, "enabled": true, "path": "relative-python"}, bearer); got.Code != 400 {
		t.Fatalf("relative Python accepted: %d", got.Code)
	}
	fake := t.TempDir() + "/python3"
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if got := e.do("PUT", "/api/device-tools/config", map[string]any{"id": iosscreenshottools.ID, "enabled": true, "path": fake}, bearer); got.Code != 400 {
		t.Fatalf("incomplete Python accepted: %d", got.Code)
	}
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	e.api("PUT", "/api/device-tools/config", map[string]any{"id": iosscreenshottools.ID, "enabled": true, "path": fake}, nil)
	e.api("GET", "/api/device-tools", nil, &status)
	if status.Tools[2].Source != "configured" || status.Tools[2].Path != fake || !status.Tools[2].Enabled {
		t.Fatalf("configured screenshot tool: %+v", status.Tools[2])
	}
	e.api("PUT", "/api/device-tools/config", map[string]any{"id": iosscreenshottools.ID, "enabled": false, "path": fake}, nil)
	e.api("GET", "/api/device-tools", nil, &status)
	if status.Tools[2].Enabled || status.Tools[2].Source != "configured" || status.Tools[2].Path != fake || !strings.Contains(status.Tools[2].Detail, "禁用") {
		t.Fatalf("disabled screenshot tool: %+v", status.Tools[2])
	}
}

func makeADBArchiveAndManifest(t *testing.T, version string) ([]byte, []byte) {
	t.Helper()
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	header := &zip.FileHeader{Name: "platform-tools/adb", Method: zip.Deflate}
	header.SetMode(0755)
	file, err := zw.CreateHeader(header)
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(file, "#!/bin/sh\necho "+version+"\n")
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(archive.Bytes())
	manifest, _ := json.Marshal(devicetools.Manifest{
		SchemaVersion: 1,
		Tools: map[string]devicetools.ManifestTool{
			"platform-tools": {
				Version: version,
				Platforms: map[string]devicetools.ManifestArc{
					devicetools.CurrentPlatform().GOOS + "-" + devicetools.CurrentPlatform().GOARCH: {
						URL:    "https://downloads.example/tool-" + version + ".zip",
						SHA256: hex.EncodeToString(sum[:]),
						Size:   int64(archive.Len()),
					},
				},
			},
		},
	})
	return archive.Bytes(), manifest
}

func TestDeviceToolsConcurrentUpdateSerializesADBAndReReadsActive(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv(manifestURLEnv, "https://updates.example/manifest.json")

	arc99, man99 := makeADBArchiveAndManifest(t, "99.0.0")
	arc98, man98 := makeADBArchiveAndManifest(t, "98.0.0")

	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var manifestHits atomic.Int32
	var activeDownloads atomic.Int32
	var maxDownloads atomic.Int32

	old := fetch.Client
	t.Cleanup(func() { fetch.Client = old })
	fetch.Client = func(_ func(*http.Request) (*url.URL, error)) *http.Client {
		return &http.Client{Transport: deviceToolsTransport(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "manifest.json") {
				hit := manifestHits.Add(1)
				body := man99
				if hit == 2 {
					// Second serialized request receives an older manifest version
					// to prove active version is re-read AFTER acquiring the lock.
					body = man98
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header)}, nil
			}
			cur := activeDownloads.Add(1)
			for {
				prev := maxDownloads.Load()
				if cur <= prev || maxDownloads.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer activeDownloads.Add(-1)
			if strings.Contains(r.URL.Path, "99.0.0") {
				select {
				case <-firstEntered:
				default:
					close(firstEntered)
				}
				<-releaseFirst
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(arc99)), Header: make(http.Header)}, nil
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(arc98)), Header: make(http.Header)}, nil
		})}
	}

	// Request 1 uses empty body (normalizes "" -> "adb").
	res1 := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		res1 <- e.do("POST", "/api/device-tools/update", nil, bearer)
	}()
	select {
	case <-firstEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("first ADB update did not enter download")
	}

	// PUT /api/device-tools/config must NOT be blocked by an in-flight download.
	if w := e.do("PUT", "/api/device-tools/config", map[string]any{"id": "adb", "enabled": true}, bearer); w.Code != 200 {
		t.Fatalf("config update blocked or failed during download: %d %s", w.Code, w.Body)
	}

	// A waiting request whose context is cancelled must return promptly.
	cancelCtx, cancel := context.WithCancel(context.Background())
	reqCancel := httptest.NewRequest("POST", "/api/device-tools/update", strings.NewReader(`{"id":"adb"}`)).WithContext(cancelCtx)
	reqCancel.Host = e.host
	bearer(reqCancel)
	reqCancel.Header.Set("Content-Type", "application/json")
	cancelRec := httptest.NewRecorder()
	cancelDone := make(chan struct{})
	go func() {
		defer close(cancelDone)
		e.s.Handler().ServeHTTP(cancelRec, reqCancel)
	}()
	time.Sleep(40 * time.Millisecond)
	cancel()
	select {
	case <-cancelDone:
		if cancelRec.Code != http.StatusRequestTimeout {
			t.Fatalf("cancelled waiting update status = %d, want 408", cancelRec.Code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled waiting ADB update did not exit promptly")
	}

	// Request 2 uses explicit {"id":"adb"} and must wait until Request 1 finishes.
	res2 := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		res2 <- e.do("POST", "/api/device-tools/update", map[string]any{"id": "adb"}, bearer)
	}()
	time.Sleep(50 * time.Millisecond)
	if manifestHits.Load() != 1 {
		t.Fatalf("concurrent ADB update bypassed lock: manifestHits=%d", manifestHits.Load())
	}

	close(releaseFirst)
	w1 := <-res1
	w2 := <-res2
	if w1.Code != 200 {
		t.Fatalf("first ADB update failed: %d %s", w1.Code, w1.Body)
	}
	if w2.Code != 409 {
		t.Fatalf("second ADB update should see newly activated 99.0.0 and refuse 98.0.0 with 409, got %d %s", w2.Code, w2.Body)
	}
	if maxDownloads.Load() != 1 {
		t.Fatalf("ADB downloads ran concurrently: max=%d", maxDownloads.Load())
	}
	if path := adbtools.Find(); path == "" || !strings.Contains(path, "99.0.0") {
		t.Fatalf("live ADB install lost: %q", path)
	}
}

func TestDeviceToolsConcurrentIOSScreenshotUpdateFastFailsAndDoesNotBlockADB(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	dataDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataDir)
	t.Setenv(manifestURLEnv, "https://updates.example/manifest.json")

	arc, man := makeADBArchiveAndManifest(t, "99.1.0")
	old := fetch.Client
	t.Cleanup(func() { fetch.Client = old })
	fetch.Client = func(_ func(*http.Request) (*url.URL, error)) *http.Client {
		return &http.Client{Transport: deviceToolsTransport(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "manifest.json") {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(man)), Header: make(http.Header)}, nil
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(arc)), Header: make(http.Header)}, nil
		})}
	}

	// Simulate an in-flight ios-screenshot installation holding its per-tool lock.
	iosLock, err := devicetools.TryAcquireLock(iosscreenshottools.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer iosLock.Release()

	// Concurrent ios-screenshot update must fast-fail with 409 Conflict instead of
	// running a duplicate 10-minute build or leaving an orphaned venv directory.
	if w := e.do("POST", "/api/device-tools/update", map[string]any{"id": iosscreenshottools.ID}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("concurrent ios-screenshot update = %d %s, want 409", w.Code, w.Body)
	}

	// ADB update must NOT be blocked by the in-flight ios-screenshot lock.
	if w := e.do("POST", "/api/device-tools/update", map[string]any{"id": "adb"}, bearer); w.Code != http.StatusOK {
		t.Fatalf("ADB update blocked by ios-screenshot lock: %d %s", w.Code, w.Body)
	}
	// Two concurrent same-version ADB repair updates must both succeed with 200
	// and keep the live binary intact.
	wA := make(chan *httptest.ResponseRecorder, 1)
	wB := make(chan *httptest.ResponseRecorder, 1)
	go func() { wA <- e.do("POST", "/api/device-tools/update", nil, bearer) }()
	go func() { wB <- e.do("POST", "/api/device-tools/update", map[string]any{"id": "adb"}, bearer) }()
	if a, b := <-wA, <-wB; a.Code != http.StatusOK || b.Code != http.StatusOK {
		t.Fatalf("concurrent same-version ADB updates failed: a=%d %s b=%d %s", a.Code, a.Body, b.Code, b.Body)
	}
	if path := adbtools.Find(); path == "" || !strings.Contains(path, "99.1.0") {
		t.Fatalf("live ADB install missing after concurrent same-version update: %q", path)
	}
}
