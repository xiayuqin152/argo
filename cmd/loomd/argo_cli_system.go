package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"loom/internal/argocli"
	"loom/internal/control"
	"loom/internal/paths"
	"loom/internal/server"
	"loom/internal/uibus"
)

const argoSkillsHelp = `argo-cli skills list [--scope builtin|global|workspace --cli claude|codex|gemini|agents --workspace ID --root DIR --profile NAME]
argo-cli skills show --name NAME [上述范围] | --review ID [--path FILE]
argo-cli skills install --scope global|workspace --cli CLI --name NAME --kind local|git|builtin --source PATH_OR_URL [--subdir DIR]
argo-cli skills rollback --scope global|workspace --cli CLI --name NAME [--workspace ID --root DIR]
argo-cli skills uninstall --scope global|workspace --cli CLI --name NAME [--workspace ID --root DIR] --confirm
install / rollback 先返回文件预览；审查后运行同一命令 --review ID 请求写入。写入前备份，不执行包内代码。
uninstall 删除所选技能目录、该技能的版本备份和未应用预览，属于破坏性操作，必须先向用户说明删除范围并加 --confirm。
Agent 请求写入或卸载只返回待确认 id，不能自审；用户在页面确认后才执行。用 argo-cli api GET /api/agent-approvals/ID 查询结果。
argo-cli skills guides | get argo-cli [references/TOPIC.md]
`
const argoTerminalHelp = "argo-cli terminal split <id> [--direction right|down] [--json]\nargo-cli terminal focus <id> [--json]\nargo-cli terminal set-title <id> --title TEXT [--json]\n"

const argoContextHelp = `argo-cli context [--explain] [--json]
默认返回当前可信上下文的 JSON；--explain 在原字段旁添加 explanation，仍输出 JSON。
若响应已有 explanation 字段（含 null），--explain 报字段冲突（exit 1）；默认 context/status 保留原字段。
仅解释一次 cli.context 响应中的 run、terminal、task、external、workspace，不另行查找绑定。
task 已识别而响应没有 workspace 时，先列出工作区，再给需要工作区的命令传 --workspace ID。
示例（ID 替换为 workspace list 返回的工作区 ID）：
  argo-cli context --explain
  argo-cli workspace list
  argo-cli session sources --workspace ID
`

func argoJSONOnly(command string, args []string, stdout io.Writer) error {
	f := flag.NewFlagSet("argo-cli "+command, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.Bool("json", true, "JSON")
	f.Usage = func() { fmt.Fprintf(stdout, "argo-cli %s [--json]\n", command) }
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(fmt.Errorf("用法：argo-cli %s [--json]", command))
	}
	return nil
}

// Focus/title use the acknowledged UI bus. Split creates a shell and therefore
// goes through the existing terminal creation route and its Agent approval.
func argoTerminalUI(args []string, stdout, stderr io.Writer) error {
	action := args[0]
	if action == "switch" {
		action = "focus"
	}
	if action == "set-pane-title" {
		action = "set-title"
	}
	f := flag.NewFlagSet("argo-cli terminal "+action, flag.ContinueOnError)
	f.SetOutput(stderr)
	f.Bool("json", true, "JSON")
	var direction, title *string
	if action == "split" {
		direction = f.String("direction", "right", "right|down")
	}
	if action == "set-title" {
		title = f.String("title", "", "窗格标题，空字符串恢复自动标题")
	}
	f.Usage = func() { fmt.Fprint(stdout, argoTerminalHelp) }
	pos, err := parseInterleaved(f, args[1:], func(s string, a ...any) error { return usageError(fmt.Errorf(s, a...)) })
	if err != nil {
		return err
	}
	if len(pos) != 1 || pos[0] == "" {
		return usageError(fmt.Errorf("terminal %s 需要一个终端 ID", action))
	}
	p := uibus.TerminalEditParams{ID: pos[0]}
	if direction != nil {
		p.Direction = *direction
		if p.Direction != "right" && p.Direction != "down" {
			return usageError(fmt.Errorf("--direction 必须是 right 或 down"))
		}
	}
	if title != nil {
		supplied := false
		f.Visit(func(v *flag.Flag) {
			if v.Name == "title" {
				supplied = true
			}
		})
		if !supplied {
			return usageError(fmt.Errorf("terminal set-title 需要 --title TEXT；空字符串恢复自动标题"))
		}
		p.Title = *title
	}
	if action == "split" {
		var current struct {
			Workspace string `json:"workspace"`
		}
		if err := argoControl("cli.context", nil, &current); err != nil {
			return err
		}
		endpoint := "/api/terminals/" + url.PathEscape(p.ID)
		if current.Workspace != "" {
			endpoint += "?ws=" + url.QueryEscape(current.Workspace)
		}
		raw, err := argoRequest("GET", endpoint, nil)
		if err != nil {
			return err
		}
		var target struct{ WS string }
		if err := json.Unmarshal(raw, &target); err != nil {
			return err
		}
		result, err := argoRequest("POST", "/api/terminals", map[string]string{"ws": target.WS, "sourceTerminal": p.ID, "splitDirection": p.Direction})
		if err != nil {
			return err
		}
		return uiPrintJSON(stdout, result)
	}
	var result uibus.Result
	if err := argoControl("ui.terminal."+action, p, &result); err != nil {
		return err
	}
	return uiPrintJSON(stdout, result)
}

