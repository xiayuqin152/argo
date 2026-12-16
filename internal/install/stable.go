package install

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"loom/internal/binname"
	"loom/internal/paths"
)

// StablePath keeps an explicit install link or standalone build. For a
// version image, prefer the link that started it, so callbacks survive pruning.
func StablePath(exe string) string {
	if !binname.IsPath(exe) {
		return exe // standalone build or explicitly named custom link
	}
	path, err := stablePath(exe, os.Args[0])
	if err != nil {
		return exe // a running build can still use its own executable
	}
	return path
}

// ResolveRecordedPath recovers a saved executable. Older private runtimes
// sometimes recorded the public argo or loomd link.
func ResolveRecordedPath(exe string) (string, error) {
	return stablePath(exe, "")
}

func stablePath(exe, invoked string) (string, error) {
	if !filepath.IsAbs(exe) {
		return exe, nil
	}
	l, err := DefaultLayout()
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(exe)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	legacy := SameLink(exe, l.LegacyLink())
	// An explicit link takes precedence, even when another link shares the
	// store. The legacy name follows the argo link after migration.
	if isLink(info) && !legacy && l.versionDir(exe) != "" {
		return CheckedExecutable(exe)
	}
	if exe != l.Link && !legacy && l.versionPath(exe) {
		return l.stableVersion(exe, invoked, info)
	}
	if invoked != "" && info != nil && info.Mode().IsRegular() {
		return exe, nil
	}
	if legacy {
		if path, err := l.managedBinary(l.Link); err == nil {
			return path, nil
		}
	}
	private := l.macRuntimeLink()
	if private != "" && (legacy || SameLink(exe, l.Link) || SameLink(exe, private)) {
		// Sibling directories alone say nothing. A dangling private link
		// still identifies a lost installation.
		fi, err := os.Lstat(private)
		if err != nil && !os.IsNotExist(err) {
			return "", err
		}
		if isLink(fi) {
			path, err := l.managedBinary(private)
			if err != nil {
				return "", fmt.Errorf("恢复任务执行文件 %s: %w", exe, err)
			}
			return path, nil
		}
	}
	return CheckedExecutable(exe)
}

func isLink(info os.FileInfo) bool { return info != nil && info.Mode()&os.ModeSymlink != 0 }

// SameLink compares directory entries, resolving aliases of their parent.
// Two links to the same image can switch independently.
func SameLink(a, b string) bool {
	return a == b || filepath.Base(a) == filepath.Base(b) && paths.SameDir(filepath.Dir(a), filepath.Dir(b))
}

func (l Layout) versionPath(exe string) bool {
	root := filepath.Dir(filepath.Dir(exe))
	return binname.IsPath(exe) && (root == l.Base || l.inStore(root))
}

func (l Layout) stableVersion(exe, invoked string, image os.FileInfo) (string, error) {
	if link := l.invokedLink(invoked, image); link != "" {
		return link, nil
	}
	var candidate string
	for _, path := range []string{l.Link, l.macRuntimeLink()} {
		if path == "" || l.versionDir(path) == "" {
			continue
		}
		if target, err := os.Stat(path); err == nil && os.SameFile(target, image) {
			candidate = path
			break
		}
		if candidate != "" {
			// Neither link names this image. Don't guess which one upgraded,
			// even if only one is executable.
			candidate = ""
			break
		}
		candidate = path
	}
	if candidate != "" {
		if path, err := CheckedExecutable(candidate); err == nil {
			return path, nil
		}
	}
	return l.managedBinary(exe)
}

// Linux resolves argv[0]'s symlink in os.Executable. Only keep an invocation
// link that still names this image. Saved tasks never use the drainer's argv.
func (l Layout) invokedLink(arg string, image os.FileInfo) string {
	if arg == "" || image == nil || !image.Mode().IsRegular() || filepath.Base(arg) == binname.Legacy {
		return ""
	}
	path, err := exec.LookPath(arg)
	if err != nil {
		return ""
	}
	if filepath.Base(path) == "argo-cli" {
		// EnsureCLI points this alias at the install link, not the image.
		link, err := os.Readlink(path)
		if err != nil {
			return ""
		}
		if !filepath.IsAbs(link) {
			link = filepath.Join(filepath.Dir(path), link)
		}
		path = link
	}
	if fi, err := os.Lstat(path); err != nil || !isLink(fi) {
		return ""
	}
	path, err = filepath.Abs(path)
	if err != nil || l.versionDir(path) == "" {
		return ""
	}
	if fi, err := os.Stat(path); err != nil || !os.SameFile(fi, image) {
		return ""
	}
	return path
}

// The sibling roots locate the Mac runtime candidate for old records. Its
// target still has to belong to this store.
func (l Layout) macRuntimeLink() string {
	data := filepath.Dir(filepath.Dir(l.Base))
	root := filepath.Dir(data)
	state, want := os.Getenv("XDG_STATE_HOME"), filepath.Join(root, "state")
	if filepath.Base(data) != "data" || state != want && !paths.SameDir(state, want) {
		return ""
	}
	return filepath.Join(root, "bin", binname.Name)
}

// CheckedExecutable requires a regular file executable by the current user.
func CheckedExecutable(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s 不是普通文件", path)
	}
	return exec.LookPath(path)
}

func (l Layout) managedBinary(path string) (string, error) {
	if l.versionDir(path) == "" {
		return "", fmt.Errorf("无法在版本目录 %s 中验证任务执行文件 %s", l.Base, path)
	}
	return CheckedExecutable(path)
}

// Manages reports whether exe is the binary of a version directory in this
// store, under either name. A live process can have had its version directory unlinked under it,
// so the path of an already-deleted file still names a managed version
// (paths.Executable drops the kernel's "(deleted)" suffix for this reason).
func (l Layout) Manages(exe string) bool {
	if l.versionDir(exe) != "" {
		return true
	}
	clean, err := filepath.Abs(strings.TrimSuffix(exe, " (deleted)"))
	if err != nil || !binname.IsPath(clean) {
		return false
	}
	return l.inStore(filepath.Dir(filepath.Dir(clean)))
}
