package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"loom/internal/agent/providers"
	"loom/internal/control"
	"loom/internal/gitx"
	"loom/internal/workspace"
)

// worktree.protection (M4): the read-only non-Git keep snapshot of the given
// worktrees, exactly what the worktree manager reads. The deletion commands
// that run in a CLI process — `worktree remove`, `task worktree remove` and
// `task race pick` — ask this instead of assuming nothing would be lost: the
// VS Code bridge, review notes and extension links live in serve.
type worktreeProtectionParams struct {
	Paths []string `json:"paths"`
}

// maxWorktreeProtectionPaths bounds one request; a race has at most 8 members
// and a single removal one path.
const maxWorktreeProtectionPaths = 64

type worktreeProtectionScope struct {
	unrestricted bool
	roots        []string
	commonDirs   map[string]bool
}

// canonicalWorktreePath cleans an absolute path and resolves symlinks without
// allowing dangling symlinks to mask a target outside the caller's scope.
func canonicalWorktreePath(path string) (real string, exists bool, ok bool) {
	if !filepath.IsAbs(path) {
		return "", false, false
	}
	clean := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved), true, true
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false, false
	}
	rest := ""
	for dir := clean; ; {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(filepath.Clean(resolved), rest), false, true
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", false, false
		}
		if _, lerr := os.Lstat(dir); !errors.Is(lerr, os.ErrNotExist) {
			// Entry exists (such as a dangling symlink) or cannot be stat'd: fail closed.
			return "", false, false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false, false
		}
		if rest == "" {
			rest = filepath.Base(dir)
		} else {
			rest = filepath.Join(filepath.Base(dir), rest)
		}
		dir = parent
	}
}

// worktreeRepoCommonDir returns the canonical git common directory when
// realRoot is a git checkout or bare repository.
func worktreeRepoCommonDir(realRoot string) string {
	if gitDir, common, ok := gitx.Dirs(realRoot); ok && gitx.IsGitDir(gitDir, common) {
		if realCommon, err := filepath.EvalSymlinks(common); err == nil {
			return filepath.Clean(realCommon)
		}
	}
	if gitx.IsGitDir(realRoot, realRoot) {
		return realRoot
	}
	return ""
}

func (sc *worktreeProtectionScope) addWorkspace(ws workspace.Workspace) {
	for _, root := range ws.Roots {
		real, exists, ok := canonicalWorktreePath(root.Path)
		if !ok {
			continue
		}
		sc.roots = append(sc.roots, real)
		if !exists {
			continue
		}
		if common := worktreeRepoCommonDir(real); common != "" {
			if sc.commonDirs == nil {
				sc.commonDirs = make(map[string]bool)
			}
			sc.commonDirs[common] = true
		}
	}
}

func (sc *worktreeProtectionScope) allows(path string) bool {
	if sc.unrestricted {
		return true
	}
	real, exists, ok := canonicalWorktreePath(path)
	if !ok {
		return false
	}
	for _, root := range sc.roots {
		if workspace.Within(real, root) {
			return true
		}
	}
	if !exists || len(sc.commonDirs) == 0 {
		return false
	}
	return sc.allowsLinkedWorktree(real)
}

func (sc *worktreeProtectionScope) allowsLinkedWorktree(real string) bool {
	gitDir, common, ok := gitx.Dirs(real)
	if !ok || !gitx.IsGitDir(gitDir, common) {
		return false
	}
	realGitDir, err := filepath.EvalSymlinks(gitDir)
	if err != nil {
		return false
	}
	realGitDir = filepath.Clean(realGitDir)
	realCommon, err := filepath.EvalSymlinks(common)
	if err != nil {
		return false
	}
	realCommon = filepath.Clean(realCommon)
	if !sc.commonDirs[realCommon] {
		return false
	}
	dotGit := filepath.Join(real, ".git")
	if realGitDir == realCommon {
		// Main checkout: require a real .git directory matching realCommon so
		// an unrelated directory with a forged .git file cannot spoof it.
		info, err := os.Lstat(dotGit)
		if err != nil || !info.IsDir() {
			return false
		}
		resolvedDotGit, err := filepath.EvalSymlinks(dotGit)
		return err == nil && filepath.Clean(resolvedDotGit) == realCommon
	}
	// Linked worktree: verify the admin dir lives under realCommon and its
	// gitdir backlink points right back to real/.git.
	if !workspace.Within(realGitDir, realCommon) {
		return false
	}
	backlink, ok := gitx.ReadGitFile(filepath.Join(realGitDir, "gitdir"))
	if !ok {
		return false
	}
	target, _, ok := gitx.ParseGitPath(realGitDir, backlink, "")
	if !ok {
		return false
	}
	resolvedTarget, err := filepath.EvalSymlinks(target)
	return err == nil && filepath.Clean(resolvedTarget) == dotGit
}

func (s *Server) workspaceWorktreeProtectionScope(wsID string) (worktreeProtectionScope, error) {
	ws, _, err := s.WS.TaskRootsReadOnly(wsID)
	if err != nil {
		return worktreeProtectionScope{}, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
	}
	var sc worktreeProtectionScope
	sc.addWorkspace(ws)
	return sc, nil
}