type argoHost struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Kind      string `json:"kind"` // daemon, mac, or desktop directory local/remote
	Platform  string `json:"platform,omitempty"`
	Connected bool   `json:"connected"`
}

// Only connection metadata is exposed, never pairing credentials or addresses.
func (g gatewayFeature) registerHosts(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/cli/hosts", func(w http.ResponseWriter, r *http.Request) {
		name, err := os.Hostname()
		if err != nil {
			http.Error(w, `{"error":"读取主机名失败"}`, http.StatusInternalServerError)
			return
		}
		hosts := []argoHost{{ID: "daemon", Name: name, Kind: "daemon", Platform: runtime.GOOS + "/" + runtime.GOARCH, Connected: true}}
		if directory := g.f.srv.Load().DesktopHosts(); directory != nil {
			hosts = nil
			for _, h := range directory {
				platform := ""
				if h.Kind == "local" {
					platform = runtime.GOOS + "/" + runtime.GOARCH
				}
				hosts = append(hosts, argoHost{ID: h.ID, Name: h.Name, Kind: h.Kind, Connected: h.State == "online", Platform: platform})
			}
		}
		macListed := false
		if gateway := g.f.gateway.Load(); gateway != nil {
			devices, err := gateway.DeviceViews()
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(500)
				json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
				return
			}
			for _, d := range devices {
				hosts = append(hosts, argoHost{ID: d.ID, Name: d.Name, Kind: "mac", Connected: d.Connected})
				macListed = macListed || d.Connected
			}
		}
		if g.f.mac.Connected() && !macListed {
			hosts = append(hosts, argoHost{ID: "mac", Name: "Mac 客户端", Kind: "mac", Platform: "darwin", Connected: true})
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(hosts)
	})
}

func doctorVersion(cli, daemon updateVersion) doctorCheck {
	status := "ok"
	if !cli.matches(daemon) {
		status = "warn"
	}
	detail := fmt.Sprintf("CLI %s/%s build %d; daemon %s/%s build %d",
		cli.Version, cli.Commit, cli.Build, daemon.Version, daemon.Commit, daemon.Build)
	return doctorCheck{ID: "version", Label: "版本/build", Status: status, Detail: detail}
}

