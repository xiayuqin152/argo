package server

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"loom/internal/appupdate"
	"loom/internal/workspace"
)

func newAppUpdateEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	store := workspace.OpenAt(filepath.Join(dir, "workspaces.json"))
	s, err := New(testToken, store, nil, nil, "/bin/false")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return &env{t: t, s: s, host: "127.0.0.1"}
}

// appZip writes a minimal Argo bundle zip for the publish path.
func appZip(t *testing.T, build string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "Argo-macos-arm64.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("Argo.app/Contents/Info.plist")
	if err != nil {
		t.Fatal(err)
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict>` +
		`<key>CFBundleExecutable</key><string>Argo</string>` +
		`<key>CFBundleVersion</key><string>` + build + `</string>` +
		`<key>CFBundleShortVersionString</key><string>0.1.0</string>` +
		`</dict></plist>`
	if _, err := w.Write([]byte(plist)); err != nil {
		t.Fatal(err)
	}
	w, err = zw.Create("Argo.app/Contents/MacOS/Argo")
	if err != nil {
		t.Fatal(err)
	}
	// A thin arm64 Mach-O header with no load commands; publish reads the
	// real architecture from it.
	hdr := make([]byte, 32)
	binary.LittleEndian.PutUint32(hdr[0:], 0xfeedfacf)
	binary.LittleEndian.PutUint32(hdr[4:], 0x0100000c) // CPU_TYPE_ARM64
	binary.LittleEndian.PutUint32(hdr[12:], 2)         // MH_EXECUTE
	if _, err := w.Write(hdr); err != nil {
		t.Fatal(err)
	}
	w, err = zw.Create("Argo.app/Contents/Resources/local/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(`{"loomd":{"version":"0.1.0","commit":"abc123","ptyd":2,"build":` + build + `}}`)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAppUpdateEndpointsRequireTokenAndPublish(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newAppUpdateEnv(t)
	if w := e.do("GET", "/api/app/latest?arch=arm64", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("without token: %d", w.Code)
	}
	for _, target := range []string{
		"/api/app/latest",
		"/api/app/latest?arch=mips",
		"/api/app/download?arch=mips",
	} {
		if w := e.do("GET", target, nil, bearer); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", target, w.Code, w.Body)
		}
	}
	targets := []string{"/api/app/latest?arch=arm64", "/api/app/download?arch=arm64"}
	for _, target := range targets {
		if w := e.do("GET", target, nil, bearer); w.Code != http.StatusNotFound {
			t.Errorf("%s before publish: %d %s", target, w.Code, w.Body)
		}
	}
	dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "app-updates")
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("GET created the update directory: %v", err)
	}

	zipPath := appZip(t, "1234")
	m, err := appupdate.Publish(zipPath, "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	w := e.do("GET", "/api/app/latest?arch=arm64", nil, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("latest: %d %s", w.Code, w.Body)
	}
	var got appupdate.Manifest
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got != m {
		t.Fatalf("latest = %+v, want %+v", got, m)
	}
	if !bytes.Contains(w.Body.Bytes(), []byte(`"localLoomd"`)) || got.LocalLoomd.PTYD != 2 || got.Commit != "abc123" {
		t.Fatalf("latest runtime metadata: %s", w.Body)
	}
	if w.Header().Get("Cache-Control") != "private, no-store" {
		t.Errorf("latest cache: %q", w.Header().Get("Cache-Control"))
	}

	// A valid request for a corrupt index is a server error on both routes.
	m.Arch = "mips"
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Argo-macos-arm64.json"), body, 0600); err != nil {
		t.Fatal(err)
	}
	for _, target := range targets {
		if w := e.do("GET", target, nil, bearer); w.Code != http.StatusInternalServerError {
			t.Errorf("%s with corrupt arch: %d %s", target, w.Code, w.Body)
		}
	}
}

func TestAppDownloadStreamsZipWithRangeAndETag(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newAppUpdateEnv(t)
	zipPath := appZip(t, "42")
	m, err := appupdate.Publish(zipPath, "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	if m.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("manifest sha256 %s does not match the zip", m.SHA256)
	}

	w := e.do("GET", "/api/app/download?arch=arm64", nil, bearer)
	if w.Code != http.StatusOK || w.Body.Len() != len(body) {
		t.Fatalf("download: %d %d/%d", w.Code, w.Body.Len(), len(body))
	}
	if w.Body.String() != string(body) {
		t.Fatal("downloaded bytes differ")
	}
	for k, want := range map[string]string{
		"Content-Type":           "application/zip",
		"ETag":                   strconv.Quote(m.SHA256),
		"Cache-Control":          "private, no-store",
		"X-Content-Type-Options": "nosniff",
	} {
		if got := w.Header().Get(k); got != want {
			t.Errorf("%s: %q, want %q", k, got, want)
		}
	}
	if cd := w.Header().Get("Content-Disposition"); cd == "" || filepath.Base(cd) != cd {
		t.Errorf("disposition: %q", cd)
	}

	w = e.do("HEAD", "/api/app/download?arch=arm64", nil, bearer)
	if w.Code != http.StatusOK || w.Body.Len() != 0 || w.Header().Get("Content-Length") != strconv.Itoa(len(body)) {
		t.Fatalf("HEAD: %d %v", w.Code, w.Header())
	}
	w = e.do("GET", "/api/app/download?arch=arm64", nil, bearer, func(r *http.Request) {
		r.Header.Set("Range", "bytes=2-5")
	})
	if w.Code != http.StatusPartialContent || w.Body.String() != string(body[2:6]) {
		t.Fatalf("range: %d %q", w.Code, w.Body)
	}
	if w := e.do("GET", "/api/app/download?arch=amd64", nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("other arch: %d %s", w.Code, w.Body)
	}
}

func TestAppLatestMissingPackageIsAnErrorNotNoRelease(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newAppUpdateEnv(t)
	zipPath := appZip(t, "7")
	m, err := appupdate.Publish(zipPath, "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "app-updates")
	if err := os.Remove(filepath.Join(dir, m.File)); err != nil {
		t.Fatal(err)
	}
	w := e.do("GET", "/api/app/latest?arch=arm64", nil, bearer)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("missing zip: %d %s", w.Code, w.Body)
	}
}

func TestAppDownloadHonoursIfMatch(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newAppUpdateEnv(t)
	zipPath := appZip(t, "8")
	m, err := appupdate.Publish(zipPath, "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	w := e.do("GET", "/api/app/download?arch=arm64", nil, bearer, func(r *http.Request) {
		r.Header.Set("If-Match", strconv.Quote(m.SHA256))
	})
	if w.Code != http.StatusOK {
		t.Fatalf("matching If-Match: %d %s", w.Code, w.Body)
	}
	w = e.do("GET", "/api/app/download?arch=arm64", nil, bearer, func(r *http.Request) {
		r.Header.Set("If-Match", `"`+strings.Repeat("0", 64)+`"`)
	})
	if w.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale If-Match: %d %s", w.Code, w.Body)
	}
}

func TestAppPublishRejectsLegacyUpload(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newAppUpdateEnv(t)
	m, err := appupdate.Publish(appZip(t, "1234"), "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(appZip(t, "1235"))
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/app/publish?arch=arm64", bytes.NewReader(body))
	r.Host = e.host
	bearer(r)
	w := httptest.NewRecorder()
	e.s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("legacy publish: %d %s", w.Code, w.Body)
	}
	var latest appupdate.Manifest
	e.api("GET", "/api/app/latest?arch=arm64", nil, &latest)
	if latest != m {
		t.Fatalf("latest = %+v, want %+v", latest, m)
	}
}
