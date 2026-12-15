// Package checkpoints snapshots and restores the working tree of every Git
// repository a workspace watches (docs/api.md v1.31). A snapshot is written
// to the repository's private ref namespace refs/argo/checkpoints/<ws>/<id>
// through a temporary index, so the user's HEAD, branch, real index, stash
// and working tree are never changed by creating one. The staged content is
// recorded too (as the snapshot commit's second parent, like `git stash`), so
// a restore can tell the user when the index or HEAD moved since.
package checkpoints

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"loom/internal/gitx"
	"loom/internal/paths"
	"loom/internal/statefile"
	"loom/internal/workspace"
)

// Triggers recorded in a checkpoint's metadata.
const (
	TriggerManual  = "manual"  // 「创建检查点」 or the workspace menu
	TriggerAuto    = "auto"    // an Agent went from idle to working
	TriggerRestore = "restore" // automatic checkpoint before restoring another one
)

// Defaults.
const (
	MaxNoteLength      = 200
	DefaultKeep        = 30
	DefaultMaxFileSize = 20 << 20 // 20 MB: untracked files above it are skipped
	DefaultMinInterval = 2 * time.Minute
	// Untracked, non-ignored content above either total is left out by whole
	// directories (largest first), so a forgotten dataset or node_modules
	// cannot make every snapshot hash gigabytes.
	DefaultMaxUntrackedBytes = 500 << 20
	DefaultMaxUntrackedFiles = 20000
	// MaxUntrackedList bounds the recorded untracked file list per repository.
	MaxUntrackedList = 200
)

// Errors the HTTP layer maps to statuses.
var (
	ErrNotFound  = errors.New("检查点不存在")
	ErrNoRepos   = errors.New("工作区没有可检查的 Git 仓库")
	ErrBusy      = errors.New("仓库正在执行其他 git 操作")
	ErrUnsafe    = errors.New("恢复前检查点未能完整记录工作树")
	ErrInvalid   = errors.New("请求无效")
	ErrAllFailed = errors.New("没有仓库能创建检查点")
	// ErrPlanChanged: what the user confirmed no longer matches the
	// repository; the page reopens the plan for a new confirmation.
	ErrPlanChanged = errors.New("暂存区在确认后有变化")
)

// Repo is one repository's snapshot inside a checkpoint.
type Repo struct {
	// Root is the workspace root path spelling that selected this repository.
	Root string `json:"root"`
	// Path is the repository top level (the work tree git operates in).
	Path string `json:"path"`
	Name string `json:"name"`
	// CommonDir is the shared git directory that holds the checkpoint refs;
	// for a linked worktree it is the main repository's, which outlives the
	// worktree directory.
	CommonDir string `json:"commonDir,omitempty"`
	Head      string `json:"head,omitempty"` // HEAD commit, empty on an unborn branch
	// Branch is the symbolic HEAD (refs/heads/<name>) or "HEAD" when detached.
	Branch string `json:"branch,omitempty"`
	Tree   string `json:"tree"`
	// Index is the tree of the staged content at the same moment; empty when
	// it could not be read (then a restore cannot compare the index).
	Index  string `json:"index,omitempty"`
	Commit string `json:"commit"`
	// Ref is the checkpoint ref holding Commit. Two worktrees of one
	// repository share their refs, so the second one in a checkpoint gets
	// "<id>.2" instead of overwriting the first; empty means refName(ws, id).
	Ref   string `json:"ref,omitempty"`
	Files int    `json:"files"` // changed paths relative to Head
	// SkippedFiles are non-ignored, untracked files above MaxFileSize that
	// were left out of the snapshot (repo-relative).
	SkippedFiles []string `json:"skippedFiles,omitempty"`
	// SkippedDirs are untracked directories left out because the untracked
	// total was over the limits; nothing below them was recorded.
	SkippedDirs []SkippedDir `json:"skippedDirs,omitempty"`
	// SkippedSecrets are untracked files with a secret-like name that were
	// not recorded (FT14-03).
	SkippedSecrets []string `json:"skippedSecrets,omitempty"`
	// Untracked lists the recorded untracked files (at most MaxUntrackedList,
	// sorted); UntrackedCount is the full number.
	Untracked      []string `json:"untracked,omitempty"`
	UntrackedCount int      `json:"untrackedCount,omitempty"`
	// Delta compares this snapshot with the same repository in the previous
	// checkpoint of the workspace (nil: there was none).
	Delta *Delta `json:"delta,omitempty"`
	// Millis is how long the snapshot took; AddedBytes how much the
	// repository's loose objects grew by it (`git count-objects`).
	Millis     int64 `json:"millis"`
	AddedBytes int64 `json:"addedBytes"`

	unknown unknownFields // written by a newer loomd (newer.go)
}

// Delta counts paths added, modified (content or type) and deleted between
// two snapshots.
type Delta struct {
	Added    int `json:"added"`
	Modified int `json:"modified"`
	Deleted  int `json:"deleted"`
}

func (d *Delta) add(o *Delta) {
	d.Added += o.Added
	d.Modified += o.Modified
	d.Deleted += o.Deleted
}

// SkippedDir is one untracked directory (repo-relative, no trailing slash)
// left out of a snapshot with its size and file count. Loose marks a tracked
// directory ("" is the repository root) whose own untracked files, not its
// subdirectories, were left out.
type SkippedDir struct {
	Dir   string `json:"dir"`
	Loose bool   `json:"loose,omitempty"`
	Bytes int64  `json:"bytes"`
	Files int    `json:"files"`
}

// Skipped is a repository that could not be snapshotted.
type Skipped struct {
	Root   string `json:"root"`
	Path   string `json:"path,omitempty"`
	Name   string `json:"name,omitempty"`
	Reason string `json:"reason"`
}

// Checkpoint is one recorded workspace snapshot. Checkpoints are stored
// newest first.
type Checkpoint struct {
	ID      string    `json:"id"`
	Created time.Time `json:"created"`
	Trigger string    `json:"trigger"`
	Note    string    `json:"note,omitempty"`
	// RestoreOf names the checkpoint this snapshot was taken or reused before
	// restoring; it makes the undo relationship visible.
	RestoreOf string `json:"restoreOf,omitempty"`
	// Run, Agent, CLI, Turn and Prompt name the managed Agent whose start of
	// work (or continuation) took an automatic checkpoint: its run id, title,
	// CLI, the number of user turns so far and the latest prompt (≤80 runes).
	Run     string    `json:"run,omitempty"`
	Agent   string    `json:"agent,omitempty"`
	CLI     string    `json:"cli,omitempty"`
	Turn    int       `json:"turn,omitempty"`
	Prompt  string    `json:"prompt,omitempty"`
	Repos   []Repo    `json:"repos"`
	Skipped []Skipped `json:"skipped,omitempty"`
	Files   int       `json:"files"`
	// Delta sums the repositories' deltas against the previous checkpoint;
	// nil for the first one.
	Delta *Delta `json:"delta,omitempty"`
	// Pinned checkpoints are never removed by the retention limit or a
	// cleanup, and do not count against either quota.
	Pinned bool `json:"pinned,omitempty"`

	unknown unknownFields // written by a newer loomd (newer.go)
}

func (cp Checkpoint) isPreRestore() bool {
	return cp.Trigger == TriggerRestore || cp.RestoreOf != ""
}

// AutoError is the last automatic-checkpoint failure of one workspace. It is
// shown once in the checkpoint list/settings, never as a popup.
type AutoError struct {
	At      time.Time `json:"at"`
	Message string    `json:"message"`
	// Run is the Agent run whose checkpoint failed (absent in files written
	// before FT16-01; a retry then records no run).
	Run string `json:"run,omitempty"`
}

