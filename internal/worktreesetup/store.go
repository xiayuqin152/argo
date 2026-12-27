// Package worktreesetup initialises Argo-created git worktrees and assigns
// each one a ten-port segment (docs/api.md v1.43).
//
// Configuration is keyed by the real primary checkout of a repository and
// lives in Argo's private state directory; nothing is ever written into the
// user's repository. Every Argo worktree creation path calls Begin (async,
// server-created tasks) or RunSync (LD tasks, which must not start before the
// checkout is ready). Ports are persisted with the worktree and released only
// when Argo removes the worktree.
package worktreesetup

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/discover"
	"loom/internal/gitx"
	"loom/internal/paths"
	"loom/internal/procid"
	"loom/internal/statefile"
)

const (
	// SegmentSize is how many consecutive ports one worktree owns.
	SegmentSize = 10
	// DefaultPortBase is the first candidate segment start.
	DefaultPortBase = 20000
	// DefaultTimeout bounds one initialisation or archive command.
	DefaultTimeout = 10 * time.Minute

	StateNone      = "none"
	StatePending   = "pending"
	StateRunning   = "running"
	StateSucceeded = "succeeded"
	StateFailed    = "failed"
	// StateUnknown: the state file could not be read (BG88-01). Nothing is
	// known about the worktree; Error says why.
	StateUnknown = "unknown"
)

// Errors the HTTP API maps to 400 and 409.
var (
	ErrInvalid       = errors.New("请求无效")
	ErrConflict      = errors.New("状态冲突")
	ErrNotRepository = fmt.Errorf("%w：不是 Git 仓库", ErrInvalid)
)

// CopyMode selects how one Copy rule is materialised. The empty value and
// CopyModeCopy both mean the original independent, byte-for-byte copy.
type CopyMode string

const (
	CopyModeCopy   CopyMode = "copy"
	CopyModeClone  CopyMode = "clone"
	CopyModeShared CopyMode = "shared"
)

// Config is one repository's initialisation settings.
type Config struct {
	// Copy lists paths or globs relative to the primary checkout. Only
	// untracked files are copied, symlinks must resolve inside the checkout,
	// and an existing destination is never overwritten.
	Copy []string `json:"copy,omitempty"`
	// CopyModes optionally selects clone or shared for an exact Copy rule.
	// Missing entries are ordinary copies, so existing configurations keep
	// their isolation and no dependency directory becomes shared by default.
	// statefile:discard-safe worktree-setup: 旧版本丢弃此字段是安全的：旧版按普通复制初始化新工作树，只是更慢更占空间；已建的共享软链被 git 删除工作树时只删链接本身。
	CopyModes map[string]CopyMode `json:"copyModes,omitempty"`
	// SharedConfirmed records the exact shared rules whose write-through
	// consequences the user acknowledged. It is required for every shared rule.
	// statefile:discard-safe worktree-setup: 旧版本丢弃此字段是安全的：丢失确认只会让共享规则在新版里重新要求确认，不会默认开启共享。
	SharedConfirmed []string `json:"sharedConfirmed,omitempty"`
	// Init runs in the new worktree through the user's login shell.
	Init string `json:"init,omitempty"`
	// Archive runs in the worktree before Argo removes it. A failure blocks
	// the removal.
	Archive string `json:"archive,omitempty"`
	// TimeoutSeconds bounds Init and Archive; 0 means DefaultTimeout.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
	// Check is the repository's default Argo check for background tasks
	// (FT29-01): run in the task's checkout after it reports done.
	Check string `json:"check,omitempty"`
	// SparsePresets are named, repository-relative directory sets a new
	// worktree can be created with (2026-11): the page's task dialog and
	// `loomd task start --sparse <name>` both read them.
	// statefile:discard-safe worktree-setup: 旧版本丢弃此字段是安全的：只丢未来的创建选项；已建工作树的文件与 Git sparse 规则不在这个文件里，检出本身不受影响。
	SparsePresets []SparsePreset `json:"sparsePresets,omitempty"`
}

// SparsePreset is one saved directory set for sparse worktree creation.
type SparsePreset struct {
	Name  string   `json:"name"`
	Paths []string `json:"paths"`
}

func (c Config) Empty() bool {
	return len(c.Copy) == 0 && len(c.CopyModes) == 0 && len(c.SharedConfirmed) == 0 &&
		strings.TrimSpace(c.Init) == "" && strings.TrimSpace(c.Archive) == "" && strings.TrimSpace(c.Check) == "" &&
		len(c.SparsePresets) == 0
}

func (c Config) timeout() time.Duration {
	if c.TimeoutSeconds > 0 {
		return time.Duration(c.TimeoutSeconds) * time.Second
	}
	return DefaultTimeout
}

