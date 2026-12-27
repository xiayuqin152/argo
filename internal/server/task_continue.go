package server

import (
	"errors"
	"net/http"

	"loom/internal/agent/providers"
	"loom/internal/gitx"
)

// taskContinuable says whether 「在新 Agent 里接着问」 (FT55-03) is offered on
// background task t, and why not when it has ended without being
// continuable. A running task (or one its runner is about to continue
// automatically) gets neither: the button only appears once it ended.
func taskContinuable(t providers.TaskMeta) (ok bool, why string) {
	switch {
	case !t.Ended() || t.AutoPending:
		return false, ""
	case t.SessionID == "":
		return false, "这个任务没有记下原生会话，不能接着问"
	case t.Engine != "claude" && t.Engine != "codex":
		return false, "这个任务的 CLI 不支持接着问"
	}
	return true, ""
}

// continueTask is POST /api/tasks/{id}/continue (FT55-03): an interactive
// Agent that starts from an ended background task's native session (a
// scheduled round's, say). It is the history library's native fork of that
// session, in the task's directory, with the task's CLI, at the task's
// permission level: everything but the workspace (checked like a history
// fork) comes from the task record, so the page cannot widen it.
func (s *Server) continueTask(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AwaitViewer bool   `json:"awaitViewer,omitempty"`
		WS          string `json:"ws"`
		Cols        int    `json:"cols"`
		Rows        int    `json:"rows"`
	}
	if err := decode(r, 4096, &body); err != nil {
		fail(w, err)
		return
	}
	t, err := providers.RefreshTask(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, errors.New("没有这个后台任务"))
		return
	}
	if ok, why := taskContinuable(t); !ok {
		if why == "" {
			why = "任务还在运行，结束后才能接着问"
		}
		writeError(w, http.StatusConflict, errors.New(why))
		return
	}
	profile, err := t.ResolveProfile()
	if err != nil {
		fail(w, invalid("%s", err))
		return
	}
	// Older task records do not identify the checkout. Pin it before login
	// and compare again under the repository lock before launching.
	if wt := t.Worktree; wt != nil && wt.CheckoutID == "" {
		wt.CheckoutID, err = gitx.WorktreeID(wt.Path)
		if err != nil {
			fail(w, invalid("任务工作树已删除或已变化，不能接着问"))
			return
		}
	}
	plan, refused := s.prepareSession(r.Context(), sessionAction{
		AwaitViewer: body.AwaitViewer, WS: body.WS, Engine: t.Engine, Profile: profile.Name, Mode: "native", Cols: body.Cols, Rows: body.Rows,
	}, t.SessionID, true)
	if refused != nil {
		refused.write(w)
		return
	}
	// A profile can be edited between a task and this fork. In particular a
	// different home can contain another conversation with the same ID.
	if !t.MatchesProfile(plan.m.Profile) {
		fail(w, invalid("任务记录的 CLI 配置已变化，不能接着问"))
		return
	}
	// A task's explicit model (including a tier selection) overrides the
	// current profile's default just as it does for a background continuation.
	if plan.m.Profile, err = providers.WithModel(plan.m.Profile, t.Model); err != nil {
		fail(w, invalid("%s", err))
		return
	}
	if t.NativeHome != "" && !providers.SameSessionDir(t.NativeHome, plan.sess.Home) {
		fail(w, invalid("原生会话目录与任务记录不同，不能接着问"))
		return
	}
	if t.Workdir != "" && !t.MatchesWorkdir(plan.m.CWD) {
		fail(w, invalid("会话工作目录与任务记录不同，不能接着问"))
		return
	}
	// Removal and recreation can finish while preparing the session. Read
	// the removal marker under the same repo lock as send, through launch.
	if t.Worktree != nil {
		unlock, err := providers.HoldWorktree(r.Context(), plan.m.CWD)
		if err != nil {
			fail(w, err)
			return
		}
		defer unlock()
		current, err := providers.ReadTask(t.ID)
		if err != nil {
			fail(w, err)
			return
		}
		wt := current.Worktree
		dir := providers.SessionDir(plan.m.CWD)
		if wt == nil || wt.RemovedAt != nil || dir == "" || dir != providers.SessionDir(wt.Path) ||
			wt.Path != t.Worktree.Path || wt.Repo != t.Worktree.Repo || wt.Branch != t.Worktree.Branch ||
			wt.GitDir != "" && t.Worktree.GitDir != "" && wt.GitDir != t.Worktree.GitDir ||
			wt.CheckoutID != "" && wt.CheckoutID != t.Worktree.CheckoutID || !taskCheckoutMatches(t.Worktree, dir) {
			fail(w, invalid("任务工作树已删除或已变化，不能接着问"))
			return
		}
	}
	// The task's level, never wider than a later run of the session left it
	// (prepareSession's FT8-03 carry; "" there is full).
	level := t.Autonomy
	if plan.m.Autonomy != "" {
		level = providers.StricterAutonomy(level, plan.m.Autonomy)
	}
	if plan.m.Autonomy, err = providers.LaunchAutonomy(plan.m.Profile, plan.m.CWD, level, plan.env); err != nil {
		fail(w, invalid("%s", err.Error()))
		return
	}
	s.wsDeleteMu.RLock()
	defer s.wsDeleteMu.RUnlock()
	if _, err := s.terminalCWD(body.WS, plan.m.CWD); err != nil {
		fail(w, err)
		return
	}
	info, refused := s.launchPlan(plan)
	if refused != nil {
		refused.write(w)
		return
	}
	writeJSON(w, http.StatusOK, s.terminalView(info))
}