// Settings is stored in the Argo state directory, not a business repository.
type Settings struct {
	Auto bool `json:"auto"`
	Keep int  `json:"keep"`
	// HintAnswered: the user answered the one-time 「开启自动检查点？」
	// prompt (D73) or turned the switch on; the page asks no more.
	HintAnswered bool `json:"hintAnswered,omitempty"`
	// AutoErrors keeps only the latest failure per workspace.
	AutoErrors map[string]AutoError `json:"autoErrors,omitempty"`
}

// BusyAgent is a managed Agent that is working right now. Restore plans warn
// about one in the restored workspace, or in another workspace of the same
// project when it touches the same repo.
type BusyAgent struct {
	WorkspaceID   string
	WorkspaceName string
	Run           string
	Title         string
	Cwd           string
}

// Warning is a restore-plan warning for a working Agent. Self marks one in
// the restored workspace itself (Repo is then the repository its cwd is in,
// or empty when its cwd is not inside one of them).
type Warning struct {
	Repo          string `json:"repo"`
	WorkspaceID   string `json:"workspaceId"`
	WorkspaceName string `json:"workspaceName"`
	Run           string `json:"run"`
	Title         string `json:"title,omitempty"`
	Self          bool   `json:"self,omitempty"`
}

// AgentInfo describes a managed Agent for an automatic checkpoint record.
type AgentInfo struct {
	Title  string
	CLI    string
	Turn   int    // user turns in its transcript so far
	Prompt string // the latest user prompt
}

// Options wires the service. Only Store is required.
type Options struct {
	Store *workspace.Store
	// Busy lists managed Agents that are currently working (nil: no warning).
	Busy func() ([]BusyAgent, error)
	// AgentInfo describes a run for automatic checkpoint records (nil or
	// false: only the run id is recorded).
	AgentInfo func(run string) (AgentInfo, bool)
	// Keep overrides DefaultKeep.
	Keep int
	// MaxFileSize overrides DefaultMaxFileSize.
	MaxFileSize int64
	// MaxUntrackedBytes and MaxUntrackedFiles override the untracked totals.
	MaxUntrackedBytes int64
	MaxUntrackedFiles int
	// MinInterval overrides DefaultMinInterval between automatic checkpoints
	// in one workspace.
	MinInterval time.Duration
	// GitTimeout bounds one git command (default 2 minutes).
	GitTimeout time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// HealthChanged is called after an automatic failure is recorded or
	// cleared, or the automatic switch changes (FT16-01). It is called
	// without the service's locks held.
	HealthChanged func()
}

// Service owns checkpoint metadata and the per-workspace locks.
type Service struct {
	warning           *statefile.Warning
	ws                *workspace.Store
	busy              func() ([]BusyAgent, error)
	agentInfo         func(string) (AgentInfo, bool)
	keep              int
	maxFileSize       int64
	maxUntrackedBytes int64
	maxUntrackedFiles int
	// skipSecrets leaves untracked secret-like files out (checkpoints; the
	// review snapshot keeps them so a reviewer sees what the Agent wrote).
	skipSecrets bool
	minInterval time.Duration
	gitTimeout  time.Duration
	now         func() time.Time
	onHealth    func()

	// gcMu orders destructive git object deletion (RemovePath loose-object
	// unlinks and GCPrune git gc --prune=now) against checkpoint creation,
	// restore/plan/compare/diff reads. Lock order:
	// globalGCMu -> Service.gcMu -> opMu -> stateMu (with locksMu as a leaf).
	gcMu     sync.RWMutex
	mu       sync.Mutex
	settings Settings
	locksMu  sync.Mutex
	locks    map[string]*workspaceLock

	attachMu   sync.Mutex
	attach     func(func(ws, run, state string, at time.Time)) func()
	stopWatch  func()
	autoOn     bool
	autoChain  chan autoJob
	autoWorker sync.Once
	autoMu     sync.Mutex
	// lastAuto and pending are keyed by autoKey(ws, run): the interval is
	// per Agent run, so a second Agent starting in the same workspace still
	// gets its own checkpoint.
	lastAuto   map[string]time.Time
	seenAgents map[string]string
	pending    map[string]bool
	// autoDone stops the automatic worker on Close; autoClosed refuses new
	// triggers so a shutdown cannot start one more snapshot.
	autoDone   chan struct{}
	autoClosed bool
}

// stateVersion is the schema version of a workspace's checkpoint file.
const stateVersion = 1

type stateFile struct {
	Version     int          `json:"version"`
	Checkpoints []Checkpoint `json:"checkpoints"`
}

// newer reports whether a newer loomd wrote the file (D68): its checkpoints
// are listed and appended to, never pruned (BG21-03, BG48-01).
func (st stateFile) newer() bool { return st.Version > stateVersion }

// allFailed is ErrAllFailed with every repository's reason. The git errors
// among them stay in the chain, so a full disk is still disk_full with the
// disk named (BG143-01).
type allFailed struct {
	reasons []string
	errs    []error
}

func (e *allFailed) Error() string {
	return ErrAllFailed.Error() + "：" + strings.Join(e.reasons, "；")
}
func (e *allFailed) Unwrap() []error { return append([]error{ErrAllFailed}, e.errs...) }

// users includes the owner and waiters across both opMu and stateMu, so the
// entry can be removed only after the last operation using this workspace has
// finished. Lock order is strictly opMu -> stateMu; locksMu is always a leaf.
type workspaceLock struct {
	opMu    sync.Mutex
	stateMu sync.Mutex
	users   int
}

// New creates the service, its state directory and the settings file.
func New(opts Options) (*Service, error) {
	if opts.Store == nil {
		return nil, errors.New("checkpoints: 缺少 workspace store")
	}
	s := &Service{
		ws:                opts.Store,
		busy:              opts.Busy,
		agentInfo:         opts.AgentInfo,
		keep:              opts.Keep,
		maxFileSize:       opts.MaxFileSize,
		maxUntrackedBytes: opts.MaxUntrackedBytes,
		maxUntrackedFiles: opts.MaxUntrackedFiles,
		skipSecrets:       true,
		minInterval:       opts.MinInterval,
		gitTimeout:        opts.GitTimeout,
		now:               opts.Now,
		onHealth:          opts.HealthChanged,
		locks:             map[string]*workspaceLock{},
		autoChain:         make(chan autoJob, 64),
		autoDone:          make(chan struct{}),
		lastAuto:          map[string]time.Time{},
		seenAgents:        map[string]string{},
		pending:           map[string]bool{},
	}
	if s.keep <= 0 {
		s.keep = DefaultKeep
	}
	if s.maxFileSize <= 0 {
		s.maxFileSize = DefaultMaxFileSize
	}
	if s.maxUntrackedBytes <= 0 {
		s.maxUntrackedBytes = DefaultMaxUntrackedBytes
	}
	if s.maxUntrackedFiles <= 0 {
		s.maxUntrackedFiles = DefaultMaxUntrackedFiles
	}
	if s.minInterval <= 0 {
		s.minInterval = DefaultMinInterval
	}
	if s.gitTimeout <= 0 {
		s.gitTimeout = 2 * time.Minute
	}
	if s.now == nil {
		s.now = time.Now
	}
	dir, err := s.dir()
	if err != nil {
		return nil, err
	}
	if err := paths.PrivateDir(dir); err != nil {
		return nil, err
	}
	if err := paths.PrivateDir(filepath.Join(dir, "workspaces")); err != nil {
		return nil, err
	}
	tmpDir := filepath.Join(dir, "tmp")
	if err := paths.PrivateDir(tmpDir); err != nil {
		return nil, err
	}
	// A kill -9 during a snapshot leaves its private index here. The pid lock
	// (and this package's single owner) means nothing in this directory is
	// live at startup; stale indexes can be as large as the real Git index.
	if entries, err := os.ReadDir(tmpDir); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "index-") {
				_ = os.Remove(filepath.Join(tmpDir, e.Name()))
			}
		}
	}
	if err := s.loadSettings(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Service) dir() (string, error) {
	root, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "checkpoints"), nil
}

