package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/argocli"
	"loom/internal/control"
)

const argoHelp = `argo-cli — 操作当前 Argo、工作区、会话与已连接的 Mac

用法：argo-cli <命令> [参数]（也可用 argo cli <命令>）
  status | context                    守护进程状态 / 当前可信会话上下文
  context --explain                   用 JSON 解释身份来源、缺失绑定与命令示例
  project (repo) list|show|create|set|remove|add-root|remove-root|clone|scan|import
  workspace list|current|show|create|set|remove|ports|status|notes|links
  terminal list|show|create|send|rename|close|read|wait|split|focus|set-title
  agent list|show|create|rename|interrupt|restart|answer|handoff|fork|wake|queue
  session list|search|show|transcript|sources|handoff|resume-check|resume|fork|location|remove
  files tree|search                   浏览目录、列出文件、搜索路径、正文或标识符
  settings list|get|set|reset          Argo 自身设置，运行 settings --help 查看字段
  ld get|set|reset                     LD 提示词（settings 的简写）
  worker list|add|set|hide|show|fallback CLI 配置（profile 别名）
  automation list|show|create|set|remove|restore|run|runs|preview
  recipe list|run                     可配置 Agent 配方（带上下文变量）
  browser …                           在已连接的 Argo Mac 浏览器中操作，可见右拆分
  simulator devices|status|connect|disconnect|screenshot|input|install|launch WORKSPACE_ID
                                      当前配对 Mac 的 iOS 模拟器（simulator --help 查看参数）
  open-url --url URL [--workspace ID]  打开上述浏览器
  ui|task|worktree|index|review|ledger|slot|digest …
  upstream status [--days 1|7|30] [--json] | gate [--wait 10m] [--json]
                                      被动上游健康与脚本派活闸门（不调用模型）
  review debate start|status|stop      对抗审阅：对当前 Agent 自己发起/查看/结束（--help 看选项）
  mac|phone|channel|device|app …       复用各模块的完整命令
  api METHOD /api/path [--data JSON | --file FILE]
                                      已支持 JSON 接口的直接入口
  timeline [--today|--from T --to T] [--limit N] [--workspace ID] [--run ID]
                                      跨 Agent 活动时间线（默认最近 50 条精简文本，--json 原始响应）
  agent-context [--group GROUP]        机器可读命令与参数 schema（JSON）
  skills guides | get argo-cli [references/TOPIC.md]
                                      查看当前版本的内置指南与示例
  skills list|show|install|rollback|uninstall
                                      技能发现、预览、安装、回滚与卸载
  host list                           当前 daemon 与 Mac 连接状态
  doctor                              daemon、ptyd、Mac、CLI 链接与版本自检
  version [--json]

资源命令默认输出 JSON，参数可在 ID 前后。index 等独立命令的输出格式见各自的 --help。
--data 接受 JSON 或 @文件，--file 从文件读取正文（- 为标准输入）。
files 等需要工作区的资源命令默认使用 argo-cli context 返回的工作区。未绑定时传 --workspace ID。
本地 socket 校验进程身份；受限后台任务保留原有权限边界。
后台验收使用原生 shell / task --check，不创建终端标签。后台任务不能新建可见终端；主 Agent 的 terminal create/split 等待用户审批。用户自己的终端创建照常执行。
Agent 的全局写入与删除提交待用户确认 id；绑定原会话后自动回传决定与结果，否则返回不回传原因。当前 run/终端可用 api GET /api/agent-approvals/ID 查询；无 run/终端身份时由用户查看 Argo 审批卡片。
`

type argoCommand struct {
	group, action, method, path, flags string
	id                                 bool
	// selectID reads one entry of a collection; no separate HTTP route exists.
	selectID bool
}

