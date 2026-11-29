package server

import (
	"errors"
	"net/http"

	"loom/internal/agent/providers"
	"loom/internal/install"
)

// The lead prompt a Leader agent starts with (FT77-02): GET shows what a
// Leader started now gets and where it comes from; PUT {text, revision}
// replaces lead.md; DELETE ?revision= returns to the built-in prompt after a
// backup. Both name the revision they were shown (409 when lead.md changed
// since). Running Leaders keep the prompt they started with.
func (s *Server) getLeadPrompt(w http.ResponseWriter, r *http.Request) {
	v, err := providers.LeadPromptState(install.StablePath(s.Exe))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) putLeadPrompt(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text     *string `json:"text"`
		Revision string  `json:"revision"`
	}
	if err := decode(r, 256<<10, &body); err != nil {
		fail(w, err)
		return
	}
	if body.Text == nil {
		fail(w, invalid("缺少 text"))
		return
	}
	v, err := providers.SaveLeadPrompt(*body.Text, body.Revision, install.StablePath(s.Exe))
	if leadFail(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) resetLeadPrompt(w http.ResponseWriter, r *http.Request) {
	v, backup, err := providers.ResetLeadPrompt(r.URL.Query().Get("revision"), install.StablePath(s.Exe))
	if leadFail(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, struct {
		providers.LeadPromptInfo
		Backup string `json:"backup,omitempty"`
	}{v, backup})
}

func leadFail(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, providers.ErrLeadChanged):
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, providers.ErrLeadInvalid):
		fail(w, invalid("%s", err.Error()))
	default:
		fail(w, err)
	}
	return true
}