func (s *Service) settingsPath() (string, error) {
	d, err := s.dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "settings.json"), nil
}

func (s *Service) loadSettings() error {
	path, err := s.settingsPath()
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settings = Settings{Keep: s.keep, AutoErrors: map[string]AutoError{}}
	doc, err := settingsKind.Load(path)
	if err != nil {
		return err
	}
	s.warning = doc.Warning
	if doc.Data == nil {
		return nil
	}
	var st Settings
	if err := json.Unmarshal(doc.Data, &st); err != nil {
		s.warning, err = settingsKind.Reject(path, doc, err)
		return err
	}
	if st.Keep <= 0 {
		st.Keep = s.keep
	}
	if st.AutoErrors == nil {
		st.AutoErrors = map[string]AutoError{}
	}
	s.settings = st
	return nil
}

// StartupWarning reports the preserved invalid settings without mutating them.
func (s *Service) StartupWarning() *statefile.Warning {
	if s.warning == nil {
		return nil
	}
	w := *s.warning
	return &w
}

func (s *Service) writeSettingsLocked(st Settings) error {
	path, err := s.settingsPath()
	if err != nil {
		return err
	}
	return settingsKind.Write(path, settingsFile{Version: settingsKind.Current, Settings: st})
}

func (s *Service) saveSettingsLocked() error {
	return s.writeSettingsLocked(s.settings)
}

// The checkpoint files (D68): settings had no version in A2; the
// per-workspace index already had version 1.
var (
	settingsKind = statefile.Register(statefile.Kind{
		Text: statefile.NoText,
		Name: "checkpoints-settings", Class: "checkpoints", Label: "检查点设置",
		Root: statefile.StateRoot, Glob: "checkpoints/settings.json", Current: 1, Legacy: 1,
		Steps: []statefile.Step{{From: 0, Up: statefile.SameShape}},
	})
	indexKind = statefile.Register(statefile.Kind{
		Text: statefile.UserText,
		Name: "checkpoints-index", Class: "checkpoints", Label: "工作区检查点索引",
		Root: statefile.StateRoot, Glob: "checkpoints/workspaces/*.json", Current: stateVersion, Legacy: 1,
		// After a rollback this build keeps appending to a newer loomd's
		// index, its unknown members kept (newer.go, BG21-03).
		Passthrough: true,
	})
)

// settingsFile is the on-disk form; the API shape (Settings) has no version.
type settingsFile struct {
	Version int `json:"version"`
	Settings
}

// Settings returns the current server-side settings.
func (s *Service) Settings() Settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.settings
	st.AutoErrors = map[string]AutoError{}
	for k, v := range s.settings.AutoErrors {
		st.AutoErrors[k] = v
	}
	return st
}

// UpdateSettings changes the automatic switch and retention count, and
// records an answered prompt. Turning the switch on answers the prompt too.
func (s *Service) UpdateSettings(auto *bool, keep *int, hintAnswered bool) (Settings, error) {
	if keep != nil && (*keep < 1 || *keep > 200) {
		return Settings{}, fmt.Errorf("%w：保留数量只能是 1–200", ErrInvalid)
	}
	s.mu.Lock()
	next := s.settings
	if auto != nil {
		next.Auto = *auto
		next.HintAnswered = next.HintAnswered || *auto
	}
	next.HintAnswered = next.HintAnswered || hintAnswered
	if keep != nil {
		next.Keep = *keep
	}
	if err := s.writeSettingsLocked(next); err != nil {
		s.mu.Unlock()
		return Settings{}, err
	}
	s.settings = next
	st := s.settings
	st.AutoErrors = map[string]AutoError{}
	for k, v := range s.settings.AutoErrors {
		st.AutoErrors[k] = v
	}
	s.mu.Unlock()
	s.syncAuto()
	s.healthChanged()
	return st, nil
}

// autoEnabled reports whether automatic creation is on.
func (s *Service) autoEnabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings.Auto
}

// keepLimit is the current retention count.
func (s *Service) keepLimit() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settings.Keep > 0 {
		return s.settings.Keep
	}
	return s.keep
}

// lock serializes create/restore/cleanup for one workspace. Metadata writers
// must take it; the returned function unlocks.
func (s *Service) lock(wsID string) func() {
	s.locksMu.Lock()
	l := s.locks[wsID]
	if l == nil {
		l = &workspaceLock{}
		s.locks[wsID] = l
	}
	l.users++
	s.locksMu.Unlock()
	l.opMu.Lock()
	return func() {
		s.locksMu.Lock()
		l.opMu.Unlock()
		l.users--
		if l.users == 0 {
			delete(s.locks, wsID)
		}
		s.locksMu.Unlock()
	}
}

// lockState serializes only state-file loads/rejects/writes for one workspace
// so List/Get never block behind multi-second git snapshots held under opMu.
func (s *Service) lockState(wsID string) func() {
	s.locksMu.Lock()
	l := s.locks[wsID]
	if l == nil {
		l = &workspaceLock{}
		s.locks[wsID] = l
	}
	l.users++
	s.locksMu.Unlock()
	l.stateMu.Lock()
	return func() {
		s.locksMu.Lock()
		l.stateMu.Unlock()
		l.users--
		if l.users == 0 {
			delete(s.locks, wsID)
		}
		s.locksMu.Unlock()
	}
}

// statePath is one workspace's checkpoint metadata file.
func (s *Service) statePath(wsID string) (string, error) {
	if !validID(wsID) {
		return "", fmt.Errorf("%w：工作区 ID 不合法", ErrInvalid)
	}
	d, err := s.dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "workspaces", wsID+".json"), nil
}

func (s *Service) readState(wsID string) (stateFile, error) {
	path, err := s.statePath(wsID)
	if err != nil {
		return stateFile{}, err
	}
	unlock := s.lockState(wsID)
	defer unlock()
	st := stateFile{Version: indexKind.Current, Checkpoints: []Checkpoint{}}
	doc, err := indexKind.Load(path)
	if err != nil || doc.Data == nil {
		return st, err
	}
	if err := json.Unmarshal(doc.Data, &st); err != nil {
		_, err = indexKind.Reject(path, doc, err)
		return stateFile{Version: indexKind.Current, Checkpoints: []Checkpoint{}}, err
	}
	if st.Checkpoints == nil {
		st.Checkpoints = []Checkpoint{}
	}
	return st, nil
}

func (s *Service) writeState(wsID string, st stateFile) error {
	path, err := s.statePath(wsID)
	if err != nil {
		return err
	}
	unlock := s.lockState(wsID)
	defer unlock()
	if !st.newer() {
		st.Version = indexKind.Current
	}
	return indexKind.Write(path, st)
}

// List returns one workspace's checkpoints newest first.
func (s *Service) List(wsID string) ([]Checkpoint, error) {
	if _, err := s.ws.Get(wsID); err != nil {
		return nil, err
	}
	st, err := s.readState(wsID)
	if err != nil {
		return nil, err
	}
	return st.Checkpoints, nil
}

// Get returns one checkpoint.
func (s *Service) Get(wsID, id string) (Checkpoint, error) {
	list, err := s.List(wsID)
	if err != nil {
		return Checkpoint{}, err
	}
	for _, cp := range list {
		if cp.ID == id {
			return cp, nil
		}
	}
	return Checkpoint{}, ErrNotFound
}

func newID(now time.Time) string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return now.UTC().Format("20060102T150405.000000000Z") + "-" + hex.EncodeToString(b)
}