// Flags use public API field names. A leading ? sends a query parameter;
// :b, :i, :n and :j accept booleans, decimal int64 integers, numbers and JSON
// values respectively. Integer query parameters must never pass through float64.
var argoCommands = []argoCommand{
	{"simulator", "devices", "GET", "/api/workspaces/{id}/simulator/devices", "", true, false},
	{"simulator", "status", "GET", "/api/workspaces/{id}/simulator/status", "", true, false},
	{"simulator", "connect", "POST", "/api/workspaces/{id}/simulator/connect", "udid", true, false},
	{"simulator", "disconnect", "POST", "/api/workspaces/{id}/simulator/disconnect", "session", true, false},
	{"simulator", "screenshot", "GET", "/api/workspaces/{id}/simulator/screenshot", "?session", true, false},
	{"simulator", "input", "POST", "/api/workspaces/{id}/simulator/input", "session kind x:n y:n x2:n y2:n duration:n text button", true, false},
	{"simulator", "install", "POST", "/api/workspaces/{id}/simulator/install", "session path", true, false},
	{"simulator", "launch", "POST", "/api/workspaces/{id}/simulator/launch", "session bundleId", true, false},
	{"project", "list", "GET", "/api/projects", "", false, false},
	{"project", "show", "GET", "/api/projects", "", true, true},
	{"project", "create", "POST", "/api/projects", "name path", false, false},
	{"project", "set", "PUT", "/api/projects/{id}", "name path", true, false},
	{"project", "remove", "DELETE", "/api/projects/{id}", "", true, false},
	{"project", "add-root", "POST", "/api/projects/{id}/roots", "path paths:j", true, false},
	{"project", "clone", "POST", "/api/repositories/clone", "url parent", false, false},
	{"project", "scan", "GET", "/api/repositories/scan", "?path ?depth:i ?limit:i ?timeoutMs:i ?dirTimeoutMs:i", false, false},
	{"project", "import", "POST", "/api/projects/import", "name paths:j separate:b", false, false},
	{"workspace", "list", "GET", "/api/workspaces", "", false, false},
	{"workspace", "show", "GET", "/api/workspaces", "", true, true},
	{"workspace", "create", "POST", "/api/workspaces", "name projectId", false, false},
	{"workspace", "set", "PUT", "/api/workspaces/{id}", "name focus:j", true, false},
	{"workspace", "remove", "DELETE", "/api/workspaces/{id}", "", true, false},
	{"workspace", "ports", "GET", "/api/workspaces/{id}/ports", "", true, false},
	{"terminal", "list", "GET", "/api/terminals", "?ws ?context", false, false},
	{"terminal", "show", "GET", "/api/terminals/{id}", "", true, false},
	{"terminal", "create", "POST", "/api/terminals", "ws cwd context title command:j cols:n rows:n", false, false},
	{"terminal", "send", "POST", "/api/terminals/{id}/input", "data submit:b guard:b", true, false},
	{"terminal", "rename", "PUT", "/api/terminals/{id}", "title", true, false},
	{"terminal", "close", "DELETE", "/api/terminals/{id}", "", true, false},
	{"agent", "list", "GET", "/api/agents", "?ws", false, false},
	{"agent", "show", "GET", "/api/agents/{id}", "", true, false},
	{"agent", "create", "POST", "/api/agents", "ws cwd context profile prompt leader:b autonomy codexContext:j", false, false},
	{"agent", "rename", "PUT", "/api/agents/{id}", "title", true, false},
	{"agent", "interrupt", "POST", "/api/agents/{id}/interrupt", "", true, false},
	{"agent", "restart", "POST", "/api/agents/{id}/restart", "profile force:b codexContext:j", true, false},
	{"agent", "answer", "GET", "/api/agents/{id}/answer", "", true, false},
	{"agent", "handoff", "GET", "/api/agents/{id}/handoff", "?context ?omit ?from:i", true, false},
	{"agent", "fork", "POST", "/api/agents/{id}/fork", "prompt cli readonly:b placement mode handoff:j handOff:b", true, false},
	{"session", "list", "GET", "/api/sessions/vault", "?ws ?q ?engine ?project ?who ?hideEmpty:b ?body:b ?limit:i ?offset:i ?refresh:b", false, false},
	{"session", "search", "GET", "/api/sessions/vault", "?ws ?q ?limit:i ?engine ?project ?who ?hideEmpty:b ?offset:i ?refresh:b", false, false},
	{"session", "sources", "GET", "/api/sessions/sources", "?ws", false, false},
	{"session", "show", "GET", "/api/sessions/{id}/details", "?ws ?engine ?profile ?source", true, false},
	{"session", "transcript", "GET", "/api/sessions/{id}/transcript", "?ws ?engine ?profile ?source ?before:i ?after:i ?around:i", true, false},
	{"session", "location", "GET", "/api/sessions/{id}/location", "?engine ?source ?profile ?kind", true, false},
	{"session", "remove", "DELETE", "/api/sessions/{id}", "engine source confirm:b", true, false},
	{"session", "handoff", "GET", "/api/sessions/{id}/handoff", "?ws ?engine ?source ?profile ?context ?omit ?from:i ?prompt", true, false},
	{"session", "resume", "POST", "/api/sessions/{id}/resume", "ws context engine source profile newTab:b leader:b cols:n rows:n codexContext:j", true, false},
	{"session", "resume-check", "GET", "/api/sessions/{id}/resume-check", "?ws ?engine ?source ?profile ?context ?newTab:b", true, false},
	{"session", "fork", "POST", "/api/sessions/{id}/fork", "ws context engine source profile prompt mode readonly:b handoff:j leader:b cols:n rows:n", true, false},
	{"files", "tree", "GET", "/api/files/tree", "?ws ?path", false, false},
	{"files", "search", "GET", "/api/files/search", "?ws ?path ?mode ?q", false, false},
	{"profile", "list", "GET", "/api/agents/profiles", "?rescan:b", false, false},
	{"profile", "add", "POST", "/api/agents/profiles", "command name engine args:j", false, false},
	{"profile", "set", "POST", "/api/agents/profiles", "command name engine args:j", false, false},
	{"profile", "hide", "POST", "/api/agents/profiles", "command", false, false},
	{"profile", "show", "POST", "/api/agents/profiles", "command", false, false},
	{"profile", "fallback", "POST", "/api/agents/profiles", "command fallbackModels:j", false, false},
	{"automation", "list", "GET", "/api/scheduled/tasks", "", false, false},
	{"automation", "show", "GET", "/api/scheduled/tasks", "", true, true},
	{"automation", "create", "POST", "/api/scheduled/tasks", "", false, false},
	{"automation", "set", "PUT", "/api/scheduled/tasks/{id}", "", true, false},
	{"automation", "remove", "DELETE", "/api/scheduled/tasks/{id}", "", true, false},
	{"automation", "restore", "POST", "/api/scheduled/tasks/{id}/restore", "", true, false},
	{"automation", "run", "POST", "/api/scheduled/tasks/{id}/run", "", true, false},
	{"automation", "runs", "GET", "/api/scheduled/tasks/{id}/runs", "?limit:i", true, false},
	{"automation", "run-show", "GET", "/api/scheduled/runs/{id}", "", true, false},
	{"automation", "preview", "POST", "/api/scheduled/preview", "", false, false},
	{"host", "list", "GET", "/api/cli/hosts", "", false, false},
}

