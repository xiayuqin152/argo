package review

import (
	"bytes"
	"context"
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
}

// Resolve turns a Spec into commits.
func Resolve(ctx context.Context, repo string, s Spec) (Compare, error) {
	c := Compare{Kind: s.Kind, Repo: repo, Branch: currentBranch(ctx, repo)}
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
		if err != nil || sha == "" {
			return emptyTree, nil // unborn branch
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
		if base == "" {
			d, err := DefaultBaseOf(ctx, repo)
			if err != nil {
				return c, err
			}
			base, label, c.BaseSource = d.Ref, d.Ref, d.Source
			switch d.Source {
			case BaseBranch:
				// WF-10: the commit Argo recorded when it created the branch.
				label, c.TaskBase = "任务基线 "+short(d.Ref), true
			case BaseTask, BaseTaskCommit:
				c.TaskBase = true
			}
		}
		baseSha, err := commitOf(ctx, repo, base)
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
		baseSha, err := commitOf(ctx, repo, s.Base)
		// FT80-01: 「审阅这个提交」 of a root commit compares it with the empty
		// tree, which has no merge base with anything.
		rootBase := err != nil && c.Kind == KindRefs && isEmptyTree(ctx, repo, s.Base)
		if rootBase {
			baseSha, err = s.Base, nil
		}
		if err != nil {
			return c, err
		}
		headSha, err := commitOf(ctx, repo, s.Head)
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
	var rt model.Runtime
	if err := store.Read(run, "runtime.json", &rt); err == nil && !rt.Started.IsZero() {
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
	return commandChanges(ctx, c, m, snap)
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
	var out []string
	realRepo, _ := filepath.EvalSymlinks(repo)
	for _, a := range snap.Agents {
		for _, ch := range a.Changes {
			p := ch.Path
			if !filepath.IsAbs(p) {
				if cwd == "" || p == "" {
					continue
				}
				p = filepath.Join(cwd, p)
			}
			for _, r := range []string{repo, realRepo} {
				if r == "" {
					continue
				}
				rel, err := filepath.Rel(r, filepath.Clean(p))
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
				break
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
	dirs := strings.Split(path.Dir(p), "/")
	for _, d := range dirs {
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

// Files lists the changed files of c (one numstat and one name-status run,
// plus the untracked files when the working tree is compared).
func Files(ctx context.Context, c Compare) ([]File, Totals, error) {
	rng := []string{c.Base}
	if c.Head != "" {
		rng = append(rng, c.Head)
	}
	tail := append([]string{"--"}, c.Paths...)
	if c.Kind == KindAgent && len(c.Paths) == 0 {
		return []File{}, Totals{}, nil
	}
	env, done, err := c.diffEnv(ctx)
	if err != nil {
		return nil, Totals{}, err
	}
	defer done()
	num, err := gitEnv(ctx, c.Repo, env, append(append([]string{"diff", "-M", "--numstat", "-z"}, rng...), tail...)...)
	if err != nil {
		return nil, Totals{}, err
	}
	ns, err := gitEnv(ctx, c.Repo, env, append(append([]string{"diff", "-M", "--name-status", "-z"}, rng...), tail...)...)
	if err != nil {
		return nil, Totals{}, err
	}
	files := parseNameStatus(ns)
	stats := parseNumstat(num)
	for i := range files {
		if s, ok := stats[files[i].Path]; ok {
			files[i].Added, files[i].Removed, files[i].Binary = s.Added, s.Removed, s.Binary
		}
		files[i].Test = IsTest(files[i].Path)
	}
	if c.Head == "" && !c.snapshotBase {
		untracked, err := untrackedFiles(ctx, c.Repo, c.Paths)
		if err != nil {
			return nil, Totals{}, err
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

// parseNameStatus reads `git diff --name-status -z`: "M\0path\0" or
// "R100\0old\0new\0".
func parseNameStatus(b []byte) []File {
	f := strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
	out := []File{}
	for i := 0; i < len(f); {
		st := f[i]
		if st == "" {
			i++
			continue
		}
		code := st[:1]
		if (code == "R" || code == "C") && i+2 < len(f) {
			out = append(out, File{Status: code, OldPath: f[i+1], Path: f[i+2]})
			i += 3
			continue
		}
		if i+1 >= len(f) {
			break
		}
		out = append(out, File{Status: code, Path: f[i+1]})
		i += 2
	}
	return out
}

type lineStat struct {
	Added, Removed int
	Binary         bool
}

// parseNumstat reads `git diff --numstat -z`: "a\tr\tpath\0", or
// "a\tr\t\0old\0new\0" for a rename; "-\t-" marks a binary file.
func parseNumstat(b []byte) map[string]lineStat {
	f := strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
	out := map[string]lineStat{}
	for i := 0; i < len(f); i++ {
		parts := strings.SplitN(f[i], "\t", 3)
		if len(parts) != 3 {
			continue
		}
		var s lineStat
		if parts[0] == "-" && parts[1] == "-" {
			s.Binary = true
		} else {
			s.Added, _ = strconv.Atoi(parts[0])
			s.Removed, _ = strconv.Atoi(parts[1])
		}
		p := parts[2]
		if p == "" && i+2 < len(f) {
			p = f[i+2]
			i += 2
		}
		out[p] = s
	}
	return out
}

// maxCountBytes bounds the untracked files whose lines are counted.
const maxCountBytes = 1 << 20

func untrackedFiles(ctx context.Context, repo string, only []string) ([]File, error) {
	args := append([]string{"ls-files", "--others", "--exclude-standard", "-z", "--"}, only...)
	out, err := git(ctx, repo, args...)
	if err != nil {
		return nil, err
	}
	files := []File{}
	for _, p := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if p == "" {
			continue
		}
		f := File{Path: p, Status: "?", Test: IsTest(p)}
		f.Added, f.Binary = countLines(filepath.Join(repo, p))
		files = append(files, f)
	}
	return files, nil
}

// countLines counts the lines of a regular file (never following a
// symlink); binary or large files count 0.
func countLines(p string) (int, bool) {
	info, err := os.Lstat(p)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxCountBytes {
		return 0, false
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return 0, false
	}
	if bytes.IndexByte(b[:min(len(b), 8000)], 0) >= 0 {
		return 0, true
	}
	n := bytes.Count(b, []byte{'\n'})
	if len(b) > 0 && b[len(b)-1] != '\n' {
		n++
	}
	return n, false
}

// Unchanged lists the files of the compared head that did not change (the
// view's 「显示未改动文件」).
func Unchanged(ctx context.Context, c Compare, changed []File) ([]string, error) {
	var out []byte
	var err error
	if c.Head == "" {
		out, err = git(ctx, c.Repo, "ls-files", "-z")
	} else {
		out, err = git(ctx, c.Repo, "ls-tree", "-r", "--name-only", "-z", c.Head)
	}
	if err != nil {
		return nil, err
	}
	skip := map[string]bool{}
	for _, f := range changed {
		skip[f.Path] = true
	}
	list := []string{}
	for _, p := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if p != "" && !skip[p] {
			list = append(list, p)
		}
	}
	return list, nil
}
