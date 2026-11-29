package phone

import (
	"net/http"
	"path/filepath"

	"loom/internal/mcpconfig"
	"loom/internal/paths"
	"loom/internal/toolsettings"
)

// Settings is the phone part of the Agent-tools settings, kept in Argo's
// private state directory (phone/settings.json).
type Settings struct {
	// AgentTools: managed Claude/Codex launches get `loomd phone mcp`
	// registered for that session only (「为 Agent 自动注册手机工具」).
	AgentTools bool `json:"agentTools"`
}

// Layout is the persisted phone directory.
type Layout struct {
	State string
}

func DefaultLayout() (Layout, error) {
	state, err := paths.StateDir()
	if err != nil {
		return Layout{}, err
	}
	return Layout{State: filepath.Join(state, "phone")}, nil
}

var settingsKind = toolsettings.NewKind("phone", "手机", "phone/settings.json")

func (l Layout) store() toolsettings.Store {
	return toolsettings.Store{Dir: l.State, Kind: settingsKind}
}

// Settings reads the settings; a missing file is the defaults.
func (l Layout) Settings() (Settings, error) {
	v, err := l.store().AgentTools()
	return Settings{AgentTools: v}, err
}

func (l Layout) SaveSettings(s Settings) error { return l.store().Save(s.AgentTools) }

const (
	// MCPServerName is the name managed Claude/Codex launches register the
	// server under; its tools appear as mcp__argo_phone__phone_tap etc.
	MCPServerName = "argo_phone"
)

// ServerConfig is the stdio server entry for a managed launch, or nil when
// the setting is off. The tools reach the phone plugged into the user's Mac
// through Argo's channel.
func ServerConfig(executable string, env map[string]string) (map[string]any, error) {
	l, err := DefaultLayout()
	if err != nil {
		return nil, err
	}
	s, err := l.Settings()
	if err != nil {
		return nil, err
	}
	if !s.AgentTools {
		return nil, nil
	}
	return mcpconfig.Server(executable, []string{"phone", "mcp"}, env), nil
}

// MCPEnv is what the MCP server needs from the Agent's environment: who is
// calling and where loomd's control socket / state are.
var MCPEnv = mcpconfig.Env

// CodexMCPTable is the inline TOML table of the server for Codex. The tool
// timeout covers the channel authorization wait and a slow install.
func CodexMCPTable(executable string) string {
	return mcpconfig.CodexTable(executable, []string{"phone", "mcp"})
}

func (s *Service) getSettings(w http.ResponseWriter, r *http.Request) {
	l, err := DefaultLayout()
	if err != nil {
		toolsettings.JSONError(w, err)
		return
	}
	l.store().Get(w)
}

func (s *Service) putSettings(w http.ResponseWriter, r *http.Request) {
	l, err := DefaultLayout()
	if err != nil {
		toolsettings.JSONError(w, err)
		return
	}
	l.store().Put(w, r)
}
