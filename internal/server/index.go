package server

import (
	"net/http"

	"loom/internal/index"
)

type indexStatusView struct {
	index.Status
	Watched        int  `json:"watched"`
	Limit          int  `json:"limit"`
	Truncated      bool `json:"truncated"` // watch coverage
	FilesTruncated bool `json:"filesTruncated,omitempty"`
}

func (s *Server) indexStatus(w http.ResponseWriter, r *http.Request) {
	ws, err := s.workspaceOf(r.URL.Query().Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	roots, err := scope(ws, r.URL.Query()["roots"])
	if err != nil {
		fail(w, err)
		return
	}
	status := s.index.Status(roots)
	out := make([]indexStatusView, 0, len(status))
	for _, st := range status {
		watch := s.watches.Status(st.Root)
		v := indexStatusView{Status: st, Watched: watch.Watched, Limit: watch.Limit, Truncated: watch.Truncated, FilesTruncated: st.Truncated}
		if watch.Error != "" {
			if v.Error != "" {
				v.Error += "; "
			}
			v.Error += watch.Error
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, out)
}