// Allocation is the persisted state of one Argo worktree.
type Allocation struct {
	Repo     string     `json:"repo"` // real primary checkout
	Port     int        `json:"port"` // first port of the segment
	State    string     `json:"state"`
	Command  string     `json:"command,omitempty"`
	ExitCode *int       `json:"exitCode,omitempty"`
	Error    string     `json:"error,omitempty"`
	PID      int        `json:"pid,omitempty"` // command process, diagnostics only
	Log      string     `json:"log,omitempty"`
	Started  time.Time  `json:"started"` // also the run identity with the owner
	Finished *time.Time `json:"finished,omitempty"`
	// OwnerPID/OwnerStart identify the loomd process that ran this attempt.
	// Orphan detection follows the owner, never the short-lived command PID:
	// a command that exited normally is still owned by a live runner until it
	// records the terminal state.
	OwnerPID   int    `json:"ownerPid,omitempty"`
	OwnerStart string `json:"ownerStart,omitempty"`
	// statefile:discard-safe worktree-setup: 旧版丢弃后回退按 Repo 核对归属并在下次写入时补回检出身份，不丢失端口段与初始化状态。
	CheckoutID string `json:"checkoutId,omitempty"`
}

// sameRun reports whether two allocation copies describe the same attempt.
func sameRun(a, b Allocation) bool {
	return a.Repo == b.Repo && a.CheckoutID == b.CheckoutID && a.OwnerPID == b.OwnerPID && a.OwnerStart == b.OwnerStart && a.Started.Equal(b.Started)
}

// PortEnd is the last port of the segment.
func (a Allocation) PortEnd() int { return a.Port + SegmentSize - 1 }

// PortRange is "start-end".
func (a Allocation) PortRange() string {
	if a.Port <= 0 {
		return ""
	}
	return fmt.Sprintf("%d-%d", a.Port, a.PortEnd())
}

// Status is the API/CLI view of one worktree's initialisation.
type Status struct {
	Worktree  string     `json:"worktree"`
	GitDir    string     `json:"-"` // linked checkout observed by StatusForDir
	Repo      string     `json:"repo,omitempty"`
	State     string     `json:"state"`
	Port      int        `json:"port,omitempty"`
	PortRange string     `json:"portRange,omitempty"`
	Command   string     `json:"command,omitempty"`
	ExitCode  *int       `json:"exitCode,omitempty"`
	Error     string     `json:"error,omitempty"`
	LogPath   string     `json:"logPath,omitempty"`
	LogTail   string     `json:"logTail,omitempty"`
	Started    time.Time  `json:"started,omitzero"`
	Finished   *time.Time `json:"finished,omitempty"`
	checkoutID string
}

// View is the configuration endpoint's response.
type View struct {
	Repo      string `json:"repo"`
	Worktree  string `json:"worktree,omitempty"`
	PortBase  int    `json:"portBase"`
	Config    Config `json:"config"`
	Supported bool   `json:"supported"`
}

type file struct {
	Version     int                   `json:"version"`
	PortBase    int                   `json:"portBase,omitempty"`
	Repos       map[string]Config     `json:"repos,omitempty"`
	Allocations map[string]Allocation `json:"allocations,omitempty"`
	// HintOff holds the repositories whose setup hint the user turned off
	// (「不再提示」, FT128-03).
	HintOff map[string]bool `json:"hintOff,omitempty"`
}

func stateFile() (string, error) {
	return paths.State("worktree-setup.json")
}

func lockFile() (string, error) {
	return paths.State("worktree-setup.lock")
}

// errUnchanged lets a withLock callback that decided under the lock not to
// modify anything skip the rewrite.
var errUnchanged = errors.New("state unchanged")

