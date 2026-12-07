package server

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"

	"loom/internal/discover"
	"loom/internal/gitx"
	"loom/internal/paths"
	"loom/internal/workspace"
	"loom/internal/worktrees"
	"loom/internal/worktreesetup"
)

// Multi-repo tasks (docs/api.md v1.10 「多仓库任务」). A task is the set of
// worktrees sharing one directory name across the workspace's repos.
//
// 4-tier deadlock-free lock order:
//   Tier 1: "n:"+dir (createTask only)
//   Tier 2: "p:"+projectID (all task mutation handlers)
//   Tier 3: sorted deduplicated "r:"+canonicalCommonDir (around AddRepoWorktreesSparse only)
//   Tier 4: leaf s.retiredMu / s.WS.mu

type keyedLockEntry struct {
	mu   sync.Mutex
	refs int
}

// keyedLocks serializes operations per string key without holding a global lock
// across unrelated projects or repositories. Zero-value safe.
type keyedLocks struct {
	mu    sync.Mutex
	locks map[string]*keyedLockEntry
}

func (k *keyedLocks) lock(keys ...string) func() {
	if len(keys) == 0 {
		return func() {}
	}
	sorted := make([]string, 0, len(keys))
	for _, key := range keys {
		if key != "" {
			sorted = append(sorted, key)
		}
	}
	if len(sorted) == 0 {
		return func() {}
	}
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)

	entries := make([]*keyedLockEntry, len(sorted))
	k.mu.Lock()
	if k.locks == nil {
		k.locks = make(map[string]*keyedLockEntry)
	}
	for i, key := range sorted {
		e := k.locks[key]
		if e == nil {
			e = &keyedLockEntry{}
			k.locks[key] = e
		}
		e.refs++
		entries[i] = e
	}
	k.mu.Unlock()

	for _, e := range entries {
		e.mu.Lock()
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			for i := len(entries) - 1; i >= 0; i-- {
				entries[i].mu.Unlock()
			}
			k.mu.Lock()
			for i, key := range sorted {
				e := entries[i]
				e.refs--
				if e.refs == 0 && k.locks[key] == e {
					delete(k.locks, key)
				}
			}
			k.mu.Unlock()
		})
	}
}

func (k *keyedLocks) tryLock(key string) (func(), bool) {
	if key == "" {
		return func() {}, true
	}
	k.mu.Lock()
	e := k.locks[key]
	if e != nil {
		if !e.mu.TryLock() {
			k.mu.Unlock()
			return nil, false
		}
		e.refs++
		k.mu.Unlock()
	} else {
		if k.locks == nil {
			k.locks = make(map[string]*keyedLockEntry)
		}
		e = &keyedLockEntry{refs: 1}
		e.mu.Lock()
		k.locks[key] = e
		k.mu.Unlock()
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			e.mu.Unlock()
			k.mu.Lock()
			e.refs--
			if e.refs == 0 && k.locks[key] == e {
				delete(k.locks, key)
			}
			k.mu.Unlock()
		})
	}, true
}

func (k *keyedLocks) has(key string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	_, ok := k.locks[key]
	return ok
}

func repoLockKey(p string) string {
	if _, common, ok := gitx.Dirs(p); ok && common != "" {
		return "r:" + paths.Canonical(common)
	}
	return "r:" + paths.Canonical(p)
}

func (s *Server) hasRetiredTaskName(name string) (bool, error) {
	s.retiredMu.Lock()
	defer s.retiredMu.Unlock()
	retired, err := workspace.OpenRetired()
	if err != nil {
		return false, err
	}
	return retired.Has(name)
}

func (s *Server) addRetiredTaskName(name string) error {
	s.retiredMu.Lock()
	defer s.retiredMu.Unlock()
	retired, err := workspace.OpenRetired()
	if err != nil {
		return err
	}
	return retired.Add(name)
}

type taskResult struct {
	Name      string        `json:"name"`
	Repos     []taskRepo    `json:"repos"`
	Workspace workspaceView `json:"workspace"`
}

type taskRepo struct {
	Name string `json:"name"`
	Repo string `json:"repo"`
	workspace.Created
}

