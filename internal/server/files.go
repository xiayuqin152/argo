package server

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"loom/internal/artifact"
	"loom/internal/workspace"
)

func mtime(t time.Time) int64 { return t.UnixMilli() }

// A preview may be atomically replaced with the same size and mtime.
// This cheap change detector is not a content revision for writing a file.
func previewStamp(info os.FileInfo) string {
	s := stampFromInfo(info)
	return fmt.Sprintf("%x-%x-%x-%x-%x-%x", s.dev, s.ino, s.ctimeSec, s.ctimeNsec, s.mod, s.size)
}

// stat reports one path inside the workspace (terminal path links).
func (s *Server) stat(w http.ResponseWriter, r *http.Request) {
	ws, err := s.workspaceOf(r.URL.Query().Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	info, err := statIn(ws, r.URL.Query().Get("path"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

// maxStatPaths bounds one /api/stats request: a hovered terminal line (up to
// 20 wrapped rows) holds far fewer path tokens.
const maxStatPaths = 64

// stats reports several paths at once, in request order (TM-14: one request
// per hovered terminal line instead of one per path token). A path that is
// missing, outside the workspace or unreadable is null: the page only needs
// to know whether to underline it, and the single /api/stat keeps the reasons.
// Optional terminal widens misses to that terminal's artifact.NewScope (regular
// files only outside workspace roots); unknown or cross-workspace terminals
// fall back cleanly to workspace-only checks.
func (s *Server) stats(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ws, err := s.workspaceOf(q.Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	paths := q["path"]
	if len(paths) == 0 || len(paths) > maxStatPaths {
		http.Error(w, "need 1 to 64 path parameters", http.StatusBadRequest)
		return
	}
	terminal := q.Get("terminal")
	var scope *artifact.Scope
	scopeChecked := terminal == "" || s.PTY == nil
	items := make([]any, len(paths))
	for i, p := range paths {
		if info, err := statIn(ws, p); err == nil {
			items[i] = info
			continue
		}
		if !scopeChecked {
			scopeChecked = true
			if info, err := s.PTY.Get(terminal); err == nil {
				info = s.resolveExternalTerminalReadOnly(info, ws.ID)
				if sc, scopeErr := artifact.NewScope(ws, &info, func(path string) (bool, error) {
					return s.PTY.FileInRecentOutput(terminal, path)
				}); scopeErr == nil {
					scope = &sc
				}
			}
		}
		if scope != nil {
			if info, err := statInScope(*scope, p); err == nil {
				items[i] = info
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func statItem(path string, info os.FileInfo) map[string]any {
	size := info.Size()
	if info.IsDir() {
		size = 0
	}
	out := map[string]any{"path": path, "dir": info.IsDir(), "size": size, "mtime": mtime(info.ModTime())}
	if info.Mode().IsRegular() {
		out["stamp"] = previewStamp(info)
	}
	return out
}

func statIn(ws workspace.Workspace, path string) (map[string]any, error) {
	res, err := ws.Resolve(path)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(res.Real)
	if err != nil {
		return nil, err
	}
	return statItem(res.Path, info), nil
}

func statInScope(scope artifact.Scope, path string) (map[string]any, error) {
	if !filepath.IsAbs(path) || len(path) > 4096 || strings.ContainsAny(path, "\x00\r\n") {
		return nil, workspace.ErrForbidden
	}
	real, owned, err := scope.Resolve(path)
	if err != nil {
		return nil, err
	}
	f, err := openCanonicalPath(real)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, workspace.ErrForbidden
	}
	if !owned {
		if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Nlink != 1 {
			return nil, workspace.ErrForbidden
		}
	}
	return statItem(real, info), nil
}
