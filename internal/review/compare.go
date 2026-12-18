package review

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/gitx"
	"loom/internal/paths"
)

// Kinds of comparison (docs/api.md v1.12「对比对象」).
const (
	KindWorktree = "worktree" // uncommitted: working tree + index against HEAD (default)
	KindBranch   = "branch"   // merge-base(base, HEAD) → working tree (or HEAD with Committed)
	KindRefs     = "refs"     // any two refs
	KindAgent    = "agent"    // one Agent's files, from its start commit to the working tree
	KindMR       = "mr"       // an MR: merge-base(target, head) → head
)

// Modes of a two-ref comparison (v1.9).
const (
	ModeMergeBase = "merge-base"
	ModeDirect    = "direct"
)

// Spec says what to compare. Repo is the repository top level (checked by
// the caller); refs are validated here.
type Spec struct {
	Kind      string `json:"kind"`
	Base      string `json:"base,omitempty"`
	Head      string `json:"head,omitempty"`
	Mode      string `json:"mode,omitempty"`
	Committed bool   `json:"committed,omitempty"` // branch: leave out uncommitted changes
	Run       string `json:"run,omitempty"`       // agent
}

// Compare is a resolved Spec. Head "" means the working tree.
type Compare struct {
	Kind    string `json:"kind"`
	Repo    string `json:"repo"`
	Mode    string `json:"mode,omitempty"`
	BaseRef string `json:"baseRef"`
	// BaseSource tells where a default base came from (DefaultBaseOf:
	// task, branch-base, task-commit, origin, main, master); "" when the
	// base was given.
	BaseSource  string `json:"baseSource,omitempty"`
	Base        string `json:"base"` // commit (or the empty tree)
	HeadRef     string `json:"headRef"`
	Head        string `json:"head"` // commit, "" = working tree
	Uncommitted bool   `json:"uncommitted"`
	Branch      string `json:"branch,omitempty"` // checked-out branch
	// TaskBase: branch with no base given, compared against what the task
	// started from (BaseSource task, branch-base or task-commit), not a guess.
	TaskBase bool     `json:"taskBase,omitempty"`
	Paths    []string `json:"paths,omitempty"` // agent: the files it changed (repo-relative)
	// Inferred tells how an Agent's base was found: "snapshot" (the working
	// tree it started from, RV-07), "edit" (the working tree before its first
	// edit of a file in this repository, FT174-01), "start" (the last commit
	// before it started: changes the user had then count as the Agent's), or
	// "head" (no such commit: its files against HEAD).
	Inferred string `json:"inferred,omitempty"`
	// Shell are the Paths an Agent changed through commands rather than its
	// edit tools, attributed by modification time (attribution.go); Unlisted
	// counts files changed while it worked that are not listed because
	// another Agent was working in the repository at the same time; Unknown
	// counts the ones not listed because a run whose record cannot be read
	// may have been working then (its directory and turns are unknown).
	Shell    []string `json:"shell,omitempty"`
	Unlisted int      `json:"unlisted,omitempty"`
	Unknown  int      `json:"unknown,omitempty"`
	// ViaCommits counts files that came in with commits after the Agent
	// started (a pull, a checkout, a commit: RF-2); Truncated the command
	// changes left out over the list limit (RF-4). Neither is listed.
	ViaCommits int `json:"viaCommits,omitempty"`
	Truncated  int `json:"truncated,omitempty"`
	// snapshotBase: Base is a working-tree snapshot (since.go), so the list
	// is read through a private index that also holds the untracked files
	// (worktreeIndex); the right side of the diff is the working tree.
	snapshotBase bool
	// Since is the review point of a since comparison.
	Since *SincePoint `json:"since,omitempty"`
	// started is an Agent comparison's start, for SavedAt.
	started time.Time
	// run and changedAt (repo-relative path → the Agent's latest change:
	// its edit record, or the modification time of a command change) are an
	// Agent comparison's, for File.AlsoBy.
	run       string
	changedAt map[string]time.Time
	// sharedIdx reuses one WorktreeIndex for attribution and the file list
	// or candidate count within a request.
	sharedIdx *worktreeIndexCache
}

