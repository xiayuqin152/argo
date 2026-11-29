package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"loom/internal/apierr"
	"loom/internal/gitx"
)

type repoStatus struct {
	Root   string `json:"root"`
	Branch string `json:"branch"`
	Ahead  int    `json:"ahead"`
	Behind int    `json:"behind"`
	// Unpushed (WF-18) is ahead for a branch with an upstream, else the
	// commits of HEAD on no remote-tracking branch; 0 without remotes.
	Unpushed int               `json:"unpushed"`
	Files    []gitx.FileStatus `json:"files"`
	// Truncated: the work tree has more than gitx.StatusLimit changed paths
	// and files holds the first ones.
	Truncated bool `json:"truncated"`
	// Error is why the status could not be read (git failed, timed out, the
	// config is broken…); Files is then empty and meaningless. A directory
	// that is simply not a git work tree has no entry at all.
	// Error, ErrorDetail and Code are the error response fields (apierr):
	// the Chinese summary, git's own text and the stable code.
	Error       string `json:"error,omitempty"`
	ErrorDetail string `json:"detail,omitempty"`
	Code        string `json:"code,omitempty"`
	TimedOut    bool   `json:"timedOut,omitempty"`
	// Operation is a rebase/merge/cherry-pick/revert/am stopped half way
	// (FT30-01); Conflicts counts the unmerged ("U") files among files.
	Operation *gitx.Operation `json:"operation,omitempty"`
	Conflicts int             `json:"conflicts"`
	// Sparse is the directory set of a partial (sparse) worktree (2026-11);
	// absent for a full checkout. The page shows 「部分检出：…」 from it.
	Sparse []string `json:"sparse,omitempty"`
}

// gitStatusParallel bounds the git status processes of one request.
const gitStatusParallel = 8

// fileStamp is one file's cheap identity: mtime, size and presence. A ref
// updated by git is renamed into place, so its mtime changes; a missing file
// and an empty one must compare differently (ok).
type fileStamp struct {
	mod  int64
	size int64
	ok   bool
}

// gitStamp covers every place git status' answer can change without a working
// tree file event: the index, HEAD, the current branch's ref, its upstream
// ref, packed-refs and FETCH_HEAD. All of it is stat-only. A push or fetch
// updates refs/remotes/<remote>/<branch> without touching index or HEAD, and
// a commit --allow-empty or reset --soft moves only the branch ref.
type gitStamp struct {
	index      fileStamp
	head       fileStamp
	config     fileStamp
	branchRef  fileStamp
	upstream   fileStamp
	packedRefs fileStamp
	fetchHead  fileStamp
	// op: a rebase step or a `git rebase --quit` changes no index or HEAD.
	op    gitx.Operation
	known bool
}

func statStamp(path string) fileStamp {
	if path == "" {
		return fileStamp{}
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return fileStamp{}
	}
	return fileStamp{mod: info.ModTime().UnixNano(), size: info.Size(), ok: true}
}

// upstreamRefPath parses branch.<name>.remote/merge from the repository
// config. It is the ref ahead/behind is measured against; the default fetch
// refspec puts it at refs/remotes/<remote>/<branch>.
func upstreamRefPath(commonDir, branchRef string) string {
	const heads = "refs/heads/"
	branch, ok := strings.CutPrefix(branchRef, heads)
	if !ok {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(commonDir, "config"))
	if err != nil {
		return ""
	}
	inBranch := false
	remote, merge := "", ""
	for _, line := range strings.Split(string(raw), "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, ";") {
			continue
		}
		if strings.HasPrefix(t, "[") {
			section := strings.TrimSuffix(strings.TrimPrefix(t, "["), "]")
			name, sub, hasSub := strings.Cut(section, " ")
			inBranch = strings.EqualFold(name, "branch") && hasSub && strings.Trim(sub, `"`) == branch
			continue
		}
		if !inBranch {
			continue
		}
		key, value, found := strings.Cut(t, "=")
		if !found {
			continue
		}
		switch strings.TrimSpace(key) {
		case "remote":
			remote = strings.TrimSpace(value)
		case "merge":
			merge = strings.TrimSpace(value)
		}
	}
	if remote == "" || merge == "" {
		return ""
	}
	if remote == "." {
		return merge // a local upstream branch
	}
	if strings.HasPrefix(merge, heads) {
		return "refs/remotes/" + remote + "/" + strings.TrimPrefix(merge, heads)
	}
	return ""
}

