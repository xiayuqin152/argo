package server

import (
	"errors"
	"net/http"
	"strconv"

	"loom/internal/agent/providers"
	"loom/internal/ptyd"
)

// resourceIdentity is the process incarnation shown when the user confirmed.
// Resource actions use Argo ids for routing and pid/start only to detect a
// stale confirmation; neither is ever used to choose a process by name.
type resourceIdentity struct {
	present bool
	kind    string
	pid     int
	start   string
	run     string
	orphan  bool
}

func terminalResourceIdentity(r *http.Request) (resourceIdentity, error) {
	q := r.URL.Query()
	id := resourceIdentity{kind: q.Get("kind"), start: q.Get("start"), run: q.Get("run"), orphan: q.Get("orphan") == "1"}
	id.present = q.Has("kind") || q.Has("pid") || q.Has("start") || q.Has("run") || q.Has("orphan")
	if !id.present {
		return id, nil
	}
	pid, err := strconv.Atoi(q.Get("pid"))
	if err != nil || pid <= 0 || id.start == "" {
		return id, invalid("资源操作需要完整的进程身份")
	}
	id.pid = pid
	if id.kind != "terminal" && id.kind != "agent" || id.kind == "agent" && id.run == "" || id.orphan && id.kind != "terminal" {
		return id, invalid("资源操作对象类型无效")
	}
	if q.Get("orphan") != "" && q.Get("orphan") != "1" {
		return id, invalid("orphan 只能是 1")
	}
	return id, nil
}

func (s *Server) verifyTerminalResource(info ptyd.Info, id resourceIdentity) error {
	if !id.present {
		return nil
	}
	agent := agentOf(info)
	if !info.Alive || info.PID != id.pid || providers.ProcessStart(info.PID) != id.start ||
		id.kind == "agent" && (agent == nil || agent.Run != id.run) || id.kind == "terminal" && agent != nil {
		return errors.New("终端身份已变化，请刷新后重试")
	}
	if id.orphan {
		list, err := s.WS.List()
		if err != nil {
			return err
		}
		live := map[string]bool{}
		for _, w := range list {
			live[w.ID] = true
		}
		if !terminalOrphan(info, live) {
			return errors.New("终端已被工作区或窗口引用，不再属于孤儿终端")
		}
	}
	return nil
}

// stopTask is POST /api/tasks/{id}/stop {pid,start}. It is the web form of
// `loomd task stop`: the task id selects the record, and the resource
// snapshot's exact runner/CLI incarnation must still be current.
func (s *Server) stopTask(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PID   int    `json:"pid"`
		Start string `json:"start"`
	}
	if err := decodeStrict(r, 1<<14, &body); err != nil {
		fail(w, err)
		return
	}
	id := r.PathValue("id")
	t, err := providers.ReadTask(id)
	if err != nil {
		fail(w, err)
		return
	}
	matches := body.PID > 0 && body.Start != "" && t.Status == providers.TaskRunning &&
		(body.PID == t.RunnerPID && body.Start == t.RunnerStart || body.PID == t.PID && body.Start == t.ProcessStart) &&
		providers.ProcessStart(body.PID) == body.Start
	if !matches {
		writeError(w, http.StatusConflict, errors.New("后台任务身份已变化，请刷新后重试"))
		return
	}
	if err := providers.StopTask(id); err != nil {
		fail(w, err)
		return
	}
	if err := providers.DrainQueue(); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
