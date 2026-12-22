package server

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/paths"
	"loom/internal/workspace"
)

func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) {
	projects, err := s.WS.Projects()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, projects)
}

func (s *Server) createProject(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
		Path string `json:"path"`
	}
	if err := decode(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	p, ws, err := s.WS.CreateProject(body.Name, body.Path)
	if err != nil {
		fail(w, err)
		return
	}
	s.linked.Kick()
	writeJSON(w, http.StatusOK, map[string]any{"project": p, "workspace": view(ws)})
}

func (s *Server) updateProject(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name *string `json:"name"`
		Path *string `json:"path"`
	}
	if err := decode(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	p, err := s.WS.UpdateProject(r.PathValue("id"), body.Name, body.Path)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request) {
	if err := s.WS.DeleteProject(r.PathValue("id")); err != nil {
		fail(w, err)
		return
	}
	s.linked.Kick()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// maxAddRoots bounds one batch of explicitly selected directories.
const maxAddRoots = 1000

// addProjectRoot takes {path} or {paths:[…]} (one write for the whole batch)
// and returns the Project with response-only saved root identities:
// selectedRoot for the first path, selectedRoots in request order.
func (s *Server) addProjectRoot(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path  string   `json:"path"`
		Paths []string `json:"paths"`
	}
	if err := decode(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	paths := body.Paths
	if len(paths) == 0 {
		paths = []string{body.Path}
	} else if body.Path != "" {
		fail(w, invalid("path 与 paths 只能给一个"))
		return
	}
	if len(paths) > maxAddRoots {
		fail(w, invalid("一次最多加入 %d 个目录", maxAddRoots))
		return
	}
	project, selected, err := s.WS.AddProjectRoots(r.PathValue("id"), paths)
	if err != nil {
		fail(w, err)
		return
	}
	s.linked.Kick()
	writeJSON(w, http.StatusOK, struct {
		workspace.Project
		SelectedRoot  string   `json:"selectedRoot"`
		SelectedRoots []string `json:"selectedRoots"`
	}{project, selected[0], selected})
}

// projectRootRemovalView adds this host's live writers to the Store's atomic
// registration snapshot. Token binds both: a terminal or task that appears
// after confirmation changes the plan just as a roots/focus edit does.
type projectRootRemovalView struct {
	workspace.ProjectRootRemovalPlan
	Terminals []terminalView `json:"terminals"`
	Writers   []string       `json:"writers"`
	Token     string         `json:"token"`
}

func rootRemovalCovers(path string, roots map[string]bool) bool {
	if path == "" {
		return false
	}
	canonical := paths.Canonical(path)
	for root := range roots {
		if root == string(filepath.Separator) || canonical == root || strings.HasPrefix(canonical, root+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func (s *Server) planProjectRootRemoval(id, path string) (projectRootRemovalView, error) {
	registration, err := s.WS.ProjectRootRemovalPlan(id, path)
	if err != nil {
		return projectRootRemovalView{}, err
	}
	plan := projectRootRemovalView{ProjectRootRemovalPlan: registration, Terminals: []terminalView{}, Writers: []string{}}
	roots := map[string]bool{paths.Canonical(registration.Path): true}
	for _, task := range registration.Tasks {
		roots[paths.Canonical(task.Path)] = true
	}
	list, err := s.PTY.List()
	if err != nil {
		return projectRootRemovalView{}, err
	}
	cache := newSetupSummaryCache()
	wait := time.Now().Add(listLoadWait)
	keys := []string{registration.Revision}
	writers := map[string]bool{}
	for _, info := range list {
		if !info.Alive || !rootRemovalCovers(info.CWD, roots) && !rootRemovalCovers(info.CwdNow, roots) {
			continue
		}
		view := s.terminalViewCached(info, cache, wait)
		plan.Terminals = append(plan.Terminals, view)
		name := info.Title
		if name == "" {
			name = info.ID
		}
		writers[name] = true
		keys = append(keys, strings.Join([]string{"terminal", info.ID, info.CWD, info.CwdNow, info.Context}, "\x00"))
	}
	for root := range roots {
		names, err := providers.LiveWritersIn(root)
		if err != nil {
			return projectRootRemovalView{}, fmt.Errorf("读取活跃写入者失败：%w", err)
		}
		for _, name := range names {
			if name != "" && !writers[name] {
				writers[name] = true
				keys = append(keys, "writer:"+name)
			}
		}
	}
	for name := range writers {
		plan.Writers = append(plan.Writers, name)
	}
	sort.Strings(plan.Writers)
	sort.Strings(keys[1:])
	sum := sha256.Sum256([]byte(strings.Join(keys, "\x00")))
	plan.Token = hex.EncodeToString(sum[:])
	return plan, nil
}

func (s *Server) projectRootRemovalPlan(w http.ResponseWriter, r *http.Request) {
	plan, err := s.planProjectRootRemoval(r.PathValue("id"), r.URL.Query().Get("path"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

func writeProjectRootRemovalRefusal(w http.ResponseWriter, code, message string, plan projectRootRemovalView) {
	writeJSON(w, http.StatusConflict, map[string]any{"error": message, "code": code, "plan": plan})
}

// removeProjectRoot accepts exactly the plan returned by
// GET /api/projects/{id}/roots/remove-plan. It only changes registration; the
// selected directory and all Git/task/session history stay untouched.
func (s *Server) removeProjectRoot(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
		Plan string `json:"plan"`
	}
	if err := decode(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	if body.Plan == "" {
		fail(w, invalid("解除登记前必须读取影响计划并携带 plan"))
		return
	}
	id := r.PathValue("id")
	plan, err := s.planProjectRootRemoval(id, body.Path)
	if err != nil {
		fail(w, err)
		return
	}
	if body.Plan != plan.Token {
		writeProjectRootRemovalRefusal(w, "plan_changed", "项目目录或活跃写入者在确认后有变化，请重新确认", plan)
		return
	}
	if len(plan.Writers) > 0 {
		writeProjectRootRemovalRefusal(w, "root_writers", fmt.Sprintf("还有 %d 个活跃写入者，请先结束对应终端、Agent 或任务", len(plan.Writers)), plan)
		return
	}
	project, err := s.WS.RemoveProjectRoot(id, body.Path, plan.Revision)
	if err != nil {
		var busy *workspace.ProjectRootWritersError
		switch {
		case errors.As(err, &busy):
			fresh, planErr := s.planProjectRootRemoval(id, body.Path)
			if planErr != nil {
				fail(w, errors.Join(err, planErr))
				return
			}
			writeProjectRootRemovalRefusal(w, "root_writers", err.Error(), fresh)
		case errors.Is(err, workspace.ErrConflict):
			fresh, planErr := s.planProjectRootRemoval(id, body.Path)
			if planErr != nil {
				fail(w, errors.Join(err, planErr))
				return
			}
			writeProjectRootRemovalRefusal(w, "plan_changed", "项目登记在确认后有变化，请重新确认", fresh)
		default:
			fail(w, err)
		}
		return
	}
	s.linked.Kick()
	writeJSON(w, http.StatusOK, project)
}
