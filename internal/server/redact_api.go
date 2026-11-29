package server

import (
	"encoding/json"
	"errors"
	"net/http"

	"loom/internal/redact"
)

// maxRedactBytes bounds one /api/redact text: the page's report of at most
// 20 page errors, each capped by the Mac, fits with room to spare.
const maxRedactBytes = 256 << 10

// registerRedact mounts POST /api/redact (FT119-01): text the page is about
// to put in front of an Agent, masked by the same redact.Text as every
// outbound text (D79), so the page does not keep a second rule list.
func (s *Server) registerRedact(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/redact", s.redactText)
}

func (s *Server) redactText(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRedactBytes+64)).Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, errors.New("文字太长，最多 256 KiB"))
			return
		}
		writeError(w, http.StatusBadRequest, invalid("需要 {text}"))
		return
	}
	if len(req.Text) > maxRedactBytes {
		writeError(w, http.StatusRequestEntityTooLarge, errors.New("文字太长，最多 256 KiB"))
		return
	}
	masked := redact.Text(req.Text)
	writeJSON(w, http.StatusOK, map[string]any{"text": masked, "masked": masked != req.Text})
}
