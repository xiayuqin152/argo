package server

import (
	"errors"
	"net/http"
	"path/filepath"
	"sort"
	"time"
)

// writerView is GET /api/files/writer?path=<absolute> (FT85-01): the run
// whose Agent last wrote the file, and the directory that Agent worked in.
// loom-bridge resolves the relative paths of a report preview against that
// checkout instead of the editor's. Nothing else of the run is returned.
type writerView struct {
	Run string `json:"run"`
	CWD string `json:"cwd"`
}

var errNoWriter = errors.New("没有 Agent 写过这个文件")

// FileWriter serves GET /api/files/writer; loom-bridge reaches it in
// process through the same mux as its review requests.
func (s *Server) FileWriter(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	if !filepath.IsAbs(p) {
		fail(w, invalid("path 必须是绝对路径"))
		return
	}
	v, ok := s.agents.writer(filepath.Clean(p))
	if !ok {
		writeError(w, http.StatusNotFound, errNoWriter)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// writer finds the latest change to path among the runs the hub holds (the
// runs with a terminal). It reads no transcript: a run not loaded yet, or
// whose terminal is gone, is not searched. Paths are compared as written and,
// for a change with the same base name, after resolving the symlinks of their
// directories (/tmp is /private/tmp on macOS).
func (h *agentHub) writer(path string) (writerView, bool) {
	h.mu.Lock()
	runs := make([]*agentRun, 0, len(h.runs))
	for _, e := range h.runs {
		if !e.closed.Load() {
			runs = append(runs, e)
		}
	}
	h.mu.Unlock()
	type hit struct {
		writerView
		path string
		at   time.Time
	}
	var hits []hit
	base := filepath.Base(path)
	for _, e := range runs {
		if !e.loaded() {
			continue
		}
		e.mu.Lock()
		for _, a := range e.snap.Agents {
			cwd := a.Cwd
			if cwd == "" {
				cwd = e.manifest.CWD
			}
			for _, c := range a.Changes {
				if abs := absolute(c.Path, cwd); filepath.Base(abs) == base {
					hits = append(hits, hit{writerView{Run: e.manifest.ID, CWD: cwd}, filepath.Clean(abs), c.At})
				}
			}
		}
		e.mu.Unlock()
	}
	// Latest first; a tie goes to the larger run id so the answer is stable.
	sort.Slice(hits, func(i, j int) bool {
		if !hits[i].at.Equal(hits[j].at) {
			return hits[i].at.After(hits[j].at)
		}
		return hits[i].Run > hits[j].Run
	})
	real, ok := realDir(path)
	for _, x := range hits {
		if x.path == path {
			return x.writerView, true
		}
		if r, rok := realDir(x.path); ok && rok && r == real {
			return x.writerView, true
		}
	}
	return writerView{}, false
}

// realDir resolves the symlinks of a path's directory; the file itself may
// be gone or replaced since it was written.
func realDir(path string) (string, bool) {
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", false
	}
	return filepath.Join(dir, filepath.Base(path)), true
}