func argoCLI(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	installUpstreamGateClient()
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		_, err := io.WriteString(stdout, argoHelp)
		return err
	}
	group, rest := args[0], args[1:]
	if group == "terminals" || group == "hosts" {
		return suggestCLILegacyGroupError(group, strings.TrimSuffix(group, "s"), rest)
	}
	if group == "cli" {
		return suggestCLIRedundantCLIError(rest)
	}
	switch group {
	case "version", "--version":
		return versionCommand(rest, stdout)
	case "agent-context":
		return argoAgentContext(rest, stdout, stderr)
	case "doctor":
		return argoDoctor(rest, stdout, stderr)
	case "recipe":
		return argoRecipe(rest, stdin, stdout, stderr)
	case "skills":
		return argoSkills(rest, stdout, stderr)
	case "context", "status":
		explain := false
		if group == "context" {
			f := flag.NewFlagSet("argo-cli context", flag.ContinueOnError)
			f.SetOutput(io.Discard)
			f.Bool("json", true, "JSON")
			f.BoolVar(&explain, "explain", false, "解释当前响应中的身份与工作区绑定")
			f.Usage = func() { fmt.Fprint(stdout, argoContextHelp) }
			if err := parseCommand(f, rest); err != nil {
				return err
			}
			if f.NArg() != 0 {
				return usageError(fmt.Errorf("用法：argo-cli context [--explain] [--json]"))
			}
		} else if err := argoJSONOnly(group, rest, stdout); err != nil {
			return err
		}
		var current map[string]any
		if err := argoControl("cli.context", nil, &current); err != nil {
			return err
		}
		if current == nil && (group == "status" || explain) {
			return &control.Error{Msg: "cli.context 返回 null，无法补充状态或解释；运行 argo-cli context 查看原始响应，或运行 argo-cli doctor 查看连接诊断", Code: control.CodeFailed}
		}
		if group == "status" {
			raw, err := argoRequest("GET", "/api/health", nil)
			if err != nil {
				return err
			}
			current["server"] = raw
		}
		if explain {
			if _, exists := current["explanation"]; exists {
				return errors.New("context --explain 字段冲突：cli.context 响应已包含 explanation；请运行 argo-cli context 查看原始响应")
			}
			current["explanation"] = explainArgoContext(current)
		}
		return uiPrintJSON(stdout, current)
	case "api":
		return argoAPI(rest, stdin, stdout, stderr)
	case "timeline":
		return argoTimeline(rest, stdout, stderr)
	case "upstream":
		return upstreamCommand(rest, stdout, stderr)
	case "ld":
		args = append([]string{"settings"}, rest...)
		if len(rest) > 0 {
			args = append([]string{"settings", rest[0], "ld"}, rest[1:]...)
		}
		return argoSettings(args[1:], stdin, stdout, stderr)
	case "settings", "config":
		return argoSettings(rest, stdin, stdout, stderr)
	case "repo":
		group = "project"
	case "workspaces":
		group = "workspace"
	case "sessions":
		if len(rest) > 0 && rest[0] == "external" {
			return run(args)
		}
		group = "session"
	case "worker", "profiles":
		group = "profile"
	case "browser", "ui", "task", "worktree", "index", "review", "ledger", "slot", "digest", "mac", "phone", "channel", "device", "app":
		if group == "review" && len(rest) > 0 && rest[0] == "debate" {
			return runReviewDebate(rest[1:], stdin, stdout, stderr)
		}
		if group == "channel" {
			return channelMain(rest, "argo-cli")
		}
		// Reuse the complete, mature module parsers, transport and semantics.
		if len(rest) == 0 || len(rest) == 1 && (rest[0] == "--help" || rest[0] == "-h") {
			if group == "browser" {
				_, err := io.WriteString(stdout, strings.ReplaceAll(browserHelp, "argo browser", "argo-cli browser")+"\n")
				return err
			}
		}
		return run(args)
	case "open-url":
		f := flag.NewFlagSet("argo-cli open-url", flag.ContinueOnError)
		f.SetOutput(stderr)
		u := f.String("url", "", "URL")
		ws := f.String("workspace", "", "工作区 ID")
		j := f.Bool("json", false, "JSON")
		if err := parseCommand(f, rest); err != nil {
			return err
		}
		if *u == "" || f.NArg() != 0 {
			return usageError(fmt.Errorf("用法：argo-cli open-url --url URL [--workspace ID] [--json]"))
		}
		b := []string{}
		if *j {
			b = append(b, "--json")
		}
		if *ws != "" {
			b = append(b, "--workspace", *ws)
		}
		return browserCommand(append(b, "open", *u))
	}
	if group == "project" && len(rest) > 0 && rest[0] == "remove-root" {
		return argoProjectRemoveRoot(rest[1:], stdout, stderr)
	}
	if group == "terminal" && len(rest) > 0 && (rest[0] == "split" || rest[0] == "focus" || rest[0] == "set-title" || rest[0] == "switch" || rest[0] == "set-pane-title") {
		return argoTerminalUI(rest, stdout, stderr)
	}
	if group == "terminal" && len(rest) > 0 && (rest[0] == "read" || rest[0] == "wait") {
		return terminalRun(rest, stdout, stderr)
	}
	if group == "agent" && len(rest) > 0 {
		if rest[0] == "wake" {
			return argoAgentWake(rest[1:], stdout, stderr)
		}
		if rest[0] == "queue" {
			return argoAgentQueue(rest[1:], stdout, stderr)
		}
	}
	if group == "agent" && len(rest) > 0 && (rest[0] == "continue" || rest[0] == "fork" && isArgoSelfFork(rest[1:])) {
		return agentCLI(rest, stdout)
	}
	if group == "workspace" && len(rest) > 0 && (rest[0] == "status" || rest[0] == "notes" || rest[0] == "links") {
		return argoWorkspaceDetails(rest, stdin, stdout, stderr)
	}
	if group == "workspace" && len(rest) > 0 && rest[0] == "current" {
		if err := argoJSONOnly("workspace current", rest[1:], stdout); err != nil {
			return err
		}
		var current map[string]any
		if err := argoControl("cli.context", nil, &current); err != nil {
			return err
		}
		id, _ := current["workspace"].(string)
		if id == "" {
			return fmt.Errorf("当前进程未绑定 Argo 工作区；用 workspace list 查看")
		}
		return argoCLI([]string{"workspace", "show", id}, stdin, stdout, stderr)
	}
	if len(rest) == 0 || rest[0] == "--help" || rest[0] == "-h" {
		return argoGroupHelp(args[0], stdout)
	}
	action := rest[0]
	// typed keeps what the user actually wrote. The legacy rename below only
	// selects the route; the usage error and its JSON data must echo the
	// original spelling instead of claiming the user typed the canonical name.
	typed := action
	switch action {
	case "update":
		action = "set"
	case "delete":
		action = "remove"
	case "new":
		action = "create"
	}
	if group == "session" && action == "show" {
		for _, a := range rest[1:] {
			if a == "--before" || a == "--after" || strings.HasPrefix(a, "--before=") || strings.HasPrefix(a, "--after=") {
				return usageError(fmt.Errorf("session show 现在返回会话详情，不再接受 --before/--after；读取对话记录请用 argo-cli session transcript <id> [--before N --after N --around N]"))
			}
		}
	}
	for _, spec := range argoCommands {
		if spec.group == group && spec.action == action {
			return argoResource(spec, rest[1:], stdin, stdout, stderr)
		}
	}
	for _, spec := range argoCommands {
		if spec.group == group {
			return suggestCLISubcommandError(args[0], typed, argoCLIActions(group))
		}
	}
	return suggestCLIGroupError(args[0], argoCLIGroups())
}

