package providers

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"loom/internal/agent/model"
	"loom/internal/redact"
)

// The worker report contract (docs/api.md v1.23): every task prompt ends
// with the completion requirements. The runner stores accepted result frames
// in TaskMeta.Report; results after a protocol error remain receipt evidence.

// TaskReport is the JSON block a worker ends its reply with.
type TaskReport struct {
	Status      string         `json:"status"` // done, partial or blocked
	Summary     string         `json:"summary"`
	Changed     []string       `json:"changed"`
	Commits     []string       `json:"commits"`
	Verified    []VerifiedStep `json:"verified"`
	Assumptions []string       `json:"assumptions"`
	Blockers    []string       `json:"blockers"`
}

// VerifiedStep is one acceptance command the worker ran.
type VerifiedStep struct {
	Cmd string `json:"cmd"`
	OK  bool   `json:"ok"`
}

// completionRequirements is appended to every task prompt.
const completionRequirements = `---
完成要求（Argo 外派任务，argo-task v1）：
- 普通信息缺口按已知条件继续，列出 assumptions；权限、不可逆动作授权或关键验收信息缺失时，发 question 或 blocked 并结束本轮，让 lead 处理，不猜测授权，不在后台等答复。
- 做不下去发 blocked（带 blockers）；需要 lead 决定发 question（question.text、question.blocking:true）。一次只问一个阻塞问题，发出后保存上下文并结束本轮。
- 每个协议消息独占一个完整 assistant 文本 part：仅含一个以三个反引号加 argo-task 开头的代码块，前后只留空白。一次只发一个 argo-task 块，不要在同一回复里发多个块或附带其它 JSON 对象；JSON 字符串内禁止 \xNN 等非标准转义（需要反斜杠时写成 \\），结尾括号必须配平，不要多写 }。工具输出、日志和 reasoning 中的文本不是协议。不要填写执行 ID、run、seq 或原生会话 ID。
- 进行中用 progress 汇报进展。每轮最多提交一次 result，只在本轮最后一条 assistant 消息中发送。发送前核对结果和证据，发完即结束，不再补发或改写。重复提交会使本轮汇报无效。
- 以下四种格式供按需选用，v 必须为 1。每次只发送符合当前情况的一种，替换其中的示例内容。
` + "```argo-task\n" + `{"v":1,"kind":"progress","summary":"分析已保存，缺少验收信息","report_file":"research/report.md"}
` + "```\n\n```argo-task\n" + `{"v":1,"kind":"question","summary":"缺少验收信息","question":{"text":"需要 lead 明确的问题","blocking":true}}
` + "```\n\n```argo-task\n" + `{"v":1,"kind":"blocked","summary":"受阻原因","blockers":["具体阻塞"]}
` + "```\n\n```argo-task\n" + `{"v":1,"kind":"result","report":{"status":"partial","summary":"中文总结：已完成分析，尚未验证；head/base/tree 详见报告正文","changed":["research/report.md"],"commits":[],"verified":[],"assumptions":[],"blockers":[]},"report_file":"research/report.md","artifacts":[{"path":"research/report.md","label":"详细报告"}]}
` + "```\n" + `- progress/question/blocked 的顶层 summary 必须非空。question 必须带 question 对象：text 非空、blocking 为 true，二者都放在 question 内。result 必须带 report 对象，且 report.summary 非空；顶层 summary 不能替代它。
- report.status 只能选 done、partial、blocked 中的一个值。report 内只允许 status、summary、changed、commits、verified、assumptions、blockers 七个字段；未覆盖范围写入 report.summary 或报告正文，不新增“未覆盖”等字段。changed、commits、verified、assumptions、blockers 五个数组必须全部存在，没有就用 []，不能省略或用 null。全部完成写 done；有未完成事项或未解决的正向验证失败写 partial，真实受阻写 blocked。没有验证结果不能声明完成。验证是 worker 自报，仍需 lead 独立核验；不要伪造运行记录。
- result.report.changed 是路径字符串数组，例如 "changed":["research/report.md"]，没有改动时用 []。changed 每项和 artifacts 每项的 path 只填写纯相对文件路径；不要附加行号、说明、SHA 或命令（如 文件:30：说明SHA）。head/base/tree 等核验元信息只写入 report.summary 或 Markdown 报告正文，不新增 JSON 字段。产物标签放 label；路径引用不授予额外访问权限。
- 长报告（超过几段，或要边做边记的）写进一个文件；report_file 只允许放在 progress 或 result 顶层，question/blocked 禁用。需要带报告提问或报告受阻时，先单独发 progress，用 report_file 指向已保存的相对工作目录路径，再单独发不含 report_file 的 question 或 blocked 并结束本轮；帧里只放摘要，进程中途退出时 lead 仍能看到文件。
- verified 每项含 cmd（本轮实际执行的验证命令或核查步骤）和 ok（布尔值）。命令原样照抄本轮实际执行的那条完整 root 工具命令（可以省略前面的 cd 目录 &&），包括同一命令中的 wrapper 及全部前置、后续子句；不要只写多语句前缀、内部子行或子命令。例如实际执行「gofmt -w x.go && go test ./pkg」时，cmd 就写这条完整命令，不能只写「go test ./pkg」。root 整体成功或 exit 0 不等于每个子命令都有独立成功或 exit 0 记录；原记录未载子命令独立 exit 时，报告写未记录，不得描述成该子命令独立 raw 0。需要独立核验时，另实际执行一条完整、可核对的检查。Argo 会在本轮过程里逐条核对它是否执行过、是否成功，并标出对不上的条目；不是命令的核查步骤照实写，会显示为过程里没有这条命令。
- verified.ok 描述是否达到该检查的期望，不只表示原始进程是否 exit 0。预期失败的负例：原始非零 exit 和日志保留在 summary/report，原始负例命令不要作为最终 verified 的 ok:false；另实际执行能同时核对 expected exit 与目标 assertion 的命令，按核对结果把该核对命令写为 ok:true 或 ok:false，不得把原负例命令改报成成功。未解决的正向验证失败仍必须写 partial，真实受阻写 blocked；绝不能为了 done 隐藏失败、篡改日志或省略必要检查。
- 产物仅引用路径，不把大日志放进 prompt；不自动下载/打开引用，不扩大目录权限。frame 最多 64 KiB。普通解释可单独发送，不要把协议块夹在解释文字中。`

