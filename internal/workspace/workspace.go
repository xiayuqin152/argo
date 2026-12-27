// Package workspace stores shared project directories and independent workspaces,
// and decides which paths an API request may touch.
package workspace

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"weak"

	"golang.org/x/sys/unix"

	"loom/internal/discover"
	"loom/internal/paths"
	"loom/internal/statefile"
)

// Root kinds besides the discover ones (main, worktree, repo):
// a folder that is not a git checkout.
const KindFolder = "folder"

// Root is one folder of a workspace (docs/api.md v1.2): Repo is the
// repository name ("" for plain folders), Worktree the
// worktree (task) name of kind "worktree".
type Root struct {
	Path     string `json:"path"`
	Name     string `json:"name"`
	Repo     string `json:"repo"`
	Kind     string `json:"kind"`
	Worktree string `json:"worktree,omitempty"`

	// View-only, never saved (D65). Linked is set on a linked worktree that
	// a view shows because its repository is a Project directory: the saved
	// root it comes with. Idle is "inactive" (no activity for 14 days) or
	// "merged" (branch merged into the base and idle for a day); such
	// worktrees fold into 「更早」.
	Linked string `json:"-"`
	Idle   string `json:"-"`
	// Branch (view-only, worktrees) is the checked-out branch when it may
	// link worktrees of one requirement across repositories (FT105-01): ""
	// for a detached HEAD and for main, master and the repository's default
	// branch. Filled from the linked-worktree cache; never saved.
	Branch string `json:"-"`
	// Activity is the checkout's last HEAD reflog write (W-04 sorts by it).
	Activity time.Time `json:"-"`
	// External is view-only: the user showed this worktree from a scan root
	// (2026-11-10). It appears in the views because it was selected, not
	// because one of its repository's directories is a Project root.
	External bool `json:"-"`
}

// Workspace owns an independent terminal/session/layout identity. Directory
// membership and defaults are derived from its Project on every Store read.
// Focus is the explicitly selected subset of the Project's directories that
// requirement/editor views show for this workspace; an empty list is a real
// state (nothing selected yet), not an implicit "all directories".
type Workspace struct {
	ID        string    `json:"id"`
	ProjectID string    `json:"projectId"`
	Name      string    `json:"name"`
	Updated   time.Time `json:"updated"`
	Focus     []string  `json:"focus,omitempty"`
	// Notify is the notification level of the workspace's Agents (FT18-01):
	// "all", "needs", or empty to follow the global switches. An Agent's own
	// level wins. The server validates the value.
	Notify string `json:"notify,omitempty"`
	// Status is the user's own board state: todo, in-progress, in-review,
	// completed, or empty for unset. It is independent of every Agent/MR state
	// and changes only through SetStatus after an explicit user action.
	Status string `json:"status,omitempty"`
	// ParentID is another workspace on this host in the user's stacked-work
	// hierarchy. It is metadata only: Tasks, Git branches and MRs stay independent.
	ParentID string `json:"parentId,omitempty"`
	// Notes is the workspace's Markdown note (WN-01) and Links its titled
	// requirement/MR/document links (WN-02). Both are the user's text kept in
	// the workspace record: they follow it into a delete backup and a restore.
	Notes       string         `json:"notes,omitempty"`
	Links       []Link         `json:"links,omitempty"`
	Consults    []Consultation `json:"consults,omitempty"`
	Path        string         `json:"-"`
	Roots       []Root         `json:"-"`
	HiddenTasks []string       `json:"-"`
	// TaskRequirements mirrors the Project's (FT39-01).
	TaskRequirements map[string]Requirement `json:"-"`
	// TaskOf mirrors the Project's manual task assignments (FT105-01).
	TaskOf     map[string]string `json:"-"`
	TaskNonces map[string]string `json:"-"` // the Project's (BG251-01)
}

// Task groups the worktrees of one requirement across repositories: the same
// worktree name, the same branch or a manual assignment (taskNames).
type Task struct {
	Name        string       `json:"name"`
	Roots       []string     `json:"roots"`
	Retired     bool         `json:"retired"`
	Requirement *Requirement `json:"requirement,omitempty"`
	Nonce       string       `json:"nonce,omitempty"`
}

// Tasks groups the worktree roots into tasks (taskNames), sorted by name;
// roots keep the workspace order.
func (w Workspace) Tasks() []Task {
	names := taskNames(w.Roots, w.TaskOf, w.HiddenTasks)
	idx := map[string]int{}
	tasks := []Task{}
	for _, r := range w.Roots {
		name, ok := names[r.Path]
		if !ok {
			continue
		}
		i, ok := idx[name]
		if !ok {
			i = len(tasks)
			idx[name] = i
			tasks = append(tasks, Task{Name: name, Retired: w.TaskRetired(name)})
			if req, ok := w.TaskRequirements[name]; ok {
				tasks[i].Requirement = &req
			}
			tasks[i].Nonce = w.TaskNonces[name]
		}
		tasks[i].Roots = append(tasks[i].Roots, r.Path)
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].Name < tasks[j].Name })
	return tasks
}

// RootContext returns the saved spelling of the deepest physical root
// containing cwd. A removed directory can still have a restore context.
func (w Workspace) RootContext(cwd string) (string, string) {
	if len(w.Roots) == 0 || !filepath.IsAbs(cwd) {
		return "", ""
	}
	dir, err := paths.CleanParentPath(context.Background(), cwd)
	if err != nil {
		return "", ""
	}
	dir = paths.Canonical(dir)
	best, depth := "", -1
	for _, root := range w.Roots {
		real, err := evalSymlinksForLabel(root.Path)
		if err != nil {
			real = paths.Canonical(root.Path)
		}
		// Historical aliases can each own a context. Prefer cwd's spelling.
		if within(dir, real) && (len(real) > depth || len(real) == depth && Within(cwd, root.Path)) {
			best, depth = root.Path, len(real)
		}
	}
	if best == "" {
		return "", ""
	}
	return "root:" + best, best
}

// Within reports that path is root or below it.
func Within(path, root string) bool {
	return within(filepath.Clean(path), filepath.Clean(root))
}

// Paths lists the root paths in order.
func (w Workspace) Paths() []string {
	out := make([]string, len(w.Roots))
	for i, r := range w.Roots {
		out[i] = r.Path
	}
	return out
}

