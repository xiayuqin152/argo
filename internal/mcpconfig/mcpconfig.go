// Package mcpconfig builds the session-scoped MCP registration Argo adds to
// managed Claude/Codex launches, and the same text `--print-config` prints.
// Browser and phone tools share these constructors so the two paths cannot
// drift.
package mcpconfig

import (
	"encoding/json"
	"sort"
)

// Env is what every loomd tool server needs from the Agent's environment:
// who is calling, the session, and Argo's state directory.
var Env = []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "XDG_STATE_HOME"}

// Server is one stdio MCP server entry for a Claude `--mcp-config`.
func Server(executable string, args []string, env map[string]string) map[string]any {
	server := map[string]any{"type": "stdio", "command": executable, "args": args}
	if len(env) > 0 {
		server["env"] = env
	}
	return server
}

// ClaudeJSON is the single `--mcp-config` value for the given servers.
func ClaudeJSON(servers map[string]map[string]any) (string, error) {
	b, err := json.Marshal(map[string]any{"mcpServers": servers})
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// ClaudeArgs is what a managed Claude launch adds.
func ClaudeArgs(servers map[string]map[string]any) ([]string, error) {
	if len(servers) == 0 {
		return nil, nil
	}
	s, err := ClaudeJSON(servers)
	if err != nil {
		return nil, err
	}
	return []string{"--mcp-config", s}, nil
}

// CodexArgs is one `-c mcp_servers.<name>=…` per server, in a stable order.
func CodexArgs(executable string, servers map[string]map[string]any) []string {
	names := make([]string, 0, len(servers))
	for name := range servers {
		names = append(names, name)
	}
	sort.Strings(names)
	var args []string
	for _, name := range names {
		words, _ := servers[name]["args"].([]string)
		args = append(args, "-c", "mcp_servers."+name+"="+CodexTable(executable, words))
	}
	return args
}

// CodexTable is the inline TOML table of one server for Codex. JSON strings
// and arrays of strings are valid TOML; the tool timeout covers the Mac
// authorization wait and a slow install.
func CodexTable(executable string, args []string) string {
	command, _ := json.Marshal(executable)
	words, _ := json.Marshal(args)
	vars, _ := json.Marshal(Env)
	return "{command=" + string(command) + ",args=" + string(words) + ",env_vars=" + string(vars) + ",tool_timeout_sec=720}"
}
