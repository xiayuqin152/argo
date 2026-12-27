package checkpoints

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"

	"loom/internal/gitx"
	"loom/internal/imageinfo"
	"loom/internal/paths"
	"loom/internal/workspace"
)

// FileChange is one path in a restore plan, relative to its repository.
type FileChange struct {
	Path   string `json:"path"`   // absolute
	Rel    string `json:"rel"`    // repository-relative (slash separated)
	Status string `json:"status"` // M, D, A, T relative to the checkpoint
}

// SkippedFile is a path the restore plan deliberately leaves alone.
type SkippedFile struct {
	Repo   string `json:"repo,omitempty"`
	Path   string `json:"path,omitempty"`
	Rel    string `json:"rel"`
	Reason string `json:"reason"`
}

// RepoPlan is the plan of one repository.
type RepoPlan struct {
	Root    string        `json:"root"`
	Path    string        `json:"path"`
	Name    string        `json:"name"`
	Rewrite []FileChange  `json:"rewrite"` // restore the checkpoint version
	Delete  []FileChange  `json:"delete"`  // absent from the checkpoint
	Skipped []SkippedFile `json:"skipped,omitempty"`
	// Head is set when HEAD or the branch moved since the checkpoint. A
	// restore never moves either; the commits stay.
	Head *HeadDrift `json:"head,omitempty"`
	// Staged lists the paths (in the restore scope) whose staged content
	// differs from the checkpoint's; Status is relative to the checkpoint's
	// index. Restoring leaves them staged unless resetIndex is asked for.
	Staged []StagedChange `json:"staged"`
	// IndexUnknown: the checkpoint (or the current snapshot) has no index
	// tree, so Staged cannot be computed and the index cannot be reset.
	IndexUnknown bool `json:"indexUnknown,omitempty"`

	target   Repo     // includes the checkout observed for a legacy checkpoint
	root     *os.Root // held only while executing a restore
	observed map[string]os.FileInfo
	skipWT   map[string]bool // absent CE_SKIP_WORKTREE paths in Rewrite to clear on materialization
}

// HeadDrift is HEAD and the branch at the checkpoint (From*) and now (To*).
type HeadDrift struct {
	From       string `json:"from"`
	To         string `json:"to"`
	FromBranch string `json:"fromBranch,omitempty"`
	ToBranch   string `json:"toBranch"`
	// BranchChanged is false when the checkpoint did not record its branch.
	BranchChanged bool `json:"branchChanged"`
	// Ahead is the number of commits in From..To when From is an ancestor of
	// To (HEAD only moved forward); -1 otherwise (reset, rebase, another
	// branch, an unborn branch on either side).
	Ahead int `json:"ahead"`
}

// StagedChange is one index entry that differs from the checkpoint's.
// Carried means it also differs from the current HEAD: the next commit
// would record it.
type StagedChange struct {
	FileChange
	Carried bool `json:"carried"`
}

// Plan is the confirmation material of one restore. Nothing has been changed.
type Plan struct {
	Checkpoint Checkpoint `json:"checkpoint"`
	Repos      []RepoPlan `json:"repos"`
	Warnings   []Warning  `json:"warnings,omitempty"`
	Files      int        `json:"files"`   // rewrite + delete
	Skipped    int        `json:"skipped"` // deliberately untouched paths
	Staged     int        `json:"staged"`  // index entries resetIndex would reset
	HeadMoved  bool       `json:"headMoved"`
	// scopes is the path filter per repository top level (nil: everything).
	scopes map[string]scope
}

// Failure is one path that could not be restored. Index marks a failed
// index reset of that path (its working tree file is reported separately).
type Failure struct {
	Repo  string `json:"repo"`
	Path  string `json:"path"`
	Rel   string `json:"rel"`
	Err   string `json:"error"`
	Index bool   `json:"index,omitempty"`
}

// RestoreResult reports exactly what was changed and what failed.
type RestoreResult struct {
	Checkpoint    Checkpoint   `json:"checkpoint"`
	PreCheckpoint Checkpoint   `json:"preCheckpoint"`
	PreUnchanged  bool         `json:"preUnchanged"`
	Empty         bool         `json:"empty"`
	Rewritten     []FileChange `json:"rewritten,omitempty"`
	Deleted       []FileChange `json:"deleted,omitempty"`
	// Unstaged lists the index entries reset to the checkpoint's staged
	// content (only with resetIndex).
	Unstaged []FileChange  `json:"unstaged,omitempty"`
	Failed   []Failure     `json:"failed,omitempty"`
	Warnings []Warning     `json:"warnings,omitempty"`
	Skipped  []SkippedFile `json:"skipped,omitempty"`
	// Unconfirmed: paths that entered the plan after the confirmation; the
	// restore left them alone (「未处理：确认后新出现的文件」).
	Unconfirmed []Unconfirmed `json:"unconfirmed,omitempty"`
}

// Failures reports whether any path failed.
func (r RestoreResult) Failures() bool { return len(r.Failed) > 0 }

// PlanRestore computes what restoring cpID would rewrite or delete. repo and
// paths narrow the scope: repo may be a workspace root path or the
// repository top level; each path is a file or a directory (everything below
// it), absolute or relative to the one selected repository. Nothing is
// modified.
func (s *Service) PlanRestore(wsID, cpID, repo string, paths []string) (Plan, error) {
	return s.PlanRestoreContext(context.Background(), wsID, cpID, repo, paths)
}

// PlanRestoreContext is PlanRestore with a caller-provided context.
func (s *Service) PlanRestoreContext(ctx context.Context, wsID, cpID, repo string, paths []string) (Plan, error) {
	if err := ctx.Err(); err != nil {
		return Plan{}, err
	}
	w, err := s.ws.Get(wsID)
	if err != nil {
		return Plan{}, err
	}
	unlockGC := s.rlockGC()
	defer unlockGC()
	unlock := s.lock(wsID)
	defer unlock()
	if err := ctx.Err(); err != nil {
		return Plan{}, err
	}
	return s.planLocked(ctx, w, cpID, repo, paths, true)
}

func (s *Service) planLocked(ctx context.Context, w workspace.Workspace, cpID, repo string, paths []string, withWarnings bool) (Plan, error) {
	cp, err := s.getLocked(w.ID, cpID)
	if err != nil {
		return Plan{}, err
	}
	repos, err := findRepo(cp, repo)
	if err != nil {
		return Plan{}, err
	}
	repos, scopes, err := scopeRepos(repos, paths)
	if err != nil {
		return Plan{}, err
	}
	plans, err := s.planRepos(ctx, cp, repos, scopes)
	if err != nil {
		return Plan{}, err
	}
	p := Plan{Checkpoint: cp, Repos: plans, scopes: scopes}
	for _, rp := range plans {
		p.Files += len(rp.Rewrite) + len(rp.Delete)
		p.Skipped += len(rp.Skipped)
		p.Staged += len(rp.Staged)
		p.HeadMoved = p.HeadMoved || rp.Head != nil
	}
	if withWarnings {
		if err := ctx.Err(); err != nil {
			return Plan{}, err
		}
		if p.Warnings, err = s.agentWarnings(w, repos); err != nil {
			return Plan{}, err
		}
	}
	return p, nil
}

// findRepo selects cp's repositories by the API's repo value.
func findRepo(cp Checkpoint, value string) ([]Repo, error) {
	if value == "" {
		return cp.Repos, nil
	}
	clean := filepath.Clean(value)
	for _, r := range cp.Repos {
		if filepath.Clean(r.Root) == clean || filepath.Clean(r.Path) == clean {
			return []Repo{r}, nil
		}
	}
	return nil, fmt.Errorf("%w：检查点里没有仓库 %s", ErrInvalid, value)
}

// relPath resolves a path filter against repository repo: "" is the whole
// repository.
func relPath(repo string, path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("%w：路径不能为空", ErrInvalid)
	}
	if filepath.IsAbs(path) {
		rel, err := filepath.Rel(repo, filepath.Clean(path))
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("%w：文件不在仓库内：%s", ErrInvalid, path)
		}
		if rel == "." {
			return "", nil
		}
		return filepath.ToSlash(rel), nil
	}
	clean := filepath.Clean(path)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.IsAbs(clean) {
		return "", fmt.Errorf("%w：文件不在仓库内：%s", ErrInvalid, path)
	}
	if clean == "." {
		return "", nil
	}
	return filepath.ToSlash(clean), nil
}

// scope is the restore filter of one repository: nil means everything;
// otherwise a path is in scope when it equals an entry or lies below one
// (an entry "" is the whole repository).
type scope []string

func (sc scope) has(name string) bool {
	if sc == nil {
		return true
	}
	for _, p := range sc {
		if p == "" || name == p || strings.HasPrefix(name, p+"/") {
			return true
		}
	}
	return false
}

// overlapsUnit reports whether any file of a skipped unit can be in scope:
// for a directory, a path at, above or below it; for a loose unit, the
// directory itself, one above it, or one of its direct files.
func (sc scope) overlapsUnit(d SkippedDir) bool {
	if sc == nil {
		return true
	}
	for _, p := range sc {
		if p == "" || p == d.Dir || d.Dir != "" && strings.HasPrefix(d.Dir, p+"/") {
			return true
		}
		if d.Loose {
			parent := ""
			if i := strings.LastIndexByte(p, '/'); i >= 0 {
				parent = p[:i]
			}
			if parent == d.Dir {
				return true
			}
		} else if d.Dir == "" || strings.HasPrefix(p, d.Dir+"/") {
			return true
		}
	}
	return false
}

