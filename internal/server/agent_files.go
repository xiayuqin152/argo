package server

import (
	"context"
	"path/filepath"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/gitx"
	"loom/internal/review"
)

// The drawer's 改动 and 提交 (FT84-01, FT87-01) are added per detail request,
// after the run's lock is released: they ask git, and the cached team view
// is shared by every listing.

// commitView is one commit of the run (review.RunCommits) with the other
// runs it may belong to by title.
type commitView struct {
	review.Commit
	Others []commitOwner `json:"others,omitempty"`
}

type commitOwner struct {
	Run   string `json:"run"`
	Title string `json:"title"`
}

// withScopes answers v's changes and its members' reported task files
// against the lead's checkout. The slices and task cards are copied: v
// shares them with the cached view.
func withScopes(ctx context.Context, v teamView) teamView {
	request := newScopeRequest()
	paths := make([]string, 0, len(v.Changes))
	for _, c := range v.Changes {
		paths = append(paths, c.Path)
	}
	scopes := request.paths(v.CWD, paths)
	members := make([]memberView, len(v.Members))
	for i, m := range v.Members {
		m.Task = cardWithScopes(request, m.Task)
		members[i] = m
	}
	v.Members = members
	request.resolve(ctx)
	changes := make([]fileView, len(v.Changes))
	for i, c := range v.Changes {
		c.pathScope = scopes[i]
		changes[i] = c
	}
	v.Changes = changes
	return v
}

func memberWithScopes(ctx context.Context, v memberDetail) memberDetail {
	request := newScopeRequest()
	paths := make([]string, 0, len(v.Changes))
	for _, c := range v.Changes {
		paths = append(paths, c.Path)
	}
	scopes := request.paths(v.checkout, paths)
	v.Task = cardWithScopes(request, v.Task)
	if c := v.Task; c != nil && c.Worktree != nil {
		// Copy the cached projection before attaching this request's Git facts.
		cp, w := *c, *c.Worktree
		source := providers.InspectTaskDiffSource(ctx, &providers.TaskWorktree{
			Repo: w.Repo, Branch: w.Branch, Base: w.Base, BaseCommit: w.BaseCommit,
			Path: w.Path, Adopted: w.Adopted,
		}, c.Report)
		w.Source = &source
		cp.Worktree = &w
		v.Task = &cp
	}
	request.resolve(ctx)
	for i := range v.Changes {
		v.Changes[i].pathScope = scopes[i] // built for this request alone
	}
	return v
}

// cardWithScopes answers the report's changed files against the task's own
// directory, one entry per report.changed.
func cardWithScopes(request *scopeRequest, c *taskCard) *taskCard {
	if c == nil || c.Report == nil || len(c.Report.Changed) == 0 {
		return c
	}
	paths := make([]string, len(c.Report.Changed))
	for i, p := range c.Report.Changed {
		if !filepath.IsAbs(p) && c.Workdir != "" {
			p = filepath.Join(c.Workdir, p)
		}
		paths[i] = p
	}
	cp := *c
	cp.ChangedScopes = request.paths(c.Workdir, paths)
	return &cp
}

// commitsView is the drawer's 提交 section: the checkout it was read from,
// and the commits, or why they could not be read.
type commitsView struct {
	Repo  string       `json:"repo"`
	Name  string       `json:"name,omitempty"` // a group's repository as the review names it
	Items []commitView `json:"items"`
	// Groups (FT175-01): an Agent at a workspace root that is no checkout
	// has its commits per repository it worked in; Repo and Items are then
	// empty.
	Groups []commitsView `json:"groups,omitempty"`
	// Earlier: the run worked before the oldest reflog entry read, so older
	// commits may be missing (BG135-02).
	Earlier bool   `json:"earlier,omitempty"`
	Error   string `json:"error,omitempty"`
}

