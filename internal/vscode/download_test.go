package vscode

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"loom/internal/fetch"
)

func TestInstallReleaseOnlineAndOffline(t *testing.T) {
	for _, offline := range []bool{false, true} {
		t.Run(map[bool]string{false: "download", true: "offline"}[offline], func(t *testing.T) {
			l := testEnv(t)
			t.Setenv("XDG_CACHE_HOME", filepath.Join(t.TempDir(), "cache"))
			t.Setenv("HTTPS_PROXY", "")
			t.Setenv("https_proxy", "")
			data := makeTarGz(t, fakeRelease(filepath.Base(l.Install)))
			oldPins, oldURL := releases, URLBase
			releases = map[string]string{sha(data): l.Arch}
			t.Cleanup(func() { releases, URLBase = oldPins, oldURL })
			requests := 0
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if want := "/openvscode-server-" + Version + "-linux-" + l.Arch + ".tar.gz"; r.URL.Path != want {
					t.Errorf("path %s, want %s", r.URL.Path, want)
				}
				w.Write(data)
			}))
			defer s.Close()
			URLBase = s.URL + "/"
			tarball := ""
			if offline {
				tarball = writeTemp(t, data)
				s.Close()
			}
			if _, err := InstallRelease(context.Background(), l, tarball, nil); err != nil || !l.Installed() {
				t.Fatalf("install: %v; installed %v", err, l.Installed())
			}
			if requests != map[bool]int{true: 0, false: 1}[offline] {
				t.Fatalf("requests %d", requests)
			}
			s.Close()
			// Complete installations remain usable without a network.
			if _, err := InstallRelease(context.Background(), l, "", nil); err != nil {
				t.Fatal(err)
			}
			if !offline {
				cache, _ := os.UserCacheDir()
				entries, _ := os.ReadDir(filepath.Join(cache, "loom", "downloads"))
				if len(entries) != 0 {
					t.Fatalf("download files left: %v", entries)
				}
			}
		})
	}
}

func TestInstallReleaseRejectsCorruptDownload(t *testing.T) {
	l := testEnv(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("corrupt")) }))
	defer s.Close()
	old := URLBase
	URLBase = s.URL + "/"
	t.Cleanup(func() { URLBase = old })
	if _, err := InstallRelease(context.Background(), l, "", nil); !errors.Is(err, fetch.ErrChecksum) {
		t.Fatalf("want checksum error: %v", err)
	}
	if l.Installed() {
		t.Fatal("corrupt download installed")
	}
}

// The real upstream asset path (checked against GitHub during review: the
// bare-version tag 404s).
func TestDefaultReleaseURL(t *testing.T) {
	for _, arch := range []string{"x64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			want := "https://github.com/gitpod-io/openvscode-server/releases/download/openvscode-server-v1.109.5/openvscode-server-v1.109.5-linux-" + arch + ".tar.gz"
			if got := URLBase + "openvscode-server-" + Version + "-linux-" + arch + ".tar.gz"; got != want {
				t.Fatalf("release URL %s, want %s", got, want)
			}
		})
	}
}

func TestDownloadAndInstallPinnedRelease(t *testing.T) {
	for _, arch := range []string{"x64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			l := testEnv(t)
			l.Arch = arch
			l.Install = filepath.Join(l.Root, "openvscode-server-"+Version+"-linux-"+arch)
			data := makeTarGz(t, fakeRelease(filepath.Base(l.Install)))
			old, base := releases, URLBase
			releases = map[string]string{sha(data): arch}
			t.Cleanup(func() { releases, URLBase = old, base })
			t.Setenv("HTTPS_PROXY", "")
			t.Setenv("https_proxy", "")
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/"+filepath.Base(l.Install)+".tar.gz" {
					t.Errorf("wrong release URL: %s", r.URL.Path)
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(data)))
				w.Write(data)
			}))
			defer s.Close()
			URLBase = s.URL + "/"
			var done, total int64
			dir, err := InstallRelease(context.Background(), l, "", func(d, n int64) { done, total = d, n })
			if err != nil || dir != l.Install || !l.Installed() || done != int64(len(data)) || total != done {
				t.Fatalf("install: %s %v, progress %d/%d", dir, err, done, total)
			}
			cache, _ := os.UserCacheDir()
			if entries, _ := os.ReadDir(filepath.Join(cache, "loom", "downloads")); len(entries) != 0 {
				t.Fatalf("tarball left behind: %v", entries)
			}
			s.Close() // already installed: keep it without another download
			if _, err := InstallRelease(context.Background(), l, "", nil); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDownloadAndInstallFailureLeavesNoInstall(t *testing.T) {
	for _, mode := range []string{"checksum", "http", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			l := testEnv(t)
			t.Setenv("HTTPS_PROXY", "")
			t.Setenv("https_proxy", "")
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode == "http" {
					http.Error(w, "not available", http.StatusBadGateway)
					return
				}
				w.Write([]byte("untrusted archive"))
			}))
			defer s.Close()
			old := URLBase
			URLBase = s.URL + "/"
			t.Cleanup(func() { URLBase = old })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "cancelled" {
				cancel()
			}
			_, err := InstallRelease(ctx, l, "", nil)
			if err == nil || l.Installed() {
				t.Fatalf("bad download installed: %v", err)
			}
			if mode == "checksum" && !errors.Is(err, fetch.ErrChecksum) {
				t.Fatalf("missing checksum refusal: %v", err)
			}
			if mode == "http" && !strings.Contains(err.Error(), "502") {
				t.Fatalf("missing HTTP failure: %v", err)
			}
			cache, _ := os.UserCacheDir()
			if entries, _ := os.ReadDir(filepath.Join(cache, "loom", "downloads")); len(entries) != 0 {
				t.Fatalf("partial download left: %v", entries)
			}
		})
	}
}