// scopeRepos narrows repos by paths. An absolute path selects the innermost
// repository containing it; a relative path needs exactly one repository.
// With paths, repositories none of them falls in are left out of the plan.
func scopeRepos(repos []Repo, paths []string) ([]Repo, map[string]scope, error) {
	if len(paths) == 0 {
		return repos, nil, nil
	}
	scopes := map[string]scope{}
	for _, p := range paths {
		var owner *Repo
		if filepath.IsAbs(p) {
			clean := filepath.Clean(p)
			for i := range repos {
				r := &repos[i]
				if clean == r.Path || strings.HasPrefix(clean, r.Path+string(filepath.Separator)) {
					if owner == nil || len(r.Path) > len(owner.Path) {
						owner = r
					}
				}
			}
			if owner == nil {
				return nil, nil, fmt.Errorf("%w：路径不在检查点的仓库里：%s", ErrInvalid, p)
			}
		} else {
			if len(repos) != 1 {
				return nil, nil, fmt.Errorf("%w：检查点有 %d 个仓库，相对路径需要同时指定仓库：%s", ErrInvalid, len(repos), p)
			}
			owner = &repos[0]
		}
		rel, err := relPath(owner.Path, p)
		if err != nil {
			return nil, nil, err
		}
		scopes[owner.Path] = append(scopes[owner.Path], rel)
	}
	var out []Repo
	for _, r := range repos {
		if scopes[r.Path] != nil {
			out = append(out, r)
		}
	}
	return out, scopes, nil
}

