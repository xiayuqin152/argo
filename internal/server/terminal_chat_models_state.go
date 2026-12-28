package server

import "net/http"

// agentModelStateView is the small projection the Chat model picker and its
// idle wait need from a managed run. It keeps teamView's field names so the
// page's existing launch/session provenance checks stay unchanged, while
// omitting process (whose messages can carry multi-megabyte embedded images)
// and every other transcript payload.
type agentModelStateView struct {
	Run            string          `json:"run"`
	Terminal       string          `json:"terminal"`
	ID             string          `json:"id,omitempty"`
	Engine         string          `json:"engine"`
	Profile        string          `json:"profile,omitempty"`
	State          string          `json:"state"`
	Usage          agentModelUsage `json:"usage"`
	ModelSelection string          `json:"modelSelection,omitempty"`
	DefaultModel   string          `json:"defaultModel,omitempty"`
	Effort         string          `json:"effort,omitempty"`
}

type agentModelUsage struct {
	Model string `json:"model,omitempty"`
}

// agentModelState handles GET /api/agents/{run}/model-state: the same fresh
// view-backed state and model provenance as GET /api/agents/{run} without its
// process/images payload. Strictly read-only; model switches and restarts
// still verify identity, session and idle state on the server.
func (s *Server) agentModelState(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	run := r.PathValue("run")
	info, err := s.agentViewTerminalContext(ctx, run)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		agentFail(w, err)
		return
	}
	v, _, err := s.agents.teamWithInfoContext(ctx, run, info.ID, nil, 0, false)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		agentFail(w, err)
		return
	}
	writeConditionalJSON(w, r, agentModelStateOf(v))
}

func agentModelStateOf(v teamView) agentModelStateView {
	return agentModelStateView{
		Run:            v.Run,
		Terminal:       v.Terminal,
		ID:             v.ID,
		Engine:         v.Engine,
		Profile:        v.Profile,
		State:          string(v.State),
		Usage:          agentModelUsage{Model: v.Usage.Model},
		ModelSelection: v.ModelSelection,
		DefaultModel:   v.DefaultModel,
		Effort:         v.Effort,
	}
}