// isArgoSelfFork reports whether `argo-cli agent fork <args...>` targets the
// current agent via agentCLI (`agent.fork`) rather than the resource command
// `POST /api/agents/{id}/fork`. Only flag-only invocations whose flags all
// belong to agentCLI's flag set route to agentCLI; positional IDs, help flags,
// unknown flags, and resource-only flags (--mode, --handoff, --hand-off,
// --data, --file, ...) fall through to argoResource.
func isArgoSelfFork(args []string) bool {
	var spec argoCommand
	found := false
	for _, cmd := range argoCommands {
		if cmd.group == "agent" && cmd.action == "fork" {
			spec = cmd
			found = true
			break
		}
	}
	if !found {
		return false
	}
	f, _, _, _, _ := argoResourceFlags(spec)
	pos, err := parseInterleaved(f, args, func(format string, a ...any) error {
		return usageError(fmt.Errorf(format, a...))
	})
	if err != nil || len(pos) > 0 {
		return false
	}
	selfOnly := true
	f.Visit(func(v *flag.Flag) {
		switch v.Name {
		case "prompt", "cli", "readonly", "placement", "json":
		default:
			selfOnly = false
		}
	})
	return selfOnly
}

const argoProjectRemoveRootHelp = "argo-cli project remove-root <id> --path DIR [--plan TOKEN]\nremove-root 不带 --plan 时只输出影响计划；确认后重复同一命令并加 --plan TOKEN 才解除登记，不删除目录或 Git。\n"

func argoGroupHelp(group string, w io.Writer) error {
	canonical := group
	switch group {
	case "worker", "profiles":
		canonical = "profile"
	case "repo":
		canonical = "project"
	case "workspaces":
		canonical = "workspace"
	case "sessions":
		canonical = "session"
	}
	found := false
	for _, spec := range argoCommands {
		if spec.group != canonical {
			continue
		}
		found = true
		argoResourceUsage(spec, group, w)
	}
	if !found {
		return suggestCLIGroupError(group, argoCLIGroups())
	}
	if group == "terminal" {
		fmt.Fprint(w, argoTerminalHelp)
		fmt.Fprintln(w, "argo-cli terminal read <id> [--lines N] [--screen] [--since MARK] [--json]\nargo-cli terminal read <id> --diagnostics [--json]  只读当前页面的回看设置和实例计数；不可观测时 unknown\nargo-cli terminal wait <id> --for exit|idle|text:REGEX [--timeout SECONDS] [--since MARK] [--json]\nsend 的 --text/--file 是原始文本；--submit 才按 Enter。create --command 接受 JSON 数组。后台任务不能新建终端；主 Agent 的 create/split 等待用户审批。执行命令请用原生 shell，验收复用 task --check。")
	}
	if group == "agent" {
		fmt.Fprint(w, agentWakeHelp, agentQueueHelp)
	}
	if group == "workspace" {
		fmt.Fprint(w, argoWorkspaceDetailsHelp)
	}
	if canonical == "project" {
		fmt.Fprint(w, argoProjectRemoveRootHelp)
	}
	return nil
}

func argoResourceUsage(spec argoCommand, group string, w io.Writer) {
	id := ""
	if spec.id {
		id = " <id>"
	}
	fmt.Fprintf(w, "argo-cli %s %s%s", group, spec.action, id)
	fileSearch := spec.group == "files" && spec.action == "search"
	if fileSearch {
		fmt.Fprint(w, " (--mode name|content|references --q TEXT | --mode quick)")
	}
	f, _, _, _, text := argoResourceFlags(spec)
	f.VisitAll(func(v *flag.Flag) {
		if fileSearch && (v.Name == "mode" || v.Name == "q") {
			return
		}
		if text != nil && (v.Name == "text" || v.Name == "file") {
			return
		}
		if b, ok := v.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			fmt.Fprintf(w, " [--%s]", v.Name)
		} else {
			fmt.Fprintf(w, " [--%s VALUE]", v.Name)
		}
	})
	if text != nil {
		fmt.Fprint(w, " (--text TEXT | --file FILE)")
	}
	fmt.Fprintln(w)
	if fileSearch {
		fmt.Fprintln(w, "name 搜相对路径，content 搜正文。--q 为 1–256 个字符，content 至少 2 个字符。")
		fmt.Fprintln(w, "references 按完整标识符区分大小写匹配文本，包含声明和注释，不解析符号归属。")
		fmt.Fprintln(w, "quick 列出文件路径，无需 --q。--path 默认为工作区的第一个根目录。结果受限时请检查 truncated。")
		fmt.Fprintln(w, "  argo-cli files search --workspace ID --mode references --q ServeHTTP")
		fmt.Fprintln(w, "  argo-cli files search --workspace ID --mode quick --path src")
		fmt.Fprintln(w, "  argo-cli api GET '/api/files/search?ws=ID&mode=quick&path=src&refresh=1'  # 跳过缓存")
	}
	if spec.group == "session" && spec.action == "resume-check" {
		fmt.Fprintln(w, "需要 --engine codex|claude。只读预览：不自动启动、不换模型、不保存设置；预览不冻结后续配置。")
		fmt.Fprintln(w, "仅使用已有快照，不探测 CLI、不启动 shell、不后台刷新；缺快照明确无法确认，当前可运行状态未知。")
		fmt.Fprintln(w, "默认可信启动快照；--profile NAME 选择当前同名 profile，仅覆盖 profile 来源，不表示 LD/自主级别来自当前设置；无可信原 run 时原配置未知。")
		fmt.Fprintln(w, "未记录显式启动模型时由 CLI 决定；原生会话内 /model 变化不回写启动快照；wrapper/native profile 当前内容不被冻结。")
		fmt.Fprintln(w, "--source 指定物理来源；同 ID 多来源未能唯一解析时拒绝，与实际 resume 共用准备校验；预览不冻结来源。")
	}
}

// These endpoints require a workspace; global lists only use ws as a filter.
func argoResourceWorkspaceRequired(spec argoCommand) bool {
	switch spec.group + " " + spec.action {
	case "session sources", "session transcript", "session handoff", "session resume", "session resume-check", "session fork",
		"files tree", "files search", "terminal create", "agent create":
		return true
	}
	return false
}