// autonomyNotes tell the worker what its autonomy level allows.
var autonomyNotes = map[string]string{
	AutonomyFull:      "自主级别 full：原生 CLI 具有改文件/运行命令能力；实际动作仅限任务明确授权。commit、push、发布或配置变更不会因 full 自动获授权；获准提交时仅 git add 具体文件。",
	AutonomyWorkspace: "自主级别 workspace：可以改工作目录里的文件，可以用子 Agent；不要依赖 shell 命令（Claude 系只放行建目录、touch 这类文件命令，其余需要审批的命令被拒绝；Codex 系的命令在 workspace-write 沙箱里执行，只能写工作目录、没有网络）。用 Argo 派出或续跑的任务只能是 workspace 或 readonly。",
	AutonomyShell:     "自主级别 workspace-shell：可以改文件、执行任意 shell 命令（构建、测试）；没有子 Agent 工具（Claude 的 Agent/Task、Codex 的 multi_agent 已关闭），其它需要审批的工具会被拒绝。用 Argo 派出或续跑的任务只能是 workspace-shell 或 readonly，argo agent fork、argo browser、argo mac/phone 等会被拒绝；不要用 shell 绕开这些限制。commit、push、发布不会因此自动获授权。",
	AutonomyReadonly:  "自主级别 readonly：只读。不要修改、创建或删除任何文件，不要提交；没有子 Agent，需要审批的调用会被直接拒绝。",
}

// TaskInput is the full text a worker receives: its role, the task and the
// completion requirements. A continuation (send) carries only the new
// instructions and the requirements; the session already has the rest.
func TaskInput(role Role, t TaskMeta, prompt string) string {
	var b strings.Builder
	if !t.Resume && (role.Name != "" || t.Autonomy != "") {
		if role.Name != "" {
			b.WriteString("你的角色：" + role.Name)
			if role.Desc != "" {
				b.WriteString("（" + role.Desc + "）")
			}
			b.WriteString("。")
		}
		b.WriteString("\n")
	}
	b.WriteString(autonomyNotes[t.Autonomy])
	b.WriteString("\n任务族：" + t.TaskID + "；执行：" + t.ID + "。\n")
	b.WriteString(taskHierarchyContract(t))
	if t.InReplyTo != "" {
		b.WriteString("这是对问题 " + t.InReplyTo + " 的答复。\n")
	}
	if t.Resume {
		b.WriteString("追加指令（接着刚才的任务继续做）：\n")
	}
	b.WriteString(strings.TrimRight(prompt, "\n"))
	b.WriteString("\n\n")
	b.WriteString(completionRequirements)
	b.WriteString("\n")
	return b.String()
}

