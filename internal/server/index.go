package server

import (
	"net/http"

	"loom/internal/index"
)

type indexStatusView struct {
	index.Status
	Watched        int    `json:"watched"`
	Limit          int    `json:"limit"`
	Truncated      bool   `json:"truncated"` // watch coverage
	WatchReason    string `json:"watchReason,omitempty"`
	WatchError     string `json:"watchError,omitempty"`
	GitError       string `json:"gitError,omitempty"`
	FilesTruncated bool   `json:"filesTruncated,omitempty"`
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
		watchSt := s.watches.Status(st.Root)
		v := indexStatusView{
			Status:         st,
			Watched:        watchSt.Watched,
			Limit:          watchSt.Limit,
			Truncated:      watchSt.Truncated,
			WatchReason:    watchSt.Reason,
			WatchError:     watchSt.Error,
			GitError:       watchSt.GitError,
			FilesTruncated: st.Truncated,
		}
		if watchSt.Error != "" && v.Error == "" {
			v.Error = watchSt.Error
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, out)
}
