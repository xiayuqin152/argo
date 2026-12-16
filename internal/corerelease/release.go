// Package corerelease reads and downloads Argo's Linux releases.
package corerelease

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strings"

	"loom/internal/fetch"
)

const (
	releasesURL      = "https://github.com/xiayuqin152/argo/releases"
	maxManifestBytes = 64 << 10
	maxBinaryBytes   = 256 << 20
)

var versionPattern = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+$`)

// Release describes a published Argo Linux build.
type Release struct {
	Version string            `json:"version"`
	Build   int               `json:"build"`
	Commit  string            `json:"commit"`
	SHA256  map[string]string `json:"sha256"`
}

// Latest fetches and validates the manifest of the latest release.
func Latest(ctx context.Context) (Release, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, releasesURL+"/latest/download/argo-linux.json", nil)
	if err != nil {
		return Release{}, err
	}
	proxy, _, err := fetch.ProxyFunc()
	if err != nil {
		return Release{}, err
	}
	client := fetch.Client(proxy)
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return Release{}, fmt.Errorf("fetch Argo Linux release manifest: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Release{}, fmt.Errorf("fetch Argo Linux release manifest: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
	if err != nil {
		return Release{}, fmt.Errorf("read Argo Linux release manifest: %w", err)
	}
	if len(body) > maxManifestBytes {
		return Release{}, fmt.Errorf("Argo Linux release manifest exceeds %d bytes", maxManifestBytes)
	}
	var r Release
	if err := json.Unmarshal(body, &r); err != nil {
		return Release{}, fmt.Errorf("decode Argo Linux release manifest: %w", err)
	}
	if !versionPattern.MatchString(r.Version) {
		return Release{}, errors.New("invalid Argo Linux release version")
	}
	if r.Build <= 0 {
		return Release{}, errors.New("Argo Linux release build must be positive")
	}
	if !validHex(r.Commit, 40) {
		return Release{}, errors.New("Argo Linux release commit must be 40 hex digits")
	}
	if _, err := r.Digest(); err != nil {
		return Release{}, err
	}
	return r, nil
}

// Digest is the pin for this machine. Other architectures can be released
// independently.
func (r Release) Digest() (string, error) {
	digest := r.SHA256[runtime.GOARCH]
	if !validHex(digest, 64) {
		return "", fmt.Errorf("missing or invalid Argo Linux release sha256 for %s", runtime.GOARCH)
	}
	return strings.ToLower(digest), nil
}

// Download verifies and makes executable the Linux binary for this architecture.
func (r Release) Download(ctx context.Context, dir string, progress fetch.Progress) (string, error) {
	if !versionPattern.MatchString(r.Version) {
		return "", errors.New("invalid Argo Linux release version")
	}
	digest, err := r.Digest()
	if err != nil {
		return "", err
	}
	path, err := fetch.Download(ctx, fetch.File{
		URL:    releasesURL + "/download/v" + strings.TrimPrefix(r.Version, "v") + "/argo-linux-" + runtime.GOARCH,
		SHA256: digest,
		Max:    maxBinaryBytes,
	}, dir, progress)
	if err != nil {
		return "", err
	}
	if err := os.Chmod(path, 0700); err != nil {
		return "", err
	}
	return path, nil
}

func validHex(value string, digits int) bool {
	if len(value) != digits {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// SameCommit also recognizes the short git id embedded by the remote
// build when compared with a release manifest's full git id.
func SameCommit(a, b string) bool {
	if a == b {
		return true
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	return len(a) >= 7 && validHex(b, 40) && strings.EqualFold(a, b[:len(a)])
}

// SameVersion tolerates the release tag prefix without treating arbitrary
// build labels as tags or discarding a prerelease suffix.
func SameVersion(a, b string) bool {
	if a == b {
		return true
	}
	return strings.TrimPrefix(a, "v") == strings.TrimPrefix(b, "v") && releaseNumber(a) != ""
}

func releaseNumber(s string) string {
	if n := strings.IndexAny(s, "-+"); n >= 0 {
		s = s[:n]
	}
	if !versionPattern.MatchString(s) {
		return ""
	}
	return strings.TrimPrefix(s, "v")
}

// Older compares release numbers, including those in the Makefile's
// git-describe output. Non-release labels such as "dev" have only a build.
func Older(candidate, current string) bool {
	next, prev := releaseNumber(candidate), releaseNumber(current)
	if next == "" || prev == "" {
		return false
	}
	a, b := strings.Split(next, "."), strings.Split(prev, ".")
	for i := range a {
		x, y := strings.TrimLeft(a[i], "0"), strings.TrimLeft(b[i], "0")
		if len(x) != len(y) {
			return len(x) < len(y)
		}
		if x != y {
			return x < y
		}
	}
	return false
}
