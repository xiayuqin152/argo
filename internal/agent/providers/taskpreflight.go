package providers

import (
	"context"
	"sort"
	"sync"

	"loom/internal/agent/model"
	"loom/internal/gitx"
)

// Merge preflight (FT30-02): before an LD merges a batch of task branches,
// `git merge-tree` tells which ones conflict with the integration branch and
// with each other, without touching any checkout (gitx.MergeTree).

// PreflightRow is one ended worktree family against its target.
type PreflightRow struct {
	Family     string   `json:"family"`
	Name       string   `json:"name"`
	Repo       string   `json:"repo"`
	Branch     string   `json:"branch"`
	Head       string   `json:"head"`
	Into       string   `json:"into"`
	IntoCommit string   `json:"intoCommit"`
	Conflicts  []string `json:"conflicts"` // with Into; empty merges cleanly
	Error      string   `json:"error,omitempty"`
}

// PreflightPair is two families whose branches conflict with each other, or
// whose check failed (Error).
type PreflightPair struct {
	A     string   `json:"a"`
	B     string   `json:"b"`
	Files []string `json:"files"`
	Error string   `json:"error,omitempty"`
}

// Preflight is the merge preflight of a board. Supported is false on a git
// older than 2.38 (Git names it); nothing is checked then.
type Preflight struct {
	Supported bool            `json:"supported"`
	Git       string          `json:"git,omitempty"`
	Rows      []PreflightRow  `json:"rows"`
	Pairs     []PreflightPair `json:"pairs"`
}

// preflightWorkers bounds the merge-trees run at once (each is one git
// process, ~30 ms on loom; a board of 12 families needs 78).
const preflightWorkers = 4

func mergeConflicts(repo, a, b string) ([]string, error) {
	return gitx.MergeTreeCached(context.Background(), repo, a, b)
}

// PreflightOptions narrows rows by direct-child hierarchy before running
// MergePreflight.
type PreflightOptions struct {
	Into         string
	Parent       string
	LeadChildren bool
}

// MergePreflightWithOptions filters rows to direct child families when Parent
// or LeadChildren is set and runs MergePreflight on the selected subset.
func MergePreflightWithOptions(rows []BoardRow, opts PreflightOptions) Preflight {
	if opts.Parent != "" && opts.LeadChildren {
		return Preflight{Supported: true, Rows: []PreflightRow{}, Pairs: []PreflightPair{}}
	}
	if opts.Parent == "" && !opts.LeadChildren {
		return MergePreflight(rows, opts.Into)
	}
	var parentIDs map[string]bool
	if opts.Parent != "" {
		parentIDs = map[string]bool{opts.Parent: true}
		for _, r := range rows {
			matched := r.Family == opts.Parent || r.Latest == opts.Parent
			if !matched {
				for _, rid := range r.roundIDs {
					if rid == opts.Parent {
						matched = true
						break
					}
				}
			}
			if matched {
				parentIDs[r.Family] = true
				parentIDs[r.Latest] = true
				for _, rid := range r.roundIDs {
					parentIDs[rid] = true
				}
			}
		}
	}
	filtered := make([]BoardRow, 0, len(rows))
	for _, r := range rows {
		if r.ParentTaskID == nil {
			continue
		}
		if opts.LeadChildren {
			if *r.ParentTaskID == "" {
				filtered = append(filtered, r)
			}
			continue
		}
		if *r.ParentTaskID != "" && parentIDs[*r.ParentTaskID] {
			filtered = append(filtered, r)
		}
	}
	return MergePreflight(filtered, opts.Into)
}

// MergePreflight checks every ended family of rows that has a worktree: its
// branch against into (empty: the family's own base ref), and each pair of
// branches of one repository against each other. Only committed work counts.
func MergePreflight(rows []BoardRow, into string) Preflight {
	out := Preflight{Supported: true, Rows: []PreflightRow{}, Pairs: []PreflightPair{}}
	ok, version, err := gitx.MergeTreeSupported(context.Background())
	if !ok {
		out.Supported, out.Git = false, version
		if err != nil {
			out.Git = model.OneLine(err.Error())
		}
		return out
	}
	for _, r := range rows {
		w := r.Worktree
		if w == nil || !(TaskMeta{Status: r.State}).Ended() {
			continue
		}
		p := PreflightRow{Family: r.Family, Name: r.Name, Repo: w.Repo, Branch: w.Branch, Into: firstNonEmpty(into, w.Base), Conflicts: []string{}}
		var err error
		if p.Head, err = gitTrim(w.Repo, "rev-parse", "--verify", "--quiet", "--end-of-options", "refs/heads/"+w.Branch+"^{commit}"); err != nil || p.Head == "" {
			p.Error = "分支 " + w.Branch + " 不存在"
		} else if p.IntoCommit, err = gitTrim(w.Repo, "rev-parse", "--verify", "--quiet", "--end-of-options", resolveBaseRef(w.Repo, p.Into)+"^{commit}"); err != nil || p.IntoCommit == "" {
			p.Error = "目标 " + p.Into + " 不存在"
		}
		out.Rows = append(out.Rows, p)
	}
	type job struct {
		repo, a, b string
		row        int // -1 for a pair
		pair       [2]int
	}
	var jobs []job
	for i, p := range out.Rows {
		if p.Error == "" {
			jobs = append(jobs, job{repo: p.Repo, a: p.IntoCommit, b: p.Head, row: i})
		}
	}
	for i := range out.Rows {
		for j := i + 1; j < len(out.Rows); j++ {
			a, b := out.Rows[i], out.Rows[j]
			if a.Error == "" && b.Error == "" && a.Repo == b.Repo && a.Head != b.Head {
				jobs = append(jobs, job{repo: a.Repo, a: a.Head, b: b.Head, row: -1, pair: [2]int{i, j}})
			}
		}
	}
	results := make([][]string, len(jobs))
	errs := make([]error, len(jobs))
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(preflightWorkers, len(jobs)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := range next {
				results[k], errs[k] = mergeConflicts(jobs[k].repo, jobs[k].a, jobs[k].b)
			}
		}()
	}
	for k := range jobs {
		next <- k
	}
	close(next)
	wg.Wait()
	for k, j := range jobs {
		msg := ""
		if errs[k] != nil {
			msg = model.OneLine(errs[k].Error())
		}
		switch {
		case j.row >= 0 && msg != "":
			out.Rows[j.row].Error = msg
		case j.row >= 0:
			out.Rows[j.row].Conflicts = append([]string{}, results[k]...)
		case msg != "" || len(results[k]) > 0:
			out.Pairs = append(out.Pairs, PreflightPair{A: out.Rows[j.pair[0]].Family, B: out.Rows[j.pair[1]].Family, Files: append([]string{}, results[k]...), Error: msg})
		}
	}
	sort.SliceStable(out.Pairs, func(i, j int) bool {
		if out.Pairs[i].A != out.Pairs[j].A {
			return out.Pairs[i].A < out.Pairs[j].A
		}
		return out.Pairs[i].B < out.Pairs[j].B
	})
	return out
}