type file struct {
	Version    int         `json:"version"`
	Projects   []Project   `json:"projects"`
	Workspaces []Workspace `json:"workspaces"`
	// Groups and PinnedWorkspaces are user-owned display choices. Version 5
	// prevents a 1.0.11 writer from silently dropping them.
	Groups []ProjectGroup `json:"groups,omitempty"`
	// statefile:discard-safe workspaces: 旧版本丢弃此字段是安全的：只是侧栏项目置顶顺序，项目与工作区记录完整保留，用户在新版重新置顶即可。
	PinnedProjects   []string `json:"pinnedProjects,omitempty"`
	PinnedWorkspaces []string `json:"pinnedWorkspaces,omitempty"`

	linked LinkedFunc // the Store's, for views
	taskOf taskGroups // immutable task-groups.json snapshot (FT105-01)
}

// stateKind is workspaces.json (D68). Version 3 is the A2 format; version 4
// adds notes/links and the user-owned status, and version 5 adds Project groups,
// Workspace pins and stacked-work lineage. A newer file opens read-only, an older one (development
// builds) too. The shape-preserving steps keep user fields written by builds
// that had each feature before its version bump.
var stateKind = statefile.Register(statefile.Kind{
	Text: statefile.UserText, // task requirements: text and links the user pasted (BG212-01)
	Name: "workspaces", Class: "workspaces", Label: "项目与工作区记录",
	Root: statefile.ConfigRoot, Glob: "workspaces.json", Current: 5, Legacy: 3,
	Steps: []statefile.Step{{From: 3, Up: statefile.SameShape}, {From: 4, Up: statefile.SameShape}},
})

// LinkedFunc completes a Project's directories for views (D65): it returns
// the roots a workspace shows, the saved ones first (they may get Idle) and
// then the linked worktrees of their repositories (Linked set). It must be
// cheap (no git, no directory reads) and must not call the Store.
type LinkedFunc func(p Project) []Root

type fileStatStamp struct {
	exists    bool
	dev       uint64
	ino       uint64
	size      int64
	mtime     int64
	ctimeSec  int64
	ctimeNsec int64
	mode      os.FileMode
	uid       uint32
	gid       uint32
}

func statFileStamp(path string) (fileStatStamp, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fileStatStamp{exists: false}, nil
		}
		return fileStatStamp{}, err
	}
	stamp := fileStatStamp{
		exists: true,
		size:   info.Size(),
		mtime:  info.ModTime().UnixNano(),
		mode:   info.Mode(),
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		stamp.dev = uint64(st.Dev)
		stamp.ino = uint64(st.Ino)
		stamp.uid = st.Uid
		stamp.gid = st.Gid
		stamp.ctimeSec, stamp.ctimeNsec = fileCtime(st)
	}
	return stamp, nil
}

type wsFileCache struct {
	valid bool
	stamp fileStatStamp
	file  file
}

type tgFileCache struct {
	valid  bool
	stamp  fileStatStamp
	groups taskGroups
}

// Store owns workspaces.json and its task groups. Its mutex protects the
// local cache and view state. Writers also lock a sibling file across the
// read, change and atomic replacement.
type Store struct {
	mu       sync.RWMutex
	path     string
	kind     *statefile.Kind // nil: stateKind (tests add a sample step)
	linked   LinkedFunc
	revision uint64 // bumped on every successful write; view caches rebuild on it
	wsCache  wsFileCache
	tgCache  tgFileCache
}

func (s *Store) invalidateCacheLocked() {
	s.wsCache = wsFileCache{}
	s.tgCache = tgFileCache{}
}

// Revision changes on every successful Store write (roots, parent/child
// workspaces, the default directory, project and layout edits all go through
// write). Read-only derived caches use it to rebuild instead of watching
// individual fields.
func (s *Store) Revision() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.revision
}

// SetLinked installs the view completion; nil shows saved directories only.
// It changes the derived roots without a file write, so it advances the
// revision like write does.
func (s *Store) SetLinked(fn LinkedFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.linked = fn
	s.revision++
}

// Errors the API maps to statuses.
var (
	ErrNotFound  = errors.New("工作区不存在")
	ErrForbidden = errors.New("路径不在工作区内")
	ErrConflict  = errors.New("目标已存在")
)

// Open returns the store at the default location.
func Open() (*Store, error) {
	dir, err := paths.ConfigDir()
	if err != nil {
		return nil, err
	}
	return OpenAt(filepath.Join(dir, "workspaces.json")), nil
}

// OpenAt returns a store backed by path.
func OpenAt(path string) *Store {
	s := &Store{path: path}
	open.mu.Lock()
	collectOpenStoresLocked(nil)
	open.stores = append(open.stores, weak.Make(s))
	open.mu.Unlock()
	return s
}

// open lists live stores of this process via weak pointers so the text purge
// can invalidate their caches while holding their mutexes (BG212-02) without
// retaining dropped transient stores.
var open struct {
	mu     sync.Mutex
	stores []weak.Pointer[Store]
}

// collectOpenStoresLocked drops collected stores in-place, preserving creation
// order, and returns strong pointers for every live store matched by match.
func collectOpenStoresLocked(match func(*Store) bool) []*Store {
	var matched []*Store
	live := open.stores[:0]
	for _, wp := range open.stores {
		s := wp.Value()
		if s == nil {
			continue
		}
		live = append(live, wp)
		if match != nil && match(s) {
			matched = append(matched, s)
		}
	}
	clear(open.stores[len(live):])
	if cap(open.stores) > 64 && len(live)*4 <= cap(open.stores) {
		shrunk := make([]weak.Pointer[Store], len(live))
		copy(shrunk, live)
		open.stores = shrunk
	} else {
		open.stores = live
	}
	return matched
}

var _ = statefile.LockText(stateKind.Name, func(path string, fn func() error) error {
	// Migration and quarantine copies belong to the same transaction. A
	// separate <copy>.lock would itself match the next purge's copy glob.
	if name := filepath.Base(path); name != stateKind.Glob && statefile.KindOf(stateKind.Root, name) == stateKind {
		path = filepath.Join(filepath.Dir(path), stateKind.Glob)
	}
	open.mu.Lock()
	held := collectOpenStoresLocked(func(s *Store) bool { return s.path == path })
	open.mu.Unlock()
	for _, s := range held {
		s.mu.Lock()
		defer s.mu.Unlock()
	}
	lock, err := lockWorkspaceFile(path)
	if err != nil {
		return err
	}
	defer lock.Close()
	err = fn()
	for _, s := range held {
		s.invalidateCacheLocked()
	}
	return err
})

