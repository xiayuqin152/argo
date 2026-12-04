package phone

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"

	"loom/internal/control"
	"loom/internal/mcp"
)

// MCP serves the phone operations as MCP tools over stdio (`loomd phone
// mcp`). Every call goes through serve's control method, so the Mac's
// capability switch and phone authorization remain the trust boundary.
type MCP struct {
	// Call sends one action to serve (control.Call in production).
	Call    func(ctx context.Context, req Request) (json.RawMessage, error)
	Version string
	// Connected runs once the Agent's MCP client has initialized.
	Connected func()
	// Dir resolves relative APK paths (the Agent's cwd).
	Dir string
}

const mcpInstructions = "操作用户插在 Mac 上的 Android/iOS 手机，全部经 Argo 的手机通道（用户不需要开启无线调试；远程不需要 adb，ADB 随 Mac 上的 Argo 内置）。" +
	"iOS 的 phone_devices / phone_screenshot 使用 platform=ios；iOS 暂不提供点按/输入/UI 树，需要额外 WebDriverAgent，不能用 Android 命令冒充。先 phone_devices 看设备和授权状态，再 phone_ui_tree 或 phone_screenshot 了解屏幕。定位元素优先用 phone_ui_tree 的 bounds 中心点（设备像素）；" +
	"phone_screenshot 返回的图片可能被缩小，返回文字里有设备分辨率、图片尺寸和 k，用截图估坐标时必须先按「设备坐标 = 图片坐标 × k」换算，phone_tap / phone_swipe 只接受设备像素。" +
	"手机工具依赖 Mac 上 Argo 的「Mac 能力 → 手机」授权：被拒绝时返回中文原因，按提示让用户开启或允许后重试。" +
	"若输入因用户接管被拒绝，错误带 takeover.source / idleSec / handbackInSec / handback：等待 handbackInSec 秒再试，不要让用户重启或重新连接；用户也可按 handback 的说明立即交还。" +
	"卸载应用、清除数据、安装 APK、修改系统设置等破坏性或不可逆操作，先征得用户同意再执行。"

func (m *MCP) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	s := &mcp.Server{Name: "argo-phone", Version: m.Version, Instructions: mcpInstructions, Tools: MCPTools, Call: m.call, OnInitialize: m.Connected}
	return s.Serve(ctx, r, w)
}

type mcpTool struct {
	name, desc string
	props      map[string]any
	required   []string
	// params turns tool arguments into one phone action.
	params func(args map[string]any, dir string) (Request, error)
}

func prop(kind, desc string) map[string]any { return map[string]any{"type": kind, "description": desc} }

func enum(desc string, values ...string) map[string]any {
	return map[string]any{"type": "string", "enum": values, "description": desc}
}

const deviceNote = "（插在用户 Mac 上的 Android 手机，经 Argo 的手机通道）"

const serialProp = "设备序列号；只有一台时可省略，先用 phone_devices 查看"

func propInt(args map[string]any, key string, required bool) (*int, error) {
	v, ok := args[key]
	if !ok {
		if required {
			return nil, usage("缺少 %s", key)
		}
		return nil, nil
	}
	f, ok := v.(float64)
	if !ok || f != float64(int(f)) {
		return nil, usage("%s 应为整数", key)
	}
	n := int(f)
	return &n, nil
}

func str(args map[string]any, key string, required bool) (string, error) {
	v, ok := args[key]
	if !ok {
		if required {
			return "", usage("缺少 %s", key)
		}
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", usage("%s 应为字符串", key)
	}
	if required && s == "" {
		return "", usage("%s 不能为空", key)
	}
	return s, nil
}

