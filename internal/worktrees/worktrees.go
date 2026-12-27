// Package worktrees lists and removes the Git worktrees of a Project's
// repositories (docs/api.md v1.44).
//
// Discovery never scans directories: a repository is only a directory the
// user added to a Project, and its worktrees come from
// `git worktree list --porcelain`. Every path accepted for removal must be one
// of those worktrees and never a repository's main checkout.
package worktrees

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/discover"
	"loom/internal/gitx"
	"loom/internal/paths"
	"loom/internal/workspace"
)

// Overall list bounds. A Project may hold hundreds of checkouts, so the
// expensive parts run concurrently and every external read has a limit.
const (
	defaultSizeTimeout = 2 * time.Second
	sizeWorkers        = 4
	// describeWorkers bounds the git reads of one listing (about five git
	// processes per worktree). 373 checkouts read one by one took ~10 s; eight
	// at a time keeps the machine usable while the dialog loads.
	describeWorkers = 8
	// StaleAge is the 「陈旧可删」 threshold: a safe worktree whose last commit
	// and directory are both at least this old.
	StaleAge          = 14 * 24 * time.Hour
	maxChangedFiles   = 20
	maxIgnoredSamples = 5
)

// Terminal is one live terminal the caller can see. AgentRun/AgentProfile are
// set for a managed Agent terminal.
type Terminal struct {
	ID     string
	WS     string
	Title  string
	CWD    string
	CwdNow string
	Alive  bool
	// PID is the terminal's shell process; its tree is the terminal's own and
	// is never reported as an outside occupant.
	PID          int
	AgentRun     string
	AgentProfile string
}

// BeforeRemoveRequest is handed to the optional archive hook before a
// worktree is deleted. The default (nil) hook does nothing; v1.43's worktree
// initialisation can attach an archive command without this package knowing
// about it.
type BeforeRemoveRequest struct {
	Project string
	Repo    string
	Path    string
	Branch  string
	Force   bool
}

// Options configures a Service. Terminals is called for every list and removal;
// a nil function means "no terminals are known" while an error means the state
// cannot be read and removal is refused.
type Options struct {
	Store        *workspace.Store
	Terminals    func() ([]Terminal, error)
	BeforeRemove func(context.Context, BeforeRemoveRequest) error
	// AfterRemove runs only after a worktree directory was deleted (single,
	// batch or prune). It cannot undo the removal; errors are logged by the
	// caller. v1.43 uses it to release the worktree's port segment.
	AfterRemove func(context.Context, BeforeRemoveRequest)
	// SetupBusy reports whether the worktree's initialisation (v1.43) is
	// pending or running (BG3-03): it is never safe to delete then. busy with
	// an error: its state could not be read (BG132-01), the error says why.
	// nil: none.
	SetupBusy func(path string) (bool, error)
	// ReadStatus applies host-specific exemptions to the Git cleanliness and
	// fingerprint snapshot. Nil uses gitx.ReadWorkTreeStatus unchanged.
	ReadStatus func(context.Context, string, int, int) (gitx.WorkTreeStatus, error)
	// DetachShared removes only verified shared symlinks after the final
	// confirmation recheck and before git removes the worktree. Nil means the
	// host has no shared-path setup (the status reader then has no exemptions).
	DetachShared func(string) error
	// Protect reads non-Git work only for the listed paths. Nil means the host
	// has no editor/review/layout providers (as in the package's Git fixtures).
	Protect ProtectionReader
	// Occupants reports the live processes whose working directory is inside
	// the listed worktrees (see OccupantScanner), keyed by the same path
	// strings. exclude names process ids whose trees are the caller's own
	// terminals (their shells and CLIs are reported as those terminals
	// already). Nil or an error means occupancy is unknown: safe cleanup
	// excludes it, and a single removal needs explicit force confirmation.
	Occupants   func(context.Context, []string, []int) (map[string][]Occupant, error)
	SizeTimeout time.Duration
	// Measure overrides the default bounded directory walk (tests and future
	// platform-specific sizes). It must honour ctx.
	Measure func(context.Context, string) (int64, error)
	// Now is the clock for the stale judgement (tests); nil means time.Now.
	Now func() time.Time
}

// Service lists, removes and prunes worktrees.
type Service struct {
	opts Options
	// onDescribe, when set by a test, runs at the start of every describe.
	onDescribe func()
}

// New returns a Service. Store is required.
func New(o Options) *Service {
	if o.SizeTimeout <= 0 {
		o.SizeTimeout = defaultSizeTimeout
	}
	return &Service{opts: o}
}

// Association is one Argo object that references a worktree.
type Association struct {
	Kind       string `json:"kind"` // task | race | terminal | external
	ID         string `json:"id"`
	Label      string `json:"label"`
	Status     string `json:"status,omitempty"`
	Running    bool   `json:"running,omitempty"`
	Dispatched bool   `json:"dispatched,omitempty"` // started by a lead run (LD 外派)
}

