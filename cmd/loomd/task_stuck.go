package main

import (
	"context"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/control"
)

// stuckOf asks serve once, read-only, which of the running tasks look stuck
// (FT129-02, control method task.stuck). nil when serve is not running or
// cannot answer: the line is a hint, never an error.
func stuckOf(tasks []providers.TaskMeta) map[string]providers.TaskStuck {
	var ids []string
	for _, t := range tasks {
		if t.Status == providers.TaskRunning && len(ids) < 64 {
			ids = append(ids, t.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var reply struct {
		Stuck map[string]providers.TaskStuck `json:"stuck"`
	}
	if err := control.Call(ctx, "task.stuck", map[string]any{"ids": ids}, &reply); err != nil {
		return nil
	}
	return reply.Stuck
}

// taskWithStuck is a task record with its stuck hint for --json.
type taskWithStuck struct {
	providers.TaskMeta
	Stuck *providers.TaskStuck `json:"stuck,omitempty"`
}

func withStuck(tasks []providers.TaskMeta) []taskWithStuck {
	stuck := stuckOf(tasks)
	out := make([]taskWithStuck, len(tasks))
	for i, t := range tasks {
		out[i].TaskMeta = t
		if s, ok := stuck[t.ID]; ok {
			out[i].Stuck = &s
		}
	}
	return out
}
