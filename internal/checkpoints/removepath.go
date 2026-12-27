package checkpoints

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// FT14-03 ③: take one file out of every checkpoint that recorded it. A
// secret the user deleted from the work tree otherwise lives on in the
// checkpoint commits (and travels with `push --mirror`).

// RemovePreview is what RemovePath would change. Nothing has been changed.
type RemovePreview struct {
	Repo        string `json:"repo"` // repository top level
	Rel         string `json:"rel"`
	Checkpoints int    `json:"checkpoints"` // records that hold the file
	Workspaces  int    `json:"workspaces"`
}

// RemoveResult reports a removal. ObjectDeleted: the file's content was a
// loose object nothing else reaches and it was deleted. StillReachable: a
// branch, tag, stash, reflog or the index still has it, so it was kept.
// Packed: it is inside a pack file; only `git gc --prune=now` removes it.
type RemoveResult struct {
	Repo           string `json:"repo"`
	Rel            string `json:"rel"`
	Checkpoints    int    `json:"checkpoints"`
	ObjectDeleted  bool   `json:"objectDeleted"`
	StillReachable bool   `json:"stillReachable"`
	Packed         bool   `json:"packed"`
	Unknown        bool   `json:"unknown,omitempty"` // reachability could not be checked in time
}

// removeTarget resolves the API's repo/path to the repository's shared git
// directory and a repository-relative path.
func (s *Service) removeTarget(repo, path string) (top, common, rel string, err error) {
	if repo == "" || path == "" {
		return "", "", "", fmt.Errorf("%w：请提供仓库和文件", ErrInvalid)
	}
	real, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return "", "", "", fmt.Errorf("%w：仓库不可用：%v", ErrInvalid, err)
	}
	ctx := context.Background()
	top, err = s.gitText(ctx, real, "rev-parse", "--show-toplevel")
	if err != nil || top == "" {
		return "", "", "", fmt.Errorf("%w：不是 Git 仓库：%s", ErrInvalid, repo)
	}
	common, err = s.gitText(ctx, top, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", "", "", err
	}
	if rel, err = relPath(top, path); err != nil {
		return "", "", "", err
	}
	if rel == "" {
		return "", "", "", fmt.Errorf("%w：请指定一个文件", ErrInvalid)
	}
	if strings.HasSuffix(filepath.ToSlash(path), "/") {
		return "", "", "", fmt.Errorf("%w：请指定具体文件，不能是目录", ErrInvalid)
	}
	return filepath.Clean(top), filepath.Clean(common), rel, nil
}

func isDirPath(top, rel string) bool {
	info, err := os.Lstat(filepath.Join(top, filepath.FromSlash(rel)))
	return err == nil && info.IsDir()
}

// sameStore reports whether record r lives in the shared git directory.
func sameStore(r Repo, top, common string) bool {
	if r.CommonDir != "" {
		return filepath.Clean(r.CommonDir) == common
	}
	return filepath.Clean(r.Path) == top
}

