package server

import (
	"net/http"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/ptyd"
)

// terminalSuggestion is GET /api/terminals/{id}/suggestion: returns the active
// post-turn dim ghost prompt suggestion inside an idle, empty Claude Code or
// Codex input box (or {"suggestion": ""} when unavailable/busy/waiting/0-turn).
func (s *Server) terminalSuggestion(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ctx := r.Context()
	info, err := s.PTY.GetContext(ctx, id)
	if err != nil {
		fail(w, err)
		return
	}
	if !info.Alive {
		writeJSON(w, http.StatusOK, map[string]any{"suggestion": ""})
		return
	}
	engine := s.resolveDialogEngine(info, nil)
	if engine != "claude" && engine != "codex" {
		writeJSON(w, http.StatusOK, map[string]any{"suggestion": ""})
		return
	}
	if m := agentOf(info); m != nil && m.Run != "" && s.agents != nil {
		v, _, verr := s.agents.teamWithEvent(ctx, m.Run, info.ID, &info, 0, false, nil)
		if verr != nil {
			if ctx.Err() != nil {
				fail(w, ctx.Err())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"suggestion": ""})
			return
		}
		if v.Status == model.Active || v.Status == model.Waiting || v.Compacting || len(v.Asks) > 0 {
			writeJSON(w, http.StatusOK, map[string]any{"suggestion": ""})
			return
		}
		if len(v.UserTurns) == 0 && v.Reply == "" && v.Status != model.Done && v.Status != model.Complete {
			writeJSON(w, http.StatusOK, map[string]any{"suggestion": ""})
			return
		}
	}
	var screen ptyd.Screen
	if fn := currentResumeScreen(); fn != nil {
		screen, err = fn(s, id)
	} else {
		screen, err = s.manualScreenContext(ctx, info)
	}
	if err != nil {
		fail(w, err)
		return
	}
	if providers.ComposerBusy(engine, screen.Lines) {
		writeJSON(w, http.StatusOK, map[string]any{"suggestion": ""})
		return
	}
	text := providers.PromptSuggestion(engine, screen.Lines, screen.DimRows)
	if text == "" {
		writeJSON(w, http.StatusOK, map[string]any{"suggestion": ""})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"suggestion": text,
		"engine":     engine,
	})
}