// Resolve turns a Spec into commits.
func Resolve(ctx context.Context, repo string, s Spec) (Compare, error) {
	return resolveCompare(ctx, repo, s, nil)
}

func resolveCompare(ctx context.Context, repo string, s Spec, sharedIdx *worktreeIndexCache) (Compare, error) {
	c := Compare{Kind: s.Kind, Repo: repo, Branch: currentBranch(ctx, repo), sharedIdx: sharedIdx}
	if c.Kind == "" {
		c.Kind = KindWorktree
	}
	mode := s.Mode
	if mode == "" {
		mode = ModeMergeBase
	}
	if mode != ModeMergeBase && mode != ModeDirect {
		return c, invalid("mode 只能是 merge-base 或 direct")
	}
	// HEAD, or the empty tree in a repository without commits. A HEAD that
	// names a commit git cannot read is an error, not an empty repository
	// (that would show every file as added).
	head := func() (string, error) {
		if sha, err := commitOf(ctx, repo, "HEAD"); err == nil {
			return sha, nil
		}
		sha, err := gitLine(ctx, repo, "rev-parse", "--verify", "--quiet", "HEAD")
		// An unborn HEAD still names a branch. A broken ref can also
		// make rev-parse exit 1, but symbolic-ref fails in that case.
		if gitx.ExitCode(err) == 1 && c.Branch != "" {
			return emptyTreeOID(ctx, repo)
		}
		if err != nil {
			return "", fmt.Errorf("无法读取 HEAD：%w", err)
		}
		if _, err := git(ctx, repo, "cat-file", "commit", sha); err != nil {
			return "", err
		}
		return "", invalid("HEAD（%s）不是提交", short(sha))
	}
	switch c.Kind {
	case KindWorktree:
		base, err := head()
		if err != nil {
			return c, err
		}
		c.BaseRef, c.Base, c.HeadRef, c.Uncommitted = "HEAD", base, "", true
	case KindBranch:
		base, label := s.Base, s.Base
		var baseSha string
		var err error
		if base == "" {
			var d DefaultBaseInfo
			d, err = DefaultBaseOf(ctx, repo)
			if err != nil {
				return c, err
			}
			base, label, c.BaseSource = d.Ref, d.Ref, d.Source
			switch d.Source {
			case BaseBranch:
				// WF-10: the commit Argo recorded when it created the branch.
				label, c.TaskBase = "任务基线 "+short(d.Ref), true
			case BaseTask:
				c.TaskBase = true
				base = resolveBaseRef(ctx, repo, d.Ref)
			case BaseTaskCommit:
				c.TaskBase = true
			case BaseOrigin:
				base = "refs/remotes/" + d.Ref
			case BaseMain, BaseMaster:
				base = "refs/heads/" + d.Ref
			}
			baseSha, err = commitOfRef(ctx, repo, base, label)
		} else {
			baseSha, err = commitOfBranchOrRef(ctx, repo, base)
		}
		if err != nil {
			return c, err
		}
		headSha, err := commitOf(ctx, repo, "HEAD")
		if err != nil {
			return c, err
		}
		c.Mode, c.BaseRef = mode, label
		c.Base = baseSha
		if mode == ModeMergeBase {
			if c.Base, err = mergeBase(ctx, repo, baseSha, headSha); err != nil {
				return c, err
			}
		}
		if s.Committed {
			c.HeadRef, c.Head = "HEAD", headSha
		} else {
			c.Uncommitted = true
		}
	case KindRefs, KindMR:
		if s.Base == "" || s.Head == "" {
			return c, invalid("需要 base 和 head")
		}
		headSha, err := commitOfBranchOrRef(ctx, repo, s.Head)
		if err != nil {
			return c, err
		}
		baseSha, err := commitOfBranchOrRef(ctx, repo, s.Base)
		rootBase := false
		if err != nil && c.Kind == KindRefs {
			// Commit links supply the empty tree for a root commit. Commit
			// notices always request <sha>^, even for the first commit.
			empty, treeErr := emptyTreeOID(ctx, repo)
			if treeErr != nil {
				return c, treeErr
			}
			notice := s.Base == s.Head+"^" && len(s.Head) >= 7 && strings.HasPrefix(headSha, s.Head)
			if s.Base == empty || notice && isRootCommit(ctx, repo, headSha) {
				baseSha, rootBase, err = empty, true, nil
			}
		}
		if err != nil {
			return c, err
		}
		if c.Kind == KindMR {
			mode = ModeMergeBase // same as the Codebase diff
		}
		c.Mode, c.BaseRef, c.HeadRef, c.Base, c.Head = mode, s.Base, s.Head, baseSha, headSha
		if mode == ModeMergeBase && !rootBase {
			if c.Base, err = mergeBase(ctx, repo, baseSha, headSha); err != nil {
				return c, err
			}
		}
	case KindAgent:
		base, err := head()
		if err != nil {
			return c, err
		}
		if err := agentCompare(ctx, &c, s.Run, base); err != nil {
			return c, err
		}
	default:
		return c, invalid("未知的对比对象 %q", c.Kind)
	}
	return c, nil
}