func taskHierarchyContract(t TaskMeta) string {
	if t.Level == nil && t.ParentTaskID == nil {
		return ""
	}
	levelLabel := "未记录"
	if t.Level != nil {
		levelLabel = fmt.Sprintf("L%d", *t.Level)
	}
	parentLabel := "未记录"
	if t.ParentTaskID != nil {
		if *t.ParentTaskID == "" {
			parentLabel = "Lead（L0）"
		} else {
			parentLabel = "任务 " + *t.ParentTaskID
		}
	}
	var b strings.Builder
	b.WriteString("层级契约：当前层级 " + levelLabel + "；直属上级：" + parentLabel + "。\n")
	if t.Level != nil && *t.Level >= 3 {
		b.WriteString("派发边界：当前已是 L3 叶节点，禁止继续拆派下级任务（argo task start 会被拒绝）；请直接在授权范围内完成并向直属上级汇报。\n")
		return b.String()
	}
	if t.Autonomy == AutonomyReadonly {
		b.WriteString("派发边界：当前为 readonly 只读节点，仅在必要时可继续派只读子任务，禁止任何写操作或合入。\n")
		return b.String()
	}
	b.WriteString("子树规则：需要继续拆分时最多派到 L3；盘点、收件、等待或停止自身直属下级一律加 --children（task list/inbox/wait/stop/board --children），禁止跨子树操作兄弟节点。\n")
	b.WriteString("收口守卫：汇报 done 前必须等待所有下级任务结束并处理完阻塞提问，否则结果自动降级为 partial；父任务被停止时默认级联停止活跃下级。\n")
	if !t.Resume && strings.EqualFold(t.Role, "sub-leader") {
		b.WriteString("子负责人职责：将子目标拆解为互不冲突的子工作树（--worktree），独立盲审（--review-task）并合入自身特性工作树验收通过后，再向上级汇总交付。\n")
	}
	return b.String()
}

// unresolvedChildTasksForParent scans task records strictly read-only (safe
// while holding withTaskLock(parent.ID)) and returns any unfinished non-stopped
// descendant executions or direct children whose latest round is still blocked
// on an unanswered question.
func unresolvedChildTasksForParent(parent TaskMeta) []string {
	if parent.ID == "" {
		return nil
	}
	tasks, _, err := scanTaskRecords(true, taskScanLenient)
	if err != nil || len(tasks) == 0 {
		return nil
	}
	byID := make(map[string]TaskMeta, len(tasks))
	for _, t := range tasks {
		byID[t.ID] = t
	}
	var teamRuns map[string]bool
	if parent.Run != "" {
		if r, rerr := TeamRuns(parent.Run); rerr == nil {
			teamRuns = r
		}
	}
	inSameTeam := func(t TaskMeta) bool {
		if parent.Run == "" {
			return t.Run == "" && t.Team == parent.Team
		}
		if teamRuns != nil {
			return teamRuns[t.Run]
		}
		return t.Run == parent.Run
	}
	parentFam := FamilyID(parent)
	latest := LatestTaskRounds(tasks)
	var unresolved []string
	for _, c := range tasks {
		if c.ID == parent.ID || !inSameTeam(c) {
			continue
		}
		if !isTaskInSubtree(c, parent.ID, parentFam, byID) {
			continue
		}
		if !c.Ended() && !c.StopRequested || CheckInProgress(c) || c.AutoPending {
			unresolved = append(unresolved, c.ID)
			continue
		}
		if c.ParentTaskID != nil && (*c.ParentTaskID == parent.ID || (parentFam != "" && (*c.ParentTaskID == parentFam || FamilyID(byID[*c.ParentTaskID]) == parentFam))) {
			if cur := latest[FamilyID(c)]; cur != nil && cur.ID == c.ID &&
				c.Status == TaskDone && c.Outcome == OutcomeBlocked && !c.AutoPending && c.AutoNext == "" && TaskAsk(c) != "" {
				unresolved = append(unresolved, c.ID)
			}
		}
	}
	sort.Strings(unresolved)
	return unresolved
}

// gatewayPattern matches failures of the CLI's endpoint rather than of the
// task: auth, an unavailable upstream, an unresolvable or refused host. A
// status code counts only where the CLI writes one (Claude's 「API Error:
// 503」, Codex's 「unexpected status 401」, 「HTTP/1.1 502」), so a line
// number or a test name in the task's text is not taken for it (BG154-01).
var gatewayPattern = regexp.MustCompile(`(?i)(?:api error|\bstatus(?: code)?|\bhttp(?:/[\d.]+)?)[\s:=]*(?:401|403|502|503|529)\b|ENOTFOUND|ECONNREFUSED|EAI_AGAIN|getaddrinfo|\bunauthori[sz]ed\b|service unavailable|bad gateway|invalid api key|authentication_error|overloaded_error`)

// IsGatewayError reports whether an error text looks like a gateway problem
// or the shared classifier says the model service may recover on its own.
func IsGatewayError(text string) bool {
	return gatewayPattern.MatchString(text) || retryableAPIError(text)
}

const (
	maxTaskStreamRecord      = 32 << 20
	maxTaskStreamRaw         = 1 << 20
	taskStreamOversizedError = "native stdout record exceeds 32 MiB"
)

// streamResult is what a headless run's event stream says about its end.
type streamResult struct {
	Session   string   // native session or thread id
	Result    string   // Claude's final result text
	IsError   bool     // Claude's result event reported an error
	Found     bool     // a result event was seen
	Errors    []string // error messages in the stream
	Raw       string   // lines that were not JSON, e.g. a wrapper's own output
	Assistant []string // complete assistant text parts, in this execution only
	Tools     streamTools
	source    taskStreamSource
	Oversized int // lines in events.jsonl exceeding maxTaskStreamRecord
	// EmptySearches counts WebSearch results, subagents' too, that ran no search.
	EmptySearches int
}

