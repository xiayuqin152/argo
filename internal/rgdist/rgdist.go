// Package rgdist installs Loom's pinned ripgrep (api.md v1.4 version and
// hashes, v1.8 download on the dev machine) to ~/.local/bin/rg, where
// Find looks after PATH.
package rgdist

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"loom/internal/fetch"
)

// Version is the pinned ripgrep release.
const Version = "15.2.0"

// Release is the pinned musl build for one GOARCH.
type Release struct {
	Triple string
	SHA256 string
}

// Releases holds this OS's pinned builds, keyed by GOARCH.
var Releases = releasesFor(runtime.GOOS)

func releasesFor(goos string) map[string]Release {
	if goos != "linux" {
		return nil
	}
	return map[string]Release{
		"amd64": {Triple: "x86_64-unknown-linux-musl", SHA256: "33e15bcf1624b25cdd2a55813a47a2f95dbe126268203e76aa6a585d1e7b149c"},
		"arm64": {Triple: "aarch64-unknown-linux-musl", SHA256: "800b1e7206afe799dfb5a6901f23147cfaabe0e52210538100f61e86e1740915"},
	}
}

// URLBase is where the release tarballs live.
var URLBase = "https://github.com/BurntSushi/ripgrep/releases/download/" + Version + "/"

// maxRG bounds the extracted binary (the real one is about 6 MB).
const maxRG = 64 << 20

// Tarball is the release file name for a release.
func Tarball(r Release) string { return "ripgrep-" + Version + "-" + r.Triple + ".tar.gz" }

// For returns the release for this machine.
func For(goarch string) (Release, error) {
	r, ok := Releases[goarch]
	if !ok {
		return Release{}, fmt.Errorf("Argo 未提供 %s/%s 的 ripgrep %s 安装包，请自行安装 ripgrep 并将 rg 加入 PATH", runtime.GOOS, goarch, Version)
	}
	return r, nil
}

// Find locates ripgrep: on PATH, then the Dest that Install writes (the
// place `loomd setup` puts it, usually absent from a service's PATH). "" when
// missing.
func Find() string {
	home, _ := os.UserHomeDir()
	return FindIn(home)
}

// FindIn is Find with an explicit home directory for the install location.
func FindIn(home string) string {
	if p, err := exec.LookPath("rg"); err == nil {
		return p
	}
	if home != "" {
		p := filepath.Join(home, ".local", "bin", "rg")
		if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Mode()&0111 != 0 {
			return p
		}
	}
	return ""
}

// Dest is ~/.local/bin/rg.
func Dest() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "bin", "rg"), nil
}

// Options for Install.
type Options struct {
	// Tarball installs from a local file (offline) instead of downloading.
	Tarball  string
	Progress fetch.Progress
	GOARCH   string // default runtime.GOARCH
}

// Install verifies the pinned tarball (downloaded unless o.Tarball is set),
// extracts rg and atomically renames it to Dest. It returns the path.
func Install(ctx context.Context, o Options) (string, error) {
	arch := o.GOARCH
	if arch == "" {
		arch = runtime.GOARCH
	}
	r, err := For(arch)
	if err != nil {
		return "", err
	}
	dest, err := Dest()
	if err != nil {
		return "", err
	}
	tarball := o.Tarball
	if tarball != "" {
		if err := fetch.Verify(tarball, r.SHA256); err != nil {
			return "", fmt.Errorf("%w（只接受 ripgrep %s %s 的官方发行包）", err, Version, r.Triple)
		}
	} else {
		cache, err := cacheDir()
		if err != nil {
			return "", err
		}
		tarball, err = fetch.Download(ctx, fetch.File{URL: URLBase + Tarball(r), SHA256: r.SHA256, Max: 64 << 20}, cache, o.Progress)
		if err != nil {
			return "", err
		}
		// The tarball is only needed until rg is extracted.
		defer os.Remove(tarball)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return "", err
	}
	if err := extract(tarball, "ripgrep-"+Version+"-"+r.Triple+"/rg", dest); err != nil {
		return "", err
	}
	return dest, nil
}

// cacheDir is $XDG_CACHE_HOME/loom/downloads.
func cacheDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "loom", "downloads"), nil
}

// extract copies the regular file `member` out of a verified tar.gz into a
// hidden temporary next to dest, then renames it over dest.
func extract(tarball, member, dest string) error {
	f, err := os.Open(tarball)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("发行包里没有 %s", member)
		}
		if err != nil {
			return err
		}
		if h.Name != member {
			continue
		}
		if h.Typeflag != tar.TypeReg || h.Size > maxRG {
			return fmt.Errorf("发行包里的 %s 不是普通文件", member)
		}
		b := make([]byte, 8)
		if _, err := rand.Read(b); err != nil {
			return err
		}
		tmp := filepath.Join(filepath.Dir(dest), ".rg."+hex.EncodeToString(b))
		out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0700)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, io.LimitReader(tr, maxRG))
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = os.Chmod(tmp, 0755)
		}
		if err == nil {
			err = os.Rename(tmp, dest)
		}
		if err != nil {
			os.Remove(tmp)
		}
		return err
	}
}
