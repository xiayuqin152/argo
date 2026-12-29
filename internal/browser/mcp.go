package browser

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"loom/internal/control"
	"loom/internal/mcp"
)

// MCP serves the browser commands as MCP tools over stdio (`loomd browser
// mcp`, api.md 2026-11-02). Every call goes through the same control method
// as the CLI, so authorization, takeover and validation are the broker's.
type MCP struct {
	// Call sends one command to loomd (control.Call in production).
	Call    func(ctx context.Context, p Params) (json.RawMessage, error)
	Version string
	// WS is --workspace; "" lets loomd resolve it from the calling Agent.
	WS string
	// GrantWait is how long a call waits for the Mac user to allow the
	// workspace (0 fails at once).
	GrantWait time.Duration
	// Connected runs once the Agent's MCP client has initialized.
	Connected func()
	// Dir resolves relative upload paths (the Agent's cwd).
	Dir string
}

// MCPServerName is the name managed Claude/Codex launches register the
// server under; its tools appear as mcp__argo_browser__browser_click etc.
const MCPServerName = "argo_browser"

const mcpInstructions = "操作用户本地 Argo 客户端里的浏览器（页面在 Mac 本地渲染，带用户的登录态）。" +
	"open 默认复用你自己的浏览器 tab，导航当前页面；你的 tab 里已经开着同一个地址时直接把它切到前台，不重复打开；需要新页面才加 new=true。" +
	"使用当前 Argo 的浏览器工具。先 browser_snapshot 或 browser_find 拿 ref，再按 ref 操作；优先用 diff=true 省 token。" +
	"省 token 的用法：整页快照只做一次，之后用 interactive=true 或 root 只看要操作的区域；写操作的返回已带导航结果、状态变化和校验错误，看它而不是再 snapshot；" +
	"打开内部平台前先确认是官方入口地址，导航返回 loaded 才算到达，timeout/failed 带原因（无响应、停在 about:blank、HTTP 错误、被重定向到登录页）。" +
	"iframe（含跨源）里的元素在快照里缩进在 iframe 行下，ref 带 frame 名（f2e15），用法相同。" +
	"耗时较长的快照、查找、输入、滚动、截图、上传或脚本可传 timeout（毫秒，1..600000）调大等待预算；超时错误会写明操作、标签、预算和阶段，不要原样盲目重试。" +
	"当前连接没有允许这个 workspace 时，调用会请求 Mac 上的用户授权并等待；用户拒绝或超时返回错误，不要反复请求。"

func (m *MCP) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	s := &mcp.Server{Name: "argo-browser", Version: m.Version, Instructions: mcpInstructions, Tools: MCPTools, Call: m.call, OnInitialize: m.Connected}
	return s.Serve(ctx, r, w)
}

type mcpTool struct {
	name, desc string
	props      map[string]any
	required   []string
	// params maps the tool arguments (without tab) to a command.
	params func(args map[string]any, dir string) (Params, error)
}

func prop(kind, desc string) map[string]any { return map[string]any{"type": kind, "description": desc} }

func enum(desc string, values ...string) map[string]any {
	return map[string]any{"type": "string", "enum": values, "description": desc}
}

var (
	pTab               = prop("string", "标签 id（tN）；默认本 Agent 当前标签")
	pRef               = prop("string", "元素 ref（e12、@e12，iframe 里的如 f2e15），来自 browser_snapshot / browser_find")
	pTimeout           = prop("integer", "等元素可见、可用、稳定且没被遮挡的最长毫秒数，默认 5000；0 只检查一次")
	pNavigationTimeout = map[string]any{"type": "integer", "minimum": 1, "maximum": MaxNavigationTimeout.Milliseconds(), "default": 15000,
		"description": "等待页面加载的最长毫秒数，默认 15000，范围 1..585000；另留 15 秒处理结果，命令总上限 600000 毫秒"}
	pSnapshot  = prop("boolean", "附带操作后的交互快照")
	pDiff      = prop("boolean", "附带相对上次快照的变化（省 token，优先用）")
	pOpTimeout = map[string]any{"type": "integer", "minimum": 1, "maximum": MaxTimeout.Milliseconds(),
		"description": "可选：本命令内部等待/脚本执行的最长毫秒数（1..600000）；命令总预算取默认值与 timeout+15 秒的较大者并封顶 600000 毫秒，页面加载或异步脚本较慢时可调大"}
)