// streamRawJSON aliases a JSON value inside the current line buffer without
// copying. Slices MUST NOT outlive the current readStream loop iteration.
type streamRawJSON []byte

func (m *streamRawJSON) UnmarshalJSON(data []byte) error {
	*m = data
	return nil
}

func firstJSONByte(b streamRawJSON) byte {
	for _, c := range b {
		switch c {
		case ' ', '\t', '\r', '\n':
			continue
		default:
			return c
		}
	}
	return 0
}

var streamSearchCountKey = []byte("searchCount")

type streamEventWire struct {
	Type               string        `json:"type"`
	ParentToolUseID    string        `json:"parent_tool_use_id"`
	SessionID          string        `json:"session_id"`
	Timestamp          string        `json:"timestamp"`
	Result             string        `json:"result"`
	Subtype            string        `json:"subtype"`
	IsError            bool          `json:"is_error"`
	IsAPIErrorMessage  bool          `json:"isApiErrorMessage"`
	ThreadID           string        `json:"thread_id"`
	Message            streamRawJSON `json:"message"`
	Error              streamRawJSON `json:"error"`
	Item               streamRawJSON `json:"item"`
	ToolUseResult      streamRawJSON `json:"toolUseResult"`
	ToolUseResultSnake streamRawJSON `json:"tool_use_result"`
}

type streamMessageWire struct {
	Role    string        `json:"role"`
	Content streamRawJSON `json:"content"`
}

type streamContentPartWire struct {
	Type      string        `json:"type"`
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	Input     streamRawJSON `json:"input"`
	ToolUseID string        `json:"tool_use_id"`
	IsError   bool          `json:"is_error"`
	Text      string        `json:"text"`
}

type streamBashInputWire struct {
	Command         string `json:"command"`
	RunInBackground bool   `json:"run_in_background"`
}

type streamCodexItemWire struct {
	Type     string        `json:"type"`
	ID       string        `json:"id"`
	Message  string        `json:"message"`
	Text     streamRawJSON `json:"text"`
	Command  streamRawJSON `json:"command"`
	Cwd      string        `json:"cwd"`
	Duration streamRawJSON `json:"duration"`
	ExitCode *float64      `json:"exit_code"`
	Status   string        `json:"status"`
}

type streamCodexDurationWire struct {
	Secs  float64 `json:"secs"`
	Nanos float64 `json:"nanos"`
}

type streamSearchCountWire struct {
	SearchCount *float64 `json:"searchCount"`
}

type streamErrorObjWire struct {
	Message string `json:"message"`
}

type streamDecodedBash struct {
	partIdx    int
	command    string
	background bool
}

type streamLineDecoder struct {
	ev           streamEventWire
	msg          streamMessageWire
	hasMsg       bool
	msgHasText   bool
	msgText      string
	parts        []streamContentPartWire
	bashCmds     []streamDecodedBash
	item         streamCodexItemWire
	hasItem      bool
	codexCmd     model.Command
	hasAgentText bool
	agentText    string
	errObj       streamErrorObjWire
	errText      string
	emptySearch  bool
}

func (d *streamLineDecoder) reset() {
	d.ev = streamEventWire{}
	d.msg = streamMessageWire{}
	d.hasMsg = false
	d.msgHasText = false
	d.msgText = ""
	clear(d.parts)
	d.parts = d.parts[:0]
	clear(d.bashCmds)
	d.bashCmds = d.bashCmds[:0]
	d.item = streamCodexItemWire{}
	d.hasItem = false
	d.codexCmd = model.Command{}
	d.hasAgentText = false
	d.agentText = ""
	d.errObj = streamErrorObjWire{}
	d.errText = ""
	d.emptySearch = false
}

