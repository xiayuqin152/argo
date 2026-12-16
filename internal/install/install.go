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
// ownership. Install, setup and update share the store lock, atomic link
// switch and pruning policy.
package install

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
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
	if _, err := hex.DecodeString(sha); err != nil {
		return "", fmt.Errorf("无效的 sha256：%w", err)
	}
	return version + "-" + sha[:8], nil
}

// Install copies src into its version directory and atomically switches Link.
// Pruning is conservative: an unowned link, mixed HOME/XDG context or inability
// to identify running versions leaves old versions in place, with a diagnostic.
func (l Layout) Install(src, version string) (string, error) {
	sha, err := FileSHA(src)
	if err != nil {
		return "", err
	}
	return l.InstallChecked(src, version, sha, nil)
}

// InstallChecked pins the copy to sha. A self-update checks the verified
// executable and the current installation under the same lock as Switch.
// savedPlain is the rollback path of a plain-file install, if any.
// keep names executables a supervisor may need after its child exited.
// Refusal leaves Link, its aliases and all previous versions untouched.
func (l Layout) InstallChecked(src, version, sha string, check func(exe, savedPlain string) error, keep ...string) (string, error) {
	return l.withVersion(src, version, sha, func(bin string, created bool) error {
		prev, err := l.switchChecked(bin, created, check)
		if err != nil {
			return err
		}
		if err := l.EnsureCLI(); err != nil {
			fmt.Fprintf(os.Stderr, "Argo: argo-cli 链接未安装：%v；可用 %s cli 调用\n", err, l.Link)
		}
		if err := l.prune(prev, filepath.Dir(bin), keep...); err != nil {
			fmt.Fprintf(os.Stderr, "argo: skipping version pruning: %v\n", err)
		}
		return nil
	})
}

// StageChecked leaves a verified copy for the supervisor without switching
// links or pruning. Only a directory we created can acquire an ownership
// reference. publish will fill in its predecessor at the actual switch.
func (l Layout) StageChecked(src, version, sha string, check func(exe string) error) (string, error) {
	return l.withVersion(src, version, sha, func(bin string, created bool) error {
		if !created {
			return check(bin)
		}
		ref := filepath.Join(filepath.Dir(bin), l.rollbackName())
		if err := os.Symlink(".", ref); err != nil {
			return err
		}
		if err := check(bin); err != nil {
			return errors.Join(err, os.Remove(ref))
		}
		return nil
	})
}

func (l Layout) withVersion(src, version, sha string, use func(string, bool) error) (string, error) {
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
	created, err := ensureVersionDir(dir)
	if err != nil {
		return "", err
	}
	exists, err := existingVersion(bin, sha)
	if err == nil && !exists {
		err = copyAtomic(src, bin, sha)
	}
	if err == nil {
		err = use(bin, created)
		if err != nil && !exists {
			err = errors.Join(err, os.Remove(bin))
		}
	}
	if err != nil {
		if created {
			err = errors.Join(err, os.Remove(dir))
		}
		return "", err
	}
	return dir, nil
}

// LinkState identifies the installation checked by serve while it waits
// for the caller's acknowledgement and drains in-flight requests.
type LinkState struct {
	ID     string `json:"id,omitempty"`
	Target string `json:"target,omitempty"`
}

func (l Layout) LinkIdentity() (LinkState, error) {
	state, _, err := l.linkIdentity()
	return state, err
}

// Keep the exact file information used to compare the staged installation.
func (l Layout) linkIdentity() (LinkState, os.FileInfo, error) {
	info, err := os.Lstat(l.Link)
	if errors.Is(err, os.ErrNotExist) {
		return LinkState{}, nil, nil
	}
	if err != nil {
		return LinkState{}, nil, err
	}
	id := func(info os.FileInfo) string {
		st := info.Sys().(*syscall.Stat_t)
		return fmt.Sprintf("%d:%d:%d:%d", st.Dev, st.Ino, info.Size(), info.ModTime().UnixNano())
	}
	state := LinkState{ID: id(info)}
	if info.Mode()&os.ModeSymlink != 0 {
		state.Target, err = filepath.EvalSymlinks(l.Link)
		if err != nil {
			return LinkState{}, nil, err
		}
		info, err = os.Stat(state.Target)
		if err != nil {
			return LinkState{}, nil, err
		}
		state.ID += "/" + id(info)
	}
	return state, info, nil
}

// RollbackTarget pairs a resolved executable with its pre-upgrade identity.
type RollbackTarget struct {
	Path  string
	Image os.FileInfo
}

// CheckLink runs under InstallChecked's lock, before a plain file is moved.
// A missing installation has no independent rollback target.
func (l Layout) CheckLink(want LinkState) (RollbackTarget, error) {
	link, image, err := l.linkIdentity()
	if err != nil {
		return RollbackTarget{}, err
	}
	if link != want {
		return RollbackTarget{}, errors.New("交接期间 Argo 安装已改变，未切换版本")
	}
	if image == nil {
		return RollbackTarget{}, nil
	}
	target := RollbackTarget{Path: cmp.Or(link.Target, l.Link), Image: image}
	return target, target.Check()
}

