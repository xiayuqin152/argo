package server

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/discover"
	"loom/internal/gitx"
	"loom/internal/workspace"
)

type gitView struct {
	Branch string `json:"branch"`
	Dirty  *bool  `json:"dirty"` // null: not computed here, see GET /api/git/status
}

type rootView struct {
	Path     string   `json:"path"`
	Name     string   `json:"name"`
	Repo     string   `json:"repo"`
	Kind     string   `json:"kind"`
	Worktree string   `json:"worktree,omitempty"`
	Git      *gitView `json:"git"` // null outside git
	// D65: a linked worktree shown with its repository names the saved root
	// it comes with; idle is "inactive" or "merged" for 「更早」.
	Linked string `json:"linked,omitempty"`
	Idle   string `json:"idle,omitempty"`
	// Activity: the last HEAD reflog write, Unix ms (W-04 orders by it).
	Activity int64 `json:"activity,omitempty"`
	// Missing: the saved directory no longer exists (W-02 lists it last).
	Missing bool `json:"missing,omitempty"`
	// External: a worktree the user showed from a scan root (2026-11-10);
	// it is a view-only root, not a saved Project directory.
	External bool `json:"external,omitempty"`
}

type workspaceView struct {
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	Name      string `json:"name"`
	Path      string `json:"path"`
	// Focus is the workspace's explicit subset of the Project's directories.
	// An empty array means the user has not selected any yet; older records
	// read as empty without changing their projects, sessions or layout.
	Focus []string         `json:"focus"`
	Roots []rootView       `json:"roots"`
	Tasks []workspace.Task `json:"tasks"`
	// TaskOf lists the user's 「归入任务」 (FT105-01): root path → task.
	TaskOf  map[string]string `json:"taskOf,omitempty"`
	Updated time.Time         `json:"updated"`
	// Notify is the workspace's Agent notification level (FT18-01).
	Notify string `json:"notify,omitempty"`
	// Status is the user-owned manual board state, never an Agent/MR derivation.
	// It is always present so clearing it cannot leave a stale client-side value.
	Status string `json:"status"`
	// ParentID is always present so clearing a parent cannot leave a stale row.
	ParentID string `json:"parentId"`
	// Details marks a note and counts the links without carrying the text:
	// the workspace list stays small, and the details popover reads the full
	// note when it opens (WN).
	Details workspaceDetails `json:"details"`
}

// workspaceDetails is the lightweight marker of a workspace's note and links.
type workspaceDetails struct {
	Notes bool `json:"notes"`
	Links int  `json:"links"`
}

func detailsOf(w workspace.Workspace) workspaceDetails {
	return workspaceDetails{Notes: w.Notes != "", Links: len(w.Links)}
}

// missingPaths returns the subset of paths that do not exist on disk. A path
// whose Git HEAD was already read via filepath.Join(p, ".git") is known to
// exist unless p is empty or contains ".." (where filepath.Join cleans p
// differently from os.Stat(p)).
func missingPaths(paths []string, heads map[string]discover.GitHead) map[string]bool {
	var missing map[string]bool
	for _, p := range paths {
		if _, ok := heads[p]; ok && p != "" && !strings.Contains(p, "..") {
			continue
		}
		if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
			if missing == nil {
				missing = make(map[string]bool)
			}
			missing[p] = true
		}
	}
	return missing
}

// view adds each root's branch, read from its HEAD file without starting
// git; dirtiness is left to GET /api/git/status (a Project can hold
// hundreds of checkouts).
func view(w workspace.Workspace) workspaceView {
	if len(w.Roots) == 0 {
		return viewWith(w, nil, nil)
	}
	paths := w.Paths()
	heads := discover.GitInfo(paths)
	return viewWith(w, heads, missingPaths(paths, heads))
}