// withLock runs fn with the state file locked and saves any change atomically.
// loomd and the CLI can both hold the state open; flock serialises them.
func withLock(fn func(*file) error) error {
	path, err := stateFile()
	if err != nil {
		return err
	}
	lp, err := lockFile()
	if err != nil {
		return err
	}
	lock, err := os.OpenFile(lp, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("锁定工作树配置失败：%v", err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) //nolint:errcheck
	f, err := readState(path)
	if err != nil {
		return err
	}
	if err := fn(&f); err != nil {
		if errors.Is(err, errUnchanged) {
			return nil
		}
		return err
	}
	return writeState(path, f)
}

type cachedSetupState struct {
	path        string
	info        os.FileInfo
	state       file
	byCanonOnce sync.Once
	byCanon     map[string]string
}

func (c *cachedSetupState) canonicalLookup(canon string) (string, Allocation, bool) {
	if canon == "" {
		return "", Allocation{}, false
	}
	c.byCanonOnce.Do(func() {
		m := make(map[string]string, len(c.state.Allocations))
		for k := range c.state.Allocations {
			if ck := paths.Canonical(k); ck != "" {
				if _, exists := m[ck]; !exists {
					m[ck] = k
				}
			}
		}
		c.byCanon = m
	})
	if rawKey, ok := c.byCanon[canon]; ok {
		if a, exists := c.state.Allocations[rawKey]; exists {
			return rawKey, a, true
		}
	}
	return "", Allocation{}, false
}

var setupStateCache = struct {
	mu    sync.Mutex
	entry *cachedSetupState
}{}

func invalidateSetupStateCache() {
	setupStateCache.mu.Lock()
	setupStateCache.entry = nil
	setupStateCache.mu.Unlock()
}

var _ = statefile.OnTextRewritten(invalidateSetupStateCache)

func cacheableSetupFileInfo(info os.FileInfo) bool {
	if info == nil || !info.Mode().IsRegular() || info.Mode().Perm()&0400 == 0 {
		return false
	}
	uid, _, _, _, ok := setupFileMeta(info)
	return ok && uid == uint32(os.Geteuid())
}

func sameSetupFileInfo(a, b os.FileInfo) bool {
	if a == nil || b == nil || a.Mode() != b.Mode() || a.Size() != b.Size() || !a.ModTime().Equal(b.ModTime()) || !os.SameFile(a, b) {
		return false
	}
	uidA, gidA, csecA, cnsecA, okA := setupFileMeta(a)
	uidB, gidB, csecB, cnsecB, okB := setupFileMeta(b)
	return okA && okB && uidA == uidB && gidA == gidB && csecA == csecB && cnsecA == cnsecB
}

func cloneConfig(cfg Config) Config {
	out := cfg
	if cfg.Copy != nil {
		out.Copy = slices.Clone(cfg.Copy)
	}
	if cfg.CopyModes != nil {
		out.CopyModes = maps.Clone(cfg.CopyModes)
	}
	if cfg.SharedConfirmed != nil {
		out.SharedConfirmed = slices.Clone(cfg.SharedConfirmed)
	}
	if cfg.SparsePresets != nil {
		out.SparsePresets = make([]SparsePreset, len(cfg.SparsePresets))
		for i, p := range cfg.SparsePresets {
			out.SparsePresets[i] = SparsePreset{Name: p.Name, Paths: slices.Clone(p.Paths)}
		}
	}
	return out
}

func readCachedSetupSnapshot() (*cachedSetupState, error) {
	path, err := stateFile()
	if err != nil {
		return nil, err
	}
	if info, serr := os.Stat(path); serr == nil && cacheableSetupFileInfo(info) {
		setupStateCache.mu.Lock()
		cached := setupStateCache.entry
		if cached != nil && cached.path == path && sameSetupFileInfo(cached.info, info) {
			setupStateCache.mu.Unlock()
			return cached, nil
		}
		setupStateCache.mu.Unlock()
	}

	lp, err := lockFile()
	if err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(lp, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_SH); err != nil {
		return nil, fmt.Errorf("锁定工作树配置失败：%v", err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) //nolint:errcheck
	before, berr := os.Stat(path)
	f, err := readState(path)
	if err != nil {
		invalidateSetupStateCache()
		return nil, err
	}
	snap := &cachedSetupState{path: path, state: f}
	after, aerr := os.Stat(path)
	if berr == nil && aerr == nil && cacheableSetupFileInfo(before) && sameSetupFileInfo(before, after) && time.Since(after.ModTime()) >= 2*time.Second {
		snap.info = after
		setupStateCache.mu.Lock()
		setupStateCache.entry = snap
		setupStateCache.mu.Unlock()
	} else {
		invalidateSetupStateCache()
	}
	return snap, nil
}

// withRead runs fn with a read-only view of the state file, reusing the
// stat-validated in-memory snapshot when settled and falling back to LOCK_SH.
// Callers must treat the maps, slices, and pointers inside *file as read-only.
func withRead(fn func(*file) error) error {
	snap, err := readCachedSetupSnapshot()
	if err != nil {
		return err
	}
	cp := snap.state
	return fn(&cp)
}

// stateKind is worktree-setup.json (D68). InPlace: an empty default is not
// safe here — it reads as "nothing is initialising" (an Agent would start
// beside a running npm ci, BG88-01; a worktree could be deleted under it,
// BG132-01) and hands out port segments already in use. An unreadable file
// stays where it is, every reader gets the error (StateUnknown) until it is
// restored, and the health warning names the backup to restore.
var stateKind = statefile.Register(statefile.Kind{
	Text: statefile.NoText,
	Name: "worktree-setup", Class: "worktree-setup", Label: "工作树初始化配置与端口分配",
	Root: statefile.StateRoot, Glob: "worktree-setup.json", Current: 1, Legacy: 1, InPlace: true,
})

func readState(path string) (file, error) {
	empty := func() file {
		return file{Version: stateKind.Current, Repos: map[string]Config{}, Allocations: map[string]Allocation{}}
	}
	f := empty()
	doc, err := stateKind.Load(path)
	if err == nil && doc.Data != nil {
		if uerr := json.Unmarshal(doc.Data, &f); uerr != nil {
			f, err = empty(), &statefile.UnreadableError{Kind: stateKind, Path: path, Err: uerr}
		}
	}
	if err != nil {
		var unreadable *statefile.UnreadableError
		if errors.As(err, &unreadable) {
			// Listed once in the health warnings (statefile.Report dedups).
			statefile.Report(statefile.Warning{Component: stateKind.Name, Reason: "unreadable", Message: err.Error()})
		}
		return f, err
	}
	if doc.Data == nil {
		return f, nil
	}
	if f.Repos == nil {
		f.Repos = map[string]Config{}
	}
	if f.Allocations == nil {
		f.Allocations = map[string]Allocation{}
	}
	return f, nil
}

func writeState(path string, f file) error {
	f.Version = stateKind.Current
	err := stateKind.Write(path, f)
	invalidateSetupStateCache()
	return err
}

// Checkout describes the selected directory's repository identity.
type Checkout struct {
	Path     string // the directory itself (real path)
	GitDir   string // real Git administration directory of this checkout
	Repo     string // real primary checkout
	Worktree bool   // a linked worktree
	ID       string `json:"-"`
}

// Resolve inspects path (a primary checkout, a linked worktree, or a
// directory inside either) and reports the repository it belongs to.
func Resolve(path string) (Checkout, error) {
	if strings.TrimSpace(path) == "" {
		return Checkout{}, errors.New("缺少路径")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return Checkout{}, err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return Checkout{}, fmt.Errorf("%s：%w", path, err)
	}
	info, err := os.Stat(real)
	if err == nil && info.IsDir() {
		real, err = checkoutRoot(real)
		if err != nil {
			return Checkout{}, err
		}
	}
	c, err := discover.Inspect(real)
	if err != nil {
		if errors.Is(err, discover.ErrNotCheckout) {
			return Checkout{}, fmt.Errorf("%w：%s", ErrNotRepository, path)
		}
		return Checkout{}, fmt.Errorf("%w：%s 不是 git 仓库：%v", ErrInvalid, path, err)
	}
	out := Checkout{Path: c.Path, GitDir: c.GitDir, Repo: c.Primary, Worktree: c.Linked}
	if c.Linked {
		out.ID, err = gitx.WorktreeIDFromDirs(c.Path, c.GitDir, c.Common)
	}
	return out, err
}

// checkAllocation verifies that an allocation row belongs to this checkout.
// A legacy v1 row without CheckoutID is checked against Repo and bound on the
// next write.
func (c Checkout) checkAllocation(a Allocation) error {
	if _, err := os.Lstat(c.Path); errors.Is(err, os.ErrNotExist) {
		if c.ID == "" {
			// A removed checkout can still have a row to enumerate and release.
			return nil
		}
	} else if a.Repo != "" && c.Repo == "" {
		return fmt.Errorf("%w：工作树已被替换：%s", ErrConflict, c.Path)
	}
	if a.Repo != "" && c.Repo != "" && a.Repo != c.Repo || a.CheckoutID != "" && a.CheckoutID != c.ID ||
		c.ID != "" && gitx.CheckWorktreeID(c.Path, c.ID) != nil {
		return fmt.Errorf("%w：工作树已被替换：%s", ErrConflict, c.Path)
	}
	return nil
}

// checkoutRoot walks up from dir to the nearest directory with a .git entry.
func checkoutRoot(dir string) (string, error) {
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return dir, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", ErrNotRepository
		}
		dir = parent
	}
}