var _ = statefile.OnTextRewritten(func() {
	open.mu.Lock()
	stores := collectOpenStoresLocked(func(*Store) bool { return true })
	open.mu.Unlock()
	for _, s := range stores {
		s.mu.Lock()
		s.invalidateCacheLocked()
		s.mu.Unlock()
	}
})

func (s *Store) stateKind() *statefile.Kind {
	if s.kind != nil {
		return s.kind
	}
	return stateKind
}

// PrivateDir normalizes shared directories to 0700. Do not grant
// ourselves write access to a read-only directory (e.g. 0555).
func workspaceDirWritable(dir string) error {
	if err := unix.Access(dir, unix.W_OK); err != nil {
		return &os.PathError{Op: "access", Path: dir, Err: err}
	}
	return nil
}

// Take Store mutexes before this lock when both are needed. The lock file
// stays in place because each atomic replacement gives workspaces.json a
// new inode.
func lockWorkspaceFile(path string) (*os.File, error) {
	dir := filepath.Dir(path)
	if err := workspaceDirWritable(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := paths.PrivateDir(dir); err != nil {
		return nil, err
	}
	lock, err := paths.OpenRegular(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		lock.Close()
		return nil, fmt.Errorf("锁定 %s：%w", lock.Name(), err)
	}
	return lock, nil
}

// Reads may use the in-memory view when the config directory is read-only.
func (s *Store) lockWorkspaceRecovery() (*os.File, error) {
	lock, err := lockWorkspaceFile(s.path)
	if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EROFS) {
		return nil, nil
	}
	return lock, err
}

func (s *Store) beginUpdate() (file, func(), error) {
	s.mu.Lock()
	lock, err := lockWorkspaceFile(s.path)
	if err != nil {
		s.mu.Unlock()
		return file{}, nil, err
	}
	unlock := func() {
		lock.Close()
		s.mu.Unlock()
	}
	raw, _, err := s.loadWorkspaces(workspaceWriteLocked)
	if err != nil {
		unlock()
		return file{}, nil, err
	}
	f := cloneFileRaw(raw)
	f.linked = s.linked
	return f, unlock, nil
}

// Only updates that materialize a workspace view need task-groups.json.
// Layout and project edits must not recover unrelated grouping data.
func (s *Store) beginViewUpdate() (file, func(), error) {
	f, unlock, err := s.beginUpdate()
	if err == nil && len(f.Projects) > 0 {
		// As for ordinary queries, the returned view can use automatic groups.
		f.taskOf, _ = s.loadTaskGroups(workspaceWriteLocked)
	}
	return f, unlock, err
}

func cloneProject(p Project) Project {
	if p.Roots != nil {
		roots := make([]Root, len(p.Roots))
		copy(roots, p.Roots)
		p.Roots = roots
	}
	if p.HiddenTasks != nil {
		hidden := make([]string, len(p.HiddenTasks))
		copy(hidden, p.HiddenTasks)
		p.HiddenTasks = hidden
	}
	p.TaskRequirements = maps.Clone(p.TaskRequirements)
	p.TaskNonces = maps.Clone(p.TaskNonces)
	if p.ScanRoots != nil {
		scan := make([]string, len(p.ScanRoots))
		copy(scan, p.ScanRoots)
		p.ScanRoots = scan
	}
	if p.ExternalWorktrees != nil {
		ext := make([]ExternalWorktree, len(p.ExternalWorktrees))
		copy(ext, p.ExternalWorktrees)
		p.ExternalWorktrees = ext
	}
	return p
}

func cloneWorkspaceRecord(w Workspace) Workspace {
	if w.Focus != nil {
		focus := make([]string, len(w.Focus))
		copy(focus, w.Focus)
		w.Focus = focus
	}
	if w.Links != nil {
		links := make([]Link, len(w.Links))
		copy(links, w.Links)
		w.Links = links
	}
	if w.Consults != nil {
		consults := make([]Consultation, len(w.Consults))
		for i, c := range w.Consults {
			if c.Targets != nil {
				targets := make([]ConsultTarget, len(c.Targets))
				for j, t := range c.Targets {
					if t.Replies != nil {
						replies := make([]ConsultReply, len(t.Replies))
						copy(replies, t.Replies)
						t.Replies = replies
					}
					targets[j] = t
				}
				c.Targets = targets
			}
			consults[i] = c
		}
		w.Consults = consults
	}
	if w.Roots != nil {
		roots := make([]Root, len(w.Roots))
		copy(roots, w.Roots)
		w.Roots = roots
	}
	if w.HiddenTasks != nil {
		hidden := make([]string, len(w.HiddenTasks))
		copy(hidden, w.HiddenTasks)
		w.HiddenTasks = hidden
	}
	w.TaskRequirements = maps.Clone(w.TaskRequirements)
	w.TaskOf = maps.Clone(w.TaskOf)
	w.TaskNonces = maps.Clone(w.TaskNonces)
	return w
}

func cloneFileRaw(f file) file {
	if f.Projects != nil {
		projects := make([]Project, len(f.Projects))
		for i, p := range f.Projects {
			projects[i] = cloneProject(p)
		}
		f.Projects = projects
	}
	if f.Workspaces != nil {
		workspaces := make([]Workspace, len(f.Workspaces))
		for i, w := range f.Workspaces {
			workspaces[i] = cloneWorkspaceRecord(w)
		}
		f.Workspaces = workspaces
	}
	if f.Groups != nil {
		groups := make([]ProjectGroup, len(f.Groups))
		for i, g := range f.Groups {
			if g.ProjectIDs != nil {
				ids := make([]string, len(g.ProjectIDs))
				copy(ids, g.ProjectIDs)
				g.ProjectIDs = ids
			}
			groups[i] = g
		}
		f.Groups = groups
	}
	if f.PinnedProjects != nil {
		pinned := make([]string, len(f.PinnedProjects))
		copy(pinned, f.PinnedProjects)
		f.PinnedProjects = pinned
	}
	if f.PinnedWorkspaces != nil {
		pinned := make([]string, len(f.PinnedWorkspaces))
		copy(pinned, f.PinnedWorkspaces)
		f.PinnedWorkspaces = pinned
	}
	f.linked = nil
	f.taskOf = nil
	return f
}

