package server

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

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