// decode parses one JSONL line into d without mutating streamResult.
// A *json.UnmarshalTypeError signals the caller to fall back to the untyped
// object path; any other error is a JSON syntax error.
func (d *streamLineDecoder) decode(line []byte, engine string) error {
	d.reset()
	if err := json.Unmarshal(line, &d.ev); err != nil {
		return err
	}
	switch engine {
	case "claude":
		// WebSearch empty-search tracking runs on subagent records too.
		var wsRaw streamRawJSON
		if firstJSONByte(d.ev.ToolUseResult) == '{' {
			wsRaw = d.ev.ToolUseResult
		} else if firstJSONByte(d.ev.ToolUseResultSnake) == '{' {
			wsRaw = d.ev.ToolUseResultSnake
		}
		if len(wsRaw) > 0 && bytes.Contains(wsRaw, streamSearchCountKey) {
			var sc streamSearchCountWire
			if err := json.Unmarshal(wsRaw, &sc); err != nil {
				return err
			}
			if sc.SearchCount != nil && !(*sc.SearchCount > 0) {
				d.emptySearch = true
			}
		}
		if d.ev.ParentToolUseID != "" || (d.ev.Type != "assistant" && d.ev.Type != "user") {
			return nil
		}
		if firstJSONByte(d.ev.Message) != '{' {
			return nil
		}
		if err := json.Unmarshal(d.ev.Message, &d.msg); err != nil {
			return err
		}
		d.hasMsg = true
		switch firstJSONByte(d.msg.Content) {
		case '"':
			if d.ev.Type == "assistant" && !d.ev.IsAPIErrorMessage && (d.msg.Role == "" || d.msg.Role == "assistant") {
				if err := json.Unmarshal(d.msg.Content, &d.msgText); err != nil {
					return err
				}
				d.msgHasText = true
			}
		case '[':
			if err := json.Unmarshal(d.msg.Content, &d.parts); err != nil {
				return err
			}
			if d.ev.Type == "assistant" {
				for i := range d.parts {
					p := &d.parts[i]
					if p.Type == "tool_use" && p.Name == "Bash" && firstJSONByte(p.Input) == '{' {
						var in streamBashInputWire
						if err := json.Unmarshal(p.Input, &in); err != nil {
							return err
						}
						if in.Command != "" {
							d.bashCmds = append(d.bashCmds, streamDecodedBash{
								partIdx:    i,
								command:    in.Command,
								background: in.RunInBackground,
							})
						}
					}
				}
			}
		}
	case "codex":
		if d.ev.ParentToolUseID != "" {
			return nil
		}
		switch d.ev.Type {
		case "turn.failed":
			if firstJSONByte(d.ev.Error) == '{' {
				if err := json.Unmarshal(d.ev.Error, &d.errObj); err != nil {
					return err
				}
			}
		case "error":
			if firstJSONByte(d.ev.Message) == '"' {
				if err := json.Unmarshal(d.ev.Message, &d.errText); err != nil {
					return err
				}
			}
		case "item.completed":
			if firstJSONByte(d.ev.Item) != '{' {
				return nil
			}
			if err := json.Unmarshal(d.ev.Item, &d.item); err != nil {
				return err
			}
			d.hasItem = true
			switch d.item.Type {
			case "command_execution":
				var cmdText string
				switch firstJSONByte(d.item.Command) {
				case '"':
					var s string
					if err := json.Unmarshal(d.item.Command, &s); err != nil {
						return err
					}
					if s != "" {
						cmdText = codexScriptString(s)
					}
				case '[':
					var parts []string
					if err := json.Unmarshal(d.item.Command, &parts); err != nil {
						return err
					}
					if len(parts) == 3 && (parts[1] == "-lc" || parts[1] == "-c") {
						cmdText = parts[2]
					} else {
						cmdText = strings.Join(parts, " ")
					}
				}
				cwd := d.item.Cwd
				if cwd != "" {
					if u, err := url.Parse(cwd); err == nil && u.Scheme == "file" {
						cwd = u.Path
					}
				}
				var dur time.Duration
				if firstJSONByte(d.item.Duration) == '{' {
					var dw streamCodexDurationWire
					if err := json.Unmarshal(d.item.Duration, &dw); err != nil {
						return err
					}
					dur = time.Duration(dw.Secs)*time.Second + time.Duration(dw.Nanos)
				}
				var exitCode *int
				if d.item.ExitCode != nil {
					code := int(*d.item.ExitCode)
					exitCode = &code
				}
				failed := exitCode != nil && *exitCode != 0 || d.item.Status == "failed"
				d.codexCmd = model.Command{
					ID:       d.item.ID,
					Command:  cmdText,
					Cwd:      cwd,
					Started:  time.Time{}.Add(-dur),
					Duration: dur,
					ExitCode: exitCode,
					Done:     true,
					Failed:   failed,
				}
			case "agent_message":
				if !d.ev.IsAPIErrorMessage {
					d.hasAgentText = true
					if firstJSONByte(d.item.Text) == '"' {
						if err := json.Unmarshal(d.item.Text, &d.agentText); err != nil {
							return err
						}
					}
				}
			}
		}
	}
	return nil
}

