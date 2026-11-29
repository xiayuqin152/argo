// Package install keeps the daemon binary in versioned directories (api.md
// v1.10):
//
//	~/.local/share/loom/bin/<version>-<sha8>/argo
//	~/.local/bin/argo -> the current one (switched atomically)
//
// Argo 1.0.9 and older called the binary loomd; legacy.go moves such an
// installation to the new name.
//
// The previous and running versions stay for rollback and restart. Older managed
// versions are removed only when the previous link and HOME/XDG context establish
// ownership. Two Macs with different versions each keep their own directory, and
// the link points at whoever connected last.
//
// CLI install/setup and the gateway upgrade operation all use Layout.Install
// for the same store lock, atomic link switch and safe pruning policy.
package install

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"loom/internal/binname"
)

// Layout names the version store and the link.
type Layout struct {
	Base string // ~/.local/share/loom/bin (XDG_DATA_HOME)
	Link string // ~/.local/bin/argo
}

// DefaultLayout follows XDG_DATA_HOME like the Mac's remote scripts.
func DefaultLayout() (Layout, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Layout{}, err
	}
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		data = filepath.Join(home, ".local", "share")
	}
	if !filepath.IsAbs(data) {
		return Layout{}, errors.New("XDG_DATA_HOME must be an absolute path")
	}
	return Layout{Base: filepath.Join(data, "loom", "bin"), Link: filepath.Join(home, ".local", "bin", binname.Name)}, nil
}