const refFirst = "使用当前 Argo 的浏览器工具。先 browser_snapshot 或 browser_find 拿 ref，再按 ref 操作；diff=true 只返回页面变化，省 token。"
const feedback = "返回操作后的 URL、标题、是否导航、新弹出的对话框、新增 console 错误数及动作期间的 alert/status/live 消息；缺少 ARIA 的组件只报告新增可见文本，不猜测成败。" +
	"还返回动作造成的状态变化（effect）：值或状态变了的控件（密码类不回显）、弹出/关闭的对话框及其字段与按钮的 ref、新出现的选项、校验错误，以及动作期间失败的网络请求；" +
	"据此继续，不要每次操作后都再 snapshot。页面的 URL 和标题与同一标签上一条回复相同时只写“页面同上”，不再重复；新增的无 ARIA 文本合并成一行（用 | 分隔）。"
const relocateFeedback = "ref 失效（节点被替换）时：在具名语义祖先或显式root的唯一局部范围内重定位一次；没有作用域、签发时整页唯一的 role+name 控件在整页仍唯一时按 role/name 重定位，结果报告“已按 role/name 重新定位 @旧→@新”。" +
	"有同名控件（歧义）、已提交过写操作（含hover）、改名、换文档时不重定位也不点击，报错里列出页面上现有的同名/相近控件及可直接使用的 ref。"

// withFeedback adds the post-action snapshot/diff options of write ops.
func withFeedback(props map[string]any) map[string]any {
	props["snapshot"], props["diff"] = pSnapshot, pDiff
	return props
}

// fixed sends the arguments as they are to one op.
func fixed(op string) func(map[string]any, string) (Params, error) {
	return func(args map[string]any, _ string) (Params, error) { return withArgs(Params{Op: op}, args) }
}

func withArgs(p Params, args map[string]any) (Params, error) {
	if len(args) > 0 {
		b, err := json.Marshal(args)
		if err != nil {
			return p, err
		}
		p.Args = b
	}
	return p, nil
}

func pull(args map[string]any, key string) (string, error) {
	v, ok := args[key]
	if !ok {
		return "", nil
	}
	delete(args, key)
	s, ok := v.(string)
	if !ok {
		return "", usage("%s 应为字符串", key)
	}
	return s, nil
}

