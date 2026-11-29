package providers

import (
	"fmt"
	"sync"
	"time"

	"loom/internal/agent/state"
)

// FT129-02: `loomd task status/list/wait` show the page's 卡住检测 for a
// running worker (state.Stuckness on the task's own transcript), so a lead
// polling the CLI sees a worker that keeps failing the same test. serve keeps
// one TaskAgents and answers the control method task.stuck from it; it only
// reads.

// TaskStuck is a suspected stuck task: reason loop (the same action keeps
// failing), tool (a call open too long) or silent (no output).
type TaskStuck struct {
	Reason   string    `json:"reason"`
	Since    time.Time `json:"since"`
	Seconds  int       `json:"seconds"`
	Action   string    `json:"action,omitempty"`   // loop: what keeps failing
	Failures int       `json:"failures,omitempty"` // loop: how often
	Tool     string    `json:"tool,omitempty"`     // tool: the open call
}

// Line is the CLI's one line.
func (s TaskStuck) Line() string {
	since := s.Since.Local().Format("15:04")
	took := (time.Duration(s.Seconds) * time.Second).Round(time.Second)
	switch s.Reason {
	case "loop":
		return fmt.Sprintf("疑似原地打转：%s 失败 %d 次（自 %s 起）", s.Action, s.Failures, since)
	case "tool":
		return fmt.Sprintf("疑似卡住：%s 已运行 %s（自 %s 起）", s.Tool, took, since)
	}
	return fmt.Sprintf("疑似卡住：%s 没有输出（自 %s 起）", took, since)
}

// TaskAgents keeps parsed task transcripts between queries; each read
// continues where the last one stopped. An ended task is dropped.
type TaskAgents struct {
	mu    sync.Mutex
	known map[string]*taskMember
}

// Stuck reports whether a running task looks stuck now; nil when it does
// not, or when it is not running. Now is taken after the read: a Codex
// event carries no time and is stamped when it is parsed.
func (x *TaskAgents) Stuck(id string) (*TaskStuck, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.known == nil || len(x.known) > 256 { // tasks that were never asked about again
		x.known = map[string]*taskMember{}
	}
	t := x.known[id]
	if t == nil {
		t = &taskMember{readOnly: true}
	}
	if err := t.refresh(id, ""); err != nil {
		delete(x.known, id)
		return nil, err
	}
	if t.meta.Ended() || t.meta.Status != TaskRunning {
		delete(x.known, id)
		return nil, nil
	}
	x.known[id] = t
	s := state.Stuckness(t.agent, time.Now())
	if !s.Suspected {
		return nil, nil
	}
	out := &TaskStuck{Reason: s.Reason, Since: s.Since, Seconds: s.Seconds, Action: s.Action, Failures: s.Failures}
	if s.Busy != nil {
		out.Tool = firstNonEmpty(s.Busy.Activity, s.Busy.Tool)
	}
	return out, nil
}