// Entry is one worktree row.
type Entry struct {
	Repo         string   `json:"repo"` // repository checkout the worktree belongs to
	RepoName     string   `json:"repoName"`
	ProjectIDs   []string `json:"projectIds,omitempty"`
	ProjectNames []string `json:"projectNames,omitempty"`
	Path         string   `json:"path"`
	Branch       string   `json:"branch,omitempty"`
	Head         string   `json:"head"`
	Main         bool     `json:"main"`
	Detached     bool     `json:"detached,omitempty"`
	Bare         bool     `json:"bare,omitempty"`
	Base         string   `json:"base,omitempty"`
	BaseCommit   string   `json:"baseCommit,omitempty"`
	Merged       bool     `json:"merged"`
	MergeNote    string   `json:"mergeNote,omitempty"`
	Ahead        int      `json:"ahead"`
	Behind       int      `json:"behind"`
	Tracked      int      `json:"tracked"`
	Untracked    int      `json:"untracked"`
	// Ignored counts files and directories matched by .gitignore. They are not
	// changes, but `git worktree remove` deletes them, so a removal must say so
	// and a user has to confirm it.
	Ignored       int      `json:"ignored"`
	IgnoredSample []string `json:"ignoredSample,omitempty"` // at most 5 top-level names
	Changed       []string `json:"changedFiles,omitempty"`
	ChangedMore   bool     `json:"changedFilesTruncated,omitempty"`
	// Sparse is the directory set of a partial (sparse) checkout (2026-11);
	// empty for a full one. Files outside it are not on disk and are not
	// changes: `git status` (and therefore Tracked/Untracked above) never
	// reports them as deleted.
	Sparse      []string  `json:"sparse,omitempty"`
	LastCommit  time.Time `json:"lastCommit,omitzero"`
	DirModified time.Time `json:"dirModified,omitzero"`
	SizeBytes   *int64    `json:"sizeBytes"`
	SizeNote    string    `json:"sizeNote,omitempty"`
	Locked      bool      `json:"locked"`
	LockReason  string    `json:"lockReason,omitempty"`
	Prunable    bool      `json:"prunable"`
	PruneReason string    `json:"pruneReason,omitempty"`
	// Unreferenced (stale records only): no branch, tag, remote or Argo ref
	// contains HEAD, so clearing the record would lose its commits.
	Unreferenced bool `json:"unreferenced,omitempty"`
	Missing      bool `json:"missing"`
	Running      bool `json:"running"`
	// Occupants are live processes inside the worktree that Argo did not
	// start: a CLI typed by hand, a script, another terminal multiplexer. A
	// live Agent makes the entry Running (and is always refused); any other
	// process makes it unsafe, so a delete needs the explicit force
	// confirmation. OccupantsUnknown says the process table could not be read:
	// the page says so and a removal needs force confirmation.
	Occupants        []Occupant `json:"occupants,omitempty"`
	OccupantsUnknown bool       `json:"occupantsUnknown,omitempty"`
	// CheckBusy is a task's Argo --check queued/running. It is internal state
	// for the shared refusal guard, not a new API field.
	CheckBusy bool `json:"-"`
	// Adopted is a pre-existing checkout Argo must never delete. It has one
	// flag but two sources: a task's --adopt-worktree record and the page's
	// external 「接管」 record both set it (see describe). The task API and the
	// generic manager keep the same boundary.
	Adopted      bool          `json:"adopted,omitempty"`
	Associations []Association `json:"associations"`
	// GitSafe is the old Git/process/init judgement. Safe additionally requires
	// no non-Git keep reason and a readable protection snapshot.
	GitSafe         bool         `json:"gitSafe"`
	Safe            bool         `json:"safe"`
	KeepReasons     []KeepReason `json:"keepReasons,omitempty"`
	ProtectionError string       `json:"protectionError,omitempty"`
	// Stale is Safe plus StaleAge without a commit or a directory change. It
	// can only narrow Safe; the 「陈旧可删」 batch removes nothing else.
	Stale       bool   `json:"stale"`
	GitStale    bool   `json:"gitStale"`
	Unremovable string `json:"unremovable,omitempty"`
	// Fingerprint identifies the checkout, branch, HEAD, every uncommitted
	// change with its file stamp, adopted state, occupants and the non-Git keep snapshot. A
	// delete sends the one it confirmed; anything different is refused (BG2-01).
	Fingerprint string `json:"fingerprint,omitempty"`
	checkoutID  string
	// Initializing: its initialisation command is still running (BG3-03),
	// or its state cannot be read (setupUnknown says why, BG132-01).
	Initializing bool `json:"initializing,omitempty"`
	setupUnknown string
	// SquashMerged (W-08): not merged, but the base already has every file the
	// branch changed, exactly as the branch has it — likely squash-merged. A
	// hint only: it never makes the entry safe.
	SquashMerged bool `json:"squashMerged,omitempty"`
	// External: Argo did not create this worktree and no Project directory
	// names it — it was made by hand or by another tool. Only an explicit
	// adoption protects it; Argo never treats it as its own (2026-11-10).
	External bool   `json:"external,omitempty"`
	Error    string `json:"error,omitempty"`
	// v1.43 initialisation and port segment. Filled by the API/CLI from
	// Argo's state; the worktrees package itself never reads that state.
	PortRange      string `json:"portRange,omitempty"`
	SetupState     string `json:"setupState,omitempty"`
	SetupError     string `json:"setupError,omitempty"`
	ArchiveCommand string `json:"archiveCommand,omitempty"`
}

// ProjectRef identifies one Project in the result.
type ProjectRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// RepoInfo is one repository the listing covered.
type RepoInfo struct {
	Path  string `json:"path"`
	Name  string `json:"name"`
	Base  string `json:"base,omitempty"`
	Error string `json:"error,omitempty"`
}

// ListResult is the whole answer of GET /api/worktrees.
type ListResult struct {
	Projects  []ProjectRef `json:"projects"`
	Repos     []RepoInfo   `json:"repos"`
	Worktrees []Entry      `json:"worktrees"`
	Rescued   []Rescued    `json:"rescued"` // FT139-01
	// ScanRoots are the Project's explicitly added external scan roots; the
	// discovered worktrees are in External (2026-11-10). Both are empty for
	// the "all projects" view, which can only read.
	ScanRoots     []string        `json:"scanRoots,omitempty"`
	External      []ExternalEntry `json:"external,omitempty"`
	SafeCount     int             `json:"safeCount"`
	PrunableCount int             `json:"prunableCount"`
	Warnings      []string        `json:"warnings,omitempty"`
}

// Errors map to HTTP statuses / CLI exit codes.
var (
	ErrInvalid       = errors.New("请求无效")
	ErrNotWorktree   = errors.New("不是该项目仓库的工作树")
	ErrMainCheckout  = errors.New("主检出不能删除")
	ErrLocked        = errors.New("工作树被锁定")
	ErrRunning       = errors.New("有运行中的 Agent 或终端")
	ErrAdopted       = errors.New("接管的已有工作树，Argo 不删除")
	ErrProtection    = errors.New("无法读取非 Git 保留状态")
	ErrTerminalsFail = errors.New("无法读取运行中的终端")
	ErrTasksFail     = errors.New("无法读取任务记录")
	ErrNotStale      = errors.New("工作树不再陈旧")
	ErrInitializing  = errors.New("工作树正在初始化，等初始化结束再删除")
	// ErrSetupUnknown follows the unreadable-state reason (BG132-01).
	ErrSetupUnknown   = errors.New("暂不删除")
	ErrNotStaleRecord = errors.New("不再是失效记录（目录又出现了或已被清理），请刷新")
	ErrUnreferenced   = errors.New("HEAD 上的提交没有任何分支或标签引用，清理后会丢失；勾选「先保存提交」再清理")
	// ErrNotExternal: the path is not a linked worktree the Project may select
	// (its repository is neither a Project directory nor under a scan root).
	ErrNotExternal = errors.New("不在项目的仓库或扫描根里，不能显示或接管")
)

// maxSquashFiles bounds the files compared for the squash hint.
const maxSquashFiles = 500

// squashMerged compares, in the base, every file the branch changed since the
// merge base: equal everywhere means the branch's result is already there.
// Three read-only git processes; pathspecs are literal, so a file named "*.go"
// is that file. Nothing is written to the repository.
func squashMerged(ctx context.Context, repo, head, base string) bool {
	mb, err := gitTrim(ctx, repo, "merge-base", head, base)
	if err != nil || mb == "" {
		return false
	}
	out, err := gitx.Run(ctx, repo, nil, "diff", "--name-only", "-z", "--no-renames", mb, head)
	if err != nil {
		return false
	}
	var files []string
	for _, f := range strings.Split(string(out), "\x00") {
		if f != "" {
			files = append(files, f)
		}
	}
	if len(files) == 0 || len(files) > maxSquashFiles {
		return false
	}
	_, err = gitx.Run(ctx, repo, nil, append([]string{"--literal-pathspecs", "diff", "--quiet", head, base, "--"}, files...)...)
	return err == nil
}

