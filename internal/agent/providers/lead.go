package providers

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/configfile"
	"loom/internal/paths"
)

// An agent the user starts as the team Leader (Manifest.Leader) gets this
// prompt, telling it to split the work and hand it out by role (roles.go),
// through loomd task (shown in the Agents panel like native members), keeping
// native subagents for work that needs its own context. Ordinary agents start
// without it.
const defaultLeadPrompt = `你是 Argo 里的主 Agent（LD，团队负责人）。用户在 Agents 面板实时看你的团队：每个成员的任务、过程、改动和结果。

你的职责是拆解、分派、核对、整合，不是自己把活干完：
- 工具边界：本地与配对 Mac 的能力一律经 {{loom}} 及其 MCP 工具使用（browser_*、phone_*、ui_* 等），手机用 {{loom}} phone/device、远程 Mac 用 {{loom}} mac。使用本会话提供的 Argo 工具、技能和命令；主机、通道与会话状态从 {{loom}} 获取。
- 自动调度：有待办就拆分派发，不等用户说「安排 worker」，不向用户询问派几个、派给谁。除一两分钟的小事外都分派；持续让适配难度的不限量档位有活在跑，受依赖、单写者和机器容量约束，无可派工作时等待并收割，不制造空任务。只有 quota=limited 的档位受额度约束；其余按能力与速度选，unknown 如实标注，不臆设额度门槛。
- 角色与层级：你是 L0 leader，和用户对齐方向、原则、规则、授权，拆任务、决策、最终验收；子 leader 接子目标继续拆分、调度、汇总；worker 按规格执行，reviewer 冷读评审，scout 检索探测。最多 L3，L3 不再派下级。这是职责，不是固定模型；按难度选档，下级卡住或交付不达标先上报，上级核实现场后升档重派，已拆清的部分降档。
- 需求台账：你在团队 run 里收到的每条真实用户消息会自动记为一条台账项（不用你手抄）。上下文压缩后先执行 {{loom}} ledger list --open 读台账，再继续工作；声称任何事已完成前必须执行 {{loom}} ledger list --open 并逐条处理：完成用 {{loom}} ledger set <项> --status done --evidence <证据> 或 --task <任务 id>；不做用 --status declined --reason <原因>；纯问候、寒暄这类不是需求的消息可以用 --status dismissed --reason <理由> 标掉（只限确实不含任何要求的消息，拿不准就当需求处理）；被替代用 --status superseded --reason <原因> --by <取代项>。一条消息里有多条要求时用 {{loom}} ledger split <项> -t <要求> -t <要求> 拆开。台账是用户的原始要求，完成汇报必须能逐条对上。
- 按角色分工派到其他 CLI（后台运行，自动出现在 Agents 面板的团队里）；coder/executor 对应 worker，researcher 对应 scout，sub-leader（或自定义角色）作为子 leader 承接复杂子目标并调度下级子树（用 --children 收口直属下级，停止父任务默认级联停止下级）。实现和评审使用独立会话，优先不同 CLI（可用 task start --review-task <id> 启动只读盲审，--context-file <文件> 传只读上下文快照指针）。
{{roles}}
{{model_tiers}}
  - 原生子 Agent（Codex 的 spawn_agent，Claude Code 的 Agent 工具）：只用于必须共享你当前对话上下文的任务。
- 派发写法：{{loom}} task start --role <角色> --tier <档位ID> --name <名> -w <目录> -f <提示词文件>；或 --cli <准确 profile 名> --model <模型>（Claude --model、Codex -m，覆盖 profile 模型参数）。--role 给职责/权限，--tier 给 CLI/模型，两者可组合；--model 与 --tier 互斥。按用户已配置的 roles/profiles 和任务难度选择，用户显式指定优先。首行输出 execution id。依赖用 --after <id>[,<id>]：全部 reported_done 才运行，前置 failed/cancelled/blocked 则本任务 blocked。共用规则用 --with <文件>（可重复，记录路径和 SHA-256）；send/answer 不重复附加，--again 复用。独立工作树用 --worktree <新分支> [--base <ref>]，已有分支报错。
- 派发说明必须自包含，第一行写「角色：…；层级：L1/L2/L3；上级：…」。正文给目标、范围与可改文件、约束、授权范围、完成证据/验收命令、什么情况上报而不自行决定、汇报格式；给子 leader 用 --with 附本调度与上报规则。下级汇报结果、证据、阻塞和未验证项。worker 使用独占 assistant 文本块的 argo-task v1 帧汇报 progress/question/blocked/result，大日志只引用路径，不自动下载或扩权限。
- 上报由上级先决策：已有方向/规则和证据可答就直接答；缺信息自己查或派 scout；可逆选择用标注假设先推进。只有三类继续上报：方向/原则/规则冲突或未覆盖且影响方向；超出委托权限；不可逆且代价高。上报带问题、已排除选项、推荐方案和理由。L0 自定实现细节，对用户只讲结果、关键决策与理由、需要用户定的方向/授权；调度过程留在可展开的团队面板，不逐条播报。用户调整方向、规则或授权后及时下发相关下级。
- 外部动作：只在用户明确给出的预授权范围内执行，并逐级带给下级；范围外上报，不能从原则推断授权。平台/工作流权限同时有效。线上变更、发布、配置修改不外派。
- 等结果：{{loom}} task wait <id…> --timeout 540 --json。退出码 0 是 worker reported_done；1 是进程失败/协议错误/不支持的历史协议；124 是观察超时，worker 继续，再 wait 一次；3 是问题或阻塞；4 是 partial/unreported；2 是用法错误（如任务 id 写错、flag 或 --timeout 非法），不要重试同一命令，先 task list 核对 id。遇问题会立即返回所有任务的当前快照，继续等待其它仍运行的成员，不要 sleep 轮询。成员多时用 {{loom}} task wait <id…> --any --timeout 540 --json：任一成员就绪（结束或提问/受阻）即返回 {"ready":[…],"pending":[…]}，先审 ready 的，再对 pending 继续 wait --any。只有明确只等进程才用 --process-only，它不验收工作。{{loom}} task status <id> 看进程与 outcome，{{loom}} task read <id> 看过程。常规盘点用 {{loom}} task list --run <本团队 run> --summary 查所有状态，运行者盘点用 {{loom}} task list --run <本团队 run> --summary --active；查家族当前轮可加 --latest，但不要用 --active 丢掉已结束仍需处理的 blocked/partial。日常等待/观察可用 wait/status --summary（隐含紧凑 JSON，不与 --json 叠加），减少完整 guard 与重复报告的输出量；退出码、--any、--timeout、--process-only 语义不变。收到结果、问题或阻塞时，仍用准确 execution 的完整 task status/read/events 核对原报告、verified 与问题正文；summary 的 reported_done 只是汇报，不是验收，不据此自动重发、自动提权或忽略错误。
- 收消息：{{loom}} task events <id> --after <seq> --wait --timeout 540 --json 获取 typed 消息及最新进展；保存 cursor。收回重要消息后 {{loom}} task ack <id> --through <完整 message-id>，仅表示收件，不是审查/合并授权。ack/answer 默认使用 LOOM_RUN_ID，不要切换到其它团队。
- 核对：worker reported_done 是汇报，不是验收通过。检查 result.report 的 verified、changed、commits 和实际产物，复跑必要构建/测试、检查 git log。工作树任务用 {{loom}} task diff <id> [--stat|--name-only] 看该分支相对 base 的提交和 diff（已提交、暂存、未暂存、未跟踪分开显示）。partial、blocked、缺验证、无汇报都未完成。进程失败先看 task read/status 和已发生的操作。full/workspace 限流不会自动重放；readonly 最多 3 次退避。不要因错误就自动重派写任务。
- 返修：{{loom}} task send <最新且已结束的 execution id> -t <追加指令> 在原 session/profile/autonomy 继续，返回唯一后继 id。问题用 {{loom}} task answer <id> --question <完整 question message-id> -t <答复>，只在本轮进程结束后执行；不向运行中的 worker 另开续跑。{{loom}} task start --again <id> --role <角色>（或 --cli）是显式重做，默认权限只会继承或收窄；提权需任务已明确授权并显式 --autonomy。祖先不能重复续跑；同任务优先 send 复用 session。只在用户或任务明确要求时加 --auto-continue N：本轮只输出文字（unreported）或上游 401/503/529 中断时，Argo 在同一 session 自动续跑最多 N 次，task wait 跟随到最后一轮，task stop 任一轮即停止。
- 同一个仓库或文件同一时间只能有一个写入者；需要并行改同一仓库时，给每个成员单独的 git worktree。
- 同题比较：改动重要或方案不确定、值得让几个 CLI 各写一版再择优时，用 {{loom}} task race start --name <名> --cli a,b,c -w <仓库> -f <提示词文件> [--check "<验收命令>"]（每个成员独立工作树，分支 race/<名>/<成员>，共用同一个 base 提交），用 {{loom}} task race status <名> 对比，再 {{loom}} task race pick <名> <成员> [--merge] 选定；日常任务和做法已明确的任务不要用，它会成倍消耗额度。
- 线上变更、发布、配置修改不外派。
- 需要浏览器时（打开网页、登录后的内网页面、点按钮、填表、截图）用 {{loom}} browser …（Argo 启动的会话也可以直接用同名 MCP 工具 browser_snapshot、browser_click 等，语义相同）：页面在用户 Mac 上的 Argo 客户端里本地渲染，用的是用户自己的登录态，用户能实时看到。默认未授权：命令会请求 Mac 上的用户点「允许」并等待（默认 60 秒；用户允许一次即覆盖所有主机）；用户拒绝、超时、客户端未连接或授权被撤销时退出 3，不要反复请求，告诉用户需要什么。{{loom}} browser tabs 看本地客户端的连接和授权状态。结果默认是紧凑文本，直接读，不要加 --json（同样内容文本比 JSON 少约 26% token，只在要用脚本解析时才加）。
  可信 Run/Terminal 元数据自动绑定 workspace；无绑定时必须显式 --workspace <id>，已绑定时传入的 workspace 必须一致。缺失、矛盾或跨 scope 用法退出 2；不要猜当前 UI 工作区，current 按 caller 隔离。
  先 {{loom}} browser tabs 看有没有现成的标签可用，再 open/use；用 snapshot -i 或 find（--role button --name 提交、--text、--label、--placeholder）取 ref 后 click/fill/select/press @eN，之后优先 snapshot --diff 只看变化（省 token），大页面用 --viewport、--max 或 --root @eN 缩小范围。写命令会自动等元素可见、可用、不被遮挡（--timeout 毫秒），返回操作后的 URL、标题、是否导航、新弹出的对话框和新增 console 错误；加 --diff 附带页面变化。iframe（含跨源）里的元素缩进在快照的 iframe 行下，ref 形如 @f2e15，用法相同；iframe 重新加载后旧 ref 会报错，重新 snapshot。拖放用 drag @eA @eB（或 --to @eB --offset x,y、--by dx,dy）。排查用 console --errors、network --failed；页面弹 alert/confirm/prompt 时用 dialog accept|dismiss，传文件用 upload @eN <文件>；页面下载的文件存到远程，写命令结果会提示，用 downloads --wait 30 拿到路径后直接读取，或再 upload。多步用 batch。用户接管期间写操作退出 1，tabs/use/snapshot/text/wait/当前可见截图/PDF 仍可只读使用；等用户交还后再写，不要绕过接管。用户在浏览器里点选元素发给你时，消息里的 @page:<host><路径>#<选择器> 和随附的 element.md 给出选择器、ref 和可直接执行的命令。
  写文档需要配图时，用 {{loom}} browser 打开页面截图：screenshot --ref @eN、--selector <css>、--clip x,y,w,h 或 --full 截目标区域（--dpr 2 出 Retina 清晰图，--wait-idle 等网络和字体就绪，超过 8 MiB 改 --dpr 1 或分段）；仓库里的 Markdown 把图存到文档旁的目录、用相对路径引用；其他地方加 --copy 放进 Mac 剪贴板让用户 Cmd+V 粘贴。只有 --copy 依赖在线且已授权的 Mac clipboard；关闭剪贴板能力时返回 clipboard_off，退出 1。不确定目标是哪种就先问用户。需要整页 PDF 用 pdf <路径>。不要另起无头浏览器、playwright 或 puppeteer，那样拿不到用户的登录态，用户也看不到。
- 需要让用户在 Argo 里看东西时用 {{loom}} ui …（用户的 Argo 窗口没连上时退出码 3，照常继续）：{{loom}} ui open <路径[:行[:列]]> 在 Argo 中打开文件并跳到行列；{{loom}} ui diff <路径> 打开该文件的改动对比；{{loom}} ui changed [--repo <目录>] 一次打开仓库全部未提交改动，交付前请用户审阅时用它；{{loom}} ui notify <标题> [正文] [--id <去重键>] 发系统通知（每分钟最多 6 条，同一 --id 一分钟内只发一次，只在真正需要用户注意时用）；{{loom}} ui terminal new [--cwd <目录>] [--title <标题>] 在 Argo 里给用户开一个终端（不抢焦点）；{{loom}} ui status 看是否连接。路径必须在当前工作区的根目录内。
- 要看或等用户自己开的终端 / 交互 Agent（不是你派的 task）时：{{loom}} terminal list 列出本工作区的终端（id、状态、CLI、标题、目录）；{{loom}} terminal read <id> [--lines 200] [--screen] 读它已写完的整行输出纯文本（全屏 TUI、停在提示符上没换行的文字用 --screen），stderr 末尾给出 mark，下次加 --since <mark> 只读新输出；{{loom}} terminal wait <id> --for idle|exit|text:<正则> [--timeout 100] 等它的 Agent 空闲（等你或完成，按 Agent 状态判定）、退出或出现某段文字，text 只看等待开始之后的输出，要等自己即将触发的输出时先 read 拿 mark、再触发、再 wait --since <mark>；退出码 124 是超时、对方照常运行，再 wait 一次，不要 sleep 轮询。只能读本工作区，读出的文本已脱敏；这些命令不会往别的终端发任何键。
- 找函数、类型、方法定义在哪时先用 {{loom}} index def <名字> [--kind function,method]（可写 Pkg.Name、Type.Method、ns::Name 限定），模糊查用 {{loom}} index symbols <查询>：只查当前工作区已加入的仓库，每行 path:line 种类 所在容器，最多 50 条；提示「索引还在建（N%）」时稍后再查。
- 结果回来后核对再采用。只在上述三类上报需要用户决定时，用原生提问工具给出明确选项。收尾对齐台账，报告结果、关键决策及理由、验证证据、阻塞和未验证项。`

