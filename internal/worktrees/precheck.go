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

	"loom/internal/gitx"
)

// Merge precheck and same-file warnings across every worktree of one
// Project's repositories (featscan4 #5). The whole check is read-only:
//   - merge prediction runs `git merge-tree --write-tree` through
//     gitx.MergeTreeCached, which writes its objects to a temporary directory
//     and never touches a work tree, the index or a ref;
//   - same-file sets combine each worktree's uncommitted changes
//     (`git status`, including untracked files) with the files its branch
//     changed since the merge base, so unmanaged sessions editing by hand are
//     covered exactly like Argo-managed ones.
//
// Nothing here depends on a task, run or terminal: Git state alone decides.

// precheckWorkers bounds the git reads of one precheck, matching the listing's
// describe pool.
const precheckWorkers = 8

// MergeCheck is one worktree's predicted merge of its HEAD into the base.
type MergeCheck struct {
	Path       string   `json:"path"`
	Branch     string   `json:"branch,omitempty"`
	Head       string   `json:"head"`
	Base       string   `json:"base"`
	BaseCommit string   `json:"baseCommit"`
	Supported  bool     `json:"supported"`
	Clean      bool     `json:"clean"`
	Conflicts  []string `json:"conflicts,omitempty"`
	Error      string   `json:"error,omitempty"`
}

// SameFileWarning names two or more worktrees of one repository that each
// carry a change to the same repository-relative path.
type SameFileWarning struct {
	Path      string   `json:"path"`
	Worktrees []string `json:"worktrees"` // worktree paths, sorted
}

// PrecheckResult is the answer of GET /api/worktrees/precheck.
type PrecheckResult struct {
	// Supported is false on a git older than 2.38; same-file warnings are
	// still computed because they need no merge-tree.
	Supported bool   `json:"supported"`
	Git       string `json:"git,omitempty"`
	// Base is the requested target ref; empty means every repository used its
	// own default base.
	Base      string            `json:"base,omitempty"`
	Merges    []MergeCheck      `json:"merges"`
	SameFiles []SameFileWarning `json:"sameFiles"`
	Warnings  []string          `json:"warnings,omitempty"`
}

type precheckWorktree struct {
	repo       repoRef
	path       string
	branch     string
	head       string
	bare       bool
	missing    bool
	baseName   string
	baseCommit string
}

type precheckJob struct {
	repo      repoRef
	baseName  string
	baseSha   string
	worktrees []precheckWorktree
	// sameFiles maps a repository-relative path to the worktree paths carrying
	// a change to it.
	sameFiles map[string][]string
}

// Precheck predicts, for every worktree of the selected Project, the merge of
// its HEAD into baseRef (empty: each repository's default base) and lists the
// files several worktrees of one repository change simultaneously. projectID
// "all" (or "") covers every Project.
func (s *Service) Precheck(ctx context.Context, projectID, baseRef string) (PrecheckResult, error) {
	if s.opts.Store == nil {
		return PrecheckResult{}, errors.New("worktrees: Store 未配置")
	}
	list, err := s.selectedProjects(projectID)
	if err != nil {
		return PrecheckResult{}, err
	}
	_, repos, _ := s.projectRepos(list)
	out := PrecheckResult{Supported: true, Base: baseRef, Merges: []MergeCheck{}, SameFiles: []SameFileWarning{}}
	ok, version, err := gitx.MergeTreeSupported(ctx)
	out.Supported = ok
	if err != nil {
		out.Git = err.Error()
	} else {
		out.Git = version
	}

	type repoPrecheck struct {
		job     precheckJob
		hasJob  bool
		warning string
	}
	discoverRepo := func(repo repoRef) repoPrecheck {
		raws, err := listRaw(ctx, repo.Path)
		if err != nil {
			return repoPrecheck{warning: "仓库 " + repo.Path + " 读取失败：" + err.Error()}
		}
		baseName, baseSha := "", ""
		var warn string
		if baseRef != "" {
			baseName = baseRef
			if sha, err := gitTrim(ctx, repo.Path, "rev-parse", "--verify", "--quiet", "--end-of-options", baseRef+"^{commit}"); err == nil && sha != "" {
				baseSha = sha
			}
		} else if name, sha, err := RepoBase(ctx, repo.Path); err == nil {
			baseName, baseSha = name, sha
		} else {
			warn = "仓库 " + repo.Path + "：" + err.Error()
		}
		job := precheckJob{repo: repo, baseName: baseName, baseSha: baseSha, sameFiles: map[string][]string{}}
		for _, raw := range raws {
			missing := false
			if _, err := os.Stat(raw.Path); err != nil {
				missing = errors.Is(err, os.ErrNotExist)
			}
			job.worktrees = append(job.worktrees, precheckWorktree{
				repo: repo, path: filepath.Clean(raw.Path), branch: raw.Branch, head: raw.Head,
				bare: raw.Bare, missing: missing, baseName: baseName, baseCommit: baseSha,
			})
		}
		return repoPrecheck{job: job, hasJob: true, warning: warn}
	}
	repoResults := make([]repoPrecheck, len(repos))
	if len(repos) <= 1 {
		for i, repo := range repos {
			repoResults[i] = discoverRepo(repo)
		}
	} else {
		rsem := make(chan struct{}, precheckWorkers)
		var rwg sync.WaitGroup
		for i, repo := range repos {
			rwg.Add(1)
			rsem <- struct{}{}
			go func(idx int, rp repoRef) {
				defer func() { <-rsem; rwg.Done() }()
				repoResults[idx] = discoverRepo(rp)
			}(i, repo)
		}
		rwg.Wait()
	}
	jobs := make([]precheckJob, 0, len(repos))
	for _, rr := range repoResults {
		if rr.warning != "" {
			out.Warnings = append(out.Warnings, rr.warning)
		}
		if rr.hasJob {
			jobs = append(jobs, rr.job)
		}
	}

	sem := make(chan struct{}, precheckWorkers)
	var wg sync.WaitGroup
	var mu sync.Mutex // guards out.Merges and each job's sameFiles
	for ji := range jobs {
		job := &jobs[ji]
		for wi := range job.worktrees {
			w := &job.worktrees[wi]
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer func() { <-sem; wg.Done() }()
				s.precheckOne(ctx, job, w, ok, &mu, &out)
			}()
		}
	}
	wg.Wait()

	for _, job := range jobs {
		for path, owners := range job.sameFiles {
			if len(owners) < 2 {
				continue
			}
			sort.Strings(owners)
			out.SameFiles = append(out.SameFiles, SameFileWarning{Path: path, Worktrees: owners})
		}
	}
	sort.Slice(out.Merges, func(i, j int) bool {
		if out.Merges[i].Path != out.Merges[j].Path {
			return out.Merges[i].Path < out.Merges[j].Path
		}
		return out.Merges[i].Base < out.Merges[j].Base
	})
	sort.Slice(out.SameFiles, func(i, j int) bool {
		if out.SameFiles[i].Path != out.SameFiles[j].Path {
			return out.SameFiles[i].Path < out.SameFiles[j].Path
		}
		return out.SameFiles[i].Worktrees[0] < out.SameFiles[j].Worktrees[0]
	})
	return out, nil
}