// fingerprint joins HEAD, the work tree digest and the non-Git snapshot.
func fingerprint(head, digest string, revisions ...string) string {
	return strings.Join(append([]string{head, digest}, revisions...), ":")
}

// ChangedSinceConfirm is returned when the worktree is no longer what the
// user confirmed: a change after the list was read, or one made while the
// archive hook ran. Nothing was deleted; the client confirms Entry again.
type ChangedSinceConfirm struct {
	Entry        Entry
	ExpectedHead string
	ActualHead   string
}

func (e *ChangedSinceConfirm) Error() string {
	if e.ExpectedHead != "" {
		return fmt.Sprintf("HEAD 已变化：确认时 %s，现在 %s；未删除，请重新复核", shortHead(e.ExpectedHead), shortHead(e.ActualHead))
	}
	return "确认之后工作树的文件、提交、进程占用或保留状态有了变化，未删除，请看清后重新确认"
}

func shortHead(head string) string {
	if len(head) > 12 {
		return head[:12]
	}
	if head == "" {
		return "未知"
	}
	return head
}

// ForceRequired is returned when a non-safe worktree was requested without
// --force. The client confirms using Entry first.
type ForceRequired struct {
	Entry Entry
}

func (e *ForceRequired) Error() string {
	reasons := e.Entry.Reasons()
	if e.Entry.Ignored > 0 {
		reasons = append(reasons, fmt.Sprintf("包含 %d 个被 .gitignore 忽略的文件", e.Entry.Ignored))
	}
	if len(reasons) == 0 {
		reasons = []string{"不满足安全删除条件"}
	}
	msg := "需要确认强制删除：" + strings.Join(reasons, "、")
	if len(e.Entry.KeepReasons) > 0 {
		// The caller has to accept these separately: --force covers Git state
		// and .gitignore files, not unsaved editor work, comments or links.
		msg += "。非 Git 保留内容不由 --force 覆盖：确认要连同它们一起删除需显式接受（CLI 加 --ignore-protection），也可先到「工作树管理」复核"
	}
	return msg
}

// Reasons explains why an entry is not safe to delete.
func (e Entry) Reasons() []string {
	var out []string
	if e.Main {
		out = append(out, "主检出")
	}
	if e.Adopted {
		out = append(out, "接管的已有工作树，Argo 不删除")
	}
	if e.Locked {
		out = append(out, "被锁")
	}
	if e.Running {
		out = append(out, "运行中的 Agent/终端")
	}
	if agents := agentOccupants(e.Occupants); len(agents) > 0 {
		out = append(out, "外部 Agent 正在运行："+occupantList(agents))
	} else if others := otherOccupants(e.Occupants); len(others) > 0 {
		out = append(out, fmt.Sprintf("工作树里有 %d 个其他进程：%s", len(others), occupantList(others)))
	}
	if e.OccupantsUnknown {
		out = append(out, "无法判断是否有其他进程占用")
	}
	if e.ProtectionError != "" {
		out = append(out, "非 Git 状态读取失败")
	}
	for _, r := range e.KeepReasons {
		out = append(out, r.Label)
	}
	if e.Initializing && e.setupUnknown != "" {
		out = append(out, "初始化状态未知")
	} else if e.Initializing {
		out = append(out, "正在初始化")
	}
	if e.Missing || e.Prunable {
		out = append(out, "目录已不存在")
	}
	if e.Tracked > 0 {
		out = append(out, fmt.Sprintf("%d 个已跟踪改动", e.Tracked))
	}
	if e.Untracked > 0 {
		out = append(out, fmt.Sprintf("%d 个未跟踪文件", e.Untracked))
	}
	if !e.Merged && !e.Main {
		out = append(out, "分支未合入 base")
	}
	return out
}

type repoRef struct {
	Path         string // checkout used to run git
	Name         string
	ProjectIDs   []string
	ProjectNames []string
}

type listOptions struct {
	onlyPaths   map[string]bool
	skipExtras  bool
	skipMeasure bool
}

// List returns every worktree of every repository in the selected Project.
// projectID "all" (or "") covers every Project; otherwise it must exist.
func (s *Service) List(ctx context.Context, projectID string) (ListResult, error) {
	return s.list(ctx, projectID, listOptions{})
}

