package server

import (
	"net/http"

	"loom/internal/workspace"
)

// gitSettingsView is GET/PUT /api/git/settings (WF-FF): the switches that
// decide what creating a task worktree may do to the repository's Git state.
// defaults carries the value before the user changes it, like the other
// host-owned settings (FT154-03).
type gitSettingsView struct {
	FastForwardLocalMain bool `json:"fastForwardLocalMain"`
	Defaults             struct {
		FastForwardLocalMain bool `json:"fastForwardLocalMain"`
	} `json:"defaults"`
}

func gitSettingsAnswer() (gitSettingsView, error) {
	on, err := workspace.LocalMainFastForwardEnabled()
	if err != nil {
		return gitSettingsView{}, err
	}
	v := gitSettingsView{FastForwardLocalMain: on}
	v.Defaults.FastForwardLocalMain = workspace.DefaultLocalMainFastForward()
	return v, nil
}

// gitSettings serves GET /api/git/settings.
func (s *Server) gitSettings(w http.ResponseWriter, r *http.Request) {
	v, err := gitSettingsAnswer()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// updateGitSettings serves PUT /api/git/settings {fastForwardLocalMain}.
func (s *Server) updateGitSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		FastForwardLocalMain *bool `json:"fastForwardLocalMain"`
	}
	if err := decodeStrict(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	if body.FastForwardLocalMain == nil {
		fail(w, invalid("需要 fastForwardLocalMain"))
		return
	}
	if err := workspace.SetLocalMainFastForward(*body.FastForwardLocalMain); err != nil {
		fail(w, err)
		return
	}
	v, err := gitSettingsAnswer()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}
