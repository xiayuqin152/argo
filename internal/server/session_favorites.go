package server

import (
	"errors"
	"net/http"

	"loom/internal/sessions"
)

func decorateVaultFavorites(rows []vaultRow, favorites sessions.Favorites) {
	for i := range rows {
		rows[i].Source = sessions.SessionSource(rows[i].Session)
		rows[i].Favorite = favorites.ContainsSource(rows[i].Source)
	}
}

// Deliberately page-only: this user preference write is not in JSONRoutes,
// so managed and external Agents cannot dispatch it via the CLI transport.
func (s *Server) setSessionFavorite(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Source   string `json:"source"`
		Favorite *bool  `json:"favorite"`
	}
	if err := decode(r, 4096, &body); err != nil {
		fail(w, err)
		return
	}
	engine := r.URL.Query().Get("engine")
	if body.Source == "" || body.Favorite == nil || (engine != "claude" && engine != "codex") {
		fail(w, invalid("收藏需要 engine、source 和 favorite"))
		return
	}
	if err := s.sessions.SetFavorite(r.Context(), engine, r.PathValue("id"), body.Source, *body.Favorite); err != nil {
		if errors.Is(err, sessions.ErrFavoriteSourceChanged) {
			writeError(w, http.StatusConflict, err)
		} else {
			fail(w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"source": body.Source, "favorite": *body.Favorite})
}
