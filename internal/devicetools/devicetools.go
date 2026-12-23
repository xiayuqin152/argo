// Package devicetools is the versioned registry for device-bridge binaries
// Argo manages itself (Android platform-tools today; other tools can register
// later). Each tool is pinned by URL + checksum and unpacked into its own
// versioned directory under the Loom data dir, so a new version installs
// beside the old one and can be switched or rolled back without touching the
// app binary. Downloads go through internal/fetch, sharing its proxy/network
// policy. This package holds the generic mechanism; tool-specific pins and
// parsers live in their own packages (e.g. internal/adbtools).
package devicetools

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Platform is a GOOS-GOARCH pair a tool ships a prebuilt archive for.
type Platform struct{ GOOS, GOARCH string }

// Artifact is one prebuilt archive for a platform.
type Artifact struct {
	URL    string
	SHA256 string // lowercase hex; required, verified before unpack.
	SHA1   string // Google SDK repository publishes SHA-1 over authenticated HTTPS.
	Size   int64  // hard size check; 0 skips the size assertion.
}

// Spec describes one managed tool and where its binary lives after unpack.
type Spec struct {
	// ID is the stable on-disk tool name used in versioned directories.
	ID string
	// PublicID is the stable logical ID exposed in the API/UI; empty falls
	// back to ID. It lets a package directory name (e.g. "platform-tools")
	// differ from the product-facing tool id the settings page keys on ("adb").
	PublicID string
	// Version is the pinned human-readable version, also part of the dir name.
	Version string
	// Platforms maps each supported platform to its archive. The running
	// platform is selected at install time.
	Platforms map[Platform]Artifact
	// BinRelPaths are executables verified present and executable after unpack,
	// relative to ArchiveRoot (or the unpack root when ArchiveRoot is empty).
	BinRelPaths []string
	// ArchiveRoot is the top-level directory inside the zip that holds the
	// binaries (e.g. "platform-tools"). Empty means files sit at the root.
	// Same across platforms for a given tool.
	ArchiveRoot string
}

// DataDir is $XDG_DATA_HOME/loom (default ~/.local/share/loom), shared with
// the rest of Loom's local state.
func DataDir() (string, error) {
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".local", "share")
	}
	if !filepath.IsAbs(base) {
		return "", errors.New("XDG_DATA_HOME must be an absolute path")
	}
	return filepath.Join(base, "loom"), nil
}

// CurrentPlatform returns the running GOOS-GOARCH pair.
func CurrentPlatform() Platform { return Platform{runtime.GOOS, runtime.GOARCH} }

// PublicIDString returns the API/UI-facing id, falling back to the on-disk ID.
func (s Spec) PublicIDString() string {
	if s.PublicID != "" {
		return s.PublicID
	}
	return s.ID
}

// InstallDir is <data>/<id>-<version>: one immutable directory per version.
func (s Spec) InstallDir() (string, error) {
	if !component.MatchString(s.ID) || !component.MatchString(s.Version) {
		return "", fmt.Errorf("设备工具 ID 或版本包含无效路径字符")
	}
	dir, err := DataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, s.ID+"-"+s.Version), nil
}

// ArtifactFor returns the archive for the running platform, or an error when
// the tool ships nothing for it.
func (s Spec) ArtifactFor(p Platform) (Artifact, error) {
	if a, ok := s.Platforms[p]; ok {
		return a, nil
	}
	return Artifact{}, fmt.Errorf("%s 没有 %s-%s 的预编译版本", s.ID, p.GOOS, p.GOARCH)
}

// Verify checks an already-downloaded archive against the artifact pin.
func (a Artifact) Verify(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	want := a.SHA256
	if want == "" && a.SHA1 != "" {
		h = sha1.New()
		want = a.SHA1
	}
	n, err := io.Copy(h, f)
	if err != nil {
		return err
	}
	if a.Size != 0 && n != a.Size {
		return fmt.Errorf("%s 大小不符：期望 %d，实际 %d", path, a.Size, n)
	}
	if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, want) {
		return fmt.Errorf("%s 校验和不符：期望 %s，实际 %s", path, want, got)
	}
	return nil
}

// BinPath returns the absolute path of one binary inside an installed dir.
func (s Spec) BinPath(installDir, rel string) string {
	if s.ArchiveRoot != "" {
		return filepath.Join(installDir, s.ArchiveRoot, rel)
	}
	return filepath.Join(installDir, rel)
}

