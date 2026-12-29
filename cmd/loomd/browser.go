package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"loom/internal/agent/store"
	"loom/internal/argocli"
	"loom/internal/browser"
	"loom/internal/control"
	"loom/internal/install"
	"loom/internal/mcpconfig"
	"loom/internal/paths"
	"loom/internal/server"
)

const browserHelp = `argo browser — 操作本地 Argo 客户端里的浏览器（页面在 Mac 本地渲染；默认未授权，需 Mac 上的用户明确允许一次，覆盖所有主机）

用法：argo browser [--workspace id] [--tab tN] [--grant-wait 秒] <命令> …
  结果默认是紧凑文本，直接读它：不要加 --json。同样的内容，文本比 JSON 少约 26% token
  （重放 205737→151913；find、tabs、network 的 JSON 是文本的两倍以上，snapshot 的换行和引号还会被转义两次）；
  --json 只给要用脚本解析结果的人，加在命令前后都行。
  当前连接没有允许此 workspace 时，命令会请求 Mac 上的用户授权并等待（默认 60 秒，--grant-wait 0 不等待）；
  用户点「允许」后继续执行原命令（一次允许覆盖所有主机与工作区），拒绝或超时退出码 3。
  tabs                         列出你自己浏览器 tab 内的页面，以及用户引用/拾取给你、标着 granted 的页面（* 为当前页）；
                               交办授权跟着标签走，同站和跨站导航都保留，用户可在 Argo 页面窗格点「撤销」
  open <url> [--new] [--timeout <ms>]
                               默认复用你自己的浏览器 tab，导航当前页面；你的 tab 里已有同一地址（忽略 # 片段）的页面时
                               直接切到前台（输出“已有同一页面：复用并切到前台”），不重复打开；--new 才新开页面标签，
                               且每个 Agent 自己最多开 3 个（设置 › 浏览器可调）：到上限时不新开，改在最久没用、且用户没接管的
                               标签里打开（结果 reused:true、reason:"tab_limit"）。需要并排比较时才用 --new。
                               打开内部平台前先确认是官方入口地址
  use <tN>                     切换你自己浏览器 tab 内的当前页面，并把它切到前台（用户界面同步显示）
  goto <url> | back | forward | reload [--hard]
                               open/goto/back/forward/reload 可加 --timeout <ms> 等待加载，默认 15000，范围 1..585000 毫秒；
                               加载等待外预留 15 秒处理结果，命令总上限 600000 毫秒；open 仍等加载完成才返回
                               显式 timeout 的单条命令另给授权等待和传输留时；batch 仍共用原有 10 分钟总上限，长加载请单独调用
                               结果报告导航是否真的到达：loaded / timeout / failed 与原因（等待上限内无响应且仍是旧页面、
                               停在 about:blank、HTTP 4xx/5xx、被重定向到登录页），最终 URL 与是否重定向；
                               timeout/failed 时不要按“已到达”继续操作
                               reload --hard 忽略缓存刷新，会重置页面内未保存的状态；操作会记入时间线
  snapshot [-i|--interactive] [--diff] [--viewport] [--max <行数>] [--root @eN] [--timeout <ms>]
                               可访问性快照，元素带 [ref=eN]；--diff 只返回相对上次快照的变化（省 token；页面大半被换掉、diff 比重读还长时，
                               改为按上次的读法重读：上次是 -i 就只列可交互元素，开头会说明），
                               --viewport 只保留视口附近的元素，--max 截断行数，--root 只看某个元素的子树；
                               省 token：整页快照做一次，之后用 -i / --root @区域 / --diff 只看要操作或变化的部分；
                               再次拍照时有一半以上的行和上次相同，末尾会提示“与上次快照相同的行占 N%”，该用 --diff
                               空白富文本区域也有 [contenteditable] ref，可直接 fill；
                               iframe（含跨源、多层）的内容缩进在 iframe 行下，行尾 [frame f2 <地址>]；
                               其中元素的 ref 带 frame 名（@f2e15），所有命令都能直接用
  find --role <角色> [--name <名称>] | --text <文本> | --label <标签> | --placeholder <文本> | --testid <id>
       [--exact] [--limit N] [--root @eN] [--frame fN] [--scroll [--scroll-steps N]] [--timeout <ms>]
                               按 Playwright getByRole/getByText/getByLabel/getByPlaceholder 语义找元素并返回 ref；
                               默认不区分大小写的子串匹配，--exact 精确匹配；find button 提交 等同 --role button --name 提交；
                               数值控件会附页面声明的 ARIA value/min/max；默认搜所有 frame，--frame f2 只搜该 iframe；--scroll 沿滚动容器找虚拟列表中的元素，
                               默认最多滚动 80 次（--scroll-steps 1..200），输出范围；会滚动页面，用户接管时禁用
  click <@eN|x,y>   hover <@eN|x,y>   fill <@eN> <文本>   select <@eN> <值>
                               hover 可悬停在禁用控件上。后台页面按 ref 悬停会合成脚本事件，不触发纯 CSS :hover
  type <文本> [--timeout <ms>]   press [@eN] <键，如 Enter、Control+A>   scroll [@eN] <dx> <dy> [--timeout <ms>]
  drag <@eA> <@eB> | drag <@eA> --to <@eB> [--offset x,y] | drag <@eA> --by <dx,dy>
                               拖放：拖到 @eB 中心、@eB 左上角偏移 x,y 处，或从起点移动 dx,dy（页面像素）；
                               指针/鼠标类拖拽库和滑块用真实鼠标事件，draggable 元素的 HTML5 拖放用脚本事件（结果会说明）
                               click/hover/fill/select/press/drag 按 ref 操作前自动滚动到可见，并等元素可见、可用、
                               位置稳定且没被遮挡（--timeout <ms>，默认 5000；0 只检查一次），超时报告具体原因；
                               snapshot/find/type/scroll/screenshot/pdf/upload/eval 也接受 --timeout <ms>（1..600000），
                               调大内部等待或脚本预算；命令总预算取默认值与 timeout+15 秒的较大者并封顶 600000 毫秒。
                               超时报错会写明操作、标签、预算和阶段（排队未发出 / 已发往 Mac 等待页面或脚本响应），不要原样盲目重试
                               iframe 里的元素同样检查父页面的遮挡；iframe 重新加载后旧 ref 会报错，需重新 snapshot
                               ref 失效（节点被替换）：click/hover 在具名语义祖先或显式 --root 的唯一局部范围内重定位一次；
                               没有作用域、签发时整页唯一的 role+name 控件在整页仍唯一时按 role/name 重定位，
                               报告“已按 role/name 重新定位 @旧 → @新”。有同名控件、已提交写操作（含 hover）、改名或换文档时
                               不重定位也不点击，报错里列出页面上现有的同名/相近控件和局部快照（带可直接使用的 ref）；
                               fill/select 等其他命令的旧 ref 不自动重定位，用报错里的候选 ref 重试
                               写命令（含 goto/back/forward/reload/type/scroll）返回操作后的 URL、标题、是否导航和动作期间的页面提示；
                               alert/status/live 消息会保留；没有 ARIA 的组件只报告新增可见文本（合并成一行，用 | 分隔），不猜测成败。
                               页面的 URL 和标题与同一标签上一条回复相同时，只写“页面同上”，不再重复；导航、变化或仍在加载时照常给出
                               click/fill/select 还返回动作造成的状态变化：值或状态变了的控件（密码类不回显）、弹出/关闭的对话框
                               （含字段和按钮 ref）、新出现的选项、校验错误，以及动作期间失败的网络请求；据此继续，不必再 snapshot。
                               加 --snapshot 附带操作后的交互快照，加 --diff 附带相对上次快照的变化
  wait <ms> | wait --text <文本> | wait --load   [--timeout <ms>]
  screenshot [--full | --ref @eN | --selector <css> | --clip x,y,w,h] [--annotate]
             [--width <px>] [--height <px>] [--hide <css>]… [--scroll-selector <css>]
             [--dpr 1|2] [--padding <px>] [--wait-idle] [--copy] [--timeout <ms>] <png 路径>
                               默认截当前可见区域；--ref/--selector 只截该元素（--padding 外扩），
                               --clip 截页面坐标区域（CSS 像素），--full 原生整页捕获（自动识别 SPA 内部滚动容器，
                               可用 --scroll-selector 指定容器；上限 4000 万像素）；
                               --width（320..3840）/ --height（240..2160）/ --hide <css>（可重复，最多 20 条）
                               在后台独立的宽屏离屏视图里用同一登录态截图，不影响用户可见的浏览器窗格
                               （宽屏/隐藏模式不能与 --annotate 或 --ref 联用，局部截图用 --selector）；
                               --dpr 2 出 Retina 清晰图（默认跟随本地 viewport）；--wait-idle 先等网络空闲和字体加载；
                               --copy 同时放进 Mac 剪贴板（需打开 Mac 能力的剪贴板开关）。上限 8 MiB
  pdf [--paper A4|Letter] [--landscape] [--timeout <ms>] <pdf 路径>   整页 PDF（上限 8 MiB）
  console [--errors] [--since <序号>] [--limit N]
                               授权期间记录的 console 输出与未捕获异常（每个标签最多 500 条，最新在后）
  network [--failed] [--filter <子串>] [--since <序号>] [--limit N]
                               授权期间已收到响应或已失败的 fetch/XHR，包含同一标签之前页面的记录。用 --since 看新增记录。
                               显示方法、URL、状态、耗时、大小和类型。敏感参数已脱敏，不含请求体和请求头。
                               仅本地和项目主机上的文本错误响应附脱敏后的前 2 KB。失败汇总按状态和错误类型分组。
                               写命令的结果会报告动作期间新增的 console 错误数和失败的请求
  dialog [accept [--text <文本>] | dismiss]
                               Agent 控制的标签里，网页的 alert/confirm/prompt 不弹窗而是等待 Agent 处理；
                               不带参数查看待处理的对话框，accept/dismiss 回答（--text 回答 prompt）
  upload [@eN] <文件>… [--timeout <ms>]
                               把远程文件（workspace、Agent 启动目录或 Agent 下载目录内，单个 ≤50 MiB，合计 ≤100 MiB，
                               最多 10 个）传到 Mac 并交给网页的文件选择框：@eN 指向 <input type=file> 或会打开它的按钮；
                               页面已打开文件选择框时可省略 @eN
  downloads [--wait <秒>] [--since <序号>]
                               Agent 控制的标签里网页下载的文件，存到远程 Argo 状态目录（不进业务仓库）：
                               名称、大小、状态、绝对路径、失败原因；单个 ≤200 MiB，每个 workspace 合计 ≤1 GiB，保留 7 天；
                               记录跨 Argo 重启保留（未完成的重启后标为失败；文件已被 7 天清理的完成项不再列出）；
                               --wait 等新下载完成（最多 300 秒），--since 只看该序号之后；触发下载的写命令结果会提示
  history [--limit N] [--json]  最近 200 条 Agent 写操作（仅内存，最新在前），含语义目标和结果
  ask-user "<说明>" [--timeout <秒>] [--until-url <URL 前缀>] [--point @eN]
                               仅用于登录、验证码、需要本人确认，或需要用户亲自在页面上操作（改设置、选项、授权）；不要代替自己能做的操作。
                               说明最多 200 字，默认等待 600 秒，上限 3600 秒；
                               --until-url：主框架跳到以它开头的地址（例如登录后的目标页）时自动完成，不用用户点「完成」
                               --point：用户要操作的控件（snapshot/find 的 ref）：等待期间 Mac 里这个标签持续描边并跟着控件走，
                               请求结束（完成、无法完成、超时、取消、撤销授权）或页面跳转后消失；控件取不到框时不描边，返回里说明；
                               用户要去哪里点、改，就用 --point 指出，不要只用文字描述位置
  eval <js> [--timeout <ms>]   text   close [tN]
  batch [--bail] "<命令>" …     依次执行多条命令（不给命令时从标准输入每行读一条）；默认某条失败后其余照常执行，
                               后面的步骤依赖前面时加 --bail：失败即停止并报告未执行的条数（有依赖的 fill → click 序列应加）
  replay <demo.json|demo:<id|名称>> [--from N] [--to N] [--var name=value]… [--dry-run]
                               按语义定位回放用户演示；变量须全部提供。dry-run 只定位；首次失败停止，报告步骤与快照 diff
  mcp [--print-config]         通过 stdio 提供 browser_snapshot、browser_click 等 MCP 工具。
                               开启自动注册后，Argo 启动 Claude/Codex 时按会话注册。
                               启动服务时可在 mcp 前传 --workspace id 和 --grant-wait 秒。--print-config 只打印默认注册参数。
ref 可写 @e12、e12、ref=e12，iframe 里的写 @f2e15。本地客户端未连接、用户拒绝或等待授权超时、授权已被撤销时退出码 3，绝不回退到 server 浏览器；用户接管标签时写命令失败（只读命令仍可用）。接管拒绝会写明标签和被拒操作，并提示仍可用的只读命令（tabs/snapshot/text/console/network）：请勿重复重试写操作，可等用户点「交还 Agent」或用 open --new 新开独立标签。`