func (s *Server) standaloneWorktreeProtectionScope(taskID string) (worktreeProtectionScope, error) {
	callerMeta, err := providers.ReadTaskReadOnly(taskID)
	if err != nil {
		return worktreeProtectionScope{}, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
	}
	if callerMeta.Run != "" {
		wsID, err := s.reportCallerWorkspace("", "", callerMeta.Run)
		if err != nil {
			return worktreeProtectionScope{}, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
		}
		if s.WS == nil {
			return worktreeProtectionScope{}, &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
		}
		return s.workspaceWorktreeProtectionScope(wsID)
	}
	if callerMeta.WorkspaceID != "" {
		if s.WS == nil {
			return worktreeProtectionScope{}, &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
		}
		return s.workspaceWorktreeProtectionScope(callerMeta.WorkspaceID)
	}
	if s.WS != nil {
		list, _, err := s.WS.ListReadOnlyWithRevision()
		if err != nil {
			return worktreeProtectionScope{}, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
		}
		var sc worktreeProtectionScope
		matched := false
		for _, w := range list {
			ws, siblings, err := s.WS.TaskRootsReadOnly(w.ID)
			if err != nil {
				if errors.Is(err, workspace.ErrNotFound) {
					continue
				}
				return worktreeProtectionScope{}, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
			}
			loc := s.tasks.locations(ws)
			loc.siblings = siblings
			if loc.includes(&callerMeta) {
				sc.addWorkspace(ws)
				matched = true
			}
		}
		if matched {
			return sc, nil
		}
	}
	// Standalone task outside all workspaces: allow only its own workdir/worktree.
	var sc worktreeProtectionScope
	if callerMeta.Workdir != "" {
		if real, _, ok := canonicalWorktreePath(callerMeta.Workdir); ok {
			sc.roots = append(sc.roots, real)
		}
	}
	if callerMeta.Worktree != nil && callerMeta.Worktree.Path != "" {
		if real, _, ok := canonicalWorktreePath(callerMeta.Worktree.Path); ok {
			sc.roots = append(sc.roots, real)
		}
	}
	if len(sc.roots) == 0 {
		return worktreeProtectionScope{}, &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
	}
	return sc, nil
}

func (s *Server) resolveWorktreeProtectionScope(req control.Request) (worktreeProtectionScope, error) {
	isAgent := req.Agent || req.Run != "" || req.TaskRun != "" || req.Task != ""
	var wsID string
	if isAgent {
		switch {
		case req.TaskRun != "" || req.Run != "" || req.Terminal != "":
			ws, err := s.reportCallerWorkspace(req.Run, req.Terminal, req.TaskRun)
			if err != nil {
				return worktreeProtectionScope{}, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
			}
			wsID = ws
		case req.Task != "":
			return s.standaloneWorktreeProtectionScope(req.Task)
		default:
			return worktreeProtectionScope{}, &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
		}
	} else if req.Terminal == "" && req.Task == "" && s.WS != nil && req.Peer > 0 {
		if ext := s.externalPeer(req.Peer); ext != nil {
			isAgent = true
			wsID = ext.Workspace
		} else if _, ok := providers.PeerDescendsFromAgentCLI(req.Peer); ok {
			isAgent = true
		}
	}
	if !isAgent {
		return worktreeProtectionScope{unrestricted: true}, nil
	}
	if wsID == "" || s.WS == nil {
		return worktreeProtectionScope{}, &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
	}
	return s.workspaceWorktreeProtectionScope(wsID)
}

// RegisterWorktreeControl adds worktree.protection to the control socket.
func (s *Server) RegisterWorktreeControl(c *control.Server) {
	c.Handle("worktree.protection", s.handleWorktreeProtectionControl)
}

func (s *Server) handleWorktreeProtectionControl(ctx context.Context, req control.Request) (any, error) {
	var p worktreeProtectionParams
	if err := decodeControl(req, &p); err != nil {
		return nil, err
	}
	if len(p.Paths) > maxWorktreeProtectionPaths {
		return nil, &control.Error{Msg: "参数无效：一次最多查询 64 个工作树", Code: control.CodeUsage}
	}
	paths := make([]string, 0, len(p.Paths))
	for _, path := range p.Paths {
		if !filepath.IsAbs(path) {
			return nil, &control.Error{Msg: "参数无效：工作树需要绝对路径", Code: control.CodeUsage}
		}
		paths = append(paths, filepath.Clean(path))
	}
	scope, err := s.resolveWorktreeProtectionScope(req)
	if err != nil {
		return nil, err
	}
	for _, path := range paths {
		if !scope.allows(path) {
			return nil, &control.Error{Msg: fmt.Sprintf("拒绝访问：工作树路径不在调用方工作区内：%s", path), Code: control.CodeFailed}
		}
	}
	return map[string]any{"worktrees": s.ProtectWorktrees(ctx, paths)}, nil
}
