package skills

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"loom/internal/configxfer"
	"loom/internal/statefile"
)

// VersionKeep is how many versioned backups of one installed skill stay on
// disk. It matches the rolling-backup retention (statefile.Keep): the newest
// one always remains, because rollback reads the previous version from it.
const VersionKeep = 5

// Sentinel errors let the HTTP layer map store refusals to statuses in one
// place: invalid input 400, a missing/expired preview 404, a target or
// snapshot that changed after review 409.
var (
	ErrInvalid  = errors.New("技能请求无效")
	ErrNotFound = errors.New("技能预览或技能不存在")
	ErrConflict = errors.New("技能目标状态冲突")
)

var transactions sync.Mutex
var validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
var validID = regexp.MustCompile(`^[a-f0-9]{32}$`)

// historyKind is skills/history.json. A2 wrote a bare version-0 array; the
// version-1 document wraps the records so the statefile machinery owns the
// version field, rolling backups and restore.
var historyKind = statefile.Register(statefile.Kind{
	Text: statefile.NoText,
	Name: "skills-history", Class: "skills", Label: "技能安装历史",
	Root: statefile.StateRoot, Glob: "skills/history.json", Current: 1, Legacy: 1,
	Steps: []statefile.Step{{From: 0, Up: wrapHistoryRecords}},
})

// reviewKind is one skills/reviews/<id>/review.json, born at version 1.
// Previews are 24-hour, regenerable data: a file from the previous build has
// no integer version field (its "version" held the skill hash) and cannot pass
// the statefile version gate, so Load reports it unreadable; ReadReview turns
// that into a 404 and the expiry sweep removes it. It is still backed up and
// restorable like any registered kind.
var reviewKind = statefile.Register(statefile.Kind{
	Text: statefile.NoText,
	Name: "skills-review", Class: "skills", Label: "技能安装预览",
	Root: statefile.StateRoot, Glob: "skills/reviews/*/review.json", Current: 1, Legacy: 0,
})

type historyFile struct {
	Version int      `json:"version"`
	Records []Record `json:"records"`
}

// reviewDoc is the on-disk shape of review.json. It stays flat, but the skill
// hash moves to skillVersion because the statefile machinery owns the integer
// "version" field.
type reviewDoc struct {
	Version      int       `json:"version"`
	ID           string    `json:"id"`
	At           time.Time `json:"at"`
	Action       string    `json:"action"`
	Target       Target    `json:"target"`
	Name         string    `json:"name"`
	Source       Source    `json:"source"`
	SkillVersion string    `json:"skillVersion"`
	Commit       string    `json:"commit,omitempty"`
	Previous     string    `json:"previous,omitempty"`
	Package      Package   `json:"package"`
	Expected     string    `json:"expected"`
	Expires      time.Time `json:"expires"`
}

func (d reviewDoc) review() Review {
	return Review{
		Record: Record{ID: d.ID, At: d.At, Action: d.Action, Target: d.Target, Name: d.Name,
			Source: d.Source, Version: d.SkillVersion, Commit: d.Commit, Previous: d.Previous},
		Package: d.Package, Expected: d.Expected, Expires: d.Expires,
	}
}

func newReviewDoc(r Review) reviewDoc {
	return reviewDoc{
		Version: reviewKind.Current, ID: r.ID, At: r.At, Action: r.Action, Target: r.Target,
		Name: r.Name, Source: r.Source, SkillVersion: r.Version, Commit: r.Commit,
		Previous: r.Previous, Package: r.Package, Expected: r.Expected, Expires: r.Expires,
	}
}

// wrapHistoryRecords turns the legacy bare record array into the version-1
// envelope {records:[…]}; the bytes stay untouched inside the raw messages.
func wrapHistoryRecords(doc []byte) ([]byte, error) {
	var records []json.RawMessage
	if err := json.Unmarshal(doc, &records); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"records": records})
}