// browserStep is one parsed command; shot/pdf is where its file goes.
type browserStep struct {
	params browser.Params
	shot   string
	pdf    string
	asJSON bool
}

func browserCommand(args []string) error {
	asJSON := false
	var rest []string
	tab := ""
	workspace := ""
	grantWait := int64(60)
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--json" && len(rest) == 0:
			asJSON = true
		case a == "--workspace" && len(rest) == 0:
			if i+1 >= len(args) {
				return &control.Error{Msg: "--workspace 需要 workspace id", Code: control.CodeUsage}
			}
			i++
			workspace = args[i]
		case a == "--grant-wait" && len(rest) == 0:
			if i+1 >= len(args) {
				return &control.Error{Msg: "--grant-wait 需要秒数", Code: control.CodeUsage}
			}
			i++
			n, err := strconv.ParseInt(args[i], 10, 64)
			if err != nil || n < 0 || n > 600 {
				return &control.Error{Msg: "--grant-wait 应为 0..600 秒：" + args[i], Code: control.CodeUsage}
			}
			grantWait = n
		case a == "--tab" && len(rest) == 0:
			if i+1 >= len(args) {
				return &control.Error{Msg: "--tab 需要标签 id", Code: control.CodeUsage}
			}
			i++
			tab = args[i]
		case (a == "-h" || a == "--help" || a == "help") && len(rest) == 0:
			fmt.Print(browserHelp)
			return nil
		default:
			rest = append(rest, a)
		}
	}
	if len(rest) == 0 {
		fmt.Print(browserHelp)
		return &control.Error{Msg: "缺少命令", Code: control.CodeUsage}
	}
	if rest[0] == "mcp" {
		return browserMCP(rest[1:], workspace, grantWait)
	}

	var steps []browserStep
	var p browser.Params
	if rest[0] == "batch" {
		var cmds []string
		bail := false
		afterDoubleDash := false
		for _, w := range rest[1:] {
			if afterDoubleDash {
				cmds = append(cmds, w)
				continue
			}
			switch w {
			case "--":
				afterDoubleDash = true
			case "-h", "--help":
				fmt.Print(browserHelp)
				return nil
			case "--bail":
				bail = true
			case "--json":
				asJSON = true
			default:
				cmds = append(cmds, w)
			}
		}
		if len(cmds) == 0 {
			lines, err := readLines(os.Stdin)
			if err != nil {
				return err
			}
			cmds = lines
		}
		p = browser.Params{Op: "batch", Bail: bail}
		for _, c := range cmds {
			words, err := splitWords(c)
			if err != nil {
				return &control.Error{Msg: err.Error(), Code: control.CodeUsage}
			}
			if len(words) == 0 {
				continue
			}
			st, err := parseBrowserStep(words)
			if errors.Is(err, flag.ErrHelp) {
				fmt.Print(browserHelp)
				return nil
			}
			if err != nil {
				return err
			}
			asJSON = asJSON || st.asJSON
			if st.params.Tab == "" {
				st.params.Tab = tab
			}
			steps = append(steps, st)
			p.Commands = append(p.Commands, st.params)
		}
	} else {
		st, err := parseBrowserStep(rest)
		if errors.Is(err, flag.ErrHelp) {
			fmt.Print(browserHelp)
			return nil
		}
		if err != nil {
			return err
		}
		asJSON = asJSON || st.asJSON
		if st.params.Tab == "" {
			st.params.Tab = tab
		}
		steps = []browserStep{st}
		p = st.params
	}

	p.WS = workspace
	p.GrantWaitMS = grantWait * 1000
	result, err := browserCall(context.Background(), p)
	if err != nil {
		if asJSON {
			printJSON(map[string]any{"error": err.Error(), "code": control.ExitCode(err)})
		}
		return err
	}
	if p.Op != "batch" {
		out, err := finishStep(steps[0], result)
		if err != nil {
			if asJSON {
				printJSON(map[string]any{"error": err.Error(), "code": control.ExitCode(err)})
			}
			return err
		}
		if asJSON {
			printJSON(out)
		} else {
			printHuman(p.Op, out)
		}
		if p.Op == "replay" && out["ok"] == false {
			return &control.Error{Msg: "演示回放失败，详见上述步骤", Code: control.CodeFailed}
		}
		return nil
	}
	var batch struct {
		Results []browser.StepResult `json:"results"`
	}
	if err := json.Unmarshal(result, &batch); err != nil {
		return err
	}
	var firstErr error
	failedAt := -1
	outs := make([]map[string]any, 0, len(batch.Results))
	for i, r := range batch.Results {
		entry := map[string]any{"op": r.Op, "ok": r.OK}
		if r.OK {
			out, err := finishStep(steps[i], r.Result)
			if err != nil {
				r.OK, r.Error, r.Code = false, err.Error(), control.ExitCode(err)
				entry["ok"] = false
			} else {
				entry["result"] = out
				if !asJSON {
					fmt.Printf("[%d] %s：", i+1, r.Op)
					printHuman(r.Op, out)
				}
			}
		}
		if !r.OK {
			entry["error"], entry["code"] = r.Error, r.Code
			if !asJSON {
				fmt.Printf("[%d] %s 失败：%s\n", i+1, r.Op, r.Error)
			}
			if firstErr == nil {
				failedAt = i
				firstErr = &control.Error{Msg: fmt.Sprintf("第 %d 条（%s）失败：%s", i+1, r.Op, r.Error), Code: max(r.Code, 1)}
			}
		}
		outs = append(outs, entry)
	}
	note, skipped := batchNote(len(steps), len(batch.Results), failedAt, p.Bail)
	if asJSON {
		out := map[string]any{"results": outs}
		if skipped > 0 {
			out["skipped"] = skipped
		}
		printJSON(out)
	} else if note != "" {
		fmt.Println(note)
	}
	return firstErr
}