func viewWith(w workspace.Workspace, heads map[string]discover.GitHead, missing map[string]bool) workspaceView {
	v := workspaceView{ID: w.ID, ProjectID: w.ProjectID, Name: w.Name, Path: w.Path, Focus: append([]string{}, w.Focus...), Roots: make([]rootView, len(w.Roots)), Tasks: w.Tasks(), TaskOf: w.TaskOf, Updated: w.Updated, Notify: w.Notify, Status: w.Status, ParentID: w.ParentID, Details: detailsOf(w)}
	if v.Focus == nil {
		v.Focus = []string{}
	}
	for i, r := range w.Roots {
		v.Roots[i] = rootView{Path: r.Path, Name: r.Name, Repo: r.Repo, Kind: r.Kind, Worktree: r.Worktree, Linked: r.Linked, Idle: r.Idle, Missing: missing[r.Path], External: r.External}
		if !r.Activity.IsZero() {
			v.Roots[i].Activity = r.Activity.UnixMilli()
		}
		if h, ok := heads[r.Path]; ok {
			branch := h.Branch
			if h.Detached {
				branch = h.Commit
			}
			v.Roots[i].Git = &gitView{Branch: branch}
		}
	}
	return v
}

// workspaceGitInfo is discover.GitInfo; replaceable in tests to verify HEAD
// cache hits without scanning .git/HEAD on every GET /api/workspaces.
var workspaceGitInfo = discover.GitInfo

const maxGitHeadCache = 2048

type gitHeadEntry struct {
	gitDir      string
	dotGitIsDir bool
	dotGitStamp fileStamp
	headStamp   fileStamp
	head        discover.GitHead
	hasHead     bool
	missing     bool
	dirStamp    fileStamp
}

// gitHeadCache caches per-root HEAD metadata for GET /api/workspaces,
// stat-validated on <gitDir>/HEAD (and <root>/.git for linked worktrees) and
// invalidated on watch OnGit and linked-worktree refreshes.
type gitHeadCache struct {
	mu      sync.Mutex
	gen     uint64
	entries map[string]gitHeadEntry
}

func newGitHeadCache() *gitHeadCache {
	return &gitHeadCache{entries: map[string]gitHeadEntry{}}
}

func (c *gitHeadCache) invalidate(root string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.gen++
	delete(c.entries, root)
	delete(c.entries, filepath.Clean(root))
	c.mu.Unlock()
}

func (c *gitHeadCache) invalidateAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.gen++
	clear(c.entries)
	c.mu.Unlock()
}

type gitHeadProbe struct {
	gitDir      string
	dotGitIsDir bool
	dotGitStamp fileStamp
	headStamp   fileStamp
	hasGit      bool
	missing     bool
	dirStamp    fileStamp
}

func probeGitHeadStamp(p string) gitHeadProbe {
	dotGit := filepath.Join(p, ".git")
	if fi, err := os.Lstat(dotGit); err == nil {
		if fi.IsDir() {
			hs := statStamp(filepath.Join(dotGit, "HEAD"))
			if hs.ok {
				return gitHeadProbe{gitDir: dotGit, dotGitIsDir: true, headStamp: hs, hasGit: true}
			}
			return gitHeadProbe{}
		}
		if fi.Mode().IsRegular() {
			ds := statStamp(dotGit)
			if gitDir, _, ok := gitx.Dirs(p); ok {
				hs := statStamp(filepath.Join(gitDir, "HEAD"))
				if ds.ok && hs.ok {
					return gitHeadProbe{gitDir: gitDir, dotGitIsDir: false, dotGitStamp: ds, headStamp: hs, hasGit: true}
				}
			}
			return gitHeadProbe{}
		}
	}
	if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
		return gitHeadProbe{missing: true}
	}
	if ds := statAnyStamp(p); ds.ok && !statAnyStamp(dotGit).ok {
		return gitHeadProbe{dirStamp: ds}
	}
	return gitHeadProbe{}
}