// Install verifies and unpacks archive into the spec's versioned directory via
// a temporary sibling directory and one atomic rename. It returns the install
// dir. Existing same-version dir is replaced; other versions are left intact
// for rollback.
func (s Spec) Install(archive string) (string, error) {
	art, err := s.ArtifactFor(CurrentPlatform())
	if err != nil {
		return "", err
	}
	return s.InstallArtifact(archive, art)
}

// InstallArtifact installs an archive whose checksum is verified against an
// explicitly supplied artifact (used by remote-manifest updates whose pin
// differs from the built-in one). The unpack still lands in this spec's
// versioned directory, so callers can stage any advertised version.
func (s Spec) InstallArtifact(archive string, art Artifact) (string, error) {
	if err := art.Verify(archive); err != nil {
		return "", err
	}
	if _, err := s.InstallDir(); err != nil {
		return "", err
	}
	lock, err := AcquireLock(context.Background(), s.PublicIDString())
	if err != nil {
		return "", err
	}
	defer lock.Release()
	return s.installVerifiedArtifact(archive)
}

func (s Spec) installVerifiedArtifact(archive string) (string, error) {
	dest, err := s.InstallDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dest), "."+s.ID+"-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	if err := extractZip(archive, tmp); err != nil {
		return "", err
	}
	for _, rel := range s.BinRelPaths {
		p := s.BinPath(tmp, rel)
		info, err := os.Stat(p)
		if err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
			return "", fmt.Errorf("压缩包里缺少可执行文件 %s", rel)
		}
	}
	if err := replaceDir(tmp, dest, "."+s.ID+"-old-"); err != nil {
		return "", err
	}
	return dest, nil
}

// renameDir is swapped only in unit tests to verify rollback on rename failure.
var renameDir = os.Rename

// replaceDir swaps src into dest via backup-rename + rollback so an existing
// live install is never removed before the replacement is in place, and is
// restored if the final rename fails.
func replaceDir(src, dest, backupPrefix string) error {
	parent := filepath.Dir(dest)
	var backup string
	if _, err := os.Lstat(dest); err == nil {
		var rnd [6]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return err
		}
		backup = filepath.Join(parent, backupPrefix+hex.EncodeToString(rnd[:]))
		if err := renameDir(dest, backup); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := renameDir(src, dest); err != nil {
		if backup != "" {
			if rbErr := renameDir(backup, dest); rbErr != nil {
				return errors.Join(err, fmt.Errorf("回滚旧目录失败：%w", rbErr))
			}
		}
		return err
	}
	if backup != "" {
		_ = os.RemoveAll(backup)
	}
	return nil
}

// InstalledBinary returns the absolute path of rel in the spec's installed
// versioned dir when present and executable, "" otherwise.
func (s Spec) InstalledBinary(rel string) string {
	dir, err := s.InstallDir()
	if err != nil {
		return ""
	}
	p := s.BinPath(dir, rel)
	if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
		return p
	}
	return ""
}

// extractZip unpacks regular files and directories only, refusing names that
// leave the target dir (no symlinks/devices, no zip-slip).
func extractZip(archive, dir string) error {
	zr, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer zr.Close()
	var total uint64
	for _, f := range zr.File {
		if f.UncompressedSize64 > 256<<20 || total > (512<<20)-min(f.UncompressedSize64, 512<<20) {
			return fmt.Errorf("设备工具解压体积超过上限")
		}
		total += f.UncompressedSize64
		name := filepath.Clean(filepath.FromSlash(f.Name))
		if filepath.IsAbs(name) || name == ".." || strings.HasPrefix(name, ".."+string(filepath.Separator)) {
			return fmt.Errorf("压缩包里的路径越界：%q", f.Name)
		}
		target := filepath.Join(dir, name)
		mode := f.Mode()
		switch {
		case mode.IsDir():
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		case !mode.IsRegular():
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode.Perm()&0o755|0o600)
		if err != nil {
			rc.Close()
			return err
		}
		_, copyErr := io.Copy(out, io.LimitReader(rc, 256<<20))
		cerr := out.Close()
		rc.Close()
		if copyErr != nil {
			return copyErr
		}
		if cerr != nil {
			return cerr
		}
	}
	return nil
}