var mcpTools = []mcpTool{
	{name: "phone_devices", desc: "列出 Android 或 iOS 设备（platform 默认 android，iOS 用 ios）" + deviceNote + "：序列号、状态、型号、系统版本和只读 takeover 状态（active、idleSec、handbackInSec）。unauthorized 表示手机还没允许 USB 调试；active=true 时等 handbackInSec 秒再试输入，不要让用户重启或重新连接。",
		params: func(args map[string]any, _ string) (Request, error) { return Request{Op: "devices"}, nil }},
	{name: "phone_screenshot", desc: "截取手机当前屏幕并以图片返回" + deviceNote + "。图片在远程侧按长边 ≤1568 px、总像素 ≤1.15 MP 缩小；返回文字给出设备分辨率、图片尺寸和 k（设备坐标 = 图片坐标 × k）。图片很占上下文，定位元素优先用 phone_ui_tree 的 bounds。",
		props: map[string]any{"serial": prop("string", serialProp)},
		params: func(args map[string]any, _ string) (Request, error) {
			serial, err := str(args, "serial", false)
			return Request{Op: "screenshot", Serial: serial}, err
		}},
	{name: "phone_ui_tree", desc: "读取手机当前界面的 uiautomator 树（已精简：class、id、text、desc、bounds、clickable/checked）" + deviceNote + "。用 bounds 里的中心点做 phone_tap。",
		props: map[string]any{"serial": prop("string", serialProp), "max": prop("integer", "最多返回多少个节点（默认 4000）")},
		params: func(args map[string]any, _ string) (Request, error) {
			serial, err := str(args, "serial", false)
			if err != nil {
				return Request{}, err
			}
			max, err := propInt(args, "max", false)
			r := Request{Op: "ui_tree", Serial: serial}
			if max != nil {
				r.Max = *max
			}
			return r, err
		}},
	{name: "phone_tap", desc: "点击手机屏幕上的坐标（设备像素，不是截图图片像素）" + deviceNote + "。优先用 phone_ui_tree 的 bounds 中心点；用截图估的坐标要先乘以返回的 k。",
		props:    map[string]any{"x": prop("integer", "设备横坐标（像素）"), "y": prop("integer", "设备纵坐标（像素）"), "serial": prop("string", serialProp)},
		required: []string{"x", "y"},
		params: func(args map[string]any, _ string) (Request, error) {
			r, err := coords(args, "tap")
			if err != nil {
				return r, err
			}
			r.Serial, err = str(args, "serial", false)
			return r, err
		}},
	{name: "phone_swipe", desc: "从 (x1,y1) 滑动到 (x2,y2)，duration 是毫秒；坐标全部是设备像素" + deviceNote + "。",
		props: map[string]any{
			"x1": prop("integer", "起点横坐标"), "y1": prop("integer", "起点纵坐标"),
			"x2": prop("integer", "终点横坐标"), "y2": prop("integer", "终点纵坐标"),
			"duration": prop("integer", "滑动时长毫秒（0–60000，默认由系统决定）"),
			"serial":   prop("string", serialProp),
		},
		required: []string{"x1", "y1", "x2", "y2"},
		params: func(args map[string]any, _ string) (Request, error) {
			r, err := coords(args, "swipe")
			if err != nil {
				return r, err
			}
			d, err := propInt(args, "duration", false)
			if err != nil {
				return r, err
			}
			if d != nil {
				r.Duration = *d
			}
			r.Serial, err = str(args, "serial", false)
			return r, err
		}},
	{name: "phone_text", desc: "向当前聚焦的输入框输入文本" + deviceNote + "（Android 的 input text，仅 ASCII；空格会自动处理）。中文请先用 phone_shell 配置 ADBKeyboard。",
		props:    map[string]any{"text": prop("string", "要输入的 ASCII 文本"), "serial": prop("string", serialProp)},
		required: []string{"text"},
		params: func(args map[string]any, _ string) (Request, error) {
			text, err := str(args, "text", true)
			if err != nil {
				return Request{}, err
			}
			serial, err := str(args, "serial", false)
			return Request{Op: "text", Text: text, Serial: serial}, err
		}},
	{name: "phone_key", desc: "发送按键" + deviceNote + "：手机按键名（BACK、HOME、ENTER、POWER、VOLUME_UP、KEYCODE_BACK）或数字键码。",
		props:    map[string]any{"key": prop("string", "按键名或键码"), "serial": prop("string", serialProp)},
		required: []string{"key"},
		params: func(args map[string]any, _ string) (Request, error) {
			key, err := str(args, "key", true)
			if err != nil {
				return Request{}, err
			}
			serial, err := str(args, "serial", false)
			return Request{Op: "key", Key: key, Serial: serial}, err
		}},
	{name: "phone_shell", desc: "在 Android 设备上执行 shell 命令" + deviceNote + "；只在手机上运行，不会碰远程或 Mac。输出上限 1 MiB；标准输入立即结束；成败按手机返回的退出码判断，退出码非 0 时返回错误并带 stderr 和 stdout 原文（不支持 shell v2 的旧手机取不到退出码，结果里会说明）。卸载应用、清除数据、修改系统设置等破坏性或不可逆操作，先征得用户同意。",
		props:    map[string]any{"command": prop("string", "要执行的手机 shell 命令"), "serial": prop("string", serialProp)},
		required: []string{"command"},
		params: func(args map[string]any, _ string) (Request, error) {
			cmd, err := str(args, "command", true)
			if err != nil {
				return Request{}, err
			}
			serial, err := str(args, "serial", false)
			return Request{Op: "shell", Command: cmd, Serial: serial}, err
		}},
	{name: "phone_install", desc: "把远程上的 APK 安装到手机" + deviceNote + "（先推送到手机再 pm install -r）。path 可以用相对 Agent 当前目录的路径。安装、覆盖或降级应用属于不可逆改动，先征得用户同意。",
		props:    map[string]any{"path": prop("string", "APK 路径"), "serial": prop("string", serialProp)},
		required: []string{"path"},
		params: func(args map[string]any, dir string) (Request, error) {
			p, err := str(args, "path", true)
			if err != nil {
				return Request{}, err
			}
			if !filepath.IsAbs(p) {
				if dir == "" {
					return Request{}, usage("不知道 Agent 当前目录，请用绝对路径：%s", p)
				}
				p = filepath.Join(dir, p)
			}
			serial, err := str(args, "serial", false)
			return Request{Op: "install", Path: p, Serial: serial}, err
		}},
	{name: "phone_logcat", desc: "读取手机最近的日志（有上限，读完即退出）" + deviceNote + "。lines 默认 200，范围 1–2000。",
		props: map[string]any{"lines": prop("integer", "最多多少行（默认 200，上限 2000）"), "serial": prop("string", serialProp)},
		params: func(args map[string]any, _ string) (Request, error) {
			lines, err := propInt(args, "lines", false)
			if err != nil {
				return Request{}, err
			}
			r := Request{Op: "logcat"}
			if lines != nil {
				r.Lines = *lines
			}
			r.Serial, err = str(args, "serial", false)
			return r, err
		}},
}

