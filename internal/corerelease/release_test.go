package corerelease_test

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"loom/internal/corerelease"
	"loom/internal/fetch"
)

const (
	latestURL   = "https://github.com/xiayuqin152/argo/releases/latest/download/argo-linux.json"
	commit      = "0123456789abcdef0123456789abcdef01234567"
	amd64Binary = "amd64 test binary"
	arm64Binary = "arm64 test binary"
)

func TestLatestAndDownload(t *testing.T) {
	binaries := map[string]string{"amd64": amd64Binary, "arm64": arm64Binary}
	binary, ok := binaries[runtime.GOARCH]
	if !ok {
		t.Skipf("no Linux release for %s", runtime.GOARCH)
	}
	name := "argo-linux-" + runtime.GOARCH
	binaryURL := "https://github.com/xiayuqin152/argo/releases/download/v1.0.90/" + name
	manifest := manifestJSON()
	manifest += strings.Repeat(" ", (64<<10)-len(manifest))
	stubHTTP(t, func(req *http.Request) *http.Response {
		switch req.URL.String() {
		case latestURL:
			return response(http.StatusOK, manifest)
		case binaryURL:
			return response(http.StatusOK, binary)
		default:
			t.Fatalf("unexpected URL: %s", req.URL)
			return nil
		}
	})

	rel, err := corerelease.Latest(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if rel.Version != "v1.0.90" || rel.Build != 90 || rel.Commit != commit || len(rel.SHA256) != 2 {
		t.Fatalf("unexpected manifest: %+v", rel)
	}
	dir := t.TempDir()
	var lastProgress [2]int64
	path, err := rel.Download(t.Context(), dir, func(done, total int64) {
		lastProgress = [2]int64{done, total}
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, name); path != want {
		t.Fatalf("path = %q, want %q", path, want)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != binary {
		t.Fatalf("binary = %q, err = %v", got, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0700 {
		t.Fatalf("mode = %o, want 0700", got)
	}
	if want := [2]int64{int64(len(binary)), int64(len(binary))}; lastProgress != want {
		t.Fatalf("progress = %v, want %v", lastProgress, want)
	}
}

func TestLatestRejectsInvalidMetadata(t *testing.T) {
	manifest := manifestJSON()
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"HTTP error", http.StatusNotFound, manifest, "HTTP 404"},
		{"oversized", http.StatusOK, manifest + strings.Repeat(" ", (64<<10)+1-len(manifest)), "exceeds"},
		{"trailing JSON", http.StatusOK, manifest + `{}`, "decode"},
		{"version", http.StatusOK, strings.Replace(manifest, "v1.0.90", "v1.0.90/other", 1), "version"},
		{"build", http.StatusOK, strings.Replace(manifest, `"build":90`, `"build":0`, 1), "build"},
		{"commit", http.StatusOK, strings.Replace(manifest, commit, strings.Repeat("x", 40), 1), "commit"},
		{"missing arch", http.StatusOK, strings.Replace(manifest, `"`+runtime.GOARCH+`"`, `"other"`, 1), "sha256"},
		{"invalid digest", http.StatusOK, strings.Replace(manifest, `"`+runtime.GOARCH+`":"`, `"`+runtime.GOARCH+`":"x`, 1), "sha256"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubHTTP(t, func(req *http.Request) *http.Response {
				if req.URL.String() != latestURL {
					t.Fatalf("unexpected URL: %s", req.URL)
				}
				resp := response(tc.status, tc.body)
				resp.ContentLength = -1
				return resp
			})
			if _, err := corerelease.Latest(t.Context()); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Latest error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestReleaseUsesOnlyHostDigestAndVersionedTag(t *testing.T) {
	const binary = "binary"
	stubHTTP(t, func(req *http.Request) *http.Response {
		switch req.URL.String() {
		case latestURL:
			return response(http.StatusOK, fmt.Sprintf(`{"version":"1.0.90","build":90,"commit":"%s","sha256":{"%s":"%x","other":"unused"}}`,
				commit, runtime.GOARCH, sha256.Sum256([]byte(binary))))
		case "https://github.com/xiayuqin152/argo/releases/download/v1.0.90/argo-linux-" + runtime.GOARCH:
			return response(http.StatusOK, binary)
		default:
			t.Fatalf("unexpected URL: %s", req.URL)
			return nil
		}
	})
	rel, err := corerelease.Latest(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rel.Download(t.Context(), t.TempDir(), nil); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadRejectsInvalidAsset(t *testing.T) {
	const body = "unexpected binary"
	const maxSize = 256 << 20
	rel := corerelease.Release{
		Version: "v1.0.90",
		SHA256:  map[string]string{runtime.GOARCH: fmt.Sprintf("%x", sha256.Sum256([]byte("expected binary")))},
	}
	for _, tc := range []struct {
		name   string
		length int64
		want   string
	}{
		{"checksum", int64(len(body)), fetch.ErrChecksum.Error()},
		{"oversized", maxSize + 1, strconv.Itoa(maxSize)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubHTTP(t, func(*http.Request) *http.Response {
				resp := response(http.StatusOK, body)
				resp.ContentLength = tc.length
				return resp
			})
			dir := t.TempDir()
			path, err := rel.Download(t.Context(), dir, nil)
			if path != "" || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Download = %q, %v, want error containing %q", path, err, tc.want)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 0 {
				t.Fatalf("download directory = %v, err = %v", entries, err)
			}
		})
	}
}

func manifestJSON() string {
	return fmt.Sprintf(`{"version":"v1.0.90","build":90,"commit":"%s","sha256":{"amd64":"%X","arm64":"%X"},"url":"https://downloads.invalid/argo"}`,
		commit, sha256.Sum256([]byte(amd64Binary)), sha256.Sum256([]byte(arm64Binary)))
}

func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func stubHTTP(t *testing.T, handle func(*http.Request) *http.Response) {
	t.Helper()
	const proxyURL = "http://proxy.invalid:8080"
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HTTPS_PROXY", proxyURL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	old := fetch.Client
	t.Cleanup(func() { fetch.Client = old })
	fetch.Client = func(proxy func(*http.Request) (*url.URL, error)) *http.Client {
		return &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodGet {
				t.Fatalf("method = %s, want GET", req.Method)
			}
			if proxy == nil {
				t.Fatal("missing proxy function")
			}
			if via, err := proxy(req); err != nil || via == nil || via.String() != proxyURL {
				t.Fatalf("proxy = %v, err = %v, want %s", via, err, proxyURL)
			}
			return handle(req), nil
		})}
	}
}
