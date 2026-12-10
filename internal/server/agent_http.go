package server

import (
	"cmp"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/review"
)

func (s *Server) listAgents(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if ctx.Err() != nil {
		return
	}
	ws := r.URL.Query().Get("ws")
	terms, pid, err := s.activeAgentCardTerminalsWithPID()
	if err != nil {
		fail(w, err)
		return
	}
	out := []agentCard{}
	var changesByWS map[string][][]fileView // workspace → its Agents' changed file slices
	hasAsk := false
	var historyTeams *providers.ReadOnlyTeams
	wait := time.Now().Add(firstLoadWait)
	for run, info := range terms {
		if ctx.Err() != nil {
			return
		}
		if ws != "" && info.WS != ws {
			continue
		}
		if !s.agents.ensureLoadedBy(run, wait) {
			continue // the first read is in flight; an event follows it
		}
		v, m, err := s.agents.teamWithInfo(run, info.ID, &info, pid, false)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if errors.Is(err, errNoAgent) {
				continue
			}
			out = append(out, unreadableAgentCard(run, info, err))
			continue
		}
		card := summarize(v)
		card.Context = info.Context
		card.Released = agentOf(info) == nil && endedAgentOf(info) != nil
		var sched *wakeSummary
		card.Queued, card.NativeHistory, card.NativeUnknown, sched, err = s.queue.cardSummaryContextChecked(ctx, run, true)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			queueFail(w, err)
			return
		}
		sources, err := s.queue.nativeHistorySourcesForManifest(ctx, m, ws, &historyTeams)
		if ctx.Err() != nil {
			return
		}
		if err != nil && !errors.Is(err, errNativeSourcesUnreadable) {
			queueFail(w, err)
			return
		}
		if err != nil {
			card.NativeSourcesError = errNativeSourcesUnreadable.Error()
		}
		for _, source := range sources {
			card.NativeHistory += source.NativeHistory
		}
		card.Scheduled = sched
		if c := s.wakes.summary(info.ID); c != nil && c.Conditions > 0 {
			if card.Scheduled == nil {
				card.Scheduled = c
			} else {
				card.Scheduled.Count += c.Conditions
				card.Scheduled.Conditions = c.Conditions
			}
		}
		if card.Ask != nil {
			hasAsk = true
		}
		if len(v.Changes) > 0 {
			if changesByWS == nil {
				changesByWS = map[string][][]fileView{}
			}
			changesByWS[card.WS] = append(changesByWS[card.WS], v.Changes)
		}
		out = append(out, card)
	}
	if ctx.Err() != nil {
		return
	}
	if hasAsk {
		var resolver symlinkResolver
		for i := range out {
			if ask := out[i].Ask; ask != nil {
				ask.ChangedSince = changedSinceSlices(ask.At, changesByWS[out[i].WS], &resolver)
			}
		}
	}
	sortSummaries(out)
	// Both representations validate the complete encoded body, like
	// listTasks and writeAgentDetailJSON: a page refreshing the listing every
	// 200 ms under a busy team gets a 304 and no re-encode while nothing
	// changed, and a changed card (including its seen mark) changes the ETag.
	if r.URL.Query().Get("members") == "summary" {
		summaries := make([]agentSummaryCard, len(out))
		for i, card := range out {
			summaries[i] = summarizeMembers(card)
		}
		writeConditionalJSON(w, r, summaries)
		return
	}
	writeConditionalJSON(w, r, out)
}

// unreadableAgentCard keeps a run whose record cannot be read visible instead
// of silently dropping it: the page shows the message and the user can repair
// or delete the run directory.
func unreadableAgentCard(run string, info ptyd.Info, err error) agentCard {
	card := agentCard{Run: run, WS: info.WS, Context: info.Context, Terminal: info.ID, Title: info.Title, Released: agentOf(info) == nil && endedAgentOf(info) != nil}
	meta := agentOf(info)
	if meta == nil {
		meta = endedAgentOf(info)
	}
	if meta != nil {
		card.Profile, card.Engine = meta.Profile, meta.Engine
	}
	msg := err.Error()
	card.State = state.Error
	card.Text = msg
	card.Activity = msg
	card.Error = msg
	// The manifest is what failed to read; the terminal's own creation time is
	// the only stable timestamp left, so the row still has an order key.
	card.Created = info.Created
	card.Updated = info.Created
	return card
}