type Target struct {
	Scope         string `json:"scope"`
	CLI           string `json:"cli"`
	WS            string `json:"ws,omitempty"`
	Root          string `json:"root"`
	RequestedRoot string `json:"requestedRoot,omitempty"`
	Profile       string `json:"profile,omitempty"`
}

type Source struct {
	Kind   string `json:"kind"` // local | git | builtin
	Path   string `json:"path"`
	Subdir string `json:"subdir,omitempty"`
}

// SanitizeSource drops credentials from a source URL before persistence or
// display. Local paths and hostless values pass through unchanged.
func SanitizeSource(s Source) Source {
	s.Path = configxfer.RedactURL(s.Path)
	return s
}

type Record struct {
	ID       string    `json:"id"`
	At       time.Time `json:"at"`
	Action   string    `json:"action"`
	Target   Target    `json:"target"`
	Name     string    `json:"name"`
	Source   Source    `json:"source"`
	Version  string    `json:"version"`
	Commit   string    `json:"commit,omitempty"`
	Previous string    `json:"previous,omitempty"`
}

type Review struct {
	Record
	Package  Package   `json:"package"`
	Expected string    `json:"expected"`
	Expires  time.Time `json:"expires"`
}

type Store struct{ Dir string }

func id() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// ResolveTarget binds a user's selected path to its real write root. Retaining
// the original path lets Prepare/Apply reject a link retargeted after selection.
// Missing directories are appended to the nearest existing real ancestor.
func ResolveTarget(target Target) (Target, error) {
	requested := target.RequestedRoot
	if requested == "" {
		requested = target.Root
	}
	if !filepath.IsAbs(requested) {
		return target, errors.New("必须选择绝对路径")
	}
	ancestor := filepath.Clean(requested)
	missing := []string{}
	for {
		real, err := filepath.EvalSymlinks(ancestor)
		if err == nil {
			st, err := os.Stat(real)
			if err != nil {
				return target, err
			}
			if !st.IsDir() {
				return target, fmt.Errorf("目标根不是目录：%s", ancestor)
			}
			for i := len(missing) - 1; i >= 0; i-- {
				real = filepath.Join(real, missing[i])
			}
			if target.RequestedRoot != "" && real != target.Root {
				return target, errors.New("目标根的真实路径已变更，请重新预览")
			}
			target.RequestedRoot = requested
			target.Root = real
			return target, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return target, err
		}
		// A dangling link is an existing object whose destination cannot be
		// resolved; do not mistake it for a directory that can be created.
		if _, statErr := os.Lstat(ancestor); statErr == nil {
			return target, err
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			return target, statErr
		}
		missing = append(missing, filepath.Base(ancestor))
		ancestor = filepath.Dir(ancestor)
	}
}

