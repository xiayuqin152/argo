package mcpconfig

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestClaudeAndCodexFromTheSameServerEntries(t *testing.T) {
	servers := map[string]map[string]any{
		"argo_phone":   Server("/opt/argo", []string{"phone", "mcp"}, map[string]string{"LOOM_RUN_ID": "r1"}),
		"argo_browser": Server("/opt/argo", []string{"browser", "mcp"}, nil),
	}
	args, err := ClaudeArgs(servers)
	if err != nil || len(args) != 2 || args[0] != "--mcp-config" {
		t.Fatalf("claude args: %v %v", args, err)
	}
	var cfg struct {
		MCPServers map[string]struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(args[1]), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.MCPServers["argo_phone"].Args[0] != "phone" || cfg.MCPServers["argo_phone"].Env["LOOM_RUN_ID"] != "r1" || cfg.MCPServers["argo_browser"].Args[0] != "browser" {
		t.Fatalf("claude config: %s", args[1])
	}
	codex := CodexArgs("/opt/argo", servers)
	if len(codex) != 4 || codex[0] != "-c" || !strings.HasPrefix(codex[1], "mcp_servers.argo_browser=") || !strings.HasPrefix(codex[3], "mcp_servers.argo_phone=") {
		t.Fatalf("codex args: %v", codex)
	}
	if table := CodexTable("/opt/argo", []string{"phone", "mcp"}); table != strings.TrimPrefix(codex[3], "mcp_servers.argo_phone=") {
		t.Fatalf("table drifted: %q", table)
	}
}

func TestEmptyServersAddNothing(t *testing.T) {
	if args, err := ClaudeArgs(nil); err != nil || args != nil {
		t.Fatalf("claude: %v %v", args, err)
	}
	if args := CodexArgs("/opt/argo", nil); args != nil {
		t.Fatalf("codex: %v", args)
	}
}
