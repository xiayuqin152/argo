package providers

import (
	"time"

	"loom/internal/agent/model"
)

// Plans come from the agent's own native tool calls (see model.NewPlan):
//
//   - Claude TodoWrite {todos:[{content, status, activeForm}]}: each call holds
//     the whole list. status is pending, in_progress or completed. The format
//     is the tool description inside Claude Code 2.1.289; no local transcript
//     contains a TodoWrite call to compare it with.
//   - Claude TaskCreate {subject, description, activeForm} and TaskUpdate
//     {taskId, status, subject, …}: incremental. TaskCreate's id arrives in its
//     result (toolUseResult.task.id), and TaskUpdate takes effect when its
//     result reports success. status adds "deleted" (checked against
//     testdata/claude-tasks.jsonl and the task files Claude Code keeps).
//   - Codex update_plan {explanation?, plan:[{step, status}]}: each call holds
//     the whole list (checked against 145 local rollouts).
//
// Only the records already being read are looked at: no transcript is read
// again for a plan.

// planStep is a plan item with the native task id TaskUpdate addresses it by;
// steps from TodoWrite and update_plan have none.
type planStep struct {
	id string
	model.PlanItem
}

// claudePlan is the plan state of one Claude transcript.
type claudePlan struct {
	steps   []planStep
	creates map[string]object // TaskCreate calls waiting for the id in their result
	updates map[string]object // TaskUpdate calls waiting for their result
}

func claudePlanStatus(s string) (string, bool) {
	switch s {
	case "pending":
		return model.PlanPending, true
	case "in_progress":
		return model.PlanActive, true
	case "completed":
		return model.PlanDone, true
	}
	return "", false
}

// claudePlanOwner reports whether a record belongs to the plan of agent. A subagent's
// own transcript is its own plan; a record of a subagent that reached the main
// transcript or stream (isSidechain, parent_tool_use_id) is not the main
// agent's.
func claudePlanOwner(agent *model.Agent, o object) bool {
	if agent.ParentID != "" {
		return true
	}
	side, _ := o["isSidechain"].(bool)
	return !side && str(o["parent_tool_use_id"]) == ""
}

// call records a plan tool call of the record at at.
func (p *claudePlan) call(agent *model.Agent, name, callID string, in object, at time.Time) {
	switch name {
	case "TodoWrite":
		todos, ok := in["todos"].([]any)
		if !ok {
			return
		}
		steps := make([]planStep, 0, len(todos))
		for _, t := range todos {
			todo := obj(t)
			status, ok := claudePlanStatus(str(todo["status"]))
			if !ok {
				return
			}
			steps = append(steps, planStep{PlanItem: model.PlanItem{Text: firstNonEmpty(str(todo["content"]), str(todo["activeForm"])), Status: status}})
		}
		p.steps = steps
		p.publish(agent, at)
	case "TaskCreate":
		if p.creates == nil {
			p.creates = map[string]object{}
		}
		p.creates[callID] = in
	case "TaskUpdate":
		if p.updates == nil {
			p.updates = map[string]object{}
		}
		p.updates[callID] = in
	}
}

// result applies the plan tool call callID once its result is in.
func (p *claudePlan) result(agent *model.Agent, callID string, failed bool, result object, at time.Time) {
	success, _ := result["success"].(bool)
	p.resultFields(agent, callID, failed, str(nested(result, "task", "id")), success, at)
}

func (p *claudePlan) resultFields(agent *model.Agent, callID string, failed bool, taskID string, success bool, at time.Time) {
	if in, ok := p.creates[callID]; ok {
		delete(p.creates, callID)
		if taskID != "" && !failed {
			p.steps = append(p.steps, planStep{id: taskID, PlanItem: model.PlanItem{Text: str(in["subject"]), Status: model.PlanPending}})
			p.publish(agent, at)
		}
	}
	in, ok := p.updates[callID]
	if !ok {
		return
	}
	delete(p.updates, callID)
	if failed || !success {
		return
	}
	id := str(in["taskId"])
	for i := range p.steps {
		if id == "" || p.steps[i].id != id {
			continue
		}
		if str(in["status"]) == "deleted" {
			p.steps = append(p.steps[:i:i], p.steps[i+1:]...)
		} else {
			if subject := str(in["subject"]); subject != "" {
				p.steps[i].Text = subject
			}
			if status, ok := claudePlanStatus(str(in["status"])); ok {
				p.steps[i].Status = status
			}
		}
		p.publish(agent, at)
		return
	}
}

func (p *claudePlan) publish(agent *model.Agent, at time.Time) {
	items := make([]model.PlanItem, len(p.steps))
	for i, s := range p.steps {
		items[i] = s.PlanItem
	}
	agent.Plan = model.NewPlan(items, at)
}

// codexPlan reads update_plan arguments; ok is false for a call that does not
// carry a plan this parser understands, which leaves the earlier plan alone.
func codexPlan(in object) (plan []model.PlanItem, ok bool) {
	steps, ok := in["plan"].([]any)
	if !ok {
		return nil, false
	}
	for _, s := range steps {
		step := obj(s)
		status, ok := claudePlanStatus(str(step["status"]))
		if !ok {
			return nil, false
		}
		plan = append(plan, model.PlanItem{Text: str(step["step"]), Status: status})
	}
	return plan, true
}