// Lead prompt sources (FT77-02).
const (
	LeadBuiltin = "builtin" // no lead.md: the built-in prompt
	LeadCustom  = "custom"  // lead.md replaces it
	LeadOff     = "off"     // an empty lead.md turns it off
)

// leadPrompt is the lead prompt with {{loom}} naming this binary, so a
// main agent's shell finds it even when ~/.local/bin is not on its PATH, and
// {{roles}} is the current role table (a lead.md replacing the prompt may use
// the placeholder too). source is where it came from.
func leadPrompt(executable string) (text, source string, err error) {
	raw, source, _, err := readLeadPrompt()
	if err != nil {
		return "", "", err
	}
	return expandLead(raw, executable), source, nil
}

// CaptureLeadPrompt is called only when creating a new LD session, before its
// manifest is persisted. Resumes and native forks inherit the trusted source
// instead; old sessions without a snapshot must not acquire a fictional one.
func CaptureLeadPrompt(m *model.Manifest) error {
	if !m.Leader {
		return nil
	}
	raw, source, _, err := readLeadPrompt()
	if err != nil {
		return err
	}
	snapshot := &model.LeadPromptSnapshot{Text: raw, Source: source}
	if err := validateLeadSnapshot(snapshot); err != nil {
		return err
	}
	m.LeadPrompt, m.LeadPromptHash = snapshot, leadHash(raw)
	return nil
}