func (d *streamLineDecoder) apply(engine string, session *string, r *streamResult) {
	if d.ev.ParentToolUseID == "" {
		switch engine {
		case "claude":
			if d.ev.SessionID != "" {
				r.Session = d.ev.SessionID
			}
			if d.ev.Type == "result" {
				r.Found = true
				r.Result = d.ev.Result
				r.IsError = d.ev.IsError
				if r.IsError {
					r.Errors = append(r.Errors, firstNonEmpty(r.Result, d.ev.Subtype))
				}
			}
		case "codex":
			switch d.ev.Type {
			case "thread.started":
				r.Session = d.ev.ThreadID
			case "turn.completed":
				r.Found, r.IsError = true, false
			case "turn.failed":
				r.Found, r.IsError = true, true
				r.Errors = append(r.Errors, d.errObj.Message)
			case "error":
				r.IsError = true
				r.Errors = append(r.Errors, d.errText)
			case "item.completed":
				if d.hasItem && d.item.Type == "error" {
					r.Errors = append(r.Errors, d.item.Message)
				}
			}
		}
	}
	if r.source.accepts(*session, r.Session) {
		if r.Session != "" {
			*session = r.Session
		}
		switch engine {
		case "claude":
			if d.ev.ParentToolUseID == "" && len(d.parts) > 0 {
				var at time.Time
				atParsed := false
				getAt := func() time.Time {
					if !atParsed {
						at, _ = time.Parse(time.RFC3339Nano, d.ev.Timestamp)
						atParsed = true
					}
					return at
				}
				bi := 0
				for i := range d.parts {
					p := &d.parts[i]
					if d.ev.Type == "assistant" && p.Type == "tool_use" {
						r.Tools.Tools++
						if bi < len(d.bashCmds) && d.bashCmds[bi].partIdx == i {
							bc := d.bashCmds[bi]
							bi++
							r.Tools.addClaudeBash(model.Command{
								ID:         p.ID,
								Command:    bc.command,
								Started:    getAt(),
								Background: bc.background,
							})
						}
					} else if d.ev.Type == "user" && p.Type == "tool_result" {
						r.Tools.Tools++
						if idx, ok := r.Tools.cmdIndex[p.ToolUseID]; ok && idx >= 0 {
							r.Tools.endClaudeBash(p.ToolUseID, p.IsError, getAt())
						}
					}
				}
			}
			if d.emptySearch {
				r.EmptySearches++
			}
		case "codex":
			if d.ev.ParentToolUseID == "" && d.ev.Type == "item.completed" && d.hasItem {
				switch d.item.Type {
				case "file_change", "mcp_tool_call", "web_search":
					r.Tools.Tools++
				case "command_execution":
					r.Tools.Tools++
					r.Tools.Commands = append(r.Tools.Commands, d.codexCmd)
				}
			}
		}
	}
	if d.ev.ParentToolUseID == "" && !d.ev.IsAPIErrorMessage {
		switch engine {
		case "claude":
			if d.ev.Type == "assistant" && d.hasMsg && (d.msg.Role == "" || d.msg.Role == "assistant") {
				if d.msgHasText {
					r.Assistant = append(r.Assistant, d.msgText)
				} else {
					for i := range d.parts {
						if d.parts[i].Type == "text" {
							r.Assistant = append(r.Assistant, d.parts[i].Text)
						}
					}
				}
			}
		case "codex":
			if d.ev.Type == "item.completed" && d.hasAgentText {
				r.Assistant = append(r.Assistant, d.agentText)
			}
		}
	}
}

func writeStreamRaw(raw *bytes.Buffer, line []byte) {
	if room := maxTaskStreamRaw - raw.Len(); room > 0 {
		raw.Write(line[:min(len(line), room)])
	}
}

func readStreamLineObject(line []byte, engine string, session *string, r *streamResult, raw *bytes.Buffer) {
	var o object
	if json.Unmarshal(line, &o) != nil {
		writeStreamRaw(raw, line)
		return
	}
	r.apply(o, engine)
	if r.source.accepts(*session, r.Session) {
		if r.Session != "" {
			*session = r.Session
		}
		r.Tools.apply(o, engine)
		if ran, known := webSearchRan(o); engine == "claude" && known && !ran {
			r.EmptySearches++
		}
	}
	for _, part := range taskAssistantTexts(o, engine) {
		r.Assistant = append(r.Assistant, part.Text)
	}
}

// readStream scans a task's events.jsonl (Claude stream-json or codex exec
// --json). Command evidence uses the same session boundary as live receipts;
// raw diagnostics and native failures remain available across that boundary.
func readStream(path, engine, session string) (streamResult, error) {
	var r streamResult
	f, err := os.Open(path)
	if err != nil {
		return r, err
	}
	defer f.Close()
	var raw bytes.Buffer
	reader := bufio.NewReaderSize(f, 64<<10)
	var long []byte
	var dec streamLineDecoder
	for {
		frag, err := reader.ReadSlice('\n')
		var line []byte
		oversized := false
		if errors.Is(err, bufio.ErrBufferFull) {
			long = append(long[:0], frag...)
			for errors.Is(err, bufio.ErrBufferFull) {
				frag, err = reader.ReadSlice('\n')
				if oversized {
					continue
				}
				if len(long)+len(frag) > maxTaskStreamRecord {
					oversized = true
					long = nil
					continue
				}
				long = append(long, frag...)
			}
			if !oversized {
				line = long
			}
		} else {
			line = frag
		}
		if err != nil && err != io.EOF {
			return r, err
		}
		if oversized {
			r.Oversized++
		} else if len(bytes.TrimSpace(line)) > 0 {
			if decErr := dec.decode(line, engine); decErr != nil {
				var typeErr *json.UnmarshalTypeError
				if errors.As(decErr, &typeErr) {
					readStreamLineObject(line, engine, &session, &r, &raw)
				} else {
					writeStreamRaw(&raw, line)
				}
			} else {
				dec.apply(engine, &session, &r)
			}
		}
		if cap(long) > 256<<10 {
			long = nil
		}
		if err == io.EOF {
			break
		}
	}
	r.Raw = raw.String()
	return r, nil
}