var mcpTools = []mcpTool{
	{name: "browser_history", desc: "标签最近 200 条 Agent 写操作，最新在前，含时间、命令、语义目标、成功/失败原因、操作后 URL。仅内存；授权结束、关闭标签或切工作区清空。", props: map[string]any{"limit": prop("integer", "最多返回几条（1..200，默认 200）")}, params: fixed("history")},
	{name: "browser_ask_user", desc: "请用户协助登录、验证码、需要本人确认的支付或授权，或需要用户亲自在页面上操作的控件。不要用它代替自己能完成的操作。需要用户在页面上操作某个控件时用 point 指出它，不要只用文字描述位置。等待期间自动用户接管，完成后返回 URL/标题；不要轮询。", props: map[string]any{"message": prop("string", "要用户做什么（最多 200 字，脱敏）"), "timeout": prop("integer", "等待秒数，默认 600，上限 3600"), "untilUrl": prop("string", "可选：主框架 URL 以此开头时自动完成（例如登录后的目标页地址）"), "point": prop("string", "可选：用户要操作的控件的 ref（如 @e12）。等待期间这个标签里持续描边并跟着控件走，请求结束或页面跳转后消失；取不到框时不描边，返回里说明")}, required: []string{"message"}, params: fixed("ask-user")},
	{name: "browser_replay", desc: "回放用户的 demo.json 演示。按 testid → role+名称 → CSS 定位，首次失败返回步骤编号、原因与快照 diff；dryRun 只定位，所有变量须给出。",
		props: map[string]any{"path": prop("string", "demo.json 路径，或演示库里的 demo:<id> / demo:<名称>"), "from": prop("integer", "起始步骤（1 开始）"), "to": prop("integer", "最后步骤（包含）"), "vars": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": "对应 --var name=value，可重复参数汇为对象"}, "dryRun": prop("boolean", "只定位，不执行动作")}, required: []string{"path"},
		params: func(args map[string]any, dir string) (Params, error) {
			path, err := pull(args, "path")
			if err != nil {
				return Params{}, err
			}
			if strings.HasPrefix(path, "demo:") {
				b, _ := json.Marshal(args)
				var a ReplayArgs
				if err := decode(b, &a); err != nil {
					return Params{}, usage("replay 参数错误：%v", err)
				}
				a.Ref = path
				b, _ = json.Marshal(a)
				return Params{Op: "replay", Args: b}, nil
			}
			if !filepath.IsAbs(path) {
				path = filepath.Join(dir, path)
			}
			d, err := LoadDemo(path)
			if err != nil {
				return Params{}, err
			}
			b, _ := json.Marshal(args)
			var a ReplayArgs
			if err := decode(b, &a); err != nil {
				return Params{}, usage("replay 参数错误：%v", err)
			}
			a.Demo = d
			if err := a.Validate(); err != nil {
				return Params{}, err
			}
			b, _ = json.Marshal(a)
			return Params{Op: "replay", Args: b}, nil
		}},
	{name: "browser_tabs", desc: "列出你自己浏览器 tab 内的页面，以及用户引用或拾取给你、标着 granted 的页面（* 为当前页）；交办授权跟着标签走，同站和跨站导航都保留，用户可在 Argo 页面窗格撤销；action=use 切换当前页并把它切到前台（用户界面同步显示），action=close 关闭自己的页面（只能关自己打开的；ui url 为你打开的页面也算你的）",
		props: map[string]any{"action": enum("默认 list", "list", "use", "close")},
		params: func(args map[string]any, _ string) (Params, error) {
			action, err := pull(args, "action")
			if err != nil {
				return Params{}, err
			}
			switch action {
			case "", "list":
				return withArgs(Params{Op: "tabs"}, args)
			case "use", "close":
				return withArgs(Params{Op: action}, args)
			}
			return Params{}, usage("action 只能是 list、use 或 close")
		}},
	{name: "browser_open", desc: "默认在你自己的浏览器 tab 内导航当前页面；你的 tab 里已有同一地址（忽略 # 片段）的页面时直接切到前台并返回 reused，不重复打开；new=true 才新开页面标签，而且每个 Agent 自己最多开 N 个（默认 3，设置 › 浏览器里调）：到上限时不新开，改在你最久没用、且用户没接管的标签里打开，并返回 reused:true、reason:\"tab_limit\"、limit；要并排比较前先 browser_tabs 看看有哪些、关掉不用的。返回导航结果（navigation：state=loaded|timeout|failed、最终 URL、原因）。",
		props: map[string]any{"url": prop("string", "http/https 地址或 about:blank"), "new": prop("boolean", "在同一浏览器 tab 内新开页面，默认 false"), "newTab": prop("boolean", "同 new"), "timeout": pNavigationTimeout}, required: []string{"url"}, params: fixed("open")},
	{name: "browser_navigate", desc: "当前标签打开 url，或 action=back/forward/reload；action=reload 可加 hard=true 忽略缓存硬刷新（其他 action 不接受 hard）。返回导航结果（navigation：state=loaded|timeout|failed，最终 URL，重定向、停在 about:blank、HTTP 错误、被重定向到登录页的原因），timeout 说明页面没有真正到达。" + feedback,
		props: withFeedback(map[string]any{"url": prop("string", "http/https 地址"), "action": enum("不给 url 时必填", "back", "forward", "reload"), "hard": prop("boolean", "action=reload 时忽略缓存硬刷新；goto/back/forward 不接受"), "timeout": pNavigationTimeout}),
		params: func(args map[string]any, _ string) (Params, error) {
			action, err := pull(args, "action")
			if err != nil {
				return Params{}, err
			}
			_, hasURL := args["url"]
			switch {
			case hasURL && action == "":
				return withArgs(Params{Op: "goto"}, args)
			case !hasURL && (action == "back" || action == "forward" || action == "reload"):
				return withArgs(Params{Op: action}, args)
			}
			return Params{}, usage("browser_navigate 需要 url 或 action=back|forward|reload 之一")
		}},
	{name: "browser_snapshot", desc: "页面可访问性快照，元素带 [ref=eN]；iframe 的内容缩进在 iframe 行下（[frame f2 地址]）。" + refFirst + "viewport 只看视口附近，max 截断行数，root 只看某个元素的子树；空白富文本输入区域也有 [contenteditable] ref，可用 fill 输入。整页快照很大时（上百行）改用 interactive、root 或 diff；再次拍照时有一半以上的行和上次相同，末尾会提示“与上次快照相同的行占 N%”，该用 diff。",
		props: map[string]any{
			"interactive": prop("boolean", "只保留可交互元素"),
			"diff":        prop("boolean", "只返回相对上次快照的变化；页面大半被换掉（如换了路由）、diff 比重读还长时，改为按上次的读法重读（上次是 interactive 就只列可交互元素）"),
			"viewport":    prop("boolean", "只保留视口附近的元素"),
			"max":         prop("integer", "最多返回的行数"),
			"root":        prop("string", "只看这个 ref 的子树"),
			"timeout":     pOpTimeout,
		}, params: fixed("snapshot")},
	{name: "browser_find", desc: "按 Playwright getByRole/getByText/getByLabel/getByPlaceholder/getByTestId 语义找元素并返回 ref；role、text、label、placeholder、testId 选一个，默认不区分大小写的子串匹配；默认搜所有 iframe。数值控件会附页面声明的 ARIA value/min/max/valuetext。scroll=true 沿滚动容器查找虚拟列表元素（默认最多 80 次，scrollSteps=1..200），输出范围；会滚动页面，用户接管时禁用，优先用 root/frame 缩小范围。",
		props: map[string]any{
			"role":        prop("string", "ARIA 角色，如 button、link、textbox"),
			"name":        prop("string", "和 role 一起用：可访问名称"),
			"text":        prop("string", "可见文本"),
			"label":       prop("string", "表单标签文本"),
			"placeholder": prop("string", "占位文本"),
			"testId":      prop("string", "data-testid"),
			"exact":       prop("boolean", "精确匹配"),
			"limit":       prop("integer", "最多返回几个（默认 20）"),
			"root":        prop("string", "只在这个 ref 的子树里找"),
			"frame":       prop("string", "只在这个 iframe 里找（f2，来自快照的 [frame f2 …]）"),
			"scroll":      prop("boolean", "滚动查找当前 DOM 外的目标，默认 false"),
			"scrollSteps": prop("integer", "最多滚动次数（1..200，默认 80，需要 scroll=true）"),
			"timeout":     pOpTimeout,
		}, params: fixed("find")},
	{name: "browser_click", desc: "点击元素（ref）或页面坐标（x,y）。" + refFirst + relocateFeedback + feedback,
		props: withFeedback(map[string]any{"ref": pRef, "x": prop("number", "CSS 像素"), "y": prop("number", "CSS 像素"), "timeout": pTimeout}), params: fixed("click")},
	{name: "browser_fill", desc: "清空并填写输入框/文本域/contenteditable，触发框架能识别的输入事件。" + refFirst + feedback,
		props: withFeedback(map[string]any{"ref": pRef, "text": prop("string", "要填写的文本"), "timeout": pTimeout}), required: []string{"ref", "text"}, params: fixed("fill")},
	{name: "browser_select", desc: "选择原生 <select> 的选项（按 value 或文本）；自定义 combobox 从 snapshot 中找可见触发器 click 展开，再 find text + scroll=true，按查得 ref click。" + refFirst + feedback,
		props: withFeedback(map[string]any{"ref": pRef, "value": prop("string", "选项的 value 或显示文本"), "timeout": pTimeout}), required: []string{"ref", "value"}, params: fixed("select")},
	{name: "browser_press", desc: "按键，如 Enter、Tab、Control+A；给 ref 时先聚焦该元素。" + feedback,
		props: withFeedback(map[string]any{"key": prop("string", "键名，组合键用 +"), "ref": pRef, "timeout": pTimeout}), required: []string{"key"}, params: fixed("press")},
	{name: "browser_type", desc: "向当前焦点输入文本（不清空）。" + feedback,
		props: withFeedback(map[string]any{"text": prop("string", "文本"), "timeout": pOpTimeout}), required: []string{"text"}, params: fixed("type")},
	{name: "browser_hover", desc: "鼠标悬停到元素（ref）或坐标（x,y）。可悬停在禁用控件上。后台页面按 ref 悬停会合成脚本事件，不触发纯 CSS :hover。" + refFirst + relocateFeedback + feedback,
		props: withFeedback(map[string]any{"ref": pRef, "x": prop("number", "CSS 像素"), "y": prop("number", "CSS 像素"), "timeout": pTimeout}), params: fixed("hover")},
	{name: "browser_scroll", desc: "滚动 dx,dy（CSS 像素，正数向右/向下）：给 ref 时滚动该元素所在的滚动区域（任意 iframe），否则滚动页面。" + feedback,
		props: withFeedback(map[string]any{"ref": pRef, "dx": prop("number", "水平"), "dy": prop("number", "垂直"), "timeout": pOpTimeout}), required: []string{"dx", "dy"}, params: fixed("scroll")},
	{name: "browser_drag", desc: "拖放：把 ref 拖到 to 元素中心、to 左上角偏移 offset 处，或从起点移动 by（页面像素）；to 和 by 选一个。" +
		"指针/鼠标类拖拽库（dnd-kit、react-beautiful-dnd 等）和滑块用真实鼠标事件；draggable 元素的 HTML5 拖放用脚本合成事件，结果会说明。" + refFirst + feedback,
		props: withFeedback(map[string]any{
			"ref":     pRef,
			"to":      prop("string", "终点元素 ref"),
			"offset":  map[string]any{"type": "array", "items": map[string]any{"type": "number"}, "minItems": 2, "maxItems": 2, "description": "[x, y]：相对 to 元素左上角的偏移（CSS 像素）"},
			"by":      map[string]any{"type": "array", "items": map[string]any{"type": "number"}, "minItems": 2, "maxItems": 2, "description": "[dx, dy]：从起点移动的页面像素"},
			"timeout": pTimeout,
		}), required: []string{"ref"}, params: fixed("drag")},
	{name: "browser_wait", desc: "等待：ms 毫秒、text 出现，或 load=true 等页面加载完；ms、text、load 选一个",
		props:  map[string]any{"ms": prop("integer", "毫秒"), "text": prop("string", "等这段文本出现"), "load": prop("boolean", "等页面加载完"), "timeout": prop("integer", "最长毫秒数")},
		params: fixed("wait")},
	{name: "browser_screenshot", desc: "截图并以图片返回（默认可见区域）；full、ref、selector、clip 选一个。图片很占上下文，能用快照就别截图。" +
		"传 width（如 1440，height 默认 900）、height 或 hideSelectors 时，会在后台独立的宽屏离屏视图里复用用户登录态打开页面截图，不会改动或缩放用户可见的左右分屏浏览器窗格（适合文档配图、监控看板等宽屏页面；离屏截图不能与 annotate 或 ref 联用，局部截图请用 selector）；" +
		"不传 width/height/hideSelectors 时直接截取当前活标签，保留临时的 POST 结果、弹窗与 sessionStorage 状态。" +
		"full=true 会自动识别 SPA 内部滚动容器，也可用 scrollSelector 指定滚动容器（scrollSelector 仅配合 full=true 或 selector 使用，不能与 ref、clip、annotate 联用）；hideSelectors 可在离屏截图里隐藏导航栏或侧边栏；" +
		"savePath 会把 PNG 保存到远程磁盘（工作区、Agent 启动目录或浏览器下载目录内），同时仍返回图片供视觉核验。",
		props: map[string]any{
			"full":           prop("boolean", "整页（自动识别 SPA 内部滚动容器，可配合 scrollSelector）"),
			"ref":            pRef,
			"selector":       prop("string", "CSS 选择器"),
			"clip":           map[string]any{"type": "array", "items": map[string]any{"type": "number"}, "minItems": 4, "maxItems": 4, "description": "[x, y, w, h] 页面 CSS 像素"},
			"annotate":       prop("boolean", "在图上标出 ref（不能与 width/height/hideSelectors 或 scrollSelector 同时使用）"),
			"dpr":            map[string]any{"type": "integer", "enum": []int{1, 2}, "description": "1 或 2"},
			"padding":        prop("integer", "元素截图外扩像素"),
			"waitIdle":       prop("boolean", "先等网络空闲和字体加载"),
			"width":          map[string]any{"type": "integer", "minimum": 320, "maximum": 3840, "description": "后台离屏宽屏视口宽度（320..3840 像素；如 1440，只给 width 时 height 默认 900），复用用户登录态且不改动或缩放用户可见浏览器窗格"},
			"height":         map[string]any{"type": "integer", "minimum": 240, "maximum": 2160, "description": "后台离屏视口高度（240..2160 像素；只给 height 时 width 默认 1440），复用用户登录态且不改动或缩放用户可见浏览器窗格"},
			"hideSelectors":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "minItems": 1, "maxItems": 20, "description": "离屏截图时要隐藏的元素 CSS 选择器列表（1..20 条，如侧边栏、导航栏）；传入后自动在后台离屏视图运行，不改动用户可见窗格"},
			"scrollSelector": prop("string", "配合 full=true 或 selector 指定内部滚动容器 CSS 选择器（不能与 ref、clip、annotate 联用）"),
			"savePath":       prop("string", "把 PNG 保存到远程路径（相对路径按 Agent 当前目录解析，须在工作区、Agent 启动目录或浏览器下载目录内）；保存的同时仍返回图片供视觉核验"),
			"timeout":        pOpTimeout,
		},
		params: func(args map[string]any, dir string) (Params, error) {
			if v, ok := args["savePath"]; ok {
				s, ok := v.(string)
				if !ok || s == "" {
					return Params{}, usage("savePath 应为非空文件路径")
				}
				if strings.ContainsAny(s, "\x00\r\n") || strings.HasSuffix(s, "/") ||
					strings.HasSuffix(s, string(filepath.Separator)) ||
					s == "." || s == ".." || strings.HasSuffix(s, "/.") || strings.HasSuffix(s, "/..") {
					return Params{}, usage("savePath 应为非空文件路径（不能以 / 结尾或含控制字符）")
				}
				if !filepath.IsAbs(s) {
					if dir == "" {
						return Params{}, usage("不知道当前目录，请用绝对路径：%s", s)
					}
					args["savePath"] = filepath.Join(dir, s)
				}
			}
			return withArgs(Params{Op: "screenshot"}, args)
		}},
	{name: "browser_console", desc: "授权期间记录的 console 输出与未捕获异常（最新在后）；errors=true 只看错误，since 只看该序号之后",
		props: map[string]any{"errors": prop("boolean", "只看错误"), "since": prop("integer", "序号"), "limit": prop("integer", "最多几条")}, params: fixed("console")},
	{name: "browser_network", desc: "授权期间已收到响应或已失败的 fetch/XHR，包含同一标签之前页面的记录。用 since 看新增记录。显示方法、URL、状态、耗时、大小和类型。敏感参数已脱敏，不含请求体和请求头。仅本地（localhost）和项目主机上状态 ≥400 的文本响应附脱敏后的前 2 KB。失败汇总按 HTTP 状态、登录重定向、超时和网络错误分组。网络错误原因按耗时推测",
		props: map[string]any{"failed": prop("boolean", "只看失败的"), "filter": prop("string", "URL 子串"), "since": prop("integer", "序号"), "limit": prop("integer", "最多几条")}, params: fixed("network")},
	{name: "browser_dialog", desc: "网页的 alert/confirm/prompt 在 Agent 控制的标签里等待 Agent 处理：不给 action 查看待处理的对话框，accept/dismiss 回答（text 回答 prompt）",
		props: withFeedback(map[string]any{"action": enum("不给则只查看", "accept", "dismiss"), "text": prop("string", "prompt 的回答")}), params: fixed("dialog")},
	{name: "browser_upload", desc: "把远程文件（workspace、Agent 启动目录或 Agent 下载目录内，单个 ≤50 MiB，合计 ≤100 MiB，最多 10 个）交给网页的文件选择框；ref 指向 <input type=file> 或会打开它的按钮，页面已打开文件选择框时可省略。" + feedback,
		props:    withFeedback(map[string]any{"ref": pRef, "paths": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "文件路径；相对路径按 Agent 当前目录"}, "timeout": pOpTimeout}),
		required: []string{"paths"},
		params: func(args map[string]any, dir string) (Params, error) {
			list, _ := args["paths"].([]any)
			for i, v := range list {
				s, ok := v.(string)
				if !ok || s == "" {
					return Params{}, usage("paths 应为文件路径列表")
				}
				if !filepath.IsAbs(s) {
					if dir == "" {
						return Params{}, usage("不知道当前目录，请用绝对路径：%s", s)
					}
					list[i] = filepath.Join(dir, s)
				}
			}
			return withArgs(Params{Op: "upload"}, args)
		}},
	{name: "browser_downloads", desc: "Agent 控制的标签里网页下载的文件：名称、大小、状态、远程绝对路径、失败原因（单个 ≤200 MiB，每个 workspace 合计 ≤1 GiB，保留 7 天）。" +
		"wait 秒内等新下载完成；since 只看该序号之后。文件可直接读取，也可再用 browser_upload 交给网页",
		props: map[string]any{"wait": prop("integer", "最多等待的秒数（0..300）"), "since": prop("integer", "序号")}, params: fixed("downloads")},
	{name: "browser_eval", desc: "在页面里执行 JavaScript 表达式并返回 JSON 结果（用于快照拿不到的信息）；异步脚本耗时较长时可用 timeout 调大等待预算",
		props: map[string]any{"script": prop("string", "JavaScript 表达式"), "timeout": pOpTimeout}, required: []string{"script"}, params: fixed("eval")},
}