// validID accepts the ids this package generates for ref path components and
// rejects anything that could escape the ref namespace or the state dir.
func validID(id string) bool {
	if id == "" || len(id) > 100 || strings.Contains(id, "..") {
		return false
	}
	if id[0] == '.' || id[0] == '-' || id[0] == '/' {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return !strings.HasSuffix(id, ".lock")
}

// repoTarget is one repository selected by the workspace's watched roots.
type repoTarget struct {
	Root string // the workspace root path spelling
	Path string // real repository top level
	Name string
	Skip string // a watched root that could not be resolved (missing/unreadable)
}

// watchedRepos resolves the workspace's watched roots (focus, else the
// Project's explicitly added directories) to distinct Git repositories. It
// never scans a directory's children.
func (s *Service) watchedRepos(w workspace.Workspace) []repoTarget {
	paths := append([]string{}, w.Focus...)
	if len(paths) == 0 {
		if p, err := s.ws.GetProject(w.ProjectID); err == nil {
			for _, r := range p.Roots {
				paths = append(paths, r.Path)
			}
		}
	}
	seen := map[string]bool{}
	out := []repoTarget{}
	for _, p := range paths {
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			// A root the user deleted or made unreadable must be visible in
			// the checkpoint result; silently dropping it made a partial
			// snapshot look complete.
			out = append(out, repoTarget{Root: p, Path: p, Name: filepath.Base(p), Skip: "项目根目录不可用：" + err.Error()})
			continue
		}
		top := gitx.WorkTreeOf(real)
		if top != "" {
			dotgit := filepath.Join(top, ".git")
			if real == dotgit || strings.HasPrefix(real, dotgit+string(filepath.Separator)) {
				top = ""
			}
		}
		if top == "" {
			top = gitx.Toplevel(real)
		}
		if top == "" {
			continue // not a Git checkout: not a repository to snapshot
		}
		topReal, err := filepath.EvalSymlinks(top)
		if err != nil {
			out = append(out, repoTarget{Root: p, Path: top, Name: filepath.Base(top), Skip: "仓库路径不可用：" + err.Error()})
			continue
		}
		if seen[topReal] {
			continue
		}
		seen[topReal] = true
		out = append(out, repoTarget{Root: p, Path: topReal, Name: filepath.Base(topReal)})
	}
	return out
}

// CreateResult is the answer of one create call. Unchanged is true when the
// workspace's snapshots are identical to the previous checkpoint, in which
// case Checkpoint is that previous record and no new refs were written.
type CreateResult struct {
	Checkpoint Checkpoint `json:"checkpoint"`
	Unchanged  bool       `json:"unchanged"`
}

// afterCreateGet lets tests interleave a workspace delete between Create's
// first read and the read under the workspace lock.
var afterCreateGet = func(string) {}

func validateNote(note string) error {
	if utf8.RuneCountInString(note) > MaxNoteLength {
		return fmt.Errorf("%w：备注不能超过 %d 个字符", ErrInvalid, MaxNoteLength)
	}
	return nil
}

// UpdateNote changes metadata only, under the same lock as creation and cleanup.
func (s *Service) UpdateNote(wsID, id, note string) (Checkpoint, error) {
	if err := validateNote(note); err != nil {
		return Checkpoint{}, err
	}
	unlock := s.lock(wsID)
	defer unlock()
	if _, err := s.ws.Get(wsID); err != nil {
		return Checkpoint{}, err
	}
	st, err := s.readState(wsID)
	if err != nil {
		return Checkpoint{}, err
	}
	for i := range st.Checkpoints {
		if st.Checkpoints[i].ID == id {
			st.Checkpoints[i].Note = note
			if err := s.writeState(wsID, st); err != nil {
				return Checkpoint{}, err
			}
			return st.Checkpoints[i], nil
		}
	}
	return Checkpoint{}, ErrNotFound
}

// SetPinned pins or unpins one checkpoint (metadata only, under the
// workspace lock like UpdateNote).
func (s *Service) SetPinned(wsID, id string, pinned bool) (Checkpoint, error) {
	unlock := s.lock(wsID)
	defer unlock()
	if _, err := s.ws.Get(wsID); err != nil {
		return Checkpoint{}, err
	}
	st, err := s.readState(wsID)
	if err != nil {
		return Checkpoint{}, err
	}
	for i := range st.Checkpoints {
		if st.Checkpoints[i].ID == id {
			st.Checkpoints[i].Pinned = pinned
			if err := s.writeState(wsID, st); err != nil {
				return Checkpoint{}, err
			}
			return st.Checkpoints[i], nil
		}
	}
	return Checkpoint{}, ErrNotFound
}

// Origin is the Agent behind an automatic checkpoint (zero for the others).
type Origin struct {
	Run string
	AgentInfo
}

// Create snapshots every watched repository and records one checkpoint.
func (s *Service) Create(wsID, trigger, note, restoreOf string) (CreateResult, error) {
	return s.CreateFor(wsID, trigger, note, restoreOf, Origin{})
}

// rlockGC acquires read locks on globalGCMu then s.gcMu in the documented lock
// order (globalGCMu -> Service.gcMu -> opMu -> stateMu) so concurrent GCPrune
// or RemovePath cannot delete unreferenced in-flight trees, commits, or blobs.
func (s *Service) rlockGC() func() {
	globalGCMu.RLock()
	s.gcMu.RLock()
	return func() {
		s.gcMu.RUnlock()
		globalGCMu.RUnlock()
	}
}

// CreateFor is Create with the Agent that triggered an automatic checkpoint.
func (s *Service) CreateFor(wsID, trigger, note, restoreOf string, origin Origin) (CreateResult, error) {
	if err := validateNote(note); err != nil {
		return CreateResult{}, err
	}
	switch trigger {
	case TriggerManual, TriggerAuto, TriggerRestore:
	default:
		return CreateResult{}, fmt.Errorf("%w：未知的触发方式 %q", ErrInvalid, trigger)
	}
	if _, err := s.ws.Get(wsID); err != nil {
		return CreateResult{}, err
	}
	afterCreateGet(wsID)
	unlockGC := s.rlockGC()
	defer unlockGC()
	unlock := s.lock(wsID)
	defer unlock()
	// BackupData takes the same lock. Re-read after acquiring it so a
	// delete that completed while this call waited is not resurrected: the
	// first read only gives a fast error for an already-missing workspace.
	w, err := s.ws.Get(wsID)
	if err != nil {
		return CreateResult{}, err
	}
	return s.createLocked(w, trigger, note, restoreOf, origin)
}