func sortSummaries(list []agentCard) {
	slices.SortFunc(list, func(a, b agentCard) int {
		return cmp.Compare(b.Run, a.Run)
	})
}

// agentTerminal finds the live terminal of a run; runs without one are not
// served.
func (s *Server) agentTerminal(run string) (ptyd.Info, error) {
	terms, err := s.agentTerminals()
	if err != nil {
		return ptyd.Info{}, err
	}
	info, ok := terms[run]
	if !ok {
		return ptyd.Info{}, errNoAgent
	}
	return info, nil
}

// agentViewTerminal finds a run's current terminal or released shell for
// reads and read marks. While 「重启」 has ended the old terminal and not
// started the new one, the old one still names the run, so pages see no 404
// gap. Writes use agentTerminal and never select a released shell.
func (s *Server) agentViewTerminal(run string) (ptyd.Info, error) {
	terms, err := s.agentCardTerminals()
	if err != nil {
		return ptyd.Info{}, err
	}
	info, ok := terms[run]
	if !ok {
		if old, ok := s.restartingTerminal(run); ok {
			return old, nil
		}
		return ptyd.Info{}, errNoAgent
	}
	return info, nil
}

func (s *Server) agentTeam(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	info, err := s.agentViewTerminal(run)
	if err != nil {
		agentFail(w, err)
		return
	}
	v, err := s.agents.teamDetail(run, info.ID)
	if err != nil {
		agentFail(w, err)
		return
	}
	if r.URL.Query().Get("kit") == "1" {
		k, err := s.agents.kit(run)
		if err != nil {
			agentFail(w, err)
			return
		}
		v.Kit = &k
	}
	v = withScopes(r.Context(), v)
	m, err := store.Manifest(run)
	if err != nil {
		agentFail(w, err)
		return
	}
	if len(v.Changes) > 0 {
		since := s.runStart(m)
		for i := range v.Changes {
			if at, ok := review.SavedSince(v.Changes[i].Path, since); ok {
				v.Changes[i].SavedAt = &at
			}
		}
	}
	v.Commits = s.teamCommits(r.Context(), run, v.CWD)
	writeAgentDetailJSON(w, r, struct {
		teamView
		CodexContext *model.CodexContext `json:"codexContext"`
	}{v, m.CodexContext})
}

func (s *Server) agentMember(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if _, err := s.agentViewTerminal(run); err != nil {
		agentFail(w, err)
		return
	}
	v, ok, err := s.agents.member(r.Context(), run, r.PathValue("id"))
	if err != nil {
		agentFail(w, err)
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, errors.New("该成员不在团队中"))
		return
	}
	v = memberWithScopes(r.Context(), v)
	if len(v.Changes) > 0 {
		if since, ok := s.savesSince(run); ok {
			for i := range v.Changes {
				if at, ok := review.SavedSince(v.Changes[i].Path, since); ok {
					v.Changes[i].SavedAt = &at
				}
			}
		}
	}
	writeAgentDetailJSON(w, r, v)
}

// Validate the complete final detail, including per-request decorations.
// A transcript revision alone cannot identify scopes, saves, kit or clocks.
func writeAgentDetailJSON(w http.ResponseWriter, r *http.Request, v any) {
	writeConditionalJSON(w, r, v)
}

// savesSince is when run started (FT50-02: the user's later saves in
// Argo's editor are marked on its changes).
func (s *Server) savesSince(run string) (time.Time, bool) {
	m, err := store.Manifest(run)
	if err != nil {
		return time.Time{}, false
	}
	return s.runStart(m), true
}

func agentFail(w http.ResponseWriter, err error) {
	if errors.Is(err, errNoAgent) {
		writeError(w, http.StatusNotFound, err)
		return
	}
	fail(w, err)
}