func mergeBase(ctx context.Context, repo, a, b string) (string, error) {
	sha, err := gitLine(ctx, repo, "merge-base", a, b)
	if err != nil || sha == "" {
		return "", invalid("%s 和 %s 没有共同祖先，可改用 direct 模式", short(a), short(b))
	}
	return sha, nil
}

func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

// agentCompare finds where the Agent started: the last commit before its
// start time (runtime.json, else the manifest's creation), compared to the
// working tree and limited to the files it changed: its edit records plus
// its command changes (attribution.go). Without such a commit its files are
// compared against HEAD.
func agentCompare(ctx context.Context, c *Compare, run, head string) error {
	if run == "" {
		return invalid("需要 Agent 的 run")
	}
	m, err := store.Manifest(run) // validates the id
	if err != nil {
		return invalid("找不到 Agent %s", run)
	}
	start := m.Created
	rt, rtErr := store.ReadWrapperProcess(run)
	hasRT := rtErr == nil
	if hasRT && !rt.Started.IsZero() {
		start = rt.Started
	}
	c.Uncommitted, c.HeadRef = true, ""
	snap, ok := snapshotOf(m, 0)
	if !ok {
		return invalid("读不到 Agent %s 的记录", run)
	}
	c.Paths, c.changedAt = agentPaths(c.Repo, m.CWD, snap)
	c.run = run
	c.BaseRef, c.Base, c.Inferred = "HEAD", head, "head"
	c.started = start
	if b, ok := agentBase(ctx, run, c.Repo); ok {
		// RV-07: the working tree it started from, so changes the user
		// already had are not the Agent's.
		c.BaseRef, c.Base, c.Inferred, c.snapshotBase = "启动时的工作区", b.Commit, InferredSnapshot, true
		if b.Why == BaseEdit {
			c.BaseRef, c.Inferred = "首次编辑前的工作区", InferredEdit
		}
		if c.started.IsZero() || b.At.Before(c.started) {
			c.started = b.At
		}
	} else if !start.IsZero() {
		sha, err := gitLine(ctx, c.Repo, "rev-list", "-1", "--before="+start.UTC().Format(time.RFC3339), "HEAD")
		if err == nil && sha != "" {
			c.BaseRef, c.Base, c.Inferred = sha, sha, "start"
		}
	}
	return commandChanges(ctx, c, m, rt, hasRT, snap)
}

// How an Agent comparison's base was found (Compare.Inferred).
const (
	InferredSnapshot = "snapshot"
	InferredEdit     = "edit"
)