// conflictName answers a task name that is in use with 409 and a free
// suggestion.
func conflictName(w http.ResponseWriter, msg, suggestion string) {
	writeJSON(w, http.StatusConflict, map[string]string{"error": msg, "suggestion": suggestion})
}

// sparseChoice is how a task creation asks for a partial checkout (2026-11):
// one of the repository's saved presets by name, or explicit
// repository-relative directories. Both empty would be ambiguous; one of them
// is required when the field is present.
type sparseChoice struct {
	Preset string   `json:"preset"`
	Dirs   []string `json:"dirs"`
}

// sparseFor resolves a request's checkout choice for one repository. An
// unknown preset name or an empty directory list is a caller error, never a
// silent full checkout.
func sparseFor(repo string, c *sparseChoice) ([]string, error) {
	if c == nil {
		return nil, nil
	}
	switch {
	case c.Preset != "" && len(c.Dirs) > 0:
		return nil, invalid("sparse 只能选预设或目录列表中的一个")
	case c.Preset != "":
		return worktreesetup.PresetDirs(repo, c.Preset)
	case len(c.Dirs) > 0:
		// AddRepoWorktreesSparse validates the list against the repository.
		return c.Dirs, nil
	}
	return nil, invalid("sparse 需要 preset 或 dirs")
}