// stampOf reads the fingerprint of the work tree at root. A root that is not
// itself a work tree root (a sub-directory root) has no stamp and must not be
// cached.
func stampOf(root string) gitStamp {
	gitDir, common, ok := gitx.Dirs(root)
	if !ok {
		return gitStamp{}
	}
	var st gitStamp
	st.head = statStamp(filepath.Join(gitDir, "HEAD"))
	if !st.head.ok {
		return gitStamp{}
	}
	st.index = statStamp(filepath.Join(gitDir, "index"))
	st.config = statStamp(filepath.Join(common, "config"))
	st.packedRefs = statStamp(filepath.Join(common, "packed-refs"))
	st.fetchHead = statStamp(filepath.Join(gitDir, "FETCH_HEAD"))
	if op := gitx.ReadOperation(gitDir); op != nil {
		st.op = *op
	}
	if raw, err := os.ReadFile(filepath.Join(gitDir, "HEAD")); err == nil {
		if ref, found := strings.CutPrefix(strings.TrimSpace(string(raw)), "ref: "); found {
			ref = strings.TrimSpace(ref)
			st.branchRef = statStamp(filepath.Join(common, filepath.FromSlash(ref)))
			if up := upstreamRefPath(common, ref); up != "" {
				st.upstream = statStamp(filepath.Join(common, filepath.FromSlash(up)))
			}
		}
	}
	st.known = true
	return st
}

// gitStatusResult is what one root's status read answers. found is false when
// the root is not in a git work tree (a cacheable negative answer).
type gitStatusResult struct {
	status *repoStatus
	found  bool
	err    error
}

type gitStatusEntry struct {
	// gen is bumped by every invalidation. A result read under an older gen is
	// still delivered to the callers already waiting for it, but is not cached.
	gen    uint64
	cached *gitStatusCached
	flight *gitFlight // non-nil while one compute runs for this root
}

// gitFlight is one in-progress read. Every caller that joined it receives its
// result (success or failure) instead of starting another git process.
type gitFlight struct {
	gen     uint64
	done    chan struct{}
	value   gitStatusResult
	ctx     context.Context
	cancel  context.CancelFunc
	callers int // guarded by gitStatusCache.mu; zero means the flight is orphaned
}

type gitStatusCached struct {
	gen   uint64
	stamp gitStamp
	value gitStatusResult
}

// gitStatusCache coalesces concurrent reads of the same root and, only where
// the answer can be proven current, serves the last answer until a watch
// event or a git file change invalidates it. Roots whose changes the watcher
// cannot see (a sub-directory root, a root outside the hub's watches, a repo
// with submodules) are coalesced but never cached: a stale answer is worse
// than a git process.
type gitStatusCache struct {
	mu    sync.Mutex
	roots map[string]*gitStatusEntry
}

func newGitStatusCache() *gitStatusCache {
	return &gitStatusCache{roots: map[string]*gitStatusEntry{}}
}

func (c *gitStatusCache) entry(root string) *gitStatusEntry {
	e := c.roots[root]
	if e == nil {
		e = &gitStatusEntry{}
		c.roots[root] = e
	}
	return e
}

// invalidate drops the cached answer for one root. It is called from the
// watcher (git HEAD/index events and working-tree file events).
func (c *gitStatusCache) invalidate(root string) {
	c.mu.Lock()
	c.entry(root).gen++
	c.mu.Unlock()
}

// invalidateAll drops every cached answer. Opening a context subscription
// calls it: edits made while no page watched that root produced no event.
func (c *gitStatusCache) invalidateAll() {
	c.mu.Lock()
	for _, e := range c.roots {
		e.gen++
		e.cached = nil
	}
	c.mu.Unlock()
}

// leave stops the shared read only when its last caller leaves. In particular,
// cancelling its leader must not cancel a read that a waiter still needs.
func (c *gitStatusCache) leave(f *gitFlight) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f.callers--
	if f.callers == 0 {
		f.cancel()
	}
}

