package statefile

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"loom/internal/paths"
)

// Rolling backups (D68): a snapshot copies every registered user-state file
// (never a cache) into <state>/backups/<id>/<root>/<rel>, with a manifest of
// what it holds. serve takes one per hour when something changed, every
// upgrade entry takes one before switching binaries, and a restore takes one
// first so it can itself be undone. Each reason keeps its newest Keep.

// Keep is how many snapshots of one reason are kept.
const Keep = 5

// Snapshot reasons.
const (
	ReasonHourly     = "hourly"
	ReasonPreUpgrade = "pre-upgrade"
	ReasonPreRestore = "pre-restore"
	ReasonManual     = "manual"
)

// Dirs are the roots a snapshot reads and a restore writes.
type Dirs struct {
	Config string
	State  string
}

// DefaultDirs are the user's ConfigDir and StateDir.
func DefaultDirs() (Dirs, error) {
	c, err := paths.ConfigDir()
	if err != nil {
		return Dirs{}, err
	}
	s, err := paths.StateDir()
	if err != nil {
		return Dirs{}, err
	}
	return Dirs{Config: c, State: s}, nil
}

func (d Dirs) root(r Root) string {
	if r == ConfigRoot {
		return d.Config
	}
	return d.State
}

// BackupRoot is <state>/backups.
func (d Dirs) BackupRoot() string { return filepath.Join(d.State, "backups") }

// Snapshot is one backup set.
type Snapshot struct {
	Version int        `json:"version"`
	ID      string     `json:"id"`
	Created time.Time  `json:"created"`
	Reason  string     `json:"reason"`
	Build   string     `json:"build,omitempty"`
	Files   []SnapFile `json:"files"`
	Dir     string     `json:"-"`
	// Pinned snapshots are named by a recovery message (restoreHint) and
	// left out of the rotation.
	Pinned bool `json:"pinned,omitempty"`
}

// pinFile in a snapshot directory pins it; it lists the files whose
// recovery hints name the snapshot (pinRef).
const pinFile = "pinned"

