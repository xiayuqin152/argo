//go:build ios_screenshot_runtime_integration

package iosscreenshottools

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/devicetools"
)

// The explicit build tag requires the official runtime archives and a wheel
// directory prepared with the embedded hash lock. This test needs no network.
func TestPinnedRuntimeOffline(t *testing.T) {
	archives, wheels := os.Getenv("LOOM_IOS_TEST_RUNTIME_ARCHIVES"), os.Getenv("LOOM_IOS_TEST_WHEELS")
	if !filepath.IsAbs(archives) || !filepath.IsAbs(wheels) {
		t.Fatal("provide absolute LOOM_IOS_TEST_RUNTIME_ARCHIVES and LOOM_IOS_TEST_WHEELS")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	for _, platform := range []devicetools.Platform{{"linux", "amd64"}, {"linux", "arm64"}, {"darwin", "arm64"}, {"darwin", "amd64"}} {
		t.Run(platform.GOOS+"-"+platform.GOARCH, func(t *testing.T) {
			artifact, err := RuntimeFor(platform)
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := url.Parse(artifact.URL)
			if err != nil {
				t.Fatal(err)
			}
			archive := filepath.Join(archives, filepath.Base(parsed.Path))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, archive) }))
			defer server.Close()
			artifact.URL = server.URL
			root := t.TempDir()
			download, err := devicetools.Download(ctx, server.Client(), artifact, root)
			if err != nil {
				t.Fatal(err)
			}
			if err := extractRuntime(download, filepath.Join(root, "runtime")); err != nil {
				t.Fatal(err)
			}
			basePython := filepath.Join(root, "runtime", "python", "bin", "python3")
			if info, err := os.Stat(basePython); err != nil || !info.Mode().IsRegular() || info.Mode()&0111 == 0 {
				t.Fatalf("runtime executable: %v", err)
			}
			licenses, err := os.ReadFile(filepath.Join(root, "runtime", "python", "lib", "python3.13", "LICENSE.txt"))
			if err != nil || len(licenses) == 0 {
				t.Fatalf("runtime license: %d bytes %v", len(licenses), err)
			}
			t.Logf("sha256=%s size=%d runtime_license_bytes=%d", artifact.SHA256, artifact.Size, len(licenses))
			if platform != devicetools.CurrentPlatform() {
				return
			}
			env := privateEnvironment(t.TempDir())
			if err := runTool(ctx, basePython, env, "-I", "-m", "venv", root); err != nil {
				t.Fatal(err)
			}
			python := filepath.Join(root, "bin", "python3")
			lock := filepath.Join(root, "requirements.txt")
			if err := os.WriteFile(lock, []byte(requirements), 0600); err != nil {
				t.Fatal(err)
			}
			report := filepath.Join(root, "install-report.json")
			if err := runTool(ctx, python, env, "-I", "-m", "pip", "--isolated", "install", "--disable-pip-version-check", "--no-input", "--no-cache-dir", "--no-compile", "--no-index", "--find-links", wheels, "--require-hashes", "--only-binary=:all:", "--report", report, "-r", lock); err != nil {
				t.Fatalf("offline pinned install: %v", err)
			}
			if err := Validate(ctx, python); err != nil {
				t.Fatal(err)
			}
			fixture := toolCommand(ctx, python, env, "-I", filepath.Join("..", "ios", "testdata", "rsd_screenshot_transport_test.py"), "-v")
			var transport bytes.Buffer
			fixture.Stdout, fixture.Stderr = &transport, &transport
			if err := fixture.Run(); err != nil {
				t.Fatalf("managed backend USB/Network regression: %v\n%s", err, transport.String())
			}
			t.Logf("managed backend transport:\n%s", transport.String())
			data, err := os.ReadFile(report)
			if err != nil {
				t.Fatal(err)
			}
			var receipt struct {
				Install []json.RawMessage `json:"install"`
			}
			if err := json.Unmarshal(data, &receipt); err != nil {
				t.Fatal(err)
			}
			want := 90
			if platform.GOOS == "darwin" {
				want = 91
			}
			if len(receipt.Install) != want {
				t.Fatalf("incomplete dependency install: %d", len(receipt.Install))
			}
			files, err := filepath.Glob(filepath.Join(root, "lib", "python3.13", "site-packages", "pymobiledevice3-*.dist-info", "licenses", "*"))
			if err != nil || len(files) == 0 {
				t.Fatalf("pymobiledevice3 license missing: %v", err)
			}
			t.Logf("offline wheels=%d pymobiledevice3=%s python=%s license=%s", len(receipt.Install), Version, PythonVersion, strings.Join(files, ","))
		})
	}
}
