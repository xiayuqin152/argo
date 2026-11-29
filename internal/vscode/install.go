package vscode

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Extraction limits guard against archive bombs.
const (
	maxExtractBytes   = 2 << 30
	maxExtractEntries = 100000
)

// fileSHA256 hashes the open file from its start.
func fileSHA256(f *os.File) (string, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Install verifies tarball against the pinned sha256, extracts it into a
// temporary directory next to the install and renames it into place, so
// the install directory either holds a complete release or does not exist.
// An existing install is kept. It returns the install directory.
func Install(l Layout, tarball string) (string, error) {
	f, err := os.Open(tarball)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sum, err := fileSHA256(f)
	if err != nil {
		return "", err
	}
	a, ok := releases[sum]
	if !ok {
		return "", fmt.Errorf("安装包 sha256 %s 不是 openvscode-server %s 的发行包", sum, Version)
	}
	if a != l.Arch {
		return "", fmt.Errorf("安装包是 linux-%s，本地需要 linux-%s", a, l.Arch)
	}
	if l.Installed() {
		return l.Install, nil
	}
	if err := os.MkdirAll(l.Root, 0755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(l.Root, ".install-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	// Hash what is actually extracted, so a file changed after the first
	// check is caught before it is installed.
	h := sha256.New()
	if err := extractTarGz(io.TeeReader(f, h), tmp, h); err != nil {
		return "", fmt.Errorf("解包失败：%w", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sum {
		return "", errors.New("安装包在解包过程中被修改")
	}
	top := filepath.Join(tmp, filepath.Base(l.Install))
	staged := l
	staged.Install = top
	if !staged.Installed() {
		return "", fmt.Errorf("安装包里没有 %s/bin/openvscode-server", filepath.Base(l.Install))
	}
	if err := os.Rename(top, l.Install); err != nil {
		if l.Installed() { // another install won the race
			return l.Install, nil
		}
		return "", err
	}
	return l.Install, nil
}

// extractTarGz extracts a gzip tar stream into dest, an empty directory.
// No entry may leave dest: absolute names and ".." are refused, nothing is
// written through a symlink, and every symlink must resolve inside dest.
// When sum is non-nil the rest of the stream is drained into it.
func extractTarGz(r io.Reader, dest string, sum hash.Hash) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gz.Close()
	if err := extractTar(gz, dest); err != nil {
		return err
	}
	if sum != nil {
		_, err = io.Copy(io.Discard, r) // trailing bytes after the gzip member
	}
	return err
}

// entryName validates an archive member name and returns it cleaned
// (slash-separated, relative).
func entryName(name string) (string, error) {
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\x00") {
		return "", fmt.Errorf("非法条目名 %q", name)
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return "", fmt.Errorf("条目 %q 含有上级目录（..）", name)
		}
	}
	return path.Clean(name), nil
}

// ensureParents creates the parent directories of rel under dest, refusing
// any existing component that is not a real directory (e.g. a symlink).
func ensureParents(dest, rel string) error { return walkParents(dest, rel, true) }

// walkParents checks (and with create, makes) every parent of rel.
func walkParents(dest, rel string, create bool) error {
	dir := path.Dir(rel)
	if dir == "." {
		return nil
	}
	cur := dest
	for _, part := range strings.Split(dir, "/") {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if create && errors.Is(err, os.ErrNotExist) {
			if err := os.Mkdir(cur, 0755); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("条目 %q 经过非目录（符号链接？）%q", rel, part)
		}
	}
	return nil
}

// filePerm keeps the execute bits, always lets the owner read and write,
// and drops setuid/setgid/sticky and group/other write.
func filePerm(mode int64) os.FileMode {
	return (os.FileMode(mode)&0777 | 0600) &^ 0022
}

func extractTar(r io.Reader, dest string) error {
	tr := tar.NewReader(r)
	var total int64
	dirModes := map[string]os.FileMode{}
	var links []string
	for n := 0; ; n++ {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if n >= maxExtractEntries {
			return errors.New("条目过多")
		}
		rel, err := entryName(h.Name)
		if err != nil {
			return err
		}
		if rel == "." {
			continue
		}
		if err := ensureParents(dest, rel); err != nil {
			return err
		}
		target := filepath.Join(dest, filepath.FromSlash(rel))
		switch h.Typeflag {
		case tar.TypeDir:
			info, err := os.Lstat(target)
			switch {
			case errors.Is(err, os.ErrNotExist):
				if err := os.Mkdir(target, 0755); err != nil {
					return err
				}
			case err != nil:
				return err
			case !info.IsDir():
				return fmt.Errorf("目录条目 %q 与已有的非目录冲突", rel)
			}
			dirModes[target] = (os.FileMode(h.Mode)&0777 | 0700) &^ 0022
		case tar.TypeReg: // the reader reports old-style TypeRegA as TypeReg
			if h.Size < 0 || total+h.Size > maxExtractBytes {
				return errors.New("解包后体积超过上限")
			}
			total += h.Size
			// O_EXCL refuses an existing file and does not follow a symlink.
			out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, filePerm(h.Mode))
			if err != nil {
				return err
			}
			if _, err := io.CopyN(out, tr, h.Size); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
			if err := os.Chmod(target, filePerm(h.Mode)); err != nil { // umask-independent
				return err
			}
		case tar.TypeSymlink:
			ln := h.Linkname
			if ln == "" || strings.HasPrefix(ln, "/") {
				return fmt.Errorf("符号链接 %q 的目标 %q 是绝对路径", rel, ln)
			}
			resolved := path.Join(path.Dir(rel), ln)
			if resolved == ".." || strings.HasPrefix(resolved, "../") {
				return fmt.Errorf("符号链接 %q 指向目标目录之外", rel)
			}
			if err := os.Symlink(ln, target); err != nil {
				return err
			}
			links = append(links, target)
		case tar.TypeLink:
			src, err := entryName(h.Linkname)
			if err != nil {
				return err
			}
			if err := walkParents(dest, src, false); err != nil {
				return err
			}
			srcPath := filepath.Join(dest, filepath.FromSlash(src))
			info, err := os.Lstat(srcPath)
			if err != nil || !info.Mode().IsRegular() {
				return fmt.Errorf("硬链接 %q 的目标 %q 不是已解出的普通文件", rel, src)
			}
			if err := os.Link(srcPath, target); err != nil {
				return err
			}
		case tar.TypeXGlobalHeader:
		default:
			return fmt.Errorf("不支持的条目类型 %q（%q）", h.Typeflag, rel)
		}
	}
	// Symlinks may point at members extracted after them, so their final
	// targets are checked once everything is in place.
	root, err := filepath.EvalSymlinks(dest)
	if err != nil {
		return err
	}
	for _, l := range links {
		real, err := filepath.EvalSymlinks(l)
		if err != nil {
			return fmt.Errorf("符号链接 %q 无法解析：%w", l, err)
		}
		if !within(real, root) {
			return fmt.Errorf("符号链接 %q 指向目标目录之外", l)
		}
	}
	for dir, mode := range dirModes {
		if err := os.Chmod(dir, mode); err != nil {
			return err
		}
	}
	return nil
}

// within reports whether p is dir or inside it (both cleaned, absolute).
func within(p, dir string) bool {
	if dir == "/" {
		return true
	}
	return p == dir || strings.HasPrefix(p, dir+string(filepath.Separator))
}
