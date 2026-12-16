package install

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"loom/internal/binname"
	"loom/internal/paths"
)

// AbsPath resolves symlink/.. before Abs or Join can select another
// installation. Leave the last component intact so the link can be replaced.
func AbsPath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = cwd + "/" + path
	}
	if _, name := filepath.Split(path); name == "" || name == "." || name == ".." {
		return "", fmt.Errorf("需要程序文件路径：%s", path)
	}
	if filepath.Clean(path) == path {
		return path, nil
	}
	// Check search permissions and the kernel's link limit on the full
	// path. The installation link itself may not exist yet.
	if _, err := os.Stat(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return paths.CleanParentPath(context.Background(), path)
}

// Follow one hop, relative to the directory containing the link.
func linkTarget(path string) (string, error) {
	target, err := os.Readlink(path)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(target) {
		dir, _ := filepath.Split(path)
		target = dir + target
	}
	return AbsPath(target)
}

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
	if a == b {
		return true
	}
	if filepath.Base(a) != filepath.Base(b) {
		return false
	}
	a, aerr := AbsPath(a)
	b, berr := AbsPath(b)
	return aerr == nil && berr == nil && paths.SameDir(filepath.Dir(a), filepath.Dir(b))
}

func (l Layout) versionPath(exe string) bool {
	path, err := AbsPath(exe)
	if err != nil || !binname.IsPath(path) {
		return false
	}
	root := filepath.Dir(filepath.Dir(path))
	return root == l.Base || l.inStore(root)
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

// LookupInvocation finds argv[0] without LookPath's Join folding a PATH
// directory such as /bin/step/.. before the kernel follows step.
func LookupInvocation(arg string) (string, error) {
	if strings.Contains(arg, "/") {
		return exec.LookPath(arg)
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			dir = "."
		}
		path, err := exec.LookPath(dir + "/" + arg)
		if err != nil {
			continue
		}
		if !filepath.IsAbs(path) {
			return path, exec.ErrDot
		}
		return path, nil
	}
	return "", exec.ErrNotFound
}

// Linux resolves argv[0]'s symlink in os.Executable. Only keep an invocation
// link that still names this image. Saved tasks never use the drainer's argv.
func (l Layout) invokedLink(arg string, image os.FileInfo) string {
	if arg == "" || image == nil || !image.Mode().IsRegular() || filepath.Base(arg) == binname.Legacy {
		return ""
	}
	path, err := LookupInvocation(arg)
	if err != nil {
		return ""
	}
	if filepath.Base(path) == "argo-cli" {
		// EnsureCLI points this alias at the install link, not the image.
		path, err = linkTarget(path)
	} else {
		path, err = AbsPath(path)
	}
	if err != nil || l.versionDir(path) == "" {
		return ""
	}
	if fi, err := os.Lstat(path); err != nil || !isLink(fi) {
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
	return l.versionDir(exe) != "" || l.versionPath(strings.TrimSuffix(exe, " (deleted)"))
}
