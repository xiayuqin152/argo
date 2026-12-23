package review

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"loom/internal/agent/store"
	"loom/internal/gitx"
	"loom/internal/workspace"
)

// The repositories an Agent run worked in (FT174-01, FT175-01). An Agent
// started at a workspace root that is no repository (WorkspaceKit keeps
// repos/<name>/main and repos/<name>/worktrees/<w> below it) reaches the
// repositories through paths: what it worked in is
//   - the repository of each file its edit records name (a relative record
//     counts from its cwd), and
//   - a checkout of the workspace whose HEAD reflog has a commit made in
//     the run's busy time (it committed there through a command).
// Each checkout is its own entry (a worktree shares the object store with
// its main checkout but not the files); Common is the shared git directory.

// AgentRepo is one repository of TouchedRepos.
type AgentRepo struct {
	Repo    string `json:"repo"`  // checkout top, resolved
	Name    string `json:"name"`  // "pack/main", "style/exp", or the full path on collision
	Files   int    `json:"files"` // files of its Agent comparison there
	Commits bool   `json:"commits,omitempty"`
	Common  string `json:"-"`
}

// TouchedRepos lists the repositories of ws run worked in, with only
// Repo/Name/Commits/Common set, in a stable order (by Repo).
func TouchedRepos(ctx context.Context, ws workspace.Workspace, run string) ([]AgentRepo, error) {
	m, err := store.Manifest(run) // validates the id
	if err != nil {
		return nil, invalid("找不到 Agent %s", run)
	}
	snap, ok := snapshotOf(m, 0)
	if !ok {
		return nil, invalid("读不到 Agent %s 的记录", run)
	}
	byRepo := map[string]*AgentRepo{}
	nameCounts := map[string]int{}
	// Reuse resolved roots only for labels, never for workspace checks.
	nameRoots := make([]string, len(ws.Roots))
	add := func(top string) *AgentRepo {
		if r := byRepo[top]; r != nil {
			return r
		}
		r := &AgentRepo{Repo: top, Name: repoName(ws, nameRoots, top)}
		if _, common, ok := gitx.Dirs(top); ok {
			r.Common = gitx.RealPath(common)
		}
		byRepo[top] = r
		nameCounts[r.Name]++
		return r
	}
	// Check each edit directory once. Only a Git-confirmed checkout root
	// can answer for sibling directories or a matching reflog below.
	checked := map[string]*AgentRepo{}
	cwd := m.CWD
	if cwd != "" {
		cwd = gitx.RealPath(cwd) // resolve before "..", as in agentPaths
	}
	for _, a := range snap.Agents {
		for _, ch := range a.Changes {
			p := ch.Path
			if p == "" {
				continue
			}
			if !filepath.IsAbs(p) {
				if cwd == "" {
					continue
				}
				p = filepath.Join(cwd, p)
			}
			dir := filepath.Dir(filepath.Clean(p))
			if _, seen := checked[dir]; seen {
				continue
			}
			checked[dir] = nil
			r, err := ws.Resolve(existingDir(dir))
			if err != nil {
				continue
			}
			hint := checkoutHint(r.Real, r.Root)
			if checked[hint] != nil {
				continue
			}
			top, err := repoInContext(ctx, ws, r.Real)
			// Edits may be outside Git or this workspace. A Git failure
			// inside the workspace is not an empty candidate list.
			var gitErr *gitx.Error
			if errors.As(err, &gitErr) {
				return nil, fmt.Errorf("%s：%w", repoName(ws, nameRoots, gitErr.Dir), err)
			}
			// core.worktree can point at a different checkout inside ws.
			if err == nil && withinRoot(r.Real, top) {
				repo := add(top)
				if top == hint {
					checked[top] = repo
				}
			}
		}
	}
	if spans := runSpans(m, snap, true, time.Now()); len(spans) > 0 {
		for _, top := range wsCheckouts(ws) {
			if !committedIn(ctx, top, spans) {
				continue
			}
			// A matching commit still needs Git's core.worktree and workspace
			// checks unless an edit already supplied them.
			if r := checked[top]; r != nil {
				r.Commits = true
			} else if resolved, err := repoInContext(ctx, ws, top); err == nil && resolved == top {
				add(top).Commits = true
			}
		}
	}
	out := make([]AgentRepo, 0, len(byRepo))
	for _, r := range byRepo {
		// As with workspace roots, use the checkout path for colliding labels.
		if nameCounts[r.Name] > 1 {
			r.Name = r.Repo
		}
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Repo < out[j].Repo })
	return out, nil
}