type workspaceLoadMode uint8

const (
	workspaceReadOnly workspaceLoadMode = iota
	workspaceQuery
	workspaceWriteLocked
)

func workspaceQueryMode(readOnly bool) workspaceLoadMode {
	if readOnly {
		return workspaceReadOnly
	}
	return workspaceQuery
}

func (mode workspaceLoadMode) load(k *statefile.Kind, path string) (statefile.Doc, error) {
	if mode == workspaceWriteLocked {
		return k.Load(path)
	}
	doc, err := k.LoadReadOnly(path)
	// Unsupported schema versions stay read-only. Report the diagnostic
	// for ordinary queries without taking a file lock or rewriting anything.
	if mode == workspaceQuery && doc.ReadOnly && doc.Warning != nil && statefile.Report(*doc.Warning) {
		log.Print(doc.Warning.Message)
	}
	return doc, err
}

func (mode workspaceLoadMode) canRecover(doc statefile.Doc, err error) bool {
	// Load never quarantines an I/O failure.
	var pathErr *os.PathError
	return mode == workspaceQuery && !doc.ReadOnly && !errors.As(err, &pathErr)
}

// loadWorkspaces returns a raw snapshot under s.mu. Callers clone it
// before changing it. Queries only lock and reread to migrate or quarantine.
func (s *Store) loadWorkspaces(mode workspaceLoadMode) (file, bool, error) {
	stamp, statErr := statFileStamp(s.path)
	if statErr == nil && stamp.exists && stamp.mode.IsRegular() && s.wsCache.valid && s.wsCache.stamp == stamp {
		return s.wsCache.file, true, nil
	}
	s.wsCache = wsFileCache{}
	if statErr == nil && !stamp.exists {
		return file{}, false, nil
	}
	k := s.stateKind()
	doc, err := mode.load(k, s.path)
	recoverable := mode.canRecover(doc, err)
	if recoverable && (err != nil || doc.Data != nil && doc.From != k.Current) {
		return s.reloadWorkspaceFile()
	}
	if err != nil {
		return file{}, false, err
	}
	if doc.Data == nil {
		return file{Version: k.Current, Projects: []Project{}, Workspaces: []Workspace{}}, false, nil
	}
	var f file
	if err := json.Unmarshal(doc.Data, &f); err != nil {
		if recoverable {
			return s.reloadWorkspaceFile()
		}
		if mode == workspaceReadOnly {
			return file{}, false, err
		}
		if _, err := k.Reject(s.path, doc, err); err != nil {
			return file{}, false, err
		}
		return file{Version: k.Current, Projects: []Project{}, Workspaces: []Workspace{}}, false, nil
	}
	if f.Workspaces == nil {
		f.Workspaces = []Workspace{}
	}
	if f.Projects == nil {
		f.Projects = []Project{}
	}
	f, isolated, err := s.isolate(k, f, mode != workspaceWriteLocked || doc.ReadOnly)
	if err != nil {
		return file{}, false, err
	}
	if isolated && recoverable {
		return s.reloadWorkspaceFile()
	}
	if statErr == nil && stamp.exists && stamp.mode.IsRegular() && doc.From == k.Current && !doc.ReadOnly && doc.Warning == nil && !isolated {
		if after, err := statFileStamp(s.path); err == nil && after == stamp {
			s.wsCache = wsFileCache{valid: true, stamp: stamp, file: f}
		}
	}
	return f, true, nil
}

// reloadWorkspaceFile rechecks the file once the lock is held.
func (s *Store) reloadWorkspaceFile() (file, bool, error) {
	lock, err := s.lockWorkspaceRecovery()
	if err != nil {
		return file{}, false, err
	}
	if lock == nil {
		return s.loadWorkspaces(workspaceReadOnly)
	}
	defer lock.Close()
	f, present, err := s.loadWorkspaces(workspaceWriteLocked)
	// A lock left by an earlier writer can still be writable after the
	// directory becomes read-only. Filter bad records without dropping them.
	if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EROFS) {
		return s.loadWorkspaces(workspaceReadOnly)
	}
	return f, present, err
}

