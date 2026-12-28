package drift

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"loom/internal/apierr"
)

// Register serves 设置 › 关于:
//
//	GET    /api/components                  → {"components":[Component…],"handoff":HandoffReport?}
//	POST   /api/components/{name}/restart   → 202, restart once idle
//	DELETE /api/components/{name}/restart   → 204, withdraw it
func (b *Board) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/components", func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, map[string]any{"components": b.List(), "handoff": b.Handoff()})
	})
	mux.HandleFunc("POST /api/components/{name}/restart", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if err := b.guard(r.Context(), name); err != nil {
			apierr.Write(w, http.StatusForbidden, err)
			return
		}
		switch err := b.Request(name); {
		case errors.Is(err, ErrUnknown):
			apierr.Write(w, http.StatusNotFound, err)
		case errors.Is(err, ErrCurrent), errors.Is(err, ErrBlocked):
			apierr.Write(w, http.StatusConflict, err)
		case err != nil:
			apierr.Write(w, http.StatusInternalServerError, err)
		default:
			reply(w, http.StatusAccepted, map[string]any{"components": b.List(), "handoff": b.Handoff()})
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			if name != "supervise" {
				b.Wake()
			}
		}
	})
	mux.HandleFunc("DELETE /api/components/{name}/restart", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if err := b.guard(r.Context(), name); err != nil {
			apierr.Write(w, http.StatusForbidden, err)
			return
		}
		b.Cancel(name)
		w.WriteHeader(http.StatusNoContent)
	})
}

func (b *Board) guard(ctx context.Context, name string) error {
	if b.Guard == nil {
		return nil
	}
	return b.Guard(ctx, name)
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