func argoDoctor(args []string, stdout, stderr io.Writer) error {
	f := flag.NewFlagSet("argo-cli doctor", flag.ContinueOnError)
	f.SetOutput(stderr)
	f.Bool("json", true, "JSON")
	f.Usage = func() { fmt.Fprintln(stdout, "argo-cli doctor [--json]") }
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(fmt.Errorf("用法：argo-cli doctor [--json]"))
	}
	checks := []doctorCheck{}
	var health struct {
		updateVersion
		PTYD bool
		Host string
	}
	raw, err := argoRequest("GET", "/api/health", nil)
	if err == nil {
		err = json.Unmarshal(raw, &health)
	}
	if err != nil {
		checks = append(checks, doctorCheck{ID: "daemon", Label: "daemon", Status: "error", Detail: err.Error()})
	} else {
		checks = append(checks, doctorCheck{ID: "daemon", Label: "daemon", Status: "ok", Detail: health.Host})
		st := "ok"
		if !health.PTYD {
			st = "error"
		}
		checks = append(checks, doctorCheck{ID: "ptyd", Label: "终端服务 ptyd", Status: st, Detail: fmt.Sprintf("connected=%t", health.PTYD)})
		checks = append(checks, doctorVersion(versionOf(localTarget()), health.updateVersion))
		var hosts []argoHost
		raw, err := argoRequest("GET", "/api/cli/hosts", nil)
		if err == nil {
			err = json.Unmarshal(raw, &hosts)
		}
		if err != nil {
			checks = append(checks, doctorCheck{ID: "mac", Label: "Mac 连接", Status: "error", Detail: err.Error()})
		} else {
			online := 0
			for _, h := range hosts {
				if h.Kind == "mac" && h.Connected {
					online++
				}
			}
			st := "ok"
			if online == 0 {
				st = "warn"
			}
			checks = append(checks, doctorCheck{ID: "mac", Label: "Mac 连接", Status: st, Detail: fmt.Sprintf("%d 个 Mac 在线", online)})
		}
	}
	cli, lookupErr := exec.LookPath("argo-cli")
	if configured := os.Getenv("ARGO_CLI_COMMAND"); configured != "" {
		cli, lookupErr = configured, nil
	}
	link := doctorCheck{ID: "cli-link", Label: "argo-cli 链接", Status: "ok", Detail: cli}
	if lookupErr != nil {
		link.Status, link.Detail = "error", lookupErr.Error()
	} else {
		self, selfErr := paths.Executable()
		a, aErr := os.Stat(cli)
		b, bErr := os.Stat(self)
		if selfErr != nil || aErr != nil || bErr != nil {
			link.Status, link.Detail = "error", fmt.Sprintf("无法核对 CLI 链接 %s", cli)
		} else if !os.SameFile(a, b) {
			link.Status, link.Detail = "warn", cli+" 指向另一个二进制"
		}
	}
	checks = append(checks, link)
	if err := uiPrintJSON(stdout, map[string]any{"version": server.Version, "commit": server.Commit, "build": server.Build, "checks": checks}); err != nil {
		return err
	}
	for _, c := range checks {
		if c.Status == "error" {
			return &control.Error{Msg: "自检发现错误，见 checks", Code: control.CodeFailed}
		}
	}
	return nil
}

// resourceFlagType is used by help/schema, both derived from the real parser.
func resourceFlagType(v *flag.Flag) string {
	if b, ok := v.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
		return "boolean"
	}
	switch v.Value.(flag.Getter).Get().(type) {
	case float64, int, int64:
		return "number"
	}
	return "string"
}

func argoCommandName(group string) string {
	if group == "profile" {
		return "worker"
	}
	return group
}

// Keep native modules discoverable without duplicating their parsers. Their
// version-matched usage is embedded in the schema alongside typed JSON commands.
var argoNativeHelp = map[string]string{
	"browser": browserHelp, "ui": uiHelp, "task": taskHelp, "worktree": worktreeHelp,
	"index": indexHelp, "review": reviewHelp, "ledger": ledgerHelp, "slot": slotHelp,
	"mac": macHelp, "phone": phoneHelp, "channel": channelHelp, "app": appHelp,
	"device": "argo-cli device bridge list [--json] | enable <adb|hdc|usbmux> [--tcp PORT] | disable <adb|hdc|usbmux>",
	"digest": "argo-cli digest [--yesterday|--days N] [--json|--markdown] [--ws ID] [--port N] [--token-file FILE]\nargo-cli digest send [--target ID] [--yesterday|--days N] [--port N] [--token-file FILE]",
}

