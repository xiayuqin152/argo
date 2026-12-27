package server

import (
	"errors"
	"net/http"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/apierr"
	"loom/internal/install"
	"loom/internal/paths"
)

// Same-task race (docs/api.md v1.36): start several CLIs on one task in their
// own worktrees, compare them, pick one. The start is `loomd task race start`
// itself (providers.StartRace); this file only maps HTTP onto it.

// raceFail maps the race's refusals onto statuses, everything else to fail().
func raceFail(w http.ResponseWriter, err error) {
	var ignored *providers.IgnoredFilesError
	if errors.As(err, &ignored) {
		// The page offers a second confirmation and retries with force; it
		// keys off the code, never off the error text.
		b := apierr.BodyOf(err)
		b.Code = "ignored_files"
		apierr.WriteBody(w, http.StatusConflict, b, map[string]any{"worktrees": ignored.Files})
		return
	}
	var re *providers.RaceError
	if errors.As(err, &re) {
		status := map[string]int{"invalid": http.StatusBadRequest, "notfound": http.StatusNotFound, "conflict": http.StatusConflict}[re.Kind]
		writeError(w, status, re)
		return
	}
	fail(w, err)
}

// tasksGet serves the two GET shapes under /api/tasks/: race/{id} and
// {id}/transcript. They overlap as mux patterns, so one route dispatches.
func (s *Server) tasksGet(w http.ResponseWriter, r *http.Request) {
	first, second := r.PathValue("first"), r.PathValue("second")
	switch {
	case first == "race":
		r.SetPathValue("id", second)
		s.raceStatus(w, r)
	case second == "transcript":
		r.SetPathValue("id", first)
		s.taskTranscript(w, r)
	default:
		writeError(w, http.StatusNotFound, errors.New("没有这个接口"))
	}
}

func (s *Server) startRace(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Workspace    string   `json:"workspace"`
		Repo         string   `json:"repo"`
		Name         string   `json:"name"`
		Prompt       string   `json:"prompt"`
		CLIs         []string `json:"clis"`
		Role         string   `json:"role"`
		Count        int      `json:"count"`
		Base         string   `json:"base"`
		Check        string   `json:"check"`
		CheckTimeout string   `json:"checkTimeout"`
		Autonomy     string   `json:"autonomy"`
		Run          string   `json:"run"` // the team the members join (a leader's run)
	}
	if err := decode(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	ws, err := s.WS.Get(body.Workspace)
	if err != nil {
		fail(w, err)
		return
	}
	// The repository must be one of this workspace's own roots.
	roots, err := ws.RepoRoots([]string{body.Repo})
	if err != nil {
		fail(w, err)
		return
	}
	if body.Run != "" {
		m, err := store.ManifestReadOnly(body.Run)
		if err != nil {
			fail(w, invalid("没有这个 Agent：%s", body.Run))
			return
		}
		if m.WorkspaceID != ws.ID {
			writeError(w, http.StatusForbidden, errors.New("该团队不属于当前工作区"))
			return
		}
	}
	exe, err := paths.Executable()
	if err != nil {
		fail(w, err)
		return
	}
	rec, err := providers.StartRace(providers.RaceSpec{
		Name: body.Name, CLIs: body.CLIs, Role: body.Role, Count: body.Count, Workdir: roots[0].Path, Prompt: body.Prompt,
		Base: body.Base, Check: body.Check, CheckTimeout: body.CheckTimeout, Autonomy: body.Autonomy, Run: body.Run, WorkspaceID: ws.ID,
	}, install.StablePath(exe))
	if err != nil {
		raceFail(w, err)
		return
	}
	v, err := providers.RaceStatus(rec.ID)
	if err != nil {
		raceFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) raceStatus(w http.ResponseWriter, r *http.Request) {
	v, err := providers.RaceStatus(r.PathValue("id"))
	if err != nil {
		raceFail(w, err)
		return
	}
	s.addRaceUsage(&v)
	writeJSON(w, http.StatusOK, v)
}

// addRaceUsage fills each member's session usage (FT56-04). It runs only for
// the comparison dialog; a member whose session has no transcript yet keeps
// no usage, and an unreadable transcript is named on the member.
func (s *Server) addRaceUsage(v *providers.RaceView) {
	if s.RaceUsage == nil {
		return
	}
	for i := range v.Members {
		t, err := providers.ReadTask(v.Members[i].Task)
		if err != nil {
			continue
		}
		u, err := s.RaceUsage(t)
		if u == nil && err != nil {
			u = &providers.RaceUsage{}
		}
		if u != nil && err != nil {
			u.Error = model.OneLine(err.Error())
		}
		v.Members[i].Usage = u
	}
}

func (s *Server) pickRace(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Member string `json:"member"`
		Merge  bool   `json:"merge"`
		Into   string `json:"into"` // UT-10: an integration checkout of the repository
		Force  bool   `json:"force"`
		// IgnoreOccupants confirms that the user reviewed the normal/unknown
		// outside processes in the loser worktrees. An Agent is always refused.
		IgnoreOccupants bool `json:"ignoreOccupants"`
	}
	if err := decode(r, 1<<12, &body); err != nil {
		fail(w, err)
		return
	}
	// The page lists the loser worktrees it will delete and their Git state;
	// non-Git keep reasons are refused without an override here (the dialog
	// tells the user to review them in 「工作树管理」 first).
	res, err := providers.PickRaceInto(r.PathValue("id"), body.Member, body.Merge, body.Into, providers.RemoveOptions{Force: body.Force, IgnoreOccupants: body.IgnoreOccupants})
	if err != nil {
		raceFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// shareRace is FT56-05: POST /api/tasks/race/{id}/share {from, to, patterns,
// head?, send?}. Without send it returns the reference the dialog previews;
// with send (and the previewed head) it continues the target with it.
func (s *Server) shareRace(w http.ResponseWriter, r *http.Request) {
	var body struct {
		From     string `json:"from"`
		To       string `json:"to"`
		Patterns string `json:"patterns"`
		Head     string `json:"head"`
		Send     bool   `json:"send"`
	}
	if err := decode(r, 1<<12, &body); err != nil {
		fail(w, err)
		return
	}
	id := r.PathValue("id")
	if !body.Send {
		v, err := providers.RaceShare(id, body.From, body.To, body.Patterns)
		if err != nil {
			raceFail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, v)
		return
	}
	exe, err := paths.Executable()
	if err != nil {
		fail(w, err)
		return
	}
	t, err := providers.RaceShareSend(id, body.From, body.To, body.Patterns, body.Head, install.StablePath(exe))
	if err != nil {
		raceFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"task": t.ID})
}

// confirmTaskCheck runs, as the user, the default check a readonly or
// workspace task left 「未复核」 (D76). command is the one the dialog showed.
func (s *Server) confirmTaskCheck(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Command string `json:"command"`
	}
	if err := decode(r, 1<<12, &body); err != nil {
		fail(w, err)
		return
	}
	exe, err := paths.Executable()
	if err != nil {
		fail(w, err)
		return
	}
	if _, err := providers.ReadTask(r.PathValue("id")); err != nil {
		writeError(w, http.StatusNotFound, errors.New("没有这个后台任务"))
		return
	}
	t, err := providers.ConfirmTaskCheck(r.PathValue("id"), body.Command, install.StablePath(exe))
	if errors.Is(err, providers.ErrCheckNotConfirmable) {
		writeError(w, http.StatusConflict, err)
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, providers.TaskCheckView(t))
}