// MCPTools is the tools/list answer.
func MCPTools() []map[string]any {
	out := make([]map[string]any, 0, len(mcpTools))
	for _, t := range mcpTools {
		props := map[string]any{"tab": pTab}
		for k, v := range t.props {
			props[k] = v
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
	tab, err := pull(args, "tab")
	if err != nil {
		return mcpError(err)
	}
	p, err := tool.params(args, m.Dir)
	if err != nil {
		return mcpError(err)
	}
	if p.Tab == "" {
		p.Tab = tab
	}
	p.WS, p.GrantWaitMS = m.WS, m.GrantWait.Milliseconds()
	raw, err := m.Call(ctx, p)
	if err != nil {
		return mcpError(err)
	}
	out := map[string]any{}
	if len(raw) > 0 && json.Unmarshal(raw, &out) != nil {
		out = map[string]any{"value": raw}
	}
	if p.Op == "screenshot" {
		s, _ := out["png"].(string)
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil || !IsPNG(b) || len(b) > MaxScreenshot {
			return mcp.TextResult("截图无效", true)
		}
		var text string
		if savedPath, _ := out["savedPath"].(string); savedPath != "" {
			text = fmt.Sprintf("已保存到 %s（%v×%v，%d 字节）", savedPath, out["width"], out["height"], len(b))
		} else {
			text = fmt.Sprintf("截图 %v×%v（%d 字节）", out["width"], out["height"], len(b))
		}
		if off, _ := out["offscreen"].(bool); off {
			text += "\n已使用后台宽屏离屏视图截图（未改动可见浏览器窗格）"
		}
		if idle, ok := out["idle"].(bool); ok && !idle {
			text += fmt.Sprintf("\n注意：等待超时，页面仍未空闲（%v），截图可能缺内容", out["pending"])
		}
		return map[string]any{"content": []map[string]any{
			{"type": "image", "data": s, "mimeType": "image/png"},
			{"type": "text", "text": text},
		}, "isError": false}
	}
	return mcp.TextResult(Format(p.Op, out), p.Op == "replay" && out["ok"] == false)
}

// mcpError keeps the CLI's exit code meaning visible to the model: 2 is a
// wrong argument it can fix, 3 means the browser is not available to it now
// (not connected, denied, timed out or revoked).
func mcpError(err error) map[string]any {
	switch exitCode(err) {
	case control.CodeUsage:
		return mcp.TextResult("参数错误："+err.Error(), true)
	case control.CodeDisconnected:
		return mcp.TextResult("浏览器当前不可用："+err.Error(), true)
	}
	return mcp.TextResult(err.Error(), true)
}