// Custom parser signatures supplement the HTTP-backed command table. The help
// regression exercises these flags through their actual parsers as well.
var argoCustomSchema = []struct{ command, positionals, flags string }{
	{"task inbox", "", "run limit:n after children:b json:b"},
	{"task compare-reports", "execution-id", "run json:b"},
	{"task list", "", "run team children:b json:b summary:b counts:b active:b latest:b"},
	{"task tree", "[id]", "parent run team active:b all-rounds:b json:b"},
	{"task du", "", "run json:b"},
	{"task status", "[id…]", "family name run team json:b summary:b"},
	{"task wait", "[id…]", "family name run team timeout json:b summary:b process-only:b any:b active:b children:b"},
	{"task stop", "[id]", "run active:b children:b cascade:b keep-children:b"},
	{"task reparent", "id", "to json:b"},
	{"task read", "[id]", "family name run team n:n tail:n lines:n f:b report:b"},
	{"agent wake", "[消息|list|cancel id]", "in at json:b"},
	{"agent queue list", "", "run json:b"},
	{"agent queue show", "id", "run json:b"},
	{"agent queue add", "", "run text submit:b not-before when source json:b"},
	{"agent queue edit", "id", "run text submit:b json:b"},
	{"agent queue move", "", "run order json:b"},
	{"agent queue send", "id", "run json:b"},
	{"agent queue withdraw", "id", "run json:b"},
	{"agent queue flush", "", "run json:b"},
	{"terminal split", "id", "direction json:b"},
	{"terminal focus", "id", "json:b"},
	{"terminal set-title", "id", "title json:b"},
	{"terminal read", "id", "lines:n screen:b since diagnostics:b json:b"},
	{"terminal wait", "id", "for timeout since json:b"},
	{"workspace current", "", "json:b"},
	{"workspace status get", "[id]", "json:b"},
	{"workspace notes get", "[id]", "json:b"},
	{"workspace notes set", "[id]", "text file json:b"},
	{"workspace links list", "[id]", "json:b"},
	{"workspace links add", "[id]", "kind title url json:b"},
	{"workspace links remove", "[id] [linkId]", "json:b"},
	{"project remove-root", "id", "path plan json:b"},
	{"skills list", "", "scope cli workspace root profile json:b"},
	{"skills show", "", "scope cli workspace root profile name review path json:b"},
	{"skills install", "", "scope cli workspace root profile name kind source subdir review json:b"},
	{"skills rollback", "", "scope cli workspace root profile name review json:b"},
	{"review debate start", "", "reviewer max-rounds:n quiet-rounds:n token-budget:n argue-suggestions:b base brief-file json:b"},
	{"review debate status", "[ID]", "json:b"},
	{"review debate stop", "[ID]", "json:b"},
	{"skills guides", "", "json:b"},
	{"skills get", "argo-cli [reference]", "json:b"},
	{"agent-context", "", "group json:b"},
	{"doctor", "", "json:b"},
	{"open-url", "", "url workspace json:b"},
	{"status", "", "json:b"},
	{"context", "", "explain:b json:b"},
	{"version", "", "json:b"},
	{"api", "method path", "data file json:b"},
	{"timeline", "", "limit:n from to today:b workspace run type q cursor json:b"},
	{"settings get", "key", "repo json:b"},
	{"settings set", "key", "repo data file text revision json:b"},
	{"settings reset", "ld|roles", "revision json:b"},
	{"ld get", "", "json:b"},
	{"ld set", "", "data file text revision json:b"},
	{"ld reset", "", "revision json:b"},
	{"recipe list", "", "workspace json:b"},
	{"recipe run", "id|名称", "workspace cwd context json:b"},
}