func (r *streamResult) apply(o object, engine string) {
	if str(o["parent_tool_use_id"]) != "" {
		return
	}
	switch engine {
	case "claude":
		if sid := str(o["session_id"]); sid != "" {
			r.Session = sid
		}
		if str(o["type"]) == "result" {
			r.Found = true
			r.Result = str(o["result"])
			r.IsError, _ = o["is_error"].(bool)
			if r.IsError {
				r.Errors = append(r.Errors, firstNonEmpty(r.Result, str(o["subtype"])))
			}
		}
	case "codex":
		switch str(o["type"]) {
		case "thread.started":
			r.Session = str(o["thread_id"])
		case "turn.completed":
			r.Found, r.IsError = true, false
		case "turn.failed":
			r.Found, r.IsError = true, true
			r.Errors = append(r.Errors, str(nested(o["error"], "message")))
		case "error":
			r.IsError = true
			r.Errors = append(r.Errors, str(o["message"]))
		case "item.completed":
			if item := obj(o["item"]); str(item["type"]) == "error" {
				r.Errors = append(r.Errors, str(item["message"]))
			}
		}
	}
}

// tail is the last n bytes of a file, from a line start.
func tail(path string, n int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	start := max(info.Size()-n, 0)
	b := make([]byte, info.Size()-start)
	if _, err := f.ReadAt(b, start); err != nil && err != io.EOF {
		return ""
	}
	if start > 0 {
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			b = b[i+1:]
		}
	}
	return string(b)
}

func taskReportParseDiagnostic(reason string, parts []string) string {
	// Unknown keys are worker text, even when they resemble a schema path.
	if strings.HasPrefix(reason, "argo-task JSON: json: unknown field ") {
		return "argo-task JSON: json: unknown field ***"
	}
	for _, part := range parts {
		_, err := parseTaskFrame(part)
		if err == nil || err.Error() != reason {
			continue
		}
		var diagnostic *taskFrameDecodeError
		if errors.As(err, &diagnostic) {
			return diagnostic.Error()
		}
		break
	}
	return model.Clip(model.OneLine(redact.Text(reason)), 400)
}

func taskFrameDiagnosticField(path string) string {
	typ := reflect.TypeFor[TaskFrame]()
	var names []string
	for _, part := range strings.Split(path, ".") {
		for typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		switch typ.Kind() {
		case reflect.Struct:
			found := false
			for i := 0; i < typ.NumField(); i++ {
				field := typ.Field(i)
				name := strings.Split(field.Tag.Get("json"), ",")[0]
				if name != "" && name != "-" && strings.EqualFold(name, part) {
					names = append(names, name)
					typ, found = field.Type, true
					break
				}
			}
			if !found {
				return ""
			}
		case reflect.Slice:
			index, err := strconv.ParseUint(part, 10, 64)
			if err != nil {
				return ""
			}
			names = append(names, strconv.FormatUint(index, 10))
			typ = typ.Elem()
		default:
			return ""
		}
	}
	return strings.Join(names, ".")
}