func argoFlagName(key string) string {
	if key == "ws" {
		return "workspace"
	}
	var b strings.Builder
	for _, r := range key {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('-')
			b.WriteRune(r + 'a' - 'A')
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// flag.Int64 accepts base prefixes; the HTTP APIs require decimal integers.
type argoDecimalInt int64

func (v *argoDecimalInt) String() string { return strconv.FormatInt(int64(*v), 10) }
func (v *argoDecimalInt) Get() any       { return int64(*v) }
func (v *argoDecimalInt) Set(raw string) error {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return fmt.Errorf("必须是十进制 int64 整数：%w", err)
	}
	*v = argoDecimalInt(n)
	return nil
}

func argoResourceFlags(spec argoCommand) (*flag.FlagSet, map[string]any, *string, *string, *string) {
	f := flag.NewFlagSet("argo-cli "+spec.group+" "+spec.action, flag.ContinueOnError)
	f.Bool("json", false, "JSON")
	data, file := new(string), new(string)
	isSend := spec.group == "terminal" && spec.action == "send"
	if spec.method != "GET" {
		if !isSend {
			data = f.String("data", "", "JSON 或 @文件")
		}
		file = f.String("file", "", "正文文件，- 为标准输入")
	}
	values := map[string]any{}
	for _, field := range strings.Fields(spec.flags) {
		key := strings.TrimPrefix(field, "?")
		name, kind, _ := strings.Cut(key, ":")
		flagName := argoFlagName(name)
		if spec.group == "terminal" && spec.action == "send" && name == "data" {
			continue
		}
		switch kind {
		case "b":
			values[field] = f.Bool(flagName, false, name)
		case "n":
			values[field] = f.Float64(flagName, 0, name)
		case "i":
			value := new(argoDecimalInt)
			f.Var(value, flagName, name)
			values[field] = value
		default:
			values[field] = f.String(flagName, "", name)
		}
		if name == "ws" {
			f.Var(f.Lookup(flagName).Value, "ws", "workspace 的别名")
		}
	}
	var text *string
	if isSend {
		text = f.String("text", "", "发送的原始文本")
	}
	return f, values, data, file, text
}

func argoResource(spec argoCommand, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	f, values, data, file, text := argoResourceFlags(spec)
	f.SetOutput(stderr)
	usage := func(format string, args ...any) error {
		return usageError(fmt.Errorf("%s（argo-cli %s %s --help）", fmt.Sprintf(format, args...), spec.group, spec.action))
	}
	pos, err := parseInterleaved(f, args, usage)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			argoResourceUsage(spec, spec.group, stdout)
			if argoResourceWorkspaceRequired(spec) {
				fmt.Fprintln(stdout, "省略 --workspace/--ws 时使用 argo-cli context 中的当前工作区；没有当前工作区时请显式指定。")
			}
		}
		return err
	}
	need := 0
	if spec.id {
		need = 1
	}
	if len(pos) != need {
		return usageError(fmt.Errorf("argo-cli %s %s 需要 %d 个 ID；查看 --help", spec.group, spec.action, need))
	}
	visited := map[string]bool{}
	f.Visit(func(v *flag.Flag) {
		name := v.Name
		if name == "ws" {
			name = "workspace"
		}
		visited[name] = true
	})
	body := map[string]any{}
	if text != nil {
		if visited["data"] {
			return usageError(fmt.Errorf("terminal send 使用 --text 或 --file，不接受 --data"))
		}
		if visited["text"] && visited["file"] {
			return usageError(fmt.Errorf("--text 和 --file 只能给一个"))
		}
		if visited["file"] {
			raw, e := argoReadFile(*file, stdin)
			if e != nil {
				return e
			}
			*text = string(raw)
		} else if !visited["text"] {
			return usageError(fmt.Errorf("terminal send 需要 --text 或 --file"))
		}
		body["data"] = *text
		body["user"] = false
		if !visited["guard"] {
			body["guard"] = true
		}
	} else {
		raw, e := argoInput(*data, *file, stdin)
		if e != nil {
			return e
		}
		if len(raw) > 0 {
			if e = json.Unmarshal(raw, &body); e != nil || body == nil {
				return usageError(fmt.Errorf("--data/--file 必须包含 JSON 对象"))
			}
			if strings.Contains(spec.flags, "codexContext:j") {
				// Preserve integer precision for the typed API validator, including
				// fractions that float64 would silently round to a whole number.
				var exact struct {
					Context json.RawMessage `json:"codexContext"`
				}
				if e = json.Unmarshal(raw, &exact); e != nil {
					return usageError(e)
				}
				if exact.Context != nil {
					body["codexContext"] = exact.Context
				}
			}
		}
	}
	query := url.Values{}
	if spec.group == "session" && spec.action == "search" {
		query.Set("body", "1")
	}
	for field, value := range values {
		name, kind, _ := strings.Cut(strings.TrimPrefix(field, "?"), ":")
		if !visited[argoFlagName(name)] {
			continue
		}
		var v any
		switch p := value.(type) {
		case *string:
			v = *p
		case *bool:
			v = *p
		case *float64:
			v = *p
		case *argoDecimalInt:
			v = int64(*p)
		}
		if kind == "j" {
			raw := []byte(v.(string))
			var err error
			if name == "codexContext" {
				var exact json.RawMessage
				err = json.Unmarshal(raw, &exact)
				v = exact
			} else {
				err = json.Unmarshal(raw, &v)
			}
			if err != nil {
				return usageError(fmt.Errorf("--%s 不是合法 JSON：%w", argoFlagName(name), err))
			}
		}
		if strings.HasPrefix(field, "?") {
			if b, ok := v.(bool); ok {
				if b {
					query.Set(name, "1")
				} else {
					query.Set(name, "0")
				}
			} else {
				query.Set(name, fmt.Sprint(v))
			}
		} else {
			if _, exists := body[name]; exists {
				return usageError(fmt.Errorf("字段 %s 同时出现在 JSON 和参数中", name))
			}
			body[name] = v
		}
	}
	if spec.group == "session" && spec.action == "resume-check" {
		if query.Get("engine") != "codex" && query.Get("engine") != "claude" {
			return usage("需要 --engine codex|claude")
		}
	}
	if strings.Contains(spec.flags, "?ws") && query.Get("ws") == "" || strings.Contains(" "+spec.flags+" ", " ws ") && body["ws"] == nil {
		if argoResourceWorkspaceRequired(spec) || os.Getenv("LOOM_RUN_ID") != "" || os.Getenv("LOOM_TERMINAL_ID") != "" {
			var current map[string]any
			if err := argoControl("cli.context", nil, &current); err != nil {
				return err
			}
			if task, _ := current["task"].(string); task != "" && spec.group == "terminal" && spec.action == "create" {
				return &control.Error{Msg: "后台任务不能新建可见终端标签。执行命令请用原生 shell 工具，验收复用 task 的 --check；读取任务输出用 argo task read <id>。不要为执行命令另选 workspace 或重试创建终端", Code: control.CodeFailed}
			}
			ws, ok := current["workspace"].(string)
			if argoResourceWorkspaceRequired(spec) && ws == "" {
				return usage("缺少工作区；使用 --workspace ID（或 --ws ID），运行 argo-cli context 查看当前工作区")
			}
			if ok {
				if strings.Contains(spec.flags, "?ws") {
					query.Set("ws", ws)
				} else {
					body["ws"] = ws
				}
			}
		}
	}
	if spec.group == "profile" && spec.action != "list" {
		body["action"] = spec.action
	}
	if spec.group == "session" && spec.action == "search" && strings.TrimSpace(query.Get("q")) == "" {
		return usageError(fmt.Errorf("session search 需要 --q 搜索词"))
	}
	endpoint := spec.path
	if spec.id && !spec.selectID {
		endpoint = strings.ReplaceAll(endpoint, "{id}", url.PathEscape(pos[0]))
	}
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	if spec.method == "GET" && len(body) > 0 {
		return usageError(fmt.Errorf("查询命令不接受 JSON 正文"))
	}
	var payload any
	if len(body) > 0 {
		payload = body
	}
	res, err := argoRequest(spec.method, endpoint, payload)
	if err != nil {
		return err
	}
	if spec.selectID {
		var rows []map[string]any
		if spec.group == "automation" {
			var snapshot struct {
				Items []map[string]any `json:"items"`
			}
			if err := json.Unmarshal(res, &snapshot); err != nil {
				return err
			}
			rows = snapshot.Items
		} else if err := json.Unmarshal(res, &rows); err != nil {
			return err
		}
		for _, row := range rows {
			if row["id"] == pos[0] {
				return uiPrintJSON(stdout, row)
			}
		}
		return fmt.Errorf("没有 ID 为 %s 的 %s", pos[0], spec.group)
	}
	return argoPrint(stdout, res)
}

