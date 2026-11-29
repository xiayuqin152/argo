package mac

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"sort"
	"strings"
	"unicode/utf8"

	"loom/internal/mcp"
)

// MCP is a stdio Model Context Protocol server (newline-delimited
// JSON-RPC 2.0) exposing the same ops as tools, so Codex and Claude can use
// the Mac without the CLI. Tool names are "mac_" + op with dots as
// underscores (mac_fs_read). fs_read and fs_write take and return whole
// files (text, or base64 with encoding:"base64") and do the chunking.
type MCP struct {
	Call    CallFunc
	Version string
}

// Serve answers requests from r on w until r ends.
func (m *MCP) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	s := &mcp.Server{
		Name:         "loom-mac",
		Version:      m.Version,
		Instructions: "操作用户的 Mac（需在 Argo 开启 Mac 能力）。电脑操作只在后台执行，不使用全局鼠标键盘输入，也不通过剪贴板粘贴；用户正在输入或使用目标 App 时暂停。先 windows/tree 拿准确窗口和 ref，再 press/setvalue；App 已运行就直接查看，不要反复 open。后台做不了请用户操作，不要升级前台或自动重试。截图默认长边 1280，按 scale 把截图像素换成窗口内的点；先看动作返回的 execution/feedback，未验证的投递按需 tree 或截单窗口确认。",
		Tools:        Tools,
		Call:         m.callTool,
	}
	return s.Serve(ctx, r, w)
}

func toolName(op string) string { return "mac_" + strings.ReplaceAll(op, ".", "_") }

// Tools is the tools/list answer.
func Tools() []map[string]any {
	var tools []map[string]any
	for _, op := range OpNames() {
		if op == "run" {
			continue
		}
		spec := Ops[op]
		props := map[string]any{}
		var required []string
		for k, a := range spec.args {
			if k == "allowForeground" || (op == "open" && k == "in") {
				continue
			}
			t := map[argKind]string{kString: "string", kInt: "integer", kBool: "boolean", kStrings: "array"}[a.kind]
			props[k] = map[string]any{"type": t}
			if a.kind == kStrings {
				props[k].(map[string]any)["items"] = map[string]string{"type": "string"}
			}
			if a.required {
				required = append(required, k)
			}
		}
		desc := spec.summary
		switch op {
		case "fs.read":
			props = map[string]any{"path": map[string]any{"type": "string"}, "encoding": map[string]any{"type": "string", "enum": []string{"utf8", "base64"}}}
			required = []string{"path"}
			desc = "读整个文件（≤32 MiB）；文本直接返回，二进制请用 encoding=base64"
		case "fs.write":
			props = map[string]any{
				"path":      map[string]any{"type": "string"},
				"content":   map[string]any{"type": "string"},
				"encoding":  map[string]any{"type": "string", "enum": []string{"utf8", "base64"}},
				"overwrite": map[string]any{"type": "boolean"},
			}
			required = []string{"path", "content"}
			desc = "写整个文件（≤32 MiB），覆盖已有文件需要 overwrite=true"
		}
		schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
		if len(required) > 0 {
			sort.Strings(required)
			schema["required"] = required
		}
		tools = append(tools, map[string]any{"name": toolName(op), "description": desc, "inputSchema": schema})
	}
	return tools
}

func (m *MCP) callTool(ctx context.Context, name string, args map[string]any) map[string]any {
	op := ""
	for _, o := range OpNames() {
		if o != "run" && toolName(o) == name {
			op = o
		}
	}
	if op == "" {
		return mcp.TextResult("没有这个工具："+name, true)
	}
	switch op {
	case "fs.read":
		path, _ := args["path"].(string)
		data, err := ReadFile(ctx, m.Call, path)
		if err != nil {
			return mcp.TextResult(err.Error(), true)
		}
		if enc, _ := args["encoding"].(string); enc == "base64" || !utf8.Valid(data) {
			return mcp.TextResult(base64.StdEncoding.EncodeToString(data), false)
		}
		return mcp.TextResult(string(data), false)
	case "fs.write":
		path, _ := args["path"].(string)
		content, _ := args["content"].(string)
		overwrite, _ := args["overwrite"].(bool)
		data := []byte(content)
		if enc, _ := args["encoding"].(string); enc == "base64" {
			var err error
			if data, err = base64.StdEncoding.DecodeString(content); err != nil {
				return mcp.TextResult("content 不是合法的 base64", true)
			}
		}
		rep, err := WriteFile(ctx, m.Call, path, data, overwrite)
		if err != nil {
			return mcp.TextResult(err.Error(), true)
		}
		return replyResult(rep)
	}
	rep, err := m.Call(ctx, op, args)
	if err != nil {
		return mcp.TextResult(err.Error(), true)
	}
	if op == "screenshot" {
		var meta map[string]any
		if json.Unmarshal(rep.Result, &meta) == nil {
			if png, _ := meta["png"].(string); png != "" {
				delete(meta, "png")
				content := []map[string]any{{"type": "image", "data": png, "mimeType": "image/png"}}
				if len(meta) > 0 {
					b, err := json.Marshal(meta)
					if err != nil {
						return mcp.TextResult(err.Error(), true)
					}
					content = append(content, map[string]any{"type": "text", "text": string(b)})
				}
				return map[string]any{"content": content, "isError": false}
			}
		}
	}
	return replyResult(rep)
}

func replyResult(rep *Reply) map[string]any {
	b, err := json.Marshal(rep)
	if err != nil {
		return mcp.TextResult(err.Error(), true)
	}
	return mcp.TextResult(string(b), false)
}
