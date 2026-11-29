package vscode

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"loom/internal/fetch"
)

// URLBase is the fixed upstream release directory. Tests use a local server.
var URLBase = "https://github.com/gitpod-io/openvscode-server/releases/download/openvscode-server-" + Version + "/"

// InstallRelease uses the same pinned hashes and extractor for online and
// offline installs. A complete existing release needs no network access.
func InstallRelease(ctx context.Context, l Layout, tarball string, progress fetch.Progress) (string, error) {
	if tarball == "" && l.Installed() {
		return l.Install, nil
	}
	if tarball == "" {
		var sha string
		for sum, arch := range releases {
			if arch == l.Arch {
				sha = sum
				break
			}
		}
		if sha == "" {
			return "", fmt.Errorf("openvscode-server %s 没有 linux-%s 的固定发行包", Version, l.Arch)
		}
		cache, err := os.UserCacheDir()
		if err != nil {
			return "", err
		}
		name := "openvscode-server-" + Version + "-linux-" + l.Arch + ".tar.gz"
		tarball, err = fetch.Download(ctx, fetch.File{URL: URLBase + name, SHA256: sha}, filepath.Join(cache, "loom", "downloads"), progress)
		if err != nil {
			return "", err
		}
		defer os.Remove(tarball)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return Install(l, tarball)
}