func (c *gitHeadCache) lookup(paths []string) (map[string]discover.GitHead, map[string]bool) {
	if len(paths) == 0 {
		return nil, nil
	}
	if c == nil {
		heads := workspaceGitInfo(paths)
		return heads, missingPaths(paths, heads)
	}
	heads := make(map[string]discover.GitHead, len(paths))
	var missing map[string]bool
	var missed []string

	c.mu.Lock()
	snap := make([]gitHeadEntry, len(paths))
	found := make([]bool, len(paths))
	for i, p := range paths {
		snap[i], found[i] = c.entries[p]
	}
	gen := c.gen
	c.mu.Unlock()

	for i, p := range paths {
		if !found[i] {
			missed = append(missed, p)
			continue
		}
		ent := snap[i]
		switch {
		case ent.hasHead:
			curHead := statStamp(filepath.Join(ent.gitDir, "HEAD"))
			valid := curHead.ok && curHead == ent.headStamp
			if valid && !ent.dotGitIsDir {
				valid = statStamp(filepath.Join(p, ".git")) == ent.dotGitStamp
			}
			if valid && strings.Contains(p, "..") {
				valid = statAnyStamp(p).ok
			}
			if valid {
				heads[p] = ent.head
				continue
			}
		case ent.missing:
			if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
				if missing == nil {
					missing = map[string]bool{}
				}
				missing[p] = true
				continue
			}
		default:
			curDir := statAnyStamp(p)
			if curDir.ok && curDir == ent.dirStamp && !statAnyStamp(filepath.Join(p, ".git")).ok {
				continue
			}
		}
		missed = append(missed, p)
	}
	if len(missed) == 0 {
		return heads, missing
	}

	pre := make([]gitHeadProbe, len(missed))
	for i, p := range missed {
		pre[i] = probeGitHeadStamp(p)
	}
	freshHeads := workspaceGitInfo(missed)
	freshMissing := missingPaths(missed, freshHeads)
	updates := make(map[string]gitHeadEntry, len(missed))
	for i, p := range missed {
		post := probeGitHeadStamp(p)
		if h, ok := freshHeads[p]; ok {
			heads[p] = h
			if pre[i].hasGit && post == pre[i] {
				updates[p] = gitHeadEntry{
					gitDir:      post.gitDir,
					dotGitIsDir: post.dotGitIsDir,
					dotGitStamp: post.dotGitStamp,
					headStamp:   post.headStamp,
					head:        h,
					hasHead:     true,
				}
			}
			continue
		}
		if freshMissing[p] {
			if missing == nil {
				missing = map[string]bool{}
			}
			missing[p] = true
			if pre[i].missing && post.missing {
				updates[p] = gitHeadEntry{missing: true}
			}
			continue
		}
		if !pre[i].hasGit && !pre[i].missing && pre[i].dirStamp.ok && post == pre[i] {
			updates[p] = gitHeadEntry{dirStamp: post.dirStamp}
		}
	}
	if len(updates) == 0 {
		return heads, missing
	}
	c.mu.Lock()
	if c.gen == gen {
		if c.entries == nil || len(c.entries)+len(updates) > maxGitHeadCache {
			c.entries = make(map[string]gitHeadEntry, len(updates))
		}
		for p, ent := range updates {
			c.entries[p] = ent
		}
	}
	c.mu.Unlock()
	return heads, missing
}

func (s *Server) listWorkspaces(w http.ResponseWriter, r *http.Request) {
	list, err := s.WS.List()
	if err != nil {
		fail(w, err)
		return
	}
	if len(list) == 0 {
		writeConditionalJSON(w, r, []workspaceView{})
		return
	}
	if len(list) == 1 {
		paths := list[0].Paths()
		heads, missing := s.headCache.lookup(paths)
		writeConditionalJSON(w, r, []workspaceView{viewWith(list[0], heads, missing)})
		return
	}
	seen := make(map[string]struct{})
	var unique []string
	for _, ws := range list {
		for _, root := range ws.Roots {
			if _, ok := seen[root.Path]; !ok {
				seen[root.Path] = struct{}{}
				unique = append(unique, root.Path)
			}
		}
	}
	var heads map[string]discover.GitHead
	var missing map[string]bool
	if len(unique) > 0 {
		heads, missing = s.headCache.lookup(unique)
	}
	out := make([]workspaceView, len(list))
	for i, ws := range list {
		out[i] = viewWith(ws, heads, missing)
	}
	writeConditionalJSON(w, r, out)
}

// maxRoots bounds the explicitly selected repositories of one task request.
const maxRoots = 50

func (s *Server) createWorkspace(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name      string `json:"name"`
		ProjectID string `json:"projectId"`
	}
	if err := decodeStrict(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	if body.ProjectID != "" {
		if _, err := s.WS.GetProject(body.ProjectID); err != nil {
			fail(w, err)
			return
		}
	}
	ws, err := s.WS.Create(body.Name, body.ProjectID)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view(ws))
}