// Check rejects redirects, replacements, edits and loss of execute access.
func (t RollbackTarget) Check() error {
	if !filepath.IsAbs(t.Path) {
		return fmt.Errorf("旧版本路径 %q 不是绝对路径", t.Path)
	}
	info, err := os.Lstat(t.Path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !os.SameFile(info, t.Image) || info.Size() != t.Image.Size() || !info.ModTime().Equal(t.Image.ModTime()) {
		return fmt.Errorf("%s 已不是升级前的程序", t.Path)
	}
	if _, err := exec.LookPath(t.Path); err != nil {
		return fmt.Errorf("回滚目标不可执行：%w", err)
	}
	return nil
}

// RestoreLink undoes our switch only if a later install has not superseded it.
// The optional state restore runs between the ownership check and rename,
// under the same store lock as InstallChecked. It must not start an install.
func (l Layout) RestoreLink(failed string, previous RollbackTarget, prepare func() error) (bool, error) {
	unlock, err := l.lockStore()
	if err != nil {
		return false, err
	}
	defer unlock()
	target, err := os.Readlink(l.Link)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.EINVAL) {
		return false, nil
	}
	if err != nil || target != failed {
		return false, err
	}
	if err := previous.Check(); err != nil {
		return false, err
	}
	if prepare != nil {
		if err := prepare(); err != nil {
			return false, err
		}
		// Probing and restoring state can outlive the previous executable.
		if err := previous.Check(); err != nil {
			return false, err
		}
	}
	err = symlinkAtomic(previous.Path, l.Link)
	return err == nil, err
}

func ensureVersionDir(dir string) (created bool, err error) {
	if err := os.Mkdir(dir, 0755); !errors.Is(err, os.ErrExist) {
		return err == nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, fmt.Errorf("版本目录 %s 不是普通目录", dir)
	}
	return false, nil
}

// Directory names only contain eight digest digits. Never replace another
// executable on that evidence alone, including a saved plain-file install.
func existingVersion(bin, sha string) (bool, error) {
	info, err := os.Lstat(bin)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%s 不是普通文件", bin)
	}
	got, err := FileSHA(bin)
	if err != nil {
		return false, err
	}
	if got != sha {
		return false, fmt.Errorf("已有版本 %s 的 sha256 不符，拒绝覆盖", bin)
	}
	return true, nil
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
	sha, err := FileSHA(exe)
	if err != nil {
		return err
	}
	bin := filepath.Join(filepath.Dir(exe), binname.Name)
	exists, err := existingVersion(bin, sha)
	if err != nil {
		return err
	}
	if !exists {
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
	return l.switchChecked(target, false, nil)
}

func (l Layout) switchChecked(target string, created bool, check func(exe, savedPlain string) error) (string, error) {
	prev := ""
	var savedBin string
	if old, err := os.Readlink(l.Link); err == nil {
		if !filepath.IsAbs(old) {
			old = filepath.Join(filepath.Dir(l.Link), old)
		}
		prev = l.versionDir(old)
	}
	// Preserve the existing plain-file install under the same store lock as
	// versioned installs. Moving its inode also updates a running process's
	// executable path, so the supervisor can still name it for rollback.
	if info, err := os.Lstat(l.Link); err == nil && info.Mode().IsRegular() {
		sha, err := FileSHA(l.Link)
		if err != nil {
			return "", err
		}
		saved := filepath.Join(l.Base, "previous-"+sha[:8])
		savedBin = filepath.Join(saved, binname.Name)
		created, err := ensureVersionDir(saved)
		if err != nil {
			return "", err
		}
		if created {
			// Remove only an empty directory left by a refusal.
			defer os.Remove(saved)
		}
		exists, err := existingVersion(savedBin, sha)
		if err != nil {
			return "", err
		}
		if exists {
			// The bytes match, but overwriting an executing inode would
			// orphan its process and break a later rollback.
			release, inUse, err := protectVersion(saved)
			if err != nil {
				return "", err
			}
			if inUse {
				return "", fmt.Errorf("旧版本 %s 仍在运行，拒绝覆盖", savedBin)
			}
			defer release()
		}
	}
	if check != nil {
		if err := check(target, savedBin); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(filepath.Dir(l.Link), 0755); err != nil {
		return "", err
	}
	rollback := prev
	legacy := l.legacyVersionDir()
	if savedBin != "" {
		if err := os.Rename(l.Link, savedBin); err != nil {
			return "", err
		}
		// A plain file was not an owned version link before the switch.
		// Saving it for rollback must not grant permission to prune Base.
		rollback = filepath.Dir(savedBin)
	} else if rollback == "" {
		rollback = legacy
	}
	if err := l.publish(target, rollback, created); err != nil {
		if savedBin != "" {
			err = errors.Join(err, os.Rename(savedBin, l.Link))
		}
		return "", err
	}
	// Only a backup we actually made or the old installation we migrated
	// belongs to us. A matching name elsewhere in Base is not sufficient.
	if savedBin != "" || (legacy != "" && rollback == legacy) {
		if err := os.Symlink(".", filepath.Join(rollback, l.rollbackName())); err != nil && !os.IsExist(err) {
			fmt.Fprintf(os.Stderr, "argo: keeping old installation %s: %v\n", rollback, err)
		}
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

// FileSHA returns the lowercase SHA-256 used by the version store.
func FileSHA(path string) (string, error) {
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
		if got, herr := FileSHA(tmp); herr != nil || got != sha {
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