// planRepos computes rewrite/delete lists for the selected repositories.
func (s *Service) planRepos(ctx context.Context, cp Checkpoint, repos []Repo, scopes map[string]scope) ([]RepoPlan, error) {
	if len(repos) == 0 {
		return []RepoPlan{}, nil
	}
	if len(repos) == 1 {
		rp, err := s.planRepo(ctx, repos[0], scopes[repos[0].Path])
		if err != nil {
			return nil, err
		}
		return []RepoPlan{rp}, nil
	}
	subCtx, subCancel := context.WithCancel(ctx)
	defer subCancel()
	plans := make([]RepoPlan, len(repos))
	errs := make([]error, len(repos))
	var errMu sync.Mutex
	var triggered bool
	runRepoWorkers(subCtx, len(repos), func(i int) {
		r := repos[i]
		rp, err := s.planRepo(subCtx, r, scopes[r.Path])
		if err != nil {
			errMu.Lock()
			if !(triggered && ctx.Err() == nil && errors.Is(err, context.Canceled)) {
				errs[i] = err
				if !triggered {
					triggered = true
					subCancel()
				}
			}
			errMu.Unlock()
			return
		}
		plans[i] = rp
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return plans, nil
}

func (r Repo) currentCheckout() (string, error) {
	// A former checkout can now be a plain directory inside another repo.
	// Do not let the snapshot add that directory to its parent.
	info, err := os.Lstat(r.Path)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("%w：仓库目录不可用：%s", ErrBusy, r.Root)
	}
	gd, common, ok := gitx.Dirs(r.Path)
	if !ok || !gitx.IsGitDir(gd, common) {
		return "", fmt.Errorf("%w：仓库目录不可用：%s", ErrBusy, r.Root)
	}
	id, err := gitx.WorktreeIDFromDirs(r.Path, gd, common)
	if err != nil || r.CheckoutID != "" && r.CheckoutID != id || r.CommonDir != "" && !paths.SameDir(r.CommonDir, common) {
		return "", fmt.Errorf("%w：工作树 %s 已改变", ErrUnsafe, r.Path)
	}
	return id, nil
}

func (s *Service) planRepo(ctx context.Context, r Repo, sc scope) (RepoPlan, error) {
	// Bind old records for this operation only.
	id, err := r.currentCheckout()
	if err != nil {
		return RepoPlan{}, err
	}
	r.CheckoutID = id
	snap, err := s.snapshot(ctx, r.Path, false)
	if err != nil {
		var busy *busyError
		if errors.As(err, &busy) {
			return RepoPlan{}, fmt.Errorf("%w：%s：%s", ErrBusy, r.Name, busy.Reason)
		}
		return RepoPlan{}, fmt.Errorf("%s：%w", r.Name, err)
	}
	if snap.CheckoutID != id {
		return RepoPlan{}, fmt.Errorf("%w：工作树 %s 已改变", ErrUnsafe, r.Path)
	}
	out, err := s.git(ctx, r.Path, nil, nil, "diff-tree", "-r", "-z", "--name-status", "--no-renames", r.Tree, snap.Tree)
	if err != nil {
		return RepoPlan{}, fmt.Errorf("%s：%w", r.Name, err)
	}
	fields := splitZ(out)
	rp := RepoPlan{Root: r.Root, Path: r.Path, Name: r.Name, target: r, Rewrite: []FileChange{}, Delete: []FileChange{}, Skipped: []SkippedFile{}}
	currentOversize := map[string]bool{}
	for _, name := range snap.Oversize {
		currentOversize[name] = true
	}
	checkpointSkipped := map[string]bool{}
	for _, name := range r.SkippedFiles {
		checkpointSkipped[name] = true
	}
	skipped := map[string]SkippedFile{}
	skip := func(name, reason string) {
		name = filepath.ToSlash(name)
		if !sc.has(name) {
			return
		}
		if prev, ok := skipped[name]; ok {
			prev.Reason += "；" + reason
			skipped[name] = prev
			return
		}
		skipped[name] = SkippedFile{Repo: r.Name, Path: filepath.Join(r.Path, filepath.FromSlash(name)), Rel: name, Reason: reason}
	}
	for _, name := range snap.Oversize {
		skip(name, fmt.Sprintf("当前文件超过 %s，未被记录，恢复不会改动它", sizeLabel(s.maxFileSize)))
	}
	for _, name := range r.SkippedFiles {
		skip(name, "创建检查点时文件超过上限，未被记录，无法恢复")
	}
	for _, name := range snap.Secrets {
		skip(name, "疑似密钥文件，检查点不记录它，恢复不会改动它")
	}
	for _, name := range r.SkippedSecrets {
		checkpointSkipped[name] = true
		skip(name, "创建检查点时是疑似密钥文件，未被记录，无法恢复，也不会被删除")
	}
	// A skipped untracked directory is one entry, not one per file.
	skipDir := func(d SkippedDir, reason string) {
		if !sc.overlapsUnit(d) {
			return
		}
		name := d.Dir + "/"
		if d.Dir == "" {
			name = "./"
		}
		what := "未跟踪目录"
		if d.Loose {
			what = "目录里直接的未跟踪文件"
		}
		skipped["\x00"+name] = SkippedFile{Repo: r.Name, Path: filepath.Join(r.Path, filepath.FromSlash(d.Dir)), Rel: name,
			Reason: fmt.Sprintf("%s共 %s、%d 个文件，%s；建议加入 .gitignore", what, sizeLabelApprox(d.Bytes), d.Files, reason)}
	}
	for _, d := range snap.SkippedDirs {
		skipDir(d, "当前超过未跟踪总量上限，未被记录，恢复不会改动它们")
	}
	for _, d := range r.SkippedDirs {
		skipDir(d, "创建检查点时超过未跟踪总量上限，未被记录，无法恢复，也不会被删除")
	}
	rp.Staged = []StagedChange{}
	var rawStaged []StagedChange
	if r.Index == "" || snap.Index == "" {
		rp.IndexUnknown = true
	} else if r.Index != snap.Index {
		rawStaged, err = s.stagedChanges(ctx, r.Path, r.Index, snap.Index, snap.Head, sc)
		if err != nil {
			return RepoPlan{}, fmt.Errorf("%s：%w", r.Name, err)
		}
	}
	candidateRels := make([]string, 0, len(fields)/2+len(rawStaged))
	for i := 0; i+1 < len(fields); i += 2 {
		if sc.has(fields[i+1]) {
			candidateRels = append(candidateRels, fields[i+1])
		}
	}
	for _, c := range rawStaged {
		candidateRels = append(candidateRels, c.Rel)
	}
	skipWT, sparseExcluded, err := s.absentSparseState(ctx, r.Path, snap.GitDir, snap.CommonDir, r.Tree, candidateRels)
	if err != nil {
		return RepoPlan{}, fmt.Errorf("%s：%w", r.Name, err)
	}
	var absentSparseRewrite []string
	if len(skipWT) > 0 || len(sparseExcluded) > 0 {
		for i := 0; i+1 < len(fields); i += 2 {
			status, name := fields[i], fields[i+1]
			if status != "A" && sc.has(name) && (skipWT[name] || sparseExcluded[name]) {
				absentSparseRewrite = append(absentSparseRewrite, name)
			}
		}
	}
	var cpWorktreeChanged map[string]bool
	if len(absentSparseRewrite) > 0 {
		cpWorktreeChanged, err = s.checkpointWorktreeChangedPaths(ctx, r.Path, r.Head, r.Index, r.Tree, absentSparseRewrite)
		if err != nil {
			return RepoPlan{}, fmt.Errorf("%s：%w", r.Name, err)
		}
	}
	var rewriteSkipWT map[string]bool
	for i := 0; i+1 < len(fields); i += 2 {
		status, name := fields[i], fields[i+1]
		if !sc.has(name) {
			continue
		}
		// Absent out-of-cone sparse-checkout entries representing pure HEAD
		// drift must neither appear as phantom deletions nor be materialized
		// onto disk outside the cone. Entries the checkpoint itself modified
		// or added relative to r.Head/r.Index remain restorable.
		if skipWT[name] || sparseExcluded[name] {
			if status == "A" || !cpWorktreeChanged[name] {
				continue
			}
		}
		// The invariant: a restore may only touch paths whose current
		// content the pre-restore checkpoint fully recorded, and may only
		// delete paths the target checkpoint definitely did not contain.
		// The oversize and skipped-directory sets violate one of those.
		if currentOversize[name] || snap.Excluded[name] {
			continue
		}
		if status == "A" && checkpointSkipped[name] {
			continue
		}
		if _, ok := inSkippedUnit(name, r.SkippedDirs); ok && status == "A" {
			continue
		}
		change := FileChange{Path: filepath.Join(r.Path, filepath.FromSlash(name)), Rel: name, Status: status}
		switch status {
		case "A":
			rp.Delete = append(rp.Delete, change)
		default: // M, D, T, C
			rp.Rewrite = append(rp.Rewrite, change)
			if skipWT[name] {
				if rewriteSkipWT == nil {
					rewriteSkipWT = map[string]bool{}
				}
				rewriteSkipWT[name] = true
			}
		}
	}
	rp.skipWT = rewriteSkipWT
	rp.Staged, _, err = s.filterStagedSparseWithState(ctx, r.Path, r.Head, r.Index, rawStaged, skipWT, sparseExcluded)
	if err != nil {
		return RepoPlan{}, fmt.Errorf("%s：%w", r.Name, err)
	}
	for _, s := range skipped {
		rp.Skipped = append(rp.Skipped, s)
	}
	sortChanges(rp.Rewrite)
	sortChanges(rp.Delete)
	sortSkipped(rp.Skipped)
	if rp.Head = headDrift(r, snap); rp.Head != nil {
		ahead, err := s.commitsAhead(ctx, r.Path, rp.Head.From, rp.Head.To)
		if err != nil {
			return RepoPlan{}, fmt.Errorf("%s：%w", r.Name, err)
		}
		rp.Head.Ahead = ahead
	}
	return rp, nil
}

// headDrift compares the checkpoint's HEAD and branch with the current ones.
func headDrift(r Repo, now snapshot) *HeadDrift {
	branchChanged := r.Branch != "" && r.Branch != now.Branch
	if r.Head == now.Head && !branchChanged {
		return nil
	}
	return &HeadDrift{From: r.Head, To: now.Head, FromBranch: r.Branch, ToBranch: now.Branch, BranchChanged: branchChanged, Ahead: -1}
}

// commitsAhead counts from..to when from is an ancestor of to, else -1.
func (s *Service) commitsAhead(ctx context.Context, repo, from, to string) (int, error) {
	if from == "" || to == "" || from == to {
		return -1, nil
	}
	if _, err := s.git(ctx, repo, nil, nil, "merge-base", "--is-ancestor", from, to); err != nil {
		if ctx.Err() != nil {
			return -1, ctx.Err()
		}
		return -1, nil
	}
	n, err := s.gitText(ctx, repo, "rev-list", "--count", from+".."+to)
	if err != nil {
		if ctx.Err() != nil {
			return -1, ctx.Err()
		}
		return -1, nil
	}
	count, err := strconv.Atoi(n)
	if err != nil {
		return -1, nil
	}
	return count, nil
}

// stagedChanges lists the index entries that differ between tree from (the
// checkpoint's index) and to (the current index), within scope sc. Carried
// is set where to also differs from head's tree, i.e. the next commit would
// record the entry; on an unborn branch every staged entry is carried.
func (s *Service) stagedChanges(ctx context.Context, repo, from, to, head string, sc scope) ([]StagedChange, error) {
	diff := func(a, b string) ([]string, error) {
		out, err := s.git(ctx, repo, nil, nil, "diff-tree", "-r", "-z", "--name-status", "--no-renames", a, b)
		return splitZ(out), err
	}
	fields, err := diff(from, to)
	if err != nil {
		return nil, err
	}
	var carried map[string]bool
	if head != "" {
		headFields, err := diff(head+"^{tree}", to)
		if err != nil {
			return nil, err
		}
		carried = map[string]bool{}
		for i := 0; i+1 < len(headFields); i += 2 {
			carried[headFields[i+1]] = true
		}
	}
	out := []StagedChange{}
	for i := 0; i+1 < len(fields); i += 2 {
		status, name := fields[i], fields[i+1]
		if !sc.has(name) {
			continue
		}
		out = append(out, StagedChange{
			FileChange: FileChange{Path: filepath.Join(repo, filepath.FromSlash(name)), Rel: name, Status: status},
			Carried:    carried[name] || carried == nil && status != "D",
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rel < out[j].Rel })
	return out, nil
}

func sortChanges(list []FileChange) {
	sort.Slice(list, func(i, j int) bool { return list[i].Rel < list[j].Rel })
}

func sortSkipped(list []SkippedFile) {
	sort.Slice(list, func(i, j int) bool { return list[i].Rel < list[j].Rel })
}

// sizeLabel is the human-readable snapshot file-size limit.
func sizeLabel(n int64) string {
	if n >= 1<<20 && n%(1<<20) == 0 {
		return fmt.Sprintf("%d MB", n>>20)
	}
	if n >= 1<<10 && n%(1<<10) == 0 {
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d 字节", n)
}

// sizeLabelApprox is a size for a reason text (rounded, binary units).
func sizeLabelApprox(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.0f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d 字节", n)
}

// restoreRepos applies a plan. The caller holds the workspace lock.
func (s *Service) restoreRepos(ctx context.Context, plans []RepoPlan) (rewritten, deleted []FileChange, failures []Failure) {
	for _, rp := range plans {
		commit := rp.target.Commit
		// Execute deletions first so path-type replacements (file <-> directory)
		// clear conflicting files before git restore recreates directories or
		// files at the same paths.
		failedDeletes := map[string]bool{}
		validDir := gitx.NewWorktreeDirCheck(rp.Path)
		for _, f := range rp.Delete {
			err := ErrUnsafe
			if validDir(filepath.Dir(f.Rel)) {
				err = rp.root.Remove(f.Rel)
			}
			if err != nil {
				failedDeletes[f.Rel] = true
				failures = append(failures, Failure{Repo: rp.Root, Path: f.Path, Rel: f.Rel, Err: err.Error()})
				continue
			}
			deleted = append(deleted, f)
		}
		readyRewrite := make([]FileChange, 0, len(rp.Rewrite))
		for _, f := range rp.Rewrite {
			if blockedByFailedDelete(f.Rel, failedDeletes) {
				failures = append(failures, Failure{Repo: rp.Root, Path: f.Path, Rel: f.Rel, Err: "冲突路径未能删除，无法恢复此文件"})
				continue
			}
			if _, blocked := blockingNonDirAncestor(rp.Path, f.Rel); blocked {
				failures = append(failures, Failure{Repo: rp.Root, Path: f.Path, Rel: f.Rel, Err: "上级目录已改变，无法恢复此文件"})
				continue
			}
			if info, err := rp.root.Lstat(f.Rel); err == nil && info.IsDir() {
				if _, gitErr := rp.root.Lstat(filepath.Join(f.Rel, ".git")); errors.Is(gitErr, os.ErrNotExist) {
					if err := removeEmptyTree(rp.root, f.Rel); err != nil {
						failures = append(failures, Failure{Repo: rp.Root, Path: f.Path, Rel: f.Rel, Err: err.Error()})
						continue
					}
				}
			}
			readyRewrite = append(readyRewrite, f)
		}
		var repoRewritten []FileChange
		if len(readyRewrite) > 0 {
			if _, err := s.restoreFiles(ctx, rp.Path, commit, readyRewrite); err != nil {
				// Report per file rather than one opaque failure.
				for _, f := range readyRewrite {
					if e := s.restoreOne(ctx, rp.Path, commit, f.Rel); e != nil {
						failures = append(failures, Failure{Repo: rp.Root, Path: f.Path, Rel: f.Rel, Err: e.Error()})
					} else {
						repoRewritten = append(repoRewritten, f)
					}
				}
			} else {
				repoRewritten = readyRewrite
			}
		}
		if len(repoRewritten) > 0 {
			rewritten = append(rewritten, repoRewritten...)
			if skipFails := s.clearSkipWorktree(ctx, rp.Path, rp.Root, repoRewritten, rp.skipWT); len(skipFails) > 0 {
				failures = append(failures, skipFails...)
			}
		}
	}
	return rewritten, deleted, failures
}

func blockedByFailedDelete(rel string, failedDeletes map[string]bool) bool {
	if len(failedDeletes) == 0 {
		return false
	}
	for i := 0; i < len(rel); i++ {
		if rel[i] == '/' && failedDeletes[rel[:i]] {
			return true
		}
	}
	return false
}

// removeEmptyTree removes rel and any empty subdirectories beneath it
// bottom-up, refusing to delete non-directory entries (including symlinks).
func removeEmptyTree(root *os.Root, rel string) error {
	dir, err := root.Open(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	entries, err := dir.ReadDir(-1)
	dir.Close()
	if err != nil {
		return err
	}
	for _, e := range entries {
		p := filepath.Join(rel, e.Name())
		if !e.IsDir() {
			return fmt.Errorf("目录 %s 非空（仍有 %s）", filepath.Base(rel), e.Name())
		}
		if err := removeEmptyTree(root, p); err != nil {
			return err
		}
	}
	if err := root.Remove(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// literalSpec makes a repository-relative path a literal pathspec. Every
// path this package hands git comes from a confirmed list; a name such as
// "a*", "f?.txt" or "[ab].md" must never also match "abc", "fx.txt" or
// "a.md" (git 2.39 `restore --staged` globbed them).
func literalSpec(rel string) string { return ":(literal)" + rel }

// restoreFiles restores many paths in one git invocation.
func (s *Service) restoreFiles(ctx context.Context, repo, commit string, files []FileChange) (bool, error) {
	var input bytes.Buffer
	for _, f := range files {
		input.WriteString(literalSpec(f.Rel))
		input.WriteByte(0)
	}
	_, err := s.git(ctx, repo, nil, input.Bytes(), "restore", "--source="+commit, "--worktree", "--pathspec-from-file=-", "--pathspec-file-nul")
	if err != nil {
		return false, err
	}
	return true, nil
}

func (s *Service) restoreOne(ctx context.Context, repo, commit, rel string) error {
	_, err := s.git(ctx, repo, nil, nil, "restore", "--source="+commit, "--worktree", "--", literalSpec(rel))
	return err
}

// Restore applies cpID after taking a TriggerRestore checkpoint that can undo
// the restore itself. It writes the working tree; HEAD, the branch and the
// stash are never touched. The real index is only changed with resetIndex,
// and then only the plan's Staged paths are set to the checkpoint's staged
// content (the pre-restore checkpoint records the index it replaces).
// afterStagedCheck lets tests change the index between the confirmed-list
// check and the pre-restore snapshot.
var afterStagedCheck = func() {}

// StagedRef names one staged path the user confirmed for an index reset:
// Repo is the plan's repository top level (RepoPlan.Path), Rel the path.
type StagedRef struct {
	Repo string `json:"repo"`
	Rel  string `json:"rel"`
}

// RestoreOptions are the user's choices from the confirmation dialog.
type RestoreOptions struct {
	// ResetIndex also resets the staged paths to the checkpoint's index.
	ResetIndex bool
	// Staged is the staged list the dialog showed (required with
	// ResetIndex). When the index changed since, the restore stops with
	// ErrPlanChanged before writing anything, and only confirmed paths are
	// ever reset.
	Staged []StagedRef
	// Files is the rewrite/delete list the dialog showed (required; an
	// empty list confirms nothing). The plan is computed again at execution
	// and only paths in Files are written; a path that entered the plan
	// after the confirmation (the Agent kept working) is left as it is and
	// reported in RestoreResult.Unconfirmed (BG157-01).
	Files []FileRef
}

// Kinds of a confirmed file.
const (
	KindRewrite = "rewrite"
	KindDelete  = "delete"
)

// FileRef names one confirmed file: Repo is the plan's repository top level
// (RepoPlan.Path), Rel the path, Kind what the dialog said would happen.
type FileRef struct {
	Repo string `json:"repo"`
	Rel  string `json:"rel"`
	Kind string `json:"kind"`
}

// Unconfirmed is a path the executed plan had but the user never saw:
// left untouched.
type Unconfirmed struct {
	FileChange
	Repo string `json:"repo"` // repository top level
	Kind string `json:"kind"`
}

// keepConfirmed narrows the plan's rewrite/delete lists to the confirmed
// files and returns the rest. A path whose kind differs from what was
// confirmed counts as unconfirmed.
func keepConfirmed(plan *Plan, files []FileRef) []Unconfirmed {
	ok := map[FileRef]bool{}
	for _, f := range files {
		ok[f] = true
	}
	var out []Unconfirmed
	filter := func(rp *RepoPlan, list []FileChange, kind string) []FileChange {
		keep := list[:0:0]
		for _, c := range list {
			if ok[FileRef{Repo: rp.Path, Rel: c.Rel, Kind: kind}] {
				keep = append(keep, c)
			} else {
				out = append(out, Unconfirmed{FileChange: c, Repo: rp.Path, Kind: kind})
			}
		}
		return keep
	}
	plan.Files = 0
	for i := range plan.Repos {
		rp := &plan.Repos[i]
		rp.Rewrite = filter(rp, rp.Rewrite, KindRewrite)
		rp.Delete = filter(rp, rp.Delete, KindDelete)
		plan.Files += len(rp.Rewrite) + len(rp.Delete)
	}
	return out
}

// Git can run hooks while saving the undo snapshot. Remember missing
// destinations and their ancestors too, before a new directory can arrive.
func (rp *RepoPlan) observeFiles() error {
	rp.observed = map[string]os.FileInfo{}
	for _, files := range [][]FileChange{rp.Rewrite, rp.Delete} {
		for _, f := range files {
			for path := f.Path; path != rp.Path; path = filepath.Dir(path) {
				if _, seen := rp.observed[path]; seen {
					break
				}
				info, err := os.Lstat(path)
				if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
					return err
				}
				rp.observed[path] = info
			}
		}
	}
	return nil
}

func (rp *RepoPlan) checkRoot() error {
	pinned, err := rp.root.Stat(".")
	current, statErr := os.Lstat(rp.Path)
	if err != nil || statErr != nil || !os.SameFile(pinned, current) || gitx.CheckWorktreeID(rp.Path, rp.target.CheckoutID) != nil {
		return fmt.Errorf("%w：工作树 %s 已改变", ErrUnsafe, rp.Path)
	}
	return nil
}

func (s *Service) Restore(wsID, cpID, repo string, selected []string, opts RestoreOptions) (RestoreResult, error) {
	resetIndex := opts.ResetIndex
	if opts.Files == nil {
		return RestoreResult{}, fmt.Errorf("%w：恢复需要附上确认过的文件清单", ErrInvalid)
	}
	unlockGC := s.rlockGC()
	defer unlockGC()
	unlock := s.lock(wsID)
	defer unlock()
	w, err := s.ws.Get(wsID)
	if err != nil {
		return RestoreResult{}, err
	}
	plan, err := s.planLocked(context.Background(), w, cpID, repo, selected, false)
	if err != nil {
		return RestoreResult{}, err
	}
	var confirmed map[StagedRef]bool
	if resetIndex {
		for _, rp := range plan.Repos {
			if rp.IndexUnknown {
				return RestoreResult{}, fmt.Errorf("%w：仓库 %s 的检查点没有记录暂存区，无法重置暂存区", ErrInvalid, rp.Name)
			}
		}
		if opts.Staged == nil {
			return RestoreResult{}, fmt.Errorf("%w：重置暂存区需要附上确认过的暂存清单", ErrInvalid)
		}
		confirmed = map[StagedRef]bool{}
		for _, ref := range opts.Staged {
			confirmed[ref] = true
		}
		if diff := stagedMismatch(plan, confirmed); diff != "" {
			return RestoreResult{}, fmt.Errorf("%w（%s），请重新确认", ErrPlanChanged, diff)
		}
	}
	res := RestoreResult{Checkpoint: plan.Checkpoint, Warnings: plan.Warnings, Unconfirmed: keepConfirmed(&plan, opts.Files)}
	for _, rp := range plan.Repos {
		res.Skipped = append(res.Skipped, rp.Skipped...)
	}
	if plan.Files == 0 && (!resetIndex || plan.Staged == 0) {
		res.Empty = true
		return res, nil
	}
	for i := range plan.Repos {
		rp := &plan.Repos[i]
		if len(rp.Rewrite)+len(rp.Delete) == 0 && (!resetIndex || len(rp.Staged) == 0) {
			continue
		}
		rp.root, err = os.OpenRoot(rp.Path)
		if err != nil {
			return RestoreResult{}, err
		}
		defer rp.root.Close()
		if err := rp.observeFiles(); err != nil {
			return RestoreResult{}, err
		}
	}
	afterStagedCheck()
	for _, rp := range plan.Repos {
		if rp.root != nil {
			if err := rp.checkRoot(); err != nil {
				return RestoreResult{}, err
			}
		}
	}
	// The note stays the user's: what a pre-restore checkpoint undoes is
	// restoreOf, shown as 「恢复「<target>」之前」.
	pre, err := s.createLocked(w, TriggerRestore, "", cpID, Origin{})
	if err != nil {
		return RestoreResult{}, fmt.Errorf("无法创建恢复前检查点，已取消恢复：%w", err)
	}
	// Invariant: every repository this restore will touch must have been
	// recorded by the pre-restore checkpoint. A repository skipped there
	// (for example because a lock appeared) must not be modified at all.
	recorded := map[string]Repo{}
	for _, r := range pre.Checkpoint.Repos {
		recorded[r.Path] = r
	}
	for _, rp := range plan.Repos {
		if rp.root == nil {
			continue
		}
		before, ok := recorded[rp.Path]
		if !ok {
			return RestoreResult{}, fmt.Errorf("%w：仓库 %s 未进入恢复前检查点，已取消恢复", ErrUnsafe, rp.Name)
		}
		if before.CheckoutID != rp.target.CheckoutID {
			return RestoreResult{}, fmt.Errorf("%w：工作树 %s 已改变", ErrUnsafe, rp.Path)
		}
	}
	// The index reset is computed against what the pre-restore checkpoint
	// recorded, so exactly the replaced entries can be undone from it.
	var unstage map[string][]FileChange
	var absentSparseByRepo map[string]map[string]bool
	var unconfirmed []Failure
	if resetIndex {
		if unstage, absentSparseByRepo, err = s.indexResets(context.Background(), plan, pre.Checkpoint); err != nil {
			return RestoreResult{}, fmt.Errorf("无法核对恢复前检查点的暂存区，已取消恢复：%w", err)
		}
		// The index may still change between the check above and the
		// pre-restore snapshot: only entries the user saw are reset.
		for repoPath, files := range unstage {
			keep := files[:0]
			for _, f := range files {
				if confirmed[StagedRef{Repo: repoPath, Rel: f.Rel}] {
					keep = append(keep, f)
				} else {
					unconfirmed = append(unconfirmed, Failure{Repo: repoPath, Path: f.Path, Rel: f.Rel, Index: true, Err: "确认之后才出现的暂存改动，没有重置"})
				}
			}
			unstage[repoPath] = keep
		}
	}
	res.PreCheckpoint, res.PreUnchanged = pre.Checkpoint, pre.Unchanged
	// Re-check every candidate against the pre-restore checkpoint itself: a
	// file may have grown past the limit (or appeared) between the plan and
	// the pre-restore snapshot. Only the current content captured there can
	// be undone, so an unrecorded path is moved to the skipped list.
	if err := s.dropUnrecorded(context.Background(), plan.Repos, pre.Checkpoint); err != nil {
		return RestoreResult{}, fmt.Errorf("无法核对恢复前检查点，已取消恢复：%w", err)
	}
	res.Skipped = res.Skipped[:0]
	plan.Files = 0
	staged := 0
	for _, rp := range plan.Repos {
		res.Skipped = append(res.Skipped, rp.Skipped...)
		plan.Files += len(rp.Rewrite) + len(rp.Delete)
		staged += len(unstage[rp.Path])
	}
	if plan.Files == 0 && staged == 0 {
		res.Empty = true
		return res, nil
	}
	for _, rp := range plan.Repos {
		if rp.root == nil {
			continue
		}
		before := recorded[rp.Path]
		to, undo := repoRef(wsID, cpID, rp.target), repoRef(wsID, pre.Checkpoint.ID, before)
		refs, err := s.directRefs(context.Background(), before.CommonDir, to, undo)
		if err != nil {
			return RestoreResult{}, err
		}
		if refs[to] != rp.target.Commit || refs[undo] != before.Commit {
			return RestoreResult{}, fmt.Errorf("%w：仓库 %s 的检查点引用已被清理或改变", ErrNotFound, rp.Name)
		}
		if err := rp.checkRoot(); err != nil {
			return RestoreResult{}, err
		}
		for path, info := range rp.observed {
			if !paths.FileUnchanged(path, info) {
				return RestoreResult{}, fmt.Errorf("%w：%s 在创建恢复前检查点时已改变", ErrUnsafe, path)
			}
		}
	}
	res.Rewritten, res.Deleted, res.Failed = s.restoreRepos(context.Background(), plan.Repos)
	if resetIndex {
		res.Unstaged, res.Failed = s.resetIndex(context.Background(), plan, unstage, absentSparseByRepo, res.Failed)
		res.Failed = append(res.Failed, unconfirmed...)
	}
	return res, nil
}

// stagedMismatch compares the plan's staged entries with the confirmed set;
// "" when they are the same, else a short count of the difference.
func stagedMismatch(plan Plan, confirmed map[StagedRef]bool) string {
	now := map[StagedRef]bool{}
	for _, rp := range plan.Repos {
		for _, c := range rp.Staged {
			now[StagedRef{Repo: rp.Path, Rel: c.Rel}] = true
		}
	}
	added, gone := 0, 0
	for ref := range now {
		if !confirmed[ref] {
			added++
		}
	}
	for ref := range confirmed {
		if !now[ref] {
			gone++
		}
	}
	switch {
	case added == 0 && gone == 0:
		return ""
	case gone == 0:
		return fmt.Sprintf("新增 %d 个暂存差异", added)
	case added == 0:
		return fmt.Sprintf("%d 个暂存差异已不存在", gone)
	}
	return fmt.Sprintf("新增 %d 个、消失 %d 个暂存差异", added, gone)
}

// indexResets lists, per repository, the index entries that differ between
// the pre-restore checkpoint's recorded index and the target checkpoint's,
// applying the same absent non-carried sparse filter as planRepo. It also
// returns the kept paths that are absent out-of-cone so resetIndex can restore
// their CE_SKIP_WORKTREE bits after `git restore --staged`.
func (s *Service) indexResets(ctx context.Context, plan Plan, pre Checkpoint) (map[string][]FileChange, map[string]map[string]bool, error) {
	preRepo := map[string]Repo{}
	for _, r := range pre.Repos {
		preRepo[r.Path] = r
	}
	out := map[string][]FileChange{}
	absentSparseByRepo := map[string]map[string]bool{}
	for _, rp := range plan.Repos {
		if len(rp.Staged) == 0 {
			continue
		}
		before := preRepo[rp.Path]
		cur, cp := before.Index, rp.target.Index
		if cur == "" || cp == "" {
			return nil, nil, fmt.Errorf("%w：仓库 %s 的暂存区未被恢复前检查点记录", ErrUnsafe, rp.Name)
		}
		if cur == cp {
			continue
		}
		changes, err := s.stagedChanges(ctx, rp.Path, cp, cur, before.Head, plan.scopes[rp.Path])
		if err != nil {
			return nil, nil, err
		}
		gitDir, commonDir, _ := gitx.Dirs(rp.Path)
		kept, absentSparse, err := s.filterStagedSparse(ctx, rp.Path, gitDir, commonDir, rp.target.Head, cp, changes)
		if err != nil {
			return nil, nil, err
		}
		if len(absentSparse) > 0 {
			absentSparseByRepo[rp.Path] = absentSparse
		}
		for _, c := range kept {
			out[rp.Path] = append(out[rp.Path], c.FileChange)
		}
	}
	return out, absentSparseByRepo, nil
}

// restoreStagedOne resets one index entry (the per-file fallback).
func (s *Service) restoreStagedOne(ctx context.Context, repo, source, rel string) error {
	_, err := s.git(ctx, repo, nil, nil, "-c", "index.sparse=false", "restore", "--source="+source, "--staged", "--ignore-skip-worktree-bits", "--", literalSpec(rel))
	return err
}

// resetIndex sets the listed index entries to the checkpoint's staged tree:
// `git restore --staged` only writes the index (no work tree, HEAD or branch).
func (s *Service) resetIndex(ctx context.Context, plan Plan, unstage map[string][]FileChange, absentSparseByRepo map[string]map[string]bool, failures []Failure) ([]FileChange, []Failure) {
	var done []FileChange
	for _, r := range plan.Checkpoint.Repos {
		files := unstage[r.Path]
		if len(files) == 0 {
			continue
		}
		var input bytes.Buffer
		for _, f := range files {
			input.WriteString(literalSpec(f.Rel))
			input.WriteByte(0)
		}
		var repoDone []FileChange
		if _, err := s.git(ctx, r.Path, nil, input.Bytes(), "-c", "index.sparse=false", "restore", "--source="+r.Index, "--staged", "--ignore-skip-worktree-bits", "--pathspec-from-file=-", "--pathspec-file-nul"); err == nil {
			repoDone = files
		} else {
			for _, f := range files {
				if err := s.restoreStagedOne(ctx, r.Path, r.Index, f.Rel); err != nil {
					failures = append(failures, Failure{Repo: r.Root, Path: f.Path, Rel: f.Rel, Err: err.Error(), Index: true})
				} else {
					repoDone = append(repoDone, f)
				}
			}
		}
		done = append(done, repoDone...)
		if skipFails := s.reapplySkipWorktree(ctx, r.Path, r.Root, repoDone, absentSparseByRepo[r.Path]); len(skipFails) > 0 {
			failures = append(failures, skipFails...)
		}
	}
	return done, failures
}

const (
	maxScopedLsTreePaths = 256
	maxScopedLsTreeBytes = 32 << 10
)

func isTreeRelPath(rel string) bool {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.HasSuffix(rel, "/") || strings.IndexByte(rel, 0) >= 0 {
		return false
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// lsTreeMatchWriter streams NUL-terminated `git ls-tree -z` records and
// retains only paths present in need. When withMeta is true, records have the
// `<mode> <type> <oid>\t<path>` form and `040000 tree` entries are ignored so
// a file replaced by a directory never counts as a recorded file.
type lsTreeMatchWriter struct {
	withMeta bool
	need     map[string]bool
	found    map[string]bool
	buf      []byte
}

func (w *lsTreeMatchWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		idx := bytes.IndexByte(p, 0)
		if idx < 0 {
			w.buf = append(w.buf, p...)
			break
		}
		var rec []byte
		if len(w.buf) > 0 {
			w.buf = append(w.buf, p[:idx]...)
			rec = w.buf
		} else {
			rec = p[:idx]
		}
		w.handle(rec)
		w.buf = w.buf[:0]
		p = p[idx+1:]
	}
	return n, nil
}

func (w *lsTreeMatchWriter) flush() {
	if len(w.buf) > 0 {
		w.handle(w.buf)
		w.buf = w.buf[:0]
	}
}

func (w *lsTreeMatchWriter) handle(rec []byte) {
	if len(rec) == 0 {
		return
	}
	name := rec
	if w.withMeta {
		meta, rest, ok := bytes.Cut(rec, []byte{'\t'})
		if !ok || bytes.HasPrefix(meta, []byte("040000 tree ")) {
			return
		}
		name = rest
	}
	if w.need[string(name)] {
		w.found[string(name)] = true
	}
}

func (s *Service) recordedPaths(ctx context.Context, repo, tree string, need []string, needSet map[string]bool) (map[string]bool, error) {
	totalSpecBytes := 0
	for _, rel := range need {
		totalSpecBytes += len(":(literal)") + len(rel) + 1
	}
	if len(need) <= maxScopedLsTreePaths && totalSpecBytes <= maxScopedLsTreeBytes {
		args := make([]string, 0, 5+len(need))
		args = append(args, "ls-tree", "-z", "--full-tree", tree, "--")
		for _, rel := range need {
			args = append(args, literalSpec(rel))
		}
		w := lsTreeMatchWriter{withMeta: true, need: needSet, found: make(map[string]bool, len(need))}
		if err := s.runGit(ctx, repo, nil, nil, &w, args...); err != nil {
			return nil, err
		}
		w.flush()
		return w.found, nil
	}
	w := lsTreeMatchWriter{withMeta: false, need: needSet, found: make(map[string]bool, len(need))}
	if err := s.runGit(ctx, repo, nil, nil, &w, "ls-tree", "-r", "-z", "--name-only", tree); err != nil {
		return nil, err
	}
	w.flush()
	return w.found, nil
}

// dropUnrecorded filters a plan against the tree the pre-restore checkpoint
// actually recorded. A path whose current content is missing from that tree
// (for example because it grew past the size limit after the plan was
// computed) must not be rewritten or deleted: doing so could lose content
// that the undo checkpoint cannot bring back.
func (s *Service) dropUnrecorded(ctx context.Context, plans []RepoPlan, pre Checkpoint) error {
	byPath := map[string]Repo{}
	for _, r := range pre.Repos {
		byPath[r.Path] = r
	}
	const reason = "恢复前检查点未记录当前内容，恢复不会改动它"
	for i := range plans {
		rp := &plans[i]
		if len(rp.Rewrite) == 0 && len(rp.Delete) == 0 {
			continue
		}
		preRepo, ok := byPath[rp.Path]
		if !ok {
			continue
		}
		rewriteInfos := make([]os.FileInfo, len(rp.Rewrite))
		rewriteErrs := make([]error, len(rp.Rewrite))
		deleteErrs := make([]error, len(rp.Delete))
		var need []string
		needSet := map[string]bool{}
		addNeed := func(rel string) {
			if !isTreeRelPath(rel) || needSet[rel] {
				return
			}
			needSet[rel] = true
			need = append(need, rel)
		}
		for j, f := range rp.Rewrite {
			info, err := os.Lstat(f.Path)
			rewriteInfos[j] = info
			rewriteErrs[j] = err
			if err == nil {
				addNeed(f.Rel)
			}
		}
		for j, f := range rp.Delete {
			_, err := os.Lstat(f.Path)
			deleteErrs[j] = err
			if err == nil {
				addNeed(f.Rel)
			}
		}
		var recorded map[string]bool
		if len(need) > 0 {
			var err error
			recorded, err = s.recordedPaths(ctx, rp.Path, preRepo.Tree, need, needSet)
			if err != nil {
				return err
			}
		}
		// Filter deletions first so we know which blocking files/subtrees are
		// verified recorded and confirmed for deletion when evaluating file <-> dir
		// replacements in rp.Rewrite.
		deletedSet := make(map[string]bool, len(rp.Delete))
		keepDel := rp.Delete[:0]
		for j, f := range rp.Delete {
			statErr := deleteErrs[j]
			switch {
			case errors.Is(statErr, os.ErrNotExist):
				// Already gone: nothing to delete.
			case statErr == nil && !recorded[f.Rel]:
				rp.Skipped = append(rp.Skipped, SkippedFile{Repo: rp.Name, Path: f.Path, Rel: f.Rel, Reason: reason})
			case statErr != nil:
				rp.Skipped = append(rp.Skipped, SkippedFile{Repo: rp.Name, Path: f.Path, Rel: f.Rel, Reason: "无法确认当前内容，恢复不会改动它"})
			default:
				keepDel = append(keepDel, f)
				deletedSet[f.Rel] = true
			}
		}
		rp.Delete = keepDel
		keepRew := rp.Rewrite[:0]
		for j, f := range rp.Rewrite {
			statInfo := rewriteInfos[j]
			statErr := rewriteErrs[j]
			switch {
			case statErr == nil && recorded[f.Rel]:
				// Recorded blob, symlink, or gitlink (160000 commit).
				keepRew = append(keepRew, f)
			case statErr == nil && statInfo.IsDir():
				// File-to-directory replacement (not a gitlink): safe only when
				// every existing non-directory entry beneath f.Path is in
				// deletedSet, so removing the emptied directory loses no
				// unrecorded or out-of-scope content.
				if dirEntriesAllDeleted(rp.Path, f.Path, deletedSet) {
					keepRew = append(keepRew, f)
				} else {
					rp.Skipped = append(rp.Skipped, SkippedFile{Repo: rp.Name, Path: f.Path, Rel: f.Rel, Reason: reason})
				}
			case statErr == nil:
				rp.Skipped = append(rp.Skipped, SkippedFile{Repo: rp.Name, Path: f.Path, Rel: f.Rel, Reason: reason})
			case errors.Is(statErr, syscall.ENOTDIR):
				// Directory-to-file replacement: an ancestor is currently a
				// regular file/symlink. Safe only when that blocking ancestor is
				// verified recorded and scheduled in deletedSet.
				if ancestor, ok := blockingNonDirAncestor(rp.Path, f.Rel); ok && deletedSet[ancestor] {
					keepRew = append(keepRew, f)
				} else {
					rp.Skipped = append(rp.Skipped, SkippedFile{Repo: rp.Name, Path: f.Path, Rel: f.Rel, Reason: "无法确认当前内容，恢复不会改动它"})
				}
			case statErr != nil && !errors.Is(statErr, os.ErrNotExist):
				rp.Skipped = append(rp.Skipped, SkippedFile{Repo: rp.Name, Path: f.Path, Rel: f.Rel, Reason: "无法确认当前内容，恢复不会改动它"})
			default:
				keepRew = append(keepRew, f) // absent now: restoring it is undoable by deletion
			}
		}
		rp.Rewrite = keepRew
		sortSkipped(rp.Skipped)
	}
	return nil
}

// blockingNonDirAncestor returns the repo-relative slash path of the first
// ancestor of rel that exists as a non-directory (regular file or symlink).
func blockingNonDirAncestor(repoRoot, rel string) (string, bool) {
	for i := 0; i < len(rel); i++ {
		if rel[i] != '/' {
			continue
		}
		anc := rel[:i]
		info, err := os.Lstat(filepath.Join(repoRoot, filepath.FromSlash(anc)))
		if err != nil {
			return "", false
		}
		if !info.IsDir() {
			return anc, true
		}
	}
	return "", false
}

// dirEntriesAllDeleted reports whether every existing non-directory entry
// beneath dirPath is present in deletedSet (and no embedded .git directory or
// unreadable subtree exists beneath dirPath).
func dirEntriesAllDeleted(repoRoot, dirPath string, deletedSet map[string]bool) bool {
	errNotDeleted := errors.New("not deleted")
	err := filepath.WalkDir(dirPath, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dirPath {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return errNotDeleted
			}
			return nil
		}
		rel, err := filepath.Rel(repoRoot, p)
		if err != nil {
			return err
		}
		if !deletedSet[filepath.ToSlash(rel)] {
			return errNotDeleted
		}
		return nil
	})
	return err == nil
}

// Compare is a two-ref diff from a checkpoint snapshot to the current working
// tree. The current snapshot lives in a private compare ref so the existing
// review/branch-compare path can open it in VS Code.
type Compare struct {
	Repo       string `json:"repo"` // workspace root path
	Path       string `json:"path"` // repository top level
	Name       string `json:"name"`
	BaseCommit string `json:"baseCommit"`
	HeadCommit string `json:"headCommit"`
	// Spec is the bridge review spec: refs/direct from the checkpoint snapshot
	// to the current snapshot.
	Spec  CompareSpec `json:"spec"`
	Title string      `json:"title"`
}

// CompareSpec mirrors the review bridge's {type:"review"} fields.
type CompareSpec struct {
	Kind string `json:"kind"`
	Base string `json:"base"`
	Head string `json:"head"`
	Mode string `json:"mode"`
}

// CompareCheckpoint snapshots the current working tree of one checkpoint
// repository and returns the refs/direct spec to open in VS Code.
func (s *Service) CompareCheckpoint(wsID, cpID, repo string) (Compare, error) {
	if _, err := s.ws.Get(wsID); err != nil {
		return Compare{}, err
	}
	unlockGC := s.rlockGC()
	defer unlockGC()
	unlock := s.lock(wsID)
	defer unlock()
	cp, err := s.getLocked(wsID, cpID)
	if err != nil {
		return Compare{}, err
	}
	repos, err := findRepo(cp, repo)
	if err != nil {
		return Compare{}, err
	}
	if len(repos) > 1 {
		return Compare{}, fmt.Errorf("%w：这个检查点包含 %d 个仓库，请选择一个仓库再对比", ErrInvalid, len(repos))
	}
	r := repos[0]
	id, err := r.currentCheckout()
	if err != nil {
		return Compare{}, err
	}
	snap, err := s.snapshot(context.Background(), r.Path, true)
	if err != nil {
		return Compare{}, err
	}
	if snap.CheckoutID != id {
		return Compare{}, fmt.Errorf("%w：工作树 %s 已改变", ErrUnsafe, r.Path)
	}
	commit, err := s.commit(context.Background(), snap.CommonDir, snap.Tree, snap.Head, "", wsID, "compare")
	if err != nil {
		return Compare{}, err
	}
	ref := refPrefix(wsID) + compareRef
	refs, err := s.directRefs(context.Background(), snap.CommonDir, ref)
	if err != nil {
		return Compare{}, err
	}
	if err := gitx.CheckWorktreeID(r.Path, id); err != nil {
		return Compare{}, err
	}
	if _, err := s.git(context.Background(), snap.CommonDir, nil, nil, "--git-dir="+snap.CommonDir, "update-ref", "--no-deref", ref, commit, refs[ref]); err != nil {
		return Compare{}, err
	}
	return Compare{
		Repo: r.Root, Path: r.Path, Name: r.Name,
		BaseCommit: r.Commit, HeadCommit: commit,
		Spec:  CompareSpec{Kind: "refs", Base: r.Commit, Head: commit, Mode: "direct"},
		Title: "检查点 " + cp.Created.Local().Format("2006-01-02 15:04:05"),
	}, nil
}

// MaxDiffSide bounds each side of a single-file diff in the restore dialog.
const MaxDiffSide = 512 << 10

// FileDiff is one file's change from the checkpoint version to the current
// working tree, for the restore confirmation. Diff is unified text starting
// at the first hunk; Binary or TooLarge replace it.
type FileDiff struct {
	Rel      string `json:"rel"`
	Before   bool   `json:"before"` // the checkpoint has the file
	After    bool   `json:"after"`  // the working tree has it now
	Binary   bool   `json:"binary,omitempty"`
	TooLarge bool   `json:"tooLarge,omitempty"`
	// Image is the sniffed MIME type when both existing sides are images (or
	// the only existing side is): the page then draws a visual comparison
	// instead of the text/binary answer. Never set from the file name alone.
	Image string `json:"image,omitempty"`
	Diff  string `json:"diff"`
}

// MaxImageBytes bounds one side of an image comparison. It matches /api/image,
// so the working-tree side has the same limit as every other image view; the
// checkpoint blob uses the same number.
const MaxImageBytes = 20 << 20

var imageExts = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".svg": true}

func isImageName(rel string) bool { return imageExts[strings.ToLower(filepath.Ext(rel))] }

// imageMime validates one side with the same rules as /api/image: the magic
// bytes decide, and an SVG must be a real, script-free-safe <svg> document.
func imageMime(b []byte) (string, error) {
	kind, err := imageinfo.Header(b)
	if err != nil {
		return "", err
	}
	if kind == "image/svg+xml" {
		if err := imageinfo.ValidateSVG(b); err != nil {
			return "", nil // the endpoint will refuse it; the diff stays textual
		}
	}
	return kind, nil
}

func firstMime(mimes ...string) string {
	for _, m := range mimes {
		if m != "" {
			return m
		}
	}
	return ""
}

// checkpointBlobSize reports the byte size of commit:rel when it exists in the
// checkpoint as a Git blob. Missing paths, trees, and gitlink commits return
// ok=false so callers treat them as absent rather than trying to read them as
// blobs.
func (s *Service) checkpointBlobSize(ctx context.Context, repo, commit, rel string) (int64, bool, error) {
	spec := commit + ":" + rel
	if strings.ContainsAny(rel, "\r\n") {
		kind, err := s.gitText(ctx, repo, "cat-file", "-t", spec)
		if err != nil {
			if ctx.Err() != nil {
				return 0, false, ctx.Err()
			}
			return 0, false, nil
		}
		if kind != "blob" {
			return 0, false, nil
		}
		sizeText, err := s.gitText(ctx, repo, "cat-file", "-s", spec)
		if err != nil {
			if ctx.Err() != nil {
				return 0, false, ctx.Err()
			}
			return 0, false, nil
		}
		size, err := strconv.ParseInt(sizeText, 10, 64)
		if err != nil {
			return 0, false, nil
		}
		return size, true, nil
	}
	out, err := s.git(ctx, repo, nil, []byte(spec+"\n"), "cat-file", "--batch-check=%(objecttype) %(objectsize)")
	if err != nil {
		if ctx.Err() != nil {
			return 0, false, ctx.Err()
		}
		return 0, false, nil
	}
	line := strings.TrimSpace(string(out))
	kind, sizeText, ok := strings.Cut(line, " ")
	if !ok || kind != "blob" {
		return 0, false, nil
	}
	size, err := strconv.ParseInt(sizeText, 10, 64)
	if err != nil {
		return 0, false, nil
	}
	return size, true, nil
}

type workingFileKind int

const (
	workingFileAbsent workingFileKind = iota
	workingFileRegular
	workingFileDir
	workingFileOther
)

func openNoIntr(path string, flags int) (int, error) {
	for {
		fd, err := unix.Open(path, flags, 0)
		if err != unix.EINTR {
			return fd, err
		}
	}
}

func openatNoIntr(dirfd int, name string, flags int) (int, error) {
	for {
		fd, err := unix.Openat(dirfd, name, flags, 0)
		if err != unix.EINTR {
			return fd, err
		}
	}
}

// openWorkingFileNoFollow walks repoPath/rel one component at a time using
// descriptor-relative O_NOFOLLOW|O_NONBLOCK|O_CLOEXEC opens, pinning every
// ancestor directory descriptor so concurrent swaps to symlinks or FIFOs
// cannot escape the repository or block the caller.
func openWorkingFileNoFollow(repoPath, rel string) (*os.File, os.FileInfo, workingFileKind, error) {
	parts := strings.Split(rel, "/")
	if len(parts) == 0 {
		return nil, nil, workingFileAbsent, fmt.Errorf("%w：请指定一个文件", ErrInvalid)
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || strings.ContainsRune(part, 0) {
			return nil, nil, workingFileAbsent, fmt.Errorf("%w：无效路径：%s", ErrInvalid, rel)
		}
	}
	dirfd, err := openNoIntr(repoPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC)
	if err != nil {
		var st unix.Stat_t
		if errors.Is(err, unix.ELOOP) || (errors.Is(err, unix.ENOTDIR) && unix.Lstat(repoPath, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK) {
			return nil, nil, workingFileAbsent, fmt.Errorf("%w：路径经过符号链接：%s", ErrInvalid, rel)
		}
		switch {
		case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ENOTDIR):
			return nil, nil, workingFileAbsent, nil
		default:
			return nil, nil, workingFileAbsent, err
		}
	}
	for _, part := range parts[:len(parts)-1] {
		next, err := openatNoIntr(dirfd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC)
		if err != nil {
			var st unix.Stat_t
			if errors.Is(err, unix.ELOOP) || (errors.Is(err, unix.ENOTDIR) && unix.Fstatat(dirfd, part, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK) {
				_ = unix.Close(dirfd)
				return nil, nil, workingFileAbsent, fmt.Errorf("%w：路径经过符号链接：%s", ErrInvalid, rel)
			}
			_ = unix.Close(dirfd)
			switch {
			case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ENOTDIR):
				return nil, nil, workingFileAbsent, nil
			default:
				return nil, nil, workingFileAbsent, err
			}
		}
		_ = unix.Close(dirfd)
		dirfd = next
	}
	leaf := parts[len(parts)-1]
	fd, err := openatNoIntr(dirfd, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC)
	_ = unix.Close(dirfd)
	if err != nil {
		switch {
		case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ENOTDIR):
			return nil, nil, workingFileAbsent, nil
		case errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENXIO), errors.Is(err, unix.EOPNOTSUPP):
			return nil, nil, workingFileOther, nil
		default:
			return nil, nil, workingFileAbsent, err
		}
	}
	f := os.NewFile(uintptr(fd), filepath.Join(repoPath, filepath.FromSlash(rel)))
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, workingFileAbsent, err
	}
	if info.IsDir() {
		_ = f.Close()
		return nil, info, workingFileDir, nil
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, info, workingFileOther, nil
	}
	if fl, err := unix.FcntlInt(f.Fd(), unix.F_GETFL, 0); err == nil {
		_, _ = unix.FcntlInt(f.Fd(), unix.F_SETFL, fl&^unix.O_NONBLOCK)
	}
	return f, info, workingFileRegular, nil
}