func (s *Server) updateWorkspace(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name  *string   `json:"name"`
		Focus *[]string `json:"focus"`
	}
	if err := decodeStrict(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	if body.Name == nil && body.Focus == nil {
		fail(w, invalid("需要工作区名称或关注仓库"))
		return
	}
	ws, err := s.WS.Update(r.PathValue("id"), body.Name, body.Focus)
	if err != nil {
		fail(w, err)
		return
	}
	if body.Name != nil && s.PTY != nil {
		_ = s.PTY.SyncWorkspaceName(ws.ID, ws.Name, ws.Paths())
	}
	writeJSON(w, http.StatusOK, view(ws))
}

// setWorkspaceParent is PUT /api/workspaces/{id}/parent {parentId}. The Store
// owns same-host existence and cycle checks; an empty parentId clears the link.
func (s *Server) setWorkspaceParent(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ParentID *string `json:"parentId"`
	}
	if err := decodeStrict(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	if body.ParentID == nil {
		fail(w, invalid("需要父工作区 parentId（空字符串表示清除）"))
		return
	}
	// Parent writes share the deletion lock: one that lands before the delete's
	// fresh plan invalidates the old token; one that lands after it finds no
	// parent. None can slip between the confirmed plan and child detachment.
	s.wsDeleteMu.Lock()
	defer s.wsDeleteMu.Unlock()
	ws, err := s.WS.SetParent(r.PathValue("id"), *body.ParentID)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view(ws))
}

// setWorkspaceNotify is PUT /api/workspaces/{id}/notify {level} (FT18-01):
// the level of every Agent in the workspace that has none of its own.
func (s *Server) setWorkspaceNotify(w http.ResponseWriter, r *http.Request) {
	level, ok := decodeNotifyLevel(w, r)
	if !ok {
		return
	}
	ws, err := s.WS.SetNotify(r.PathValue("id"), level)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": ws.ID, "notify": ws.Notify})
}

// setWorkspaceStatus is PUT /api/workspaces/{id}/status {status}. It is the
// page user's explicit board action. The route is deliberately absent from
// argo-cli's JSONRoutes: Agents can read status in workspace list/show/status
// get, but cannot change this human-owned field. When route capability tiers
// land, this write belongs to write-own-ws and remains denied to Agents by
// default; even that tier must scope a caller to its own workspace.
func (s *Server) setWorkspaceStatus(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Status *string `json:"status"`
	}
	if err := decodeStrict(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	if body.Status == nil {
		fail(w, invalid("需要人工状态 status"))
		return
	}
	ws, err := s.WS.SetStatus(r.PathValue("id"), *body.Status)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view(ws))
}

// A workspace's details (WN): one Markdown note and titled links. Every read
// returns their shared content revision. Every write must name it in If-Match
// (or * for an explicit overwrite); a stale write gets the latest snapshot in
// its 409, so neither the page nor an Agent can silently erase another edit.

// workspaceNote is GET /api/workspaces/{id}/notes → {text,revision}.
func (s *Server) workspaceNote(w http.ResponseWriter, r *http.Request) {
	ws, err := s.WS.Get(r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"text": ws.Notes, "revision": workspace.DetailsRevision(ws)})
}

func workspaceDetailsSnapshot(ws workspace.Workspace) map[string]any {
	return map[string]any{
		"text":     ws.Notes,
		"links":    append([]workspace.Link{}, ws.Links...),
		"revision": workspace.DetailsRevision(ws),
		"details":  detailsOf(ws),
	}
}

// workspaceDetailsBody is the answer of every successful write of the details.
func workspaceDetailsBody(ws workspace.Workspace) map[string]any {
	body := workspaceDetailsSnapshot(ws)
	body["ok"] = true
	return body
}

func detailsIfMatch(w http.ResponseWriter, r *http.Request) (string, bool) {
	revision := r.Header.Get("If-Match")
	if revision == "" {
		writeJSON(w, http.StatusPreconditionRequired, map[string]string{
			"error": "需要 If-Match 携带读取详情时返回的 revision；明确覆盖使用 If-Match: *",
			"code":  "revision_required",
		})
		return "", false
	}
	return revision, true
}