// PortBase reads the configured first candidate port.
func PortBase() (int, error) {
	var base int
	err := withRead(func(f *file) error {
		base = portBaseOf(*f)
		return nil
	})
	return base, err
}

func portBaseOf(f file) int {
	if validPortBase(f.PortBase) {
		return f.PortBase
	}
	return DefaultPortBase
}

func validPortBase(base int) bool {
	return base >= 1 && base <= 65535-SegmentSize+1
}

func validatePortBase(base int) error {
	if !validPortBase(base) {
		return fmt.Errorf("%w：端口起点不合法 %d", ErrInvalid, base)
	}
	return nil
}

// SetPortBase changes the first candidate port. Existing allocations keep
// their segments.
func SetPortBase(base int) error {
	if err := validatePortBase(base); err != nil {
		return err
	}
	return withLock(func(f *file) error {
		f.PortBase = base
		return nil
	})
}

// LoadConfig returns the configuration for the repository path belongs to.
func LoadConfig(path string) (Config, Checkout, error) {
	view, c, err := loadConfigView(path)
	return view.Config, c, err
}

// LoadConfigView reads the repository configuration and global port base from
// one snapshot of the settings file.
func LoadConfigView(path string) (View, error) {
	view, _, err := loadConfigView(path)
	return view, err
}

func loadConfigView(path string) (View, Checkout, error) {
	c, err := Resolve(path)
	if err != nil {
		return View{}, Checkout{}, err
	}
	var view View
	err = withRead(func(f *file) error {
		view = configView(c, portBaseOf(*f), f.Repos[c.Repo])
		return nil
	})
	return view, c, err
}

