package model

import (
	"slices"
	"time"
)

// An agent's plan is the step list it keeps for itself: Claude's TodoWrite and
// TaskCreate/TaskUpdate, Codex's update_plan. Providers collect the steps from
// the native records; NewPlan is the one place that bounds and counts them.

const (
	PlanPending = "pending"
	PlanActive  = "in_progress"
	PlanDone    = "done"
)

const (
	// MaxPlanItems bounds the steps a snapshot carries; Total and Done still
	// count every step the agent wrote.
	MaxPlanItems = 50
	// MaxPlanText bounds one step's text, in characters.
	MaxPlanText = 200
)

type PlanItem struct {
	Text   string `json:"text"`
	Status string `json:"status"` // PlanPending, PlanActive or PlanDone
}

type Plan struct {
	Items   []PlanItem `json:"items"`
	Done    int        `json:"done"`
	Total   int        `json:"total"`
	Updated time.Time  `json:"updated"`
}

// NewPlan builds the plan of the steps written at at. Step text is one clean
// line; a step left without text is dropped. It returns nil for no steps.
func NewPlan(steps []PlanItem, at time.Time) *Plan {
	p := &Plan{Updated: at}
	for _, s := range steps {
		text := Clip(OneLine(s.Text), MaxPlanText)
		if text == "" {
			continue
		}
		p.Total++
		if s.Status == PlanDone {
			p.Done++
		}
		if len(p.Items) < MaxPlanItems {
			p.Items = append(p.Items, PlanItem{Text: text, Status: s.Status})
		}
	}
	if p.Total == 0 {
		return nil
	}
	return p
}

func (p *Plan) clone() *Plan {
	if p == nil {
		return nil
	}
	c := *p
	c.Items = slices.Clone(p.Items)
	return &c
}