// agentPaths are the snapshot's changed files that lie in repo, relative to
// it, and when each was last changed; a relative record (Codex apply_patch)
// counts from cwd ("" skips it).
func agentPaths(repo, cwd string, snap model.Snapshot) ([]string, map[string]time.Time) {
	seen := map[string]time.Time{}
	if repo == "" {
		return nil, seen
	}
	type dirRes struct {
		path string
		ok   bool
	}
	dirCache := map[string]dirRes{}
	resolveDir := func(dir string) (string, bool) {
		dir = filepath.Clean(dir)
		if r, ok := dirCache[dir]; ok {
			return r.path, r.ok
		}
		anc := existingDir(dir)
		realAnc, err := filepath.EvalSymlinks(anc)
		if err != nil {
			dirCache[dir] = dirRes{dir, false}
			return dir, false
		}
		res := realAnc
		if anc != dir {
			tail, err := filepath.Rel(anc, dir)
			if err != nil || tail == ".." || strings.HasPrefix(tail, "../") {
				dirCache[dir] = dirRes{dir, false}
				return dir, false
			}
			res = filepath.Join(realAnc, tail)
		}
		dirCache[dir] = dirRes{res, true}
		return res, true
	}
	cleanRepo := filepath.Clean(repo)
	realRepo, repoOK := resolveDir(cleanRepo)
	baseCWD := ""
	if cwd != "" {
		cleanCWD := filepath.Clean(cwd)
		if repoOK {
			if rc, ok := resolveDir(cleanCWD); ok {
				baseCWD = rc
			} else {
				baseCWD = cleanCWD
			}
		} else {
			baseCWD = cleanCWD
		}
	}
	var out []string
	for _, a := range snap.Agents {
		for _, ch := range a.Changes {
			p := ch.Path
			if p == "" {
				continue
			}
			if !filepath.IsAbs(p) {
				if baseCWD == "" {
					continue
				}
				p = filepath.Join(baseCWD, p)
			}
			cleanP := filepath.Clean(p)
			var rel string
			var err error
			if repoOK {
				if rd, ok := resolveDir(filepath.Dir(cleanP)); ok {
					rel, err = filepath.Rel(realRepo, filepath.Join(rd, filepath.Base(cleanP)))
				} else {
					rel, err = filepath.Rel(cleanRepo, cleanP)
				}
			} else {
				rel, err = filepath.Rel(cleanRepo, cleanP)
			}
			if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
				continue
			}
			at, ok := seen[rel]
			if !ok {
				out = append(out, rel)
			}
			if !ok || ch.At.After(at) {
				seen[rel] = ch.At
			}
		}
	}
	sort.Strings(out)
	return out, seen
}

// File is one changed file. Path is repo-relative (the new path of a rename).
type File struct {
	Path    string `json:"path"`
	OldPath string `json:"oldPath,omitempty"`
	Status  string `json:"status"` // A M D R C T U, ? for untracked
	Added   int    `json:"added"`
	Removed int    `json:"removed"`
	Binary  bool   `json:"binary,omitempty"`
	Test    bool   `json:"test"`
	// Generated: a lock file, vendored or generated code (generated.go,
	// FT71-02); counted apart, never also Test.
	Generated bool `json:"generated,omitempty"`
	// Source "shell": an Agent comparison found the file through a command
	// change, not an edit record (Compare.Shell).
	Source string `json:"source,omitempty"`
	// SavedAt: in an Agent comparison, when the user last saved this file
	// in Loom's VS Code after the Agent started (RV-07, FT50-02 「你也改过」).
	SavedAt *time.Time `json:"savedAt,omitempty"`
	// AlsoBy: in an Agent comparison, other Agents that changed this file
	// after the Agent started while it changed it after they started
	// (FT10-03, 「也被 X 改过」).
	AlsoBy []OtherAgent `json:"alsoBy,omitempty"`
}

// OtherAgent is another Agent run of File.AlsoBy.
type OtherAgent struct {
	Run   string `json:"run"`
	WS    string `json:"ws"`
	Title string `json:"title"`
}

// OverlapFunc returns, for absolute paths run changed at the given times,
// the other runs that changed the same files where neither saw the other's
// edit when it started; keyed by the given paths.
type OverlapFunc func(run string, changed map[string]time.Time) map[string][]OtherAgent

var overlapHints atomic.Pointer[OverlapFunc]

