package digest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/gitx"
)

// FT24-02 合入: what landed on each repository's integration branch in a
// multi-day window, grouped by Conventional Commits type. Read-only git.

// RepoRoot is one workspace folder that is a git checkout; several roots
// (the main checkout and its worktrees) share one repository.
type RepoRoot struct {
	Path string
	Name string
}

// MergedItem is one commit subject listed in the section. Line is its exact
// Markdown line, so the page can drop unticked items from the copy without
// rendering Markdown itself.
type MergedItem struct {
	SHA     string    `json:"sha"`
	Scope   string    `json:"scope,omitempty"`
	Subject string    `json:"subject"`
	At      time.Time `json:"at"`
	Line    string    `json:"line"`
}

// MergedGroup is one commit type. Listed types (feat, perf) carry every
// subject; fix and 未分类 carry the five most recent; the rest are counts.
type MergedGroup struct {
	Type  string       `json:"type"`
	Count int          `json:"count"`
	Items []MergedItem `json:"items,omitempty"`
}

// Merged is one repository's section. Repo is the git common directory, the
// key a branch choice is saved under.
type Merged struct {
	Repo      string        `json:"repo"`
	Name      string        `json:"name"`
	Branch    string        `json:"branch,omitempty"`
	Custom    bool          `json:"custom,omitempty"` // Branch was chosen by the user
	Total     int           `json:"total"`
	Truncated bool          `json:"truncated,omitempty"`
	Groups    []MergedGroup `json:"groups"`
	Error     string        `json:"error,omitempty"`
}

// MultiDay reports whether the window spans at least two local calendar
// days, the only windows that get a 合入 section.
func (w Window) MultiDay() bool {
	loc := w.Loc
	if loc == nil {
		loc = time.Local
	}
	if !w.To.After(w.From) {
		return false
	}
	return !startOfLocalDay(w.From, loc).Equal(startOfLocalDay(w.To.Add(-time.Nanosecond), loc))
}

// MergedLimit caps the commits read per repository and window.
const MergedLimit = 2000

const fixListed = 5

// Section order; types not listed here are counted as 其他.
var (
	mergedOrder  = []string{"feat", "perf", "fix", "refactor", "test", "docs", "chore", ""}
	mergedListed = map[string]bool{"feat": true, "perf": true}
	mergedTop    = map[string]bool{"fix": true, "": true}
	conventional = regexp.MustCompile(`^([A-Za-z]+)(?:\(([^()]*)\))?!?:\s*(.+)$`)
)

// Merger reads the sections. A repository's result is cached until its
// branch tip changes, so reopening the review costs one git call per
// repository.
type Merger struct {
	// DefaultBranch resolves a repository's default base (origin/HEAD,
	// main, master), run in any of its checkouts.
	DefaultBranch func(ctx context.Context, dir string) (string, error)

	mu     sync.Mutex
	common map[string]string // checkout path → git common dir
	cache  map[string]Merged
}

const mergedCacheMax = 64

// Collect builds one section per repository among roots, in the order the
// roots first name them. branches maps a repository (git common dir) to the
// user's chosen branch.
func (m *Merger) Collect(ctx context.Context, roots []RepoRoot, branches map[string]string, w Window) []Merged {
	type repo struct{ dir, common, name string }
	var repos []repo
	seen := map[string]bool{}
	out := []Merged{}
	for _, r := range roots {
		// A removed worktree still listed by its workspace has no history to
		// read; its repository is read through the checkouts that remain.
		if _, err := os.Stat(r.Path); errors.Is(err, os.ErrNotExist) {
			continue
		}
		common, err := m.commonDir(ctx, r.Path)
		if err != nil {
			out = append(out, Merged{Repo: r.Path, Name: r.Name, Groups: []MergedGroup{}, Error: "读取仓库失败：" + model.OneLine(err.Error())})
			continue
		}
		if seen[common] {
			continue
		}
		seen[common] = true
		repos = append(repos, repo{dir: r.Path, common: common, name: r.Name})
	}
	for _, r := range repos {
		out = append(out, m.one(ctx, r.dir, r.common, r.name, branches[r.common], w))
	}
	return out
}

