package review

import (
	"context"
	"strings"
)

// CreateAgentNote is the in-process entry point for automated local findings.
// It shares the scope, path, line-anchor and event path of manual notes; it
// never calls an MR backend or publishes anything outside Loom.
func (s *Service) CreateAgentNote(ctx context.Context, wsID, repo string, in NewNote, taskID, cli string) (Note, error) {
	if strings.TrimSpace(taskID) == "" {
		return Note{}, invalid("缺少 reviewer task ID")
	}
	if in.MR != "" || in.MRHead != "" {
		return Note{}, invalid("自动审阅仅允许本地评论")
	}
	ws, err := s.WS.Get(wsID)
	if err != nil {
		return Note{}, err
	}
	top, err := repoIn(ws, repo)
	if err != nil {
		return Note{}, err
	}
	return s.createNote(ctx, ws, top, in, AgentAuthor(taskID), cli)
}
