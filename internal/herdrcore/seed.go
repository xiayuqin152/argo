package herdrcore

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"loom/internal/paths"
)

const (
	seedEnvVar          = "ARGO_HERDR_CORE_SEED"
	maxArchiveFileBytes = 128 << 20
	maxArchiveBytes     = 256 << 20
)

// ErrNoSeed indicates that neither a bundled herdr-core seed nor ARGO_HERDR_CORE_SEED is available.
var ErrNoSeed = errors.New("herdr-core seed is not bundled (build with -tags herdrcorebundle or set ARGO_HERDR_CORE_SEED)")

// EnsureSeed extracts the embedded herdr-core .tar.gz seed under an exclusive
// flock into <DataDir()>/herdr-core/seed-<version>-<sha8>/ and returns the
// executable path. When built without herdrcorebundle, ARGO_HERDR_CORE_SEED
// may name an executable, a macOS .app bundle, or a .tar.gz archive.
func EnsureSeed() (string, error) {
	if hasBundledSeed {
		if len(bundledSeedTarGz) < 2 || bundledSeedTarGz[0] != 0x1f || bundledSeedTarGz[1] != 0x8b {
			return "", errors.New("invalid bundled herdr-core seed archive")
		}
		return ensureSeedArchiveBytes(bundledSeedTarGz, PinnedVersion, runtime.GOOS)
	}
	raw := strings.TrimSpace(os.Getenv(seedEnvVar))
	if raw == "" {
		return "", ErrNoSeed
	}
	if strings.HasSuffix(raw, ".tar.gz") || strings.HasSuffix(raw, ".tgz") {
		data, err := os.ReadFile(raw)
		if err != nil {
			return "", fmt.Errorf("read %s: %w", seedEnvVar, err)
		}
		return ensureSeedArchiveBytes(data, PinnedVersion, runtime.GOOS)
	}
	info, err := os.Stat(raw)
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", seedEnvVar, err)
	}
	if info.IsDir() {
		bin, _, err := findExtractedBinary(raw, runtime.GOOS)
		if err != nil {
			return "", fmt.Errorf("%s directory %s: %w", seedEnvVar, raw, err)
		}
		return bin, nil
	}
	if info.Mode()&0111 == 0 {
		return "", fmt.Errorf("%s is not executable: %s", seedEnvVar, raw)
	}
	return filepath.Clean(raw), nil
}

func ensureSeedArchiveBytes(archive []byte, version, goos string) (string, error) {
	dataDir, err := paths.DataDir()
	if err != nil {
		return "", err
	}
	hcRoot := filepath.Join(dataDir, "herdr-core")
	if err := paths.PrivateDir(hcRoot); err != nil {
		return "", err
	}
	sum := sha256.Sum256(archive)
	sha8 := hex.EncodeToString(sum[:4])
	seedDir := filepath.Join(hcRoot, fmt.Sprintf("seed-%s-%s", version, sha8))
	marker := filepath.Join(seedDir, ".complete")
	if _, err := os.Stat(marker); err == nil {
		if bin, _, err := findExtractedBinary(seedDir, goos); err == nil {
			return bin, nil
		}
	}

	lockPath := filepath.Join(hcRoot, ".seed.lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return "", err
	}
	defer lockFile.Close()
	if err := flockRetry(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return "", err
	}
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN) //nolint:errcheck

	if _, err := os.Stat(marker); err == nil {
		if bin, _, err := findExtractedBinary(seedDir, goos); err == nil {
			return bin, nil
		}
	}

	_ = os.RemoveAll(seedDir)
	tmpDir := filepath.Join(hcRoot, fmt.Sprintf(".seed-tmp-%s-%s", sha8, randHex(6)))
	if err := os.MkdirAll(tmpDir, 0700); err != nil {
		return "", err
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	if err := extractTarGzToDir(bytes.NewReader(archive), tmpDir); err != nil {
		return "", err
	}
	if _, _, err := findExtractedBinary(tmpDir, goos); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(tmpDir, ".complete"), []byte(hex.EncodeToString(sum[:])+"\n"), 0600); err != nil {
		return "", err
	}
	if err := os.Rename(tmpDir, seedDir); err != nil {
		return "", err
	}
	ok = true
	bin, _, err := findExtractedBinary(seedDir, goos)
	return bin, err
}

