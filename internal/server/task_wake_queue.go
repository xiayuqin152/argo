package server

import (
	"bytes"
	"context"
	"encoding/json"

	"loom/internal/agent/providers"
	"loom/internal/control"
)

// RegisterTaskWakeQueueControl adds task.wake-queue to the control socket so
// restricted/team-scoped Agents and background tasks can request a clean host
// queue waker for their own in-scope time-held queued tasks without inheriting
// caller environment variables or restricted PID ancestry, and verified
// finishing/check-waiting task runners (`task _run` / `task _check`) can wake
// the daemon's clean global queue waker/drainer for slot-waiting and unrelated
// queued tasks.
func (s *Server) RegisterTaskWakeQueueControl(c *control.Server) {
	c.Handle("task.wake-queue", s.handleTaskWakeQueueControl)
}

func (s *Server) handleTaskWakeQueueControl(ctx context.Context, req control.Request) (any, error) {
	trimmed := bytes.TrimSpace(req.Params)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &obj); err != nil || len(obj) > 0 {
			return nil, &control.Error{Msg: "参数无效：task.wake-queue 不接受请求参数", Code: control.CodeUsage}
		}
	}
	isAgent := req.Agent || req.Run != "" || req.TaskRun != "" || req.Task != ""
	if !isAgent && req.Terminal == "" && req.Task == "" && req.Peer > 0 {
		if ext := s.externalPeer(req.Peer); ext != nil {
			isAgent = true
		} else if _, ok := providers.PeerDescendsFromAgentCLI(req.Peer); ok {
			isAgent = true
		}
	}
	woken, err := providers.WakeQueueForPeer(req.Task, req.TaskRun, req.Run, isAgent, s.wakeQueueExecutable)
	if err != nil {
		return nil, &control.Error{Msg: err.Error(), Code: control.CodeFailed}
	}
	return map[string]any{"woken": woken}, nil
}