// NoLinks checks only the selected skill directory below the resolved root.
// Inspect separately refuses links/special files inside the package itself.
func NoLinks(root, name string) error {
	if !filepath.IsAbs(root) || filepath.Dir(name) != filepath.Clean(root) {
		return errors.New("必须选择绝对路径")
	}
	st, err := os.Lstat(name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err == nil && (!st.IsDir() || st.Mode()&os.ModeSymlink != 0) {
		return fmt.Errorf("目标含链接或非目录：%s", name)
	}
	return nil
}

func Current(target Target, name string) (Package, error) {
	if !validName.MatchString(name) {
		return Package{}, errors.New("非法技能目录名")
	}
	dir := filepath.Join(target.Root, name)
	if err := NoLinks(target.Root, dir); err != nil {
		return Package{}, err
	}
	p, err := Inspect(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return Package{Files: []File{}, Profiles: []string{}}, nil
	}
	return p, err
}

const stagingPrefix = ".staging-"

// checkTargetWritable performs O(1) stat-only safety checks on the skill
// target directory before any source fetch or staging I/O.
func checkTargetWritable(target Target, name string) error {
	if !validName.MatchString(name) {
		return errors.New("非法技能目录名")
	}
	dir := filepath.Join(target.Root, name)
	if err := NoLinks(target.Root, dir); err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
		return errors.New("目标是 Git checkout，请选择独立的技能安装目录")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func writableCurrent(target Target, name string) (Package, error) {
	p, err := Current(target, name)
	if err != nil {
		return Package{}, err
	}
	// Inspection omits source-control metadata. Never overwrite a checkout,
	// including one created by the user after the installation preview.
	if _, err = os.Lstat(filepath.Join(target.Root, name, ".git")); err == nil {
		return Package{}, errors.New("目标是 Git checkout，请选择独立的技能安装目录")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return Package{}, err
	}
	return p, nil
}

func (s Store) historyPath() string { return filepath.Join(s.Dir, "history.json") }

// loadHistory reads history.json through its statefile kind: a version-0 bare
// record array is upgraded to the version-1 envelope on load, and every source
// URL has its credentials stripped before it reaches a caller.
func (s Store) loadHistory() ([]Record, error) {
	records, _, err := s.loadHistoryDoc(false)
	return records, err
}

// loadHistoryForWrite loads history.json for a mutating operation. It runs
// historyKind.Load first so a legacy v0 bare array upgrades to v1 cleanly, then
// refuses any read-only document (newer-version, too-old, or failed upgrade)
// with *statefile.ReadOnlyError before the caller touches disk.
func (s Store) loadHistoryForWrite() ([]Record, error) {
	records, _, err := s.loadHistoryDoc(true)
	return records, err
}

func (s Store) loadHistoryDoc(forWrite bool) ([]Record, statefile.Doc, error) {
	path := s.historyPath()
	doc, err := historyKind.Load(path)
	if err != nil {
		return nil, statefile.Doc{}, err
	}
	if forWrite && doc.ReadOnly {
		return nil, doc, &statefile.ReadOnlyError{Kind: historyKind, Path: path, Version: doc.From}
	}
	if doc.Data == nil {
		return []Record{}, doc, nil
	}
	var f historyFile
	if err = json.Unmarshal(doc.Data, &f); err != nil {
		if _, e := historyKind.Reject(path, doc, err); e != nil {
			return nil, doc, e
		}
		return []Record{}, doc, nil
	}
	for i := range f.Records {
		f.Records[i].Source = SanitizeSource(f.Records[i].Source)
	}
	return f.Records, doc, nil
}

// saveHistory persists the envelope at the current kind version, with no
// credentials in any source URL.
func (s Store) saveHistory(all []Record) error {
	for i := range all {
		all[i].Source = SanitizeSource(all[i].Source)
	}
	return historyKind.Write(s.historyPath(), historyFile{Version: historyKind.Current, Records: all})
}

func (s Store) History(target Target, name string) ([]Record, error) {
	if !validName.MatchString(name) {
		return nil, fmt.Errorf("%w：非法技能目录名", ErrInvalid)
	}
	target, err := ResolveTarget(target)
	if err != nil {
		return nil, fmt.Errorf("%w：%s", ErrInvalid, err)
	}
	all, err := s.loadHistory()
	if err != nil {
		return nil, err
	}
	out := []Record{}
	for _, r := range all {
		if r.Target.Root == target.Root && r.Name == name {
			out = append(out, r)
		}
	}
	return out, nil
}

type reviewTargetHeader struct {
	Target struct {
		Root string `json:"root"`
	} `json:"target"`
	Name string `json:"name"`
}

type reviewExpiryHeader struct {
	Version int       `json:"version"`
	Expires time.Time `json:"expires"`
}

// removeReviewsFor deletes every still-on-disk preview that selected this
// target root and skill name, regardless of whether it was applied.
func (s Store) removeReviewsFor(root, name string) {
	dir := filepath.Join(s.Dir, "reviews")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || !validID.MatchString(e.Name()) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name(), "review.json"))
		if err != nil {
			continue
		}
		var rh reviewTargetHeader
		if json.Unmarshal(b, &rh) != nil {
			continue
		}
		if rh.Target.Root == root && rh.Name == name {
			os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
}

// pruneExpiredReviews removes review packages past their 24h expiry and
// orphaned .staging-* directories older than 24h. A preview that was already
// applied is removed by Apply, so only time drives this sweep; unreadable or
// foreign entries are left alone.
func (s Store) pruneExpiredReviews(now time.Time) {
	root := filepath.Join(s.Dir, "reviews")
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		dir := filepath.Join(root, name)
		if strings.HasPrefix(name, stagingPrefix) {
			if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > 24*time.Hour {
				os.RemoveAll(dir)
			}
			continue
		}
		if !validID.MatchString(name) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, "review.json"))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				os.RemoveAll(dir) // a crash mid-Prepare or a quarantined preview: unusable
			}
			continue
		}
		var rh reviewExpiryHeader
		if err = json.Unmarshal(b, &rh); err != nil {
			os.RemoveAll(dir) // corrupt or legacy v0 preview; ReadReview would quarantine it anyway
			continue
		}
		if now.After(rh.Expires) {
			os.RemoveAll(dir)
		}
	}
}

