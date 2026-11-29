// Package uimcp serves `loomd ui open|diff|preview` as session-scoped MCP
// tools (`loomd ui mcp`, FT169-01), so an ordinary Agent can show the user a
// file, its changes or a report in Argo, as the lead already can through its
// prompt. Each tool is the same control method the CLI calls, so serve's
// caller check (control gate) and path rules apply unchanged; notify and
// terminal new are deliberately not tools.
package uimcp

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"path/filepath"

	"loom/internal/control"
	"loom/internal/mcp"
	"loom/internal/mcpconfig"
	"loom/internal/paths"
	"loom/internal/toolsettings"
	"loom/internal/uibus"
)

// MCPServerName is the name managed launches register the server under; its
// tools appear as mcp__argo_ui__ui_open etc.
const MCPServerName = "argo_ui"

var settingsKind = toolsettings.NewKind("ui", "界面工具", "ui/settings.json")

func store() (toolsettings.Store, error) {
	state, err := paths.StateDir()
	if err != nil {
		return toolsettings.Store{}, err
	}
	return toolsettings.Store{Dir: filepath.Join(state, "ui"), Kind: settingsKind}, nil
}

// AgentTools is the switch 「为 Agent 自动注册界面工具」 (default on).
func AgentTools() (bool, error) {
	s, err := store()
	if err != nil {
		return false, err
	}
	return s.AgentTools()
}

// SaveAgentTools sets the switch.
func SaveAgentTools(on bool) error {
	s, err := store()
	if err != nil {
		return err
	}
	return s.Save(on)
}

// SettingsFile is the switch's file (「导出配置…」 backs it up before an import).
func SettingsFile() (string, error) {
	s, err := store()
	if err != nil {
		return "", err
	}
	return s.Path(), nil
}

// GetSettings / PutSettings answer GET / PUT /api/ui/settings.
func GetSettings(w http.ResponseWriter, r *http.Request) {
	s, err := store()
	if err != nil {
		toolsettings.JSONError(w, err)
		return
	}
	s.Get(w)
}

func PutSettings(w http.ResponseWriter, r *http.Request) {
	s, err := store()
	if err != nil {
		toolsettings.JSONError(w, err)
		return
	}
	s.Put(w, r)
}

// ServerConfig is the stdio server entry for a managed launch, or nil when
// the setting is off.
func ServerConfig(executable string, env map[string]string) (map[string]any, error) {
	on, err := AgentTools()
	if err != nil || !on {
		return nil, err
	}
	return mcpconfig.Server(executable, []string{"ui", "mcp"}, env), nil
}

// CodexMCPTable is the inline TOML table of the server for Codex.
func CodexMCPTable(executable string) string {
	return mcpconfig.CodexTable(executable, []string{"ui", "mcp"})
}

// MCP is the stdio server.
type MCP struct {
	// Call sends one ui.* control request (control.Call in production).
	Call    func(ctx context.Context, method string, params any) (uibus.Result, error)
	Version string
	// Dir resolves relative paths (the Agent's directory).
	Dir string
	// Connected runs once the Agent's MCP client has initialized.
	Connected func()
}

const instructions = "在用户的 Argo 窗口里给用户看东西：ui_open 在右侧 VS Code 打开文件并跳到行，ui_diff 打开一个文件的改动对比，ui_preview 预览一份产物（html、图片、pdf、csv 等）。" +
	"只在用户要看某个文件、某处改动或某份报告时调用，不要每改一个文件就打开。不会抢用户的键盘焦点。" +
	"Argo 窗口没连上时返回错误，照常用文字回答即可。"

const when = "只在用户要看时调用，不要每改一个文件就打开。"

func pathProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

// Tools is the tools/list answer.
func Tools() []map[string]any {
	tool := func(name, desc string, props map[string]any) map[string]any {
		return map[string]any{"name": name, "description": desc + when,
			"inputSchema": map[string]any{"type": "object", "properties": props, "required": []string{"path"}, "additionalProperties": false}}
	}
	return []map[string]any{
		tool("ui_open", "在用户 Argo 窗口右侧的 VS Code 里打开文件，可跳到行列。", map[string]any{
			"path":   pathProp("文件路径；相对路径按你的工作目录"),
			"line":   map[string]any{"type": "integer", "minimum": 1, "description": "行号（从 1 开始）"},
			"column": map[string]any{"type": "integer", "minimum": 1, "description": "列号（从 1 开始）"},
		}),
		tool("ui_diff", "在用户的 Argo 窗口里打开一个文件的改动对比（HEAD ↔ 工作区）。", map[string]any{"path": pathProp("文件路径；相对路径按你的工作目录")}),
		tool("ui_preview", "在用户的 Argo 窗口里预览一份产物（html、图片、pdf、csv 等），用户可以拖到 Finder。", map[string]any{"path": pathProp("文件路径；相对路径按你的工作目录")}),
	}
}

func (m *MCP) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	s := &mcp.Server{Name: "argo-ui", Version: m.Version, Instructions: instructions, Tools: Tools, Call: m.call, OnInitialize: m.Connected}
	return s.Serve(ctx, r, w)
}

func (m *MCP) call(ctx context.Context, name string, args map[string]any) map[string]any {
	path, _ := args["path"].(string)
	if path == "" {
		return mcp.TextResult("参数错误：缺少 path", true)
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(m.Dir, path)
	}
	var method string
	var params any
	switch name {
	case "ui_open":
		line, err := position(args, "line")
		if err != nil {
			return mcp.TextResult("参数错误："+err.Error(), true)
		}
		col, err := position(args, "column")
		if err != nil {
			return mcp.TextResult("参数错误："+err.Error(), true)
		}
		method, params = "ui.open", uibus.OpenParams{Path: path, Line: line, Column: col}
	case "ui_diff", "ui_preview":
		method, params = "ui."+name[len("ui_"):], uibus.DiffParams{Path: path}
	default:
		return mcp.TextResult("没有这个工具："+name, true)
	}
	res, err := m.Call(ctx, method, params)
	switch {
	case err == nil:
		return mcp.TextResult(fmt.Sprintf("已在 Argo 中执行 %s：%s", res.Op, res.Path), false)
	case control.ExitCode(err) == control.CodeDisconnected:
		return mcp.TextResult("Argo 窗口当前没有连上："+err.Error(), true)
	case control.ExitCode(err) == control.CodeUsage:
		return mcp.TextResult("参数错误："+err.Error(), true)
	}
	return mcp.TextResult(err.Error(), true)
}

// position is an optional positive whole number argument (0 when absent).
func position(args map[string]any, key string) (int, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return 0, nil
	}
	f, ok := v.(float64)
	if !ok || f < 1 || f != math.Trunc(f) || f > math.MaxInt32 {
		return 0, fmt.Errorf("%s 必须是正整数", key)
	}
	return int(f), nil
}
