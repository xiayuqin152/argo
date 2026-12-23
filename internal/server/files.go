package server

import (
	"fmt"
	"net/http"
	"os"
	"time"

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
func (s *Server) stats(w http.ResponseWriter, r *http.Request) {
	ws, err := s.workspaceOf(r.URL.Query().Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	paths := r.URL.Query()["path"]
	if len(paths) == 0 || len(paths) > maxStatPaths {
		http.Error(w, "need 1 to 64 path parameters", http.StatusBadRequest)
		return
	}
	items := make([]any, len(paths))
	for i, p := range paths {
		if info, err := statIn(ws, p); err == nil {
			items[i] = info
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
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
	size := info.Size()
	if info.IsDir() {
		size = 0
	}
	out := map[string]any{"path": res.Path, "dir": info.IsDir(), "size": size, "mtime": mtime(info.ModTime())}
	if info.Mode().IsRegular() {
		out["stamp"] = previewStamp(info)
	}
	return out, nil
}