// snapshot borrows immutable records and their revision together. Writers
// clone before editing, so views can be built after releasing the Store lock.
func (s *Store) snapshot(readOnly bool) (file, uint64, error) {
	s.mu.RLock()
	if f, ok := s.wsCacheHitRLocked(); ok {
		if tg, ok := s.tgCacheHitRLocked(); ok {
			f.linked, f.taskOf = s.linked, tg
			rev := s.revision
			s.mu.RUnlock()
			return f, rev, nil
		}
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	mode := workspaceQueryMode(readOnly)
	// A different Store can replace both documents while we decode the
	// first one. On a cache miss, bracket the grouping read with the
	// workspace stamp so we never pair old roots with later assignments.
	before, err := statFileStamp(s.path)
	if err != nil {
		return file{}, s.revision, err
	}
	for {
		f, present, err := s.loadWorkspaces(mode)
		if err != nil || !present {
			return file{}, s.revision, err
		}
		f.linked = s.linked
		if tg, ok := s.tgCacheHitRLocked(); ok {
			// These assignments were current throughout the workspace read.
			f.taskOf = tg
			return f, s.revision, nil
		}
		// Ordinary views can show automatic groups on a read failure. Scoped
		// previews must know the exact manual assignments.
		f.taskOf, err = s.loadTaskGroups(mode)
		if readOnly && err != nil {
			return file{}, s.revision, err
		}
		after, err := statFileStamp(s.path)
		if err != nil {
			return file{}, s.revision, err
		}
		if before == after {
			return f, s.revision, nil
		}
		before = after
	}
}

// isolate moves the records no view can be built from (no id, a duplicate
// id, a workspace of a project that is gone) out of the file, so one bad
// record never makes every workspace unreadable. A read-only file is only
// filtered in memory.
func (s *Store) isolate(k *statefile.Kind, f file, readOnly bool) (file, bool, error) {
	var bad []json.RawMessage
	var reasons []string
	keep := func(v any, reason string) {
		b, _ := json.Marshal(v)
		bad = append(bad, b)
		reasons = append(reasons, reason)
	}
	// The decoded slices are private until loadWorkspaces publishes them.
	projects := f.Projects[:0]
	seen := make(map[string]bool, len(f.Projects))
	for _, p := range f.Projects {
		switch {
		case p.ID == "":
			keep(p, "项目缺少 id")
		case seen[p.ID]:
			keep(p, "项目 id 重复 "+p.ID)
		default:
			seen[p.ID] = true
			projects = append(projects, p)
		}
	}
	workspaces := f.Workspaces[:0]
	ids := make(map[string]bool, len(f.Workspaces))
	for _, w := range f.Workspaces {
		switch {
		case w.ID == "":
			keep(w, "工作区缺少 id")
		case ids[w.ID]:
			keep(w, "工作区 id 重复 "+w.ID)
		case !seen[w.ProjectID]:
			keep(w, "工作区 "+w.ID+" 的项目 "+w.ProjectID+" 不存在")
		default:
			ids[w.ID] = true
			workspaces = append(workspaces, w)
		}
	}
	if len(bad) == 0 {
		return f, false, nil
	}
	f.Projects, f.Workspaces = projects, workspaces
	if readOnly {
		return f, true, nil
	}
	if _, err := k.QuarantineItems(s.path, bad, strings.Join(reasons, "；")); err != nil {
		return file{}, true, err
	}
	return f, true, s.write(f)
}

// write replaces the file while s.mu and the sibling file lock are held.
func (s *Store) write(f file) error {
	k := s.stateKind()
	f.Version = k.Current
	if err := s.replace(k, s.path, f); err != nil {
		return err
	}
	s.wsCache = wsFileCache{}
	return nil
}

func (s *Store) replace(k *statefile.Kind, path string, data any) error {
	// Access can change during checkout lookup or the active-writer check.
	// Recheck before the atomic writer calls PrivateDir again.
	if err := workspaceDirWritable(filepath.Dir(path)); err != nil {
		return err
	}
	if err := k.Write(path, data); err != nil {
		return err
	}
	s.revision++
	return nil
}

// List returns every workspace in creation order, so the workspace bar
// keeps its order when one is edited.
func (s *Store) List() ([]Workspace, error) {
	list, _, err := s.ListWithRevision()
	return list, err
}

// ListWithRevision returns the same view as List with its Store revision.
// Both are read under the Store lock so derived caches cannot pair roots
// from one workspace state with the revision of another.
func (s *Store) ListWithRevision() ([]Workspace, uint64, error) {
	return s.listWithRevision(false)
}

// ListReadOnlyWithRevision is the saved/linked workspace view without state
// migrations, quarantine or health writes, pinned to the same Store revision.
func (s *Store) ListReadOnlyWithRevision() ([]Workspace, uint64, error) {
	return s.listWithRevision(true)
}

// wsCacheHitRLocked reports whether s.wsCache matches the current file on disk.
// The caller holds at least s.mu.RLock().
func (s *Store) wsCacheHitRLocked() (file, bool) {
	if !s.wsCache.valid {
		return file{}, false
	}
	stamp, err := statFileStamp(s.path)
	if err == nil && stamp.exists && stamp.mode.IsRegular() && s.wsCache.stamp == stamp {
		return s.wsCache.file, true
	}
	return file{}, false
}

// tgCacheHitRLocked reports whether s.tgCache matches task-groups.json on disk.
// The caller holds at least s.mu.RLock().
func (s *Store) tgCacheHitRLocked() (taskGroups, bool) {
	if !s.tgCache.valid {
		return nil, false
	}
	stamp, err := statFileStamp(s.taskGroupsPath())
	if err == nil && s.tgCache.stamp == stamp && (!stamp.exists || stamp.mode.IsRegular()) {
		return s.tgCache.groups, true
	}
	return nil, false
}

func (s *Store) listWithRevision(readOnly bool) ([]Workspace, uint64, error) {
	f, rev, err := s.snapshot(readOnly)
	if err != nil {
		return nil, 0, err
	}
	out, err := f.views(f.Workspaces, readOnly)
	return out, rev, err
}

// All workspaces in a project see the same checkouts. Resolve them once
// outside Store.mu, then give each workspace its own copy.
func (f file) views(records []Workspace, readOnly bool) ([]Workspace, error) {
	byID := make(map[string]int, len(f.Projects))
	for i := range f.Projects {
		byID[f.Projects[i].ID] = i
	}
	projects := make(map[string]Project, len(f.Projects))
	out := make([]Workspace, len(records))
	for i, w := range records {
		p, ok := projects[w.ProjectID]
		if !ok {
			idx, exists := byID[w.ProjectID]
			if !exists {
				return nil, fmt.Errorf("%w：所属项目 %s", ErrNotFound, w.ProjectID)
			}
			p = cloneProject(f.Projects[idx])
			p.Roots = p.viewRoots(f.linked, p.checkRoots(readOnly))
			projects[w.ProjectID] = p
		}
		out[i] = workspaceFromProject(w, p, f.taskOf[p.ID], append([]Root{}, p.Roots...))
	}
	return out, nil
}

// Get returns one workspace.
func (s *Store) Get(id string) (Workspace, error) {
	return s.get(id, false)
}

func (s *Store) get(id string, readOnly bool) (Workspace, error) {
	f, _, err := s.snapshot(readOnly)
	if err != nil {
		return Workspace{}, err
	}
	return f.get(id, readOnly)
}

func (f file) get(id string, readOnly bool) (Workspace, error) {
	i := workspaceIndex(f.Workspaces, id)
	if i < 0 {
		return Workspace{}, ErrNotFound
	}
	return f.view(f.Workspaces[i], readOnly)
}

// WorkspaceName reads the saved name without resolving project roots or
// loading task groups for a full workspace view.
func (s *Store) WorkspaceName(id string) (string, error) {
	f, err := s.projectSnapshot()
	if err != nil {
		return "", err
	}
	i := workspaceIndex(f.Workspaces, id)
	if i < 0 {
		return "", ErrNotFound
	}
	return f.Workspaces[i].Name, nil
}

// ProjectName returns the trimmed explicit project name for wsID in a single
// store read, or "" when the workspace or project is absent.
func (s *Store) ProjectName(wsID string) string {
	if wsID == "" {
		return ""
	}
	lookup := func(f file) string {
		projectID := ""
		for _, w := range f.Workspaces {
			if w.ID == wsID {
				projectID = w.ProjectID
				break
			}
		}
		if projectID == "" {
			return ""
		}
		for _, p := range f.Projects {
			if p.ID == projectID {
				return strings.TrimSpace(p.Name)
			}
		}
		return ""
	}
	s.mu.RLock()
	if f, ok := s.wsCacheHitRLocked(); ok {
		name := lookup(f)
		s.mu.RUnlock()
		return name
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	f, present, err := s.loadWorkspaces(workspaceQuery)
	if err != nil || !present {
		return ""
	}
	return lookup(f)
}

// GetReadOnly resolves a workspace using saved configuration and the existing
// linked-root view. It never migrates, quarantines or rewrites either state
// file; unreadable task grouping refuses a scoped preview.
func (s *Store) GetReadOnly(id string) (Workspace, error) {
	return s.get(id, true)
}

// TaskRootsReadOnly resolves the roots and identifies other workspaces
// sharing those roots from the same snapshot, without manual task groups.
func (s *Store) TaskRootsReadOnly(id string) (Workspace, map[string]bool, error) {
	f, err := s.readOnlyWorkspaceFile()
	if err != nil {
		return Workspace{}, nil, err
	}
	ws, err := f.get(id, true)
	if err != nil {
		return Workspace{}, nil, err
	}
	siblings := make(map[string]bool)
	for _, other := range f.Workspaces {
		if other.ProjectID == ws.ProjectID && other.ID != id {
			siblings[other.ID] = true
		}
	}
	return ws, siblings, nil
}

// ExistsReadOnly checks a diagnostic's scope without migrating or quarantining
// workspace state, reading task groups, or resolving linked repository roots.
func (s *Store) ExistsReadOnly(id string) (bool, error) {
	f, err := s.readOnlyWorkspaceFile()
	return workspaceIndex(f.Workspaces, id) >= 0, err
}

func (s *Store) readOnlyWorkspaceFile() (file, error) {
	s.mu.RLock()
	if f, ok := s.wsCacheHitRLocked(); ok {
		f.linked = s.linked
		s.mu.RUnlock()
		return f, nil
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	f, _, err := s.loadWorkspaces(workspaceReadOnly)
	f.linked = s.linked
	return f, err
}

func newID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// CleanName validates a project or workspace name; kind ("项目" or "工作区")
// names the field in the error the user sees.
func CleanName(kind, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("%s名称不能为空", kind)
	}
	if len([]rune(name)) > 100 || strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "", fmt.Errorf("%s名称过长或包含控制字符", kind)
	}
	return name, nil
}

// MakeRoot validates an explicitly selected folder. Keep its path spelling
// for existing terminal/context bindings; identity comes from Git metadata.
func MakeRoot(path string) (Root, error) {
	r, _, err := makeRoot(path)
	return r, err
}

// Return the resolved checkout too, so a batch can deduplicate aliases and
// label the selection without inspecting each new path again.
func makeRoot(path string) (Root, discover.Checkout, error) {
	if !filepath.IsAbs(path) {
		return Root{}, discover.Checkout{}, fmt.Errorf("目录必须是绝对路径：%s", path)
	}
	path = filepath.Clean(path)
	info, err := os.Stat(path)
	if err != nil {
		switch {
		case errors.Is(err, os.ErrNotExist):
			return Root{}, discover.Checkout{}, fmt.Errorf("目录不存在：%s", path)
		case errors.Is(err, os.ErrPermission):
			return Root{}, discover.Checkout{}, fmt.Errorf("无权限访问：%s", path)
		}
		var pe *os.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return Root{}, discover.Checkout{}, fmt.Errorf("目录不可用：%s（%v）", path, err)
	}
	if !info.IsDir() {
		return Root{}, discover.Checkout{}, fmt.Errorf("不是文件夹：%s", path)
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return Root{}, discover.Checkout{}, err
	}
	c, err := inspect(real)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, discover.ErrNotCheckout) {
			return Root{}, discover.Checkout{}, err
		}
		return Root{Path: path, Name: filepath.Base(path), Kind: KindFolder}, discover.Checkout{Path: real}, nil
	}
	r := c.Root()
	return Root{Path: path, Name: r.Name, Repo: r.Repo, Kind: r.Kind, Worktree: r.Worktree}, c, nil
}

