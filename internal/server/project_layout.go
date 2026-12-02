package server

import "net/http"

// projectLayout reads and writes only sidebar display metadata. None of these
// handlers kicks linked-worktree discovery or accepts paths/roots.
func (s *Server) projectLayout(w http.ResponseWriter, r *http.Request) {
	layout, err := s.WS.ProjectLayout()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, layout)
}

func (s *Server) createProjectGroup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name      string `json:"name"`
		ProjectID string `json:"projectId"`
	}
	if err := decodeStrict(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	layout, err := s.WS.CreateProjectGroup(body.Name, body.ProjectID)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, layout)
}

func (s *Server) updateProjectGroup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name      *string `json:"name"`
		Collapsed *bool   `json:"collapsed"`
	}
	if err := decodeStrict(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	layout, err := s.WS.UpdateProjectGroup(r.PathValue("id"), body.Name, body.Collapsed)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, layout)
}

func (s *Server) deleteProjectGroup(w http.ResponseWriter, r *http.Request) {
	layout, err := s.WS.DeleteProjectGroup(r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, layout)
}

func (s *Server) setProjectGroup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		GroupID string `json:"groupId"`
	}
	if err := decodeStrict(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	layout, err := s.WS.SetProjectGroup(r.PathValue("id"), body.GroupID)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, layout)
}

func (s *Server) reorderProjectGroups(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDs []string `json:"ids"`
	}
	if err := decodeStrict(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	layout, err := s.WS.ReorderProjectGroups(body.IDs)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, layout)
}

func (s *Server) setWorkspacePinned(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Pinned   *bool  `json:"pinned"`
		BeforeID string `json:"beforeId"`
	}
	if err := decodeStrict(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	if body.Pinned == nil {
		fail(w, invalid("需要 pinned"))
		return
	}
	layout, err := s.WS.SetWorkspacePinned(r.PathValue("id"), *body.Pinned, body.BeforeID)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, layout)
}

func (s *Server) setProjectPinned(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Pinned   *bool  `json:"pinned"`
		BeforeID string `json:"beforeId"`
	}
	if err := decodeStrict(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	if body.Pinned == nil {
		fail(w, invalid("需要 pinned"))
		return
	}
	layout, err := s.WS.SetProjectPinned(r.PathValue("id"), *body.Pinned, body.BeforeID)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, layout)
}
