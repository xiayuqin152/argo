package slots

import (
	"encoding/json"
	"net/http"
)

// API mounts GET /api/slots (read-only) behind the server's auth guard.
type API struct{}

func (API) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/slots", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		list, err := List()
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"slots": list})
	})
}