func workspaceFromProject(w Workspace, p Project, taskOf map[string]string, roots []Root) Workspace {
	w = cloneWorkspaceRecord(w)
	w.Path = p.Path
	w.Roots = roots
	w.HiddenTasks = append([]string{}, p.HiddenTasks...)
	w.TaskRequirements = maps.Clone(p.TaskRequirements)
	w.TaskOf = maps.Clone(taskOf)
	w.TaskNonces = maps.Clone(p.TaskNonces)
	return w
}

// workspace materializes a view from a single canonical project snapshot.
func (f file) workspace(w Workspace) (Workspace, error) {
	return f.view(w, false)
}

func (f file) view(w Workspace, readOnly bool) (Workspace, error) {
	i := projectIndex(f.Projects, w.ProjectID)
	if i < 0 {
		return Workspace{}, fmt.Errorf("%w：所属项目 %s", ErrNotFound, w.ProjectID)
	}
	p := cloneProject(f.Projects[i])
	unresolved := p.checkRoots(readOnly)
	return workspaceFromProject(w, p, f.taskOf[p.ID], p.viewRoots(f.linked, unresolved)), nil
}

// Create adds only a session identity. It never inspects directories or Git.
func (s *Store) Create(name, projectID string) (Workspace, error) {
	name, err := CleanName("工作区", name)
	if err != nil {
		return Workspace{}, fmt.Errorf("%w：%v", ErrInvalid, err)
	}
	if projectID == "" {
		return Workspace{}, fmt.Errorf("%w：缺少 projectId", ErrInvalid)
	}
	f, unlock, err := s.beginViewUpdate()
	if err != nil {
		return Workspace{}, err
	}
	defer unlock()
	if f.nameTaken(projectID, "", name) {
		return Workspace{}, fmt.Errorf("%w：已有同名工作区", ErrInvalid)
	}
	w := Workspace{ID: newID(), ProjectID: projectID, Name: name, Updated: time.Now().UTC()}
	view, err := f.workspace(w)
	if err != nil {
		return Workspace{}, err
	}
	f.Workspaces = append(f.Workspaces, w)
	if err := s.write(f); err != nil {
		return Workspace{}, err
	}
	return view, nil
}