// Configs is every repository's settings and the port base when one was
// set explicitly (portBase 0 otherwise), for the configuration export.
func Configs() (portBase int, repos map[string]Config, err error) {
	err = withRead(func(f *file) error {
		repos = make(map[string]Config, len(f.Repos))
		for k, v := range f.Repos {
			repos[k] = cloneConfig(v)
		}
		if f.PortBase != 0 {
			portBase = portBaseOf(*f)
		}
		return nil
	})
	return portBase, repos, err
}

// StatePath is worktree-setup.json (the configuration import backs it up).
func StatePath() (string, error) { return stateFile() }

// SaveConfig stores cfg for the repository path belongs to. An empty
// configuration removes the entry.
func SaveConfig(path string, cfg Config) (View, error) {
	return UpdateConfig(path, nil, func(current *Config) { *current = cfg })
}

// UpdateConfig edits the latest repository settings under the state lock and
// saves them together with the optional global port base. The edit must only
// change the supplied configuration.
func UpdateConfig(path string, portBase *int, edit func(*Config)) (View, error) {
	if portBase != nil {
		if err := validatePortBase(*portBase); err != nil {
			return View{}, err
		}
	}
	c, err := Resolve(path)
	if err != nil {
		return View{}, err
	}
	var view View
	err = withLock(func(f *file) error {
		cfg := f.Repos[c.Repo]
		edit(&cfg)
		cfg, err := normalizeConfig(c.Repo, cfg)
		if err != nil {
			return err
		}
		if err := validateConfig(cfg); err != nil {
			return err
		}
		cfg.SharedConfirmed = sharedConfirmations(cfg)
		if portBase != nil {
			f.PortBase = *portBase
		}
		if cfg.Empty() {
			delete(f.Repos, c.Repo)
		} else {
			f.Repos[c.Repo] = cfg
		}
		view = configView(c, portBaseOf(*f), cfg)
		return nil
	})
	if err != nil {
		return View{}, err
	}
	return view, nil
}

const (
	// SparsePresetNameMax bounds one preset's name (it is typed on the CLI and
	// shown on cards).
	SparsePresetNameMax = 60
	// SparsePresetsMax bounds how many presets one repository may hold.
	SparsePresetsMax = 50
)

func normalizeConfig(repo string, cfg Config) (Config, error) {
	var copy []string
	seen := map[string]bool{}
	for _, p := range cfg.Copy {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		copy = append(copy, p)
	}
	cfg.Copy = copy
	modes := map[string]CopyMode{}
	for p, mode := range cfg.CopyModes {
		p = strings.TrimSpace(p)
		if mode == "" || mode == CopyModeCopy {
			continue
		}
		modes[p] = mode
	}
	if len(modes) == 0 {
		modes = nil
	}
	cfg.CopyModes = modes
	cfg.SharedConfirmed = dedupeStrings(cfg.SharedConfirmed)
	cfg.Init = strings.TrimSpace(cfg.Init)
	cfg.Archive = strings.TrimSpace(cfg.Archive)
	cfg.Check = strings.TrimSpace(cfg.Check)
	if cfg.TimeoutSeconds < 0 {
		cfg.TimeoutSeconds = 0
	}
	if cfg.TimeoutSeconds > 86400 {
		cfg.TimeoutSeconds = 86400
	}
	presets, err := normalizeSparsePresets(repo, cfg.SparsePresets)
	if err != nil {
		return Config{}, err
	}
	cfg.SparsePresets = presets
	return cfg, nil
}

// normalizeSparsePresets checks one repository's preset list: unique,
// non-empty names and at least one valid directory per preset.
func normalizeSparsePresets(repo string, presets []SparsePreset) ([]SparsePreset, error) {
	if len(presets) > SparsePresetsMax {
		return nil, fmt.Errorf("%w：预设最多 %d 个", ErrInvalid, SparsePresetsMax)
	}
	seenName := map[string]bool{}
	var out []SparsePreset
	for _, p := range presets {
		name := strings.TrimSpace(p.Name)
		var paths []string
		for _, dir := range p.Paths {
			if dir = strings.TrimSpace(dir); dir != "" {
				paths = append(paths, dir)
			}
		}
		if name == "" && len(paths) == 0 {
			continue // an empty editor row, not a preset
		}
		if name == "" {
			return nil, fmt.Errorf("%w：预设需要名称", ErrInvalid)
		}
		if len(name) > SparsePresetNameMax || strings.ContainsAny(name, "\x00\r\n,") {
			return nil, fmt.Errorf("%w：预设名 %q 不合法（最多 %d 个字符，不能含换行或逗号）", ErrInvalid, name, SparsePresetNameMax)
		}
		if seenName[name] {
			return nil, fmt.Errorf("%w：预设名 %q 重复", ErrInvalid, name)
		}
		seenName[name] = true
		if len(paths) == 0 {
			return nil, fmt.Errorf("%w：预设 %q 至少需要一个目录", ErrInvalid, name)
		}
		dirs, err := gitx.ValidateSparseDirs(repo, paths)
		if err != nil {
			return nil, fmt.Errorf("%w：%v", ErrInvalid, err)
		}
		out = append(out, SparsePreset{Name: name, Paths: dirs})
	}
	return out, nil
}