// SnapFile is one file of a snapshot.
type SnapFile struct {
	Class   string `json:"class"`
	Kind    string `json:"kind"`
	Root    Root   `json:"root"`
	Rel     string `json:"rel"`
	Version int    `json:"version"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
}

// Classes reports the classes the snapshot holds files of.
func (s Snapshot) Classes() []string {
	seen := map[string]bool{}
	var out []string
	for _, f := range s.Files {
		if !seen[f.Class] {
			seen[f.Class] = true
			out = append(out, f.Class)
		}
	}
	sort.Strings(out)
	return out
}

var reasonPattern = regexp.MustCompile(`^[a-z][a-z-]{0,31}$`)

// files lists the regular files of k under d.
func (d Dirs) files(k *Kind) ([]string, error) {
	// The root is a literal path (a home may contain * ? [); only the
	// kind's own pattern is a glob.
	matches, err := filepath.Glob(filepath.Join(escapeGlob(d.root(k.Root)), k.Glob))
	if err != nil {
		return nil, err
	}
	out := matches[:0]
	for _, m := range matches {
		if info, err := os.Lstat(m); err == nil && info.Mode().IsRegular() {
			out = append(out, m)
		}
	}
	sort.Strings(out)
	return out, nil
}

func escapeGlob(path string) string {
	var b strings.Builder
	for _, r := range path {
		if strings.ContainsRune(`*?[\`, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// TakeSnapshot copies the current user state. With skipUnchanged, a
// snapshot whose files equal the newest one of the same reason is not taken
// and that one is returned instead (the hourly timer uses it).
func TakeSnapshot(d Dirs, reason, build string, skipUnchanged bool) (Snapshot, error) {
	if !reasonPattern.MatchString(reason) {
		return Snapshot{}, fmt.Errorf("statefile: invalid snapshot reason %q", reason)
	}
	now := time.Now().UTC()
	snap := Snapshot{Version: 1, Created: now, Reason: reason, Build: build, Files: []SnapFile{}}
	type pending struct {
		src string
		b   []byte
	}
	var data []pending
	for _, k := range Kinds() {
		if k.Cache {
			continue
		}
		list, err := d.files(k)
		if err != nil {
			return Snapshot{}, err
		}
		for _, p := range list {
			b, err := os.ReadFile(p)
			if errors.Is(err, os.ErrNotExist) {
				continue // removed between the listing and the read
			}
			if err != nil {
				return Snapshot{}, err
			}
			rel, err := filepath.Rel(d.root(k.Root), p)
			if err != nil {
				return Snapshot{}, err
			}
			v, _ := versionOf(bytes.TrimSpace(b))
			sum := sha256.Sum256(b)
			snap.Files = append(snap.Files, SnapFile{Class: k.Class, Kind: k.Name, Root: k.Root, Rel: filepath.ToSlash(rel), Version: v, Size: int64(len(b)), SHA256: hex.EncodeToString(sum[:])})
			data = append(data, pending{p, b})
		}
	}
	if skipUnchanged {
		if list, err := Snapshots(d); err == nil {
			for _, s := range list {
				if s.Reason == reason {
					if sameFiles(s.Files, snap.Files) {
						return s, nil
					}
					break
				}
			}
		}
	}
	root := d.BackupRoot()
	if err := paths.PrivateDir(root); err != nil {
		return Snapshot{}, err
	}
	tmp, err := os.MkdirTemp(root, ".tmp-")
	if err != nil {
		return Snapshot{}, err
	}
	defer os.RemoveAll(tmp)
	for i, f := range snap.Files {
		dst := filepath.Join(tmp, string(f.Root), filepath.FromSlash(f.Rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
			return Snapshot{}, err
		}
		if err := os.WriteFile(dst, data[i].b, 0600); err != nil {
			return Snapshot{}, err
		}
	}
	snap.ID = now.Format("20060102T150405.000000000Z") + "-" + reason
	b, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return Snapshot{}, err
	}
	if err := os.WriteFile(filepath.Join(tmp, "manifest.json"), append(b, '\n'), 0600); err != nil {
		return Snapshot{}, err
	}
	final := filepath.Join(root, snap.ID)
	if err := os.Rename(tmp, final); err != nil {
		return Snapshot{}, err
	}
	snap.Dir = final
	prune(d, reason)
	return snap, nil
}

func sameFiles(a, b []SnapFile) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Root != b[i].Root || a[i].Rel != b[i].Rel || a[i].SHA256 != b[i].SHA256 {
			return false
		}
	}
	return true
}

// prune keeps the newest Keep snapshots of reason, and every pinned one.
func prune(d Dirs, reason string) {
	releasePins(d)
	list, err := Snapshots(d)
	if err != nil {
		return
	}
	n := 0
	for _, s := range list {
		if s.Reason != reason || s.Pinned {
			continue
		}
		if n++; n > Keep {
			os.RemoveAll(s.Dir)
		}
	}
}

// Snapshots lists the snapshots newest first. A directory without a
// readable manifest is not a snapshot (an interrupted one is still .tmp-*).
func Snapshots(d Dirs) ([]Snapshot, error) {
	entries, err := os.ReadDir(d.BackupRoot())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Snapshot
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dir := filepath.Join(d.BackupRoot(), e.Name())
		b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
		if err != nil {
			continue
		}
		var s Snapshot
		if json.Unmarshal(b, &s) != nil || s.ID != e.Name() {
			continue
		}
		s.Dir = dir
		_, err = os.Lstat(filepath.Join(dir, pinFile))
		s.Pinned = err == nil
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out, nil
}

var hints struct {
	mu   sync.Mutex
	byID map[string]string // path and the broken file's stat → hint
}

// restoreHint is the restore command for path once it was set aside or
// found unreadable: `--at` the newest snapshot holding a readable copy of
// it, pinned so the rotation keeps it. A plain `restore <class>` takes the
// newest snapshot, which an hourly backup taken after the damage fills with
// the broken bytes or without the file at all (BG52-02).
func (k *Kind) restoreHint(path string) string { return k.RestoreHint(path) }

// RestoreHint is restoreHint for an owner's own message about path.
func (k *Kind) RestoreHint(path string) string {
	return k.restoreHintMode(path, false)
}

func (k *Kind) restoreHintMode(path string, readOnly bool) string {
	if k.Cache {
		// Never backed up: there is nothing to restore, its owner rebuilds it.
		return "这是缓存，之后会重新生成，不需要恢复"
	}
	if readOnly {
		// A query must neither pin a snapshot nor cache an unpinned hint
		// that could suppress preservation by a later ordinary operation.
		return k.findRestoreHint(path, false)
	}
	key := path
	if info, err := os.Lstat(path); err == nil {
		key += fmt.Sprintf("\x00%d\x00%d", info.Size(), info.ModTime().UnixNano())
	}
	hints.mu.Lock()
	defer hints.mu.Unlock()
	if h, ok := hints.byID[key]; ok {
		return h
	}
	h := k.findRestoreHint(path, true)
	if hints.byID == nil {
		hints.byID = map[string]string{}
	}
	hints.byID[key] = h
	return h
}

func (k *Kind) findRestoreHint(path string, pinBackup bool) string {
	h := fmt.Sprintf("滚动备份里还没有它的可用副本（argo state list 列出备份，argo state restore %s --at <备份 id> 恢复）", k.Class)
	if d, err := DefaultDirs(); err == nil {
		if s, ok := lastGood(d, k, path, pinBackup); ok {
			only := ""
			if rel, ok := relTo(d.root(k.Root), path); ok && strings.ContainsAny(k.Glob, "*?[") {
				only = " --only " + rel // one record: not the whole class
			}
			h = fmt.Sprintf("可用 argo state restore %s --at %s%s 换回 %s 的备份", k.Class, s.ID, only, s.Created.Local().Format("2006-01-02 15:04:05"))
		}
	}
	return h
}

// HintFor is RestoreHint by path: the registered kind whose files include
// path (under the default directories), or the general advice.
func HintFor(path string) string {
	return hintFor(path, false)
}

// HintForReadOnly finds the same recovery advice without pinning backups or
// populating the ordinary hint cache.
func HintForReadOnly(path string) string {
	return hintFor(path, true)
}

func hintFor(path string, readOnly bool) string {
	if d, err := DefaultDirs(); err == nil {
		for _, k := range Kinds() {
			if rel, ok := relTo(d.root(k.Root), path); ok && !k.Cache {
				if m, _ := filepath.Match(k.Glob, filepath.FromSlash(rel)); m {
					return k.restoreHintMode(path, readOnly)
				}
			}
		}
	}
	return "可用 argo state list 查看滚动备份"
}

// lastGood finds the newest snapshot whose copy of path is a readable,
// non-empty document of k. Ordinary recovery hints also pin that snapshot.
func lastGood(d Dirs, k *Kind, path string, pinBackup bool) (Snapshot, bool) {
	rel, ok := relTo(d.root(k.Root), path)
	if !ok {
		return Snapshot{}, false
	}
	list, err := Snapshots(d)
	if err != nil {
		return Snapshot{}, false
	}
	for _, s := range list {
		for _, f := range s.Files {
			if f.Kind != k.Name || f.Rel != rel {
				continue
			}
			if !usableCopy(s, f) {
				break
			}
			if pinBackup {
				pin(d, s, f.Root, f.Rel)
			}
			return s, true
		}
	}
	return Snapshot{}, false
}

// relTo is path relative to root, also when either is reached through a
// symlink (macOS /tmp); the file itself may be gone (quarantined).
func relTo(root, path string) (string, bool) {
	if rel, err := filepath.Rel(root, path); err == nil && filepath.IsLocal(rel) {
		return filepath.ToSlash(rel), true
	}
	r, err1 := filepath.EvalSymlinks(root)
	dir, err2 := filepath.EvalSymlinks(filepath.Dir(path))
	if err1 != nil || err2 != nil {
		return "", false
	}
	rel, err := filepath.Rel(r, filepath.Join(dir, filepath.Base(path)))
	return filepath.ToSlash(rel), err == nil && filepath.IsLocal(rel)
}

// pinRef is one file a recovery hint sent the user to this snapshot for.
type pinRef struct {
	Root Root   `json:"root"`
	Rel  string `json:"rel"`
}

func readPins(dir string) []pinRef {
	var refs []pinRef
	if b, err := os.ReadFile(filepath.Join(dir, pinFile)); err == nil {
		json.Unmarshal(b, &refs)
	}
	return refs
}

// pin keeps s out of the rotation for as long as the file at rel is not
// usable again: a hint names it, so it must still be there when the user
// gets to it (BG81-01). There is no cap; each pin is one broken file.
func pin(d Dirs, s Snapshot, root Root, rel string) {
	refs := readPins(s.Dir)
	for _, r := range refs {
		if r.Root == root && r.Rel == rel {
			return
		}
	}
	b, err := json.Marshal(append(refs, pinRef{root, rel}))
	if err == nil {
		WriteAtomic(filepath.Join(s.Dir, pinFile), b) //nolint:errcheck // without the pin the hint still names the snapshot
	}
}

// releasePins drops the pins whose files all read again (restored or
// rewritten). A pin that names no file (written before pins named theirs)
// is kept.
func releasePins(d Dirs) {
	list, err := Snapshots(d)
	if err != nil {
		return
	}
	for _, s := range list {
		if !s.Pinned {
			continue
		}
		refs := readPins(s.Dir)
		fixed := len(refs) > 0
		for _, r := range refs {
			b, err := os.ReadFile(filepath.Join(d.root(r.Root), filepath.FromSlash(r.Rel)))
			b = bytes.TrimSpace(b)
			if _, verr := versionOf(b); err != nil || verr != nil || len(b) == 0 {
				fixed = false
			}
		}
		if fixed {
			os.Remove(filepath.Join(s.Dir, pinFile))
		}
	}
}

// Classes lists the restorable classes of this build.
func Classes() []string {
	seen := map[string]bool{}
	var out []string
	for _, k := range Kinds() {
		if !k.Cache && !seen[k.Class] {
			seen[k.Class] = true
			out = append(out, k.Class)
		}
	}
	sort.Strings(out)
	return out
}

// usableCopy reports a snapshot file whose bytes match their checksum and
// that its kind reads as a document.
func usableCopy(s Snapshot, f SnapFile) bool {
	k := kindNamed(f.Kind)
	b, err := os.ReadFile(filepath.Join(s.Dir, string(f.Root), filepath.FromSlash(f.Rel)))
	if k == nil || err != nil {
		return false
	}
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != f.SHA256 {
		return false
	}
	return k.readable(bytes.TrimSpace(b))
}

// Restored is the outcome of Restore.
type Restored struct {
	From  Snapshot `json:"from"`
	Saved Snapshot `json:"saved"` // the pre-restore snapshot of the state replaced
	Files []string `json:"files"`
	// Skipped are records the snapshot holds that were deleted since
	// (RestoreOptions.IncludeDeleted brings them back).
	Skipped []string `json:"skipped,omitempty"`
	// Broken are files put back from a copy that is itself not a readable
	// document (the snapshot was taken after the damage).
	Broken []string `json:"broken,omitempty"`
}

// RestoreOptions narrow a Restore (BG54-03).
type RestoreOptions struct {
	// Only is one file of the class, relative to its root as `loomd state
	// list` and the recovery hints write it: only that file is put back.
	Only string
	// IncludeDeleted also brings back records deleted since the snapshot.
	IncludeDeleted bool
}

// deleted reports a record of a multi-record kind that its owner removed
// since the snapshot: neither the file nor a quarantined copy of it is
// there. A single-file kind is never "deleted": its absence is the damage.
func deleted(k *Kind, path string) bool {
	if !strings.ContainsAny(k.Glob, "*?[") {
		return false
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	return !SetAside(path)
}

// Restore puts back the files of class from the newest snapshot taken at or
// before at (zero: the newest) that holds that class (with Only: that file).
// Files are replaced, not merged; files of the class that the snapshot does
// not hold are left alone (a run created after the snapshot keeps its
// record), and records deleted since are skipped and listed. The current
// state is snapshotted first. The caller makes sure serve is not running.
func Restore(d Dirs, class string, at time.Time, build string, opts ...RestoreOptions) (Restored, error) {
	var o RestoreOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	if o.Only != "" {
		o.Only = filepath.ToSlash(filepath.Clean(o.Only)) // matched against the snapshot's own (checked) paths
	}
	known := false
	for _, c := range Classes() {
		known = known || c == class
	}
	if !known {
		return Restored{}, fmt.Errorf("未知的状态类别 %q；可选：%s", class, strings.Join(Classes(), "、"))
	}
	list, err := Snapshots(d)
	if err != nil {
		return Restored{}, err
	}
	var from *Snapshot
	for i := range list {
		if !at.IsZero() && list[i].Created.After(at) {
			continue
		}
		for _, f := range list[i].Files {
			if f.Class != class || o.Only != "" && f.Rel != o.Only {
				continue
			}
			// One record without --at: the newest copy that would help, not
			// the hourly backup of the damage or a tampered one (BG103-05).
			if o.Only != "" && at.IsZero() && !usableCopy(list[i], f) {
				continue
			}
			from = &list[i]
			break
		}
		if from != nil {
			break
		}
	}
	if from == nil && o.Only != "" {
		if at.IsZero() {
			return Restored{}, fmt.Errorf("没有 %s 的可用备份（读得出、校验相符的副本）；argo state list 列出全部备份，可用 --at 指定一份", o.Only)
		}
		return Restored{}, fmt.Errorf("没有包含 %s 的 %s 备份", o.Only, class)
	}
	if from == nil {
		if at.IsZero() {
			return Restored{}, fmt.Errorf("还没有包含 %s 的备份", class)
		}
		return Restored{}, fmt.Errorf("%s 之前没有包含 %s 的备份", at.Local().Format("2006-01-02 15:04:05"), class)
	}
	type put struct {
		dst string
		b   []byte
	}
	var puts []put
	var skipped, broken []string
	for _, f := range from.Files {
		if f.Class != class || o.Only != "" && f.Rel != o.Only {
			continue
		}
		k := kindNamed(f.Kind)
		if k == nil || k.Class != class || k.Root != f.Root {
			return Restored{}, fmt.Errorf("备份 %s 的 %s 不属于本版本的 %s", from.ID, f.Rel, class)
		}
		rel := filepath.FromSlash(f.Rel)
		if ok, _ := filepath.Match(k.Glob, rel); !ok || !filepath.IsLocal(rel) {
			return Restored{}, fmt.Errorf("备份 %s 的路径 %q 不合法", from.ID, f.Rel)
		}
		b, err := os.ReadFile(filepath.Join(from.Dir, string(f.Root), rel))
		if err != nil {
			return Restored{}, fmt.Errorf("读取备份 %s：%w", from.ID, err)
		}
		if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != f.SHA256 {
			return Restored{}, fmt.Errorf("备份 %s 的 %s 校验不符，未恢复任何文件", from.ID, f.Rel)
		}
		dst := filepath.Join(d.root(f.Root), rel)
		if o.Only == "" && !o.IncludeDeleted && deleted(k, dst) {
			skipped = append(skipped, dst)
			continue
		}
		puts = append(puts, put{dst, b})
		if !k.readable(bytes.TrimSpace(b)) {
			broken = append(broken, dst)
		}
	}
	saved, err := TakeSnapshot(d, ReasonPreRestore, build, false)
	if err != nil {
		return Restored{}, fmt.Errorf("恢复前备份当前状态失败，未恢复：%w", err)
	}
	out := Restored{From: *from, Saved: saved, Skipped: skipped, Broken: broken}
	for _, p := range puts {
		if err := WriteAtomic(p.dst, p.b); err != nil {
			return out, fmt.Errorf("恢复 %s：%w（恢复前的状态在备份 %s）", p.dst, err, saved.ID)
		}
		out.Files = append(out.Files, p.dst)
	}
	return out, nil
}

func kindNamed(name string) *Kind {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	return registry.kinds[name]
}

// ScrubFunc decides the fate of one backup copy: nil removes it, otherwise
// the result replaces it (return b itself to keep it as it is).
type ScrubFunc func(root Root, rel string, b []byte) ([]byte, error)

// ScrubBackups applies fn to every file of every snapshot, rewriting the
// manifests, and to every file under each directory of trees (laid out as
// <root>/<rel>, like the supervisor's rollback-backups/<time>). A purge uses
// it so that what it deleted cannot be restored (BG54-01). It reports how
// many copies were removed or changed; a file it could not handle is an
// error but does not stop the others.
func ScrubBackups(d Dirs, trees []string, fn ScrubFunc) (int, error) {
	n := 0
	var errs []error
	snaps, err := Snapshots(d)
	if err != nil {
		return 0, err
	}
	for _, s := range snaps {
		files := s.Files[:0:0]
		changed := false
		for _, f := range s.Files {
			p := filepath.Join(s.Dir, string(f.Root), filepath.FromSlash(f.Rel))
			b, err := os.ReadFile(p)
			if err == nil {
				var out []byte
				if out, err = fn(f.Root, f.Rel, b); err == nil {
					switch {
					case out == nil:
						err = os.Remove(p)
						if err == nil {
							n, changed = n+1, true
							continue
						}
					case !bytes.Equal(out, b):
						if err = WriteAtomic(p, out); err == nil {
							sum := sha256.Sum256(out)
							f.Size, f.SHA256 = int64(len(out)), hex.EncodeToString(sum[:])
							f.Version, _ = versionOf(bytes.TrimSpace(out))
							n, changed = n+1, true
						}
					}
				}
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("备份 %s 的 %s：%w", s.ID, f.Rel, err))
			}
			files = append(files, f)
		}
		if changed {
			s.Files = files
			b, err := json.MarshalIndent(s, "", "  ")
			if err == nil {
				err = WriteAtomic(filepath.Join(s.Dir, "manifest.json"), append(b, '\n'))
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("备份 %s 的清单：%w", s.ID, err))
			}
		}
	}
	// A backup directory that cannot be read may still hold what fn must
	// remove: it is an error, not "nothing there" (BG86-02).
	if entries, err := os.ReadDir(d.BackupRoot()); err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, fmt.Errorf("读取备份目录 %s：%w", d.BackupRoot(), err))
	} else {
		seen := map[string]bool{}
		for _, s := range snaps {
			seen[filepath.Base(s.Dir)] = true
		}
		for _, e := range entries {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") && !seen[e.Name()] {
				errs = append(errs, fmt.Errorf("备份 %s 的清单读不了，没有处理", filepath.Join(d.BackupRoot(), e.Name())))
			}
		}
	}
	for _, tree := range trees {
		for _, r := range []Root{ConfigRoot, StateRoot} {
			base := filepath.Join(tree, string(r))
			filepath.WalkDir(base, func(p string, de fs.DirEntry, err error) error {
				if err != nil {
					if p != base || !errors.Is(err, fs.ErrNotExist) {
						errs = append(errs, fmt.Errorf("%s：%w", p, err))
					}
					return nil
				}
				if !de.Type().IsRegular() {
					return nil
				}
				rel, _ := filepath.Rel(base, p)
				b, err := os.ReadFile(p)
				var out []byte
				if err == nil {
					out, err = fn(r, filepath.ToSlash(rel), b)
				}
				switch {
				case err != nil:
				case out == nil:
					err = os.Remove(p)
				case !bytes.Equal(out, b):
					err = WriteAtomic(p, out)
				default:
					return nil
				}
				if err != nil {
					errs = append(errs, fmt.Errorf("%s：%w", p, err))
				} else {
					n++
				}
				return nil
			})
		}
	}
	return n, errors.Join(errs...)
}

// RemoveCopies deletes the .pre-v and .invalid copies next to path.
func RemoveCopies(path string) ([]string, error) {
	var removed []string
	var errs []error
	for _, infix := range []string{".pre-v", ".invalid-"} {
		list, _ := filepath.Glob(escapeGlob(path) + infix + "*")
		for _, p := range list {
			if err := os.Remove(p); err != nil {
				errs = append(errs, err)
				continue
			}
			removed = append(removed, p)
		}
	}
	return removed, errors.Join(errs...)
}