// argoProjectRemoveRoot makes the review step explicit in scripts and Agent
// transcripts: the first call only reads a plan; a second call names the exact
// token the user approved. The POST route itself is write-global.
func argoProjectRemoveRoot(args []string, stdout, stderr io.Writer) error {
	f := flag.NewFlagSet("argo-cli project remove-root", flag.ContinueOnError)
	f.SetOutput(stderr)
	f.Bool("json", false, "JSON")
	path := f.String("path", "", "要解除登记的项目目录")
	plan := f.String("plan", "", "影响计划 token；为空时只读取计划")
	pos, err := parseInterleaved(f, args, terminalUsage)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, argoProjectRemoveRootHelp)
		}
		return err
	}
	if len(pos) != 1 || *path == "" {
		return usageError(fmt.Errorf("用法：argo-cli project remove-root <id> --path DIR [--plan TOKEN]"))
	}
	endpoint := "/api/projects/" + url.PathEscape(pos[0]) + "/roots/remove"
	if *plan == "" {
		res, err := argoRequest("GET", endpoint+"-plan?"+url.Values{"path": {*path}}.Encode(), nil)
		if err != nil {
			return err
		}
		return argoPrint(stdout, res)
	}
	res, err := argoRequest("POST", endpoint, map[string]any{"path": *path, "plan": *plan})
	if err != nil {
		return err
	}
	return argoPrint(stdout, res)
}

func argoControl(method string, params, out any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	return control.Call(ctx, method, params, out)
}

func argoRequestTimeout(method, path string) time.Duration {
	method = strings.ToUpper(strings.TrimSpace(method))
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	switch {
	case method == "POST" && path == "/api/repositories/clone",
		method == "GET" && path == "/api/repositories/scan":
		return 31 * time.Minute
	case method == "POST" && (path == "/api/device-tools/update" || path == "/api/runtime/herdr-core/update"):
		return 11 * time.Minute
	case method == "POST" && (path == "/api/channels/open" || path == "/api/skills/preview" || path == "/api/skills/argo-cli/preview" || path == "/api/skills/install"):
		return 3 * time.Minute
	}
	if method == "PUT" {
		if name, ok := strings.CutPrefix(path, "/api/channels/"); ok && name != "" && !strings.Contains(name, "/") {
			return 3 * time.Minute
		}
	}
	if method == "POST" {
		if rest, ok := strings.CutPrefix(path, "/api/workspaces/"); ok {
			if wsID, tail, ok := strings.Cut(rest, "/"); ok && wsID != "" && (tail == "simulator/connect" || tail == "simulator/install") {
				return 11 * time.Minute
			}
		}
	}
	return 60 * time.Second
}

func argoRequest(method, path string, body any) (json.RawMessage, error) {
	return argoRequestIfMatch(method, path, body, "")
}

func argoRequestIfMatch(method, path string, body any, ifMatch string) (json.RawMessage, error) {
	var raw json.RawMessage
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
	}
	var res argocli.Response
	request := argocli.Request{Method: method, Path: path, Body: raw, IfMatch: ifMatch}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, argoRequestTimeout(method, path))
	defer cancel()
	callErr := control.Call(ctx, "cli.request", request, &res)
	if callErr != nil {
		return nil, callErr
	}
	if res.Status < 200 || res.Status >= 300 {
		var detail struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(res.Body, &detail)
		if detail.Error == "" {
			detail.Error = httpStatusMessage(res.Status)
		}
		code := control.CodeFailed
		if res.Status == 400 {
			code = control.CodeUsage
		}
		return nil, &control.Error{Msg: fmt.Sprintf("HTTP %d: %s", res.Status, detail.Error), Code: code}
	}
	if method == "GET" && len(bytes.TrimSpace(res.Body)) == 0 {
		return nil, &control.Error{Msg: fmt.Sprintf("HTTP %d: GET %s 返回空响应正文，查询结果未知；运行 argo-cli doctor 查看连接诊断", res.Status, path), Code: control.CodeFailed}
	}
	return res.Body, nil
}
func httpStatusMessage(status int) string {
	return fmt.Sprintf("接口请求失败，状态码 %d", status)
}
func argoPrint(w io.Writer, raw json.RawMessage) error {
	if len(raw) == 0 {
		raw = json.RawMessage(`{"ok":true}`)
	}
	var b bytes.Buffer
	if err := json.Indent(&b, raw, "", "  "); err != nil {
		return err
	}
	b.WriteByte('\n')
	_, err := w.Write(b.Bytes())
	return err
}