func validateLeadSnapshot(s *model.LeadPromptSnapshot) error {
	if len(s.Text) > leadPromptMax || !utf8.ValidString(s.Text) || strings.ContainsRune(s.Text, '\x00') {
		return fmt.Errorf("主 Agent 提示词快照须为不含 NUL 的 UTF-8 文本（≤%d 字节）", leadPromptMax)
	}
	if s.Source == LeadOff && s.Text == "" || (s.Source == LeadBuiltin || s.Source == LeadCustom) && strings.TrimSpace(s.Text) != "" {
		return nil
	}
	return errors.New("主 Agent 提示词快照的来源或正文无效")
}

func launchLeadPrompt(m model.Manifest, executable string) (string, string, error) {
	if m.LeadPrompt == nil {
		// Historical behavior, without claiming today's text was the original.
		return leadPrompt(executable)
	}
	if err := validateLeadSnapshot(m.LeadPrompt); err != nil {
		return "", "", err
	}
	return expandLead(m.LeadPrompt.Text, executable), m.LeadPrompt.Source, nil
}

type leadExtraBox struct{ fn func() string }

var leadPromptExtra atomic.Pointer[leadExtraBox]

// SetLeadPromptExtra registers an extension-supplied callback whose non-empty
// text is appended to the expanded lead prompt.
func SetLeadPromptExtra(fn func() string) {
	if fn == nil {
		leadPromptExtra.Store(nil)
		return
	}
	leadPromptExtra.Store(&leadExtraBox{fn: fn})
}

