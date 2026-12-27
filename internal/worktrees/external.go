package worktrees

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"loom/internal/agent/providers"
	"loom/internal/discover"
	"loom/internal/paths"
	"loom/internal/workspace"
)

// External worktrees (2026-11-10). A Project lists scan roots — directories
// the user added by hand — and Argo reads only those to find Git worktrees of
// repositories the Project does not contain. They stay hidden until the user
// shows or adopts them there; neither action moves or edits the checkout.
//
// Discovery is bounded twice: a directory depth and a visited-directory
// count, so pointing a scan root at a huge tree cannot hang the listing. It
// starts no git process: .git files, the worktree registrations of a main
// checkout and HEAD are read directly.
const (
	scanMaxDepth = 8
	scanMaxDirs  = 20000
)

// ExternalEntry is one worktree discovered under a Project's scan roots.
type ExternalEntry struct {
	Path     string `json:"path"`
	Repo     string `json:"repo,omitempty"`     // the repository's main checkout
	RepoName string `json:"repoName,omitempty"` // display name (basename)
	Branch   string `json:"branch,omitempty"`
	Detached bool   `json:"detached,omitempty"`
	Commit   string `json:"commit,omitempty"` // short commit of a detached HEAD
	// ScanRoot is the root that found it; empty for a saved record whose root
	// was removed or whose directory is gone.
	ScanRoot string `json:"scanRoot,omitempty"`
	// State is workspace.ExternalHidden / Shown / Adopted. Everything not
	// recorded is hidden: it is not a workspace root and Argo never deletes it.
	State string `json:"state"`
	// Missing: a saved record whose directory no longer exists; the page keeps
	// it listed so the record can be released.
	Missing bool   `json:"missing,omitempty"`
	Error   string `json:"error,omitempty"`
}

// externalEntries discovers the Project's external worktrees and adds the
// saved records that were not found. tasks are the current task records: a
// task worktree is Argo's own and never listed here.
func (s *Service) externalEntries(ctx context.Context, p workspace.Project, repos []repoRef, saved map[string]bool, tasks []providers.TaskMeta) ([]ExternalEntry, []string) {
	if len(p.ScanRoots) == 0 && len(p.ExternalWorktrees) == 0 {
		return nil, nil
	}
	return s.externalEntriesWithTaskPaths(ctx, p, repos, saved, tasksForPath(tasks))
}

func (s *Service) externalEntriesWithTaskPaths(ctx context.Context, p workspace.Project, repos []repoRef, saved map[string]bool, tasksByPath map[string][]providers.TaskMeta) ([]ExternalEntry, []string) {
	if len(p.ScanRoots) == 0 && len(p.ExternalWorktrees) == 0 {
		return nil, nil
	}
	projectCommons := map[string]bool{}
	for _, repo := range repos {
		if c, err := discover.Inspect(paths.Canonical(repo.Path)); err == nil && c.Common != "" {
			projectCommons[c.Common] = true
		}
	}
	taskPaths := make(map[string]bool, len(tasksByPath))
	for k := range tasksByPath {
		taskPaths[k] = true
	}
	state := map[string]string{}
	for _, ext := range p.ExternalWorktrees {
		state[paths.Canonical(ext.Path)] = externalState(ext)
	}
	found := map[string]ExternalEntry{}
	var warnings []string
	for _, root := range p.ScanRoots {
		if err := ctx.Err(); err != nil {
			break
		}
		real, err := filepath.EvalSymlinks(root)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("扫描根 %s 无法读取：%v", root, err))
			continue
		}
		warnings = append(warnings, scanExternalRoot(ctx, real, projectCommons, taskPaths, saved, state, found)...)
	}
	// Saved records come first: even when their scan root was removed or the
	// directory is gone they stay listed, so the user can release them.
	for _, ext := range p.ExternalWorktrees {
		key := paths.Canonical(ext.Path)
		if _, ok := found[key]; ok {
			continue
		}
		e := ExternalEntry{Path: ext.Path, State: externalState(ext)}
		if c, head, err := discover.InspectWithHead(ext.Path); err == nil && c.Linked {
			fillExternalWithHead(&e, c, head, "")
		} else {
			e.Missing = true
			e.Error = "目录不存在或不是 Git 工作树"
		}
		found[key] = e
	}
	out := make([]ExternalEntry, 0, len(found))
	for _, e := range found {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, warnings
}

func externalState(ext workspace.ExternalWorktree) string {
	if ext.Adopted {
		return workspace.ExternalAdopted
	}
	return workspace.ExternalShown
}