func (s *Service) list(ctx context.Context, projectID string, opts listOptions) (ListResult, error) {
	if s.opts.Store == nil {
		return ListResult{}, errors.New("worktrees: Store 未配置")
	}
	list, err := s.selectedProjects(projectID)
	if err != nil {
		return ListResult{}, err
	}
	projects, repos, saved := s.projectRepos(list)
	res := ListResult{Projects: projects, Repos: []RepoInfo{}, Worktrees: []Entry{}, Rescued: []Rescued{}}
	wantExternal := !opts.skipExtras && projectID != "" && projectID != "all" && len(list) > 0
	if len(repos) == 0 && (!wantExternal || (len(list[0].ScanRoots) == 0 && len(list[0].ExternalWorktrees) == 0)) {
		if wantExternal {
			res.ScanRoots = append([]string{}, list[0].ScanRoots...)
		}
		return res, nil
	}
	var warnings []string

	tasks, err := providers.ListTasks()
	tasksUnknown := err != nil
	if err != nil {
		warnings = append(warnings, "读取任务记录失败："+err.Error()+"; 不会把工作树当作空闲")
		tasks = nil
	}
	tasksByPath := tasksForPath(tasks)
	taskMatcher := providers.NewTaskWorktreeMatcher(tasks)
	var terminals []Terminal
	var terr error
	var aliveTerms []aliveTerminal
	if len(repos) > 0 {
		terminals, terr = s.terminals()
		if terr != nil {
			warnings = append(warnings, "读取运行中的终端失败："+terr.Error()+"; 不会把工作树当作空闲")
		}
		aliveTerms = canonicalTerminals(terminals)
	}
	// External worktrees exist only in one Project's scan roots: the "all"
	// view reads no directories and offers no actions there. Judge by the
	// requested id, not the project count — with a single Project, "all" would
	// otherwise resolve to one list and leak its external worktrees.
	if wantExternal {
		ext, extWarnings := s.externalEntriesWithTaskPaths(ctx, list[0], repos, saved, tasksByPath)
		res.ScanRoots = append([]string{}, list[0].ScanRoots...)
		res.External = ext
		warnings = append(warnings, extWarnings...)
	}
	adopted, err := s.opts.Store.AdoptedWorktreePaths()
	if err != nil {
		return ListResult{}, err
	}

	type job struct {
		repo                 repoRef
		raw                  rawWorktree
		baseName, baseCommit string
		commitTimes          map[string]time.Time
		baseCommits          map[string]string
	}
	type repoDiscovery struct {
		info     RepoInfo
		rescued  []Rescued
		jobs     []job
		warnings []string
	}
	discoverOne := func(repo repoRef) repoDiscovery {
		var out repoDiscovery
		raws, err := listRaw(ctx, repo.Path)
		info := RepoInfo{Path: repo.Path, Name: repo.Name}
		if err != nil {
			info.Error = err.Error()
			out.info = info
			out.warnings = append(out.warnings, fmt.Sprintf("仓库 %s 读取失败：%v", repo.Path, err))
			return out
		}
		if opts.onlyPaths != nil {
			filtered := raws[:0]
			for _, raw := range raws {
				if opts.onlyPaths[paths.Canonical(raw.Path)] {
					filtered = append(filtered, raw)
				}
			}
			raws = filtered
			if len(raws) == 0 {
				out.info = info
				return out
			}
		}
		baseName, baseCommit, _ := s.repoBase(ctx, repo.Path)
		info.Base = baseName
		out.info = info
		if !opts.skipExtras {
			if saved, err := rescued(ctx, repo, baseName, baseCommit); err != nil {
				out.warnings = append(out.warnings, fmt.Sprintf("仓库 %s 的保存提交读取失败：%v", repo.Path, err))
			} else {
				out.rescued = saved
			}
		}
		heads := make([]string, 0, len(raws))
		var customBases []string
		seenCustom := map[string]bool{}
		for _, raw := range raws {
			if raw.Head != "" {
				heads = append(heads, raw.Head)
			}
			for _, t := range tasksByPath[paths.Canonical(raw.Path)] {
				if t.Worktree != nil && t.Worktree.Base != "" {
					b := t.Worktree.Base
					if !(b == baseName && baseCommit != "") && !seenCustom[b] {
						seenCustom[b] = true
						customBases = append(customBases, b)
					}
					break
				}
			}
		}
		baseCommits := batchResolveCommits(ctx, repo.Path, customBases)
		commitTimes := batchCommitTimes(ctx, repo.Path, heads)
		out.jobs = make([]job, 0, len(raws))
		for _, raw := range raws {
			out.jobs = append(out.jobs, job{
				repo:        repo,
				raw:         raw,
				baseName:    baseName,
				baseCommit:  baseCommit,
				commitTimes: commitTimes,
				baseCommits: baseCommits,
			})
		}
		return out
	}

	discovered := make([]repoDiscovery, len(repos))
	if len(repos) <= 1 {
		for i, repo := range repos {
			discovered[i] = discoverOne(repo)
		}
	} else {
		rsem := make(chan struct{}, describeWorkers)
		var rwg sync.WaitGroup
		for i, repo := range repos {
			rwg.Add(1)
			rsem <- struct{}{}
			go func(idx int, rp repoRef) {
				defer func() { <-rsem; rwg.Done() }()
				discovered[idx] = discoverOne(rp)
			}(i, repo)
		}
		rwg.Wait()
	}
	var jobs []job
	for _, d := range discovered {
		res.Repos = append(res.Repos, d.info)
		if len(d.rescued) > 0 {
			res.Rescued = append(res.Rescued, d.rescued...)
		}
		if len(d.warnings) > 0 {
			warnings = append(warnings, d.warnings...)
		}
		jobs = append(jobs, d.jobs...)
	}

	protections := map[string]Protection{}
	if s.opts.Protect != nil && len(jobs) > 0 {
		protectPaths := make([]string, 0, len(jobs))
		for _, j := range jobs {
			if !j.raw.Main && !j.raw.Bare {
				protectPaths = append(protectPaths, protectionKey(j.raw.Path))
			}
		}
		if len(protectPaths) > 0 {
			protections = s.opts.Protect(ctx, protectPaths)
		}
	}

	// Every worktree of every repository shares one bounded pool, so a Project
	// with one huge repository and many small ones loads at the same pace.
	worktreePaths := make([]string, len(jobs))
	for i, j := range jobs {
		worktreePaths[i] = filepath.Clean(j.raw.Path)
	}
	// One process scan answers every row; a second scan per row would read
	// /proc hundreds of times. Argo's own terminals' processes are excluded.
	occ := s.scanOccupants(ctx, worktreePaths, terminals, tasksByPath, taskMatcher)
	if occ.err != nil {
		warnings = append(warnings, "无法读取工作树里的进程："+occ.err.Error()+"；占用者显示为「无法判断」，不会当作没有进程")
	}
	entries := make([]Entry, len(jobs))
	sem := make(chan struct{}, describeWorkers)
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			entries[i] = s.describe(ctx, j.repo, j.raw, j.baseName, j.baseCommit, tasksByPath, taskMatcher, aliveTerms, terr, tasksUnknown, occ, protections[protectionKey(j.raw.Path)], adopted, saved, j.commitTimes, j.baseCommits)
		}()
	}
	wg.Wait()
	if !opts.skipMeasure {
		measureAll(ctx, entries, s.opts.SizeTimeout, s.opts.Measure)
	}
	for _, e := range entries {
		if e.Safe {
			res.SafeCount++
		}
		if e.Prunable || e.Missing {
			res.PrunableCount++
		}
	}
	res.Worktrees = append(res.Worktrees, entries...)
	sort.SliceStable(res.Worktrees, func(i, j int) bool {
		a, b := res.Worktrees[i], res.Worktrees[j]
		if a.Repo != b.Repo {
			return a.Repo < b.Repo
		}
		if a.Main != b.Main {
			return a.Main
		}
		return a.Path < b.Path
	})
	res.Warnings = warnings
	return res, nil
}

// selectedProjects resolves the selected Projects: one by ID or every Project.
func (s *Service) selectedProjects(projectID string) ([]workspace.Project, error) {
	if projectID == "" || projectID == "all" {
		return s.opts.Store.Projects()
	}
	p, err := s.opts.Store.GetProject(projectID)
	if err != nil {
		return nil, err
	}
	return []workspace.Project{p}, nil
}

