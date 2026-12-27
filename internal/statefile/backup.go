package statefile

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	root := d.root(k.Root)
	if !strings.ContainsAny(k.Glob, "*?[\\") {
		p := filepath.Join(root, k.Glob)
		if info, err := os.Lstat(p); err == nil && info.Mode().IsRegular() {
			return []string{p}, nil
		}
		return nil, nil
	}
	// The root is a literal path (a home may contain * ? [); only the
	// kind's own pattern is a glob.
	matches, err := filepath.Glob(filepath.Join(escapeGlob(root), k.Glob))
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
	return takeSnapshot(d, reason, build, skipUnchanged, nil, false)
}

func takeSnapshot(d Dirs, reason, build string, skipUnchanged bool, preloaded []Snapshot, hasPreloaded bool) (Snapshot, error) {
	if !reasonPattern.MatchString(reason) {
		return Snapshot{}, fmt.Errorf("statefile: invalid snapshot reason %q", reason)
	}
	now := time.Now().UTC()
	var entries []struct {
		kind *Kind
		path string
		rel  string
	}
	for _, k := range Kinds() {
		if k.Cache {
			continue
		}
		list, err := d.files(k)
		if err != nil {
			return Snapshot{}, err
		}
		rootDir := d.root(k.Root)
		for _, p := range list {
			rel, err := filepath.Rel(rootDir, p)
			if err != nil {
				return Snapshot{}, err
			}
			entries = append(entries, struct {
				kind *Kind
				path string
				rel  string
			}{kind: k, path: p, rel: filepath.ToSlash(rel)})
		}
	}

	if skipUnchanged {
		preloadedFull := hasPreloaded
		if !hasPreloaded {
			if list, _, err := scanSnapshots(d, false); err == nil {
				preloaded = list
				hasPreloaded = true
			}
		}
		if hasPreloaded {
			var priorFull Snapshot
			hasPrior := false
			for _, s := range preloaded {
				if s.Reason != reason {
					continue
				}
				full := s
				if !preloadedFull {
					var ok bool
					full, ok = readFullSnapshot(s.Dir, s.ID)
					if !ok {
						continue
					}
				}
				priorFull = full
				hasPrior = true
				break
			}
			if hasPrior {
				// Stream-hash with a single 32 KiB scratch buffer instead of holding
				// every state file's full bytes in RAM on unchanged hourly ticks.
				var buf [32 << 10]byte
				hasher := sha256.New()
				probed := make([]SnapFile, 0, len(entries))
				for _, e := range entries {
					f, err := os.Open(e.path)
					if errors.Is(err, os.ErrNotExist) {
						continue
					}
					if err != nil {
						return Snapshot{}, err
					}
					hasher.Reset()
					n, copyErr := io.CopyBuffer(hasher, f, buf[:])
					_ = f.Close()
					if copyErr != nil {
						return Snapshot{}, copyErr
					}
					var sum [sha256.Size]byte
					probed = append(probed, SnapFile{
						Class:  e.kind.Class,
						Kind:   e.kind.Name,
						Root:   e.kind.Root,
						Rel:    e.rel,
						Size:   n,
						SHA256: hex.EncodeToString(hasher.Sum(sum[:0])),
					})
				}
				if sameFiles(priorFull.Files, probed) {
					return priorFull, nil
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
	snap := Snapshot{Version: 1, Created: now, Reason: reason, Build: build, Files: make([]SnapFile, 0, len(entries))}
	madeDirs := make(map[string]bool)
	for _, e := range entries {
		b, err := os.ReadFile(e.path)
		if errors.Is(err, os.ErrNotExist) {
			continue // removed between the listing and the staging copy
		}
		if err != nil {
			return Snapshot{}, err
		}
		sum := sha256.Sum256(b)
		hexSum := hex.EncodeToString(sum[:])
		ver, _ := versionOf(bytes.TrimSpace(b))
		dst := filepath.Join(tmp, string(e.kind.Root), filepath.FromSlash(e.rel))
		dir := filepath.Dir(dst)
		if !madeDirs[dir] {
			if err := os.MkdirAll(dir, 0700); err != nil {
				return Snapshot{}, err
			}
			madeDirs[dir] = true
		}
		if err := os.WriteFile(dst, b, 0600); err != nil {
			return Snapshot{}, err
		}
		snap.Files = append(snap.Files, SnapFile{
			Class:   e.kind.Class,
			Kind:    e.kind.Name,
			Root:    e.kind.Root,
			Rel:     e.rel,
			Size:    int64(len(b)),
			SHA256:  hexSum,
			Version: ver,
		})
	}
	snap.ID = now.Format("20060102T150405.000000000Z") + "-" + reason
	b, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return Snapshot{}, err
	}
	manifestTarget := filepath.Join(tmp, "manifest.json")
	if err := os.WriteFile(manifestTarget, append(b, '\n'), 0600); err != nil {
		return Snapshot{}, err
	}
	writeSnapshotHeader(tmp, snap, manifestTarget, false)
	final := filepath.Join(root, snap.ID)
	if err := os.Rename(tmp, final); err != nil {
		return Snapshot{}, err
	}
	snap.Dir = final
	pruneWithList(d, reason, snap, preloaded, hasPreloaded)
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

// pruneWithList keeps the newest Keep snapshots of reason, and every pinned one.
func pruneWithList(d Dirs, reason string, newest Snapshot, existing []Snapshot, hasExisting bool) {
	var list []Snapshot
	if hasExisting {
		list = make([]Snapshot, 0, len(existing)+1)
		list = append(list, newest)
		list = append(list, existing...)
		sort.SliceStable(list, func(i, j int) bool { return list[i].Created.After(list[j].Created) })
	} else {
		var err error
		list, _, err = scanSnapshots(d, false)
		if err != nil {
			return
		}
	}
	releasePinsInPlace(d, list)
	n := 0
	for i := range list {
		s := &list[i]
		if s.Reason != reason || s.Pinned {
			continue
		}
		// Re-stat pinFile for same-reason unpinned snapshots before deleting
		// so a pin created concurrently during snapshot write is preserved (BG81-01).
		if _, err := os.Lstat(filepath.Join(s.Dir, pinFile)); err == nil {
			s.Pinned = true
			continue
		}
		if n++; n > Keep {
			os.RemoveAll(s.Dir)
		}
	}
}

type snapshotHeader struct {
	Version          int       `json:"version"`
	ID               string    `json:"id"`
	Created          time.Time `json:"created"`
	Reason           string    `json:"reason"`
	Build            string    `json:"build,omitempty"`
	ManifestSize     int64     `json:"manifestSize,omitempty"`
	ManifestModNano  int64     `json:"manifestModNano,omitempty"`
	ManifestDev      uint64    `json:"manifestDev,omitempty"`
	ManifestIno      uint64    `json:"manifestIno,omitempty"`
	ManifestCtimNano int64     `json:"manifestCtimNano,omitempty"`
}

func writeSnapshotHeader(dir string, snap Snapshot, manifestPath string, atomic bool) {
	mst, err := os.Lstat(manifestPath)
	if err != nil || !mst.Mode().IsRegular() {
		return
	}
	dev, ino, ctimNano, ok := manifestFileIdentity(mst)
	if !ok {
		return
	}
	hdr := snapshotHeader{
		Version:          snap.Version,
		ID:               snap.ID,
		Created:          snap.Created,
		Reason:           snap.Reason,
		Build:            snap.Build,
		ManifestSize:     mst.Size(),
		ManifestModNano:  mst.ModTime().UnixNano(),
		ManifestDev:      dev,
		ManifestIno:      ino,
		ManifestCtimNano: ctimNano,
	}
	hb, herr := json.Marshal(hdr)
	if herr != nil {
		return
	}
	headerPath := filepath.Join(dir, "header.json")
	if atomic {
		if WriteAtomic(headerPath, append(hb, '\n')) != nil {
			_ = os.Remove(headerPath)
		}
		return
	}
	_ = os.WriteFile(headerPath, append(hb, '\n'), 0600)
}

func readRegularSmallFile(path string, maxBytes int64) ([]byte, error) {
	f, err := paths.OpenRegular(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxBytes))
}

func scanSnapshots(d Dirs, includeFiles bool) ([]Snapshot, []string, error) {
	root := d.BackupRoot()
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var out []Snapshot
	var unreadable []string
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dir := filepath.Join(root, e.Name())
		manifestPath := filepath.Join(dir, "manifest.json")
		mf, err := paths.OpenRegular(manifestPath, os.O_RDONLY, 0)
		if err != nil {
			unreadable = append(unreadable, dir)
			continue
		}
		if !includeFiles {
			if hb, herr := readRegularSmallFile(filepath.Join(dir, "header.json"), 64<<10); herr == nil {
				var h snapshotHeader
				if json.Unmarshal(hb, &h) == nil && h.ID == e.Name() && h.ManifestSize > 0 && h.ManifestIno != 0 && h.ManifestCtimNano != 0 {
					mst, serr := mf.Stat()
					if serr == nil && mst.Mode().IsRegular() {
						dev, ino, ctimNano, ok := manifestFileIdentity(mst)
						if ok && mst.Size() == h.ManifestSize && mst.ModTime().UnixNano() == h.ManifestModNano &&
							dev == h.ManifestDev && ino == h.ManifestIno && ctimNano == h.ManifestCtimNano &&
							time.Since(time.Unix(0, ctimNano)) >= 50*time.Millisecond {
							_ = mf.Close()
							s := Snapshot{
								Version: h.Version,
								ID:      h.ID,
								Created: h.Created,
								Reason:  h.Reason,
								Build:   h.Build,
								Dir:     dir,
							}
							_, perr := os.Lstat(filepath.Join(dir, pinFile))
							s.Pinned = perr == nil
							out = append(out, s)
							continue
						}
					}
				}
			}
		}
		b, err := io.ReadAll(mf)
		_ = mf.Close()
		if err != nil {
			unreadable = append(unreadable, dir)
			continue
		}
		var s Snapshot
		if includeFiles {
			if json.Unmarshal(b, &s) != nil || s.ID != e.Name() {
				unreadable = append(unreadable, dir)
				continue
			}
		} else {
			var h snapshotHeader
			if json.Unmarshal(b, &h) != nil || h.ID != e.Name() {
				unreadable = append(unreadable, dir)
				continue
			}
			s = Snapshot{
				Version: h.Version,
				ID:      h.ID,
				Created: h.Created,
				Reason:  h.Reason,
				Build:   h.Build,
			}
		}
		s.Dir = dir
		_, err = os.Lstat(filepath.Join(dir, pinFile))
		s.Pinned = err == nil
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out, unreadable, nil
}

func readFullSnapshot(dir, id string) (Snapshot, bool) {
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return Snapshot{}, false
	}
	var s Snapshot
	if json.Unmarshal(b, &s) != nil || s.ID != id {
		return Snapshot{}, false
	}
	s.Dir = dir
	_, err = os.Lstat(filepath.Join(dir, pinFile))
	s.Pinned = err == nil
	return s, true
}

// Snapshots lists the snapshots newest first. A directory without a
// readable manifest is not a snapshot (an interrupted one is still .tmp-*).
func Snapshots(d Dirs) ([]Snapshot, error) {
	out, _, err := scanSnapshots(d, true)
	return out, err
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
	Root         Root   `json:"root"`
	Rel          string `json:"rel"`
	BrokenSHA256 string `json:"brokenSha256,omitempty"`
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
	var brokenSHA256 string
	if b, err := os.ReadFile(filepath.Join(d.root(root), filepath.FromSlash(rel))); err == nil {
		sum := sha256.Sum256(b)
		brokenSHA256 = hex.EncodeToString(sum[:])
	}
	refs := readPins(s.Dir)
	updated := false
	for i := range refs {
		if refs[i].Root == root && refs[i].Rel == rel {
			if refs[i].BrokenSHA256 == brokenSHA256 {
				return
			}
			refs[i].BrokenSHA256 = brokenSHA256
			updated = true
			break
		}
	}
	if !updated {
		refs = append(refs, pinRef{Root: root, Rel: rel, BrokenSHA256: brokenSHA256})
	}
	b, err := json.Marshal(refs)
	if err == nil {
		WriteAtomic(filepath.Join(s.Dir, pinFile), b) //nolint:errcheck // without the pin the hint still names the snapshot
	}
}

// usableBytes reports whether b is a valid document this build can read (or
// migrate in memory) for k, with no disk I/O or global snapshot lookups.
func (k *Kind) usableBytes(b []byte) bool {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 {
		return k != nil && k.EmptyOK
	}
	v, err := versionOf(trimmed)
	if err != nil {
		return false
	}
	if k == nil {
		return true
	}
	switch {
	case v == k.Current:
		return true
	case v > k.Current:
		return k.Passthrough
	case v < k.Min():
		return false
	}
	up := trimmed
	for _, s := range k.Steps[v-k.Min():] {
		next, err := s.Up(up)
		if err == nil {
			next, err = withVersion(next, s.From+1)
		}
		if err != nil {
			return false
		}
		up = next
	}
	return true
}

// releasePinsInPlace drops the pins whose files all read again (restored or
// rewritten), updating list[i].Pinned in place. A pin that names no file
// (written before pins named theirs) is kept.
func releasePinsInPlace(d Dirs, list []Snapshot) {
	var okCache map[pinRef]bool
	for i := range list {
		if !list[i].Pinned {
			continue
		}
		refs := readPins(list[i].Dir)
		fixed := len(refs) > 0
		for _, r := range refs {
			ok, cached := okCache[r]
			if !cached {
				p := filepath.Join(d.root(r.Root), filepath.FromSlash(r.Rel))
				b, err := os.ReadFile(p)
				if err == nil {
					stillBroken := false
					if r.BrokenSHA256 != "" {
						sum := sha256.Sum256(b)
						stillBroken = hex.EncodeToString(sum[:]) == r.BrokenSHA256
					}
					if !stillBroken {
						ok = KindOf(r.Root, r.Rel).usableBytes(b)
					}
				}
				if okCache == nil {
					okCache = make(map[pinRef]bool)
				}
				okCache[r] = ok
			}
			if !ok {
				fixed = false
				break
			}
		}
		if fixed {
			if err := os.Remove(filepath.Join(list[i].Dir, pinFile)); err == nil || errors.Is(err, os.ErrNotExist) {
				list[i].Pinned = false
			}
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

// usableCopyBytes returns a snapshot file's bytes when they match their
// checksum and its kind reads them as a document.
func usableCopyBytes(s Snapshot, f SnapFile) ([]byte, bool) {
	k := kindNamed(f.Kind)
	if k == nil {
		return nil, false
	}
	b, err := os.ReadFile(filepath.Join(s.Dir, string(f.Root), filepath.FromSlash(f.Rel)))
	if err != nil {
		return nil, false
	}
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != f.SHA256 {
		return nil, false
	}
	if !k.readable(bytes.TrimSpace(b)) {
		return nil, false
	}
	return b, true
}

// usableCopy reports a snapshot file whose bytes match their checksum and
// that its kind reads as a document.
func usableCopy(s Snapshot, f SnapFile) bool {
	_, ok := usableCopyBytes(s, f)
	return ok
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
	var verifiedBytes []byte
	verifiedIdx := -1
	for i := range list {
		if !at.IsZero() && list[i].Created.After(at) {
			continue
		}
		for fi, f := range list[i].Files {
			if f.Class != class || o.Only != "" && f.Rel != o.Only {
				continue
			}
			// One record without --at: the newest copy that would help, not
			// the hourly backup of the damage or a tampered one (BG103-05).
			if o.Only != "" && at.IsZero() {
				b, ok := usableCopyBytes(list[i], f)
				if !ok {
					continue
				}
				verifiedBytes = b
				verifiedIdx = fi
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
	for fi, f := range from.Files {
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
		var b []byte
		readableVerified := false
		if fi == verifiedIdx {
			b = verifiedBytes
			readableVerified = true
		} else {
			var err error
			b, err = os.ReadFile(filepath.Join(from.Dir, string(f.Root), rel))
			if err != nil {
				return Restored{}, fmt.Errorf("读取备份 %s：%w", from.ID, err)
			}
			if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != f.SHA256 {
				return Restored{}, fmt.Errorf("备份 %s 的 %s 校验不符，未恢复任何文件", from.ID, f.Rel)
			}
		}
		dst := filepath.Join(d.root(f.Root), rel)
		if o.Only == "" && !o.IncludeDeleted && deleted(k, dst) {
			skipped = append(skipped, dst)
			continue
		}
		puts = append(puts, put{dst, b})
		if !readableVerified && !k.readable(bytes.TrimSpace(b)) {
			broken = append(broken, dst)
		}
	}
	saved, err := takeSnapshot(d, ReasonPreRestore, build, false, list, true)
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
	snaps, unreadable, err := scanSnapshots(d, true)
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
			manifestPath := filepath.Join(s.Dir, "manifest.json")
			b, err := json.MarshalIndent(s, "", "  ")
			if err == nil {
				err = WriteAtomic(manifestPath, append(b, '\n'))
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("备份 %s 的清单：%w", s.ID, err))
			} else {
				writeSnapshotHeader(s.Dir, s, manifestPath, true)
			}
		}
	}
	// A backup directory that cannot be read may still hold what fn must
	// remove: it is an error, not "nothing there" (BG86-02).
	for _, dir := range unreadable {
		errs = append(errs, fmt.Errorf("备份 %s 的清单读不了，没有处理", dir))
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
