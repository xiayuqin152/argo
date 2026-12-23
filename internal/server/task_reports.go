package server

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

func isTaskReportComparison(method, path string) bool {
	u, err := url.ParseRequestURI(path)
	if err != nil || method != http.MethodGet {
		return false
	}
	parts := strings.Split(u.EscapedPath(), "/")
	return len(parts) == 7 && parts[1] == "api" && parts[2] == "agents" && parts[4] == "task-reports" && parts[6] == "previous"
}

// This read route needs only the verified caller's recorded workspace, just
// like agentViewTerminal. Avoid general workspace views, whose legacy config
// migrations and directory inspection are unrelated to comparing two reports.
func (s *Server) reportCallerWorkspace(run, terminal, taskRun string) (string, error) {
	ws := ""
	for _, id := range []string{taskRun, run} {
		if id == "" {
			continue
		}
		m, err := store.ManifestReadOnly(id)
		if err != nil {
			return "", err
		}
		if ws != "" && ws != m.WorkspaceID {
			return "", errors.New("workspace 与可信 caller 元数据不一致")
		}
		ws = m.WorkspaceID
	}
	if terminal != "" {
		if s.PTY == nil {
			return "", errors.New("terminal metadata 不可用")
		}
		t, err := s.PTY.Get(terminal)
		if err != nil {
			return "", err
		}
		t = s.resolveExternalTerminalReadOnly(t, ws)
		if (run != "" || taskRun != "") && ws != t.WS {
			return "", errors.New("workspace 与可信 caller 元数据不一致")
		}
		ws = t.WS
	}
	if ws == "" {
		return "", errors.New("caller 没有 workspace 绑定")
	}
	return ws, nil
}

func (s *Server) agentPreviousTaskReports(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	info, err := s.agentViewTerminal(run)
	if err != nil {
		agentFail(w, err)
		return
	}
	// The page's host is selected by the existing transport. Bind its explicit
	// workspace too, and keep CLI callers inside their authenticated run scope.
	if ws := r.URL.Query().Get("ws"); ws != "" && ws != info.WS {
		writeError(w, http.StatusForbidden, errors.New("请求工作区与当前 run 不一致"))
		return
	}
	caller := cliCallerFrom(r.Context())
	if caller.Agent && (caller.Run != run || caller.Workspace != info.WS) {
		writeError(w, http.StatusForbidden, errors.New("调用方只能对照自己 run 和工作区的任务汇报"))
		return
	}
	view, err := providers.ReadPreviousTaskReports(run, info.WS, r.PathValue("execution"))
	if err != nil {
		status := http.StatusForbidden
		var problem *providers.TaskReportProblem
		if errors.As(err, &problem) {
			switch problem.Code {
			case "invalid_id":
				status = http.StatusBadRequest
			case "not_found":
				status = http.StatusNotFound
			case "unreadable", "scope_unreadable", "workspace_unreadable":
				status = http.StatusUnprocessableEntity
			}
		}
		writeError(w, status, err)
		return
	}
	if err := r.Context().Err(); err != nil {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, view)
}