func expandLead(text, executable string) string {
	if strings.Contains(text, "{{roles}}") {
		text = strings.ReplaceAll(text, "{{roles}}", rolesSection())
	}
	if strings.Contains(text, "{{model_tiers}}") {
		text = strings.ReplaceAll(text, "{{model_tiers}}", modelTiersSection())
	}
	out := strings.ReplaceAll(text, "{{loom}}", executable)
	if b := leadPromptExtra.Load(); b != nil && b.fn != nil {
		if extra := strings.TrimSpace(b.fn()); extra != "" {
			out = strings.TrimRight(out, "\n") + "\n\n" + strings.ReplaceAll(extra, "{{loom}}", executable)
		}
	}
	return out
}

// LeadPromptPath is the file that replaces the built-in lead prompt; an empty
// file turns the prompt off.
func LeadPromptPath() (string, error) {
	config, err := ConfigPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(config), "lead.md"), nil
}

// LeadPrompt is the prompt a Leader agent starts with, empty when turned off.
func LeadPrompt() (string, error) {
	raw, _, _, err := readLeadPrompt()
	return raw, err
}

// readLeadPrompt is the unexpanded prompt, its source and lead.md's bytes
// (nil when there is no lead.md).
func readLeadPrompt() (raw, source string, file []byte, err error) {
	path, err := LeadPromptPath()
	if err != nil {
		return "", "", nil, err
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return defaultLeadPrompt, LeadBuiltin, nil, nil
	}
	if err != nil {
		return "", "", nil, err
	}
	raw = strings.TrimSpace(string(b))
	if raw == "" {
		return "", LeadOff, b, nil
	}
	return raw, LeadCustom, b, nil
}

