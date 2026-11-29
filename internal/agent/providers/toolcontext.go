package providers

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"loom/internal/agent/model"
)

func argoToolContext(tools []model.KitTool) string {
	var names []string
	for _, tool := range tools {
		if tool.Registered {
			names = append(names, tool.Name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	return "当前会话运行在 Argo，已注册本会话的工具服务器：" + strings.Join(names, "、") + "。操作当前 Argo 时，使用已注册的 argo_* MCP 工具与 Argo 命令。主机、端口与会话以 Argo 返回的状态为准；工具不可用时报告具体原因。"
}

// Codex has one developer_instructions value. Read the selected native
// profile and command overrides, then append Argo context in this process's
// argv. The user's config file and existing instruction text are preserved.
func appendCodexInstructions(args []string, home, note string) ([]string, error) {
	if note == "" {
		return args, nil
	}
	var config map[string]any
	raw, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if len(raw) > 0 {
		if err := toml.Unmarshal(raw, &config); err != nil {
			return nil, fmt.Errorf("读取 Codex 启动指令配置失败：%w", err)
		}
	}
	profile, _ := config["profile"].(string)
	var overrides []map[string]any
	for i, arg := range args {
		switch {
		case (arg == "-p" || arg == "--profile") && i+1 < len(args):
			profile = args[i+1]
		case strings.HasPrefix(arg, "--profile="):
			profile = strings.TrimPrefix(arg, "--profile=")
		}
		value := ""
		if (arg == "-c" || arg == "--config") && i+1 < len(args) {
			value = args[i+1]
		} else if strings.HasPrefix(arg, "--config=") {
			value = strings.TrimPrefix(arg, "--config=")
		}
		if value == "" {
			continue
		}
		var override map[string]any
		if err := toml.Unmarshal([]byte(value), &override); err != nil {
			continue
		} // the CLI owns unrelated override validation
		if p, ok := override["profile"].(string); ok {
			profile = p
		}
		overrides = append(overrides, override)
	}
	user, _ := config["developer_instructions"].(string)
	profileInstructions := func(cfg map[string]any) (string, bool) {
		profiles, _ := cfg["profiles"].(map[string]any)
		selected, _ := profiles[profile].(map[string]any)
		text, ok := selected["developer_instructions"].(string)
		return text, ok
	}
	if value, ok := profileInstructions(config); ok {
		user = value
	}
	for _, override := range overrides {
		if value, ok := profileInstructions(override); ok {
			user = value
		}
		if value, ok := override["developer_instructions"].(string); ok {
			user = value
		}
	}
	return append(args, "-c", "developer_instructions="+tomlString(joinPrompts(user, note))), nil
}