// finishTask records how the CLI ended (under the task lock, after the
// process exited): the state, the answer, the native session, the report
// and whether a failure is the gateway's.
func finishTask(t *TaskMeta, waitErr error) {
	clearWaitingLeases(t.ID)
	t.setError("", "", "")
	t.Gateway = false
	t.RetryAt = nil
	t.ActiveChildren = nil
	if t.StopRequested {
		t.Status = TaskCancelled
		return
	}
	events, _ := TaskFile(t.ID, "events.jsonl")
	output, _ := TaskFile(t.ID, "output.md")
	stderrLog, _ := TaskFile(t.ID, "stderr.log")
	stream, streamErr := readStream(events, t.Engine, t.SessionID)
	if stream.source.invalid {
		if t.Coordination == nil {
			t.Coordination = &TaskCoordination{Messages: []TaskMessage{}}
		}
		if t.Coordination.Error == "" {
			t.Coordination.Error = "native session identity changed during execution"
		}
	} else if stream.Session != "" {
		t.SessionID = stream.Session
	}
	if stream.Oversized > 0 {
		if t.Coordination == nil {
			t.Coordination = &TaskCoordination{Messages: []TaskMessage{}}
		}
		if t.Coordination.Error == "" {
			t.Coordination.Error = taskStreamOversizedError
		}
	}
	if len(stream.Assistant) > 0 || t.Engine == "claude" {
		// Preserve all complete assistant text parts, including review findings
		// preceding the final result frame. Native process result text is only
		// used when no assistant text was emitted; it never publishes protocol.
		answer := strings.Join(stream.Assistant, "\n\n")
		if len(stream.Assistant) == 0 {
			answer = stream.Result
			if !stream.Found {
				answer = stream.Raw
			}
		}
		if err := os.WriteFile(output, []byte(answer), 0600); err != nil {
			stream.Errors = append(stream.Errors, "保存回复失败："+err.Error())
			stream.IsError = true
		}
	}
	t.ReportError = ""
	if t.Coordination != nil {
		t.Coordination.NativeComplete = stream.Found && !stream.IsError
	}
	report := t.Report
	if report == nil {
		t.ReportError = "没有 argo-task result 汇报"
		if evidence := UnacceptedTaskResult(*t); evidence != nil {
			t.ReportError = "result 仅作原轮证据；协议错误，未采纳为完成汇报"
			report = evidence.Report
		} else if c := t.Coordination; c != nil && c.Error != "" {
			t.ReportError = "argo-task 协议错误，汇报未采纳：" + taskReportParseDiagnostic(c.Error, stream.Assistant)
		}
	}
	// Crosscheck evidence against this execution's commands without promoting
	// it to Report. The outcome and dependent-task gates remain unchanged.
	t.Crosscheck = crosscheckVerified(report, stream.Tools, t.Workdir)
	t.EmptySearches = stream.EmptySearches
	if t.ProtocolVersion != TaskProtocolVersion {
		t.ReportError = "不支持的历史任务协议；原始文件已保留"
	}
	if stream.Found == false {
		t.ReportError = "native stream ended without a terminal result"
	}
	t.Status = TaskDone
	if waitErr == nil && !stream.IsError && streamErr == nil {
		if t.ID != "" && t.Report != nil && t.Report.Status == "done" {
			if unresolved := unresolvedChildTasksForParent(*t); len(unresolved) > 0 {
				t.ActiveChildren = unresolved
				rep := taskCloneReport(t.Report)
				rep.Status = "partial"
				t.Report = rep
				if t.ReportError == "" {
					t.ReportError = fmt.Sprintf("仍有未结束或待处理的下级任务（%s），未采纳为完成", strings.Join(unresolved, "、"))
				}
			}
		}
		return
	}
	t.Status = TaskFailed
	var reasons []string
	for _, e := range stream.Errors {
		if e = model.OneLine(e); e != "" {
			reasons = append(reasons, model.Clip(e, 400))
		}
	}
	// stderr.log 每次 attempt 都截断重写；append-only runner.log 还留有
	// 历史 retry，不能用于给当前 attempt 的失败分类。
	stderr := strings.TrimSpace(tail(stderrLog, 4096))
	if len(reasons) == 0 && stderr != "" {
		lines := strings.Split(stderr, "\n")
		reasons = append(reasons, model.Clip(model.OneLine(lines[len(lines)-1]), 400))
	}
	if waitErr != nil {
		reasons = append(reasons, waitErr.Error())
	}
	if streamErr != nil && !errors.Is(streamErr, os.ErrNotExist) {
		reasons = append(reasons, "读取事件流失败："+streamErr.Error())
	}
	summary, code := taskFailure(waitErr, streamErr)
	t.setError(strings.Join(reasons, "；"), summary, code)
	// Only the CLI's and the endpoint's words: the reply is the task's own
	// text and may quote any status or name (BG154-01).
	gateway := strings.Join(stream.Errors, "\n") + "\n" + stderr
	if waitErr != nil {
		gateway += "\n" + waitErr.Error()
	}
	if !stream.Found {
		gateway += "\n" + model.Clip(stream.Raw, 4000)
	}
	t.Gateway = IsGatewayError(gateway)
}

// setError records why the task did not succeed, in both forms (see
// TaskMeta.ErrorSummary). Every write of Error goes through here so a
// summary never outlives the text it describes.
func (t *TaskMeta) setError(text, summary, code string) {
	t.Error, t.ErrorSummary, t.ErrorCode = text, summary, code
}

// taskFailure is the one line people read for a failed execution; the CLI's
// own error lines, stderr tail and exit status stay in Error.
func taskFailure(waitErr, streamErr error) (string, string) {
	var exit *exec.ExitError
	if errors.As(waitErr, &exit) {
		if st, ok := exit.Sys().(syscall.WaitStatus); ok && st.Signaled() {
			if st.Signal() == syscall.SIGKILL {
				return "任务被系统结束（signal: killed，可能是内存不足）", "task_killed"
			}
			return "任务被信号结束（" + st.Signal().String() + "）", "task_signal"
		}
		return fmt.Sprintf("任务异常结束（退出码 %d）", exit.ExitCode()), "task_exit"
	}
	if waitErr != nil {
		return "任务没能正常结束", "task_failed"
	}
	if streamErr != nil && !errors.Is(streamErr, os.ErrNotExist) {
		return "读取任务事件流失败", "task_stream"
	}
	return "CLI 报告这次执行失败", "task_failed"
}