func coords(args map[string]any, op string) (Request, error) {
	keys := []string{"x", "y"}
	if op == "swipe" {
		keys = []string{"x1", "y1", "x2", "y2"}
	}
	vals := make([]*int, len(keys))
	for i, k := range keys {
		v, err := propInt(args, k, true)
		if err != nil {
			return Request{}, err
		}
		vals[i] = v
	}
	r := Request{Op: op}
	switch op {
	case "tap":
		r.X, r.Y = vals[0], vals[1]
	case "swipe":
		r.X1, r.Y1, r.X2, r.Y2 = vals[0], vals[1], vals[2], vals[3]
	}
	return r, nil
}

// MCPTools is the tools/list answer.
func MCPTools() []map[string]any {
	out := make([]map[string]any, 0, len(mcpTools))
	for _, t := range mcpTools {
		props := map[string]any{}
		for key, value := range t.props {
			props[key] = value
		}
		if t.name == "phone_devices" || t.name == "phone_screenshot" {
			props["platform"] = map[string]any{"type": "string", "enum": []string{"android", "ios"}, "description": "设备平台，默认 android；iPhone/iPad 使用 ios"}
		}
		schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
		if len(t.required) > 0 {
			schema["required"] = t.required
		}
		out = append(out, map[string]any{"name": t.name, "description": t.desc, "inputSchema": schema})
	}
	return out
}

func (m *MCP) call(ctx context.Context, name string, args map[string]any) map[string]any {
	var tool *mcpTool
	for i := range mcpTools {
		if mcpTools[i].name == name {
			tool = &mcpTools[i]
		}
	}
	if tool == nil {
		return mcp.TextResult("没有这个工具："+name, true)
	}
	req, err := tool.params(args, m.Dir)
	if err != nil {
		return mcpError(err)
	}
	if name == "phone_devices" || name == "phone_screenshot" {
		platform, err := str(args, "platform", false)
		if err != nil {
			return mcpError(err)
		}
		req.Platform = platform
		if err := validate(req); err != nil {
			return mcpError(err)
		}
	}
	raw, err := m.Call(ctx, req)
	if err != nil {
		return mcpError(err)
	}
	var out map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return mcp.TextResult(string(raw), false)
		}
	}
	if req.Op == "screenshot" {
		s, _ := out["image"].(string)
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return mcp.TextResult("截图无效", true)
		}
		format, _ := out["format"].(string)
		mime := "image/png"
		switch format {
		case "png":
			if len(b) < 8 || string(b[1:4]) != "PNG" {
				return mcp.TextResult("截图无效", true)
			}
		case "jpeg":
			mime = "image/jpeg"
			if len(b) < 4 || b[0] != 0xFF || b[1] != 0xD8 {
				return mcp.TextResult("截图无效", true)
			}
		default:
			return mcp.TextResult("截图格式无法识别", true)
		}
		scale, _ := out["scale"].(float64)
		text := fmt.Sprintf("手机截图：设备分辨率 %v×%v，图片 %v×%v（%d 字节）。设备坐标 = 图片坐标 × k（k=%.4f）。"+
			"phone_tap / phone_swipe 一律用设备像素；优先用 phone_ui_tree 的 bounds 中心点，不要直接把截图上的像素当设备像素。",
			out["deviceWidth"], out["deviceHeight"], out["width"], out["height"], len(b), scale)
		if req.Platform == "ios" {
			text = fmt.Sprintf("iOS 截图：设备 %v×%v，图片 %v×%v。当前 iOS 仅支持截图，不提供 Android 点按/输入命令。", out["deviceWidth"], out["deviceHeight"], out["width"], out["height"])
		}
		return map[string]any{"content": []map[string]any{
			{"type": "image", "data": s, "mimeType": mime},
			{"type": "text", "text": text},
		}, "isError": false}
	}
	if out == nil {
		out = map[string]any{}
	}
	if req.Platform != "" && out["platform"] == nil {
		out["platform"] = req.Platform
	}
	return mcp.TextResult(formatResult(req.Op, out), false)
}

