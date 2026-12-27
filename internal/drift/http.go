package drift

import (
	"encoding/json"
	"errors"
	"net/http"

	"loom/internal/apierr"
)

// Register serves 设置 › 关于:
//
//	GET    /api/components                  → {"components":[Component…]}
//	POST   /api/components/{name}/restart   → 202, restart once idle
//	DELETE /api/components/{name}/restart   → 204, withdraw it
func (b *Board) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/components", func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, map[string]any{"components": b.List()})
	})
	mux.HandleFunc("POST /api/components/{name}/restart", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		switch err := b.Request(name); {
		case errors.Is(err, ErrUnknown):
			apierr.Write(w, http.StatusNotFound, err)
		case errors.Is(err, ErrCurrent):
			apierr.Write(w, http.StatusConflict, err)
		case err != nil:
			apierr.Write(w, http.StatusInternalServerError, err)
		default:
			reply(w, http.StatusAccepted, map[string]any{"components": b.List()})
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			if name != "supervise" {
				b.Wake()
			}
		}
	})
	mux.HandleFunc("DELETE /api/components/{name}/restart", func(w http.ResponseWriter, r *http.Request) {
		b.Cancel(r.PathValue("name"))
		w.WriteHeader(http.StatusNoContent)
	})
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