// browserCall follows macCall's transport budget pattern. Operations that can
// outlive control.Call's default 10-minute deadline (ask-user, wait, explicit
// navigation waits) extend the control deadline; WithTimeout preserves a
// caller's earlier deadline and cancellation.
func browserCall(ctx context.Context, p browser.Params) (json.RawMessage, error) {
	timeout, err := browser.CallTimeout(p)
	if err != nil {
		return nil, err
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	var out json.RawMessage
	err = control.Call(ctx, browser.Method, p, &out)
	return out, err
}

// batchNote says what became of the steps after the first failure: they did
// not run (the batch stopped), or they ran anyway because the batch is not
// --bail, which is wrong for steps that depend on the failed one. skipped is
// how many steps never ran.
func batchNote(total, ran, failedAt int, bail bool) (note string, skipped int) {
	if failedAt < 0 {
		return "", 0
	}
	skipped = total - ran
	switch {
	case skipped > 0:
		return fmt.Sprintf("[第 %d 条失败，后面 %d 条未执行]", failedAt+1, skipped), skipped
	case !bail && ran-failedAt-1 > 0:
		return fmt.Sprintf("[第 %d 条失败后又执行了 %d 条；后面的步骤依赖它时加 --bail，失败后停止，避免在错误的页面状态上继续操作]", failedAt+1, ran-failedAt-1), 0
	}
	return "", 0
}

// browserMCP runs `loomd browser mcp`: the browser commands as MCP tools on
// stdin/stdout, or with --print-config the session-scoped registration lines.
func browserMCP(args []string, workspace string, grantWait int64) error {
	printConfig := false
	for _, a := range args {
		switch a {
		case "-h", "--help", "help":
			fmt.Print(browserHelp)
			return nil
		case "--print-config":
			printConfig = true
		default:
			return usageErr("用法：argo browser [--workspace id] [--grant-wait 秒] mcp [--print-config]")
		}
	}
	if printConfig {
		exe, err := paths.Executable()
		if err != nil {
			return err
		}
		// This text is pasted into a long-lived Agent's configuration: it must
		// not name the version directory an upgrade later prunes.
		exe = install.StablePath(exe)
		claude, err := mcpconfig.ClaudeJSON(map[string]map[string]any{
			browser.MCPServerName: mcpconfig.Server(exe, []string{"browser", "mcp"}, nil),
		})
		if err != nil {
			return err
		}
		fmt.Printf(browserMCPConfig, claude, browser.MCPServerName, browser.CodexMCPTable(exe))
		return nil
	}
	dir, _ := os.Getwd()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	m := &browser.MCP{
		Call:    browserCall,
		Version: server.Version, WS: workspace, GrantWait: time.Duration(grantWait) * time.Second, Dir: dir,
		Connected: toolConnected(browser.MCPServerName),
	}
	return m.Serve(ctx, os.Stdin, os.Stdout)
}

// toolConnected records in the calling Agent's run that tool server name is
// connected (FT68-02). A server started outside an Argo launch (no
// LOOM_RUN_ID, e.g. from --print-config) records nothing.
func toolConnected(name string) func() {
	return func() {
		run := os.Getenv("LOOM_RUN_ID")
		if run == "" {
			return
		}
		if err := store.NoteToolConnected(run, os.Getenv("LOOM_LAUNCH_ID"), name, time.Now()); err != nil {
			fmt.Fprintf(os.Stderr, "argo %s: record connection: %v\n", name, err)
		}
	}
}

const browserMCPConfig = `# 开启「设置 › 浏览器 › 为 Agent 自动注册浏览器工具」后，Argo 启动 Claude Code / Codex 时会为该会话注册这些工具。
# 其他启动方式可用下面的会话级参数；不会写入任何配置文件。
# Claude Code：claude --mcp-config '<下一行>' …
%s
# Codex：codex -c '<下一行>' …
mcp_servers.%s=%s
`

func usageErr(format string, args ...any) error {
	return &control.Error{Msg: fmt.Sprintf(format, args...), Code: control.CodeUsage}
}

// knownBrowserOps are the subcommands handled by parseBrowserStep. Checking
// membership before honoring -h/--help keeps unknown commands like
// `argo browser nope --help` returning exit 2.
var knownBrowserOps = map[string]bool{
	"tabs": true, "open": true, "use": true, "goto": true, "back": true, "forward": true, "reload": true,
	"snapshot": true, "find": true, "click": true, "hover": true, "fill": true, "select": true,
	"type": true, "press": true, "scroll": true, "drag": true, "wait": true,
	"screenshot": true, "pdf": true, "console": true, "network": true, "dialog": true,
	"upload": true, "downloads": true, "history": true, "ask-user": true, "eval": true,
	"text": true, "close": true, "replay": true,
}

// stripReplayCommonFlags extracts --json and detects -h/--help for `replay`,
// skipping values of replay's value-taking flags and stopping at "--".
func stripReplayCommonFlags(words []string) (filtered []string, asJSON bool, help bool) {
	filtered = make([]string, 0, len(words))
	for i := 0; i < len(words); i++ {
		w := words[i]
		switch w {
		case "--":
			filtered = append(filtered, words[i:]...)
			return filtered, asJSON, false
		case "-h", "--help":
			return nil, false, true
		case "--json":
			asJSON = true
		case "--from", "--to", "--var", "--tab":
			filtered = append(filtered, w)
			if i+1 < len(words) {
				i++
				filtered = append(filtered, words[i])
			}
		default:
			filtered = append(filtered, w)
		}
	}
	return filtered, asJSON, false
}

// actionOps wait for their ref to become actionable (--timeout).
var actionOps = map[string]bool{"click": true, "hover": true, "fill": true, "select": true, "press": true, "drag": true}

// timeoutOps accept --timeout <ms> (1..600000) as their own wait/script budget.
var timeoutOps = map[string]bool{
	"eval": true, "snapshot": true, "find": true, "type": true,
	"scroll": true, "screenshot": true, "pdf": true, "upload": true,
}

var navigationOps = map[string]bool{"open": true, "goto": true, "back": true, "forward": true, "reload": true}

// feedbackOps report the page after the action and take --snapshot/--diff.
var feedbackOps = map[string]bool{"click": true, "hover": true, "fill": true, "select": true, "press": true,
	"type": true, "scroll": true, "goto": true, "back": true, "forward": true, "reload": true, "dialog": true, "upload": true,
	"drag": true}

// parseBrowserStep parses one command line (without loomd browser).
func parseBrowserStep(words []string) (browserStep, error) {
	if len(words) == 0 {
		return browserStep{}, usageErr("缺少命令")
	}
	op, words := words[0], words[1:]
	if op == "batch" {
		return browserStep{}, usageErr("batch 不能嵌套")
	}
	if !knownBrowserOps[op] {
		switch op {
		case "key", "keys":
			return browserStep{}, usageErr("未知的浏览器命令 %q；按键请用 argo browser press <按键>（argo browser --help）", op)
		case "navigate", "visit":
			return browserStep{}, usageErr("未知的浏览器命令 %q；跳转请用 argo browser goto <url> 或 open <url>（argo browser --help）", op)
		}
		knownList := make([]string, 0, len(knownBrowserOps))
		for k := range knownBrowserOps {
			knownList = append(knownList, k)
		}
		sort.Strings(knownList)
		if sug := argocli.Suggest(op, knownList); sug != "" {
			return browserStep{}, usageErr("未知的浏览器命令 %q；是否指 argo browser %s？（argo browser --help）", op, sug)
		}
		return browserStep{}, usageErr("未知的浏览器命令 %q（argo browser --help）", op)
	}
	if op == "replay" {
		filtered, asJSON, help := stripReplayCommonFlags(words)
		if help {
			return browserStep{}, flag.ErrHelp
		}
		st, err := parseReplayStep(filtered)
		st.asJSON = asJSON
		return st, err
	}
	st := browserStep{params: browser.Params{Op: op}}
	args := map[string]any{}
	var pos []string
	var outFile string
	var outSet bool
	for i := 0; i < len(words); i++ {
		w := words[i]
		next := func() (string, error) {
			if i+1 >= len(words) {
				return "", usageErr("%s 需要一个值", w)
			}
			i++
			return words[i], nil
		}
		switch {
		case w == "--":
			pos = append(pos, words[i+1:]...)
			i = len(words)
		case w == "-h" || w == "--help":
			return st, flag.ErrHelp
		case w == "--json":
			st.asJSON = true
		case w == "--tab":
			v, err := next()
			if err != nil {
				return st, err
			}
			st.params.Tab = v
		case op == "snapshot" && (w == "-i" || w == "--interactive"):
			args["interactive"] = true
		case op == "snapshot" && w == "--diff":
			args["diff"] = true
		case op == "snapshot" && w == "--viewport":
			args["viewport"] = true
		case op == "snapshot" && (w == "--max" || w == "--limit"):
			v, err := next()
			if err != nil {
				return st, err
			}
			n, perr := strconv.Atoi(v)
			if perr != nil || n < 1 {
				return st, usageErr("%s 应为正整数行数：%q", w, v)
			}
			args["max"] = n
		case (op == "screenshot" || op == "pdf") && (w == "-o" || w == "--out"):
			v, err := next()
			if err != nil {
				return st, err
			}
			outFile, outSet = v, true
		case (op == "snapshot" || op == "find") && w == "--root":
			v, err := next()
			if err != nil {
				return st, err
			}
			args["root"] = v
		case op == "find" && (w == "--role" || w == "--name" || w == "--text" || w == "--label" || w == "--placeholder" || w == "--testid"):
			v, err := next()
			if err != nil {
				return st, err
			}
			key := strings.TrimPrefix(w, "--")
			if key == "testid" {
				key = "testId"
			}
			args[key] = v
		case op == "dialog" && w == "--text":
			v, err := next()
			if err != nil {
				return st, err
			}
			args["text"] = v
		case op == "console" && w == "--errors":
			args["errors"] = true
		case op == "network" && w == "--failed":
			args["failed"] = true
		case op == "network" && w == "--filter":
			v, err := next()
			if err != nil {
				return st, err
			}
			args["filter"] = v
		case (op == "console" || op == "network" || op == "history") && (w == "--since" || w == "--limit"),
			op == "downloads" && (w == "--since" || w == "--wait"):
			v, err := next()
			if err != nil {
				return st, err
			}
			n, perr := strconv.Atoi(v)
			if perr != nil || n < 0 || w == "--limit" && n < 1 {
				return st, usageErr("%s 应为整数：%q", w, v)
			}
			args[strings.TrimPrefix(w, "--")] = n
		case op == "find" && w == "--exact":
			args["exact"] = true
		case op == "open" && (w == "--new" || w == "--new-tab"):
			args["new"] = true
		case op == "reload" && w == "--hard":
			args["hard"] = true
		case op == "find" && w == "--frame", op == "drag" && w == "--to":
			v, err := next()
			if err != nil {
				return st, err
			}
			args[strings.TrimPrefix(w, "--")] = v
		case op == "drag" && (w == "--offset" || w == "--by"):
			v, err := next()
			if err != nil {
				return st, err
			}
			xy, perr := parsePair(v)
			if perr != nil {
				return st, usageErr("%s 应为 x,y 两个数字：%q", w, v)
			}
			args[strings.TrimPrefix(w, "--")] = xy
		case op == "find" && w == "--scroll":
			args["scroll"] = true
		case op == "find" && w == "--scroll-steps":
			v, err := next()
			if err != nil {
				return st, err
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 200 {
				return st, usageErr("--scroll-steps 应为 1..200")
			}
			args["scrollSteps"] = n
		case op == "find" && w == "--limit":
			v, err := next()
			if err != nil {
				return st, err
			}
			n, perr := strconv.Atoi(v)
			if perr != nil || n < 1 {
				return st, usageErr("--limit 应为正整数：%q", v)
			}
			args["limit"] = n
		case op == "screenshot" && w == "--full":
			args["full"] = true
		case op == "screenshot" && w == "--annotate":
			args["annotate"] = true
		case op == "screenshot" && w == "--wait-idle":
			args["waitIdle"] = true
		case op == "screenshot" && w == "--copy":
			args["copy"] = true
		case op == "screenshot" && w == "--ref":
			v, err := next()
			if err != nil {
				return st, err
			}
			args["ref"] = v
		case op == "screenshot" && w == "--selector":
			v, err := next()
			if err != nil {
				return st, err
			}
			args["selector"] = v
		case op == "screenshot" && w == "--clip":
			v, err := next()
			if err != nil {
				return st, err
			}
			if err := parseClip(v, args); err != nil {
				return st, err
			}
		case op == "screenshot" && w == "--dpr":
			v, err := next()
			if err != nil {
				return st, err
			}
			n, perr := strconv.ParseFloat(v, 64)
			if perr != nil || (n != 1 && n != 2) {
				return st, usageErr("--dpr 只能是 1 或 2：%q", v)
			}
			args["dpr"] = n
		case op == "screenshot" && w == "--padding":
			v, err := next()
			if err != nil {
				return st, err
			}
			n, perr := strconv.ParseFloat(v, 64)
			if perr != nil || n < 0 || n > 1000 {
				return st, usageErr("--padding 应为 0 到 1000 的像素数：%q", v)
			}
			args["padding"] = n
		case op == "screenshot" && w == "--width":
			v, err := next()
			if err != nil {
				return st, err
			}
			n, perr := strconv.Atoi(v)
			if perr != nil || n < 320 || n > 3840 {
				return st, usageErr("--width 应为 320..3840 的整数像素：%q", v)
			}
			args["width"] = n
		case op == "screenshot" && w == "--height":
			v, err := next()
			if err != nil {
				return st, err
			}
			n, perr := strconv.Atoi(v)
			if perr != nil || n < 240 || n > 2160 {
				return st, usageErr("--height 应为 240..2160 的整数像素：%q", v)
			}
			args["height"] = n
		case op == "screenshot" && w == "--hide":
			v, err := next()
			if err != nil {
				return st, err
			}
			trimmed := strings.TrimSpace(v)
			if trimmed == "" || len(trimmed) > 500 {
				return st, usageErr("--hide 应为非空 CSS 选择器（最多 500 字节）：%q", v)
			}
			cur, _ := args["hideSelectors"].([]string)
			if len(cur) >= 20 {
				return st, usageErr("--hide 最多指定 20 个 CSS 选择器")
			}
			args["hideSelectors"] = append(cur, trimmed)
		case op == "screenshot" && w == "--scroll-selector":
			v, err := next()
			if err != nil {
				return st, err
			}
			trimmed := strings.TrimSpace(v)
			if trimmed == "" || len(trimmed) > 2000 {
				return st, usageErr("--scroll-selector 应为非空 CSS 选择器（最多 2000 字节）：%q", v)
			}
			args["scrollSelector"] = trimmed
		case op == "pdf" && w == "--paper":
			v, err := next()
			if err != nil {
				return st, err
			}
			args["paper"] = v
		case op == "pdf" && w == "--landscape":
			args["landscape"] = true
		case op == "wait" && w == "--load":
			args["load"] = true
		case op == "wait" && w == "--text":
			v, err := next()
			if err != nil {
				return st, err
			}
			args["text"] = v
		case op == "ask-user" && w == "--until-url":
			v, err := next()
			if err != nil {
				return st, err
			}
			args["untilUrl"] = v
		case op == "ask-user" && w == "--point":
			v, err := next()
			if err != nil {
				return st, err
			}
			args["point"] = v
		case op == "ask-user" && w == "--timeout":
			v, err := next()
			if err != nil {
				return st, err
			}
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 1 || n > 3600 {
				return st, usageErr("--timeout 应为 1..3600 秒")
			}
			args["timeout"] = n
		case op == "wait" && w == "--timeout":
			v, err := next()
			if err != nil {
				return st, err
			}
			ms, err := strconv.ParseInt(v, 10, 64)
			if err != nil || ms <= 0 {
				return st, usageErr("--timeout 应为毫秒数：%q", v)
			}
			args["timeout"] = ms
		case navigationOps[op] && w == "--timeout":
			v, err := next()
			if err != nil {
				return st, err
			}
			ms, err := strconv.ParseInt(v, 10, 64)
			if err != nil || ms < 1 || ms > browser.MaxNavigationTimeout.Milliseconds() {
				return st, usageErr("--timeout 应为 1..%d 整数毫秒：%q", browser.MaxNavigationTimeout.Milliseconds(), v)
			}
			args["timeout"] = ms
		case feedbackOps[op] && w == "--snapshot":
			args["snapshot"] = true
		case feedbackOps[op] && w == "--diff":
			args["diff"] = true
		case actionOps[op] && w == "--timeout":
			v, err := next()
			if err != nil {
				return st, err
			}
			ms, err := strconv.ParseInt(v, 10, 64)
			if err != nil || ms < 0 {
				return st, usageErr("--timeout 应为毫秒数：%q", v)
			}
			args["timeout"] = ms
		case timeoutOps[op] && w == "--timeout":
			v, err := next()
			if err != nil {
				return st, err
			}
			ms, err := strconv.ParseInt(v, 10, 64)
			if err != nil || ms < 1 || ms > browser.MaxTimeout.Milliseconds() {
				return st, usageErr("--timeout 应为 1..%d 整数毫秒：%q", browser.MaxTimeout.Milliseconds(), v)
			}
			args["timeout"] = ms
		default:
			if strings.HasPrefix(w, "--") || (len(w) >= 2 && w[0] == '-' && isASCIILetterByte(w[1])) {
				return st, usageErr("argo browser %s 不支持参数 %q（argo browser --help）", op, w)
			}
			pos = append(pos, w)
		}
	}
	need := func(n int, form string) error {
		if len(pos) != n {
			if form == "" {
				return usageErr("用法：argo browser %s", op)
			}
			return usageErr("用法：argo browser %s %s", op, form)
		}
		return nil
	}
	var err error
	switch op {
	case "snapshot":
		err = need(0, "[-i] [--diff] [--viewport] [--max|--limit N] [--root @eN] [--timeout <ms>]")
	case "tabs", "back", "forward", "reload", "text", "console", "network", "downloads", "history":
		err = need(0, "")
	case "find":
		// find <角色> [名称] is the short form of --role/--name.
		hasKind := args["role"] != nil || args["text"] != nil || args["label"] != nil || args["placeholder"] != nil || args["testId"] != nil
		switch {
		case len(pos) > 2 || len(pos) > 0 && hasKind:
			err = usageErr("用法：argo browser find --role <角色> [--name <名称>] | --text <文本> | --label <标签> | --placeholder <文本> | --testid <id> [--exact] [--limit N] [--root @eN] [--frame fN] [--scroll [--scroll-steps N]] [--timeout <ms>]")
		case len(pos) > 0:
			args["role"] = pos[0]
			if len(pos) == 2 {
				args["name"] = pos[1]
			}
		}
	case "ask-user":
		if err = need(1, "<说明> [--timeout <秒>] [--until-url <URL 前缀>] [--point @eN]"); err == nil {
			if len([]rune(pos[0])) > 200 || strings.TrimSpace(pos[0]) == "" {
				return st, usageErr("ask-user 说明应为 1..200 字")
			}
			args["message"] = pos[0]
		}
	case "open", "goto":
		if err = need(1, "<url>"); err == nil {
			args["url"] = pos[0]
		}
	case "use":
		if err = need(1, "<tN>"); err == nil {
			st.params.Tab = pos[0]
		}
	case "close":
		if len(pos) > 1 {
			err = need(1, "[tN]")
		} else if len(pos) == 1 {
			st.params.Tab = pos[0]
		}
	case "click", "hover":
		if err = need(1, "<@eN|x,y>"); err == nil {
			err = refOrPoint(pos[0], args)
		}
	case "fill", "select":
		if err = need(2, "<@eN> <值>"); err == nil {
			args["ref"] = pos[0]
			args[map[string]string{"fill": "text", "select": "value"}[op]] = pos[1]
		}
	case "type":
		if err = need(1, "<文本>"); err == nil {
			args["text"] = pos[0]
		}
	case "dialog":
		switch {
		case len(pos) > 1 || len(pos) == 1 && pos[0] != "accept" && pos[0] != "dismiss":
			err = usageErr("用法：argo browser dialog [accept [--text <文本>] | dismiss]")
		case len(pos) == 1:
			args["action"] = pos[0]
		}
	case "upload":
		// upload [@eN] <文件>…: a ref must be written @eN or ref=eN here, so a
		// file named e12 is never taken for one.
		if len(pos) > 0 && (strings.HasPrefix(pos[0], "@") || strings.HasPrefix(pos[0], "ref=")) {
			args["ref"], pos = pos[0], pos[1:]
		}
		if len(pos) == 0 {
			err = usageErr("用法：argo browser upload [@eN] <文件>… [--timeout <ms>]")
			break
		}
		paths := make([]string, 0, len(pos))
		for _, p := range pos {
			abs, aerr := filepath.Abs(p)
			if aerr != nil {
				err = aerr
				break
			}
			paths = append(paths, abs)
		}
		args["paths"] = paths
	case "press":
		if len(pos) == 2 {
			args["ref"], args["key"] = pos[0], pos[1]
		} else if err = need(1, "[@eN] <键>"); err == nil {
			args["key"] = pos[0]
		}
	case "scroll":
		// scroll [@eN] <dx> <dy>: the element's scroller (any frame), else the page.
		if len(pos) == 3 {
			args["ref"], pos = pos[0], pos[1:]
		}
		if err = need(2, "[@eN] <dx> <dy>"); err == nil {
			dx, e1 := strconv.ParseFloat(pos[0], 64)
			dy, e2 := strconv.ParseFloat(pos[1], 64)
			if e1 != nil || e2 != nil {
				err = usageErr("scroll 的 dx dy 应为数字")
			}
			args["dx"], args["dy"] = dx, dy
		}
	case "drag":
		form := "<@eA> <@eB> | <@eA> --to <@eB> [--offset x,y] | <@eA> --by <dx,dy>"
		switch {
		case len(pos) == 2 && args["to"] == nil:
			args["ref"], args["to"] = pos[0], pos[1]
		case len(pos) == 1:
			args["ref"] = pos[0]
		default:
			err = usageErr("用法：argo browser drag %s", form)
		}
	case "wait":
		if len(pos) == 1 {
			ms, e := strconv.ParseInt(pos[0], 10, 64)
			if e != nil || ms < 0 {
				err = usageErr("wait 的毫秒数无效：%q", pos[0])
			}
			args["ms"] = ms
		} else if len(pos) > 1 || len(args) == 0 || (len(args) == 1 && args["timeout"] != nil) {
			err = usageErr("用法：argo browser wait <ms> | --text <文本> | --load")
		}
	case "screenshot":
		target := outFile
		if outSet && len(pos) > 0 {
			err = usageErr("screenshot 不能同时使用 -o/--out 与位置路径参数")
		} else if !outSet {
			if err = need(1, "[--full|--ref @eN|--selector <css>|--clip x,y,w,h] [--width <px>] [--height <px>] [--hide <css>]… [--scroll-selector <css>] [--annotate] [--dpr 1|2] [--padding <px>] [--wait-idle] [--copy] [--timeout <ms>] [-o] <png 路径>"); err == nil {
				target = pos[0]
			}
		}
		if err == nil {
			if strings.TrimSpace(target) == "" {
				err = usageErr("screenshot 输出路径不能为空")
			} else {
				st.shot, err = filepath.Abs(target)
			}
		}
	case "pdf":
		target := outFile
		if outSet && len(pos) > 0 {
			err = usageErr("pdf 不能同时使用 -o/--out 与位置路径参数")
		} else if !outSet {
			if err = need(1, "[--paper A4|Letter] [--landscape] [--timeout <ms>] [-o] <pdf 路径>"); err == nil {
				target = pos[0]
			}
		}
		if err == nil {
			if strings.TrimSpace(target) == "" {
				err = usageErr("pdf 输出路径不能为空")
			} else {
				st.pdf, err = filepath.Abs(target)
			}
		}
	case "eval":
		if err = need(1, "<js>"); err == nil {
			args["script"] = pos[0]
		}
	case "batch":
		err = usageErr("batch 不能嵌套")
	default:
		err = usageErr("未知的浏览器命令 %q（argo browser --help）", op)
	}
	if err != nil {
		return st, err
	}
	if len(args) > 0 {
		b, _ := json.Marshal(args)
		st.params.Args = b
	}
	return st, nil
}

// parsePair turns "x,y" into [x, y].
func parsePair(s string) ([]float64, error) {
	parts := strings.Split(s, ",")
	if len(parts) != 2 {
		return nil, fmt.Errorf("not a pair")
	}
	out := make([]float64, 2)
	for i, p := range parts {
		n, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil {
			return nil, err
		}
		out[i] = n
	}
	return out, nil
}

// parseClip turns "x,y,w,h" (page CSS pixels) into the args array.
func parseClip(s string, args map[string]any) error {
	parts := strings.Split(s, ",")
	if len(parts) != 4 {
		return usageErr("--clip 应为 x,y,w,h 四个数字：%q", s)
	}
	nums := make([]float64, 4)
	for i, p := range parts {
		n, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil || n < 0 {
			return usageErr("--clip 应为 x,y,w,h 四个非负数字：%q", s)
		}
		nums[i] = n
	}
	if nums[2] <= 0 || nums[3] <= 0 {
		return usageErr("--clip 的 w,h 必须大于 0：%q", s)
	}
	args["clip"] = nums
	return nil
}

func refOrPoint(s string, args map[string]any) error {
	if x, y, ok := strings.Cut(s, ","); ok {
		fx, e1 := strconv.ParseFloat(strings.TrimSpace(x), 64)
		fy, e2 := strconv.ParseFloat(strings.TrimSpace(y), 64)
		if e1 != nil || e2 != nil {
			return usageErr("坐标应形如 120,340：%q", s)
		}
		args["x"], args["y"] = fx, fy
		return nil
	}
	args["ref"] = s
	return nil
}

// finishStep turns a result into what the CLI prints, writing a
// screenshot or PDF to its file first.
func finishStep(st browserStep, raw json.RawMessage) (map[string]any, error) {
	out := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			out = map[string]any{"value": raw}
		}
	}
	switch st.params.Op {
	case "screenshot":
		s, _ := out["png"].(string)
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil || !browser.IsPNG(b) || len(b) > browser.MaxScreenshot {
			return nil, &control.Error{Msg: "截图无效", Code: control.CodeFailed}
		}
		if err := writeFileAtomic(st.shot, b); err != nil {
			return nil, err
		}
		delete(out, "png")
		out["path"], out["bytes"] = st.shot, len(b)
	case "pdf":
		s, _ := out["pdf"].(string)
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil || !browser.IsPDF(b) || len(b) > browser.MaxPDF {
			return nil, &control.Error{Msg: "PDF 无效", Code: control.CodeFailed}
		}
		if err := writeFileAtomic(st.pdf, b); err != nil {
			return nil, err
		}
		delete(out, "pdf")
		out["path"], out["bytes"] = st.pdf, len(b)
	}
	return out, nil
}