var (
	versionRE  = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,64}$`)
	previousRE = regexp.MustCompile(`^previous-[0-9a-f]{8}$`)
)

// RelocatedPlain reports whether actual is the Linux /proc/<pid>/exe path of a
// plain-file install originally recorded at recorded that Layout.Switch moved
// to <Base>/previous-<sha8>/argo while replacing recorded with a managed symlink.
func (l Layout) RelocatedPlain(recorded, actual string) bool {
	if !binname.IsPath(recorded) || !binname.IsPath(actual) {
		return false
	}
	actualDir := filepath.Dir(filepath.Clean(actual))
	if !previousRE.MatchString(filepath.Base(actualDir)) || !l.inStore(filepath.Dir(actualDir)) {
		return false
	}
	samePath := func(a, b string) bool {
		if a == "" || b == "" {
			return false
		}
		if filepath.Clean(a) == filepath.Clean(b) {
			return true
		}
		if filepath.Base(a) != filepath.Base(b) {
			return false
		}
		da, ea := filepath.EvalSymlinks(filepath.Dir(a))
		db, eb := filepath.EvalSymlinks(filepath.Dir(b))
		return ea == nil && eb == nil && filepath.Clean(da) == filepath.Clean(db)
	}
	if samePath(recorded, l.Link) || samePath(recorded, l.LegacyLink()) {
		return true
	}
	if target, err := os.Readlink(recorded); err == nil {
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(recorded), target)
		}
		return l.Manages(target)
	}
	return false
}

// DirName is <version>-<first 8 hex of sha256>.
func DirName(version, sha string) (string, error) {
	if !versionRE.MatchString(version) || strings.HasPrefix(version, ".") {
		return "", fmt.Errorf("版本号「%s」只能包含字母、数字和 . _ + -", version)
	}
	if len(sha) != 64 {
		return "", errors.New("内部错误：sha256 长度不对")
	}
	return version + "-" + sha[:8], nil
}

// Install copies src into its version directory and atomically switches Link.
// Pruning is conservative: an unowned link, mixed HOME/XDG context or inability
// to identify running versions leaves old versions in place, with a diagnostic.
func (l Layout) Install(src, version string) (string, error) {
	sha, err := fileSHA(src)
	if err != nil {
		return "", err
	}
	name, err := DirName(version, sha)
	if err != nil {
		return "", err
	}
	// Copy, switch and prune share one cross-process lock. Otherwise another
	// installer could remove a freshly copied version before its link switch.
	unlock, err := l.lockStore()
	if err != nil {
		return "", err
	}
	defer unlock()
	dir := filepath.Join(l.Base, name)
	bin := filepath.Join(dir, binname.Name)
	if got, err := fileSHA(bin); err != nil || got != sha {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return "", err
		}
		if err := copyAtomic(src, bin, sha); err != nil {
			return "", err
		}
	}
	prev, err := l.Switch(bin)
	if err != nil {
		return "", err
	}
	if prev == "" {
		// The first install under this name: the previous version is the
		// one the loomd link of an older Argo points at.
		prev = l.legacyVersionDir()
	}
	if err := l.EnsureCLI(); err != nil {
		fmt.Fprintf(os.Stderr, "Argo: argo-cli 链接未安装：%v；可用 %s cli 调用\n", err, l.Link)
	}
	if err := l.prune(prev, dir); err != nil {
		fmt.Fprintf(os.Stderr, "argo: skipping version pruning: %v\n", err)
	}
	return dir, nil
}

// lockStore takes the store's cross-process install lock.
func (l Layout) lockStore() (unlock func(), err error) {
	if err := os.MkdirAll(l.Base, 0755); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(l.Base, ".install.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		lock.Close()
		return nil, err
	}
	return func() { lock.Close() }, nil
}

// Adopt gives the version directory that holds exe, a managed binary still
// under the name Argo 1.0.9 used (<version>/loomd), the current name and
// switches Link to it, so a serve the old code installed and started can
// finish the move to argo by itself. Nothing is pruned: the old supervisor
// and ptyd still run from the directories next to it.
func (l Layout) Adopt(exe string) error {
	if !l.Manages(exe) {
		return fmt.Errorf("%s 不在版本目录 %s 里", exe, l.Base)
	}
	unlock, err := l.lockStore()
	if err != nil {
		return err
	}
	defer unlock()
	sha, err := fileSHA(exe)
	if err != nil {
		return err
	}
	bin := filepath.Join(filepath.Dir(exe), binname.Name)
	if got, err := fileSHA(bin); err != nil || got != sha {
		if err := copyAtomic(exe, bin, sha); err != nil {
			return err
		}
	}
	if _, err := l.Switch(bin); err != nil {
		return err
	}
	if err := l.EnsureCLI(); err != nil {
		fmt.Fprintf(os.Stderr, "Argo: argo-cli 链接未安装：%v；可用 %s cli 调用\n", err, l.Link)
	}
	return nil
}

// Switch points Link at target by renaming a fresh symlink over it (atomic:
// a concurrent `argo …` sees the old or the new binary, never neither).
// It returns the version directory the link pointed into before, if any.
func (l Layout) Switch(target string) (string, error) {
	prev := ""
	if old, err := os.Readlink(l.Link); err == nil {
		if !filepath.IsAbs(old) {
			old = filepath.Join(filepath.Dir(l.Link), old)
		}
		prev = l.versionDir(old)
	}
	if err := os.MkdirAll(filepath.Dir(l.Link), 0755); err != nil {
		return "", err
	}
	// Preserve the existing plain-file install under the same store lock as
	// versioned installs. Moving its inode also updates a running process's
	// executable path, so the supervisor can still name it for rollback.
	if info, err := os.Lstat(l.Link); err == nil && info.Mode().IsRegular() {
		sha, err := fileSHA(l.Link)
		if err != nil {
			return "", err
		}
		saved := filepath.Join(l.Base, "previous-"+sha[:8])
		if err := os.MkdirAll(saved, 0755); err != nil {
			return "", err
		}
		if err := os.Rename(l.Link, filepath.Join(saved, binname.Name)); err != nil {
			return "", err
		}
		// A plain file was not an owned version link before the switch.
		// Saving it for rollback must not grant permission to prune Base.
	}
	if err := symlinkAtomic(target, l.Link); err != nil {
		return "", err
	}
	return prev, nil
}

// symlinkAtomic points link at target by renaming a fresh symlink over it.
func symlinkAtomic(target, link string) error {
	tmp := link + "." + randomHex()
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, link); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func fileSHA(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyAtomic(src, dest, sha string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := filepath.Join(filepath.Dir(dest), "."+binname.Name+"."+randomHex())
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0700)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		if got, herr := fileSHA(tmp); herr != nil || got != sha {
			err = errors.New("复制后的 argo 校验不一致")
		}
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

func randomHex() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