// scanExternalRoot walks one scan root and adds every linked worktree whose
// repository the Project does not contain and that no task owns. A checkout
// is never descended into; a main checkout's own worktrees are read from its
// registration files instead, which is what makes a repository itself a
// useful scan root.
func scanExternalRoot(ctx context.Context, root string, projectCommons, taskPaths, saved map[string]bool, state map[string]string, found map[string]ExternalEntry) []string {
	addInspected := func(path string, inspected *discover.Checkout, head *discover.GitHead) {
		key := paths.Canonical(path)
		if _, ok := found[key]; ok {
			return
		}
		if saved[key] || taskPaths[key] {
			return
		}
		var c discover.Checkout
		var h discover.GitHead
		if inspected != nil && head != nil {
			c = *inspected
			c.Path = key
			h = *head
		} else {
			var err error
			c, h, err = discover.InspectWithHead(key)
			if err != nil {
				return
			}
		}
		if !c.Linked || projectCommons[c.Common] || !checkoutInScanRoot(root, c) {
			return
		}
		e := ExternalEntry{Path: key, ScanRoot: root, State: state[key]}
		if e.State == "" {
			e.State = workspace.ExternalHidden
		}
		fillExternalWithHead(&e, c, h, root)
		found[key] = e
	}
	dirs := 0
	stopped := false
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if ctx != nil && ctx.Err() != nil {
			return fs.SkipAll
		}
		if err != nil {
			// An unreadable child is skipped; the root's own failure is the
			// caller's error and is reported there.
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		if path != root {
			rel, relErr := filepath.Rel(root, path)
			if relErr == nil && strings.Count(rel, string(filepath.Separator)) >= scanMaxDepth {
				return fs.SkipDir
			}
			switch d.Name() {
			case ".git", "node_modules", ".build", ".cache", "__pycache__", ".venv":
				return fs.SkipDir
			case "target", "dist", "build", "vendor", "venv":
				if _, statErr := os.Lstat(filepath.Join(path, ".git")); statErr != nil {
					return fs.SkipDir
				}
			}
		}
		dirs++
		if dirs > scanMaxDirs {
			stopped = true
			return fs.SkipAll
		}
		if path == root {
			switch d.Name() {
			case ".git", "node_modules":
				return fs.SkipDir
			}
		}
		if _, statErr := os.Lstat(filepath.Join(path, ".git")); statErr != nil {
			return nil // an ordinary directory: keep looking below it
		}
		c, head, inspectErr := discover.InspectWithHead(path)
		if inspectErr != nil {
			// Something named .git is here but it is not a usable checkout;
			// never walk into it (a backup, an interrupted clone).
			return fs.SkipDir
		}
		if c.Linked {
			addInspected(path, &c, &head)
			return fs.SkipDir
		}
		for _, wt := range worktreesOf(c.Common) {
			addInspected(wt, nil, nil)
		}
		return fs.SkipDir
	})
	var warnings []string
	if err != nil && !errors.Is(err, fs.SkipAll) && (ctx == nil || ctx.Err() == nil) {
		warnings = append(warnings, fmt.Sprintf("扫描根 %s 读取失败：%v", root, err))
	}
	if stopped {
		warnings = append(warnings, fmt.Sprintf("扫描根 %s 的目录太多（超过 %d 个），只读取了前面的部分", root, scanMaxDirs))
	}
	return warnings
}

// worktreesOf lists the working directories registered in a repository's
// common Git directory. Each registration's gitdir file names the worktree's
// own .git; a stale registration (directory gone) is skipped by the caller's
// Inspect.
func worktreesOf(common string) []string {
	entries, err := os.ReadDir(filepath.Join(common, "worktrees"))
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		admin := filepath.Join(common, "worktrees", e.Name())
		b, err := os.ReadFile(filepath.Join(admin, "gitdir"))
		if err != nil {
			continue
		}
		gitdir := strings.TrimSpace(string(b))
		if gitdir == "" {
			continue
		}
		if !filepath.IsAbs(gitdir) {
			gitdir = filepath.Join(admin, gitdir)
		}
		// gitdir is <worktree>/.git.
		wt := filepath.Dir(filepath.Clean(gitdir))
		if filepath.Base(gitdir) != ".git" {
			continue
		}
		out = append(out, wt)
	}
	return out
}

// fillExternal reads the checkout's branch/HEAD without git.
func fillExternal(e *ExternalEntry, c discover.Checkout, path, root string) {
	head, _ := discover.ReadHead(path)
	fillExternalWithHead(e, c, head, root)
}

func fillExternalWithHead(e *ExternalEntry, c discover.Checkout, head discover.GitHead, root string) {
	e.Repo = c.Root().Repo
	if e.Repo != "" {
		e.RepoName = filepath.Base(e.Repo)
	}
	if head.Branch != "" || head.Detached {
		e.Branch, e.Detached, e.Commit = head.Branch, head.Detached, head.Commit
	}
	if root != "" {
		e.ScanRoot = root
	}
}

// ScanExternal returns the external worktrees of one Project. It is the CLI's
// read path; the page gets the same list from List.
func (s *Service) ScanExternal(ctx context.Context, projectID string) ([]ExternalEntry, []string, error) {
	if s.opts.Store == nil {
		return nil, nil, errors.New("worktrees: Store 未配置")
	}
	if projectID == "" || projectID == "all" {
		return nil, nil, fmt.Errorf("%w：外部工作树需要具体项目", ErrInvalid)
	}
	p, err := s.opts.Store.GetProject(projectID)
	if err != nil {
		return nil, nil, err
	}
	_, repos, saved := s.projectRepos([]workspace.Project{p})
	tasks, err := providers.ListTasks()
	if err != nil {
		return nil, nil, fmt.Errorf("%w：%v", ErrTasksFail, err)
	}
	out, warnings := s.externalEntries(ctx, p, repos, saved, tasks)
	return out, warnings, nil
}

