package server

import (
	"errors"
	"net/http"
	"os"

	"loom/internal/agent/providers"
	"loom/internal/redact"
)

// commandsView is GET /api/agents/{run}/commands (FT40-01/02): the instance
// commands the lead ran, read from its transcript when the list is opened.
// Credentials are masked here, before any text leaves loomd: in the
// command, the whole Bash line and the output (redact rules; 0 of 3369 local
// --command values matched them, which is why masking is the safe default,
// not a cost).
type commandsView struct {
	// Supported is false for engines whose transcript is not read (Codex's
	// rollout shape for these calls was not checked).
	Supported bool                        `json:"supported"`
	Commands  []providers.InstanceCommand `json:"commands"`
	// Masked counts calls with at least one masked value.
	Masked int `json:"masked"`
	// Omitted counts the oldest outputs left out over maxCommandsOutput.
	Omitted int `json:"omitted"`
	// Warning names transcript records that could not be read (skipped).
	Warning string `json:"warning,omitempty"`
}

// maxCommandsOutput bounds the outputs in one response: about 20 times the
// largest session measured (382 KB of results).
var maxCommandsOutput = 8 << 20

func (h *agentHub) commands(run string) (commandsView, error) {
	e, err := h.load(run)
	if err != nil {
		return commandsView{}, err
	}
	engine, source := e.manifest.Profile.Engine, ""
	if len(e.snap.Agents) > 0 {
		source = e.snap.Agents[0].Source
	}
	e.mu.Unlock()
	v := commandsView{Commands: []providers.InstanceCommand{}}
	if engine != "claude" {
		return v, nil
	}
	v.Supported = true
	if source == "" {
		return v, nil
	}
	list, warning, err := providers.ClaudeInstanceCommands(source) // read without the run's lock
	if errors.Is(err, os.ErrNotExist) {                            // no first message yet
		return v, nil
	}
	if err != nil {
		return commandsView{}, err
	}
	v.Warning = warning
	cmds := make([]*providers.InstanceCommand, len(list))
	for i := range list {
		cmds[i] = &list[i]
	}
	v.Masked, v.Omitted = maskCommands(cmds)
	v.Commands = list
	return v, nil
}

// maskCommands masks credentials in every text of cmds (oldest first) and
// leaves the oldest outputs out over maxCommandsOutput.
func maskCommands(cmds []*providers.InstanceCommand) (masked, omitted int) {
	total := 0
	for i := len(cmds) - 1; i >= 0; i-- {
		c := cmds[i]
		for _, s := range []*string{&c.Bash, &c.Command, &c.Message, &c.Output, &c.Raw} {
			m := redact.Text(*s)
			c.Masked = c.Masked || m != *s
			*s = m
		}
		if c.Masked {
			masked++
		}
		total += len(c.Output) + len(c.Raw)
		if total > maxCommandsOutput {
			c.Output, c.Raw, c.Omitted = "", "", true
			omitted++
		}
	}
	return masked, omitted
}

func (s *Server) agentCommands(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if _, err := s.agentViewTerminal(run); err != nil {
		agentFail(w, err)
		return
	}
	v, err := s.agents.commands(run)
	if err != nil {
		agentFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}