// projectRepos dedupes the Projects' repositories by canonical path and also
// returns every saved root path. Directory children are never read here.
func (s *Service) projectRepos(list []workspace.Project) ([]ProjectRef, []repoRef, map[string]bool) {
	projects := make([]ProjectRef, len(list))
	index := map[string]int{}
	saved := map[string]bool{}
	var repos []repoRef
	for i, p := range list {
		projects[i] = ProjectRef{ID: p.ID, Name: p.Name}
		for _, r := range p.Roots {
			saved[paths.Canonical(r.Path)] = true
			// The display name is the root's own label (the generic labeling
			// already names `<repo>/main` after <repo>); the basename of the
			// checkout is only the fallback.
			var dir, name string
			switch r.Kind {
			case discover.KindMain, discover.KindRepo, "":
				dir, name = r.Path, r.Name
			case discover.KindWorktree:
				dir = r.Repo
				if dir == "" || !filepath.IsAbs(dir) {
					dir = r.Path
				}
				if r.Worktree != "" {
					name, _ = strings.CutSuffix(r.Name, " · "+r.Worktree)
				}
			default: // folder
				continue
			}
			if dir == "" {
				continue
			}
			if name == "" || name == r.Name && r.Kind == discover.KindWorktree {
				name = filepath.Base(dir)
			}
			key := paths.Canonical(dir)
			if j, ok := index[key]; ok {
				if !contains(repos[j].ProjectIDs, p.ID) {
					repos[j].ProjectIDs = append(repos[j].ProjectIDs, p.ID)
					repos[j].ProjectNames = append(repos[j].ProjectNames, p.Name)
				}
				continue
			}
			index[key] = len(repos)
			repos = append(repos, repoRef{Path: dir, Name: name, ProjectIDs: []string{p.ID}, ProjectNames: []string{p.Name}})
		}
	}
	return projects, repos, saved
}

func (s *Service) terminals() ([]Terminal, error) {
	if s.opts.Terminals == nil {
		return nil, nil
	}
	return s.opts.Terminals()
}

// rawWorktree is one block of `git worktree list --porcelain`.
type rawWorktree struct {
	Path        string
	Head        string
	Branch      string // short name
	Detached    bool
	Bare        bool
	Main        bool
	Locked      bool
	LockReason  string
	Prunable    bool
	PruneReason string
}

// Linked is one checkout of `git worktree list`, without any status read.
type Linked struct {
	Path     string
	Head     string
	Branch   string
	Main     bool
	Bare     bool
	Prunable bool
}

// ListLinked runs only `git worktree list --porcelain` in repo: one git
// process, nothing below the checkouts is read.
func ListLinked(ctx context.Context, repo string) ([]Linked, error) {
	raws, err := listRaw(ctx, repo)
	if err != nil {
		return nil, err
	}
	out := make([]Linked, len(raws))
	for i, r := range raws {
		out[i] = Linked{Path: r.Path, Head: r.Head, Branch: r.Branch, Main: r.Main, Bare: r.Bare, Prunable: r.Prunable}
	}
	return out, nil
}

func listRaw(ctx context.Context, repo string) ([]rawWorktree, error) {
	out, err := gitx.Run(ctx, repo, nil, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	return parseRaw(string(out)), nil
}

func parseRaw(out string) []rawWorktree {
	var list []rawWorktree
	var cur *rawWorktree
	flush := func() {
		if cur != nil && cur.Path != "" {
			list = append(list, *cur)
		}
		cur = nil
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			flush()
			continue
		}
		key, val, _ := strings.Cut(line, " ")
		if key == "worktree" {
			flush()
			cur = &rawWorktree{Path: val}
			continue
		}
		if cur == nil {
			continue
		}
		switch key {
		case "HEAD":
			// Git emits an all-zero OID for an unborn worktree; treat it as no commit.
			if !isZeroHash(val) {
				cur.Head = val
			}
		case "branch":
			cur.Branch = strings.TrimPrefix(val, "refs/heads/")
		case "detached":
			cur.Detached = true
		case "bare":
			cur.Bare = true
		case "locked":
			cur.Locked = true
			cur.LockReason = val
		case "prunable":
			cur.Prunable = true
			cur.PruneReason = val
		}
	}
	flush()
	for i := range list {
		// git lists the main (or bare primary) worktree first.
		list[i].Main = i == 0
	}
	return list
}

// repoBase is the repository's default base: origin/HEAD, else local main,
// else master (the same rule the review views use).
func (s *Service) repoBase(ctx context.Context, repo string) (string, string, error) {
	return RepoBase(ctx, repo)
}

// RepoBase resolves a repository's default base branch (origin/HEAD, then
// main, then master) and its commit.
func RepoBase(ctx context.Context, repo string) (string, string, error) {
	if target, err := gitTrim(ctx, repo, "symbolic-ref", "-q", "refs/remotes/origin/HEAD"); err == nil && target != "" {
		candidate := strings.TrimPrefix(target, "refs/remotes/")
		if commit, err := gitTrim(ctx, repo, "rev-parse", "--verify", "--quiet", target+"^{commit}"); err == nil && commit != "" {
			return candidate, commit, nil
		}
	}
	for _, b := range []string{"main", "master"} {
		if commit, err := gitTrim(ctx, repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+b+"^{commit}"); err == nil && commit != "" {
			return b, commit, nil
		}
	}
	return "", "", errors.New("找不到默认基准分支（origin/HEAD、main、master 都不存在）")
}

func isZeroHash(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] != '0' {
			return false
		}
	}
	return true
}