// PresetDirs returns the saved directory set of one preset. An unknown name
// is an explicit error, never an empty set: the caller asked for a partial
// checkout and must not silently get a full one.
func PresetDirs(path, name string) ([]string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("%w：预设名不能为空", ErrInvalid)
	}
	cfg, c, err := LoadConfig(path)
	if err != nil {
		return nil, err
	}
	for _, p := range cfg.SparsePresets {
		if p.Name != name {
			continue
		}
		dirs, err := gitx.ValidateSparseDirs(c.Repo, p.Paths)
		if err != nil {
			return nil, fmt.Errorf("%w：预设 %q：%v", ErrInvalid, name, err)
		}
		return dirs, nil
	}
	return nil, fmt.Errorf("%w：仓库 %s 里没有预设 %q", ErrInvalid, c.Repo, name)
}

// ResolveSparse turns a creation request's sparse value into validated
// repository-relative directories: a value that exactly names a saved preset
// selects it (use "./name" to mean the literal directory), otherwise the
// value is a comma-separated directory list. Empty means a full checkout
// (nil, nil).
func ResolveSparse(path, value string) ([]string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	cfg, c, err := LoadConfig(path)
	if err != nil {
		return nil, err
	}
	for _, p := range cfg.SparsePresets {
		if p.Name == value {
			dirs, err := gitx.ValidateSparseDirs(c.Repo, p.Paths)
			if err != nil {
				return nil, fmt.Errorf("预设 %q：%v", p.Name, err)
			}
			return dirs, nil
		}
	}
	var dirs []string
	for _, part := range strings.Split(value, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("目录列表里有空项：%q", value)
		}
		dirs = append(dirs, part)
	}
	return gitx.ValidateSparseDirs(c.Repo, dirs)
}

func validateConfig(cfg Config) error {
	copied := make(map[string]bool, len(cfg.Copy))
	for _, p := range cfg.Copy {
		copied[p] = true
	}
	confirmed := make(map[string]bool, len(cfg.SharedConfirmed))
	for _, p := range cfg.SharedConfirmed {
		confirmed[strings.TrimSpace(p)] = true
	}
	for p, mode := range cfg.CopyModes {
		if !copied[p] {
			return fmt.Errorf("%w：复制方式对应的路径不在复制列表里：%s", ErrInvalid, p)
		}
		switch mode {
		case CopyModeClone:
		case CopyModeShared:
			if hasGlob(p) {
				return fmt.Errorf("%w：共享必须逐路径显式选择，不能使用 glob：%s", ErrInvalid, p)
			}
			if !confirmed[p] {
				return fmt.Errorf("%w：共享 %s 会让多个工作树写入主检出的同一目录，必须逐路径确认", ErrInvalid, p)
			}
		default:
			return fmt.Errorf("%w：未知复制方式 %q（%s）", ErrInvalid, mode, p)
		}
	}
	return nil
}

func sharedConfirmations(cfg Config) []string {
	var out []string
	for _, p := range cfg.Copy {
		if cfg.CopyModes[p] != CopyModeShared {
			continue
		}
		for _, confirmed := range cfg.SharedConfirmed {
			if strings.TrimSpace(confirmed) == p {
				out = append(out, p)
				break
			}
		}
	}
	return out
}

func (c Config) copyMode(pattern string) CopyMode {
	if mode := c.CopyModes[pattern]; mode != "" {
		return mode
	}
	return CopyModeCopy
}

func configView(c Checkout, base int, cfg Config) View {
	view := View{Repo: c.Repo, PortBase: base, Config: cloneConfig(cfg), Supported: true}
	if c.Worktree {
		view.Worktree = c.Path
	}
	return view
}

// StatusForPath is StatusForDir plus an exact-path fallback for a worktree
// whose directory has already disappeared (the manager still lists the stale
// record, and its segment must be released by prune).
func StatusForPath(path string) (Status, bool) {
	if strings.TrimSpace(path) == "" {
		return Status{State: StateNone}, false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return Status{State: StateNone}, false
	}
	rawKey := filepath.Clean(abs)
	canonKey := paths.Canonical(abs)
	keys := []string{rawKey}
	prependUnique := func(p string) {
		p = filepath.Clean(p)
		for _, existing := range keys {
			if existing == p {
				return
			}
		}
		keys = append([]string{p}, keys...)
	}
	if canonKey != "" {
		prependUnique(canonKey)
	}
	if info, err := os.Stat(abs); err == nil && info.IsDir() {
		if c, err := checkoutRoot(abs); err == nil {
			if real := paths.Canonical(c); real != "" {
				prependUnique(real)
			}
		}
	}
	// A restored file can omit a setup still running in this process.
	snap, readErr := readCachedSetupSnapshot()
	if readErr != nil {
		return unknownStatus(keys[0], readErr), true
	}
	var matchedKey string
	var matchedAlloc Allocation
	var found bool
	for _, key := range keys {
		if a, ok := snap.state.Allocations[key]; ok || currentRun(key) != nil {
			matchedKey, matchedAlloc, found = key, a, true
			break
		}
	}
	if !found && canonKey != "" {
		matchedKey, matchedAlloc, found = snap.canonicalLookup(canonKey)
	}
	if !found {
		return Status{Worktree: keys[0], State: StateNone}, false
	}
	return checkoutAt(matchedKey).snapshotSummary(matchedAlloc).withLog(), true
}

