package providers

import (
	"fmt"
	"time"

	"loom/internal/agent/model"
)

// SessionChanges are the files a native session's main transcript changed,
// latest first, read from the record alone: no run, no binding, nothing
// written (FT177-01 references a history session this way).
func SessionChanges(engine, id, transcript string) ([]model.Change, error) {
	switch engine {
	case "claude":
		a := model.Agent{ID: id, Status: model.Unknown}
		s := model.Snapshot{Agents: []model.Agent{a}}
		err := newClaudeFile(transcript).parse(&a, &s, map[string]string{}, time.Time{})
		return a.Changes, err
	case "codex":
		c := newCodexCollector(model.Agent{ID: id, Status: model.Unknown, Source: transcript})
		if err := c.parse(transcript, id); err != nil {
			return nil, err
		}
		return c.agents[id].Changes, nil
	}
	return nil, fmt.Errorf("不支持的 CLI：%s", engine)
}