// compute runs one read and always releases its flight, including on panic,
// so a failed read can never leave later callers waiting forever.
func (c *gitStatusCache) compute(root string, cacheable bool, stamp gitStamp, gen uint64, f *gitFlight, fn func(context.Context) gitStatusResult) {
	defer f.cancel()
	defer func() {
		if r := recover(); r != nil {
			f.value = gitStatusResult{err: fmt.Errorf("git status panic: %v", r)}
		}
		c.mu.Lock()
		e := c.entry(root)
		if e.flight == f {
			e.flight = nil
		}
		if cacheable && e.gen == gen && f.value.err == nil && f.ctx.Err() == nil {
			e.cached = &gitStatusCached{gen: gen, stamp: stamp, value: f.value}
		}
		close(f.done)
		c.mu.Unlock()
	}()
	f.value = fn(f.ctx)
}

// get returns the cached answer for root or computes it once. Concurrent
// callers share one compute; an invalidation during a compute makes waiters
// retry, so they never receive an answer older than the event that woke them.
// A waiter returns as soon as its own request is cancelled. The shared compute
// is cancelled when all its callers have left.
func (c *gitStatusCache) get(ctx context.Context, root string, cacheable bool, compute func(context.Context) gitStatusResult) gitStatusResult {
	for {
		if err := ctx.Err(); err != nil {
			return gitStatusResult{err: err}
		}
		var stamp gitStamp
		if cacheable {
			stamp = stampOf(root)
			// A root that is not itself a work tree root has no stamp; never
			// cache an answer we cannot prove current.
			cacheable = stamp.known
		}
		c.mu.Lock()
		e := c.entry(root)
		if cacheable && e.cached != nil && e.cached.gen == e.gen && e.cached.stamp == stamp {
			value := e.cached.value
			c.mu.Unlock()
			return value
		}
		if e.flight != nil {
			f := e.flight
			if f.callers == 0 {
				// The cancelled read is still shutting down. Wait for it without
				// joining it, then retry with a fresh read of this root.
				c.mu.Unlock()
				select {
				case <-f.done:
					continue
				case <-ctx.Done():
					return gitStatusResult{err: ctx.Err()}
				}
			}
			f.callers++
			joined := stamp
			c.mu.Unlock()
			select {
			case <-f.done:
			case <-ctx.Done():
				c.leave(f)
				return gitStatusResult{err: ctx.Err()}
			}
			c.leave(f)
			// An invalidation during the compute makes this answer older than
			// the event; the caller retries under the new generation. A ref-only
			// change has no event (it is caught by the stamp), so a cacheable
			// waiter must also re-check the stamp: otherwise a push landing
			// while the flight ran would hand it the pre-push ahead/behind.
			if cacheable && stampOf(root) != joined {
				continue
			}
			c.mu.Lock()
			if f.gen == e.gen {
				value := f.value
				c.mu.Unlock()
				return value
			}
			c.mu.Unlock()
			continue
		}
		gen := e.gen
		flightCtx, cancel := context.WithCancel(context.Background())
		f := &gitFlight{gen: gen, done: make(chan struct{}), ctx: flightCtx, cancel: cancel, callers: 1}
		e.flight = f
		c.mu.Unlock()
		go func() {
			select {
			case <-ctx.Done():
			case <-f.done:
			}
			c.leave(f)
		}()
		c.compute(root, cacheable, stamp, gen, f, compute)
		return f.value
	}
}

// gitStatusCacheable reports whether a cached answer for this root can be
// proven current between watch events. A repository with submodules has
// changes inside nested checkouts the hub does not watch, and a root the hub
// is not watching has no event stream at all.
func (s *Server) gitStatusCacheable(root string) bool {
	if _, err := os.Stat(filepath.Join(root, ".gitmodules")); err == nil {
		return false
	}
	return s.watches.Watching(root)
}