// SummaryReader serves one terminal listing from a single shared-lock read.
// Its zero value is ready to use. Only linked worktrees need the state file.
type SummaryReader struct {
	allocations map[string]Allocation
	err         error
}

// ForCheckout returns a linked checkout's status without opening its run log.
func (r *SummaryReader) ForCheckout(c Checkout) Status {
	if r.allocations == nil && r.err == nil {
		r.err = withRead(func(f *file) error {
			r.allocations = f.Allocations
			return nil
		})
	}
	if r.err != nil {
		return unknownStatus(c.Path, r.err)
	}
	return c.snapshotSummary(r.allocations[c.Path])
}

// Recheck a suspected orphan under the write lock before repairing it.
func (c Checkout) snapshotSummary(a Allocation) Status {
	if run := currentRun(c.Path); run != nil && !sameRun(run.attempt, a) {
		a = run.attempt
	}
	if err := c.checkAllocation(a); err != nil {
		return unknownStatus(c.Path, err)
	}
	if a.State == StatePending || a.State == StateRunning {
		if _, changed := reconcile(a, time.Now(), activeRun(c.Path, a)); changed {
			return c.summary()
		}
	}
	return summaryFrom(c.Path, a)
}

func unknownStatus(worktree string, err error) Status {
	return Status{Worktree: worktree, State: StateUnknown, Error: "工作树初始化状态未知：" + err.Error()}
}

// Busy reports whether the worktree's initialisation is pending or running.
// A run whose owning process is gone is reconciled first (statusOf), so a
// stale row never keeps a worktree undeletable (BG3-03). An unreadable state
// is busy too, with the reason as the error (BG132-01, D68): it may hide a
// running command, so it is never read as "not initialising".
func Busy(path string) (bool, error) {
	st, ok := StatusForPath(path)
	if ok && st.State == StateUnknown {
		return true, errors.New(st.Error)
	}
	return ok && (st.State == StatePending || st.State == StateRunning), nil
}

// StatusForDir returns the initialisation status of the Argo worktree that
// contains dir. A directory outside an Argo worktree reports StateNone.
func StatusForDir(dir string) (Status, bool) {
	c, err := Resolve(dir)
	if err != nil || !c.Worktree {
		return Status{State: StateNone}, false
	}
	return c.Status(), true
}

// Status reads setup for an already resolved checkout.
func (c Checkout) Status() Status {
	if !c.Worktree {
		return Status{State: StateNone}
	}
	st := c.status()
	st.GitDir = c.GitDir
	return st
}

func checkoutAt(path string) Checkout {
	if c, err := Resolve(path); err == nil && c.Path == path {
		return c
	}
	return Checkout{Path: path}
}

func statusOf(worktree string) Status {
	return checkoutAt(worktree).status()
}

func (c Checkout) status() Status {
	st := c.summary()
	st.checkoutID = c.ID
	return st.withLog()
}

func (c Checkout) summary() Status {
	worktree := c.Path
	// Fast read-only path: settled records that need no orphan reconciliation
	// avoid taking exclusive LOCK_EX across concurrent terminal/env queries.
	if snap, rerr := readCachedSetupSnapshot(); rerr == nil {
		a, ok := snap.state.Allocations[worktree]
		if run := currentRun(worktree); run != nil && !sameRun(run.attempt, a) {
			a, ok = run.attempt, true
		}
		if err := c.checkAllocation(a); err == nil {
			if !ok {
				return Status{Worktree: worktree, State: StateNone}
			}
			if a.State != StatePending && a.State != StateRunning {
				return summaryFrom(worktree, a)
			}
			if _, changed := reconcile(a, time.Now(), activeRun(worktree, a)); !changed {
				return summaryFrom(worktree, a)
			}
		}
	}
	var a Allocation
	var ok bool
	// Read, decide and write under the same exclusive lock. The runner's
	// terminal write uses the same lock, so a stale orphan judgement can
	// never overwrite a run that already succeeded.
	err := withLock(func(f *file) error {
		a, ok = f.Allocations[worktree]
		if run := currentRun(worktree); run != nil && !sameRun(run.attempt, a) {
			// An older state file may have been restored while setup ran.
			a, ok = run.attempt, true
		}
		if err := c.checkAllocation(a); err != nil {
			return err
		}
		if !ok {
			return errUnchanged
		}
		// The active table is read under the same state lock. startSetup
		// registers before writing "pending", so this pair is atomic with
		// respect to a starting or finishing run.
		next, changed := reconcile(a, time.Now(), activeRun(worktree, a))
		if !changed {
			// Status reads are frequent (terminal lists, polling); only a
			// reconciled orphan rewrites the state file.
			return errUnchanged
		}
		f.Allocations[worktree] = next
		a = next
		return nil
	})
	if err != nil {
		// Unreadable is not "no record" (BG88-01): the worktree may be
		// initialising right now, so callers must not treat it as ready.
		return unknownStatus(worktree, err)
	}
	if !ok {
		return Status{Worktree: worktree, State: StateNone}
	}
	return summaryFrom(worktree, a)
}