// SetOverlaps installs loomd's same-file hints. Unset, AlsoBy stays empty.
func SetOverlaps(f OverlapFunc) { overlapHints.Store(&f) }

// Count is a total of files and lines.
type Count struct {
	Files   int `json:"files"`
	Added   int `json:"added"`
	Removed int `json:"removed"`
}

// Totals splits a total into production, test (v1.9) and generated code
// (FT71-02).
type Totals struct {
	Count
	Prod      Count `json:"prod"`
	Test      Count `json:"test"`
	Generated Count `json:"generated"`
}

func (t *Totals) add(f File) {
	part := &t.Prod
	switch {
	case f.Generated:
		part = &t.Generated
	case f.Test:
		part = &t.Test
	}
	for _, c := range []*Count{&t.Count, part} {
		c.Files++
		c.Added += f.Added
		c.Removed += f.Removed
	}
}

// IsTest is the v1.9 rule: a test/, tests/, __tests__/ or testdata/
// directory anywhere in the path, or a file named *_test.*, *.test.*,
// *.spec.* or test_*.py. Everything else is production code.
func IsTest(p string) bool {
	p = filepath.ToSlash(p)
	for rem := path.Dir(p); len(rem) > 0; {
		var d string
		if i := strings.IndexByte(rem, '/'); i >= 0 {
			d = rem[:i]
			rem = rem[i+1:]
		} else {
			d = rem
			rem = ""
		}
		switch d {
		case "test", "tests", "__tests__", "testdata":
			return true
		}
	}
	name := path.Base(p)
	stem := name
	if i := strings.IndexByte(name, '.'); i >= 0 {
		stem = name[:i]
	}
	switch {
	case strings.HasSuffix(stem, "_test") && strings.Contains(name, "."):
		return true
	case strings.Contains(name, ".test.") || strings.Contains(name, ".spec."):
		return true
	case strings.HasPrefix(name, "test_") && strings.HasSuffix(name, ".py"):
		return true
	}
	return false
}

// A literal pathspec also matches descendants. Limit the inputs before
// Git pairs renames, so a file replaced by a directory cannot bring its
// unrelated children into an Agent comparison or a single-file patch.
func filePathspecs(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	parents := make(map[string]bool, len(paths))
	for _, p := range paths {
		parents[p] = false
	}
	for _, p := range paths {
		for i := range p {
			if p[i] == '/' {
				parents[p[:i]] = true
			}
		}
	}
	escape := strings.NewReplacer("\\", "\\\\", "*", "\\*", "?", "\\?", "[", "\\[")
	specs := make([]string, 0, 2*len(paths))
	for _, p := range paths {
		if !parents[p] {
			// A trailing slash also excludes a gitlink at p. Match only descendants.
			specs = append(specs, ":(literal)"+p, ":(exclude,glob)"+escape.Replace(p)+"/**")
			continue
		}
		// Excluding p/** would hide a selected child too. An escaped glob
		// matches the exact name, plus its own spelling as a literal. Pick
		// a spelling we can safely exclude, even for names like [\a]bc.
		first, tail := "\\"+p[:1], escape.Replace(p[1:])
		for chars := first; ; chars += first {
			pattern := "[" + chars + "]" + tail
			if _, used := parents[pattern]; !used {
				specs = append(specs, ":(glob)"+pattern, ":(exclude,literal)"+pattern)
				break
			}
		}
	}
	return specs
}

func (c Compare) diffRange() []string {
	if c.Head != "" {
		return []string{c.Base, c.Head}
	}
	return []string{c.Base}
}

func (c Compare) separateUntracked() bool { return c.Head == "" && !c.snapshotBase }

// Keep Git from collapsing private intent-to-add entries into sparse trees.
// The single-file preview has only the empty blob in its object directory.
func diffArgs(revs []string, flags ...string) []string {
	args := []string{"--no-literal-pathspecs", "-c", "index.sparse=false", "diff", "--no-ext-diff", "--no-textconv", "--no-color"}
	args = append(args, flags...)
	args = append(args, revs...)
	return append(args, "--")
}

