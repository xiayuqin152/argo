package server

import (
	"context"
	"path/filepath"

	"loom/internal/control"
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

// RegisterWorktreeControl adds worktree.protection to the control socket.
func (s *Server) RegisterWorktreeControl(c *control.Server) {
	c.Handle("worktree.protection", func(ctx context.Context, req control.Request) (any, error) {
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
		return map[string]any{"worktrees": s.ProtectWorktrees(ctx, paths)}, nil
	})
}
