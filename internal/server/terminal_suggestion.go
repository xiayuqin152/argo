package server

import (
	"fmt"
	"net/http"
	"strings"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/ptyd"
	"loom/internal/sessions"
)

func (s *Server) replySuggestionPredictor() *providers.Predictor {
	s.replySuggestMu.Lock()
	defer s.replySuggestMu.Unlock()
	if s.replySuggestions == nil {
		s.replySuggestions = providers.NewPredictor(nil)
	}
	return s.replySuggestions
}

func suggestionTurnsFromPage(page sessions.Page) []providers.SuggestionTurn {
	var turns []providers.SuggestionTurn
	appendTurn := func(role, text string) {
		text = strings.TrimSpace(text)
		if text == "" {
			return
		}
		if n := len(turns); n > 0 && turns[n-1].Role == role {
			turns[n-1].Text += "\n" + text
			return
		}
		turns = append(turns, providers.SuggestionTurn{Role: role, Text: text})
	}
	for _, rec := range page.Records {
		for _, it := range rec.Chat {
			switch {
			case it.Type == "message" && (it.Role == "user" || it.Role == "assistant"):
				text := strings.TrimSpace(it.Text)
				if text == "" && it.Role == "user" && len(it.Images) > 0 {
					text = "[image]"
				}
				appendTurn(it.Role, text)
			case it.Type == "tool" && providers.IsUserNoticeToolName(it.Name):
				if msg, ok := providers.UserNoticeMessage(it.Name, it.Text); ok {
					appendTurn("assistant", msg)
				}
			}
		}
	}
	return turns
}

// terminalSuggestion is GET /api/terminals/{id}/suggestion: returns a post-turn
// reply suggestion for an idle, empty Claude Code or Codex input box using two
// tiers — Tier 1 native dim ghost text on screen (source="native"), falling back
// to Tier 2 transcript-backed model prediction (source="model") — or
// {"suggestion": ""} when unavailable/busy/waiting/dialog/draft/0-turn.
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
	engine := ""
	var fgProcs []providers.ForegroundProcess
	if m := agentOf(info); m != nil && m.Engine != "" {
		engine = m.Engine
	} else if info.PID > 0 {
		fgProcs = s.terminalObservations.foreground(info, chatForegroundProcesses)
		engine, _ = providers.UnmanagedProcessEngine(fgProcs)
	}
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
		if v.State != state.Done || v.Compacting || len(v.Asks) > 0 {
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
	chatSurface := r.URL.Query().Get("surface") == "chat"
	allowTier1 := false
	if len(screen.Lines) > 0 {
		if terminalDialogOpen(engine, screen) || providers.ComposerBusy(engine, screen.Lines) {
			writeJSON(w, http.StatusOK, map[string]any{"suggestion": ""})
			return
		}
		empty := false
		switch engine {
		case "claude":
			empty = providers.ClaudeInputBoxEmptyWithDim(screen.Lines, screen.DimRows)
		case "codex":
			empty = providers.CodexInputBoxEmptyWithDim(screen.Lines, screen.DimRows)
		}
		allowTier1 = empty || (len(screen.DimRows) == 0 && providers.SuggestionBoxIdleWithoutDim(engine, screen.Lines, screen.CursorX, screen.CursorY))
		if !allowTier1 && !chatSurface {
			writeJSON(w, http.StatusOK, map[string]any{"suggestion": ""})
			return
		}
	}
	if allowTier1 {
		// Tier 1: native dim ghost prompt suggestion extracted directly from screen.
		nativeText := providers.PromptSuggestion(engine, screen.Lines, screen.DimRows)
		if nativeText == "" && len(screen.DimRows) == 0 {
			nativeText = providers.PromptSuggestionFromAcceptHint(engine, screen.Lines)
		}
		if nativeText != "" {
			writeJSON(w, http.StatusOK, map[string]any{
				"suggestion": nativeText,
				"engine":     engine,
				"source":     "native",
			})
			return
		}
	}
	// Tier 2: transcript-backed model prediction (works for Claude + Codex,
	// managed + unmanaged, and even when DimRows is nil).
	rsCfg := readReplySuggestionConfigBestEffort()
	if providers.ReplySuggestionDisabled() || !rsCfg.Enabled {
		writeJSON(w, http.StatusOK, map[string]any{"suggestion": ""})
		return
	}
	var overrideEP *providers.SuggestionEndpoint
	if rsCfg.Mode == "custom" {
		if strings.TrimSpace(rsCfg.Model) == "" {
			writeJSON(w, http.StatusOK, map[string]any{"suggestion": ""})
			return
		}
		ep, cerr := providers.BuildCustomSuggestionEndpoint(rsCfg.Protocol, rsCfg.BaseURL, rsCfg.Model, rsCfg.APIKey)
		if cerr != nil {
			writeJSON(w, http.StatusOK, map[string]any{"suggestion": ""})
			return
		}
		overrideEP = &ep
	}
	origin, path, lc, liveEngine, _, cleared, _, cerr := s.chatSourceFromTerminal(info, "")
	if cerr != nil || !lc.Alive || cleared || liveEngine == "" || !origin.Valid() || path == "" {
		writeJSON(w, http.StatusOK, map[string]any{"suggestion": ""})
		return
	}
	page, perr := sessions.ReadChatPage(ctx, origin.Engine, path, 0)
	if perr != nil {
		if ctx.Err() != nil {
			fail(w, ctx.Err())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"suggestion": ""})
		return
	}
	turns := suggestionTurnsFromPage(page)
	if len(turns) == 0 || turns[len(turns)-1].Role != "assistant" {
		writeJSON(w, http.StatusOK, map[string]any{"suggestion": ""})
		return
	}
	profileName := ""
	nativeHome := ""
	settingsFile := ""
	cacheKey := fmt.Sprintf("%s|%s|%d|auto", info.ID, origin.Session, page.End)
	if overrideEP != nil {
		cacheKey = fmt.Sprintf("%s|%s|%d|custom|%s|%s|%s", info.ID, origin.Session, page.End, overrideEP.Kind, overrideEP.URL, overrideEP.Model)
	} else {
		nativeHome = providers.TranscriptHome(origin.Engine, path)
		fallbackCWD := firstNonEmpty(info.CwdNow, info.CWD)
		if m := agentOf(info); m != nil && m.Run != "" && s.agents != nil {
			if manifest, merr := s.agents.manifest(m.Run); merr == nil {
				profileName = firstNonEmpty(manifest.Profile.Name, manifest.Profile.Command)
				if h := firstNonEmpty(manifest.NativeHome, manifest.Profile.NativeHome); h != "" {
					nativeHome = h
				}
				fallbackCWD = firstNonEmpty(fallbackCWD, manifest.CWD)
			}
		}
		if engine == "claude" {
			if len(fgProcs) == 0 && info.PID > 0 {
				fgProcs = s.terminalObservations.foreground(info, chatForegroundProcesses)
			}
			settingsFile = providers.UnmanagedClaudeSettingsFile(fgProcs, fallbackCWD)
		}
	}
	text := s.replySuggestionPredictor().Suggest(ctx, providers.SuggestionRequest{
		CacheKey:         cacheKey,
		Engine:           engine,
		ProfileName:      profileName,
		NativeHome:       nativeHome,
		SettingsFile:     settingsFile,
		Turns:            turns,
		OverrideEndpoint: overrideEP,
	})
	if ctx.Err() != nil {
		fail(w, ctx.Err())
		return
	}
	if text == "" {
		writeJSON(w, http.StatusOK, map[string]any{"suggestion": ""})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"suggestion": text,
		"engine":     engine,
		"source":     "model",
	})
}