func argoReadFile(name string, stdin io.Reader) ([]byte, error) {
	var r io.Reader = stdin
	if name != "-" {
		f, err := os.Open(name)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		r = f
	}
	b, err := io.ReadAll(io.LimitReader(r, (1<<20)+1))
	if err != nil {
		return nil, err
	}
	if len(b) > 1<<20 {
		return nil, usageError(fmt.Errorf("输入超过 1 MiB"))
	}
	return b, nil
}
func argoInput(data, file string, stdin io.Reader) ([]byte, error) {
	if data != "" && file != "" {
		return nil, usageError(fmt.Errorf("--data 和 --file 只能给一个"))
	}
	if file != "" {
		return argoReadFile(file, stdin)
	}
	if strings.HasPrefix(data, "@") {
		return argoReadFile(data[1:], stdin)
	}
	if len(data) > 1<<20 {
		return nil, usageError(fmt.Errorf("输入超过 1 MiB"))
	}
	return []byte(data), nil
}

func printArgoAPIHelp(stdout io.Writer) {
	fmt.Fprintln(stdout, "argo-cli api METHOD /api/path [--data JSON | --file FILE] [--json]\n支持的 JSON 接口：")
	routes := make([]string, 0, len(argocli.JSONRoutes))
	for _, route := range argocli.JSONRoutes {
		routes = append(routes, route.Pattern)
	}
	sort.Strings(routes)
	for _, r := range routes {
		fmt.Fprintln(stdout, " ", r)
	}
}

func argoAPI(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		printArgoAPIHelp(stdout)
		return nil
	}
	f := flag.NewFlagSet("argo-cli api", flag.ContinueOnError)
	f.SetOutput(stderr)
	data := f.String("data", "", "JSON 或 @文件")
	file := f.String("file", "", "JSON 文件")
	f.Bool("json", true, "JSON")
	pos, err := parseInterleaved(f, args, terminalUsage)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printArgoAPIHelp(stdout)
		}
		return err
	}
	if len(pos) != 2 {
		return usageError(fmt.Errorf("用法：argo-cli api METHOD /api/path [--data JSON | --file FILE]"))
	}
	raw, err := argoInput(*data, *file, stdin)
	if err != nil {
		return err
	}
	var body any
	if len(raw) > 0 {
		if !json.Valid(raw) {
			return usageError(fmt.Errorf("正文不是合法 JSON"))
		}
		body = json.RawMessage(raw)
	}
	res, err := argoRequest(strings.ToUpper(pos[0]), pos[1], body)
	if err != nil {
		return err
	}
	return argoPrint(stdout, res)
}

type argoSetting struct{ path, fields string }

var argoSettingsMap = map[string]argoSetting{
	"ld":           {"/api/agents/lead-prompt", "text（用 --text 或 --file）；revision 可选，默认读取当前版本；新启动的 LD 生效"},
	"roles":        {"/api/roles", `{"roles":[{"name":"coder","cli":"Codex","desc":"实现","autonomy":"full"}]}`},
	"limits":       {"/api/tasks/limits", `{"limit":10,"limits":{"codex":4},"maxLoad":0.75,"maxCPU":0.75,"maxMem":0.5,"upstream":true,"upstreamErrors":5,"upstreamSessions":3,"upstreamHold":"10m"}；未提供的顶层字段保留；limits 为完整每 CLI 表`},
	"capacity":     {"/api/tasks/capacity", `{"keepFull":["codex"],"fillText":"{cli} 运行 {running}/{limit}，空 {free} 个，按任务清单继续派"}`},
	"continue":     {"/api/agents/continue/settings", `{"plan":true,"planLimit":3,"errors":true}`},
	"automation":   {"/api/automation/settings", `{"crossReview":true,"failureFeedback":true,"reviewHandoff":true,"toolMemoryLimit":"4G"}`},
	"browser":      {"/api/browser/settings", `{"agentTools":true,"agentTabLimit":3}；字段可只给一个，agentTabLimit 为每个 Agent 最多自己打开的标签数（1–20）`},
	"phone":        {"/api/phone/settings", `{"agentTools":true}`},
	"ui":           {"/api/ui/settings", `{"agentTools":true}`},
	"device-tools": {"/api/device-tools/config", "与设备工具设置页共用配置；get 查看当前值"},
	"network":      {"/api/network/proxy", `{"mode":"off|custom|env","proxy":"http://host:port","terminals":true}；get 查看字段`},
	"worktree":     {"/api/worktree-setup", "worktree 初始化配置；get/set 必须传 --repo 绝对路径"},
}