// agentFollow serves PUT /api/agents/{run}/follow {on}.
func (s *Server) agentFollow(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if _, err := s.agentViewTerminal(run); err != nil {
		agentFail(w, err)
		return
	}
	var body struct {
		On *bool `json:"on"`
	}
	if err := decode(r, 1<<12, &body); err != nil || body.On == nil {
		writeError(w, http.StatusBadRequest, invalid("需要 on"))
		return
	}
	s.agents.setFollow(run, *body.On)
	writeJSON(w, http.StatusOK, map[string]bool{"on": *body.On})
}

// renameAgent is PUT /api/agents/{run} {title} (v1.22): store the manual
// title in the manifest and automatically sync it into Claude Code's
// custom-title transcript record or Codex's session_index.jsonl so Persona and
// CLI --resume reflect Argo renames without typing into the PTY. An empty
// title clears the rename (and clears the native record only when it still
// matches Argo's previous manual title) and restores the
// native/first-prompt/directory priority.
//
// FT130-03: native additionally asks the CLI to keep the title via
// "/rename <title>" through the queue (at once while idle, after the turn
// while working). Other CLIs have no such command: refused before anything
// changes.
func (s *Server) renameAgent(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title  string `json:"title"`
		Native bool   `json:"native"`
	}
	if err := decode(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	run := r.PathValue("run")
	title := strings.TrimSpace(body.Title)
	if title != "" && (model.OneLine(title) != title || len([]rune(title)) > 200) {
		fail(w, invalid("标题不能包含换行或控制字符，且不超过 200 字"))
		return
	}
	native := body.Native && title != ""
	if native {
		m, err := store.Manifest(run)
		if err != nil {
			agentFail(w, err)
			return
		}
		if !nativeRename(m.Profile.Engine) {
			fail(w, invalid("这个 CLI 没有改会话名的命令，只改了 Argo 里的名字"))
			return
		}
	}
	m, oldTitle, gen, err := s.agents.rename(run, title, true)
	if err != nil {
		agentFail(w, err)
		return
	}
	s.syncManagedNativeTitle(m, oldTitle, title, gen)
	s.agents.renamedSource(m.ID)
	if info, terr := s.agentTerminal(m.ID); terr == nil && info.Alive {
		syncTitle := m.Title
		if syncTitle == "" {
			if team, err := s.agents.team(m.ID, info.ID); err == nil {
				syncTitle = team.Title
			}
		}
		if syncTitle != "" {
			_ = s.PTY.SyncTitle(info.ID, syncTitle)
		}
	}
	res := map[string]any{"run": m.ID, "title": m.Title}
	if native {
		// The rename itself stands; the CLI's copy is reported, not fatal.
		d, err := s.Deliver(run, "/rename "+title, DeliverOptions{When: "auto", Submit: true, Source: "rename"})
		switch {
		case err != nil:
			res["native"] = "没有发给 CLI：" + err.Error()
		case d.Delivered:
			res["native"] = "已发给 CLI"
		default:
			res["native"] = "已排队，Agent 空闲后发给 CLI"
		}
	}
	writeJSON(w, http.StatusOK, res)
}

// nativeRename reports a CLI with a /rename command (FT130-03).
func nativeRename(engine string) bool {
	return providers.SlashCommandOf(engine, "/rename x") != nil
}

// setAgentNotify is PUT /api/agents/{run}/notify {level} (FT18-01): "all",
// "needs", or "" to follow the workspace and the global switches.
func (s *Server) setAgentNotify(w http.ResponseWriter, r *http.Request) {
	level, ok := decodeNotifyLevel(w, r)
	if !ok {
		return
	}
	m, err := s.agents.setNotify(r.PathValue("run"), level)
	if err != nil {
		agentFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"run": m.ID, "notify": m.Notify})
}

func decodeNotifyLevel(w http.ResponseWriter, r *http.Request) (string, bool) {
	var body struct {
		Level *string `json:"level"`
	}
	if err := decode(r, 1<<12, &body); err != nil || body.Level == nil || !model.ValidNotify(*body.Level) {
		writeError(w, http.StatusBadRequest, invalid("level 只能是 all、needs 或空字符串"))
		return "", false
	}
	return *body.Level, true
}
