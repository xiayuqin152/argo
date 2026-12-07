package main

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/adbtools"
	"loom/internal/devicetools"
	"loom/internal/fetch"
)

var errNoNetwork = errors.New("测试：不发出网络请求")

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// adbInstallProxy runs `loomd adb install` in a private config/data root and
// captures the proxy chooser it hands to fetch.Download. The HTTP client
// replaced here never reaches the network.
func adbInstallProxy(t *testing.T, config string, env map[string]string) (func(*http.Request) (*url.URL, error), error) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	if config != "" {
		path := filepath.Join(base, "config", "loom", "config.json")
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
	}
	orig := fetch.Client
	defer func() { fetch.Client = orig }()
	var captured func(*http.Request) (*url.URL, error)
	fetch.Client = func(proxy func(*http.Request) (*url.URL, error)) *http.Client {
		captured = proxy
		return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errNoNetwork
		})}
	}
	return captured, AdbMain([]string{"install"})
}

func proxyFor(t *testing.T, chooser func(*http.Request) (*url.URL, error), rawURL string) string {
	t.Helper()
	if chooser == nil {
		return ""
	}
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	u, err := chooser(req)
	if err != nil {
		t.Fatalf("proxy chooser: %v", err)
	}
	if u == nil {
		return ""
	}
	return u.String()
}

// TestAdbInstallUsesFetchProxy pins that `loomd adb install` picks its proxy
// with the same fetch/network selection as every other pinned download.
func TestAdbInstallUsesFetchProxy(t *testing.T) {
	art, err := adbtools.Spec().ArtifactFor(adbCurrentPlatform())
	if err != nil {
		origPlatform := adbCurrentPlatform
		adbCurrentPlatform = func() devicetools.Platform { return devicetools.Platform{GOOS: "linux", GOARCH: "amd64"} }
		defer func() { adbCurrentPlatform = origPlatform }()
		art, err = adbtools.Spec().ArtifactFor(adbCurrentPlatform())
		if err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name   string
		config string
		env    map[string]string
		want   string
	}{
		{
			name:   "network proxy wins over the environment",
			config: `{"network":{"mode":"custom","proxy":"http://config.proxy:3128"}}`,
			env:    map[string]string{"HTTPS_PROXY": "http://env.proxy:8080"},
			want:   "http://config.proxy:3128",
		},
		{
			name: "environment proxy only",
			env:  map[string]string{"HTTPS_PROXY": "http://env.proxy:8080"},
			want: "http://env.proxy:8080",
		},
		{
			name: "no proxy configured",
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chooser, err := adbInstallProxy(t, tc.config, tc.env)
			if err == nil || !strings.Contains(err.Error(), errNoNetwork.Error()) {
				t.Fatalf("download did not reach the client: %v", err)
			}
			if got := proxyFor(t, chooser, art.URL); got != tc.want {
				t.Fatalf("adb install proxy = %q, want %q", got, tc.want)
			}
			// The same target through fetch's own selection: the two must agree.
			wantFn, _, err := fetch.ProxyFunc()
			if err != nil {
				t.Fatal(err)
			}
			if got, want := proxyFor(t, chooser, art.URL), proxyFor(t, wantFn, art.URL); got != want {
				t.Fatalf("adb install proxy %q differs from fetch proxy %q", got, want)
			}
		})
	}
}

// TestAdbInstallReportsBrokenNetworkConfig keeps a corrupt config from being
// swallowed: the old configProxy ignored json.Unmarshal errors and fell back
// to a direct download.
func TestAdbInstallReportsBrokenNetworkConfig(t *testing.T) {
	if _, err := adbtools.Spec().ArtifactFor(adbCurrentPlatform()); err != nil {
		origPlatform := adbCurrentPlatform
		adbCurrentPlatform = func() devicetools.Platform { return devicetools.Platform{GOOS: "linux", GOARCH: "amd64"} }
		defer func() { adbCurrentPlatform = origPlatform }()
	}
	chooser, err := adbInstallProxy(t, `{"network":`, nil)
	if err == nil {
		t.Fatal("a corrupt config was accepted")
	}
	if !strings.Contains(err.Error(), "不是有效的 JSON") {
		t.Fatalf("error does not name the broken config: %v", err)
	}
	if chooser != nil {
		t.Fatal("the download ran despite the broken config")
	}
}