func readLimitedImage(r io.Reader, declaredSize, limit int64) ([]byte, error) {
	if declaredSize > limit {
		return nil, &imageinfo.Error{Status: 413, Message: "图片超过 20 MiB"}
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, &imageinfo.Error{Status: 413, Message: "图片超过 20 MiB"}
	}
	return data, nil
}

// imageFileDiff answers an image path before the ordinary 512 KB text path.
// ok=false means "not a usable image comparison" and the caller keeps the
// existing text/binary behaviour (e.g. the path changed from png to text).
func (s *Service) imageFileDiff(ctx context.Context, r Repo, rel string) (FileDiff, bool, error) {
	out := FileDiff{Rel: rel}
	var beforeMime, afterMime string
	size, ok, err := s.checkpointBlobSize(ctx, r.Path, r.Commit, rel)
	if err != nil {
		return FileDiff{}, false, err
	}
	if ok {
		out.Before = true
		if size > MaxImageBytes {
			out.TooLarge = true
		} else {
			blob, err := s.git(ctx, r.Path, nil, nil, "cat-file", "blob", r.Commit+":"+rel)
			if err != nil {
				return FileDiff{}, false, err
			}
			beforeMime, _ = imageMime(blob)
		}
	}
	f, info, fkind, err := openWorkingFileNoFollow(r.Path, rel)
	if err != nil {
		return FileDiff{}, false, err
	}
	switch fkind {
	case workingFileRegular:
		out.After = true
		if info.Size() > MaxImageBytes {
			_ = f.Close()
			out.TooLarge = true
		} else {
			head, rerr := io.ReadAll(io.LimitReader(f, 1<<20))
			if rerr != nil {
				_ = f.Close()
				return FileDiff{}, false, rerr
			}
			kind, herr := imageinfo.Header(head)
			if herr == nil && kind == "image/svg+xml" {
				rest, rerr := io.ReadAll(io.LimitReader(f, MaxImageBytes+1-int64(len(head))))
				if cerr := f.Close(); rerr == nil {
					rerr = cerr
				}
				if rerr != nil {
					return FileDiff{}, false, rerr
				}
				if int64(len(head))+int64(len(rest)) > MaxImageBytes {
					out.TooLarge = true
				} else if imageinfo.ValidateSVG(append(head, rest...)) == nil {
					afterMime = kind
				}
			} else {
				if cerr := f.Close(); cerr != nil {
					return FileDiff{}, false, cerr
				}
				if herr == nil {
					afterMime = kind
				}
			}
		}
	case workingFileOther:
		out.After = true
	case workingFileDir, workingFileAbsent:
		// Directory or absent keeps out.After = false.
	}
	mime := firstMime(beforeMime, afterMime)
	if mime == "" {
		return FileDiff{}, false, nil
	}
	// Both sides present means both must be images: a png replaced by text is
	// a type change the ordinary diff should report.
	if out.Before && out.After && (beforeMime == "" || afterMime == "") {
		return FileDiff{}, false, nil
	}
	out.Image = mime
	return out, true, nil
}