// SetExternal records that the user showed, adopted or hid one worktree.
// Showing and adopting require the path to be a linked worktree of a Project
// repository or one found under a scan root: this API never grants access to
// an arbitrary directory.
func (s *Service) SetExternal(ctx context.Context, projectID, path, state string) (workspace.Project, error) {
	if s.opts.Store == nil {
		return workspace.Project{}, errors.New("worktrees: Store 未配置")
	}
	if projectID == "" || projectID == "all" {
		return workspace.Project{}, fmt.Errorf("%w：外部工作树需要具体项目", ErrInvalid)
	}
	if state != workspace.ExternalHidden && state != workspace.ExternalShown && state != workspace.ExternalAdopted {
		return workspace.Project{}, fmt.Errorf("%w：状态只能是 hidden、shown 或 adopted", ErrInvalid)
	}
	if strings.TrimSpace(path) == "" || !filepath.IsAbs(path) {
		return workspace.Project{}, fmt.Errorf("%w：需要绝对路径", ErrInvalid)
	}
	path = filepath.Clean(path)
	if state != workspace.ExternalHidden {
		if err := s.checkExternalTarget(projectID, path); err != nil {
			return workspace.Project{}, err
		}
	}
	return s.opts.Store.SetExternalWorktree(projectID, path, state)
}

// checkExternalTarget accepts a linked worktree that is either part of the
// Project already or found through one of its explicitly added scan roots.
func (s *Service) checkExternalTarget(projectID, path string) error {
	c, err := discover.Inspect(path)
	if err != nil {
		return fmt.Errorf("%w：%s 不是 Git 工作树", ErrInvalid, path)
	}
	if !c.Linked {
		return ErrMainCheckout
	}
	p, err := s.opts.Store.GetProject(projectID)
	if err != nil {
		return err
	}
	_, repos, _ := s.projectRepos([]workspace.Project{p})
	for _, repo := range repos {
		if pc, err := discover.Inspect(paths.Canonical(repo.Path)); err == nil && pc.Common != "" && pc.Common == c.Common {
			return nil
		}
	}
	for _, root := range p.ScanRoots {
		realRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		if checkoutInScanRoot(realRoot, c) {
			return nil
		}
	}
	return fmt.Errorf("%w：%s", ErrNotExternal, path)
}

// checkoutInScanRoot is shared by discovery, selection and Project inference.
// A linked worktree is in scope when it or its main checkout is below root;
// using the main checkout itself as a scan root includes its registrations.
func checkoutInScanRoot(root string, c discover.Checkout) bool {
	return coversRoot(root, paths.Canonical(c.Path)) || c.Linked && coversRoot(root, paths.Canonical(c.Primary))
}

// coversRoot reports whether path is root or below it (both absolute).
func coversRoot(root, path string) bool {
	root, path = filepath.Clean(root), filepath.Clean(path)
	return path == root || strings.HasPrefix(path, strings.TrimSuffix(root, string(filepath.Separator))+string(filepath.Separator))
}

// AddScanRoot and RemoveScanRoot are thin Project setters used by the API and
// the CLI; validation lives in the Store.
func (s *Service) AddScanRoot(id, path string) (workspace.Project, error) {
	if s.opts.Store == nil {
		return workspace.Project{}, errors.New("worktrees: Store 未配置")
	}
	return s.opts.Store.AddScanRoots(id, []string{path})
}

func (s *Service) RemoveScanRoot(id, path string) (workspace.Project, error) {
	if s.opts.Store == nil {
		return workspace.Project{}, errors.New("worktrees: Store 未配置")
	}
	return s.opts.Store.RemoveScanRoot(id, path)
}

// ExternalProject returns the Project that selected or may find path: an
// existing external record first, then the scan roots that contain it. The
// CLI uses it when --project is omitted; several hits are an explicit error.
func (s *Service) ExternalProject(path string) (string, error) {
	if s.opts.Store == nil {
		return "", errors.New("worktrees: Store 未配置")
	}
	projects, err := s.opts.Store.Projects()
	if err != nil {
		return "", err
	}
	real := paths.Canonical(path)
	checkout, inspectErr := discover.Inspect(real)
	var hits []string
	for _, p := range projects {
		matched := false
		for _, ext := range p.ExternalWorktrees {
			if paths.Canonical(ext.Path) == real {
				matched = true
				break
			}
		}
		if !matched {
			for _, root := range p.ScanRoots {
				realRoot, err := filepath.EvalSymlinks(root)
				if err == nil && inspectErr == nil && checkoutInScanRoot(realRoot, checkout) {
					matched = true
					break
				}
			}
		}
		if matched {
			hits = append(hits, p.ID)
		}
	}
	switch len(hits) {
	case 0:
		return "", fmt.Errorf("%w：%s", ErrNotExternal, path)
	case 1:
		return hits[0], nil
	default:
		return "", fmt.Errorf("%w：多个项目都能看到这个工作树，请用 --project 指定", ErrInvalid)
	}
}