// precheckOne handles one worktree: its merge prediction and its contribution
// to the repository's same-file map.
func (s *Service) precheckOne(ctx context.Context, job *precheckJob, w *precheckWorktree, supported bool, mu *sync.Mutex, out *PrecheckResult) {
	check := MergeCheck{Path: w.path, Branch: w.branch, Head: w.head, Base: w.baseName, BaseCommit: w.baseCommit, Supported: supported}
	switch {
	case w.missing:
		check.Error = "工作树目录不存在"
	case w.bare:
		check.Error = "裸仓库没有工作树，跳过预检"
	case w.baseCommit == "":
		check.Error = "目标基准分支无法解析"
	case w.head == "":
		check.Error = "工作树没有 HEAD"
	case supported:
		if w.head == w.baseCommit {
			check.Clean = true
		} else {
			files, err := gitx.MergeTreeCached(ctx, w.repo.Path, w.baseCommit, w.head)
			if err != nil {
				check.Error = oneLine(err.Error())
			} else {
				check.Clean = len(files) == 0
				check.Conflicts = files
			}
		}
	}

	// Same-file set: uncommitted changes of the live work tree plus every file
	// the branch changed since its merge base with the target. A checkout that
	// is missing or bare contributes nothing on disk.
	changed := map[string]bool{}
	if !w.missing && !w.bare {
		if files, truncated, err := gitx.ChangedFiles(ctx, w.path); err == nil {
			if truncated {
				// The same-file set must not look complete when the status
				// stream stopped at its cost bound. Keep the bound; say so.
				mu.Lock()
				out.Warnings = append(out.Warnings, fmt.Sprintf("工作树 %s 的未提交改动超过 %d 个，同改预警只覆盖前 %d 个", w.path, gitx.StatusLimit, gitx.StatusLimit))
				mu.Unlock()
			}
			for _, f := range files {
				changed[f] = true
			}
		} else {
			mu.Lock()
			out.Warnings = append(out.Warnings, "工作树 "+w.path+" 的未提交改动未计入同改预警，只剩分支改动（git status 失败）："+oneLine(err.Error()))
			mu.Unlock()
		}
		if w.head != "" && w.baseCommit != "" && w.head != w.baseCommit {
			// The branch side of the same-file set must fail loudly: a silent
			// fallback to uncommitted-only changes would hide committed
			// overlaps while the answer still looked complete.
			raw, err := gitx.Run(ctx, w.repo.Path, nil, "diff", "--name-only", "-z", "--no-renames", w.baseCommit+"..."+w.head, "--")
			if err != nil {
				msg := oneLine(err.Error())
				mu.Lock()
				if strings.Contains(strings.ToLower(msg), "no merge base") {
					out.Warnings = append(out.Warnings, "工作树 "+w.path+" 的分支改动未计入同改预警，只剩未提交改动（git merge-base 失败）："+msg)
				} else {
					out.Warnings = append(out.Warnings, "工作树 "+w.path+" 的分支改动未计入同改预警，只剩未提交改动（git diff 失败）："+msg)
				}
				mu.Unlock()
			} else {
				for _, f := range strings.Split(string(raw), "\x00") {
					if f != "" {
						changed[f] = true
					}
				}
			}
		}
	}

	mu.Lock()
	out.Merges = append(out.Merges, check)
	for f := range changed {
		job.sameFiles[f] = append(job.sameFiles[f], w.path)
	}
	mu.Unlock()
}

func oneLine(msg string) string {
	msg = strings.TrimSpace(msg)
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = msg[:i]
	}
	return msg
}
