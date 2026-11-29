package main

import (
	"context"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/control"
	"loom/internal/worktrees"
	"loom/internal/worktrees/protection"
)

// M4: the editor, review and extension keep state lives in serve. The three
// deletion paths that run in a CLI process — `worktree remove`, `task
// worktree remove` and `task race pick` — must not guess that nothing would be
// lost, so they ask serve over the control socket. serve replaces the provider
// hook with the in-process readers (cmd/loomd/wire.go); an unreadable answer
// keeps the worktree, exactly like the manager's own fail-closed rule.
func init() { providers.WorktreeProtection = controlWorktreeProtection }

// controlWorktreeProtection calls the read-only method and returns the
// snapshot keyed by the requested path.
func controlWorktreeProtection(ctx context.Context, paths []string) (map[string]protection.Protection, error) {
	var res struct {
		Worktrees map[string]protection.Protection `json:"worktrees"`
	}
	if err := control.Call(ctx, "worktree.protection", map[string]any{"paths": paths}, &res); err != nil {
		return nil, err
	}
	return res.Worktrees, nil
}

// cliWorktreeProtection adapts that answer to worktrees.ProtectionReader. A
// failed or partial read leaves a non-empty Error on the path, which the
// manager treats as "keep it".
func cliWorktreeProtection(ctx context.Context, paths []string) map[string]worktrees.Protection {
	out := make(map[string]worktrees.Protection, len(paths))
	got, err := controlWorktreeProtection(ctx, paths)
	for _, path := range paths {
		p, ok := got[path]
		switch {
		case err != nil:
			p.Error = "无法从 Argo 读取非 Git 保留状态：" + model.OneLine(err.Error())
		case !ok:
			p.Error = "Argo 没有返回这个工作树的非 Git 保留状态"
		}
		out[path] = p
	}
	return out
}