// Update renames an independent workspace and/or replaces its focused
// directory subset. Directories belong to its project; a focus path must be an
// explicitly registered Project root, so a workspace can never gain access to
// an unlisted directory through this field.
func (s *Store) Update(id string, name *string, focus *[]string) (Workspace, error) {
	if name == nil && focus == nil {
		return Workspace{}, fmt.Errorf("%w：需要工作区名称或关注仓库", ErrInvalid)
	}
	if name != nil {
		clean, err := CleanName("工作区", *name)
		if err != nil {
			return Workspace{}, fmt.Errorf("%w：%v", ErrInvalid, err)
		}
		name = &clean
	}
	f, unlock, err := s.beginViewUpdate()
	if err != nil {
		return Workspace{}, err
	}
	defer unlock()
	for i := range f.Workspaces {
		w := &f.Workspaces[i]
		if w.ID != id {
			continue
		}
		var selected []string
		if focus != nil {
			selected, err = f.focus(*w, *focus)
			if err != nil {
				return Workspace{}, err
			}
		}
		if name != nil {
			if *name != w.Name && f.nameTaken(w.ProjectID, w.ID, *name) {
				return Workspace{}, fmt.Errorf("%w：已有同名工作区", ErrInvalid)
			}
			w.Name = *name
		}
		if focus != nil {
			w.Focus = selected
		}
		w.Updated = time.Now().UTC()
		if err := s.write(f); err != nil {
			return Workspace{}, err
		}
		return f.workspace(*w)
	}
	return Workspace{}, ErrNotFound
}

// SetNotify stores the workspace's notification level. It is a preference,
// not an edit of the workspace, so Updated does not change.
func (s *Store) SetNotify(id, level string) (Workspace, error) {
	f, unlock, err := s.beginViewUpdate()
	if err != nil {
		return Workspace{}, err
	}
	defer unlock()
	for i := range f.Workspaces {
		w := &f.Workspaces[i]
		if w.ID != id {
			continue
		}
		w.Notify = level
		if err := s.write(f); err != nil {
			return Workspace{}, err
		}
		return f.workspace(*w)
	}
	return Workspace{}, ErrNotFound
}

// nameTaken reports whether another workspace of the project already has name.
func (f file) nameTaken(projectID, self, name string) bool {
	for _, w := range f.Workspaces {
		if w.ProjectID == projectID && w.ID != self && w.Name == name {
			return true
		}
	}
	return false
}

// focus validates and canonicalizes an explicit selection: paths must be
// registered Project roots, duplicates are removed and the Project's stored
// spelling wins so context keys stay stable.
func (f file) focus(w Workspace, paths []string) ([]string, error) {
	var roots []Root
	for _, p := range f.Projects {
		if p.ID == w.ProjectID {
			roots = p.Roots
			break
		}
	}
	if roots == nil {
		return nil, fmt.Errorf("%w：所属项目 %s", ErrNotFound, w.ProjectID)
	}
	out := make([]string, 0, len(paths))
	seen := map[string]bool{}
	for _, p := range paths {
		saved, ok := savedRoot(roots, p)
		if !ok {
			return nil, fmt.Errorf("%w：关注仓库必须来自项目目录：%s", ErrInvalid, p)
		}
		if seen[saved] {
			continue
		}
		seen[saved] = true
		out = append(out, saved)
	}
	return out, nil
}

// Restore puts a deleted workspace record back under its own id (FT15-01:
// its terminals' layout, checkpoints and downloads are keyed by that id).
// A name another workspace took since gets the next free "name-N"; focus
// paths the project no longer lists are dropped. The project must still
// exist.
func (s *Store) Restore(w Workspace) (Workspace, error) {
	f, unlock, err := s.beginViewUpdate()
	if err != nil {
		return Workspace{}, err
	}
	defer unlock()
	for _, x := range f.Workspaces {
		if x.ID == w.ID {
			return Workspace{}, fmt.Errorf("%w：工作区已存在", ErrConflict)
		}
	}
	if f.nameTaken(w.ProjectID, w.ID, w.Name) {
		if w.Name = Suggest(w.Name, func(n string) bool { return f.nameTaken(w.ProjectID, w.ID, n) }); w.Name == "" {
			return Workspace{}, fmt.Errorf("%w：同名工作区太多", ErrConflict)
		}
	}
	// The whole saved record comes back; only the view fields are derived
	// again and focus is narrowed to what the project still lists.
	saved := w
	saved.Path, saved.Roots, saved.HiddenTasks, saved.TaskRequirements, saved.Focus = "", nil, nil, nil, nil
	// A backup keeps the user's parent id, but a parent deleted meanwhile (or
	// an invalid ancestry in a hand-edited backup) must not be resurrected.
	if f.checkParent(saved.ID, saved.ParentID) != nil {
		saved.ParentID = ""
	}
	view, err := f.workspace(saved)
	if err != nil {
		return Workspace{}, err
	}
	for _, p := range f.Projects {
		if p.ID == w.ProjectID {
			for _, path := range w.Focus {
				if root, ok := savedRoot(p.Roots, path); ok {
					saved.Focus = append(saved.Focus, root)
				}
			}
		}
	}
	view.Focus = saved.Focus
	f.Workspaces = append(f.Workspaces, saved)
	if err := s.write(f); err != nil {
		return Workspace{}, err
	}
	return view, nil
}

// Delete forgets a workspace; its folders are untouched. Direct children stay
// as independent records with no parent; their own descendants are unchanged.
func (s *Store) Delete(id string) error {
	f, unlock, err := s.beginUpdate()
	if err != nil {
		return err
	}
	defer unlock()
	for i, w := range f.Workspaces {
		if w.ID == id {
			f.Workspaces = append(f.Workspaces[:i], f.Workspaces[i+1:]...)
			now := time.Now().UTC()
			for j := range f.Workspaces {
				if f.Workspaces[j].ParentID == id {
					f.Workspaces[j].ParentID = ""
					f.Workspaces[j].Updated = now
				}
			}
			pins := f.PinnedWorkspaces[:0]
			for _, pinned := range f.PinnedWorkspaces {
				if pinned != id {
					pins = append(pins, pinned)
				}
			}
			f.PinnedWorkspaces = pins
			return s.write(f)
		}
	}
	return ErrNotFound
}