// ImageFile is one side of an image diff, bytes included: the browser draws it
// and the same reader computes the ETag.
type ImageFile struct {
	Name string
	Mime string
	Data []byte
	ETag string
}

// ImageFileBytes reads one side of a single-file diff, with the same path and
// repository checks as DiffFile. Only content-verified images are served; the
// checkpoint side comes from its commit, the working side from the checkout.
func (s *Service) ImageFileBytes(wsID, cpID, repo, path, side string) (*ImageFile, error) {
	return s.ImageFileBytesContext(context.Background(), wsID, cpID, repo, path, side)
}

// ImageFileBytesContext is ImageFileBytes with a caller-provided context.
func (s *Service) ImageFileBytesContext(ctx context.Context, wsID, cpID, repo, path, side string) (*ImageFile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if side != "before" && side != "after" {
		return nil, fmt.Errorf("%w：side 只能是 before 或 after", ErrInvalid)
	}
	if _, err := s.ws.Get(wsID); err != nil {
		return nil, err
	}
	if side == "before" {
		unlockGC := s.rlockGC()
		defer unlockGC()
	}
	unlock := s.lock(wsID)
	cp, err := s.getLocked(wsID, cpID)
	unlock()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	repos, err := findRepo(cp, repo)
	if err != nil {
		return nil, err
	}
	repos, scopes, err := scopeRepos(repos, []string{path})
	if err != nil {
		return nil, err
	}
	r := repos[0]
	rel := scopes[r.Path][0]
	if rel == "" {
		return nil, fmt.Errorf("%w：请指定一个文件", ErrInvalid)
	}
	var data []byte
	switch side {
	case "before":
		dir := r.Path
		for _, part := range strings.Split(rel, "/")[:strings.Count(rel, "/")] {
			dir = filepath.Join(dir, part)
			if info, err := os.Lstat(dir); err == nil && info.Mode()&os.ModeSymlink != 0 {
				return nil, fmt.Errorf("%w：路径经过符号链接：%s", ErrInvalid, rel)
			}
		}
		size, ok, err := s.checkpointBlobSize(ctx, r.Path, r.Commit, rel)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("%w：检查点里没有这个文件", ErrNotFound)
		}
		if size > MaxImageBytes {
			return nil, &imageinfo.Error{Status: 413, Message: "图片超过 20 MiB"}
		}
		if data, err = s.git(ctx, r.Path, nil, nil, "cat-file", "blob", r.Commit+":"+rel); err != nil {
			return nil, err
		}
	default:
		f, info, fkind, err := openWorkingFileNoFollow(r.Path, rel)
		if err != nil {
			return nil, err
		}
		switch fkind {
		case workingFileAbsent:
			return nil, fmt.Errorf("%w：当前工作区没有这个文件", ErrNotFound)
		case workingFileDir, workingFileOther:
			return nil, fmt.Errorf("%w：不是普通文件", ErrInvalid)
		}
		data, err = readLimitedImage(f, info.Size(), MaxImageBytes)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return nil, err
		}
	}
	kind, err := imageMime(data)
	if err != nil {
		return nil, err
	}
	if kind == "" {
		return nil, &imageinfo.Error{Status: 415, Message: "不是支持的图片类型"}
	}
	sum := sha256.Sum256(data)
	return &ImageFile{Name: filepath.Base(rel), Mime: kind, Data: data, ETag: fmt.Sprintf(`"%x"`, sum)}, nil
}

