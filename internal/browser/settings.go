package browser

import (
	"encoding/json"
	"fmt"
	"net/http"

	"loom/internal/mcpconfig"
	"loom/internal/toolsettings"
)

// Settings is the browser part of Settings › 浏览器 that loomd enforces,
// kept in Argo's private state directory (browser/settings.json).
type Settings struct {
	// AgentTools: managed Claude/Codex launches get `loomd browser mcp`
	// registered for that session only (「为 Agent 自动注册浏览器工具」).
	AgentTools bool `json:"agentTools"`
	// AgentTabLimit is how many pages of its own an Agent may have open before
	// `open --new` reuses its least recently used one (「每个 Agent 最多标签数」);
	// 0 (not set) is DefaultTabLimit.
	AgentTabLimit int `json:"agentTabLimit,omitempty"`
}

var settingsKind = toolsettings.NewKind("browser", "浏览器", "browser/settings.json")

func (l Layout) store() toolsettings.Store {
	return toolsettings.Store{Dir: l.State, Kind: settingsKind}
}

// settingsFile is browser/settings.json: toolsettings' switch plus the limit.
type settingsFile struct {
	Version       int   `json:"version"`
	AgentTools    *bool `json:"agentTools"`
	AgentTabLimit *int  `json:"agentTabLimit,omitempty"`
}

// Settings reads the settings; a missing file is the defaults.
func (l Layout) Settings() (Settings, error) {
	v, err := l.store().AgentTools()
	return Settings{AgentTools: v, AgentTabLimit: l.AgentTabLimit()}, err
}

// AgentTabLimit is the saved limit; 0 when none is saved or the file cannot say
// (the default applies: the limit is never a reason to fail a command).
func (l Layout) AgentTabLimit() int {
	doc, err := settingsKind.Load(l.store().Path())
	if err != nil || doc.Data == nil {
		return 0
	}
	var f settingsFile
	if json.Unmarshal(doc.Data, &f) != nil || f.AgentTabLimit == nil || *f.AgentTabLimit < 1 || *f.AgentTabLimit > MaxTabLimit {
		return 0
	}
	return *f.AgentTabLimit
}

func (l Layout) SaveSettings(s Settings) error {
	f := settingsFile{Version: settingsKind.Current, AgentTools: &s.AgentTools}
	if s.AgentTabLimit > 0 {
		f.AgentTabLimit = &s.AgentTabLimit
	}
	return settingsKind.Write(l.store().Path(), f)
}

// settingsView is the settings answer: the values and the defaults a missing
// file reads.
func settingsView(s Settings) map[string]any {
	limit := s.AgentTabLimit
	if limit == 0 {
		limit = DefaultTabLimit
	}
	return map[string]any{"agentTools": s.AgentTools, "agentTabLimit": limit,
		"defaults": map[string]any{"agentTools": true, "agentTabLimit": DefaultTabLimit}}
}

func (h *Hub) getSettings(w http.ResponseWriter, r *http.Request) {
	s, err := h.layout.Settings()
	if err != nil {
		toolsettings.JSONError(w, err)
		return
	}
	toolsettings.JSON(w, settingsView(s))
}

// putSettings changes the fields the body names (at least one); the others keep
// their saved values.
func (h *Hub) putSettings(w http.ResponseWriter, r *http.Request) {
	var v struct {
		AgentTools    *bool `json:"agentTools"`
		AgentTabLimit *int  `json:"agentTabLimit"`
	}
	bad := func(msg string) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]any{"error": msg})
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&v); err != nil || (v.AgentTools == nil && v.AgentTabLimit == nil) {
		bad("需要 agentTools 或 agentTabLimit")
		return
	}
	if v.AgentTabLimit != nil && (*v.AgentTabLimit < 1 || *v.AgentTabLimit > MaxTabLimit) {
		bad(fmt.Sprintf("agentTabLimit 应为 1–%d 的整数", MaxTabLimit))
		return
	}
	s, err := h.layout.Settings()
	if err != nil {
		toolsettings.JSONError(w, err)
		return
	}
	if v.AgentTools != nil {
		s.AgentTools = *v.AgentTools
	}
	if v.AgentTabLimit != nil {
		s.AgentTabLimit = *v.AgentTabLimit
	}
	if err := h.layout.SaveSettings(s); err != nil {
		toolsettings.JSONError(w, err)
		return
	}
	toolsettings.JSON(w, settingsView(s))
}

// ServerConfig is the stdio server entry for a managed launch, or nil when
// the setting is off. Callers that register several Argo tool servers in one
// engine launch merge these entries.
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
	return mcpconfig.Server(executable, []string{"browser", "mcp"}, env), nil
}

// MCPEnv is what the MCP server needs from the Agent's environment: who is
// calling and where loomd's control socket is.
var MCPEnv = mcpconfig.Env

// CodexMCPTable is the inline TOML table of the server for Codex. The tool
// timeout covers the authorization wait and the longest wait command.
func CodexMCPTable(executable string) string {
	return mcpconfig.CodexTable(executable, []string{"browser", "mcp"})
}