func failDetailsWrite(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	var conflict *workspace.DetailsConflictError
	if errors.As(err, &conflict) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":   err.Error(),
			"code":    "details_changed",
			"current": workspaceDetailsSnapshot(conflict.Current),
		})
	} else {
		fail(w, err)
	}
	return true
}

// setWorkspaceNote is PUT /api/workspaces/{id}/notes {text}, If-Match:
// revision; an empty text clears the note.
func (s *Server) setWorkspaceNote(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text *string `json:"text"`
	}
	if err := decodeStrict(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	if body.Text == nil {
		fail(w, invalid("需要备注文字"))
		return
	}
	text, err := workspace.CleanNotes(*body.Text)
	if err != nil {
		fail(w, err)
		return
	}
	revision, ok := detailsIfMatch(w, r)
	if !ok {
		return
	}
	ws, err := s.WS.SetNotes(r.PathValue("id"), text, revision)
	if failDetailsWrite(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, workspaceDetailsBody(ws))
}

// workspaceLinks is GET /api/workspaces/{id}/links → {links,revision}.
func (s *Server) workspaceLinks(w http.ResponseWriter, r *http.Request) {
	ws, err := s.WS.Get(r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"links": append([]workspace.Link{}, ws.Links...), "revision": workspace.DetailsRevision(ws)})
}

// addWorkspaceLink is POST /api/workspaces/{id}/links {kind,title,url},
// If-Match: revision.
func (s *Server) addWorkspaceLink(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind  string `json:"kind"`
		Title string `json:"title"`
		URL   string `json:"url"`
	}
	if err := decodeStrict(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	link, err := workspace.CleanLink(workspace.Link{Kind: body.Kind, Title: body.Title, URL: body.URL})
	if err != nil {
		fail(w, err)
		return
	}
	revision, ok := detailsIfMatch(w, r)
	if !ok {
		return
	}
	ws, err := s.WS.AddLink(r.PathValue("id"), link, revision)
	if failDetailsWrite(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, workspaceDetailsBody(ws))
}

// removeWorkspaceLink is DELETE /api/workspaces/{id}/links/{linkId},
// If-Match: revision.
func (s *Server) removeWorkspaceLink(w http.ResponseWriter, r *http.Request) {
	revision, ok := detailsIfMatch(w, r)
	if !ok {
		return
	}
	ws, err := s.WS.RemoveLink(r.PathValue("id"), r.PathValue("linkId"), revision)
	if failDetailsWrite(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, workspaceDetailsBody(ws))
}

type browseEntry struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	Dir      bool   `json:"dir"`
	Git      bool   `json:"git"`
	Worktree bool   `json:"worktree,omitempty"` // a linked worktree: it comes with its repository (D65)
	// Size is set for a regular file (files=1, B-12's 「从开发机选择…」).
	Size int64 `json:"size,omitempty"`
}

// browseRepo is a repository the picker offers in a container (D65): a
// checkout that is not a linked worktree, one or two levels down.
type browseRepo struct {
	Name string `json:"name"` // relative to the browsed directory, e.g. "loom/main"
	Path string `json:"path"`
}

// maxRepoProbes bounds the second-level directories looked at for repos.
const maxRepoProbes = 5000

// checkoutKind reads only dir's own .git: "" when there is none, "worktree"
// for a linked worktree (a .git file pointing into <common>/worktrees/),
// "repo" otherwise (a .git directory, or a submodule's .git file).
func checkoutKind(dir string) string {
	gitPath := filepath.Join(dir, ".git")
	info, err := os.Lstat(gitPath)
	if err != nil {
		return ""
	}
	if info.IsDir() {
		return "repo"
	}
	if info.Mode().IsRegular() {
		b := make([]byte, 512)
		f, err := os.Open(gitPath)
		if err == nil {
			n, _ := f.Read(b)
			f.Close()
			if line := strings.TrimSpace(strings.SplitN(string(b[:n]), "\n", 2)[0]); strings.HasPrefix(line, "gitdir:") &&
				strings.Contains(filepath.ToSlash(line), "/worktrees/") {
				return "worktree"
			}
		}
	}
	return "repo"
}

