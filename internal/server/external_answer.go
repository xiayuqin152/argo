package server

import (
	"context"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/notify"
	"loom/internal/sessions"
)

// Registry status has priority over a transcript that has not flushed the
// new turn/dialog yet. Display, retry observation and final writes share it.
func externalRegistryState(status string) state.State {
	switch status {
	case "waiting":
		return state.Waiting
	case "busy", "shell":
		return state.Working
	}
	return ""
}

func externalTurnState(lead model.Agent, status string, at, now time.Time) state.Result {
	st := state.Of(model.Snapshot{Agents: []model.Agent{lead}}, time.Time{}, now)
	if registry := externalRegistryState(status); registry != "" {
		st.State = registry
		st.At = maxTime(st.At, at)
	}
	return st
}

// observeReply runs only under the external feed's existing subscription
// gate (or an explicit GET). Quiet files are not read again.
func (b *externalWatch) observeReply(ctx context.Context, row *sessions.External) {
	row.Reply = ""
	row.ReplyAt = time.Time{}
	row.TurnState = ""
	row.TurnAt = time.Time{}
	row.Interrupted = false
	row.ReadError = ""
	row.EndedError = ""
	row.CacheExpiresAt, row.CacheTokens, row.CacheTTLSeconds = time.Time{}, 0, 0
	row.ContextTokens, row.ContextWindow, row.UsageSource = 0, 0, ""
	if row.Transcript == "" {
		return
	}
	lead, err := b.turns.Snapshot(ctx, providers.ManualSession{Engine: row.Engine, ID: row.ID, Transcript: row.Transcript})
	if err != nil {
		rep, _, _ := b.snapshot()
		for _, known := range rep.Sessions {
			if known.Engine == row.Engine && known.ID == row.ID && known.Transcript == row.Transcript {
				row.TurnState, row.TurnAt, row.Interrupted = known.TurnState, known.TurnAt, known.Interrupted
				row.Reply, row.ReplyAt, row.EndedError = known.Reply, known.ReplyAt, known.EndedError
				row.CacheExpiresAt, row.CacheTokens, row.CacheTTLSeconds = known.CacheExpiresAt, known.CacheTokens, known.CacheTTLSeconds
				break
			}
		}
		row.ReadError = "读取本轮回答失败，请打开会话重试"
		return
	}
	b.projectReply(row, lead)
}

func (b *externalWatch) projectReply(row *sessions.External, lead model.Agent) {
	if row.Engine == "claude" && lead.Usage.Cache != nil {
		row.CacheExpiresAt = lead.Usage.Cache.ExpiresAt
		row.CacheTokens = lead.Usage.Context
		row.CacheTTLSeconds = int(row.CacheExpiresAt.Sub(lead.Usage.At).Seconds())
	}
	row.ContextTokens, row.ContextWindow, row.UsageSource = lead.Usage.Context, lead.Usage.Window, lead.Usage.Source
	st := state.Of(model.Snapshot{Agents: []model.Agent{lead}}, time.Time{}, time.Now())
	row.TurnAt, row.Interrupted = st.At, st.Interrupted
	if !st.At.IsZero() {
		row.TurnState = string(st.State)
	}
	// A short script can fail between two /proc rounds. The native index's
	// recently-ended rows still carry authoritative failed-turn evidence.
	if !row.Live && (!row.EndedAt.IsZero() || st.State == state.Error) {
		if row.EndedAt.IsZero() {
			row.EndedAt = st.At
		}
		switch {
		case st.State == state.Error:
			detail := lastError(lead)
			if detail == "" {
				detail = state.Text(st)
			}
			row.EndedError = "异常结束：" + notify.Summary(detail, 140)
		case !st.Interrupted && (st.State == state.Working || st.State == state.Waiting || (row.Status == "waiting" && !row.StatusAt.Before(st.At)) || row.Status == "busy" || row.Status == "shell"):
			row.EndedError = "异常结束：进程已退出，未观察到本轮完成"
		}
		if row.EndedError != "" {
			row.TurnState = "error"
			return
		}
		row.Status, row.WaitingFor = "", ""
		row.StatusAt = time.Time{}
	}
	// The registry may know about a new prompt or permission dialog before
	// its transcript is flushed. That evidence prevents a stale completion.
	if externalRegistryState(row.Status) != "" {
		row.TurnState = ""
		return
	}
	if st.State == state.Done && !st.Interrupted {
		if question := endsAsking(lead); question != "" {
			row.TurnState = "waiting"
			row.WaitingFor = question
			return
		}
	}
	if st.State != state.Done || st.Interrupted || lead.Wakeup != nil {
		return
	}
	_, _, answer, final := latestTurn(lead)
	if !final || len(answer) == 0 {
		return
	}
	row.Reply, row.ReplyAt = doneReply(lead), answer[len(answer)-1].Time
}

// sessionAnswer shares the same workspace/external scope as the read-only
// transcript. Paths come from the native index, never request parameters.
func (s *Server) sessionAnswer(w http.ResponseWriter, r *http.Request) {
	ws, err := s.workspaceOf(r.URL.Query().Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	engine := r.URL.Query().Get("engine")
	if engine != "claude" && engine != "codex" {
		fail(w, invalid("engine 只能是 claude 或 codex"))
		return
	}
	s.addProfileHomes()
	sess, ok, err := s.sessions.Lookup(r.Context(), engine, r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	if !ok || (newSessionScope(ws).context(sess.CWD) == "" && r.URL.Query().Get("external") != "1") {
		writeError(w, http.StatusNotFound, errors.New("没有这个工作区的会话"))
		return
	}
	v, err := s.nativeAnswer(r.Context(), providers.ManualSession{Engine: sess.Engine, ID: sess.ID, Transcript: sess.Transcript})
	writeNativeAnswer(w, v, err)
}

func (s *Server) nativeAnswer(ctx context.Context, ms providers.ManualSession) (answerView, error) {
	lead, err := s.external.turns.Snapshot(ctx, ms)
	if err != nil {
		return answerView{}, err
	}
	prompt, before, answer, final := latestTurn(lead)
	v := answerView{Prompt: prompt, Process: process(before, ""), Final: final}
	// This endpoint intentionally offers only the latest native turn. Earlier
	// turns remain in the paged transcript rather than inventing rail numbers
	// from a bounded tail window.
	if len(answer) == 0 {
		return v, nil
	}
	var ids []string
	for _, a := range answer {
		if a.NativeID == "" {
			return v, errAnswerGone
		}
		if !slices.Contains(ids, a.NativeID) {
			ids = append(ids, a.NativeID)
		}
	}
	texts, err := providers.AnswerTextsTail(ctx, ms.Engine, ms.Transcript, ids)
	if err != nil {
		return v, err
	}
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		text, ok := texts[id]
		if !ok {
			return v, errAnswerGone
		}
		parts = append(parts, text)
	}
	v.Text = strings.Join(parts, "\n\n")
	v.At = answer[0].Time
	if len(v.Text) > maxAnswerBytes {
		return answerView{}, errAnswerLarge
	}
	return v, nil
}

func writeNativeAnswer(w http.ResponseWriter, v answerView, err error) {
	switch {
	case errors.Is(err, errAnswerGone):
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, errAnswerLarge):
		writeError(w, http.StatusRequestEntityTooLarge, err)
	case errors.Is(err, os.ErrNotExist):
		writeError(w, http.StatusNotFound, errors.New("原生会话记录已不存在"))
	case err != nil:
		fail(w, err)
	default:
		writeJSON(w, http.StatusOK, v)
	}
}