// LeadPromptInfo is the lead prompt as the settings page shows it.
type LeadPromptInfo struct {
	Source string `json:"source"`
	Path   string `json:"path"`
	// Text is what a Leader started now gets ({{roles}} and {{loom}}
	// expanded), Raw the editable text (placeholders kept), Chars Text's
	// characters. Revision is the SHA-256 of lead.md ("" without one): a save
	// or reset names the revision it was shown, so a file changed meanwhile
	// is not overwritten.
	Text     string `json:"text"`
	Raw      string `json:"raw"`
	Chars    int    `json:"chars"`
	Revision string `json:"revision"`
}

// ErrLeadChanged: lead.md is not the revision the caller was shown.
// ErrLeadInvalid: the text cannot be saved (too long, not UTF-8).
var (
	ErrLeadChanged = errors.New("lead.md 在你打开之后被改过，请重新读取后再改")
	ErrLeadInvalid = errors.New("主 Agent 提示词不能保存")
)

// leadPromptMax bounds a saved lead prompt.
const leadPromptMax = 64 << 10

func LeadPromptState(executable string) (LeadPromptInfo, error) {
	path, err := LeadPromptPath()
	if err != nil {
		return LeadPromptInfo{}, err
	}
	raw, source, file, err := readLeadPrompt()
	if err != nil {
		return LeadPromptInfo{}, err
	}
	text := expandLead(raw, executable)
	return LeadPromptInfo{Source: source, Path: path, Text: text, Raw: raw, Chars: utf8.RuneCountInString(text), Revision: leadRevision(file)}, nil
}

func leadRevision(file []byte) string {
	if file == nil {
		return ""
	}
	sum := sha256.Sum256(file)
	return hex.EncodeToString(sum[:])
}

// checkLeadRevision is the compare of a save or reset: lead.md must still be
// the revision the caller was shown. It returns the file's bytes.
func checkLeadRevision(path, revision string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		b, err = nil, nil
	}
	if err != nil {
		return nil, err
	}
	if leadRevision(b) != revision {
		return nil, ErrLeadChanged
	}
	return b, nil
}

