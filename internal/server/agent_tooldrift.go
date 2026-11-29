package server

// 「当前有 N 个 Agent 是按旧设置启动的」 (FT52-02): the Argo tool switches
// (browser, phone) reach only Agents started after a change. This lists the
// running Claude/Codex Agents whose launch registered a tool differently from
// what its switch says now, from the launch record each start writes
// (kit.json, FT68-02). The page offers 「重启并接原会话」 (FT13-02) for each;
// nothing is restarted here.
//
//	GET /api/agents/tool-drift → {switches: {name: on}, agents: [driftAgent]}

import (
	"net/http"
	"sort"

	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
)

type toolDrift struct {
	Switches map[string]bool `json:"switches"`
	Agents   []driftAgent    `json:"agents"`
}

// driftAgent is one running Agent started under other tool switches. Tools
// lists each tool whose registration differs from its switch now, with what
// the launch did. NoRecord: the launch wrote no record (a loomd before
// FT68-02 started it), so which tools it has is not known; Error: the record
// could not be read.
type driftAgent struct {
	Run      string        `json:"run"`
	WS       string        `json:"ws"`
	WSName   string        `json:"wsName,omitempty"`
	Terminal string        `json:"terminal"`
	Title    string        `json:"title"`
	Profile  string        `json:"profile"`
	Engine   string        `json:"engine"`
	State    state.State   `json:"state"`
	Tools    []driftedTool `json:"tools,omitempty"`
	NoRecord bool          `json:"noRecord,omitempty"`
	Error    string        `json:"error,omitempty"`
}

type driftedTool struct {
	Name       string `json:"name"`
	Registered bool   `json:"registered"` // what the launch did; the switch is now the opposite
}

func (s *Server) agentToolDrift(w http.ResponseWriter, r *http.Request) {
	out, err := s.toolDrift()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) toolDrift() (toolDrift, error) {
	on, err := providers.ToolSwitches()
	if err != nil {
		return toolDrift{}, err
	}
	terms, err := s.agentTerminals()
	if err != nil {
		return toolDrift{}, err
	}
	out := toolDrift{Switches: on, Agents: []driftAgent{}}
	for run, info := range terms {
		if !info.Alive {
			continue
		}
		m, err := store.Manifest(run)
		if err != nil || m.Profile.Engine != "claude" && m.Profile.Engine != "codex" {
			continue // other CLIs never get Argo tools
		}
		a := driftAgent{Run: run, WS: info.WS, Terminal: info.ID, Profile: m.Profile.Name, Engine: m.Profile.Engine}
		k, ok, err := store.ReadKit(m)
		switch {
		case err != nil:
			a.Error = err.Error()
		case !ok:
			a.NoRecord = true
		default:
			for _, t := range k.Tools {
				if now, known := on[t.Name]; known && now != t.Registered {
					a.Tools = append(a.Tools, driftedTool{Name: t.Name, Registered: t.Registered})
				}
			}
			if len(a.Tools) == 0 {
				continue
			}
		}
		if v, err := s.agents.team(run, info.ID); err == nil {
			a.Title, a.State = v.Title, v.State
		}
		if a.Title == "" {
			a.Title = info.Title
		}
		if s.WS != nil {
			if ws, err := s.WS.Get(info.WS); err == nil {
				a.WSName = ws.Name
			}
		}
		out.Agents = append(out.Agents, a)
	}
	sort.Slice(out.Agents, func(i, j int) bool { return out.Agents[i].Run < out.Agents[j].Run })
	return out, nil
}