func argoSettings(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" || args[0] == "list" {
		fmt.Fprint(stdout, "argo-cli settings get <key> [--json]\nargo-cli settings get worktree --repo ABS_PATH [--json]\nargo-cli settings set <key> --data JSON | --file FILE [--json]\nargo-cli settings set worktree --repo ABS_PATH --data JSON [--json]\nargo-cli settings set ld --text TEXT | --file lead.md [--revision REV]\nargo-cli settings reset ld|roles [--revision REV]\n配置保存在当前 daemon 的主机上；修改后返回实际保存值。\n\n")
		keys := make([]string, 0, len(argoSettingsMap))
		for k := range argoSettingsMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(stdout, "  %s: %s\n", k, argoSettingsMap[k].fields)
		}
		return nil
	}
	if len(args) < 2 {
		return usageError(fmt.Errorf("需要 settings get|set|reset <key>；运行 argo-cli settings --help"))
	}
	action, key := args[0], args[1]
	if key == "lead" || key == "lead-prompt" {
		key = "ld"
	}
	st, ok := argoSettingsMap[key]
	if !ok {
		return usageError(fmt.Errorf("未知设置 %s；运行 argo-cli settings --help", key))
	}
	f := flag.NewFlagSet("argo-cli settings "+action+" "+key, flag.ContinueOnError)
	f.SetOutput(stderr)
	dataHelp := "JSON 或 @文件"
	if action == "set" && key == "limits" {
		dataHelp += "。" + st.fields
	}
	data := f.String("data", "", dataHelp)
	file := f.String("file", "", "JSON 文件；ld 为原始提示词")
	text := f.String("text", "", "LD 提示词")
	revision := f.String("revision", "", "已读取的 LD revision")
	f.Bool("json", true, "JSON")
	var repo *string
	if key == "worktree" {
		repo = f.String("repo", "", "仓库绝对路径")
	}
	if err := parseCommand(f, args[2:]); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(fmt.Errorf("设置命令不接受额外位置参数"))
	}
	visited := map[string]bool{}
	f.Visit(func(v *flag.Flag) { visited[v.Name] = true })
	if key != "ld" && (visited["text"] || visited["revision"]) {
		return usageError(fmt.Errorf("--text 和 --revision 仅用于 LD 提示词"))
	}
	getPath := st.path
	if repo != nil {
		if !filepath.IsAbs(*repo) {
			return usageError(fmt.Errorf("settings %s worktree 需要 --repo 绝对路径", action))
		}
		getPath += "?repo=" + url.QueryEscape(*repo)
	}
	if key == "device-tools" {
		getPath = "/api/device-tools"
	}
	if action == "get" {
		if visited["data"] || visited["file"] || visited["text"] || visited["revision"] {
			return usageError(fmt.Errorf("settings get 不接受修改参数"))
		}
		if key == "limits" {
			limits, err := argoReadLimits()
			if err != nil {
				return err
			}
			return uiPrintJSON(stdout, limits)
		}
		res, err := argoRequest("GET", getPath, nil)
		if err != nil {
			return err
		}
		return argoPrint(stdout, res)
	}
	if action != "set" && action != "reset" {
		return usageError(fmt.Errorf("未知设置动作 %s", action))
	}
	if action == "reset" {
		if visited["data"] || visited["file"] || visited["text"] {
			return usageError(fmt.Errorf("settings reset 不接受正文"))
		}
		if key != "ld" && key != "roles" {
			return usageError(fmt.Errorf("只有 ld 与 roles 支持 reset"))
		}
		if key == "ld" {
			rev, err := argoLeadRevision(*revision, visited["revision"])
			if err != nil {
				return err
			}
			st.path += "?revision=" + url.QueryEscape(rev)
		}
		res, err := argoRequest("DELETE", st.path, nil)
		if err != nil {
			return err
		}
		return argoPrint(stdout, res)
	}
	body := map[string]any{}
	if key == "ld" {
		if visited["text"] && (visited["file"] || visited["data"]) {
			return usageError(fmt.Errorf("--text、--file、--data 只能给一个"))
		}
		if visited["text"] {
			body["text"] = *text
		} else if visited["file"] {
			if visited["data"] {
				return usageError(fmt.Errorf("--file 和 --data 只能给一个"))
			}
			raw, err := argoReadFile(*file, stdin)
			if err != nil {
				return err
			}
			body["text"] = string(raw)
		} else {
			raw, err := argoInput(*data, "", stdin)
			if err != nil {
				return err
			}
			if err = json.Unmarshal(raw, &body); err != nil || body == nil {
				return usageError(fmt.Errorf("LD 设置需要 --text、--file 或包含 text 的 JSON 对象"))
			}
		}
		rev := *revision
		supplied := visited["revision"]
		if r, ok := body["revision"].(string); ok {
			if supplied && rev != r {
				return usageError(fmt.Errorf("revision 同时给出了不同的值"))
			}
			rev = r
			supplied = true
		}
		rev, err := argoLeadRevision(rev, supplied)
		if err != nil {
			return err
		}
		body["revision"] = rev
	} else {
		raw, err := argoInput(*data, *file, stdin)
		if err != nil {
			return err
		}
		if key == "limits" {
			body, err = argoLimitsUpdate(raw)
			if err != nil {
				return err
			}
		} else if err = json.Unmarshal(raw, &body); err != nil || body == nil || len(body) == 0 {
			return usageError(fmt.Errorf("settings set 需要非空 JSON 对象"))
		}
		if repo != nil {
			if value, exists := body["repo"]; exists && value != *repo {
				return usageError(fmt.Errorf("repo 同时给出了不同的值"))
			}
			body["repo"] = *repo
		}
	}
	res, err := argoRequest("PUT", st.path, body)
	if err != nil {
		return err
	}
	if key == "limits" {
		// An Agent's write is only queued for user approval. Preserve its
		// receipt instead of replacing it with the unchanged capacity.
		var receipt struct{ Pending bool }
		if err := json.Unmarshal(res, &receipt); err != nil {
			return err
		}
		if receipt.Pending {
			return argoPrint(stdout, res)
		}
		return argoSettings([]string{"get", "limits"}, stdin, stdout, stderr)
	}
	return argoPrint(stdout, res)
}

func argoLeadRevision(revision string, supplied bool) (string, error) {
	if supplied {
		return revision, nil
	}
	raw, err := argoRequest("GET", "/api/agents/lead-prompt", nil)
	if err != nil {
		return "", err
	}
	var state struct {
		Revision *string `json:"revision"`
	}
	if err = json.Unmarshal(raw, &state); err != nil {
		return "", err
	}
	if state.Revision == nil {
		return "", fmt.Errorf("LD 配置未返回 revision")
	}
	return *state.Revision, nil
}

func argoReadLimits() (providers.LimitsEdit, error) {
	raw, err := argoRequest("GET", "/api/tasks/capacity", nil)
	if err != nil {
		return providers.LimitsEdit{}, err
	}
	var c providers.TaskCapacity
	if err := json.Unmarshal(raw, &c); err != nil {
		return providers.LimitsEdit{}, err
	}
	v := providers.LimitsEdit{
		Limit: c.Total, Limits: make(map[string]int, len(c.Rows)),
		TierReserved: c.TierReserved, TierLimits: c.TierLimits,
		MaxLoad: c.MaxLoad, MaxCPU: c.MaxCPU, MaxMem: c.MaxMem,
		Upstream: c.Upstream, UpstreamErrors: c.UpstreamErrors,
		UpstreamSessions: c.UpstreamSessions, UpstreamHold: c.UpstreamHold,
	}
	for _, row := range c.Rows {
		v.Limits[row.Key] = row.Limit
	}
	return v, nil
}

func argoLimitsUpdate(raw []byte) (map[string]any, error) {
	var changes map[string]json.RawMessage
	if err := json.Unmarshal(raw, &changes); err != nil || len(changes) == 0 {
		return nil, usageError(fmt.Errorf("settings set 需要非空 JSON 对象"))
	}
	base, err := argoReadLimits()
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(base)
	if err != nil {
		return nil, err
	}
	// Replace supplied fields as whole JSON values, preserving integer precision.
	var next map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &next); err != nil {
		return nil, err
	}
	for k, value := range changes {
		if _, ok := next[k]; !ok && k != "tierReserved" && k != "tierLimits" {
			return nil, usageError(fmt.Errorf("未知 limits 字段 %s", k))
		}
		next[k] = value
	}
	return map[string]any{"base": base, "next": next}, nil
}