func dedupe(roots []Root) []Root {
	seen := map[string]bool{}
	out := []Root{}
	for _, r := range roots {
		if !seen[r.Path] {
			seen[r.Path] = true
			out = append(out, r)
		}
	}
	return out
}

// within reports whether path is root or below it; both paths are clean.
func within(path, root string) bool {
	if path == root {
		return true
	}
	if root == "/" {
		return filepath.IsAbs(path)
	}
	return strings.HasPrefix(path, root+string(filepath.Separator))
}

var (
	rootHintMu sync.RWMutex
	rootHints  = map[string]string{}
)

const maxRootHints = 10000

func setRootHint(rawPath, resolved string) {
	rootHintMu.RLock()
	cur, ok := rootHints[rawPath]
	rootHintMu.RUnlock()
	if ok && cur == resolved {
		return
	}
	rootHintMu.Lock()
	if len(rootHints) >= maxRootHints {
		rootHints = map[string]string{}
	}
	rootHints[rawPath] = resolved
	rootHintMu.Unlock()
}

// matchingRoot resolves each root lazily until one contains real.
// It uses a two-phase hint-then-verify lookup: clean-prefix and cached-target
// hints narrow candidate roots with zero syscalls, and every candidate is
// ALWAYS verified via fresh paths.EvalSymlinksContext before matching. If no
// hint matches (or a hint became stale after a symlink repoint), it falls back
// to evaluating every remaining root.
func (w Workspace) matchingRoot(ctx context.Context, real string) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	n := len(w.Roots)
	if n == 0 {
		return "", false, nil
	}
	var checked []bool
	markChecked := func(i int) {
		if checked == nil {
			checked = make([]bool, n)
		}
		checked[i] = true
	}
	verify := func(i int) (string, bool, error) {
		rawPath := w.Roots[i].Path
		root, err := paths.EvalSymlinksContext(ctx, rawPath)
		if canceled := ctx.Err(); canceled != nil {
			return "", false, canceled
		}
		if err == nil {
			setRootHint(rawPath, root)
			if within(real, root) {
				return root, true, nil
			}
		}
		markChecked(i)
		return "", false, nil
	}

	// Phase 1a: zero-syscall clean-prefix candidates.
	for i, r := range w.Roots {
		if within(real, filepath.Clean(r.Path)) {
			if root, ok, err := verify(i); ok || err != nil {
				return root, ok, err
			}
		}
	}

	// Phase 1b: cached symlink-target hints (single RLock scan).
	var hinted []int
	rootHintMu.RLock()
	if len(rootHints) > 0 {
		for i, r := range w.Roots {
			if checked != nil && checked[i] {
				continue
			}
			if h, ok := rootHints[r.Path]; ok && within(real, h) {
				hinted = append(hinted, i)
			}
		}
	}
	rootHintMu.RUnlock()
	for _, i := range hinted {
		if root, ok, err := verify(i); ok || err != nil {
			return root, ok, err
		}
	}

	// Phase 2: fallback scan over every remaining unchecked root.
	for i := range w.Roots {
		if checked != nil && checked[i] {
			continue
		}
		if root, ok, err := verify(i); ok || err != nil {
			return root, ok, err
		}
	}
	return "", false, nil
}

// Resolved is a request path checked against the workspace.
type Resolved struct {
	Path string // the absolute path as requested
	Real string // the path with every symlink resolved
	Root string // the resolved root it falls in
}

// Resolve resolves an existing path. The path with all symlinks resolved
// must lie inside one of the workspace's resolved roots, else ErrForbidden.
func (w Workspace) Resolve(path string) (Resolved, error) {
	resolved, err := w.ResolveContext(context.Background(), path)
	if errors.Is(err, syscall.ENAMETOOLONG) || errors.Is(err, syscall.EINVAL) {
		return Resolved{}, ErrForbidden // keep the ordinary API's error boundary
	}
	return resolved, err
}

// ResolveContext preserves Resolve's root and missing-ancestor checks while
// making the traversal cancellable. Invalid OS paths remain distinguishable
// so metadata queries can report incomplete coverage rather than no match.
func (w Workspace) ResolveContext(ctx context.Context, path string) (Resolved, error) {
	if err := ctx.Err(); err != nil {
		return Resolved{}, err
	}
	if !filepath.IsAbs(path) {
		return Resolved{}, ErrForbidden
	}
	// Resolve a symlink before taking its parent. Cleaning first can
	// authorize a different directory from the one the caller named.
	lookup, err := paths.CleanParentPath(ctx, path)
	if errors.Is(err, os.ErrNotExist) {
		// A missing component before ".." has no verifiable parent.
		return Resolved{}, ErrForbidden
	}
	if err != nil {
		return Resolved{}, w.missing(ctx, path, err)
	}
	real, err := paths.EvalSymlinksContext(ctx, lookup)
	if err != nil {
		return Resolved{}, w.missing(ctx, lookup, err)
	}
	// Keep the public alias for ordinary sub/../file paths when safe.
	if clean := filepath.Clean(path); clean != lookup {
		if target, err := paths.EvalSymlinksContext(ctx, clean); err == nil && target == real {
			lookup = clean
		}
	}
	root, ok, err := w.matchingRoot(ctx, real)
	if err != nil {
		return Resolved{}, err
	}
	if ok {
		return Resolved{Path: lookup, Real: real, Root: root}, nil
	}
	return Resolved{}, ErrForbidden
}

// missing reports not-found for a registered root itself or when the missing
// component's resolved parent lies inside an available root.
func (w Workspace) missing(ctx context.Context, path string, err error) error {
	if canceled := ctx.Err(); canceled != nil {
		return canceled
	}
	if errors.Is(err, syscall.ENAMETOOLONG) || errors.Is(err, syscall.EINVAL) {
		return err
	}
	var missing *os.PathError
	if !errors.Is(err, os.ErrNotExist) || !errors.As(err, &missing) {
		return ErrForbidden
	}
	for _, root := range w.Roots {
		if path == filepath.Clean(root.Path) {
			return os.ErrNotExist
		}
	}
	// EvalSymlinksContext returns the first missing component after following
	// symlinks. Its parent preserves the boundary for dangling links.
	_, ok, err := w.matchingRoot(ctx, filepath.Dir(missing.Path))
	if err != nil {
		return err
	}
	if ok {
		return os.ErrNotExist
	}
	return ErrForbidden
}