func (s *Server) createTask(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name  string            `json:"name"`
		Repos []string          `json:"repos"`
		Base  string            `json:"base"`
		Bases map[string]string `json:"bases"` // per repo (as listed in repos), over base
		// Sparse selects a partial checkout for every repo of this task
		// (2026-11); absent means full checkouts.
		Sparse *sparseChoice `json:"sparse"`
		// Requirement is what the task is for (FT39-01), stored with it.
		Requirement *workspace.Requirement `json:"requirement"`
		// Nonce names this request (BG251-01): stored with the task it
		// creates, so a page reloaded while waiting claims only its own.
		Nonce string `json:"nonce"`
	}
	if err := decode(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	if !validNonce(body.Nonce) {
		fail(w, invalid("nonce 只能是 1–64 个字母、数字、- 或 _"))
		return
	}
	if body.Requirement != nil {
		req, err := workspace.CleanRequirement(*body.Requirement)
		if err != nil {
			fail(w, err)
			return
		}
		body.Requirement = &req
	}
	if !gitx.ValidBranch(body.Name) || len(body.Name) > 200 {
		fail(w, invalid("任务名不合法 %q（需通过 git check-ref-format --branch，且不以 - 开头）", body.Name))
		return
	}
	if len(body.Repos) > maxRoots {
		fail(w, invalid("仓库过多"))
		return
	}
	id := r.PathValue("id")
	ws, err := s.WS.Get(id)
	if err != nil {
		fail(w, err)
		return
	}
	dir := workspace.TaskDir(body.Name)
	unlock := s.taskLocks.lock("n:"+dir, "p:"+ws.ProjectID)
	defer unlock()
	ws, err = s.WS.Get(id)
	if err != nil {
		unlock()
		fail(w, err)
		return
	}
	repos, err := ws.RepoRoots(body.Repos)
	if err != nil {
		unlock()
		fail(w, err)
		return
	}
	taken := func(name string) bool {
		if len(ws.TaskRoots(name)) > 0 {
			return true
		}
		if used, err := s.hasRetiredTaskName(name); err != nil || used {
			return true
		}
		for _, repo := range repos {
			if _, err := os.Lstat(workspace.WorktreeDest(repo.Path, name)); err == nil {
				return true
			}
		}
		return false
	}
	if len(ws.TaskRoots(dir)) > 0 && !ws.TaskRetired(dir) {
		sug := workspace.Suggest(body.Name, taken)
		unlock()
		conflictName(w, fmt.Sprintf("任务 %s 已存在，请用「追加仓库」", dir), sug)
		return
	}
	used, err := s.hasRetiredTaskName(dir)
	if err != nil {
		unlock()
		fail(w, err)
		return
	}
	if used || ws.TaskRetired(dir) {
		sug := workspace.Suggest(body.Name, taken)
		unlock()
		conflictName(w, fmt.Sprintf("任务名 %s 用过（Agent 会话历史会串到新任务），请换一个名字", dir), sug)
		return
	}
	repoPaths := make([]string, len(repos))
	bases := make([]string, len(repos))
	repoKeys := make([]string, len(repos))
	for i, repo := range repos {
		repoPaths[i], bases[i] = repo.Path, body.Base
		repoKeys[i] = repoLockKey(repo.Path)
	}
	for rid, base := range body.Bases {
		one, err := ws.RepoRoots([]string{rid})
		if err != nil {
			unlock()
			fail(w, err)
			return
		}
		i := slices.IndexFunc(repos, func(r workspace.Root) bool { return r.Path == one[0].Path })
		if i < 0 {
			unlock()
			fail(w, invalid("bases 里的仓库 %q 不在 repos 里", rid))
			return
		}
		bases[i] = base
	}
	sparseSets := make([][]string, len(repos))
	for i, repo := range repos {
		dirs, err := sparseFor(repo.Path, body.Sparse)
		if err != nil {
			unlock()
			fail(w, err)
			return
		}
		sparseSets[i] = dirs
	}
	unlockRepos := s.taskLocks.lock(repoKeys...)
	defer unlockRepos()
	created, err := workspace.AddRepoWorktreesSparse(repoPaths, body.Name, bases, sparseSets)
	unlockRepos()
	if err != nil {
		unlock()
		fail(w, err)
		return
	}
	if err := s.addRetiredTaskName(dir); err != nil {
		unlock()
		fail(w, fmt.Errorf("worktree 已创建，但记录任务名失败：%w", err))
		return
	}
	out, err := s.finishTask(ws, dir, repos, created, true, body.Requirement, body.Nonce)
	unlock()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// validNonce: empty (none) or 1–64 of [A-Za-z0-9_-].
func validNonce(n string) bool {
	if len(n) > 64 {
		return false
	}
	for _, c := range n {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// finishTask adds exactly the worktrees explicitly created by this request.
func (s *Server) finishTask(ws workspace.Workspace, dir string, repos []workspace.Root, created []workspace.Created, create bool, req *workspace.Requirement, nonce string) (taskResult, error) {
	var newRoots []workspace.Root
	for _, c := range created {
		root, err := workspace.MakeRoot(c.Path)
		if err != nil {
			return taskResult{}, fmt.Errorf("worktree 已创建，但无法加入工作区：%w", err)
		}
		newRoots = append(newRoots, root)
	}
	saved, err := s.WS.FinishTask(ws.ID, dir, newRoots, create, req, nonce)
	if err != nil {
		return taskResult{}, fmt.Errorf("worktree 已创建，但保存工作区失败：%w", err)
	}
	out := taskResult{Name: dir, Repos: make([]taskRepo, len(created)), Workspace: view(saved)}
	for i, c := range created {
		out.Repos[i] = taskRepo{Name: strings.TrimSuffix(newRoots[i].Name, " · "+newRoots[i].Worktree), Repo: repos[i].Repo, Created: c}
	}
	return out, nil
}

func (s *Server) addTaskRepo(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Repo   string        `json:"repo"`
		Base   string        `json:"base"`
		Sparse *sparseChoice `json:"sparse"`
	}
	if err := decode(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	id := r.PathValue("id")
	ws, err := s.WS.Get(id)
	if err != nil {
		fail(w, err)
		return
	}
	unlock := s.taskLocks.lock("p:" + ws.ProjectID)
	defer unlock()
	ws, err = s.WS.Get(id)
	if err != nil {
		unlock()
		fail(w, err)
		return
	}
	name := r.PathValue("name")
	existing := ws.TaskRoots(name)
	if len(existing) == 0 || ws.TaskRetired(name) {
		unlock()
		taskNotFound(w, name)
		return
	}
	repos, err := ws.RepoRoots([]string{body.Repo})
	if err != nil {
		unlock()
		fail(w, err)
		return
	}
	for _, t := range existing {
		if workspace.SameRepo(t.Path, repos[0].Path) {
			unlock()
			fail(w, fmt.Errorf("%w：任务 %s 已包含仓库 %s", workspace.ErrConflict, name, t.Repo))
			return
		}
	}
	sparseDirs, err := sparseFor(repos[0].Path, body.Sparse)
	if err != nil {
		unlock()
		fail(w, err)
		return
	}
	unlockRepo := s.taskLocks.lock(repoLockKey(repos[0].Path))
	defer unlockRepo()
	created, err := workspace.AddRepoWorktreesSparse([]string{repos[0].Path}, taskBranch(existing, name), []string{body.Base}, [][]string{sparseDirs})
	unlockRepo()
	if err != nil {
		unlock()
		fail(w, err)
		return
	}
	out, err := s.finishTask(ws, name, repos, created, false, nil, "")
	unlock()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// taskBranch is the branch a task's worktrees have checked out ("fix/x" for
// the task directory "fix-x").
func taskBranch(existing []workspace.Root, name string) string {
	// A task linked by a branch (BG309-01) may be named after it in any of
	// several ways; its members' shared branch is the one to continue.
	shared := existing[0].Branch
	for _, r := range existing {
		if r.Branch != shared {
			shared = ""
		}
	}
	if shared != "" {
		return shared
	}
	for _, r := range existing {
		// A task linked by branch (FT105-01) is named after it without its
		// first segment ("trace/x" → "x").
		if h, err := discover.ReadHead(r.Path); err == nil && h.Branch != "" && (workspace.TaskDir(h.Branch) == name || workspace.BranchTaskName(h.Branch) == name) {
			return h.Branch
		}
	}
	return name
}

// setTaskRequirement is PUT /api/workspaces/{id}/tasks/{name}/requirement
// {text, url}: replaces what the task is for; both empty clears it (FT39-01).
func (s *Server) setTaskRequirement(w http.ResponseWriter, r *http.Request) {
	var body workspace.Requirement
	if err := decode(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	req, err := workspace.CleanRequirement(body)
	if err != nil {
		fail(w, err)
		return
	}
	name := r.PathValue("name")
	saved, err := s.WS.SetTaskRequirement(r.PathValue("id"), name, req)
	if errors.Is(err, workspace.ErrNotFound) {
		taskNotFound(w, name)
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "workspace": view(saved)})
}

// setTaskOf is PUT /api/workspaces/{id}/task-of {path, task} (FT105-01):
// 「归入任务」 puts one worktree of the Workspace into task; an empty task
// returns it to the automatic grouping. Only the grouping changes.
func (s *Server) setTaskOf(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
		Task string `json:"task"`
	}
	if err := decodeStrict(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	id := r.PathValue("id")
	ws, err := s.WS.Get(id)
	if err != nil {
		fail(w, err)
		return
	}
	unlock := s.taskLocks.lock("p:" + ws.ProjectID)
	defer unlock()
	saved, err := s.WS.SetTaskOf(id, body.Path, body.Task)
	unlock()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "workspace": view(saved)})
}

// taskBase fetches the default branch of one repository's origin for a new
// task worktree (WF-03). It runs before, and outside, the task lock: the page
// calls it once per chosen repository to show progress, then creates the
// task with the bases it got. {repo, branch} is a new task's branch; {repo,
// task} an existing task the repository is being added to. A remote that
// cannot be read is 502 {error, local}: git's own message and the local
// branch the user may continue from instead.
func (s *Server) taskBase(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Repo   string `json:"repo"`
		Branch string `json:"branch"`
		Task   string `json:"task"`
	}
	if err := decode(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	ws, err := s.WS.Get(r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	repos, err := ws.RepoRoots([]string{body.Repo})
	if err != nil {
		fail(w, err)
		return
	}
	branch := body.Branch
	if body.Task != "" {
		existing := ws.TaskRoots(body.Task)
		if len(existing) == 0 || ws.TaskRetired(body.Task) {
			taskNotFound(w, body.Task)
			return
		}
		branch = taskBranch(existing, body.Task)
	}
	rb, err := workspace.FetchRemoteBase(r.Context(), repos[0].Path, branch)
	var fe *workspace.FetchError
	if errors.As(err, &fe) {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": fe.Msg, "local": fe.Local})
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rb)
}

// reviewFetch updates the remote-tracking refs a comparison of one of the
// workspace's git roots names, before the page opens it (WF-13: the user
// ticked 「先 fetch」). Same limits and 502 {error, local} as taskBase.
func (s *Server) reviewFetch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Repo string   `json:"repo"`
		Refs []string `json:"refs"`
	}
	if err := decode(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	if len(body.Refs) == 0 || len(body.Refs) > 2 {
		fail(w, invalid("refs 需要 1 到 2 个引用（空字符串是默认基准）"))
		return
	}
	ws, err := s.WS.Get(r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	if !slices.ContainsFunc(ws.Roots, func(x workspace.Root) bool { return x.Path == body.Repo }) {
		writeError(w, http.StatusForbidden, fmt.Errorf("%s 不是该工作区的目录", body.Repo))
		return
	}
	fetched, err := workspace.FetchRefs(r.Context(), body.Repo, body.Refs)
	var fe *workspace.FetchError
	if errors.As(err, &fe) {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": fe.Msg, "local": fe.Local})
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"fetched": fetched})
}

type taskChanges struct {
	Name      string                      `json:"name"`
	Worktrees []workspace.WorktreeChanges `json:"worktrees"`
}

// taskChanges lists the uncommitted work of each worktree of a task, for
// the delete confirmation. Read-only.
func (s *Server) taskChanges(w http.ResponseWriter, r *http.Request) {
	ws, err := s.WS.Get(r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	name := r.PathValue("name")
	roots := ws.TaskRoots(name)
	if len(roots) == 0 || ws.TaskRetired(name) {
		taskNotFound(w, name)
		return
	}
	writeJSON(w, http.StatusOK, taskChanges{Name: name, Worktrees: workspace.Changes(r.Context(), roots)})
}

// deleteTask retires the Project's task group. Every root and context remains
// authorized; no Git worktree, branch, file, editor or terminal is removed.
func (s *Server) deleteTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	name := r.PathValue("name")
	ws, err := s.WS.Get(id)
	if err != nil {
		fail(w, err)
		return
	}
	unlock := s.taskLocks.lock("p:" + ws.ProjectID)
	defer unlock()
	saved, err := s.WS.RetireTask(id, name)
	if err != nil {
		unlock()
		fail(w, err)
		return
	}
	err = s.addRetiredTaskName(name)
	unlock()
	if err != nil {
		fail(w, fmt.Errorf("任务已退役，目录与会话保留，但记录已用任务名失败：%w", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "workspace": view(saved)})
}

// restoreTask is POST /api/workspaces/{id}/tasks/{name}/restore: undo a
// retirement (FT46-04). missing names the worktrees no longer on disk; the
// rest come back as they were.
func (s *Server) restoreTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	name := r.PathValue("name")
	ws, err := s.WS.Get(id)
	if errors.Is(err, workspace.ErrNotFound) {
		writeError(w, http.StatusNotFound, fmt.Errorf("没有已退役的任务 %s", name))
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	unlock := s.taskLocks.lock("p:" + ws.ProjectID)
	defer unlock()
	saved, missing, err := s.WS.UnretireTask(id, name)
	unlock()
	if errors.Is(err, workspace.ErrNotFound) {
		writeError(w, http.StatusNotFound, fmt.Errorf("没有已退役的任务 %s", name))
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	if missing == nil {
		missing = []string{}
	}
	// FT139-01: a missing worktree whose commit the prune saved can be built
	// again from it; name those commits (read-only, nothing is created here).
	rescued := map[string][]worktrees.Rescued{}
	if len(missing) > 0 {
		repoByPath := make(map[string]string, len(saved.Roots))
		for _, root := range saved.Roots {
			if root.Repo != "" {
				repoByPath[root.Path] = root.Repo
			}
		}
		svc := s.worktreeService()
		for _, p := range missing {
			repo := repoByPath[p]
			if repo == "" {
				continue
			}
			if list, err := svc.RescuedFor(r.Context(), saved.ProjectID, repo, p); err == nil && len(list) > 0 {
				rescued[p] = list
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "missing": missing, "rescued": rescued, "workspace": view(saved)})
}

func taskNotFound(w http.ResponseWriter, name string) {
	writeError(w, http.StatusNotFound, fmt.Errorf("任务 %s 不存在", name))
}