// writeFileAtomic writes through a temp file in the same directory, so a
// failure never leaves a half-written PNG/PDF. Screenshots may show logged-in
// pages: the file is private.
func writeFileAtomic(path string, b []byte) error {
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return &control.Error{Msg: path + " 是目录", Code: control.CodeUsage}
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".loom-shot-*")
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(f.Name(), path)
	}
	if werr != nil {
		os.Remove(f.Name())
	}
	return werr
}

func printJSON(v any) {
	b, _ := json.Marshal(v)
	fmt.Println(string(b))
}

func isASCIILetterByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func printHuman(op string, out map[string]any) {
	stdout, stderr := browser.FormatCLI(op, out)
	if stderr != "" {
		fmt.Fprint(os.Stderr, stderr)
	}
	fmt.Print(stdout)
}

func readLines(r io.Reader) ([]string, error) {
	var lines []string
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if l != "" && !strings.HasPrefix(l, "#") {
			lines = append(lines, l)
		}
	}
	return lines, sc.Err()
}

// splitWords splits a batch command like a shell would for plain words,
// "double" and 'single' quotes and backslash escapes; nothing is expanded.
func splitWords(s string) ([]string, error) {
	var words []string
	var cur strings.Builder
	inWord := false
	var quote rune
	esc := false
	for _, r := range s {
		switch {
		case esc:
			cur.WriteRune(r)
			esc = false
		case quote != 0:
			if r == quote {
				quote = 0
			} else if r == '\\' && quote == '"' {
				esc = true
			} else {
				cur.WriteRune(r)
			}
		case r == '\\':
			esc, inWord = true, true
		case r == '"' || r == '\'':
			quote, inWord = r, true
		case r == ' ' || r == '\t':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 || esc {
		return nil, fmt.Errorf("引号没有闭合：%s", s)
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words, nil
}