func (s *Service) createLocked(w workspace.Workspace, trigger, note, restoreOf string, origin Origin) (CreateResult, error) {
	targets := s.watchedRepos(w)
	if len(targets) == 0 {
		return CreateResult{}, ErrNoRepos
	}
	st, err := s.readState(w.ID)
	if err != nil {
		return CreateResult{}, err
	}
	now := s.now().UTC()
	cp := Checkpoint{ID: newID(now), Created: now, Trigger: trigger, Note: note, RestoreOf: restoreOf, Repos: []Repo{}, Skipped: []Skipped{},
		Run: origin.Run, Agent: origin.Title, CLI: origin.CLI, Turn: origin.Turn, Prompt: promptSummary(origin.Prompt)}
	var reasons []string
	var repoErrs []error // the git failures among reasons
	// Snapshot every repository first (in parallel across up to maxRepoWorkers
	// workers). The dedupe decision below must happen before any commit, ref, or
	// added-bytes work: docs/api.md promises that an identical tree returns the
	// previous checkpoint without adding a record or a reference.
	type snapRes struct {
		snap   snapshot
		millis int64
		err    error
	}
	snapResults := make([]snapRes, len(targets))
	runRepoWorkers(context.Background(), len(targets), func(i int) {
		t := targets[i]
		if t.Skip != "" {
			return
		}
		started := time.Now()
		snap, err := s.snapshot(context.Background(), t.Path, false)
		snapResults[i] = snapRes{snap: snap, millis: time.Since(started).Milliseconds(), err: err}
	})
	pending := make([]snapshot, 0, len(targets))
	for i, t := range targets {
		if t.Skip != "" {
			cp.Skipped = append(cp.Skipped, Skipped{Root: t.Root, Path: t.Path, Name: t.Name, Reason: t.Skip})
			reasons = append(reasons, fmt.Sprintf("%s：%s", t.Name, t.Skip))
			continue
		}
		res := snapResults[i]
		if res.err != nil {
			var busy *busyError
			if errors.As(res.err, &busy) {
				cp.Skipped = append(cp.Skipped, Skipped{Root: t.Root, Path: t.Path, Name: t.Name, Reason: busy.Reason})
				reasons = append(reasons, fmt.Sprintf("%s：%s", t.Name, busy.Reason))
				continue
			}
			cp.Skipped = append(cp.Skipped, Skipped{Root: t.Root, Path: t.Path, Name: t.Name, Reason: res.err.Error()})
			reasons = append(reasons, fmt.Sprintf("%s：%v", t.Name, res.err))
			repoErrs = append(repoErrs, res.err)
			continue
		}
		snap := res.snap
		pending = append(pending, snap)
		cp.Repos = append(cp.Repos, Repo{Root: t.Root, Path: t.Path, Name: t.Name, CommonDir: snap.CommonDir, Head: snap.Head, Branch: snap.Branch,
			Tree: snap.Tree, Index: snap.Index, Files: snap.Files, SkippedFiles: snap.Oversize, SkippedDirs: snap.SkippedDirs,
			SkippedSecrets: snap.Secrets, Untracked: capList(snap.Untracked, MaxUntrackedList), UntrackedCount: len(snap.Untracked),
			Millis: res.millis})
		cp.Files += snap.Files
	}
	if len(cp.Repos) == 0 {
		if len(cp.Skipped) > 0 {
			return CreateResult{}, &allFailed{reasons: reasons, errs: repoErrs}
		}
		return CreateResult{}, ErrNoRepos
	}
	// Same trees as the previous checkpoint: do not record a duplicate and do
	// not create any commit or ref. A manual checkpoint with a note, after a
	// non-manual one, or an automatic one for another Agent run is still
	// recorded: what it says (the note, whose start it marks) is new.
	if prev := previousFor(st, cp); prev != nil && reuses(*prev, cp) {
		if cp.Trigger == TriggerRestore && cp.RestoreOf != "" && !prev.isPreRestore() {
			// Persist the undo relationship before Restore changes the work tree.
			prev.RestoreOf = cp.RestoreOf
			st.Checkpoints[0] = *prev
			if err := s.writeState(w.ID, st); err != nil {
				return CreateResult{}, err
			}
		}
		return CreateResult{Checkpoint: *prev, Unchanged: true}, nil
	}
	prevTrees := map[string]string{}
	for _, oldCP := range st.Checkpoints {
		for _, r := range oldCP.Repos {
			if _, ok := prevTrees[r.Path]; !ok && r.Tree != "" {
				prevTrees[r.Path] = r.Tree
			}
		}
	}
	type commitRes struct {
		commit string
		added  int64
		err    error
	}
	commitResults := make([]commitRes, len(cp.Repos))
	runRepoWorkers(context.Background(), len(cp.Repos), func(i int) {
		repo := cp.Repos[i]
		snap := pending[i]
		commit, err := s.commit(context.Background(), repo.Path, snap.Tree, snap.Head, snap.Index, w.ID, cp.ID)
		if err != nil {
			commitResults[i] = commitRes{err: err}
			return
		}
		base := prevTrees[repo.Path]
		if base == "" {
			base = snap.Head
		}
		added := s.addedBlobBytes(context.Background(), repo.Path, base, snap.Tree)
		commitResults[i] = commitRes{commit: commit, added: added}
	})
	committed := make([]Repo, 0, len(cp.Repos))
	committedFiles := 0
	sharing := map[string]int{} // refs per shared git directory
	for i, repo := range cp.Repos {
		cr := commitResults[i]
		if cr.err != nil {
			cp.Skipped = append(cp.Skipped, Skipped{Root: repo.Root, Path: repo.Path, Name: repo.Name, Reason: cr.err.Error()})
			reasons = append(reasons, fmt.Sprintf("%s：%v", repo.Name, cr.err))
			repoErrs = append(repoErrs, cr.err)
			continue
		}
		ref := refName(w.ID, cp.ID)
		store := repo.CommonDir
		if store == "" {
			store = repo.Path
		}
		if n := sharing[store]; n > 0 {
			ref = fmt.Sprintf("%s.%d", ref, n+1)
		}
		sharing[store]++
		if err := s.updateRef(context.Background(), repo.Path, ref, cr.commit); err != nil {
			cp.Skipped = append(cp.Skipped, Skipped{Root: repo.Root, Path: repo.Path, Name: repo.Name, Reason: err.Error()})
			reasons = append(reasons, fmt.Sprintf("%s：%v", repo.Name, err))
			repoErrs = append(repoErrs, err)
			continue
		}
		repo.Commit = cr.commit
		repo.AddedBytes = cr.added
		if ref != refName(w.ID, cp.ID) {
			repo.Ref = ref
		}
		committed = append(committed, repo)
		committedFiles += repo.Files
	}
	cp.Repos = committed
	cp.Files = committedFiles
	if len(cp.Repos) == 0 {
		if len(cp.Skipped) > 0 {
			return CreateResult{}, &allFailed{reasons: reasons, errs: repoErrs}
		}
		return CreateResult{}, ErrNoRepos
	}
	cp.Repos = sortedRepos(cp.Repos)
	s.deltas(context.Background(), st, &cp)
	st.Checkpoints = append([]Checkpoint{cp}, st.Checkpoints...)
	protectID := ""
	if cp.Trigger == TriggerRestore {
		protectID = cp.RestoreOf
	}
	drop, sweep := pruneState(&st, s.keepLimit(), false, nil, protectID)
	if err := s.writeState(w.ID, st); err != nil {
		for _, r := range cp.Repos {
			if dir := refDir(r); dir != "" {
				_ = s.deleteRef(context.Background(), dir, repoRef(w.ID, cp.ID, r))
			}
		}
		return CreateResult{}, err
	}
	if sweep {
		if err := s.deletePrunedRefs(w.ID, st, drop, false); err != nil {
			// The new checkpoint and its metadata are already written; an over-limit
			// old ref may remain until the next create retries the same cleanup.
			log.Printf("checkpoints: 清理旧检查点引用失败：%v", err)
		}
	}
	return CreateResult{Checkpoint: cp}, nil
}

// repoRef is the ref that holds r's commit in checkpoint cpID.
func repoRef(wsID, cpID string, r Repo) string {
	if r.Ref != "" {
		return r.Ref
	}
	return refName(wsID, cpID)
}

// reuses reports whether a new checkpoint with prev's content returns prev.
func reuses(prev, cp Checkpoint) bool {
	switch cp.Trigger {
	case TriggerManual:
		return prev.Trigger == TriggerManual && cp.Note == ""
	case TriggerAuto:
		return prev.Run == cp.Run
	}
	return true
}

// maxRepoWorkers bounds concurrent git walks across repositories in one call.
const maxRepoWorkers = 4

// runRepoWorkers runs fn(0..n-1) inline when n <= 1 or across up to
// maxRepoWorkers goroutines otherwise, stopping early when ctx ends.
func runRepoWorkers(ctx context.Context, n int, fn func(i int)) {
	if n <= 0 {
		return
	}
	if n == 1 {
		if ctx.Err() == nil {
			fn(0)
		}
		return
	}
	workers := min(n, maxRepoWorkers)
	var next atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				if ctx.Err() != nil {
					return
				}
				i := int(next.Add(1) - 1)
				if i >= n {
					return
				}
				fn(i)
			}
		}()
	}
	wg.Wait()
}