// pruneVersions keeps only the newest VersionKeep version directories of each
// installed skill (the newest backup must always remain for rollback). A
// directory no history record references is an orphan and is removed too.
func (s Store) pruneVersions(history []Record) error {
	root := filepath.Join(s.Dir, "versions")
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	groups := map[string][]int{}
	for i, r := range history {
		if !validID.MatchString(r.ID) {
			continue
		}
		key := r.Target.Root + "\x00" + r.Name
		groups[key] = append(groups[key], i)
	}
	for _, idxs := range groups {
		sort.Slice(idxs, func(a, b int) bool { return history[idxs[a]].At.After(history[idxs[b]].At) })
		for i := 0; i < len(idxs) && i < VersionKeep; i++ {
			keep[history[idxs[i]].ID] = true
		}
	}
	for _, e := range entries {
		if !e.IsDir() || keep[e.Name()] {
			continue
		}
		if err = os.RemoveAll(filepath.Join(root, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// Prepare snapshots source bytes before displaying the runnable-file list.
// Apply can only write this reviewed snapshot to this one selected target.
func (s Store) Prepare(ctx context.Context, target Target, name string, source Source, builtin func() (Package, error), rollback bool) (Review, error) {
	if rollback {
		return s.prepareRollback(target, name)
	}
	if !validName.MatchString(name) {
		return Review{}, fmt.Errorf("%w：非法技能目录名", ErrInvalid)
	}
	resolvedTarget, err := ResolveTarget(target)
	if err != nil {
		return Review{}, fmt.Errorf("%w：%s", ErrInvalid, err)
	}
	if err = checkTargetWritable(resolvedTarget, name); err != nil {
		return Review{}, fmt.Errorf("%w：%s", ErrInvalid, err)
	}
	var p Package
	switch source.Kind {
	case "local":
		if !filepath.IsAbs(source.Path) {
			return Review{}, fmt.Errorf("%w：本地来源须为绝对路径", ErrInvalid)
		}
		p, err = Inspect(source.Path)
	case "git":
		p, err = FromGit(ctx, source.Path, source.Subdir)
	case "builtin":
		p, err = builtin()
	default:
		return Review{}, fmt.Errorf("%w：来源须为 local、git 或 builtin", ErrInvalid)
	}
	if err != nil {
		return Review{}, fmt.Errorf("%w：%s", ErrInvalid, err)
	}
	nonce, err := id()
	if err != nil {
		return Review{}, err
	}
	p.Name = name
	p.Source = configxfer.RedactURL(p.Source)
	// Credentials never reach disk or the API: the persisted source URL is
	// sanitized at the single write point.
	source = SanitizeSource(source)

	reviewsDir := filepath.Join(s.Dir, "reviews")
	stageDir := filepath.Join(reviewsDir, stagingPrefix+nonce)
	committed := false
	defer func() {
		if !committed {
			os.RemoveAll(stageDir)
		}
	}()
	if err = p.Write(filepath.Join(stageDir, "package")); err != nil {
		return Review{}, err
	}

	transactions.Lock()
	defer transactions.Unlock()
	now := time.Now().UTC()
	s.pruneExpiredReviews(now)
	finalTarget, err := ResolveTarget(resolvedTarget)
	if err != nil {
		return Review{}, fmt.Errorf("%w：%s", ErrInvalid, err)
	}
	current, err := writableCurrent(finalTarget, name)
	if err != nil {
		return Review{}, fmt.Errorf("%w：%s", ErrInvalid, err)
	}
	finalDir := filepath.Join(reviewsDir, nonce)
	if err = os.Rename(stageDir, finalDir); err != nil {
		return Review{}, err
	}
	committed = true
	r := Review{
		Record:   Record{ID: nonce, At: now, Action: "install", Target: finalTarget, Name: name, Source: source, Version: p.Version, Commit: p.Commit, Previous: current.Version},
		Package:  p,
		Expected: current.Version,
		Expires:  now.Add(24 * time.Hour),
	}
	if err = reviewKind.Write(filepath.Join(finalDir, "review.json"), newReviewDoc(r)); err != nil {
		os.RemoveAll(finalDir)
		return Review{}, err
	}
	return r, nil
}

// prepareRollback runs rollback preview completely inside transactions.Lock so
// concurrent Apply/Uninstall cannot prune versions/<last.ID>/before or advance
// the installed target while the rollback snapshot is inspected.
func (s Store) prepareRollback(target Target, name string) (Review, error) {
	transactions.Lock()
	defer transactions.Unlock()
	now := time.Now().UTC()
	s.pruneExpiredReviews(now)
	if !validName.MatchString(name) {
		return Review{}, fmt.Errorf("%w：非法技能目录名", ErrInvalid)
	}
	target, err := ResolveTarget(target)
	if err != nil {
		return Review{}, fmt.Errorf("%w：%s", ErrInvalid, err)
	}
	current, err := writableCurrent(target, name)
	if err != nil {
		return Review{}, fmt.Errorf("%w：%s", ErrInvalid, err)
	}
	history, err := s.History(target, name)
	if err != nil {
		return Review{}, err
	}
	if len(history) == 0 || history[len(history)-1].Previous == "" || !validID.MatchString(history[len(history)-1].ID) {
		return Review{}, fmt.Errorf("%w：没有可回滚的上一版", ErrInvalid)
	}
	last := history[len(history)-1]
	p, err := Inspect(filepath.Join(s.Dir, "versions", last.ID, "before"))
	if err != nil {
		return Review{}, fmt.Errorf("%w：%s", ErrInvalid, err)
	}
	nonce, err := id()
	if err != nil {
		return Review{}, err
	}
	p.Name = name
	p.Source = configxfer.RedactURL(p.Source)
	source := SanitizeSource(Source{Kind: "history", Path: last.ID})
	r := Review{
		Record:   Record{ID: nonce, At: now, Action: "rollback", Target: target, Name: name, Source: source, Version: p.Version, Commit: p.Commit, Previous: current.Version},
		Package:  p,
		Expected: current.Version,
		Expires:  now.Add(24 * time.Hour),
	}
	dir := filepath.Join(s.Dir, "reviews", nonce)
	if err = p.Write(filepath.Join(dir, "package")); err != nil {
		os.RemoveAll(dir)
		return Review{}, err
	}
	if err = reviewKind.Write(filepath.Join(dir, "review.json"), newReviewDoc(r)); err != nil {
		os.RemoveAll(dir)
		return Review{}, err
	}
	return r, nil
}

// ReadReview loads a still-valid preview through its statefile kind. A
// missing or expired preview is ErrNotFound; a tampered snapshot is
// ErrConflict, so the HTTP layer answers 404 and 409 respectively.
func (s Store) ReadReview(nonce string) (Review, error) {
	if !validID.MatchString(nonce) {
		return Review{}, fmt.Errorf("%w：非法预览 ID", ErrInvalid)
	}
	path := filepath.Join(s.Dir, "reviews", nonce, "review.json")
	doc, err := reviewKind.Load(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Review{}, fmt.Errorf("%w：预览 ID 不存在，请重新预览", ErrNotFound)
		}
		return Review{}, err
	}
	if doc.Data == nil {
		return Review{}, fmt.Errorf("%w：预览 ID 不存在，请重新预览", ErrNotFound)
	}
	var rd reviewDoc
	if err = json.Unmarshal(doc.Data, &rd); err != nil {
		if _, e := reviewKind.Reject(path, doc, err); e != nil {
			return Review{}, e
		}
		return Review{}, fmt.Errorf("%w：预览内容无法读取，请重新预览", ErrNotFound)
	}
	r := rd.review()
	r.Source = SanitizeSource(r.Source)
	// Older builds persisted the git URL inside package.source too; redact on
	// read so records already on disk cannot hand credentials back.
	r.Package.Source = configxfer.RedactURL(r.Package.Source)
	if time.Now().After(r.Expires) {
		os.RemoveAll(filepath.Join(s.Dir, "reviews", nonce))
		return Review{}, fmt.Errorf("%w：预览已过期，请重新预览", ErrNotFound)
	}
	p, err := Inspect(filepath.Join(s.Dir, "reviews", nonce, "package"))
	if err != nil {
		return Review{}, err
	}
	if p.Version != r.Version {
		return Review{}, fmt.Errorf("%w：预览内容已变更，请重新预览", ErrConflict)
	}
	p.Name = r.Name
	p.Source = r.Package.Source
	p.Commit = r.Commit
	r.Package = p
	return r, nil
}

// Apply backs up before writing, stages on the target filesystem and uses
// renames. If publishing history fails, restore the selected directory.
func (s Store) Apply(nonce string) (Record, error) {
	transactions.Lock()
	defer transactions.Unlock()
	r, err := s.ReadReview(nonce)
	if err != nil {
		return Record{}, err
	}
	if r.Target.RequestedRoot == "" {
		return Record{}, fmt.Errorf("%w：预览缺少目标选择路径，请重新预览", ErrInvalid)
	}
	if _, err = ResolveTarget(r.Target); err != nil {
		return Record{}, fmt.Errorf("%w：%s", ErrConflict, err)
	}
	current, err := writableCurrent(r.Target, r.Name)
	if err != nil {
		return Record{}, fmt.Errorf("%w：%s", ErrInvalid, err)
	}
	if current.Version != r.Expected {
		return Record{}, fmt.Errorf("%w：目标在预览后已变更，请重新预览", ErrConflict)
	}
	versionDir := filepath.Join(s.Dir, "versions", r.ID)
	if _, err = os.Stat(versionDir); err == nil {
		return Record{}, fmt.Errorf("%w：此预览已安装，请刷新", ErrConflict)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return Record{}, err
	}
	all, err := s.loadHistoryForWrite()
	if err != nil {
		return Record{}, err
	}
	if err = os.MkdirAll(versionDir, 0700); err != nil {
		return Record{}, err
	}
	committed := false
	defer func() {
		if !committed {
			os.RemoveAll(versionDir)
		}
	}()
	if current.Version != "" {
		if err = current.Write(filepath.Join(versionDir, "before")); err != nil {
			return Record{}, err
		}
	}
	if err = r.Package.Write(filepath.Join(versionDir, "after")); err != nil {
		return Record{}, err
	}
	r.At = time.Now().UTC()
	all = append(all, r.Record)
	if _, err = ResolveTarget(r.Target); err != nil {
		return Record{}, fmt.Errorf("%w：%s", ErrConflict, err)
	}
	if err = os.MkdirAll(r.Target.Root, 0755); err != nil {
		return Record{}, err
	}
	stage, err := os.MkdirTemp(r.Target.Root, ".argo-install-")
	if err != nil {
		return Record{}, err
	}
	defer os.RemoveAll(stage)
	if err = r.Package.Write(filepath.Join(stage, "new")); err != nil {
		return Record{}, err
	}
	dest := filepath.Join(r.Target.Root, r.Name)
	if _, err = ResolveTarget(r.Target); err != nil {
		return Record{}, fmt.Errorf("%w：%s", ErrConflict, err)
	}
	if err = NoLinks(r.Target.Root, dest); err != nil {
		return Record{}, fmt.Errorf("%w：%s", ErrInvalid, err)
	}
	if current.Version != "" {
		if err = os.Rename(dest, filepath.Join(stage, "old")); err != nil {
			return Record{}, err
		}
	}
	restore := func(cause error) error {
		if current.Version != "" {
			if e := os.Rename(filepath.Join(stage, "old"), dest); e != nil {
				committed = true
				return errors.Join(cause, e)
			}
		}
		return cause
	}
	if err = os.Rename(filepath.Join(stage, "new"), dest); err != nil {
		return Record{}, restore(err)
	}
	if err = s.saveHistory(all); err != nil {
		if e := os.Rename(dest, filepath.Join(stage, "failed")); e != nil {
			committed = true
			return Record{}, errors.Join(err, e)
		}
		return Record{}, restore(err)
	}
	committed = true
	// The applied preview and its package are consumed; version backups are
	// pruned to VersionKeep per installed skill.
	os.RemoveAll(filepath.Join(s.Dir, "reviews", r.ID))
	if err = s.pruneVersions(all); err != nil {
		log.Printf("skills: prune versions: %v", err)
	}
	return r.Record, nil
}

// Uninstall removes an installed skill. It runs the same path and symlink
// safety checks as install, stages the selected skill directory out of the way
// on the same filesystem so a failed history write can restore it, and removes
// the staged directory, version backups and any unapplied preview only after
// the uninstall record is persisted to history. A missing skill is ErrNotFound.
func (s Store) Uninstall(target Target, name string) (Record, error) {
	transactions.Lock()
	defer transactions.Unlock()
	if !validName.MatchString(name) {
		return Record{}, fmt.Errorf("%w：非法技能目录名", ErrInvalid)
	}
	target, err := ResolveTarget(target)
	if err != nil {
		return Record{}, fmt.Errorf("%w：%s", ErrInvalid, err)
	}
	current, err := writableCurrent(target, name)
	if err != nil {
		return Record{}, fmt.Errorf("%w：%s", ErrInvalid, err)
	}
	if current.Version == "" {
		return Record{}, fmt.Errorf("%w：该目录下没有这个技能", ErrNotFound)
	}
	dest := filepath.Join(target.Root, name)
	if err = NoLinks(target.Root, dest); err != nil {
		return Record{}, fmt.Errorf("%w：%s", ErrInvalid, err)
	}
	all, err := s.loadHistoryForWrite()
	if err != nil {
		return Record{}, err
	}
	if _, err = ResolveTarget(target); err != nil {
		return Record{}, fmt.Errorf("%w：%s", ErrConflict, err)
	}
	if err = NoLinks(target.Root, dest); err != nil {
		return Record{}, fmt.Errorf("%w：%s", ErrInvalid, err)
	}
	stage, err := os.MkdirTemp(target.Root, ".argo-uninstall-")
	if err != nil {
		return Record{}, err
	}
	keepStage := false
	defer func() {
		if !keepStage {
			os.RemoveAll(stage)
		}
	}()
	staged := filepath.Join(stage, "old")
	if err = os.Rename(dest, staged); err != nil {
		return Record{}, err
	}
	rec := Record{At: time.Now().UTC(), Action: "uninstall", Target: target, Name: name, Version: current.Version}
	all = append(all, rec)
	if err = s.saveHistory(all); err != nil {
		if e := os.Rename(staged, dest); e != nil {
			keepStage = true
			return Record{}, errors.Join(err, e)
		}
		return Record{}, err
	}
	for _, old := range all[:len(all)-1] {
		if old.Target.Root == target.Root && old.Name == name && validID.MatchString(old.ID) {
			os.RemoveAll(filepath.Join(s.Dir, "versions", old.ID))
		}
	}
	// Unapplied previews are not in history, so match them by the selected
	// target and skill name stored inside each review document.
	s.removeReviewsFor(target.Root, name)
	return rec, nil
}