// cancelTaskCheck is POST /api/tasks/{id}/check/cancel (BG192-01): the
// card's 「取消复核」 on a check that waits for its slot; 409 when it does not.
func (s *Server) cancelTaskCheck(w http.ResponseWriter, r *http.Request) {
	if _, err := providers.ReadTask(r.PathValue("id")); err != nil {
		writeError(w, http.StatusNotFound, errors.New("没有这个后台任务"))
		return
	}
	t, err := providers.CancelTaskCheck(r.PathValue("id"), "")
	if errors.Is(err, providers.ErrCheckNotQueued) {
		writeError(w, http.StatusConflict, err)
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, providers.TaskCheckView(t))
}

// offerTaskMutation is GET /api/tasks/{id}/mutation (FT29-05): the command
// and branch commit the confirmation names, or why it cannot run.
func (s *Server) offerTaskMutation(w http.ResponseWriter, r *http.Request) {
	t, err := providers.ReadTask(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, errors.New("没有这个后台任务"))
		return
	}
	writeJSON(w, http.StatusOK, providers.OfferMutation(t))
}

// startTaskMutation is POST /api/tasks/{id}/mutation {command, commit}: both
// as the dialog showed them; 409 when the task moved on since.
func (s *Server) startTaskMutation(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Command string `json:"command"`
		Commit  string `json:"commit"`
	}
	if err := decode(r, 1<<12, &body); err != nil {
		fail(w, err)
		return
	}
	exe, err := paths.Executable()
	if err != nil {
		fail(w, err)
		return
	}
	if _, err := providers.ReadTask(r.PathValue("id")); err != nil {
		writeError(w, http.StatusNotFound, errors.New("没有这个后台任务"))
		return
	}
	t, err := providers.StartTaskMutation(r.PathValue("id"), body.Command, body.Commit, install.StablePath(exe))
	if errors.Is(err, providers.ErrMutationRefused) {
		writeError(w, http.StatusConflict, err)
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, providers.MutationView(t))
}