func (c Compare) listDiff(ctx context.Context, paths []string, flags ...string) ([]byte, error) {
	env, err := c.diffEnv(ctx)
	if err != nil {
		return nil, err
	}
	args := gitx.WithoutHooks("-c", "diff.autoRefreshIndex="+strconv.FormatBool(c.Head == ""), "-c", "core.splitIndex=false")
	args = append(args, diffArgs(c.diffRange(), flags...)...)
	return gitx.RunEnv(ctx, c.Repo, env, nil, append(args, filePathspecs(paths)...)...)
}

// Files lists the changed files of c (one raw+numstat diff run, plus the
// untracked files concurrently when the working tree is compared).
func Files(ctx context.Context, c Compare) ([]File, Totals, error) {
	if c.Kind == KindAgent && len(c.Paths) == 0 {
		return []File{}, Totals{}, nil
	}
	done, err := c.prepareIndex(ctx)
	if err != nil {
		return nil, Totals{}, err
	}
	defer done()
	var (
		uDone           chan struct{}
		cancelUntracked context.CancelFunc
		untracked       []File
		uErr            error
	)
	if c.separateUntracked() {
		var uCtx context.Context
		uCtx, cancelUntracked = context.WithCancel(ctx)
		defer cancelUntracked()
		uDone = make(chan struct{})
		go func() {
			defer close(uDone)
			untracked, uErr = c.untrackedFiles(uCtx)
		}()
	}
	raw, diffErr := c.listDiff(ctx, c.Paths, "-M", "--raw", "--numstat", "-z")
	if diffErr != nil {
		if uDone != nil {
			cancelUntracked()
			<-uDone
		}
		return nil, Totals{}, diffErr
	}
	files := parseRawNumstat(raw)
	if uDone != nil {
		<-uDone
		if uErr != nil {
			return nil, Totals{}, uErr
		}
		files = append(files, untracked...)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	if len(c.Shell) > 0 {
		shell := map[string]bool{}
		for _, p := range c.Shell {
			shell[p] = true
		}
		for i := range files {
			if shell[files[i].Path] {
				files[i].Source = "shell"
			}
		}
	}
	if c.Kind == KindAgent && !c.started.IsZero() {
		for i := range files {
			if at, ok := SavedSince(filepath.Join(c.Repo, files[i].Path), c.started); ok {
				files[i].SavedAt = &at
			}
		}
	}
	markGenerated(ctx, c, files)
	if p := overlapHints.Load(); c.Kind == KindAgent && p != nil && *p != nil && len(c.changedAt) > 0 {
		changed := map[string]time.Time{}
		for _, f := range files {
			if at, ok := c.changedAt[f.Path]; ok {
				changed[filepath.Join(c.Repo, f.Path)] = at
			}
		}
		also := (*p)(c.run, changed)
		for i := range files {
			files[i].AlsoBy = also[filepath.Join(c.Repo, files[i].Path)]
		}
	}
	var t Totals
	for _, f := range files {
		t.add(f)
	}
	return files, t, nil
}

type lineStat struct {
	Added, Removed int
	Binary         bool
}

// parseRawNumstat reads `git diff --raw --numstat -z`: leading raw records
// (":<m1> <m2> <o1> <o2> <status>\0path\0", or "\0old\0new\0" for R/C),
// followed by numstat records ("a\tr\tpath\0", or "a\tr\t\0old\0new\0" for
// renames; "-\t-" marks a binary file).
func parseRawNumstat(b []byte) []File {
	if len(b) == 0 {
		return []File{}
	}
	rem := string(b)
	nextTok := func() (string, bool) {
		if len(rem) == 0 {
			return "", false
		}
		if i := strings.IndexByte(rem, 0); i >= 0 {
			tok := rem[:i]
			rem = rem[i+1:]
			return tok, true
		}
		tok := rem
		rem = ""
		return tok, true
	}
	files := []File{}
	for len(rem) > 0 && rem[0] == ':' {
		hdr, ok := nextTok()
		if !ok {
			break
		}
		sp := strings.LastIndexByte(hdr, ' ')
		if sp < 0 || sp+1 >= len(hdr) {
			continue
		}
		code := hdr[sp+1 : sp+2]
		if code == "R" || code == "C" {
			oldPath, ok1 := nextTok()
			newPath, ok2 := nextTok()
			if !ok1 || !ok2 {
				break
			}
			files = append(files, File{Status: code, OldPath: oldPath, Path: newPath})
		} else {
			p, ok := nextTok()
			if !ok {
				break
			}
			files = append(files, File{Status: code, Path: p})
		}
	}
	stats := make(map[string]lineStat, len(files))
	for len(rem) > 0 {
		rec, ok := nextTok()
		if !ok {
			break
		}
		t1 := strings.IndexByte(rec, '\t')
		if t1 < 0 {
			continue
		}
		rest := rec[t1+1:]
		t2 := strings.IndexByte(rest, '\t')
		if t2 < 0 {
			continue
		}
		addStr := rec[:t1]
		remStr := rest[:t2]
		p := rest[t2+1:]
		var st lineStat
		if addStr == "-" && remStr == "-" {
			st.Binary = true
		} else {
			st.Added, _ = strconv.Atoi(addStr)
			st.Removed, _ = strconv.Atoi(remStr)
		}
		if p == "" {
			_, ok1 := nextTok()
			newPath, ok2 := nextTok()
			if !ok1 || !ok2 {
				break
			}
			p = newPath
		}
		stats[p] = st
	}
	for i := range files {
		if st, ok := stats[files[i].Path]; ok {
			files[i].Added, files[i].Removed, files[i].Binary = st.Added, st.Removed, st.Binary
		}
		files[i].Test = IsTest(files[i].Path)
	}
	return files
}

// maxCountBytes bounds the untracked files whose lines are counted.
const maxCountBytes = 1 << 20

func (c Compare) untrackedNames(ctx context.Context, only []string) ([]byte, error) {
	args := gitx.WithoutHooks("--no-literal-pathspecs", "ls-files", "--others", "--exclude-standard", "-z", "--")
	return gitx.RunEnv(ctx, c.Repo, c.sharedIdx.env, nil, append(args, filePathspecs(only)...)...)
}

func (c Compare) untrackedFiles(ctx context.Context) ([]File, error) {
	out, err := c.untrackedNames(ctx, c.Paths)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return []File{}, nil
	}
	// Match the empty index used by untrackedPatch. A staged attributes
	// file missing on disk must not supply a different diff driver here.
	dir, err := os.MkdirTemp("", "loom-review-attrs-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(dir, "index")}
	raw, err := gitx.RunEnv(ctx, c.Repo, env, out, gitx.WithoutHooks("check-attr", "-z", "--stdin", "diff")...)
	if err != nil {
		return nil, err
	}
	// check-attr emits path NUL attribute NUL value NUL for each input.
	attrs := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	cfg, err := untrackedDiffConfig(ctx, c.Repo, attrs)
	if err != nil {
		return nil, err
	}
	files := make([]File, 0, len(attrs)/3)
	buf := make([]byte, 32<<10)
	for i := 0; i+2 < len(attrs); i += 3 {
		p := attrs[i]
		if strings.HasSuffix(p, "/") {
			continue // embedded checkout, not a file in this repository
		}
		f := File{Path: p, Status: "?", Test: IsTest(p)}
		f.Added, f.Binary, f.Generated = cfg.untrackedStats(filepath.Join(c.Repo, p), buf, attrs[i+2])
		files = append(files, f)
	}
	return files, nil
}

type diffConfig struct {
	bigFileThreshold int64
	binary           map[string]bool
}

// Let Git parse its size units and named drivers' boolean values, once per
// list. The diff and -diff attributes directly force text and binary.
func untrackedDiffConfig(ctx context.Context, repo string, attrs []string) (diffConfig, error) {
	var cfg diffConfig
	size, err := gitLine(ctx, repo, "config", "--type=int", "--default=512m", "--get", "core.bigFileThreshold")
	if err != nil {
		return cfg, err
	}
	if cfg.bigFileThreshold, err = strconv.ParseInt(size, 10, 64); err != nil {
		return cfg, err
	}
	for i := 2; i < len(attrs); i += 3 {
		switch attrs[i] {
		case "set", "unset", "unspecified":
			continue
		}
		out, err := git(ctx, repo, "config", "--type=bool", "-z", "--get-regexp", "^diff\\..*\\.binary$")
		if err != nil && gitx.ExitCode(err) != 1 { // 1 means no matching settings
			return cfg, err
		}
		cfg.binary = make(map[string]bool)
		for entry := range strings.SplitSeq(string(out), "\x00") {
			if key, val, ok := strings.Cut(entry, "\n"); ok {
				driver := strings.TrimSuffix(strings.TrimPrefix(key, "diff."), ".binary")
				cfg.binary[driver] = val == "true"
			}
		}
		break
	}
	return cfg, nil
}

// Reuse the first block for the generated-code header. Above the line-count
// cap we still need the header and, unless forced text, Git's binary probe.
func (cfg diffConfig) untrackedStats(p string, buf []byte, diff string) (lines int, binary, generated bool) {
	binary, forced := cfg.binary[diff]
	switch diff {
	case "set":
		binary, forced = false, true
	case "unset":
		return 0, true, false
	case "unspecified":
		binary, forced = false, false
	}
	if binary {
		return 0, true, false
	}
	f, err := paths.OpenRegular(p, os.O_RDONLY, 0)
	if err != nil {
		return 0, false, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, false, false
	}
	if !forced && info.Size() > cfg.bigFileThreshold {
		return 0, true, false
	}
	if len(buf) < generatedHead {
		buf = make([]byte, generatedHead)
	}
	const binaryProbeBytes = 8000
	limit := maxCountBytes + 1
	if info.Size() > maxCountBytes {
		limit = binaryProbeBytes
		if forced {
			limit = generatedHead
		}
	}
	var total int
	var last byte
	for {
		n, rerr := io.ReadFull(f, buf[:min(len(buf), limit-total)])
		if n > 0 {
			chunk := buf[:n]
			if !forced && total < binaryProbeBytes {
				probe := min(n, binaryProbeBytes-total)
				if bytes.IndexByte(chunk[:probe], 0) >= 0 {
					return 0, true, false
				}
			}
			if total == 0 {
				generated = generatedMark.Match(chunk[:min(n, generatedHead)])
			}
			total += n
			if total == limit {
				return 0, false, generated
			}
			lines += bytes.Count(chunk, []byte{'\n'})
			last = chunk[n-1]
		}
		if rerr != nil {
			if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
				break
			}
			return 0, false, generated
		}
	}
	if total > 0 && last != '\n' {
		lines++
	}
	return lines, false, generated
}

// Unchanged lists the files of the compared head that did not change (the
// view's 「显示未改动文件」).
func Unchanged(ctx context.Context, c Compare, changed []File) ([]string, error) {
	var out []byte
	var err error
	if c.Head == "" {
		done, prepareErr := c.prepareIndex(ctx)
		if prepareErr != nil {
			return nil, prepareErr
		}
		defer done()
		out, err = gitx.RunEnv(ctx, c.Repo, c.sharedIdx.env, nil, gitx.WithoutHooks("ls-files", "-z")...)
	} else {
		out, err = git(ctx, c.Repo, "ls-tree", "-r", "--name-only", "-z", c.Head)
	}
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return []string{}, nil
	}
	skip := make(map[string]struct{}, len(changed))
	for _, f := range changed {
		skip[f.Path] = struct{}{}
	}
	s := string(out)
	list := make([]string, 0, strings.Count(s, "\x00"))
	for rem := s; len(rem) > 0; {
		var p string
		if i := strings.IndexByte(rem, 0); i >= 0 {
			p = rem[:i]
			rem = rem[i+1:]
		} else {
			p = rem
			rem = ""
		}
		if p != "" {
			if _, ok := skip[p]; !ok {
				list = append(list, p)
			}
		}
	}
	return list, nil
}
