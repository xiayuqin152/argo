package vscode

import (
	"context"
	"errors"
	"path/filepath"
)

// Selection is a window's selection for the IDE protocol: 1-based lines,
// 0-based characters, raw end position; empty Text means cleared.
type Selection struct {
	Workspaces         []string
	Path               string
	StartLine, EndLine int
	StartChar, EndChar int
	Text               string
}

// IDE tool calls from internal/ide (Claude Code IDE protocol, api.md v1.22
// item 10). They reuse the loom-bridge socket and reply protocol.

// targetWindow picks the VS Code window that should render a request: the
// agent's context first, then a window whose folders contain path, then any
// window of the workspace.
func (h *hub) targetWindow(ws, context, path string) *extWindow {
	if context != "" {
		if w := h.windowFor(ws, context); w != nil {
			return w
		}
	}
	if path != "" {
		if w := h.windowForPath(ws, path); w != nil {
			return w
		}
	}
	return h.windowForWS(ws)
}

func (h *hub) windowForPath(ws, path string) *extWindow {
	h.mu.Lock()
	defer h.mu.Unlock()
	path = filepath.Clean(path)
	var best *extWindow
	for w := range h.windows {
		if !w.hello || w.key == "" || !h.boundTo(w, ws) {
			continue
		}
		for _, f := range w.folders {
			if within(path, filepath.Clean(f)) && (best == nil || w.active.After(best.active)) {
				best = w
				break
			}
		}
	}
	return best
}

func (h *hub) windowForWS(ws string) *extWindow {
	h.mu.Lock()
	defer h.mu.Unlock()
	var best *extWindow
	for w := range h.windows {
		if !w.hello || w.key == "" || !h.boundTo(w, ws) {
			continue
		}
		if best == nil || w.active.After(best.active) {
			best = w
		}
	}
	return best
}

// boundTo reports whether a window is bound to workspace ws. Caller holds
// hub.mu.
func (h *hub) boundTo(w *extWindow, ws string) bool {
	for _, b := range h.m.reg.lookup(w.key) {
		if b.WS == ws {
			return true
		}
	}
	return false
}

func (m *Manager) ideWindow(ws, context, path string) (*extWindow, error) {
	if _, status, err := m.workspaceRoots(ws); err != nil {
		_ = status
		return nil, err
	}
	w := m.hub.targetWindow(ws, context, path)
	if w == nil {
		return nil, errors.New(errNoWindow)
	}
	return w, nil
}

func (m *Manager) callWindow(ctx context.Context, ws, context, path string, msg extMsg) (extMsg, error) {
	w, err := m.ideWindow(ws, context, path)
	if err != nil {
		return extMsg{}, err
	}
	return m.hub.call(w, msg)
}

// IDEOpen opens a file (preview and focus are decided by the caller).
func (m *Manager) IDEOpen(ctx context.Context, ws, context, path string, preview, preserveFocus bool, line, column int) error {
	roots, _, err := m.workspaceRoots(ws)
	if err != nil {
		return err
	}
	path = filepath.Clean(path)
	if !insideRoots(path, roots) {
		return errors.New("路径不在工作区根目录内")
	}
	res, err := m.callWindow(ctx, ws, context, path, extMsg{
		Type: "ide_open", Path: path, Preview: preview, PreserveFocus: preserveFocus,
		Line: line, Column: column,
	})
	if err != nil {
		return err
	}
	if res.Error != "" {
		return errors.New(res.Error)
	}
	return nil
}

// IDEDiff shows two snapshots of path as a diff without writing the file.
func (m *Manager) IDEDiff(ctx context.Context, ws, context, path, oldContent, newContent, title string, preview, preserveFocus bool) error {
	roots, _, err := m.workspaceRoots(ws)
	if err != nil {
		return err
	}
	path = filepath.Clean(path)
	if !insideRoots(path, roots) {
		return errors.New("路径不在工作区根目录内")
	}
	res, err := m.callWindow(ctx, ws, context, path, extMsg{
		Type: "ide_diff", Path: path, OldContent: oldContent, Content: newContent, Title: title,
		Preview: preview, PreserveFocus: preserveFocus,
	})
	if err != nil {
		return err
	}
	if res.Error != "" {
		return errors.New(res.Error)
	}
	return nil
}

// IDEDiagnostics returns the extension's diagnostics JSON (an array). path
// is empty for every file.
func (m *Manager) IDEDiagnostics(ctx context.Context, ws, context, path string) ([]byte, error) {
	roots, _, err := m.workspaceRoots(ws)
	if err != nil {
		return nil, err
	}
	if path != "" {
		path = filepath.Clean(path)
		if !insideRoots(path, roots) {
			return nil, errors.New("路径不在工作区根目录内")
		}
	}
	res, err := m.callWindow(ctx, ws, context, path, extMsg{Type: "ide_diagnostics", Path: path})
	if err != nil {
		return nil, err
	}
	if res.Error != "" {
		return nil, errors.New(res.Error)
	}
	return []byte(res.Result), nil
}

// IDECloseTab closes a diff tab by name.
func (m *Manager) IDECloseTab(ctx context.Context, ws, context, name string) error {
	w, err := m.ideWindow(ws, context, "")
	if err != nil {
		return err
	}
	res, err := m.hub.call(w, extMsg{Type: "ide_close_tab", Title: name})
	if err != nil {
		return err
	}
	if res.Error != "" {
		return errors.New(res.Error)
	}
	return nil
}