func TestAdbInstallSelectsPlatformArtifact(t *testing.T) {
	cases := []struct {
		name     string
		platform devicetools.Platform
		wantURL  string
		wantHash string
	}{
		{
			name:     "darwin/arm64",
			platform: devicetools.Platform{GOOS: "darwin", GOARCH: "arm64"},
			wantURL:  adbtools.DarwinURL,
			wantHash: adbtools.DarwinSHA256,
		},
		{
			name:     "darwin/amd64",
			platform: devicetools.Platform{GOOS: "darwin", GOARCH: "amd64"},
			wantURL:  adbtools.DarwinURL,
			wantHash: adbtools.DarwinSHA256,
		},
		{
			name:     "linux/amd64",
			platform: devicetools.Platform{GOOS: "linux", GOARCH: "amd64"},
			wantURL:  adbtools.URL,
			wantHash: adbtools.SHA256,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			t.Setenv("HOME", base)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
			t.Setenv("XDG_DATA_HOME", filepath.Join(base, "data"))
			t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
			for _, k := range []string{"HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
				t.Setenv(k, "")
			}

			origPlatform := adbCurrentPlatform
			adbCurrentPlatform = func() devicetools.Platform { return tc.platform }
			defer func() { adbCurrentPlatform = origPlatform }()

			origClient := fetch.Client
			defer func() { fetch.Client = origClient }()

			var gotURL string
			fetch.Client = func(func(*http.Request) (*url.URL, error)) *http.Client {
				return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					gotURL = r.URL.String()
					return &http.Response{
						StatusCode:    http.StatusOK,
						Body:          io.NopCloser(strings.NewReader("not-a-zip")),
						ContentLength: int64(len("not-a-zip")),
						Header:        http.Header{},
						Request:       r,
					}, nil
				})}
			}

			err := AdbMain([]string{"install"})
			if err == nil || !errors.Is(err, fetch.ErrChecksum) {
				t.Fatalf("expected checksum mismatch error, got: %v", err)
			}
			if gotURL != tc.wantURL {
				t.Fatalf("downloaded URL = %q, want %q", gotURL, tc.wantURL)
			}
			if !strings.Contains(err.Error(), tc.wantHash) {
				t.Fatalf("checksum error %q does not reference platform SHA256 %q", err.Error(), tc.wantHash)
			}
		})
	}
}

func TestAdbInstallFailsFastOnUnsupportedPlatform(t *testing.T) {
	base := t.TempDir()
	dataHome := filepath.Join(base, "data")
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))

	origPlatform := adbCurrentPlatform
	adbCurrentPlatform = func() devicetools.Platform { return devicetools.Platform{GOOS: "linux", GOARCH: "arm64"} }
	defer func() { adbCurrentPlatform = origPlatform }()

	origClient := fetch.Client
	defer func() { fetch.Client = origClient }()

	clientCalled := false
	fetch.Client = func(func(*http.Request) (*url.URL, error)) *http.Client {
		clientCalled = true
		return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errNoNetwork
		})}
	}

	err := AdbMain([]string{"install"})
	if err == nil || !strings.Contains(err.Error(), "linux-arm64") {
		t.Fatalf("expected unsupported platform error for linux-arm64, got: %v", err)
	}
	if clientCalled {
		t.Fatal("fetch.Client was invoked on an unsupported platform")
	}
	if _, statErr := os.Stat(filepath.Join(dataHome, "loom")); !os.IsNotExist(statErr) {
		t.Fatalf("data directory was created on an unsupported platform: %v", statErr)
	}
}