// DiffFile compares one path of a checkpoint repository with the current
// file. Read-only: the checkpoint blob is copied to a private temporary file
// and `git diff --no-index` compares the two files; nothing is written to the
// repository. A path whose parent is a symlink is refused so the diff cannot
// read outside the repository.
func (s *Service) DiffFile(wsID, cpID, repo, path string) (FileDiff, error) {
	return s.DiffFileContext(context.Background(), wsID, cpID, repo, path)
}

// DiffFileContext is DiffFile with a caller-provided context.
func (s *Service) DiffFileContext(ctx context.Context, wsID, cpID, repo, path string) (FileDiff, error) {
	if err := ctx.Err(); err != nil {
		return FileDiff{}, err
	}
	if _, err := s.ws.Get(wsID); err != nil {
		return FileDiff{}, err
	}
	unlockGC := s.rlockGC()
	defer unlockGC()
	unlock := s.lock(wsID)
	cp, err := s.getLocked(wsID, cpID)
	unlock()
	if err != nil {
		return FileDiff{}, err
	}
	if err := ctx.Err(); err != nil {
		return FileDiff{}, err
	}
	repos, err := findRepo(cp, repo)
	if err != nil {
		return FileDiff{}, err
	}
	repos, scopes, err := scopeRepos(repos, []string{path})
	if err != nil {
		return FileDiff{}, err
	}
	r := repos[0]
	rel := scopes[r.Path][0]
	if rel == "" {
		return FileDiff{}, fmt.Errorf("%w：请指定一个文件", ErrInvalid)
	}
	out := FileDiff{Rel: rel}
	dir := r.Path
	for _, part := range strings.Split(rel, "/")[:strings.Count(rel, "/")] {
		dir = filepath.Join(dir, part)
		if info, err := os.Lstat(dir); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return FileDiff{}, fmt.Errorf("%w：路径经过符号链接：%s", ErrInvalid, rel)
		}
	}
	// Images get a visual comparison; content decides, the name only tells us
	// where to look. A path that is no longer an image keeps the text answer.
	if isImageName(rel) {
		d, ok, err := s.imageFileDiff(ctx, r, rel)
		if err != nil {
			return FileDiff{}, err
		}
		if ok {
			return d, nil
		}
	}
	tmpDir, err := s.dir()
	if err != nil {
		return FileDiff{}, err
	}
	tmpDir = filepath.Join(tmpDir, "tmp")
	before := os.DevNull
	size, ok, err := s.checkpointBlobSize(ctx, r.Path, r.Commit, rel)
	if err != nil {
		return FileDiff{}, err
	}
	if ok {
		out.Before = true
		if size > MaxDiffSide {
			out.TooLarge = true
		} else {
			blob, err := s.git(ctx, r.Path, nil, nil, "cat-file", "blob", r.Commit+":"+rel)
			if err != nil {
				return FileDiff{}, err
			}
			f, err := os.CreateTemp(tmpDir, "diff-*")
			if err != nil {
				return FileDiff{}, err
			}
			defer os.Remove(f.Name())
			_, werr := f.Write(blob)
			if cerr := f.Close(); werr == nil {
				werr = cerr
			}
			if werr != nil {
				return FileDiff{}, werr
			}
			before = f.Name()
		}
	}
	after := os.DevNull
	current := filepath.Join(r.Path, filepath.FromSlash(rel))
	if info, err := os.Lstat(current); err == nil {
		switch {
		case info.IsDir() && out.Before:
			// File-to-directory replacement: checkpoint had a blob at rel,
			// working tree now has a directory, so treat the file as absent.
		case info.Mode().IsRegular() && info.Size() > MaxDiffSide:
			out.After = true
			out.TooLarge = true
		case info.Mode().IsRegular(), info.Mode()&os.ModeSymlink != 0:
			out.After = true
			after = current
		default:
			return FileDiff{}, fmt.Errorf("%w：不是普通文件：%s", ErrInvalid, rel)
		}
	} else if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return FileDiff{}, err
	}
	if out.TooLarge || !out.Before && !out.After {
		return out, nil
	}
	diff, err := s.git(ctx, tmpDir, nil, nil, "diff", "--no-index", "--no-color", "--no-ext-diff", "--no-textconv", "-U3", "--", before, after)
	if err != nil && gitExit(err) != 1 { // 1: the files differ
		return FileDiff{}, err
	}
	if bytes.Contains(diff, []byte("\nBinary files ")) || bytes.HasPrefix(diff, []byte("Binary files ")) {
		out.Binary = true
		return out, nil
	}
	if i := bytes.Index(diff, []byte("\n@@")); i >= 0 {
		out.Diff = string(diff[i+1:])
	}
	return out, nil
}