// deltas fills cp's per-repository and total changes against the newest
// recorded checkpoint: what the user sees as 「相对上一个检查点 +a ~m -d」.
// A repository the previous checkpoint did not record gets no delta; a
// failed diff leaves it out too (the counts are informational).
func (s *Service) deltas(ctx context.Context, st stateFile, cp *Checkpoint) {
	if len(st.Checkpoints) == 0 {
		return
	}
	prev := map[string]string{}
	for _, r := range st.Checkpoints[0].Repos {
		prev[r.Path] = r.Tree
	}
	type deltaJob struct {
		repoIdx int
		path    string
		oldTree string
		newTree string
	}
	type deltaRes struct {
		delta Delta
		ok    bool
	}
	results := make([]deltaRes, len(cp.Repos))
	var jobs []deltaJob
	for i := range cp.Repos {
		r := &cp.Repos[i]
		old, ok := prev[r.Path]
		if !ok {
			continue
		}
		if old == r.Tree {
			results[i] = deltaRes{ok: true}
			continue
		}
		jobs = append(jobs, deltaJob{repoIdx: i, path: r.Path, oldTree: old, newTree: r.Tree})
	}
	runRepoWorkers(ctx, len(jobs), func(j int) {
		job := jobs[j]
		d, err := s.treeDelta(ctx, job.path, job.oldTree, job.newTree)
		if err != nil {
			return
		}
		results[job.repoIdx] = deltaRes{delta: d, ok: true}
	})
	for i, res := range results {
		if !res.ok {
			continue
		}
		d := res.delta
		cp.Repos[i].Delta = &d
		if cp.Delta == nil {
			cp.Delta = &Delta{}
		}
		cp.Delta.add(&d)
	}
}

// promptSummary is the first line-ish 80 runes of a prompt, on one line.
func promptSummary(p string) string {
	p = strings.Join(strings.Fields(p), " ")
	if utf8.RuneCountInString(p) <= 80 {
		return p
	}
	r := []rune(p)
	return string(r[:79]) + "…"
}

// previousFor returns the newest checkpoint when cp has exactly the same
// repositories, trees, staged trees and left-out paths, and no repository
// was skipped. The staged tree matters: a restore's pre-checkpoint must
// record the index it is about to reset. The left-out paths matter because a
// newly skipped directory must be visible on its own record.
func previousFor(st stateFile, cp Checkpoint) *Checkpoint {
	if len(cp.Skipped) != 0 || len(st.Checkpoints) == 0 {
		return nil
	}
	prev := st.Checkpoints[0]
	if len(prev.Repos) != len(cp.Repos) {
		return nil
	}
	byPath := map[string]Repo{}
	for _, r := range prev.Repos {
		byPath[r.Path] = r
	}
	for _, r := range cp.Repos {
		old, ok := byPath[r.Path]
		if !ok || old.Tree != r.Tree || old.Index != r.Index || !sameLeftOut(old, r) {
			return nil
		}
	}
	return &prev
}

func capList(list []string, n int) []string {
	if len(list) > n {
		return list[:n]
	}
	return list
}

func sameLeftOut(a, b Repo) bool {
	if len(a.SkippedFiles) != len(b.SkippedFiles) || len(a.SkippedDirs) != len(b.SkippedDirs) || strings.Join(a.SkippedSecrets, "\x00") != strings.Join(b.SkippedSecrets, "\x00") {
		return false
	}
	for i := range a.SkippedFiles {
		if a.SkippedFiles[i] != b.SkippedFiles[i] {
			return false
		}
	}
	for i := range a.SkippedDirs {
		if a.SkippedDirs[i].Dir != b.SkippedDirs[i].Dir || a.SkippedDirs[i].Loose != b.SkippedDirs[i].Loose {
			return false
		}
	}
	return true
}

func sortedRepos(repos []Repo) []Repo {
	out := append([]Repo{}, repos...)
	sort.Slice(out, func(i, j int) bool { return out[i].Root < out[j].Root })
	return out
}

// pruneLocked enforces the retention count and deletes the refs of removed
// checkpoints. st is updated in memory.
func (s *Service) pruneLocked(wsID string, st *stateFile) error {
	return s.pruneKeep(wsID, st, s.keepLimit(), false, nil)
}

// pruneSelect splits st's checkpoints (newest first) into the newest keep of
// each kind and the rest. explicit is the user's 「清理旧检查点」: it never
// selects a pre-restore checkpoint (the way to undo a restore), which then
// does not count against the automatic quota either. A pinned checkpoint is
// never selected and takes no slot; a newer file selects nothing. protectID
// (used when creating a pre-restore checkpoint) is also retained even if it
// would otherwise exceed keep, so Restore never deletes its own target.
func pruneSelect(st stateFile, keep int, explicit bool, protectID string) (retained, drop []Checkpoint) {
	if st.newer() {
		return st.Checkpoints, nil
	}
	manual, automatic := 0, 0
	for _, cp := range st.Checkpoints {
		n := &automatic
		switch {
		case cp.Pinned:
			retained = append(retained, cp)
			continue
		case explicit && cp.isPreRestore():
			retained = append(retained, cp)
			continue
		case cp.Trigger == TriggerManual:
			n = &manual
		}
		*n++
		if *n <= keep || (protectID != "" && cp.ID == protectID) {
			retained = append(retained, cp)
		} else {
			drop = append(drop, cp)
		}
	}
	return retained, drop
}

// pruneState selects over-limit checkpoints and updates st.Checkpoints in
// memory without deleting any Git refs. Callers must persist st before calling
// deletePrunedRefs so a failed metadata write never orphans retained records.
func pruneState(st *stateFile, keep int, explicit bool, confirmed map[string]bool, protectID string) (drop []Checkpoint, sweep bool) {
	if st.newer() {
		return nil, false // nor its refs: the newer loomd's naming is not known here
	}
	// Manual and automatic/restore checkpoints have independent quotas.
	retainedCP, drop := pruneSelect(*st, keep, explicit, protectID)
	if confirmed != nil {
		var kept []Checkpoint
		dropped := drop[:0]
		for _, cp := range drop {
			if confirmed[cp.ID] {
				dropped = append(dropped, cp)
			}
		}
		drop = dropped
		gone := map[string]bool{}
		for _, cp := range drop {
			gone[cp.ID] = true
		}
		for _, cp := range st.Checkpoints {
			if !gone[cp.ID] {
				kept = append(kept, cp)
			}
		}
		retainedCP = kept
	}
	if len(drop) == 0 && !explicit {
		return nil, false
	}
	if retainedCP == nil {
		retainedCP = []Checkpoint{}
	}
	st.Checkpoints = retainedCP
	return drop, true
}

