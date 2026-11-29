package worktrees

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"loom/internal/gitx"
	"loom/internal/paths"
	"loom/internal/workspace"
)

// RescuePrefix holds the commits the confirmed prune saved (BG80-01).
const RescuePrefix = "refs/argo/rescue/"

// Rescued is one saved commit (FT139-01): refs/argo/rescue/<worktree>-<sha8>.
type Rescued struct {
	Repo     string    `json:"repo"`
	RepoName string    `json:"repoName"`
	Ref      string    `json:"ref"`
	Name     string    `json:"name"`     // the ref without RescuePrefix
	Worktree string    `json:"worktree"` // Name without "-<sha8>": the cleared directory's name
	Commit   string    `json:"commit"`
	Subject  string    `json:"subject"`
	Time     time.Time `json:"time"`
	Base     string    `json:"base,omitempty"`
	Ahead    int       `json:"ahead"` // commits not in Base
}

// ErrRescueMoved: the ref no longer points at the commit the user saw.
var ErrRescueMoved = errors.New("保存的提交已变化，请刷新")

// rescued lists one repository's saved commits, oldest first.
func rescued(ctx context.Context, repo repoRef, baseName, baseCommit string) ([]Rescued, error) {
	out, err := gitx.Run(ctx, repo.Path, nil, "for-each-ref", "--sort=committerdate",
		"--format=%(refname)%00%(objectname)%00%(committerdate:iso-strict)%00%(subject)", RescuePrefix)
	if err != nil {
		return nil, err
	}
	var list []Rescued
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.SplitN(line, "\x00", 4)
		if len(f) != 4 {
			continue
		}
		r := Rescued{Repo: repo.Path, RepoName: repo.Name, Ref: f[0], Name: strings.TrimPrefix(f[0], RescuePrefix), Commit: f[1], Subject: f[3], Base: baseName}
		r.Worktree = r.Name
		if i := strings.LastIndex(r.Name, "-"); i > 0 && len(r.Name)-i-1 == 8 && strings.HasPrefix(r.Commit, r.Name[i+1:]) {
			r.Worktree = r.Name[:i]
		}
		r.Time, _ = time.Parse(time.RFC3339, f[2])
		if baseCommit != "" {
			if n, err := gitTrim(ctx, repo.Path, "rev-list", "--count", baseCommit+".."+r.Commit); err == nil {
				r.Ahead, _ = strconv.Atoi(n)
			}
		}
		list = append(list, r)
	}
	return list, nil
}

// RescuedFor lists the saved commits of the Project's repository repo that
// were saved for a worktree at path (FT139-01: a task restored after its
// worktree was cleared).
func (s *Service) RescuedFor(ctx context.Context, project, repo, path string) ([]Rescued, error) {
	ref, err := s.projectRepo(project, repo)
	if err != nil {
		return nil, err
	}
	list, err := rescued(ctx, ref, "", "")
	if err != nil {
		return nil, err
	}
	want := rescueDirName(path)
	var out []Rescued
	for _, r := range list {
		if r.Worktree == want {
			out = append(out, r)
		}
	}
	return out, nil
}

// CheckoutRequest makes a worktree from a saved commit: a new branch Branch
// at Commit, at Path (default: where a task worktree named Branch goes).
type CheckoutRequest struct {
	Project, Repo, Ref, Commit, Branch, Path string
}

// CheckoutRescued creates the worktree. The ref must still point at Commit
// (the user chose that commit); git refuses an existing branch or directory.
// The saved ref stays until the user deletes it.
func (s *Service) CheckoutRescued(ctx context.Context, req CheckoutRequest) (string, error) {
	repo, err := s.projectRepo(req.Project, req.Repo)
	if err != nil {
		return "", err
	}
	if err := s.rescueAt(ctx, repo, req.Ref, req.Commit); err != nil {
		return "", err
	}
	branch := strings.TrimSpace(req.Branch)
	if branch == "" || strings.HasPrefix(branch, "-") {
		return "", fmt.Errorf("%w：需要新分支名", ErrInvalid)
	}
	if _, err := gitx.Run(ctx, repo.Path, nil, "check-ref-format", "--branch", branch); err != nil {
		return "", fmt.Errorf("%w：分支名 %q 不合法", ErrInvalid, branch)
	}
	path := req.Path
	if path == "" {
		path = workspace.WorktreeDest(repo.Path, branch)
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%w：需要绝对路径", ErrInvalid)
	}
	if _, err := os.Lstat(path); err == nil {
		return "", fmt.Errorf("%w：%s 已存在", workspace.ErrConflict, path)
	}
	if _, err := gitx.Run(ctx, repo.Path, nil, "worktree", "add", "-b", branch, "--", path, req.Commit); err != nil {
		return "", fmt.Errorf("新建 worktree 失败：%w", err)
	}
	return path, nil
}

// DeleteRescued drops a saved commit, only while the ref still points at the
// commit the user confirmed.
func (s *Service) DeleteRescued(ctx context.Context, project, repoPath, ref, commit string) error {
	repo, err := s.projectRepo(project, repoPath)
	if err != nil {
		return err
	}
	if err := s.rescueAt(ctx, repo, ref, commit); err != nil {
		return err
	}
	if _, err := gitx.Run(ctx, repo.Path, nil, "update-ref", "-d", ref, commit); err != nil {
		return fmt.Errorf("%w：%v", ErrRescueMoved, err)
	}
	return nil
}

func (s *Service) rescueAt(ctx context.Context, repo repoRef, ref, commit string) error {
	if !strings.HasPrefix(ref, RescuePrefix) || len(ref) == len(RescuePrefix) || strings.Contains(ref, "..") {
		return fmt.Errorf("%w：不是保存的提交：%q", ErrInvalid, ref)
	}
	if commit == "" {
		return fmt.Errorf("%w：缺少提交号", ErrInvalid)
	}
	got, err := gitTrim(ctx, repo.Path, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil || got != commit {
		return ErrRescueMoved
	}
	return nil
}

// projectRepo is the Project's repository whose checkout path is path.
func (s *Service) projectRepo(project, path string) (repoRef, error) {
	if project == "" || project == "all" {
		return repoRef{}, fmt.Errorf("%w：需要具体项目", ErrInvalid)
	}
	p, err := s.opts.Store.GetProject(project)
	if err != nil {
		return repoRef{}, err
	}
	_, repos, _ := s.projectRepos([]workspace.Project{p})
	for _, r := range repos {
		if paths.Canonical(r.Path) == paths.Canonical(path) {
			return r, nil
		}
	}
	return repoRef{}, ErrNotWorktree
}