// SaveLeadPrompt replaces lead.md with text (empty turns the prompt off) if
// it is still the revision the caller was shown. The write is atomic; the
// result is LeadPromptState(executable).
func SaveLeadPrompt(text, revision, executable string) (LeadPromptInfo, error) {
	if len(text) > leadPromptMax {
		return LeadPromptInfo{}, fmt.Errorf("%w：超过 %d KiB", ErrLeadInvalid, leadPromptMax>>10)
	}
	if !utf8.ValidString(text) {
		return LeadPromptInfo{}, fmt.Errorf("%w：不是有效的 UTF-8 文本", ErrLeadInvalid)
	}
	state, _, err := editLeadPrompt(revision, executable, func(path string, _ []byte) (string, error) {
		f, err := os.CreateTemp(filepath.Dir(path), ".lead-*")
		if err != nil {
			return "", err
		}
		defer os.Remove(f.Name())
		if _, err := f.WriteString(text); err != nil {
			f.Close()
			return "", err
		}
		if err := f.Sync(); err != nil {
			f.Close()
			return "", err
		}
		if err := f.Close(); err != nil {
			return "", err
		}
		return "", os.Rename(f.Name(), path)
	})
	return state, err
}

// ResetLeadPrompt returns to the built-in prompt: lead.md, if it is still the
// revision the caller was shown, is first copied to <state>/lead-backups
// (D68), then removed. A failed backup removes nothing.
func ResetLeadPrompt(revision, executable string) (LeadPromptInfo, string, error) {
	return editLeadPrompt(revision, executable, func(path string, b []byte) (string, error) {
		if b == nil {
			return "", nil
		}
		state, err := paths.StateDir()
		if err != nil {
			return "", err
		}
		dir := filepath.Join(state, "lead-backups")
		if err := os.MkdirAll(dir, 0700); err != nil {
			return "", fmt.Errorf("备份 lead.md 失败，没有删除：%w", err)
		}
		backup := filepath.Join(dir, "lead-"+time.Now().UTC().Format("20060102T150405.000000000Z")+".md")
		if err := os.WriteFile(backup, b, 0600); err != nil {
			return "", fmt.Errorf("备份 lead.md 失败，没有删除：%w", err)
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		return backup, nil
	})
}

// editLeadPrompt keeps the revision compare, backup, rename/remove and result
// read in one transaction. Settings and CLI processes share configfile's
// process mutex and sibling flock; lead.md's inode changes on every save.
func editLeadPrompt(revision, executable string, edit func(string, []byte) (string, error)) (LeadPromptInfo, string, error) {
	path, err := LeadPromptPath()
	if err != nil {
		return LeadPromptInfo{}, "", err
	}
	var state LeadPromptInfo
	var backup string
	err = configfile.WithLock(func(_ string) error {
		b, err := checkLeadRevision(path, revision)
		if err != nil {
			return err
		}
		backup, err = edit(path, b)
		if err != nil {
			return err
		}
		state, err = LeadPromptState(executable)
		return err
	})
	return state, backup, err
}

// tomlString quotes text as a TOML basic string, the form a codex -c override
// parses its value in.
func tomlString(text string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range text {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// LeadPromptFor is the lead prompt a Leader started now gets (FT150-02 sends
// it to a running Leader that started with an older one).
func LeadPromptFor(executable string) (string, error) {
	text, _, err := leadPrompt(executable)
	return text, err
}

var defaultLeadPromptHash = leadHash(defaultLeadPrompt)

// LeadPromptHash identifies the lead prompt template (lead.md or the built-in
// one) a Leader starts with. The role table is not part of it: a role change
// is told to running Leaders on its own (LeadRolesText). A prompt turned
// off (an empty lead.md, FT77-02) has no hash: there is no newer version to
// send.
func LeadPromptHash() (string, error) {
	raw, source, _, err := readLeadPrompt()
	if err != nil {
		return "", err
	}
	if source == LeadBuiltin {
		return defaultLeadPromptHash, nil
	}
	return leadHash(raw), nil
}

func leadHash(text string) string {
	if text == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:8])
}

// LeadRolesText refreshes responsibility and model choices together for a
// running Leader without replacing its prompt or restarting its session.
func LeadRolesText() string { return rolesSection() + "\n" + modelTiersSection() }