// teamCommits reads the run's commits from the reflog of the lead's
// checkout. A lead in no git work tree (a workspace root) gets them per
// repository it worked in (FT175-01); nil when there are none.
func (s *Server) teamCommits(ctx context.Context, run, cwd string) *commitsView {
	if cwd == "" {
		return nil
	}
	root := gitx.WorkTreeOf(gitx.RealPath(cwd))
	if root == "" {
		return s.rootCommits(ctx, run)
	}
	return s.checkoutCommits(ctx, run, root)
}

// rootCommits are the groups of a workspace-root run: one per repository
// of review.TouchedRepos with commits (or an error) in it.
func (s *Server) rootCommits(ctx context.Context, run string) *commitsView {
	m, err := store.Manifest(run)
	if err != nil {
		return nil
	}
	ws, err := s.workspaceOf(m.WorkspaceID)
	if err != nil {
		return nil
	}
	repos, err := review.TouchedRepos(ctx, ws, run)
	if err != nil || len(repos) == 0 {
		return nil
	}
	v := &commitsView{Items: []commitView{}}
	for _, r := range repos {
		g := s.checkoutCommits(ctx, run, r.Repo)
		if len(g.Items) == 0 && g.Error == "" && !g.Earlier {
			continue
		}
		g.Name = r.Name
		v.Groups = append(v.Groups, *g)
	}
	if len(v.Groups) == 0 {
		return nil
	}
	return v
}

// checkoutCommits reads the run's commits from the reflog of the checkout
// at root.
func (s *Server) checkoutCommits(ctx context.Context, run, root string) *commitsView {
	v := &commitsView{Repo: root, Items: []commitView{}}
	gitDir, _, ok := gitx.Dirs(root)
	if !ok {
		v.Error = "读不到 " + root + " 的 git 目录"
		return v
	}
	m, busy, err := s.agents.busy(run)
	if err != nil {
		v.Error = err.Error()
		return v
	}
	list, earlier, err := review.RunCommits(ctx, m, busy, root, gitDir, s.agents.busyBy)
	if err != nil {
		v.Error = err.Error()
		return v
	}
	v.Earlier = earlier
	titles := map[string]string{}
	for _, c := range list {
		cv := commitView{Commit: c}
		cv.Commit.Others = nil
		for _, o := range c.Others {
			if _, ok := titles[o]; !ok {
				titles[o] = s.agents.titleOf(o)
			}
			cv.Others = append(cv.Others, commitOwner{Run: o, Title: titles[o]})
		}
		v.Items = append(v.Items, cv)
	}
	return v
}

// busy is run's manifest and busy spans, read under its lock.
func (h *agentHub) busy(run string) (manifest model.Manifest, busy review.Busy, err error) {
	e, err := h.load(run)
	if err != nil {
		return manifest, busy, err
	}
	defer e.mu.Unlock()
	return e.manifest, review.BusyOf(e.manifest, e.snap, time.Now()), nil
}

// busyBy is review.BusyFunc over the hub: no snapshot copy.
func (h *agentHub) busyBy(m model.Manifest, wait time.Duration) (review.Busy, bool) {
	if !h.ensureLoadedBy(m.ID, time.Now().Add(wait)) {
		return review.Busy{}, false
	}
	_, b, err := h.busy(m.ID)
	return b, err == nil
}

// titleOf is another run's shown title: its last built view, else the same
// title rule on its snapshot, else the profile name.
func (h *agentHub) titleOf(run string) string {
	e, err := h.entry(run)
	if err != nil {
		return run
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.view.Title != "" {
		return e.view.Title
	}
	if e.loaded() && len(e.snap.Agents) > 0 {
		if t := agentTitle(e.manifest, e.snap, e.snap.Agents[0], h.s.projectName(e.manifest.WorkspaceID)); t != "" {
			return t
		}
	}
	if e.manifest.Profile.Name != "" {
		return e.manifest.Profile.Name
	}
	return run
}