// deletePrunedRefs deletes the Git refs of dropped checkpoints plus any refs
// that metadata no longer lists (and compare refs when dropCompare is true).
func (s *Service) deletePrunedRefs(wsID string, st stateFile, drop []Checkpoint, dropCompare bool) error {
	retained := map[string]bool{}
	for _, cp := range st.Checkpoints {
		for _, r := range cp.Repos {
			retained[repoRef(wsID, cp.ID, r)] = true
		}
	}
	type refDirKey struct {
		commonDir string
		path      string
	}
	dirCache := map[refDirKey]string{}
	resolveDir := func(r Repo) string {
		k := refDirKey{commonDir: r.CommonDir, path: r.Path}
		if d, ok := dirCache[k]; ok {
			return d
		}
		d := refDir(r)
		dirCache[k] = d
		return d
	}
	type dirBatch struct {
		dir       string
		name      string
		refs      []string
		seen      map[string]bool
		repoNames map[string]string
	}
	var batches []*dirBatch
	byDir := map[string]*dirBatch{}
	addRef := func(dir, repoName, ref string) {
		b := byDir[dir]
		if b == nil {
			b = &dirBatch{dir: dir, name: repoName, seen: map[string]bool{}, repoNames: map[string]string{}}
			byDir[dir] = b
			batches = append(batches, b)
		}
		if !b.seen[ref] {
			b.seen[ref] = true
			b.refs = append(b.refs, ref)
			b.repoNames[ref] = repoName
		}
	}
	for _, cp := range drop {
		for _, r := range cp.Repos {
			dir := resolveDir(r)
			if dir == "" {
				continue
			}
			addRef(dir, r.Name, repoRef(wsID, cp.ID, r))
		}
	}
	// Remove refs that metadata already forgot (for example after a crash
	// between ref creation and the metadata write).
	listed := map[string]bool{}
	comparePrefix := refPrefix(wsID) + "compare/"
	for _, r := range latestRepos(st, drop) {
		dir := resolveDir(r)
		if dir == "" || listed[dir] {
			continue
		}
		listed[dir] = true
		names, err := s.listRefs(context.Background(), dir, wsID)
		if err != nil {
			continue
		}
		for _, name := range names {
			if strings.HasPrefix(name, comparePrefix) && !dropCompare {
				continue
			}
			if retained[name] {
				continue
			}
			addRef(dir, r.Name, name)
		}
	}
	var errs []string
	for _, b := range batches {
		for _, de := range s.deleteRefs(context.Background(), b.dir, b.refs) {
			name := b.repoNames[de.ref]
			if name == "" {
				name = b.name
			}
			errs = append(errs, fmt.Sprintf("%s：%v", name, de.err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w：%s", ErrBusy, strings.Join(errs, "；"))
	}
	return nil
}

// pruneKeep keeps the newest keep checkpoints of each kind (0 keeps none).
// explicit is the user's cleanup: pre-restore checkpoints are kept, the
// compare ref is removed (the next comparison recreates it), and only the
// checkpoints in confirmed are deleted (nil: no restriction, for the
// automatic retention limit).
func (s *Service) pruneKeep(wsID string, st *stateFile, keep int, explicit bool, confirmed map[string]bool) error {
	drop, sweep := pruneState(st, keep, explicit, confirmed, "")
	if !sweep {
		return nil
	}
	return s.deletePrunedRefs(wsID, *st, drop, explicit)
}

// latestRepos collects the repository paths of retained and dropped records,
// so orphan refs in every repository ever snapshotted are reachable.
func latestRepos(st stateFile, drop []Checkpoint) []Repo {
	seen := map[string]bool{}
	var out []Repo
	add := func(repos []Repo) {
		for _, r := range repos {
			if !seen[r.Path] {
				seen[r.Path] = true
				out = append(out, r)
			}
		}
	}
	for _, cp := range st.Checkpoints {
		add(cp.Repos)
	}
	for _, cp := range drop {
		add(cp.Repos)
	}
	return out
}

// CleanupWorkspace removes every checkpoint ref and the metadata of a deleted
// workspace. When a repository is unreachable or a ref cannot be deleted, the
// metadata is kept as the record of what is left and the error is returned;
// the caller logs it (the workspace deletion is not undone) and
// SweepDeletedWorkspaces retries at the next start.
func (s *Service) CleanupWorkspace(wsID string) error {
	unlock := s.lock(wsID)
	defer unlock()
	defer s.forgetRuntime(wsID)
	st, err := s.readState(wsID)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var errs []string
	seen := map[string]bool{}
	for _, r := range latestRepos(st, nil) {
		// The shared git directory: a removed linked worktree's refs live in
		// its main repository and must still be deleted.
		dir := refDir(r)
		if dir == "" {
			errs = append(errs, fmt.Sprintf("%s：仓库目录不可用（%s）", r.Name, r.Path))
			continue
		}
		if seen[dir] {
			continue
		}
		seen[dir] = true
		names, err := s.listRefs(context.Background(), dir, wsID)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s：%v", r.Name, err))
			continue
		}
		for _, de := range s.deleteRefs(context.Background(), dir, names) {
			errs = append(errs, fmt.Sprintf("%s：%v", r.Name, de.err))
		}
	}
	if path, perr := s.statePath(wsID); perr == nil && len(errs) == 0 {
		unlockState := s.lockState(wsID)
		err := os.Remove(path)
		unlockState()
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "；"))
	}
	return nil
}

// Usage is the disk cost of one workspace's checkpoint refs.
type Usage struct {
	// Bytes is the on-disk size of the objects only these refs keep alive
	// (`git rev-list --objects --disk-usage`, excluding everything reachable
	// from the repository's other refs, HEAD included). Deleting the refs
	// frees it at the repository's next `git gc`.
	Bytes int64       `json:"bytes"`
	Refs  int         `json:"refs"`
	Repos []RepoUsage `json:"repos"`
}

// RepoUsage is Usage for one shared git directory.
type RepoUsage struct {
	Name  string `json:"name"`
	Dir   string `json:"dir"`
	Bytes int64  `json:"bytes"`
	Refs  int    `json:"refs"`
	Error string `json:"error,omitempty"`
}

// exclusiveSize is the on-disk size of the objects reachable from want but
// not from keep or any ref outside refs/argo/checkpoints/ (HEAD included).
// Plain `--objects` only excludes the trees of negative commits that are
// ancestors of a wanted one; a kept sibling checkpoint or a branch the
// Agent committed to would be counted as freed. --objects-edge-aggressive
// marks the tree of every negative tip (git 2.39: a 200 KB blob shared with
// a sibling went from 200287 to 204 bytes). The edge lines it prints come
// first; the size is the last line.
func (s *Service) exclusiveSize(ctx context.Context, dir string, want, keep []string) (int64, error) {
	args := append([]string{"rev-list", "--objects-edge-aggressive", "--disk-usage"}, want...)
	args = append(args, "--not")
	args = append(args, keep...)
	args = append(args, "--exclude=refs/argo/checkpoints/*", "--all")
	out, err := s.refGit(ctx, dir, args...)
	if err != nil {
		return 0, err
	}
	lines := strings.Fields(strings.TrimSpace(string(out)))
	if len(lines) == 0 {
		return 0, fmt.Errorf("git rev-list --disk-usage 没有输出")
	}
	return strconv.ParseInt(lines[len(lines)-1], 10, 64)
}

// Usage measures one workspace's checkpoint refs in every repository its
// records name. The metadata is read under the workspace lock; the git
// walks run after it is released, so a slow measurement does not hold up a
// snapshot.
func (s *Service) Usage(wsID string) (Usage, error) {
	return s.UsageContext(context.Background(), wsID)
}

// UsageContext is Usage with a caller-provided context.
func (s *Service) UsageContext(ctx context.Context, wsID string) (Usage, error) {
	return s.usage(ctx, wsID)
}

func (s *Service) usage(ctx context.Context, wsID string) (Usage, error) {
	if err := ctx.Err(); err != nil {
		return Usage{}, err
	}
	if _, err := s.ws.Get(wsID); err != nil {
		return Usage{}, err
	}
	st, err := s.readState(wsID)
	if err != nil {
		return Usage{}, err
	}
	if err := ctx.Err(); err != nil {
		return Usage{}, err
	}
	type dirTarget struct {
		name string
		dir  string
	}
	var targets []dirTarget
	seen := map[string]bool{}
	for _, r := range latestRepos(st, nil) {
		dir := refDir(r)
		if dir == "" || seen[dir] {
			continue
		}
		seen[dir] = true
		targets = append(targets, dirTarget{name: r.Name, dir: dir})
	}
	results := make([]RepoUsage, len(targets))
	globArg := "--glob=" + refPrefix(wsID) + "*"
	runRepoWorkers(ctx, len(targets), func(i int) {
		t := targets[i]
		ru := RepoUsage{Name: t.name, Dir: t.dir}
		names, err := s.listRefs(ctx, t.dir, wsID)
		if err != nil {
			ru.Error = err.Error()
			results[i] = ru
			return
		}
		ru.Refs = len(names)
		if len(names) > 0 {
			n, err := s.exclusiveSize(ctx, t.dir, []string{globArg}, nil)
			if err != nil {
				ru.Error = err.Error()
			} else {
				ru.Bytes = n
			}
		}
		results[i] = ru
	})
	if err := ctx.Err(); err != nil {
		return Usage{}, err
	}
	u := Usage{Repos: make([]RepoUsage, 0, len(results))}
	for _, ru := range results {
		u.Bytes += ru.Bytes
		u.Refs += ru.Refs
		u.Repos = append(u.Repos, ru)
	}
	return u, nil
}