func formatResult(op string, out map[string]any) string {
	switch op {
	case "devices":
		list, _ := out["devices"].([]any)
		if len(list) == 0 {
			if out["platform"] == "ios" {
				return "没有发现 iOS 设备。"
			}
			return "没有发现 Android 手机。"
		}
		var b []byte
		for _, item := range list {
			d, _ := item.(map[string]any)
			line := fmt.Sprintf("%v\t%v\t%v\tAndroid %v", d["serial"], d["state"], d["model"], d["android"])
			if d["platform"] == "ios" {
				line = fmt.Sprintf("%v\t%v\t%v\tiOS %v", d["serial"], d["state"], d["model"], d["ios"])
			}
			if e, _ := d["error"].(string); e != "" {
				line += "\t" + e
			}
			if takeover, ok := d["takeover"].(map[string]any); ok {
				line += fmt.Sprintf("\ttakeover={\"active\":%v,\"idleSec\":%v,\"handbackInSec\":%v}", takeover["active"], takeover["idleSec"], takeover["handbackInSec"])
			}
			b = append(b, []byte(line+"\n")...)
		}
		return string(b)
	case "ui_tree":
		s, _ := out["tree"].(string)
		return s
	case "shell":
		return formatShell(out)
	}
	if s := commandText(out); s != "" {
		if hint, _ := out["hint"].(string); hint != "" {
			return s + "\n\n" + hint
		}
		return s
	}
	if ok, _ := out["ok"].(bool); ok {
		if known, _ := out["exitKnown"].(bool); !known {
			return "完成（" + noExitCode + "，无法确认输入已执行）"
		}
		return "完成"
	}
	keys := make([]string, 0, len(out))
	for k := range out {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	b, _ := json.Marshal(out)
	if len(b) > 4000 {
		b = append(b[:4000], []byte("…")...)
	}
	return string(b)
}

// commandText is a command's stdout, then its stderr under its own label.
func commandText(out map[string]any) string {
	stdout, _ := out["output"].(string)
	stderr, _ := out["stderr"].(string)
	if stderr == "" {
		return stdout
	}
	if stdout != "" {
		stdout += "\n\n"
	}
	return stdout + "stderr：\n" + stderr
}

// noExitCode is said whenever a result cannot be judged by an exit code.
const noExitCode = "这台手机不支持 shell v2（Android 7 以前），取不到命令退出码"

// formatShell is a phone_shell result that exited 0, or one from a phone that
// cannot report an exit code (a failed command with an exit code is an error).
func formatShell(out map[string]any) string {
	known, _ := out["exitKnown"].(bool)
	text := commandText(out)
	switch {
	case !known && text == "":
		return "（命令没有输出；" + noExitCode + "，成败未知，要确认请在命令末尾加 `; echo rc=$?`）"
	case !known:
		return text + "\n\n（" + noExitCode + "，成败请从输出判断）"
	case text == "":
		return "（命令成功退出，退出码 0，没有输出）"
	}
	return text
}

// mcpError keeps the exit-code meaning visible: 2 is an argument the model
// can fix, 3 means the phone/Mac is not available to it now.
func mcpError(err error) map[string]any {
	switch control.ExitCode(err) {
	case control.CodeUsage:
		return mcp.TextResult("参数错误："+err.Error(), true)
	case control.CodeDisconnected:
		return mcp.TextResult("手机当前不可用："+err.Error(), true)
	}
	var ce *control.Error
	if errors.As(err, &ce) && len(ce.Details) > 0 {
		payload, marshalErr := json.Marshal(map[string]any{"error": err.Error(), "exitCode": control.ExitCode(err), "takeover": ce.Details})
		if marshalErr != nil {
			return mcp.TextResult("手机接管错误详情无效："+marshalErr.Error(), true)
		}
		return mcp.TextResult(string(payload), true)
	}
	return mcp.TextResult(err.Error(), true)
}
