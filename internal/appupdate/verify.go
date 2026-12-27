package appupdate

import (
	"archive/zip"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"loom/internal/corerelease"
)

const (
	maxVerifyEntries           = 100_000
	maxVerifyUncompressedBytes = 1 << 30
)

// Verification describes a published package whose index and bytes agree.
type Verification struct {
	Manifest  Manifest
	Directory string
	Entries   int
}

// Verify checks the published index against the bundle, the ZIP's size and
// SHA-256, and every entry's CRC. A release check is strictly read-only.
func Verify(arch string) (Verification, error) {
	if !ValidArch(arch) {
		return Verification{}, ErrInvalidArch
	}
	dir, err := updateDir()
	if err != nil {
		return Verification{}, err
	}
	m, err := readManifest(dir, arch)
	if err != nil {
		return Verification{}, err
	}
	name := filepath.Join(dir, m.File)
	f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return Verification{}, fmt.Errorf("打开更新包失败：%w", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return Verification{}, err
	}
	if !st.Mode().IsRegular() || st.Size() != m.Size {
		return Verification{}, fmt.Errorf("更新包大小与 manifest 不一致：实际 %d，索引 %d", st.Size(), m.Size)
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return Verification{}, fmt.Errorf("读取更新包失败：%w", err)
	}
	if n != m.Size {
		return Verification{}, fmt.Errorf("更新包读取期间大小发生变化：读到 %d，索引 %d", n, m.Size)
	}
	actual := fmt.Sprintf("%x", h.Sum(nil))
	if actual != m.SHA256 {
		return Verification{}, fmt.Errorf("更新包 SHA-256 与 manifest 不一致：实际 %s，索引 %s", actual, m.SHA256)
	}

	zr, err := zip.NewReader(f, m.Size)
	if err != nil {
		return Verification{}, fmt.Errorf("更新包不是有效的 ZIP：%w", err)
	}
	if err := rejectZIP64Reader(f, m.Size); err != nil {
		return Verification{}, err
	}
	appDir, err := zipAppDir(zr.File)
	if err != nil {
		return Verification{}, err
	}
	if err := validateZipEntries(zr.File, appDir); err != nil {
		return Verification{}, err
	}
	for _, entry := range zr.File {
		rc, err := entry.Open()
		if err != nil {
			return Verification{}, fmt.Errorf("ZIP 条目 %q 无法读取：%w", entry.Name, err)
		}
		_, readErr := io.Copy(io.Discard, rc)
		closeErr := rc.Close()
		if readErr != nil {
			return Verification{}, fmt.Errorf("ZIP 条目 %q 校验失败：%w", entry.Name, readErr)
		}
		if closeErr != nil {
			return Verification{}, fmt.Errorf("ZIP 条目 %q 关闭失败：%w", entry.Name, closeErr)
		}
	}
	// Inspect the same open file whose digest and CRCs we just checked.
	app, err := inspectBundle(zr, appDir)
	if err != nil {
		return Verification{}, err
	}
	switch {
	case m.Arch != app.arch:
		return Verification{}, fmt.Errorf("更新包架构 %s 与 manifest %s 不一致", app.arch, m.Arch)
	case m.Version != app.version || m.Build != app.build:
		return Verification{}, fmt.Errorf("更新包版本 %s（build %s）与 manifest %s（build %s）不一致", app.version, app.build, m.Version, m.Build)
	case m.Signer != "" && m.Signer != app.signer:
		return Verification{}, fmt.Errorf("更新包签名者与 manifest 不一致")
	case !m.LocalLoomd.matchesBundle(app.localLoomd):
		return Verification{}, fmt.Errorf("包内 loomd 与 manifest 的 localLoomd 不一致")
	}
	if err := m.checkCommit(app.localLoomd.Commit); err != nil {
		return Verification{}, err
	}
	return Verification{Manifest: m, Directory: dir, Entries: len(zr.File)}, nil
}

// Older indexes can omit localLoomd or its optional build and commit.
func (l LoomdInfo) matchesBundle(actual LoomdInfo) bool {
	if l == (LoomdInfo{}) {
		return true
	}
	return l.Version == actual.Version && l.PTYD == actual.PTYD &&
		(l.Build == 0 || l.Build == actual.Build) &&
		(l.Commit == "" || corerelease.SameCommit(l.Commit, actual.Commit))
}