func extractTarGzToDir(r io.Reader, dstDir string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("open herdr-core gzip archive: %w", err)
	}
	defer gz.Close()
	cleanDst := filepath.Clean(dstDir)
	root, err := os.OpenRoot(cleanDst)
	if err != nil {
		return fmt.Errorf("open herdr-core extraction root: %w", err)
	}
	defer root.Close()

	tr := tar.NewReader(gz)
	var totalBytes int64
	var symlinks []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read herdr-core tar archive: %w", err)
		}
		rel, err := safeTarRelPath(hdr.Name)
		if err != nil {
			return err
		}
		if rel == "." {
			continue
		}
		parent := filepath.Dir(rel)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := ensureRootDir(root, rel); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size < 0 || hdr.Size > maxArchiveFileBytes {
				return fmt.Errorf("herdr-core archive entry %q size %d out of bounds", hdr.Name, hdr.Size)
			}
			totalBytes += hdr.Size
			if totalBytes > maxArchiveBytes {
				return fmt.Errorf("herdr-core archive exceeds %d bytes", maxArchiveBytes)
			}
			if err := ensureRootDir(root, parent); err != nil {
				return err
			}
			mode := os.FileMode(hdr.Mode)&0777 | 0600
			if hdr.Mode&0111 != 0 || filepath.Base(rel) == "herdr-core" {
				mode = 0755
			}
			out, err := root.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
			if err != nil {
				return err
			}
			n, copyErr := io.Copy(out, io.LimitReader(tr, maxArchiveFileBytes+1))
			chmodErr := out.Chmod(mode)
			closeErr := out.Close()
			if copyErr != nil {
				return copyErr
			}
			if chmodErr != nil {
				return chmodErr
			}
			if closeErr != nil {
				return closeErr
			}
			if n > maxArchiveFileBytes {
				return fmt.Errorf("herdr-core archive entry %q exceeded limit", hdr.Name)
			}
		case tar.TypeSymlink:
			linkname := hdr.Linkname
			if linkname == "" || strings.ContainsRune(linkname, 0) || filepath.IsAbs(linkname) || strings.HasPrefix(filepath.ToSlash(linkname), "/") {
				return fmt.Errorf("herdr-core archive symlink %q -> %q escapes destination", hdr.Name, linkname)
			}
			joined := path.Join(path.Dir(filepath.ToSlash(rel)), filepath.ToSlash(linkname))
			if joined == ".." || strings.HasPrefix(joined, "../") || strings.HasPrefix(joined, "/") {
				return fmt.Errorf("herdr-core archive symlink %q -> %q escapes destination", hdr.Name, linkname)
			}
			if err := ensureRootDir(root, parent); err != nil {
				return err
			}
			if err := os.Symlink(linkname, filepath.Join(cleanDst, rel)); err != nil {
				return err
			}
			symlinks = append(symlinks, rel)
		default:
			return fmt.Errorf("unsupported tar entry type %d for %q", hdr.Typeflag, hdr.Name)
		}
	}
	for _, linkRel := range symlinks {
		if _, err := root.Stat(linkRel); err != nil {
			return fmt.Errorf("herdr-core archive symlink %q invalid or escapes destination: %w", linkRel, err)
		}
	}
	return nil
}

func ensureRootDir(root *os.Root, relDir string) error {
	if relDir == "" || relDir == "." {
		return nil
	}
	var cur string
	for _, part := range strings.Split(filepath.ToSlash(relDir), "/") {
		if part == "" || part == "." {
			continue
		}
		if cur == "" {
			cur = part
		} else {
			cur = filepath.Join(cur, part)
		}
		info, err := root.Lstat(cur)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return fmt.Errorf("herdr-core archive parent %q is not a directory", cur)
			}
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := root.Mkdir(cur, 0755); err != nil {
			return err
		}
	}
	return nil
}

func safeTarRelPath(name string) (string, error) {
	if strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("unsafe archive path %q", name)
	}
	slash := filepath.ToSlash(name)
	if strings.HasPrefix(slash, "/") {
		return "", fmt.Errorf("unsafe archive path %q", name)
	}
	for _, seg := range strings.Split(slash, "/") {
		if seg == ".." {
			return "", fmt.Errorf("unsafe archive path %q", name)
		}
	}
	slash = strings.TrimPrefix(slash, "./")
	if slash == "" || slash == "." {
		return ".", nil
	}
	clean := filepath.Clean(filepath.FromSlash(slash))
	if clean == "." {
		return ".", nil
	}
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.IsAbs(clean) {
		return "", fmt.Errorf("unsafe archive path %q", name)
	}
	return clean, nil
}

// findExtractedBinary returns the executable inside dir (preferring the macOS
// Herdr Core.app bundle on darwin) and the .app bundle path when present.
func findExtractedBinary(dir, goos string) (binPath, appBundle string, err error) {
	clean := filepath.Clean(dir)
	if strings.HasSuffix(clean, ".app") {
		cand := filepath.Join(clean, "Contents", "MacOS", "herdr-core")
		if isExecutableFile(cand) {
			return cand, clean, nil
		}
	}
	bundleDir := filepath.Join(clean, "Herdr Core.app")
	bundleBin := filepath.Join(bundleDir, "Contents", "MacOS", "herdr-core")
	standalone := filepath.Join(clean, "herdr-core")
	if goos == "darwin" {
		if isExecutableFile(bundleBin) {
			return bundleBin, bundleDir, nil
		}
		if isExecutableFile(standalone) {
			return standalone, "", nil
		}
	} else {
		if isExecutableFile(standalone) {
			return standalone, "", nil
		}
		if isExecutableFile(bundleBin) {
			return bundleBin, bundleDir, nil
		}
	}
	return "", "", fmt.Errorf("no executable herdr-core found in %s", dir)
}

func isExecutableFile(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir() && info.Mode()&0111 != 0
}

func flockRetry(fd, how int) error {
	for {
		err := syscall.Flock(fd, how)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func randHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