// A previously verified root also covers its descendants up to the next
// .git (including gitfiles), possible bare repo (HEAD) or uncertain lookup.
func checkoutHint(dir, root string) string {
	for dir != root {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); !os.IsNotExist(err) {
			break
		}
		if _, err := os.Lstat(filepath.Join(dir, "HEAD")); !os.IsNotExist(err) {
			break
		}
		dir = filepath.Dir(dir)
	}
	return dir
}

// existingDir is dir or its nearest existing ancestor (a file the Agent
// wrote may have gone since, with its directory).
func existingDir(dir string) string {
	for {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return dir
		}
		up := filepath.Dir(dir)
		if up == dir {
			return dir
		}
		dir = up
	}
}

// wsCheckouts are the git checkouts of ws: its roots that are repositories
// and, below a root that is none, repos/*/main and repos/*/worktrees/*.
func wsCheckouts(ws workspace.Workspace) []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		// These are checkout roots with a .git entry, not arbitrary edit
		// paths. Resolve workspace membership, then use the same stat-only
		// directory validation as the Agent detail view. Running rev-parse
		// for every checkout makes each workspace-root refresh scale in
		// subprocesses even when all reflogs are already cached.
		r, err := ws.Resolve(p)
		if err != nil || seen[r.Real] {
			return
		}
		gitDir, common, ok := gitx.Dirs(r.Real)
		if ok && gitx.IsGitDir(gitDir, common) {
			seen[r.Real] = true
			out = append(out, r.Real)
		}
	}
	for _, root := range ws.Roots {
		if _, err := os.Stat(filepath.Join(root.Path, ".git")); err == nil {
			add(root.Path)
			continue
		}
		for _, pattern := range []string{"repos/*/main", "repos/*/worktrees/*"} {
			dirs, _ := filepath.Glob(filepath.Join(root.Path, pattern))
			for _, d := range dirs {
				if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
					add(d)
				}
			}
		}
	}
	return out
}

// committedIn reports whether top's HEAD reflog has a commit (commits.go's
// kinds) recorded within spans; the reflog read is cached by its file.
func committedIn(ctx context.Context, top string, spans []span) bool {
	if len(spans) == 0 {
		return false
	}
	gitDir, _, ok := gitx.Dirs(top)
	if !ok {
		return false
	}
	read, err := readReflogSince(ctx, top, gitx.RealPath(gitDir), spans[0].from)
	if err != nil {
		return false
	}
	for _, e := range read.entries {
		if coversMerged(spans, e.at) {
			return true
		}
	}
	return false
}

// repoName is how the review names top: <repo>/main, <repo>/<worktree>
// in the WorkspaceKit layout, else its path below the workspace root (its
// directory name when it is the root).
func repoName(ws workspace.Workspace, roots []string, top string) string {
	for i, root := range ws.Roots {
		if roots[i] == "" {
			roots[i] = resolvedPath(root.Path)
		}
		rel, err := filepath.Rel(roots[i], top)
		if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
			continue
		}
		if rel == "." {
			return filepath.Base(top)
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		switch {
		case len(parts) == 3 && parts[0] == "repos" && parts[2] == "main":
			return parts[1] + "/main"
		case len(parts) == 4 && parts[0] == "repos" && parts[2] == "worktrees":
			return parts[1] + "/" + parts[3]
		}
		return filepath.ToSlash(rel)
	}
	return filepath.Base(top)
}

// Count the same paths as Files, including renames and excluding reverted
// edits, without reading untracked contents or computing line statistics.
func agentFileCount(ctx context.Context, repo, run string) (int, error) {
	var idx worktreeIndexCache
	defer idx.close()
	c, err := resolveCompare(ctx, repo, Spec{Kind: KindAgent, Run: run}, &idx)
	if err != nil || len(c.Paths) == 0 {
		return 0, err
	}
	files, err := c.changedFiles(ctx, c.Paths, "-M")
	return len(files), err
}

// httpAgentRepos is GET /api/review/agent-repos?ws&run: the candidates of
// 「审阅改动」 for an Agent, with the files of its comparison in each, most
// first (FT174-01).
func (s *Service) httpAgentRepos(w http.ResponseWriter, r *http.Request) {
	ws, err := s.ws(r.URL.Query().Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	run := r.URL.Query().Get("run")
	if !sentToID.MatchString(run) {
		fail(w, invalid("run 不合法"))
		return
	}
	list, err := TouchedRepos(r.Context(), ws, run)
	if err != nil {
		fail(w, err)
		return
	}
	for i := range list {
		list[i].Files, err = agentFileCount(r.Context(), list[i].Repo, run)
		if err != nil {
			fail(w, fmt.Errorf("%s：%w", list[i].Name, err))
			return
		}
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Files != list[j].Files {
			return list[i].Files > list[j].Files
		}
		return list[i].Name < list[j].Name
	})
	writeJSON(w, http.StatusOK, map[string][]AgentRepo{"repos": list})
}