// PruneItem is one checkpoint a cleanup would delete.
type PruneItem struct {
	ID      string    `json:"id"`
	Created time.Time `json:"created"`
	Trigger string    `json:"trigger"`
	Note    string    `json:"note,omitempty"`
	Agent   string    `json:"agent,omitempty"`
}

// PrunePlan is what 「清理旧检查点」 with keep would delete. Nothing changed.
type PrunePlan struct {
	Keep   int         `json:"keep"`
	Remove []PruneItem `json:"remove"`
	// RestoreKept counts the pre-restore checkpoints a cleanup never deletes;
	// PinnedKept the pinned ones, kept whatever their kind.
	RestoreKept int `json:"restoreKept"`
	PinnedKept  int `json:"pinnedKept"`
	// OtherRefs are refs without a record plus the compare ref; they are
	// deleted too.
	OtherRefs int `json:"otherRefs"`
	// Bytes is the size of the objects only the deleted refs keep alive,
	// freed at the repositories' next `git gc`.
	Bytes int64 `json:"bytes"`
}

// PlanPrune previews a cleanup that keeps the newest keep checkpoints of
// each kind. Like Usage, the git walks run after the lock is released.
func (s *Service) PlanPrune(wsID string, keep int) (PrunePlan, error) {
	return s.PlanPruneContext(context.Background(), wsID, keep)
}

// PlanPruneContext is PlanPrune with a caller-provided context.
func (s *Service) PlanPruneContext(ctx context.Context, wsID string, keep int) (PrunePlan, error) {
	if err := ctx.Err(); err != nil {
		return PrunePlan{}, err
	}
	if keep < 0 || keep > 200 {
		return PrunePlan{}, fmt.Errorf("%w：保留数量只能是 0–200", ErrInvalid)
	}
	if _, err := s.ws.Get(wsID); err != nil {
		return PrunePlan{}, err
	}
	st, err := s.readState(wsID)
	if err != nil {
		return PrunePlan{}, err
	}
	if err := ctx.Err(); err != nil {
		return PrunePlan{}, err
	}
	retained, drop := pruneSelect(st, keep, true, "")
	p := PrunePlan{Keep: keep, Remove: []PruneItem{}}
	for _, cp := range drop {
		p.Remove = append(p.Remove, PruneItem{ID: cp.ID, Created: cp.Created, Trigger: cp.Trigger, Note: cp.Note, Agent: cp.Agent})
	}
	for _, cp := range retained {
		switch {
		case cp.Pinned:
			p.PinnedKept++
		case cp.isPreRestore():
			p.RestoreKept++
		}
	}
	keptRefs, dropRefs := map[string]bool{}, map[string]bool{}
	for _, cp := range retained {
		for _, r := range cp.Repos {
			keptRefs[repoRef(wsID, cp.ID, r)] = true
		}
	}
	for _, cp := range drop {
		for _, r := range cp.Repos {
			dropRefs[repoRef(wsID, cp.ID, r)] = true
		}
	}
	var dirs []string
	seen := map[string]bool{}
	for _, r := range latestRepos(st, nil) {
		dir := refDir(r)
		if dir == "" || seen[dir] {
			continue
		}
		seen[dir] = true
		dirs = append(dirs, dir)
	}
	type dirRes struct {
		otherRefs int
		bytes     int64
	}
	results := make([]dirRes, len(dirs))
	runRepoWorkers(ctx, len(dirs), func(i int) {
		dir := dirs[i]
		names, err := s.listRefs(ctx, dir, wsID)
		if err != nil {
			return
		}
		var del, kept []string
		var other int
		for _, name := range names {
			switch {
			case keptRefs[name]:
				kept = append(kept, name)
			case dropRefs[name]:
				del = append(del, name)
			default:
				del = append(del, name)
				other++
			}
		}
		results[i].otherRefs = other
		if len(del) == 0 {
			return
		}
		if n, err := s.exclusiveSize(ctx, dir, del, kept); err == nil {
			results[i].bytes = n
		}
	})
	if err := ctx.Err(); err != nil {
		return PrunePlan{}, err
	}
	for _, r := range results {
		p.OtherRefs += r.otherRefs
		p.Bytes += r.bytes
	}
	return p, nil
}

// Prune is the explicit 「清理旧检查点」: of the checkpoints PlanPrune(keep)
// selects, it deletes those in ids (the list the user confirmed) with their
// refs, plus the compare ref and refs no record names. Pre-restore and
// pinned checkpoints are kept. keep 0 deletes the remaining manual and
// automatic checkpoints and needs all (the second confirmation). It returns
// what is left.
func (s *Service) Prune(wsID string, keep int, ids []string, all bool) ([]Checkpoint, error) {
	if keep < 0 || keep > 200 {
		return nil, fmt.Errorf("%w：保留数量只能是 0–200", ErrInvalid)
	}
	if keep == 0 && !all {
		return nil, fmt.Errorf("%w：保留 0 个会删除全部手动和自动检查点，需要再次确认", ErrInvalid)
	}
	if ids == nil {
		return nil, fmt.Errorf("%w：清理需要附上确认过的检查点清单", ErrInvalid)
	}
	if _, err := s.ws.Get(wsID); err != nil {
		return nil, err
	}
	confirmed := map[string]bool{}
	for _, id := range ids {
		confirmed[id] = true
	}
	unlock := s.lock(wsID)
	defer unlock()
	st, err := s.readState(wsID)
	if err != nil {
		return nil, err
	}
	drop, sweep := pruneState(&st, keep, true, confirmed, "")
	if err := s.writeState(wsID, st); err != nil {
		return nil, err
	}
	var pruneErr error
	if sweep {
		pruneErr = s.deletePrunedRefs(wsID, st, drop, true)
	}
	return st.Checkpoints, pruneErr
}

// SweepDeletedWorkspaces finishes the cleanup of workspaces that no longer
// exist but still have a checkpoint record: CleanupWorkspace keeps the record
// when a ref could not be deleted (repository unreachable, git refusing), so
// the record is the evidence of which refs this loomd left behind. Refs with
// no record are never touched: another loomd sharing the repository may own
// them. It returns how many workspaces were cleaned up completely; loomd runs
// it once in the background at startup.
//
// hold guards each workspace against deletion and restore (FT15-01): both
// leave the workspace record gone while its checkpoints are still in place,
// and a deleted workspace's checkpoints are backed up, not cleaned up. It
// reports false when the id has a backup or a deletion or restore is
// running; otherwise the workspace is re-checked and cleaned up before
// release.
func (s *Service) SweepDeletedWorkspaces(hold func(wsID string) (release func(), ok bool)) int {
	d, err := s.dir()
	if err != nil {
		return 0
	}
	entries, err := os.ReadDir(filepath.Join(d, "workspaces"))
	if err != nil {
		return 0
	}
	done := 0
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !validID(id) {
			continue
		}
		if _, err := s.ws.Get(id); !errors.Is(err, workspace.ErrNotFound) {
			continue // live (or unreadable store): not ours to clean
		}
		release, ok := hold(id)
		if !ok {
			continue
		}
		if _, err := s.ws.Get(id); !errors.Is(err, workspace.ErrNotFound) {
			release() // restored while waiting
			continue
		}
		err := s.CleanupWorkspace(id)
		release()
		if err != nil {
			log.Printf("checkpoints: 已删除工作区 %s 的检查点引用仍未清理完：%v", id, err)
			continue
		}
		done++
	}
	return done
}