func (m *Merger) commonDir(ctx context.Context, dir string) (string, error) {
	m.mu.Lock()
	c, ok := m.common[dir]
	m.mu.Unlock()
	if ok {
		return c, nil
	}
	b, err := gitx.Run(ctx, dir, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	c = filepath.Clean(strings.TrimSpace(string(b)))
	m.mu.Lock()
	if m.common == nil {
		m.common = map[string]string{}
	}
	m.common[dir] = c
	m.mu.Unlock()
	return c, nil
}

func isHexOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// ResolveBranchRef disambiguates a bare branch name against same-named Git
// tags by checking refs/heads/<branch> then refs/remotes/<branch> before
// falling back to the raw ref. Explicit full refs, HEAD, @, full OIDs,
// leading-dash inputs, and rev expressions pass through unchanged.
func ResolveBranchRef(ctx context.Context, dir, branch string) string {
	if branch == "" || branch == "HEAD" || branch == "@" ||
		strings.HasPrefix(branch, "refs/") || strings.HasPrefix(branch, "-") ||
		isHexOID(branch) ||
		strings.ContainsAny(branch, "^~:") || strings.Contains(branch, "@{") || strings.Contains(branch, "..") {
		return branch
	}
	if _, err := gitx.Run(ctx, dir, nil, "show-ref", "--verify", "--quiet", "--", "refs/heads/"+branch); err == nil {
		return "refs/heads/" + branch
	}
	if _, err := gitx.Run(ctx, dir, nil, "show-ref", "--verify", "--quiet", "--", "refs/remotes/"+branch); err == nil {
		return "refs/remotes/" + branch
	}
	return branch
}

func (m *Merger) one(ctx context.Context, dir, common, name, chosen string, w Window) Merged {
	res := Merged{Repo: common, Name: name, Groups: []MergedGroup{}}
	branch := chosen
	res.Custom = branch != ""
	if branch == "" {
		if m.DefaultBranch == nil {
			res.Error = "没有可用的默认分支解析"
			return res
		}
		b, err := m.DefaultBranch(ctx, dir)
		if err != nil {
			res.Error = model.OneLine(err.Error())
			return res
		}
		branch = b
	}
	res.Branch = branch
	resolved := ResolveBranchRef(ctx, dir, branch)
	tipOut, err := gitx.Run(ctx, dir, nil, "log", "-1", "--format=%H %ct", "--end-of-options", resolved, "--")
	if err != nil {
		res.Error = "读取分支 " + branch + " 失败：" + gitMessage(err)
		return res
	}
	tip, tipAtText, ok := strings.Cut(strings.TrimSpace(string(tipOut)), " ")
	tipSec, parseErr := strconv.ParseInt(tipAtText, 10, 64)
	if !ok || tip == "" || parseErr != nil {
		res.Error = "读取分支 " + branch + " 失败：不是有效的提交引用"
		return res
	}
	// Commits after the tip cannot exist, so every window ending after it
	// has the same answer.
	toKey := strconv.FormatInt(w.To.Unix(), 10)
	if w.To.Unix() > tipSec {
		toKey = "tip"
	}
	key := strings.Join([]string{common, branch, tip, strconv.FormatInt(w.From.Unix(), 10), toKey}, "\x00")
	m.mu.Lock()
	cached, ok := m.cache[key]
	m.mu.Unlock()
	if ok {
		cached.Custom = res.Custom
		return cached
	}
	commits, truncated, err := mergedCommits(ctx, dir, tip, tipSec, w)
	if err != nil {
		res.Error = "读取提交失败：" + gitMessage(err)
		return res
	}
	res.Total, res.Truncated = len(commits), truncated
	res.Groups = groupCommits(commits)
	m.mu.Lock()
	if m.cache == nil || len(m.cache) >= mergedCacheMax {
		m.cache = map[string]Merged{}
	}
	m.cache[key] = res
	m.mu.Unlock()
	return res
}

func gitMessage(err error) string {
	var ge *gitx.Error
	if errors.As(err, &ge) && ge.Stderr != "" {
		return model.OneLine(ge.Stderr)
	}
	return model.OneLine(err.Error())
}

type commit struct {
	sha     string
	at      time.Time
	subject string
}

// mergedCommits is what entered the branch's first-parent line inside the
// window: the non-merge commits reachable from the last first-parent commit
// before To and not from the last one before From. A merge brings its whole
// branch in on the day it was merged, whatever the commits' own dates.
func mergedCommits(ctx context.Context, dir, tip string, tipSec int64, w Window) ([]commit, bool, error) {
	last := func(before time.Time) (string, error) {
		// --until is inclusive to the second; one second earlier is "< before".
		out, err := gitx.Run(ctx, dir, nil, "rev-list", "--first-parent", "-1",
			"--until=@"+strconv.FormatInt(before.Unix()-1, 10), "--end-of-options", tip, "--")
		return strings.TrimSpace(string(out)), err
	}
	end := tip
	if w.To.Unix() <= tipSec {
		var err error
		if end, err = last(w.To); err != nil {
			return nil, false, err
		}
	}
	if end == "" {
		return nil, false, nil
	}
	start, err := last(w.From)
	if err != nil {
		return nil, false, err
	}
	args := []string{"log", "--no-merges", "--max-count=" + strconv.Itoa(MergedLimit+1), "--format=%H%x1f%ct%x1f%s%x1e", "--end-of-options", end}
	if start != "" {
		if start == end {
			return nil, false, nil
		}
		args = append(args, "^"+start)
	}
	out, err := gitx.Run(ctx, dir, nil, append(args, "--")...)
	if err != nil {
		return nil, false, err
	}
	var list []commit
	for _, rec := range strings.Split(string(out), "\x1e") {
		rec = strings.TrimSpace(rec)
		if rec == "" {
			continue
		}
		parts := strings.SplitN(rec, "\x1f", 3)
		if len(parts) != 3 {
			continue
		}
		sec, _ := strconv.ParseInt(parts[1], 10, 64)
		list = append(list, commit{sha: parts[0], at: time.Unix(sec, 0), subject: parts[2]})
	}
	truncated := len(list) > MergedLimit
	if truncated {
		list = list[:MergedLimit]
	}
	return list, truncated, nil
}

// groupCommits sorts commits into the section's types. Inside a listed type
// subjects are merged by scope (scopes A→Z, unscoped last, newest first).
func groupCommits(commits []commit) []MergedGroup {
	byType := map[string][]MergedItem{}
	for _, c := range commits {
		typ, scope, subject := "", "", model.OneLine(c.subject)
		if m := conventional.FindStringSubmatch(subject); m != nil {
			typ, scope, subject = strings.ToLower(m[1]), model.OneLine(m[2]), model.OneLine(m[3])
		}
		if !known(typ) {
			typ, scope, subject = "", "", model.OneLine(c.subject)
		}
		byType[typ] = append(byType[typ], MergedItem{
			SHA: c.sha, Scope: model.Clip(scope, 40), Subject: model.Clip(subject, 120), At: c.at,
		})
	}
	groups := []MergedGroup{}
	for _, typ := range mergedOrder {
		items := byType[typ]
		if len(items) == 0 {
			continue
		}
		g := MergedGroup{Type: typ, Count: len(items)}
		switch {
		case mergedListed[typ]:
			g.Items = items
		case mergedTop[typ]:
			sort.SliceStable(items, func(i, j int) bool { return items[i].At.After(items[j].At) })
			g.Items = items[:min(fixListed, len(items))]
		}
		sort.SliceStable(g.Items, func(i, j int) bool {
			a, b := g.Items[i], g.Items[j]
			if (a.Scope == "") != (b.Scope == "") {
				return b.Scope == ""
			}
			if a.Scope != b.Scope {
				return a.Scope < b.Scope
			}
			return a.At.After(b.At)
		})
		for i := range g.Items {
			g.Items[i].Line = mergedLine(g.Items[i])
		}
		groups = append(groups, g)
	}
	return groups
}

func known(typ string) bool {
	for _, t := range mergedOrder {
		if t == typ && t != "" {
			return true
		}
	}
	return false
}

func mergedLine(it MergedItem) string {
	if it.Scope != "" {
		return "- " + mdInline(it.Scope) + "：" + mdInline(it.Subject)
	}
	return "- " + mdInline(it.Subject)
}

// MergedLabel is the section's word for a commit type.
func MergedLabel(typ string) string {
	if typ == "" {
		return "未分类"
	}
	return typ
}