func argoAgentContext(args []string, stdout, stderr io.Writer) error {
	f := flag.NewFlagSet("argo-cli agent-context", flag.ContinueOnError)
	f.SetOutput(stderr)
	group := f.String("group", "", "只返回指定命令组")
	f.Bool("json", true, "JSON")
	f.Usage = func() { fmt.Fprintln(stdout, "argo-cli agent-context [--group GROUP] [--json]") }
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(fmt.Errorf("用法：argo-cli agent-context [--group GROUP] [--json]"))
	}
	canonical := *group
	if canonical == "profile" || canonical == "profiles" {
		canonical = "worker"
	}
	if canonical == "repo" {
		canonical = "project"
	}
	if canonical == "workspaces" {
		canonical = "workspace"
	}
	if canonical == "sessions" {
		canonical = "session"
	}
	commands := []map[string]any{}
	for _, spec := range argoCommands {
		name := argoCommandName(spec.group)
		if canonical != "" && canonical != name {
			continue
		}
		parser, _, _, _, _ := argoResourceFlags(spec)
		flags := []map[string]any{}
		parser.VisitAll(func(v *flag.Flag) {
			kind := resourceFlagType(v)
			for _, field := range strings.Fields(spec.flags) {
				if strings.HasSuffix(field, ":j") && argoFlagName(strings.TrimSuffix(strings.TrimPrefix(field, "?"), ":j")) == v.Name {
					kind = "json"
				}
			}
			flags = append(flags, map[string]any{"name": "--" + v.Name, "type": kind, "takesValue": kind != "boolean"})
		})
		positional := []string{}
		if spec.id {
			positional = append(positional, "id")
		}
		commands = append(commands, map[string]any{"command": name + " " + spec.action, "positionals": positional, "flags": flags})
	}
	for _, spec := range argoCustomSchema {
		if canonical != "" && strings.Fields(spec.command)[0] != canonical {
			continue
		}
		flags := []map[string]any{}
		for _, field := range strings.Fields(spec.flags) {
			name, kind, _ := strings.Cut(field, ":")
			typ := "string"
			if kind == "b" {
				typ = "boolean"
			} else if kind == "n" {
				typ = "number"
			}
			flags = append(flags, map[string]any{"name": "--" + name, "type": typ, "takesValue": kind != "b"})
		}
		commands = append(commands, map[string]any{"command": spec.command, "positionals": append([]string{}, strings.Fields(spec.positionals)...), "flags": flags})
	}
	// Custom parsers keep their concise authoritative usage in this same document.
	help := map[string]string{}
	for _, g := range []string{"terminal", "session", "files", "workspace", "settings", "skills", "agent-context", "doctor", "open-url", "status", "context", "ld", "version", "api", "recipe", "timeline"} {
		if canonical != "" && canonical != g {
			continue
		}
		var b strings.Builder
		switch g {
		case "terminal", "session", "files":
			argoGroupHelp(g, &b)
		case "workspace":
			b.WriteString("argo-cli workspace current [--json]\n")
			b.WriteString(argoWorkspaceDetailsHelp)
		case "settings":
			argoSettings([]string{"--help"}, nil, &b, io.Discard)
		case "skills":
			b.WriteString(argoSkillsHelp)
		case "agent-context":
			b.WriteString("argo-cli agent-context [--group GROUP] [--json]\n")
		case "doctor":
			b.WriteString("argo-cli doctor [--json]\n")
		case "context":
			b.WriteString(argoContextHelp)
		case "open-url":
			b.WriteString("argo-cli open-url --url URL [--workspace ID] [--json]\n")
		case "ld":
			b.WriteString("argo-cli ld get [--json]\nargo-cli ld set --text TEXT | --file FILE [--revision REV] [--json]\nargo-cli ld reset [--revision REV] [--json]\n")
		case "api":
			b.WriteString("argo-cli api METHOD /api/path [--data JSON | --file FILE] [--json]\n")
		case "timeline":
			b.WriteString("argo-cli timeline [--today|--from T --to T] [--limit N] [--workspace ID] [--run ID] [--type message,tool,change,git,ask,effect,approval,browser] [--q 关键字] [--cursor CURSOR] [--json]\n")
		case "recipe":
			b.WriteString(argoRecipeHelp)
		default:
			b.WriteString("argo-cli " + g + " [--json]\n")
		}
		help[g] = b.String()
	}
	for g, h := range argoNativeHelp {
		if canonical == "" || canonical == g {
			// Related commands such as "argo adb install" may be exclusive to argo.
			help[g] = strings.ReplaceAll(h, "argo "+g+" ", "argo-cli "+g+" ")
		}
	}
	if canonical != "" && len(commands) == 0 && len(help) == 0 {
		return suggestCLIGroupError(*group, argoCLIGroups())
	}
	out := map[string]any{
		"schema": 1, "version": server.Version, "build": server.Build,
		"commands": commands, "help": help, "aliases": agentContextAliases(),
	}
	if canonical == "" {
		// The full document is tens of KB of prose that most discovery calls
		// never read. The default keeps one machine-readable usage line per
		// group; --group <name> still returns the group's complete help.
		for g, text := range help {
			help[g] = firstUsageLine(text)
		}
		out["helpHint"] = "默认每组只给一行用法；需要完整说明时用 argo-cli agent-context --group <命令组>"
	}
	return uiPrintJSON(stdout, out)
}

// firstUsageLine extracts the group's first runnable invocation from its help.
// It selects an existing line verbatim (never synthesising or truncating a
// command) and skips the prose title ("argo-cli <group> — …") and the
// "Usage:"/"用法：" headers, so the compact default shows an executable usage
// line rather than a description or an internal FT/UT reference.
func firstUsageLine(text string) string {
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		trimmed = strings.TrimPrefix(trimmed, "用法：")
		trimmed = strings.TrimPrefix(trimmed, "Usage:")
		trimmed = strings.TrimSpace(trimmed)
		if trimmed == "" {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) < 3 || (fields[0] != "argo" && fields[0] != "argo-cli") {
			continue
		}
		// A title is "argo(-cli) <group> — <prose>": the em-dash in third
		// position marks a description, never a runnable subcommand.
		if fields[2] == "—" {
			continue
		}
		return trimmed
	}
	return ""
}

// agentContextAliases exposes every accepted spelling from one registry: the
// legacy group aliases and the native subcommand aliases in
// internal/argocli. Adding an alias there surfaces here without a second list.
func agentContextAliases() map[string]string {
	aliases := map[string]string{
		"repo": "project", "profile": "worker", "profiles": "worker",
		"terminal switch": "terminal focus", "terminal set-pane-title": "terminal set-title",
	}
	for _, a := range argocli.CommandAliases() {
		aliases[a.Group+" "+a.Alias] = a.Group + " " + a.Canonical
	}
	return aliases
}