func isCheckout(dir string) bool { return checkoutKind(dir) != "" }

func isDirEntry(dir string, e os.DirEntry) bool {
	if e.IsDir() {
		return true
	}
	if e.Type()&os.ModeSymlink != 0 {
		if info, err := os.Stat(filepath.Join(dir, e.Name())); err == nil {
			return info.IsDir()
		}
	}
	return false
}

// browse lists one level of an explicitly selected, OS-readable directory.
// Browsing does not change workspace authorization: each entry's git flag
// comes from its own .git only. With repos=1 (the multi-select picker, D65)
// it also lists the repositories one or two levels down — the main checkouts
// of a container like repos/<name>/main — never linked worktrees, never
// deeper, never inside hidden directories or checkouts.
func (s *Server) browse(w http.ResponseWriter, r *http.Request) {
	dir := r.URL.Query().Get("path")
	if dir == "" {
		var err error
		dir, err = os.UserHomeDir()
		if err != nil {
			fail(w, err)
			return
		}
	}
	if !filepath.IsAbs(dir) {
		fail(w, workspace.ErrForbidden)
		return
	}
	dir = filepath.Clean(dir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			writeError(w, http.StatusForbidden, err)
			return
		}
		if errors.Is(err, syscall.ENOTDIR) {
			fail(w, invalid("%v", err))
			return
		}
		fail(w, err)
		return
	}
	out := []browseEntry{}
	files := r.URL.Query().Get("files") == "1"
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if isDirEntry(dir, e) {
			kind := checkoutKind(p)
			out = append(out, browseEntry{Name: e.Name(), Path: p, Dir: true, Git: kind != "", Worktree: kind == "worktree"})
		} else if files {
			// A regular file, or a link to one; the download path checks the scope.
			if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
				out = append(out, browseEntry{Name: e.Name(), Path: p, Size: info.Size()})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir { // folders before files (files=1)
			return out[i].Dir
		}
		hi, hj := strings.HasPrefix(out[i].Name, "."), strings.HasPrefix(out[j].Name, ".")
		if hi != hj {
			return hj
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	parent := filepath.Dir(dir)
	if parent == dir {
		parent = ""
	}
	res := map[string]any{"path": dir, "parent": parent, "git": isCheckout(dir), "entries": out}
	if r.URL.Query().Get("repos") == "1" {
		res["repos"], res["reposTruncated"] = browseRepos(out)
	}
	writeJSON(w, http.StatusOK, res)
}

// browseRepos picks the repositories among the listed entries and, for the
// plain directories among them, among their own children; under a plain
// directory named repos it also looks at <child>/main (FT106-01).
func browseRepos(entries []browseEntry) ([]browseRepo, bool) {
	repos := []browseRepo{}
	probes := 0
	for _, e := range entries {
		if e.Git {
			if !e.Worktree {
				repos = append(repos, browseRepo{Name: e.Name, Path: e.Path})
			}
			continue
		}
		if strings.HasPrefix(e.Name, ".") || e.Name == "node_modules" {
			continue
		}
		children, err := os.ReadDir(e.Path)
		if err != nil {
			continue
		}
		for _, c := range children {
			if strings.HasPrefix(c.Name(), ".") || !isDirEntry(e.Path, c) {
				continue
			}
			if probes++; probes > maxRepoProbes {
				return repos, true
			}
			p := filepath.Join(e.Path, c.Name())
			switch kind := checkoutKind(p); {
			case kind == "repo":
				repos = append(repos, browseRepo{Name: e.Name + "/" + c.Name(), Path: p})
			case kind == "" && e.Name == "repos":
				// FT106-01: the workspace layout keeps each repository's main
				// checkout at repos/<repo>/main. That one fixed shape is
				// looked at, offered as <repo>; nothing else goes deeper.
				if main := filepath.Join(p, "main"); checkoutKind(main) == "repo" {
					repos = append(repos, browseRepo{Name: c.Name(), Path: main})
				}
			}
		}
	}
	return repos, false
}