func isHexHash(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// baseCommitCandidates returns the peeled commit specs for ref in precedence
// order: local branch, remote-tracking ref, then bare ref, so a same-named tag
// cannot shadow a branch or remote base. Explicit full refs (refs/...) and
// HEAD are resolved as given.
func baseCommitCandidates(ref string) []string {
	if ref == "" {
		return nil
	}
	if ref == "HEAD" || strings.HasPrefix(ref, "refs/") {
		return []string{ref + "^{commit}"}
	}
	return []string{
		"refs/heads/" + ref + "^{commit}",
		"refs/remotes/" + ref + "^{commit}",
		ref + "^{commit}",
	}
}

// resolveBaseCommit resolves ref to a commit hash, preferring local branches
// and remote-tracking refs over same-named tags.
func resolveBaseCommit(ctx context.Context, repo, ref string) string {
	for _, spec := range baseCommitCandidates(ref) {
		if commit, err := gitTrim(ctx, repo, "rev-parse", "--verify", "--quiet", "--end-of-options", spec); err == nil && isHexHash(commit) {
			return commit
		}
	}
	return ""
}

func batchResolveCommits(ctx context.Context, repo string, bases []string) map[string]string {
	out := make(map[string]string, len(bases))
	if len(bases) == 0 {
		return out
	}
	if len(bases) == 1 {
		out[bases[0]] = resolveBaseCommit(ctx, repo, bases[0])
		return out
	}
	type batchItem struct {
		base  string
		count int
	}
	var items []batchItem
	var stdin strings.Builder
	totalSpecs := 0
	for _, b := range bases {
		if b == "" {
			out[b] = ""
			continue
		}
		if strings.ContainsAny(b, " \t\r\n\x00") {
			out[b] = resolveBaseCommit(ctx, repo, b)
			continue
		}
		cands := baseCommitCandidates(b)
		items = append(items, batchItem{base: b, count: len(cands)})
		for _, spec := range cands {
			stdin.WriteString(spec)
			stdin.WriteByte('\n')
		}
		totalSpecs += len(cands)
	}
	if len(items) == 0 {
		return out
	}
	raw, err := gitx.Run(ctx, repo, []byte(stdin.String()), "cat-file", "--batch-check=%(objecttype) %(objectname)")
	if err != nil {
		for _, item := range items {
			out[item.base] = resolveBaseCommit(ctx, repo, item.base)
		}
		return out
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(raw) == 0 || len(lines) != totalSpecs {
		for _, item := range items {
			out[item.base] = resolveBaseCommit(ctx, repo, item.base)
		}
		return out
	}
	idx := 0
	for _, item := range items {
		commit := ""
		for j := 0; j < item.count; j++ {
			line := lines[idx+j]
			if commit == "" {
				if oid, ok := strings.CutPrefix(strings.TrimSpace(line), "commit "); ok && isHexHash(oid) {
					commit = oid
				}
			}
		}
		out[item.base] = commit
		idx += item.count
	}
	return out
}

// batchCommitTimes reads committer timestamps for all distinct valid heads in
// one `git log --no-walk --ignore-missing --stdin` call. Returns nil on git
// failure so describe can fall back to per-commit `git show`.
func batchCommitTimes(ctx context.Context, repo string, heads []string) map[string]time.Time {
	seen := make(map[string]bool, len(heads))
	var in strings.Builder
	count := 0
	for _, h := range heads {
		if h == "" || isZeroHash(h) || seen[h] {
			continue
		}
		seen[h] = true
		in.WriteString(h)
		in.WriteByte('\n')
		count++
	}
	if count == 0 {
		return map[string]time.Time{}
	}
	out, err := gitx.Run(ctx, repo, []byte(in.String()), "log", "--no-walk", "--ignore-missing", "--format=%H %cI", "--stdin")
	if err != nil {
		return nil
	}
	times := make(map[string]time.Time, count)
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		sha, stamp, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		if ts, err := time.Parse(time.RFC3339, strings.TrimSpace(stamp)); err == nil {
			times[sha] = ts.UTC()
		}
	}
	return times
}

type aliveTerminal struct {
	term   Terminal
	cwdNow string
	cwd    string
}

func canonicalTerminals(terminals []Terminal) []aliveTerminal {
	out := make([]aliveTerminal, 0, len(terminals))
	for _, t := range terminals {
		if !t.Alive {
			continue
		}
		at := aliveTerminal{term: t}
		if t.CwdNow != "" {
			at.cwdNow = paths.Canonical(t.CwdNow)
		}
		if t.CWD != "" {
			at.cwd = paths.Canonical(t.CWD)
		}
		out = append(out, at)
	}
	return out
}

func (t aliveTerminal) coversCanon(root string) bool {
	prefix := root + string(filepath.Separator)
	if t.cwdNow != "" && (t.cwdNow == root || strings.HasPrefix(t.cwdNow, prefix)) {
		return true
	}
	if t.cwd != "" && (t.cwd == root || strings.HasPrefix(t.cwd, prefix)) {
		return true
	}
	return false
}

// describe builds one Entry. Adopted has a single flag with two sources: a
// task's --adopt-worktree record and the page's external 「接管」 record both
// set e.Adopted, so every delete path refuses through the one ErrAdopted
// guard. `saved` marks the Project's own root paths (everything else that is
// not a task checkout is an external, view-only worktree).
func (s *Service) describe(ctx context.Context, repo repoRef, raw rawWorktree, baseName, baseCommit string, tasksByPath map[string][]providers.TaskMeta, taskMatcher *providers.TaskWorktreeMatcher, terminals []aliveTerminal, terminalsErr error, tasksUnknown bool, occ occupancy, protection Protection, adopted, saved map[string]bool, commitTimes map[string]time.Time, baseCommits map[string]string) Entry {
	if s.onDescribe != nil {
		s.onDescribe()
	}
	e := Entry{Repo: repo.Path, RepoName: repo.Name, Path: filepath.Clean(raw.Path), Branch: raw.Branch, Head: raw.Head,
		Main: raw.Main, Detached: raw.Detached, Bare: raw.Bare, Locked: raw.Locked, LockReason: raw.LockReason,
		Prunable: raw.Prunable, PruneReason: raw.PruneReason, Base: baseName, BaseCommit: baseCommit,
		ProjectIDs: repo.ProjectIDs, ProjectNames: repo.ProjectNames,
		Associations: []Association{}}

	canon := paths.Canonical(e.Path)
	tasks := tasksByPath[canon]

	// Determine adoption from all task records and the page's external adoption
	// map before computing Entry.Fingerprint so adoption changes are never
	// missed by the confirmation fingerprint guard.
	if adopted[canon] {
		e.Adopted = true
	}
	baseResolved := false
	for _, t := range tasks {
		if t.Worktree != nil && t.Worktree.Adopted {
			e.Adopted = true
		}
		// Prefer the base a task actually branched from; `task worktree remove`
		// judges merged against that ref, not only the repository default.
		if !baseResolved && t.Worktree != nil && t.Worktree.Base != "" {
			if t.Worktree.Base == baseName && baseCommit != "" {
				// Already matches repository default base.
			} else if baseCommits != nil {
				if commit := baseCommits[t.Worktree.Base]; commit != "" {
					e.Base, e.BaseCommit = t.Worktree.Base, commit
				}
			} else if commit := resolveBaseCommit(ctx, repo.Path, t.Worktree.Base); commit != "" {
				e.Base, e.BaseCommit = t.Worktree.Base, commit
			}
			baseResolved = true
		}
	}

	if st, err := os.Stat(raw.Path); err == nil {
		e.DirModified = st.ModTime().UTC()
	} else if errors.Is(err, os.ErrNotExist) {
		e.Missing = true
	} else {
		e.Error = err.Error()
	}

	if e.BaseCommit != "" && raw.Head != "" {
		if raw.Head == e.BaseCommit {
			e.Merged = true
		} else {
			out, err := gitTrim(ctx, repo.Path, "rev-list", "--left-right", "--count", e.BaseCommit+"..."+raw.Head)
			var behind, ahead int
			var n int
			var scanErr error
			if err == nil {
				n, scanErr = fmt.Sscanf(out, "%d %d", &behind, &ahead)
			}
			if err == nil && scanErr == nil && n == 2 {
				e.Behind, e.Ahead = behind, ahead
				e.Merged = e.Ahead == 0
			} else if _, ancErr := gitTrim(ctx, repo.Path, "merge-base", "--is-ancestor", raw.Head, e.BaseCommit); ancErr == nil {
				e.Merged = true
			}
			if !e.Merged && e.Ahead > 0 {
				e.SquashMerged = squashMerged(ctx, repo.Path, raw.Head, e.BaseCommit)
			}
		}
	} else if e.BaseCommit == "" {
		e.MergeNote = "没有默认基准分支，未判断是否已合入"
	}

	if raw.Head != "" {
		if commitTimes != nil {
			if ts, ok := commitTimes[raw.Head]; ok {
				e.LastCommit = ts
			}
		} else if out, err := gitTrim(ctx, repo.Path, "show", "-s", "--format=%cI", raw.Head); err == nil {
			if ts, err := time.Parse(time.RFC3339, strings.TrimSpace(out)); err == nil {
				e.LastCommit = ts.UTC()
			}
		}
	}

	if (e.Missing || e.Prunable) && !e.Main && raw.Head != "" {
		if ok, err := headReachable(ctx, repo.Path, raw.Head); err != nil || !ok {
			e.Unreferenced = true // unknown counts as unreferenced
		}
	}

	if !e.Missing && !raw.Bare {
		id, idErr := gitx.WorktreeID(raw.Path)
		readStatus := s.opts.ReadStatus
		if readStatus == nil {
			readStatus = gitx.ReadWorkTreeStatus
		}
		st, statusErr := readStatus(ctx, raw.Path, maxChangedFiles, maxIgnoredSamples)
		if idErr != nil {
			e.Error = idErr.Error()
		} else if statusErr != nil && st.Digest == "" {
			e.Error = "读取工作树状态失败：" + statusErr.Error()
		} else {
			e.Tracked, e.Untracked = st.Tracked, st.Untracked
			e.Changed = st.Changed
			e.ChangedMore = e.Tracked+e.Untracked > len(e.Changed)
			e.Ignored = st.Ignored
			e.IgnoredSample = st.IgnoredTop
			e.checkoutID = id
			e.Fingerprint = fingerprint(raw.Head, st.Digest, id, raw.Branch, protectionRevision(protection), fmt.Sprint(e.Adopted), occupancyRevision(occ.byPath[e.Path], occ.err != nil))
			if statusErr != nil {
				// A conservative Git snapshot may come with a shared-config error.
				// Keep the fingerprint for the more specific setup-unknown refusal.
				e.Error = "读取工作树状态失败：" + statusErr.Error()
			}
		}
		// A partial checkout names its directory set. A read failure only
		// leaves the line off: the Git state above is what removal judges.
		if sparse, err := gitx.SparseDirs(ctx, raw.Path); err == nil {
			e.Sparse = sparse
		}
	}

	seenTasks := make(map[string]bool, len(tasks))
	for _, t := range tasks {
		seenTasks[t.ID] = true
		// A queued task owns its checkout just as much as a running one: it
		// will start there as soon as a slot or dependency frees. Removing it
		// would make the queue fail at dispatch time.
		running := providers.TaskWorking(t) || t.Status == providers.TaskQueued || providers.CheckInProgress(t)
		if providers.CheckInProgress(t) && (t.Worktree == nil || t.Worktree.RemovedAt == nil) {
			e.CheckBusy = true
		}
		status := t.Status
		if t.Worktree != nil && t.Worktree.RemovedAt != nil {
			status = "worktreeRemoved"
		}
		label := t.Name
		if label == "" {
			label = t.ID
		}
		e.Associations = append(e.Associations, Association{
			Kind: "task", ID: t.ID, Label: label, Status: status,
			Running: running, Dispatched: t.Run != "",
		})
		if t.Race != nil {
			e.Associations = append(e.Associations, Association{
				Kind: "race", ID: t.Race.ID, Label: "同题对比 " + t.Race.ID + " · " + t.Race.Member,
				Status: status, Running: running,
			})
		}
	}
	// Non-owning active/queued/checking tasks that target this checkout via -w,
	// WriteRoot, or --add-dir keep the worktree in use without altering its
	// ownership metadata (Adopted, Base, External, or worktreeRemoved status).
	for _, use := range taskMatcher.MatchCanon(canon) {
		t := use.Task
		if seenTasks[t.ID] {
			if use.CheckBusy {
				e.CheckBusy = true
			}
			continue
		}
		seenTasks[t.ID] = true
		if use.CheckBusy {
			e.CheckBusy = true
		}
		label := t.Name
		if label == "" {
			label = t.ID
		}
		e.Associations = append(e.Associations, Association{
			Kind: "task", ID: t.ID, Label: label, Status: t.Status,
			Running: true, Dispatched: t.Run != "",
		})
	}
	// External: not a Project directory and not any task's checkout.
	if !e.Main && len(tasks) == 0 && !saved[canon] {
		e.External = true
	}
	if terminalsErr == nil {
		for _, at := range terminals {
			if !at.coversCanon(canon) {
				continue
			}
			term := at.term
			kind := "terminal"
			label := term.Title
			if label == "" {
				label = term.ID
			}
			if term.AgentRun != "" {
				kind = "agent"
				if term.AgentProfile != "" {
					label += "（" + term.AgentProfile + "）"
				}
			}
			e.Associations = append(e.Associations, Association{Kind: kind, ID: term.ID, Label: label, Running: true})
		}
	}
	// Processes outside Argo (a hand-typed CLI, a script, another terminal
	// multiplexer). A live Agent is a hard refusal like Argo's own; any other
	// process only makes the row unsafe, so a delete needs force.
	if occ.err != nil {
		e.OccupantsUnknown = true
	}
	if list := occ.byPath[e.Path]; len(list) > 0 {
		e.Occupants = list
		for _, o := range list {
			e.Associations = append(e.Associations, Association{Kind: "external", ID: fmt.Sprint(o.PID), Label: o.Text(), Running: o.Agent})
		}
	}
	for _, a := range e.Associations {
		if a.Running {
			e.Running = true
			break
		}
	}

	if !e.Main && s.opts.SetupBusy != nil {
		if busy, err := s.opts.SetupBusy(raw.Path); busy {
			e.Initializing = true
			if err != nil {
				e.setupUnknown = err.Error()
			}
		}
	}
	// Adopted (task record or page 「接管」) forces GitSafe/Safe/Stale false via
	// the !e.Adopted term below; the delete routes refuse it with ErrAdopted
	// before any state-based decision, and Reasons() names the takeover.
	e.KeepReasons = protection.Reasons
	e.ProtectionError = protection.Error
	e.GitSafe = !e.Main && !e.Bare && !e.Missing && !e.Prunable && !e.Locked && !e.Running && !e.Initializing && !e.Adopted &&
		e.Tracked == 0 && e.Untracked == 0 && e.Merged && e.Error == "" && e.BaseCommit != "" && len(e.Occupants) == 0 && !e.OccupantsUnknown
	e.Safe = e.GitSafe && len(e.KeepReasons) == 0 && e.ProtectionError == ""
	if !e.Main && (terminalsErr != nil || tasksUnknown) {
		e.GitSafe = false
		e.Safe = false
		if terminalsErr != nil {
			e.Unremovable = "无法读取运行中的终端，不能确认安全"
		} else {
			e.Unremovable = "无法读取任务记录，不能确认空闲"
		}
		return e
	}
	if !e.Safe {
		e.Unremovable = strings.Join(e.Reasons(), "、")
		if e.Main {
			e.Unremovable = "主检出，不能删除"
		}
	}
	e.GitStale = e.GitSafe && s.idle(e.LastCommit) && s.idle(e.DirModified)
	e.Stale = e.Safe && e.GitStale
	return e
}

// idle reports a known time at least StaleAge ago. An unknown time (an
// unreadable commit date) is never idle.
func (s *Service) idle(t time.Time) bool {
	if t.IsZero() {
		return false
	}
	now := time.Now()
	if s.opts.Now != nil {
		now = s.opts.Now()
	}
	return now.Sub(t) >= StaleAge
}

func covers(t Terminal, worktree string) bool {
	return coversCanon(t, paths.Canonical(worktree))
}

func coversCanon(t Terminal, root string) bool {
	prefix := root + string(filepath.Separator)
	for _, c := range []string{t.CwdNow, t.CWD} {
		if c == "" {
			continue
		}
		p := paths.Canonical(c)
		if p == root || strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

// occupancy is one process scan shared by every entry of a listing (or by the
// single entry a removal looks up).
type occupancy struct {
	byPath map[string][]Occupant
	err    error
}

func (s *Service) scanOccupants(ctx context.Context, scanPaths []string, terminals []Terminal, tasksByPath map[string][]providers.TaskMeta, taskMatcher *providers.TaskWorktreeMatcher) occupancy {
	if len(scanPaths) == 0 {
		return occupancy{}
	}
	if s.opts.Occupants == nil {
		return occupancy{err: errOccupantsUnsupported}
	}
	var exclude []int
	seenExclude := map[int]bool{}
	addExclude := func(pid int) {
		if pid > 0 && !seenExclude[pid] {
			seenExclude[pid] = true
			exclude = append(exclude, pid)
		}
	}
	for _, t := range terminals {
		if t.Alive {
			addExclude(t.PID)
		}
	}
	// Argo's own task/race trees are not outside occupants when the task is
	// actually represented as an association for at least one scanned worktree.
	// Unmatched tasks (e.g. a readonly task in a parent directory whose child
	// cds into a worktree) are never hidden from OccupantScanner.
	seenTask := map[string]bool{}
	excludeTask := func(t providers.TaskMeta) {
		if seenTask[t.ID] {
			return
		}
		seenTask[t.ID] = true
		if !providers.TaskWorking(t) && t.Status != providers.TaskQueued && !providers.CheckInProgress(t) {
			return
		}
		for _, pid := range providers.TaskOccupantExclude(t) {
			addExclude(pid)
		}
	}
	for _, p := range scanPaths {
		canon := paths.Canonical(p)
		for _, t := range tasksByPath[canon] {
			excludeTask(t)
		}
		for _, use := range taskMatcher.MatchCanon(canon) {
			excludeTask(use.Task)
		}
	}
	byPath, err := s.opts.Occupants(ctx, scanPaths, exclude)
	return occupancy{byPath: byPath, err: err}
}

func agentOccupants(list []Occupant) []Occupant {
	var out []Occupant
	for _, o := range list {
		if o.Agent {
			out = append(out, o)
		}
	}
	return out
}

func otherOccupants(list []Occupant) []Occupant {
	var out []Occupant
	for _, o := range list {
		if !o.Agent {
			out = append(out, o)
		}
	}
	return out
}

func occupantList(list []Occupant) string {
	parts := make([]string, len(list))
	for i, o := range list {
		parts[i] = o.Text()
	}
	return strings.Join(parts, "、")
}

// tasksForPath indexes task records by their worktree path. Listing stays
// read-only: TaskRunning checks the recorded runner/process identity instead
// of reconciling (and possibly signalling) a stale task.
func tasksForPath(tasks []providers.TaskMeta) map[string][]providers.TaskMeta {
	out := map[string][]providers.TaskMeta{}
	var canon map[string]string
	for _, t := range tasks {
		if t.Worktree == nil || t.Worktree.Path == "" {
			continue
		}
		raw := t.Worktree.Path
		key, ok := canon[raw]
		if !ok {
			key = paths.Canonical(raw)
			if canon == nil {
				canon = make(map[string]string, 32)
			}
			canon[raw] = key
		}
		out[key] = append(out[key], t)
	}
	return out
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func gitTrim(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := gitx.Run(ctx, dir, nil, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// measureAll fills sizes concurrently with a per-worktree timeout. Missing
// directories stay unknown rather than reporting 0.
func measureAll(ctx context.Context, entries []Entry, timeout time.Duration, measure func(context.Context, string) (int64, error)) {
	sem := make(chan struct{}, sizeWorkers)
	var wg sync.WaitGroup
	for i := range entries {
		e := &entries[i]
		if e.Missing || e.Bare {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				e.SizeNote = "计算超时，未计算"
				return
			}
			defer func() { <-sem }()
			cctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			type sizeResult struct {
				size int64
				err  error
			}
			done := make(chan sizeResult, 1)
			go func() {
				var size int64
				var err error
				if measure != nil {
					size, err = measure(cctx, e.Path)
				} else {
					size, err = walkSize(cctx, e.Path)
				}
				done <- sizeResult{size: size, err: err}
			}()
			var size int64
			var err error
			select {
			case r := <-done:
				size, err = r.size, r.err
			case <-cctx.Done():
				err = cctx.Err()
			}
			switch {
			case err == nil:
				e.SizeBytes = &size
			case errors.Is(err, context.DeadlineExceeded):
				e.SizeNote = "计算超时，未计算"
			case errors.Is(err, errTooLarge):
				e.SizeNote = "文件太多，未计算"
			default:
				e.SizeNote = "无法计算：" + err.Error()
			}
		}()
	}
	wg.Wait()
}

var errTooLarge = errors.New("too many files")

// maxSizeFiles bounds one directory walk. A checkout with more files than
// this reports "文件太多" instead of spending minutes.
const maxSizeFiles = 200000

func walkSize(ctx context.Context, root string) (int64, error) {
	var total int64
	files := 0
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
				return nil
			}
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
				return nil
			}
			return err
		}
		if info.Mode().IsRegular() {
			total += info.Size()
			files++
			if files > maxSizeFiles {
				return errTooLarge
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}
