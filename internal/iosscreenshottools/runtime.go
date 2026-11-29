package iosscreenshottools

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"loom/internal/devicetools"
)

// CPython build-standalone 3.13.17+20261021, from the hash-verified
// pbs-installer 2026.10.25 release catalog. License files stay in the archive.
var runtimes = map[devicetools.Platform]devicetools.Artifact{
	{GOOS: "linux", GOARCH: "amd64"}:  {URL: "https://github.com/astral-sh/python-build-standalone/releases/download/20261021/cpython-3.13.17%2B20261021-x86_64-unknown-linux-gnu-install_only_stripped.tar.gz", SHA256: "f829adc9d888e76c8801b4799ed444188d35239fcae3a9808a99ec5cb0d8d92c", Size: 35356674},
	{GOOS: "linux", GOARCH: "arm64"}:  {URL: "https://github.com/astral-sh/python-build-standalone/releases/download/20261021/cpython-3.13.17%2B20261021-aarch64-unknown-linux-gnu-install_only_stripped.tar.gz", SHA256: "c6857c65b996701a5da104cbb49b35249c0c026dc0664239b04f7156aa88326a", Size: 29455505},
	{GOOS: "darwin", GOARCH: "arm64"}: {URL: "https://github.com/astral-sh/python-build-standalone/releases/download/20261021/cpython-3.13.17%2B20261021-aarch64-apple-darwin-install_only_stripped.tar.gz", SHA256: "8dc60610a82f1e73be7faf964383e02520f95f6e39592a5c37c3809f5a7b798e", Size: 25286365},
	{GOOS: "darwin", GOARCH: "amd64"}: {URL: "https://github.com/astral-sh/python-build-standalone/releases/download/20261021/cpython-3.13.17%2B20261021-x86_64-apple-darwin-install_only_stripped.tar.gz", SHA256: "ce9c748c8f7525c0052247edb2435fdb1cac89c77e687e0e199eaf2b827668c2", Size: 25020318},
}

func RuntimeFor(platform devicetools.Platform) (devicetools.Artifact, error) {
	artifact, ok := runtimes[platform]
	if !ok {
		return devicetools.Artifact{}, fmt.Errorf("iOS 截图 runtime 不支持 %s-%s", platform.GOOS, platform.GOARCH)
	}
	return artifact, nil
}

// Python's distribution contains relative symlinks, including terminfo links
// using '..'. Permit links that remain inside the archive, never link parents.
func extractRuntime(archive, destination string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var total int64
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := path.Clean(h.Name)
		if name == "python" && h.Typeflag == tar.TypeDir {
			if err := runtimeParents(destination, "python"); err != nil {
				return err
			}
			continue
		}
		if !strings.HasPrefix(name, "python/") || path.IsAbs(h.Name) {
			return fmt.Errorf("Python 归档路径越界")
		}
		if err := runtimeParents(destination, path.Dir(name)); err != nil {
			return err
		}
		target := filepath.Join(destination, filepath.FromSlash(name))
		switch h.Typeflag {
		case tar.TypeDir:
			if err := runtimeParents(destination, name); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if h.Size < 0 || h.Size > 128<<20 || total > 512<<20-h.Size {
				return fmt.Errorf("Python 归档解压体积超过上限")
			}
			total += h.Size
			out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, os.FileMode(h.Mode)&0755|0600)
			if err != nil {
				return err
			}
			_, copyErr := io.CopyN(out, tr, h.Size)
			closeErr := out.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
		case tar.TypeSymlink:
			link := path.Clean(path.Join(path.Dir(name), h.Linkname))
			if path.IsAbs(h.Linkname) || !strings.HasPrefix(link, "python/") {
				return fmt.Errorf("Python 归档软链接越界")
			}
			if err := os.Symlink(h.Linkname, target); err != nil {
				return err
			}
		default:
			return fmt.Errorf("Python 归档包含不支持的文件类型")
		}
	}
}

func runtimeParents(destination, relative string) error {
	if err := os.MkdirAll(destination, 0700); err != nil {
		return err
	}
	dir := destination
	for _, part := range strings.Split(relative, "/") {
		dir = filepath.Join(dir, part)
		if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
			return err
		}
		info, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("Python 归档父目录不是普通目录")
		}
	}
	return nil
}