// gitStatus reports the selected repeated roots values (omitted means all) in a
// git work tree, in workspace order.
func (s *Server) gitStatus(w http.ResponseWriter, r *http.Request) {
	ws, err := s.workspaceOf(r.URL.Query().Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	roots, err := scope(ws, r.URL.Query()["roots"])
	if err != nil {
		fail(w, err)
		return
	}
	out := make([]*repoStatus, len(roots))
	var wg sync.WaitGroup
	sem := make(chan struct{}, gitStatusParallel)
	for i, root := range roots {
		wg.Add(1)
		go func(i int, root string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if r.Context().Err() != nil {
				return
			}
			res := s.gitCache.get(r.Context(), root, s.gitStatusCacheable(root), func(ctx context.Context) gitStatusResult {
				st, truncated, err := gitx.ReadStatusLimit(ctx, root, gitx.StatusLimit)
				if errors.Is(err, gitx.ErrNotWorkTree) {
					return gitStatusResult{}
				}
				if err != nil {
					return gitStatusResult{err: err}
				}
				// Status paths are resolved; present them under the root as the
				// workspace names it, dropping changes outside a sub-folder root.
				realRoot, err := filepath.EvalSymlinks(root)
				if err != nil {
					return gitStatusResult{err: err}
				}
				files := make([]gitx.FileStatus, 0, len(st.Files))
				conflicts := 0
				for _, f := range st.Files {
					rel, err := filepath.Rel(realRoot, f.Path)
					if err != nil || hasDotDot(rel) {
						continue
					}
					f.Path = filepath.Join(root, rel)
					files = append(files, f)
					if f.Status == "U" {
						conflicts++
					}
				}
				unpushed := st.Ahead
				if st.Upstream == "" && st.Branch != "" {
					// A branch that was never pushed has no ahead count.
					unpushed, _ = gitx.Unpushed(ctx, root)
				}
				// A partial checkout's directory set, for the sidebar's
				// 「部分检出」 line. A checkout without a sparse file answers
				// from one stat; a read failure only leaves the line off.
				sparse, _ := gitx.SparseDirs(ctx, root)
				return gitStatusResult{found: true, status: &repoStatus{Root: root, Branch: st.Branch, Ahead: st.Ahead, Behind: st.Behind, Unpushed: unpushed, Files: files, Truncated: truncated,
					Operation: operationOf(ctx, root), Conflicts: conflicts, Sparse: sparse}}
			})
			if res.err != nil {
				if r.Context().Err() != nil {
					return // the client left
				}
				body := apierr.BodyOf(res.err)
				out[i] = &repoStatus{Root: root, Files: []gitx.FileStatus{}, Error: body.Error, ErrorDetail: body.Detail, Code: body.Code, TimedOut: errors.Is(res.err, context.DeadlineExceeded)}
				return
			}
			if res.found {
				out[i] = res.status
			}
		}(i, root)
	}
	wg.Wait()
	list := []repoStatus{}
	for _, st := range out {
		if st != nil {
			list = append(list, *st)
		}
	}
	writeJSON(w, http.StatusOK, list)
}

// operationOf reads the operation in progress in root's work tree: stat-only
// for a work tree root, one rev-parse for a sub-directory root.
func operationOf(ctx context.Context, root string) *gitx.Operation {
	gitDir, _, ok := gitx.Dirs(root)
	if !ok {
		out, err := gitx.Run(ctx, root, nil, "rev-parse", "--absolute-git-dir")
		if err != nil {
			return nil
		}
		gitDir = strings.TrimSpace(string(out))
	}
	return gitx.ReadOperation(gitDir)
}

// abortTarget resolves one workspace root for the abort endpoints: its work
// tree top, git directory and current operation.
type abortTarget struct {
	top, gitDir string
	op          *gitx.Operation
}

func (s *Server) abortTargetOf(ctx context.Context, wsID, root string) (abortTarget, error) {
	ws, err := s.workspaceOf(wsID)
	if err != nil {
		return abortTarget{}, err
	}
	roots, err := scope(ws, []string{root})
	if err != nil {
		return abortTarget{}, err
	}
	top, err := gitx.TopLevel(ctx, roots[0])
	if err != nil {
		return abortTarget{}, err
	}
	out, err := gitx.Run(ctx, top, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return abortTarget{}, err
	}
	gitDir := strings.TrimSpace(string(out))
	return abortTarget{top: top, gitDir: gitDir, op: gitx.ReadOperation(gitDir)}, nil
}

func operationChanged(w http.ResponseWriter, op *gitx.Operation) {
	writeJSON(w, http.StatusConflict, map[string]any{"error": "仓库已不在这个操作中", "code": "operation_changed", "operation": op})
}

// gitAbortPlan answers what aborting kind in root discards besides the
// operation's own work (BG35-01): the confirm dialog lists it.
func (s *Server) gitAbortPlan(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	kind := q.Get("kind")
	if !slices.Contains(gitx.OperationKinds, kind) {
		fail(w, invalid("不支持的 git 操作 %q", kind))
		return
	}
	t, err := s.abortTargetOf(r.Context(), q.Get("ws"), q.Get("root"))
	if err != nil {
		fail(w, err)
		return
	}
	if t.op == nil || t.op.Kind != kind {
		operationChanged(w, t.op)
		return
	}
	plan, err := gitx.PlanAbort(r.Context(), t.top, t.gitDir, *t.op)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

// gitAbort runs `git <kind> --abort` in one root of the workspace after the
// user confirmed it (FT30-01). kind and backup are what the confirm showed:
// when the work tree is no longer in that operation nothing runs (409
// operation_changed); when the changes to back up differ from backup nothing
// runs either (409 plan_changed with the new plan). The changes are backed up
// before the abort, which does not run when the backup fails (BG35-01).
func (s *Server) gitAbort(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WS     string    `json:"ws"`
		Root   string    `json:"root"`
		Kind   string    `json:"kind"`
		Backup *[]string `json:"backup"`
	}
	if err := decodeStrict(r, 64<<10, &body); err != nil {
		fail(w, err)
		return
	}
	if !slices.Contains(gitx.OperationKinds, body.Kind) {
		fail(w, invalid("不支持的 git 操作 %q", body.Kind))
		return
	}
	if body.Backup == nil {
		fail(w, invalid("缺少 backup：先读取中止计划（GET /api/git/abort）"))
		return
	}
	t, err := s.abortTargetOf(r.Context(), body.WS, body.Root)
	if err != nil {
		fail(w, err)
		return
	}
	if t.op == nil || t.op.Kind != body.Kind {
		operationChanged(w, t.op)
		return
	}
	plan, err := gitx.PlanAbort(r.Context(), t.top, t.gitDir, *t.op)
	if err != nil {
		fail(w, err)
		return
	}
	if !slices.Equal(slices.Sorted(slices.Values(plan.Backup)), slices.Sorted(slices.Values(*body.Backup))) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "要备份的改动已变化，请重新确认", "code": "plan_changed", "plan": plan})
		return
	}
	res := map[string]any{}
	if len(plan.Backup) > 0 {
		ref, err := gitx.Backup(r.Context(), t.top, plan.Backup, fmt.Sprintf("Argo：中止 %s 前备份的改动（%d 个文件）", body.Kind, len(plan.Backup)))
		if err != nil {
			writeError(w, http.StatusConflict, fmt.Errorf("备份失败，没有中止：%w", err))
			return
		}
		res["backup"] = map[string]any{"ref": ref, "paths": plan.Backup, "top": t.top}
	}
	_, err = gitx.Run(r.Context(), t.top, nil, body.Kind, "--abort")
	s.gitCache.invalidate(body.Root)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "中止失败：" + err.Error(), "backup": res["backup"]})
		return
	}
	res["operation"] = gitx.ReadOperation(t.gitDir)
	writeJSON(w, http.StatusOK, res)
}

// gitAbortRestore writes a backup made by gitAbort back into the work tree,
// unstaged; 409 restore_conflict, writing nothing, when one of its files has
// changed since.
func (s *Server) gitAbortRestore(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WS   string `json:"ws"`
		Root string `json:"root"`
		Ref  string `json:"ref"`
	}
	if err := decodeStrict(r, 4<<10, &body); err != nil {
		fail(w, err)
		return
	}
	t, err := s.abortTargetOf(r.Context(), body.WS, body.Root)
	if err != nil {
		fail(w, err)
		return
	}
	paths, err := gitx.RestoreBackup(r.Context(), t.top, body.Ref)
	s.gitCache.invalidate(body.Root)
	var conflict *gitx.BackupConflictError
	switch {
	case errors.As(err, &conflict):
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "code": "restore_conflict", "paths": conflict.Paths})
	case errors.Is(err, gitx.ErrNotBackup):
		fail(w, invalid("%v", err))
	case err != nil:
		fail(w, err)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"restored": paths})
	}
}

func hasDotDot(rel string) bool {
	return rel == ".." || len(rel) > 3 && rel[:3] == "../"
}
