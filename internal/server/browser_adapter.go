package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/browser"
	"loom/internal/control"
	"loom/internal/ptyd"
	"loom/internal/workspace"
)

// CallerWorkspace binds control-socket caller metadata, never UI selection
// (loomd browser, loomd index).
// Run and terminal must each resolve and agree with any explicit scope.
func (s *Server) CallerWorkspace(ctx context.Context, c control.Caller, explicit string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	ws := explicit
	bind := func(bound string) error {
		if bound == "" {
			return fmt.Errorf("caller 没有 workspace 绑定")
		}
		if ws != "" && ws != bound {
			return fmt.Errorf("workspace 与可信 caller 元数据不一致")
		}
		ws = bound
		return nil
	}
	for _, run := range []string{c.TaskRun, c.Run} {
		if run == "" {
			continue
		}
		m, err := store.Manifest(run)
		if err != nil {
			return "", fmt.Errorf("读取 caller run：%w", err)
		}
		if err = bind(m.WorkspaceID); err != nil {
			return "", err
		}
	}
	if c.Terminal != "" {
		if s.PTY == nil {
			return "", fmt.Errorf("terminal metadata 不可用")
		}
		term, err := s.PTY.GetContext(ctx, c.Terminal)
		if err != nil {
			return "", fmt.Errorf("读取 caller terminal：%w", err)
		}
		if err = bind(term.WS); err != nil {
			return "", err
		}
	}
	if ws == "" {
		return "", fmt.Errorf("未绑定的 CLI 需要 --workspace <id>")
	}
	if _, err := s.workspaceOf(ws); err != nil {
		return "", err
	}
	return ws, nil
}

// BrowserUpload checks `loomd browser upload` paths for a caller with the
// same scope the Mac's later GET /api/download applies (downloadPath →
// artifact.NewScope): the workspace roots, then for the caller's terminal the
// directory an Agent terminal was created in (never its live cwd) and temp
// files its recent output names. A path accepted here therefore downloads;
// each must also be a regular file within the browser upload limits.
func (s *Server) BrowserUpload(ctx context.Context, c browser.Caller, paths []string) ([]browser.UploadFile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ws, err := s.workspaceOf(c.WS)
	if err != nil {
		return nil, err
	}
	usage := func(format string, args ...any) error {
		return &control.Error{Msg: fmt.Sprintf(format, args...), Code: control.CodeUsage}
	}
	var total int64
	out := make([]browser.UploadFile, 0, len(paths))
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			return nil, usage("上传路径必须是绝对路径：%s", p)
		}
		terminal := ""
		real, _, err := s.downloadPath(ws, p, "")
		if errors.Is(err, workspace.ErrForbidden) && c.Terminal != "" {
			terminal = c.Terminal
			real, _, err = s.downloadPath(ws, p, terminal)
		}
		switch {
		case errors.Is(err, os.ErrNotExist):
			return nil, usage("找不到文件：%s", p)
		case errors.Is(err, workspace.ErrForbidden), ptyd.NotFound(err):
			return nil, &browser.Fault{Message: "只能上传工作区、Agent 启动目录里的文件，或该终端最近输出里出现的临时文件：" + p, Code: "forbidden", Status: 403, Exit: 1}
		case err != nil:
			return nil, usage("读取文件失败：%s：%v", p, err)
		}
		st, err := os.Stat(real)
		if err != nil {
			return nil, usage("读取文件失败：%s：%v", p, err)
		}
		if !st.Mode().IsRegular() {
			return nil, usage("不是普通文件：%s", p)
		}
		if st.Size() > browser.MaxUploadFileBytes {
			return nil, usage("文件超过 50 MiB：%s", p)
		}
		total += st.Size()
		if total > browser.MaxUploadTotalBytes {
			return nil, usage("一次上传的文件合计超过 100 MiB")
		}
		out = append(out, browser.UploadFile{Path: p, Name: filepath.Base(p), Size: st.Size(), Terminal: terminal})
	}
	return out, nil
}

// BrowserAgentLabel names a browser caller in the Mac authorization prompt:
// "<profile> · <title>" for an Agent run, the terminal otherwise.
func (s *Server) BrowserAgentLabel(c browser.Caller) string {
	if c.Run != "" {
		v, err := s.agentSnapshot(c.Run)
		if err != nil {
			return "Agent " + c.Run
		}
		var lead model.Agent
		if len(v.Snapshot.Agents) > 0 {
			lead = v.Snapshot.Agents[0]
		}
		name := v.Manifest.Profile.Name
		if name == "" {
			name = "Agent"
		}
		if title := agentTitle(v.Manifest, v.Snapshot, lead, ""); title != "" {
			return name + " · " + title
		}
		return name
	}
	if c.Terminal != "" {
		return "终端 " + c.Terminal
	}
	return ""
}