// activeRun reports whether this process currently executes a run for the
// worktree. statusOf and startSetup serialise it with the state: the claim
// registers itself before writing "pending", so reconcile never sees a
// pending row whose owner is this process and has no active run.
func activeRun(worktree string, a Allocation) bool {
	r := currentRun(worktree)
	return r != nil && sameRun(r.attempt, a)
}

func currentRun(worktree string) *localRun {
	runMu.Lock()
	defer runMu.Unlock()
	return activeRuns[worktree]
}

// reconcile repairs a run whose owner (the loomd process responsible for
// writing the result) is gone. The command PID is deliberately not used: it
// exits normally long before the runner records "succeeded".
func reconcile(a Allocation, now time.Time, activeHere bool) (Allocation, bool) {
	if a.State != StateRunning && a.State != StatePending {
		return a, false
	}
	if a.OwnerPID <= 0 {
		return failOrphan(a, now, "初始化没有记录负责进程（状态已过期），请重试初始化")
	}
	if a.OwnerPID == os.Getpid() {
		if activeHere {
			return a, false
		}
		return failOrphan(a, now, "初始化没有活动的执行者（Argo 可能已重启），请重试初始化")
	}
	if ownerAlive(a) {
		return a, false
	}
	return failOrphan(a, now, "负责初始化的 Argo 已退出，请重试初始化")
}

func ownerAlive(a Allocation) bool {
	if a.OwnerPID <= 0 || a.OwnerStart == "" {
		return false
	}
	// (pid, start) changes when a pid is reused, so a recycled pid does not
	// make a real orphan look alive.
	return procid.Start(a.OwnerPID) == a.OwnerStart
}

func failOrphan(a Allocation, now time.Time, msg string) (Allocation, bool) {
	a.State, a.Error, a.Finished = StateFailed, msg, &now
	return a, true
}

// ownerIdentity captures this process's PID and start token for a new run.
func ownerIdentity() (int, string) {
	pid := os.Getpid()
	return pid, procid.Start(pid)
}

func statusFrom(worktree string, a Allocation) Status {
	return summaryFrom(worktree, a).withLog()
}

func summaryFrom(worktree string, a Allocation) Status {
	var exitCode *int
	if a.ExitCode != nil {
		v := *a.ExitCode
		exitCode = &v
	}
	var finished *time.Time
	if a.Finished != nil {
		v := *a.Finished
		finished = &v
	}
	s := Status{
		checkoutID: a.CheckoutID,
		Worktree:   worktree, Repo: a.Repo, State: a.State, Port: a.Port,
		Command: a.Command, ExitCode: exitCode, Error: a.Error, LogPath: a.Log,
		Started: a.Started, Finished: finished,
	}
	if a.Port > 0 {
		s.PortRange = a.PortRange()
	}
	if s.State == "" {
		s.State = StateNone
	}
	return s
}

func (s Status) withLog() Status {
	if s.LogPath != "" {
		s.LogTail = tail(s.LogPath, 40, 8<<10)
	}
	return s
}

// tail reads at most maxLines lines and maxBytes bytes from the end of path.
func tail(path string, maxLines, maxBytes int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	size := info.Size()
	start := size - int64(maxBytes)
	if start < 0 {
		start = 0
	}
	buf := make([]byte, size-start)
	n, err := f.ReadAt(buf, start)
	if n == 0 || (err != nil && !errors.Is(err, io.EOF)) {
		return ""
	}
	s := string(buf[:n])
	lines := strings.Split(s, "\n")
	if start > 0 && len(lines) > 1 {
		lines = lines[1:] // first line is likely partial
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.Join(lines, "\n")
}

// ListAllocations returns every Argo worktree, sorted by path.
func ListAllocations() ([]Status, error) {
	var out []Status
	err := withRead(func(f *file) error {
		keys := make([]string, 0, len(f.Allocations))
		for k := range f.Allocations {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			out = append(out, statusFrom(k, f.Allocations[k]))
		}
		return nil
	})
	return out, err
}
