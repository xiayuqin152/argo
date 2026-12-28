package server

import (
	"errors"
	"net/http"
	"os"
	"strings"

	"loom/internal/install"
	"loom/internal/paths"

	"loom/internal/agent/providers"
	"loom/internal/control"
)

// taskBoard is GET /api/tasks/board?run=<run> (UT-07): one row per task
// family of a team, for the 「审阅台」 dialog. It reads only: no queue drain,
// no reconciliation, no signals. Damaged task records are left out and
// listed in "unreadable".
func (s *Server) taskBoard(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	run := q.Get("run")
	parent := strings.TrimSpace(q.Get("parent"))
	children := q.Get("children") == "1" || q.Get("children") == "true"
	if run == "" && parent == "" {
		writeError(w, http.StatusBadRequest, errors.New("缺少 run"))
		return
	}
	if parent != "" && children {
		writeError(w, http.StatusBadRequest, errors.New("parent 和 children 不能同时指定"))
		return
	}
	rows, err := providers.TaskBoard(providers.BoardFilter{Run: run, Parent: parent, LeadChildren: children}, false)
	if rows == nil && err != nil {
		fail(w, err)
		return
	}
	unreadable := []string{}
	if err != nil {
		unreadable = strings.Split(err.Error(), "\n")
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": rows, "unreadable": unreadable})
}

// handoffTask is POST /api/tasks/{id}/handoff {cli} (UT-11): the member
// card's 「换 CLI 接手」, i.e. loomd task start --again <id> --cli <cli>
// --handoff. It starts a background task on this host, like a race start.
func (s *Server) handoffTask(w http.ResponseWriter, r *http.Request) {
	var body struct {
		CLI string `json:"cli"`
	}
	if err := decode(r, 1<<12, &body); err != nil {
		fail(w, err)
		return
	}
	if body.CLI == "" {
		writeError(w, http.StatusBadRequest, errors.New("需要 cli"))
		return
	}
	exe, err := paths.Executable()
	if err != nil {
		fail(w, err)
		return
	}
	t, err := providers.AgainTask(r.PathValue("id"), providers.TaskSpec{CLI: body.CLI, Handoff: true}, install.StablePath(exe))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fail(w, err)
			return
		}
		writeError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": t.ID, "status": t.Status, "cli": t.CLI})
}

// taskCheckFix is GET /api/tasks/{id}/check-fix (FT115-02): the message
// 「让它按复核结果接着修」 proposes; nothing is sent.
func (s *Server) taskCheckFix(w http.ResponseWriter, r *http.Request) {
	text, err := providers.CheckFixText(r.PathValue("id"))
	if err != nil {
		var ce *control.Error
		if errors.As(err, &ce) && ce.Code == control.CodeUsage {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"text": text})
}

// sendTask is POST /api/tasks/{id}/send {text, roundName?}: loomd task send from the
// page, after the user read and possibly edited the text. A task that is
// still running or already has a successor answers 409.
func (s *Server) sendTask(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text      string `json:"text"`
		RoundName string `json:"roundName"`
	}
	if err := decode(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	if strings.TrimSpace(body.Text) == "" {
		writeError(w, http.StatusBadRequest, errors.New("需要 text"))
		return
	}
	exe, err := paths.Executable()
	if err != nil {
		fail(w, err)
		return
	}
	t, err := providers.SendTaskWithRoundName(r.PathValue("id"), body.Text, body.RoundName, install.StablePath(exe), false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fail(w, err)
			return
		}
		writeError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": t.ID, "status": t.Status})
}

// mergeTask is POST /api/tasks/merge {id, into} (UT-10): loomd task merge
// from the review board. into must be a checkout of the task's repository;
// refusals answer 400/409 like a race pick.
func (s *Server) mergeTask(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID              string `json:"id"`
		Into            string `json:"into"`
		RequireReviewed bool   `json:"requireReviewed"`
	}
	if err := decode(r, 1<<12, &body); err != nil {
		fail(w, err)
		return
	}
	if body.ID == "" || body.Into == "" {
		writeError(w, http.StatusBadRequest, errors.New("需要 id 和 into"))
		return
	}
	res, err := providers.MergeTaskWithOptions(body.ID, body.Into, providers.MergeOptions{RequireReviewed: body.RequireReviewed})
	if err != nil {
		raceFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// taskPreflight is GET /api/tasks/preflight?run=<run>[&into=<ref>]
// (FT30-02): the merge preflight of the team's ended worktree families. Read
// only, like the board; git merge-tree writes its objects to a temporary
// directory. A git older than 2.38 answers supported:false.
func (s *Server) taskPreflight(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	run := q.Get("run")
	parent := strings.TrimSpace(q.Get("parent"))
	children := q.Get("children") == "1" || q.Get("children") == "true"
	if run == "" && parent == "" {
		writeError(w, http.StatusBadRequest, errors.New("缺少 run"))
		return
	}
	if parent != "" && children {
		writeError(w, http.StatusBadRequest, errors.New("parent 和 children 不能同时指定"))
		return
	}
	into := q.Get("into")
	if strings.HasPrefix(into, "-") {
		writeError(w, http.StatusBadRequest, errors.New("into 不合法"))
		return
	}
	rows, err := providers.TaskBoard(providers.BoardFilter{Run: run, Parent: parent, LeadChildren: children}, false)
	if rows == nil && err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, providers.MergePreflight(rows, into))
}

func (s *Server) taskStopPreview(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, errors.New("缺少任务 id"))
		return
	}
	preview, err := providers.PreviewStopTask(id)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

func (s *Server) stopTaskTree(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, errors.New("缺少任务 id"))
		return
	}
	var body struct {
		Cascade bool `json:"cascade"`
	}
	if r.ContentLength != 0 {
		if err := decodeStrict(r, 1<<10, &body); err != nil {
			fail(w, err)
			return
		}
	}
	stopped, err := providers.StopTaskWithOptions(id, providers.StopTaskOptions{KeepChildren: !body.Cascade})
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fail(w, err)
			return
		}
		writeError(w, http.StatusConflict, err)
		return
	}
	_ = providers.DrainQueue()
	if stopped == nil {
		stopped = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"stopped": stopped, "cascade": body.Cascade})
}