// gitExit is the exit status of a failed git command, -1 if it did not run.
func gitExit(err error) int {
	var ge *gitError
	if errors.As(err, &ge) {
		var ee *exec.ExitError
		if errors.As(ge.err, &ee) {
			return ee.ExitCode()
		}
	}
	return -1
}

func (s *Service) getLocked(wsID, cpID string) (Checkpoint, error) {
	st, err := s.readState(wsID)
	if err != nil {
		return Checkpoint{}, err
	}
	for _, cp := range st.Checkpoints {
		if cp.ID == cpID {
			return cp, nil
		}
	}
	return Checkpoint{}, ErrNotFound
}

// agentWarnings lists working Agents that a restore would pull the files
// from under: every one in the restored workspace itself (it is editing these
// roots, wherever its cwd is), and those in other workspaces of the same
// project whose cwd is in one of the selected repositories.
func (s *Service) agentWarnings(w workspace.Workspace, repos []Repo) ([]Warning, error) {
	if s.busy == nil {
		return nil, nil
	}
	busy, err := s.busy()
	if err != nil {
		// Without the list a restore could rewrite files under a working
		// Agent with no warning; refuse to preview instead (BG60-01).
		return nil, fmt.Errorf("读不到 Agent 状态，无法确认恢复会不会影响正在工作的 Agent：%w", err)
	}
	repoOf := func(cwd string) (Repo, bool) {
		if cwd == "" {
			return Repo{}, false
		}
		real, err := filepath.EvalSymlinks(cwd)
		if err != nil {
			return Repo{}, false
		}
		top := gitx.Toplevel(real)
		if top == "" {
			return Repo{}, false
		}
		topReal, err := filepath.EvalSymlinks(top)
		if err != nil {
			return Repo{}, false
		}
		for _, r := range repos {
			if r.Path == topReal {
				return r, true
			}
		}
		return Repo{}, false
	}
	seen := map[string]bool{}
	var out []Warning
	for _, a := range busy {
		if seen[a.Run] {
			continue
		}
		if a.WorkspaceID == w.ID {
			seen[a.Run] = true
			r, _ := repoOf(a.Cwd)
			out = append(out, Warning{Repo: r.Name, WorkspaceID: w.ID, WorkspaceName: w.Name, Run: a.Run, Title: a.Title, Self: true})
			continue
		}
		if w.ProjectID == "" {
			continue
		}
		ws, err := s.ws.Get(a.WorkspaceID)
		if err != nil || ws.ProjectID != w.ProjectID {
			continue
		}
		r, ok := repoOf(a.Cwd)
		if !ok {
			continue
		}
		seen[a.Run] = true
		out = append(out, Warning{Repo: r.Name, WorkspaceID: a.WorkspaceID, WorkspaceName: ws.Name, Run: a.Run, Title: a.Title})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Self && !out[j].Self })
	return out, nil
}