// pathType returns the Git object type ("blob", "tree", etc.) at <tree>:<rel>,
// or "" when absent. `<tree>:<path>` names the path literally; no pathspec magic applies.
func (s *Service) pathType(ctx context.Context, dir, tree, rel string) string {
	if tree == "" {
		return ""
	}
	out, err := s.gitAt(ctx, dir, nil, nil, "cat-file", "-t", tree+":"+rel)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// batchTreePathOIDs resolves `<tree>:<rel>` for every unique non-empty tree in
// one `git cat-file --batch-check=%(objecttype) %(objectname)` subprocess,
// returning blobs (tree -> resolved blob OID for kind == "blob") and dirs
// (tree -> true for kind == "tree"). Returns (_, _, false) when rel contains a
// newline or batch-check fails so callers can fall back to pathType.
func (s *Service) batchTreePathOIDs(ctx context.Context, dir, rel string, trees []string) (map[string]string, map[string]bool, bool) {
	if strings.ContainsAny(rel, "\r\n") {
		return nil, nil, false
	}
	seen := make(map[string]bool, len(trees))
	unique := make([]string, 0, len(trees))
	var in bytes.Buffer
	for _, t := range trees {
		if t == "" || seen[t] || strings.ContainsAny(t, " \t\r\n") {
			continue
		}
		seen[t] = true
		unique = append(unique, t)
		in.WriteString(t)
		in.WriteByte(':')
		in.WriteString(rel)
		in.WriteByte('\n')
	}
	if len(unique) == 0 {
		return map[string]string{}, map[string]bool{}, true
	}
	out, err := s.gitAt(ctx, dir, nil, in.Bytes(), "cat-file", "--batch-check=%(objecttype) %(objectname)")
	if err != nil {
		return nil, nil, false
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(lines) != len(unique) {
		return nil, nil, false
	}
	blobs := make(map[string]string, len(unique))
	dirs := make(map[string]bool)
	for i, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		kind, oid, ok := strings.Cut(line, " ")
		if !ok || len(oid) < 40 || strings.IndexByte(oid, ' ') >= 0 {
			continue
		}
		switch kind {
		case "blob":
			blobs[unique[i]] = oid
		case "tree":
			dirs[unique[i]] = true
		}
	}
	return blobs, dirs, true
}

func (s *Service) workspaceIDs() []string {
	d, err := s.dir()
	if err != nil {
		return nil
	}
	entries, err := os.ReadDir(filepath.Join(d, "workspaces"))
	if err != nil {
		return nil
	}
	var ids []string
	for _, e := range entries {
		if id, ok := strings.CutSuffix(e.Name(), ".json"); ok && validID(id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// PlanRemovePath counts the checkpoints, in every workspace this loomd has a
// record of, whose snapshot or staged tree holds the file.
func (s *Service) PlanRemovePath(repo, path string) (RemovePreview, error) {
	top, common, rel, err := s.removeTarget(repo, path)
	if err != nil {
		return RemovePreview{}, err
	}
	p := RemovePreview{Repo: top, Rel: rel}
	ctx := context.Background()
	sawDir := false
	for _, ws := range s.workspaceIDs() {
		unlock := s.lock(ws)
		st, err := s.readState(ws)
		unlock()
		if err != nil {
			continue
		}
		var trees []string
		for _, cp := range st.Checkpoints {
			for _, r := range cp.Repos {
				if sameStore(r, top, common) {
					trees = append(trees, r.Tree, r.Index)
				}
			}
		}
		if len(trees) == 0 {
			continue
		}
		blobOIDs, dirTrees, batched := s.batchTreePathOIDs(ctx, common, rel, trees)
		hasBlob := func(tree string) bool {
			if tree == "" {
				return false
			}
			if batched {
				_, ok := blobOIDs[tree]
				return ok
			}
			return s.pathType(ctx, common, tree, rel) == "blob"
		}
		hasDir := func(tree string) bool {
			if tree == "" {
				return false
			}
			if batched {
				return dirTrees[tree]
			}
			return s.pathType(ctx, common, tree, rel) == "tree"
		}
		n := 0
		for _, cp := range st.Checkpoints {
			for _, r := range cp.Repos {
				if !sameStore(r, top, common) {
					continue
				}
				if hasDir(r.Tree) || hasDir(r.Index) {
					sawDir = true
				}
				if hasBlob(r.Tree) || hasBlob(r.Index) {
					n++
				}
			}
		}
		if n > 0 {
			p.Checkpoints += n
			p.Workspaces++
		}
	}
	if p.Checkpoints == 0 && (sawDir || isDirPath(top, rel)) {
		return RemovePreview{}, fmt.Errorf("%w：请指定具体文件，不能是目录", ErrInvalid)
	}
	return p, nil
}

// RemovePath rewrites every checkpoint that holds the file (snapshot tree and
// staged tree) without it, moves each ref with a compare-and-swap update,
// drops the compare refs, then deletes the file's content when it is a loose
// object that nothing else reaches. The set of checkpoints is computed now,
// not taken from a preview, so a checkpoint created after the preview is
// covered. A ref that cannot be moved stops the removal with an error;
// records and refs stay consistent and calling it again finishes the job.
func (s *Service) RemovePath(repo, path string) (RemoveResult, error) {
	top, common, rel, err := s.removeTarget(repo, path)
	if err != nil {
		return RemoveResult{}, err
	}
	globalGCMu.Lock()
	defer globalGCMu.Unlock()
	s.gcMu.Lock()
	defer s.gcMu.Unlock()
	ctx := context.Background()
	res := RemoveResult{Repo: top, Rel: rel}
	blobs := map[string]bool{}
	sawDir := false
	for _, ws := range s.workspaceIDs() {
		n, dirFound, err := s.removeFromWorkspace(ctx, ws, top, common, rel, blobs)
		res.Checkpoints += n
		sawDir = sawDir || dirFound
		if err != nil {
			return res, err
		}
	}
	if res.Checkpoints == 0 && (sawDir || isDirPath(top, rel)) {
		return RemoveResult{}, fmt.Errorf("%w：请指定具体文件，不能是目录", ErrInvalid)
	}
	if len(blobs) == 0 {
		return res, nil
	}
	reached, err := s.reachable(ctx, common, blobs)
	if err != nil {
		log.Printf("checkpoints: 无法确认 %s 是否仍被引用，保留对象：%v", rel, err)
		res.Unknown = true
		return res, nil
	}
	for b := range blobs {
		if reached[b] {
			res.StillReachable = true
			continue
		}
		loose := filepath.Join(common, "objects", b[:2], b[2:])
		if err := os.Remove(loose); err == nil {
			res.ObjectDeleted = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return res, err
		}
		if _, err := s.gitAt(ctx, common, nil, nil, "cat-file", "-e", b); err == nil {
			res.Packed = true // a pack (or an alternate) still has it
		}
	}
	if res.Packed {
		res.ObjectDeleted = false
	}
	return res, nil
}

// removeFromWorkspace rewrites one workspace's records under its lock.
func (s *Service) removeFromWorkspace(ctx context.Context, ws, top, common, rel string, blobs map[string]bool) (int, bool, error) {
	unlock := s.lock(ws)
	defer unlock()
	st, err := s.readState(ws)
	if err != nil {
		return 0, false, err
	}
	var candidateTrees []string
	for i := range st.Checkpoints {
		for j := range st.Checkpoints[i].Repos {
			r := &st.Checkpoints[i].Repos[j]
			if sameStore(*r, top, common) {
				candidateTrees = append(candidateTrees, r.Tree, r.Index, r.Head)
			}
		}
	}
	blobOIDs, dirTrees, batched := s.batchTreePathOIDs(ctx, common, rel, candidateTrees)
	hasBlob := func(tree string) bool {
		if tree == "" {
			return false
		}
		if batched {
			_, ok := blobOIDs[tree]
			return ok
		}
		return s.pathType(ctx, common, tree, rel) == "blob"
	}
	hasDir := func(tree string) bool {
		if tree == "" {
			return false
		}
		if batched {
			return dirTrees[tree]
		}
		return s.pathType(ctx, common, tree, rel) == "tree"
	}
	sawDir := false
	if st.newer() {
		// A newer loomd's records may hold what this one cannot rewrite
		// (D68): leave them, and say so instead of reporting success.
		for _, cp := range st.Checkpoints {
			for _, r := range cp.Repos {
				if !sameStore(r, top, common) {
					continue
				}
				if hasDir(r.Tree) || hasDir(r.Index) {
					sawDir = true
				}
				if hasBlob(r.Tree) || hasBlob(r.Index) {
					return 0, sawDir, fmt.Errorf("%w：工作区 %s 的检查点记录来自更新版本的 Argo，没有改动它们", ErrBusy, ws)
				}
			}
		}
		return 0, sawDir, nil
	}
	done := 0
	type moved struct{ ref, from, to string }
	var refs []moved
	var tips map[string]string
	var stop error
	touched := false
outer:
	for i := range st.Checkpoints {
		cp := &st.Checkpoints[i]
		for j := range cp.Repos {
			r := &cp.Repos[j]
			if !sameStore(*r, top, common) {
				continue
			}
			if hasDir(r.Tree) || hasDir(r.Index) {
				sawDir = true
			}
			inTree, inIndex := hasBlob(r.Tree), hasBlob(r.Index)
			if !inTree && !inIndex {
				continue
			}
			if tips == nil {
				tips, err = s.directRefs(ctx, common, refPrefix(ws))
				if err != nil {
					return 0, sawDir, err
				}
			}
			ref := repoRef(ws, cp.ID, *r)
			if refDir(*r) != common || tips[ref] == "" || tips[ref] != r.Commit {
				stop = fmt.Errorf("%w：检查点 %s 的仓库或引用已改变", ErrUnsafe, cp.ID)
				break outer
			}
			for _, entry := range []struct {
				tree string
				has  bool
			}{{r.Tree, inTree}, {r.Index, inIndex}} {
				if !entry.has {
					continue
				}
				if batched {
					if oid := blobOIDs[entry.tree]; oid != "" {
						blobs[oid] = true
					}
				} else if b, err := s.gitAt(ctx, common, nil, nil, "rev-parse", entry.tree+":"+rel); err == nil {
					blobs[strings.TrimSpace(string(b))] = true
				}
			}
			tree, index := r.Tree, r.Index
			if inTree {
				if tree, err = s.treeWithout(ctx, common, r.Tree, rel); err != nil {
					stop = err
					break outer
				}
			}
			if inIndex {
				if index, err = s.treeWithout(ctx, common, r.Index, rel); err != nil {
					stop = err
					break outer
				}
			}
			commit, err := s.commit(ctx, common, tree, r.Head, index, ws, cp.ID)
			if err != nil {
				stop = err
				break outer
			}
			if _, err := s.git(ctx, common, nil, nil, "--git-dir="+common, "update-ref", "--no-deref", ref, commit, r.Commit); err != nil {
				stop = fmt.Errorf("%s：%w", cp.ID, err)
				break outer
			}
			refs = append(refs, moved{ref, r.Commit, commit})
			r.Tree, r.Index, r.Commit = tree, index, commit
			r.Untracked = without(r.Untracked, rel)
			if r.UntrackedCount > 0 && inTree && !hasBlob(r.Head) {
				r.UntrackedCount--
			}
			touched = true
			done++
		}
	}
	if !touched {
		return 0, sawDir, stop
	}
	if err := s.writeState(ws, st); err != nil {
		// Put the refs back so they keep matching the old records.
		for _, m := range refs {
			_, _ = s.git(ctx, common, nil, nil, "--git-dir="+common, "update-ref", "--no-deref", m.ref, m.from, m.to)
		}
		return 0, sawDir, err
	}
	// The compare ref holds a full snapshot; the next comparison recreates it.
	ref := refPrefix(ws) + compareRef
	if tips[ref] != "" {
		_, err = s.git(ctx, common, nil, nil, "--git-dir="+common, "update-ref", "--no-deref", "-d", ref, tips[ref])
	}
	return done, sawDir, errors.Join(stop, err)
}

func without(list []string, v string) []string {
	out := list[:0:0]
	for _, x := range list {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}

// treeWithout is tree minus one path, built in a private temporary index
// (`update-index --force-remove` takes the path literally).
func (s *Service) treeWithout(ctx context.Context, dir, tree, rel string) (string, error) {
	idx, err := s.tempIndex()
	if err != nil {
		return "", err
	}
	defer os.Remove(idx)
	defer os.Remove(idx + ".lock")
	env := []string{"GIT_INDEX_FILE=" + idx}
	if _, err := s.gitAt(ctx, dir, env, nil, "-c", "core.splitIndex=false", "read-tree", tree); err != nil {
		return "", err
	}
	if _, err := s.gitAt(ctx, dir, env, nil, "-c", "core.splitIndex=false", "update-index", "--force-remove", "--", rel); err != nil {
		return "", err
	}
	out, err := s.gitAt(ctx, dir, env, nil, "-c", "core.splitIndex=false", "write-tree")
	if err != nil {
		return "", err
	}
	next := strings.TrimSpace(string(out))
	if next == tree {
		return "", fmt.Errorf("%w：路径 %s 不是可移除的文件条目", ErrInvalid, rel)
	}
	return next, nil
}

// reachable streams `git rev-list --objects --all --reflog --indexed-objects`
// (every ref, every reflog entry and the index of every worktree) and
// reports which of blobs appear. It stops early once all are found.
func (s *Service) reachable(ctx context.Context, common string, blobs map[string]bool) (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, s.gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "--no-optional-locks", "--git-dir="+common, "rev-list", "--objects", "--all", "--reflog", "--indexed-objects")
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	found := map[string]bool{}
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() && len(found) < len(blobs) {
		oid, _, _ := strings.Cut(sc.Text(), " ")
		if oid != "" && blobs[oid] {
			found[oid] = true
		}
	}
	complete := len(found) == len(blobs)
	if complete {
		cancel() // all found: the rest of the walk does not matter
	}
	waitErr := cmd.Wait()
	if !complete && (waitErr != nil || sc.Err() != nil) {
		return nil, errors.Join(waitErr, sc.Err())
	}
	return found, nil
}

// GCPrune runs `git gc --prune=now` in the repository: the only way to drop
// content that is inside a pack. It also deletes every other unreachable
// object, so it refuses while an Agent works in the repository (a
// concurrent writer's fresh objects could be pruned).
func (s *Service) GCPrune(repo string) error {
	real, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return fmt.Errorf("%w：仓库不可用：%v", ErrInvalid, err)
	}
	ctx := context.Background()
	common, err := s.gitText(ctx, real, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return fmt.Errorf("%w：不是 Git 仓库：%s", ErrInvalid, repo)
	}
	common = filepath.Clean(common)
	if s.busy != nil {
		busy, err := s.busy()
		if err != nil {
			// Unknown writers: pruning now could drop their fresh objects.
			return fmt.Errorf("%w：读不到 Agent 状态，无法确认没有 Agent 在这个仓库里写入：%v", ErrBusy, err)
		}
		for _, a := range busy {
			if a.Cwd == "" {
				continue
			}
			c, err := s.gitText(ctx, a.Cwd, "rev-parse", "--path-format=absolute", "--git-common-dir")
			if err == nil && filepath.Clean(c) == common {
				return fmt.Errorf("%w：Agent「%s」正在这个仓库里工作，等它停下再清理", ErrBusy, a.Title)
			}
		}
	}
	globalGCMu.Lock()
	defer globalGCMu.Unlock()
	s.gcMu.Lock()
	defer s.gcMu.Unlock()
	gc := &Service{gitTimeout: 10 * time.Minute}
	_, err = gc.gitAt(ctx, common, nil, nil, "gc", "--prune=now", "--quiet")
	return err
}
