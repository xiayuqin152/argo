package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"loom/internal/control"
	"loom/internal/install"
	"loom/internal/mcpconfig"
	"loom/internal/paths"
	"loom/internal/server"
	"loom/internal/uibus"
	"loom/internal/uimcp"
)

const uiHelp = `argo ui — show files and review changes in the Argo window

Usage:
  argo ui open <path[:line[:col]]> [--line N] [--col N]
                                        open a file in Argo at an optional 1-based line and column
  argo ui preview <file>               preview a file in Argo (HTML, image, PDF, CSV, ...)
  argo ui diff <path>                  show one file in Argo's built-in review (HEAD ↔ working tree)
  argo ui changed [--repo <dir>]       show uncommitted changes in Argo's built-in review (default: current repo)
  argo ui notify <title> [body] [--id <key>]
                                        show a notification; the same --id within a minute is sent once;
                                        at most 6 notifications a minute
  argo ui terminal new [--cwd <dir>] [--title <t>] [--focus]
                                        open a terminal in Argo (does not take focus unless --focus)
                                        main Agents receive a pending creation approval; background tasks cannot create terminals
  argo ui url [--new] <http(s) url>    open a link the way ⌘/Ctrl+click on a terminal link does
                                        (it is BROWSER in Argo's terminals and Agents). A page the
                                        caller's own browser tab already shows is brought to the front
                                        instead; with a page of its own, an Agent's link opens in that
                                        current page rather than a new tab (--new: a new tab, until the
                                        Agent has its tab limit, then its least recently used page
                                        moves). --json reports the tab (tab, reused, reason:
                                        same_url | current_page | tab_limit); a new tab belongs to the
                                        calling Agent (it can close it)
  argo ui status                       whether an Argo window is connected, plus the caller-workspace's reported current theme
  argo ui mcp                          serve ui_open, ui_diff and ui_preview over stdio
                                        All require path. ui_open accepts optional line and column
                                        (both 1-based). A column requires a line.
  argo ui mcp --print-config           print session arguments for Claude Code and Codex
                                        Argo registers the tools at launch when enabled.

All commands except mcp take --json. Exit status: 0 ok, 1 failed, 2 usage, 3 Argo not connected.
`

// uiMain runs `loomd ui` and returns the exit status (control.ExitCode).
func uiMain(args []string, stdout, stderr io.Writer) int {
	err := uiRun(args, stdout)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(stdout, uiHelp)
		return 0
	}
	if err != nil {
		fmt.Fprintln(stderr, "argo ui:", err)
	}
	return commandExitCode(err)
}

func uiUsage(format string, args ...any) error {
	return &control.Error{Msg: fmt.Sprintf(format, args...) + "（argo ui --help）", Code: control.CodeUsage}
}

// parseInterleaved parses flags that may come before, between or after the
// positional arguments; "--" ends the flags. A bad flag is reported through
// usage (the command's own help hint).
func parseInterleaved(f *flag.FlagSet, args []string, usage func(string, ...any) error) ([]string, error) {
	f.SetOutput(io.Discard)
	var pos []string
	for {
		if err := parseCommand(f, args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, err
			}
			return nil, usage("%v", err)
		}
		rest := f.Args()
		if len(rest) == 0 {
			return pos, nil
		}
		if endedWithDoubleDash(f, args[:len(args)-len(rest)]) {
			return append(pos, rest...), nil
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
}

// endedWithDoubleDash reports whether the tokens consumed by f.Parse ended at a
// standalone "--" end-of-flags delimiter rather than a flag whose value is "--".
func endedWithDoubleDash(f *flag.FlagSet, consumed []string) bool {
	for i := 0; i < len(consumed); i++ {
		tok := consumed[i]
		if tok == "--" {
			return true
		}
		if !strings.HasPrefix(tok, "-") || tok == "-" {
			return false
		}
		name := strings.TrimPrefix(tok, "-")
		if strings.HasPrefix(name, "-") {
			name = name[1:]
		}
		name, _, hasEq := strings.Cut(name, "=")
		if hasEq {
			continue
		}
		fl := f.Lookup(name)
		if fl == nil {
			continue
		}
		if bf, ok := fl.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			continue
		}
		i++
	}
	return false
}

func absPath(p string) (string, error) {
	if p == "" {
		return os.Getwd()
	}
	return filepath.Abs(p)
}

// splitLocation splits path[:line[:col]]. An existing literal path wins.
// For a:1:2, keep line 1, column 2 on a unless only a:1 exists.
func splitLocation(arg string) (path string, line, col int) {
	path = arg
	for range 2 {
		i := strings.LastIndexByte(path, ':')
		if i <= 0 {
			break
		}
		n, convErr := strconv.Atoi(path[i+1:])
		if convErr != nil || n <= 0 {
			break
		}
		if _, err := os.Stat(path); err == nil {
			if line == 0 {
				break
			}
			if _, err := os.Stat(path[:i]); os.IsNotExist(err) {
				break
			}
		}
		path, line, col = path[:i], n, line
	}
	return path, line, col
}

func uiRun(args []string, stdout io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(stdout, uiHelp)
		if len(args) == 0 {
			return uiUsage("缺少子命令")
		}
		return nil
	}
	cmd, rest := args[0], args[1:]
	if cmd == "mcp" {
		return uiMCP(rest, stdout)
	}
	if cmd == "terminal" {
		if len(rest) > 0 && (rest[0] == "-h" || rest[0] == "--help" || rest[0] == "help") {
			return flag.ErrHelp
		}
		if len(rest) == 0 || rest[0] != "new" {
			return uiUsage("用法：argo ui terminal new [--cwd] [--title] [--focus]")
		}
		cmd, rest = "terminal new", rest[1:]
	}
	f := flag.NewFlagSet("argo ui "+cmd, flag.ContinueOnError)
	asJSON := f.Bool("json", false, "print JSON")
	var (
		repo, id, cwd, title *string
		focus, fresh         *bool
		openLine, openCol    int
	)
	switch cmd {
	case "changed":
		repo = f.String("repo", "", "repository")
	case "notify":
		id = f.String("id", "", "dedupe key")
	case "terminal new":
		cwd = f.String("cwd", "", "working directory")
		title = f.String("title", "", "title")
		focus = f.Bool("focus", false, "take focus")
	case "url":
		fresh = f.Bool("new", false, "open in a new tab instead of the current page")
	case "open":
		f.IntVar(&openLine, "line", 0, "1-based line number")
		f.IntVar(&openCol, "col", 0, "1-based column number (requires --line)")
		f.IntVar(&openCol, "column", 0, "alias of --col")
	case "diff", "preview", "status":
	default:
		return uiUsage("未知子命令 %q", cmd)
	}
	pos, err := parseInterleaved(f, rest, uiUsage)
	if err != nil {
		return err
	}
	var method string
	var params any
	switch cmd {
	case "open":
		if len(pos) != 1 || pos[0] == "" {
			return uiUsage("用法：argo ui open <path[:line[:col]]> [--line N] [--col N]")
		}
		var lineSet, colSet bool
		f.Visit(func(fl *flag.Flag) {
			switch fl.Name {
			case "line":
				lineSet = true
			case "col", "column":
				colSet = true
			}
		})
		if (lineSet && openLine < 1) || (colSet && openCol < 1) {
			return uiUsage("--line 与 --col 须为正整数")
		}
		p, line, col := splitLocation(pos[0])
		if lineSet {
			if line > 0 {
				return uiUsage("不能同时使用 path:line 与 --line")
			}
			line = openLine
		}
		if colSet {
			if col > 0 {
				return uiUsage("不能同时使用 path:line:col 与 --col")
			}
			if line <= 0 {
				return uiUsage("--col 需要同时提供 --line 或 path:line")
			}
			col = openCol
		}
		abs, err := absPath(p)
		if err != nil {
			return err
		}
		method, params = "ui.open", uibus.OpenParams{Path: abs, Line: line, Column: col}
	case "diff", "preview":
		if len(pos) != 1 || pos[0] == "" {
			return uiUsage("用法：argo ui %s <path>", cmd)
		}
		abs, err := absPath(pos[0])
		if err != nil {
			return err
		}
		method, params = "ui."+cmd, uibus.DiffParams{Path: abs}
	case "changed":
		if len(pos) != 0 {
			return uiUsage("用法：argo ui changed [--repo <dir>]")
		}
		abs, err := absPath(*repo)
		if err != nil {
			return err
		}
		method, params = "ui.changed", uibus.ChangedParams{Repo: abs}
	case "notify":
		if len(pos) < 1 || len(pos) > 2 {
			return uiUsage("用法：argo ui notify <标题> [正文] [--id <key>]")
		}
		p := uibus.NotifyParams{Title: pos[0], ID: *id}
		if len(pos) == 2 {
			p.Body = pos[1]
		}
		method, params = "ui.notify", p
	case "terminal new":
		if len(pos) != 0 {
			return uiUsage("用法：argo ui terminal new [--cwd <dir>] [--title <t>] [--focus]")
		}
		abs, err := absPath(*cwd)
		if err != nil {
			return err
		}
		method, params = "ui.terminal.new", uibus.TerminalParams{Cwd: abs, Title: *title, Focus: *focus}
	case "url":
		if len(pos) != 1 {
			return uiUsage("用法：argo ui url [--new] <http(s) 链接>")
		}
		method, params = "ui.url", uibus.URLParams{URL: pos[0], New: *fresh} // loomd checks it
	case "status":
		if len(pos) != 0 {
			return uiUsage("用法：argo ui status")
		}
		return uiStatus(stdout, *asJSON)
	}
	timeout := uibus.AckTimeout + 5*time.Second
	if cmd == "url" {
		// An Agent's link may move its own page: the load can take as long as a
		// browser command (30 s) after the page's receipt.
		timeout += uibus.URLNavigateWait
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var raw json.RawMessage
	if err := control.Call(ctx, method, params, &raw); err != nil {
		if p, ok := params.(uibus.URLParams); ok {
			// $BROWSER's caller (gh, Python webbrowser, …) only sees a failure;
			// the link must still reach the user.
			return fmt.Errorf("%w；请手动打开：%s", err, p.URL)
		}
		return err
	}
	var res struct {
		uibus.Result
		Pending bool   `json:"pending"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return err
	}
	if *asJSON {
		return uiPrintJSON(stdout, raw)
	}
	var page struct {
		Asked []string `json:"asked"`
	}
	json.Unmarshal(res.Page, &page)
	switch {
	case res.Pending:
		fmt.Fprintln(stdout, res.Message)
	case len(page.Asked) > 0:
		fmt.Fprintf(stdout, "%s 属于 %d 个工作区，已在 Argo 页面请用户选择\n", res.Path, len(page.Asked))
	case res.Deduped:
		fmt.Fprintln(stdout, "相同 --id 的通知一分钟内已发过，未重复发送")
	case res.Path != "":
		fmt.Fprintf(stdout, "已在 Argo 中执行 %s：%s\n", res.Op, res.Path)
	case cmd == "url" && res.Reason == "current_page":
		fmt.Fprintf(stdout, "已在你当前的标签 %s 里打开：%s（默认不新开标签；要并排比较用 --new）\n", res.Tab, pos[0])
	case cmd == "url" && res.Reason == "tab_limit":
		fmt.Fprintf(stdout, "标签已达上限，没有新开：改在最久没用的标签 %s 里打开：%s（上限在设置 › 浏览器里调）\n", res.Tab, pos[0])
	case cmd == "url" && res.Reused:
		fmt.Fprintf(stdout, "已切换到已打开的标签 %s：%s\n", res.Tab, pos[0])
	case cmd == "url" && res.Tab != "":
		fmt.Fprintf(stdout, "已在 Argo 中打开（标签 %s）：%s\n", res.Tab, pos[0])
	case cmd == "url":
		fmt.Fprintf(stdout, "已在 Argo 中打开：%s\n", pos[0])
	default:
		fmt.Fprintf(stdout, "已在 Argo 中执行 %s\n", res.Op)
	}
	return nil
}

func uiPrintJSON(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(b))
	return err
}

// uiStatus prints the status and exits 3 when no Loom page is connected.
func uiStatus(stdout io.Writer, asJSON bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var st uibus.Status
	if err := control.Call(ctx, "ui.status", nil, &st); err != nil {
		return err
	}
	if asJSON {
		if err := uiPrintJSON(stdout, st); err != nil {
			return err
		}
	} else if st.Connected {
		fmt.Fprintf(stdout, "Argo 已连接（%d 个页面）\n", len(st.Pages))
		reported := false
		for _, p := range st.Pages {
			if p.Theme == nil {
				continue
			}
			reported = true
			fmt.Fprintf(stdout, "工作区 %s 当前主题：%s / %s（%s，更新于 %s）\n", p.WS, p.Theme.Appearance, p.Theme.ID, p.Theme.Name, p.Theme.UpdatedAt.Format(time.RFC3339))
		}
		if !reported {
			fmt.Fprintln(stdout, "当前主题：unknown（页面未上报、活性未确认、未连接或未绑定调用方工作区）")
		}
	}
	if !st.Connected {
		return control.Disconnected("界面操作")
	}
	return nil
}

// uiMCP runs `loomd ui mcp`: the ui tools for an Agent's MCP client
// (FT169-01). Every tool is the control method `loomd ui` itself calls.
func uiMCP(args []string, stdout io.Writer) error {
	if serviceHelpRequested(args) {
		return flag.ErrHelp
	}
	printConfig := false
	for _, a := range args {
		if a != "--print-config" {
			return uiUsage("用法：argo ui mcp [--print-config]")
		}
		printConfig = true
	}
	if printConfig {
		exe, err := paths.Executable()
		if err != nil {
			return err
		}
		exe = install.StablePath(exe)
		claude, err := mcpconfig.ClaudeJSON(map[string]map[string]any{uimcp.MCPServerName: mcpconfig.Server(exe, []string{"ui", "mcp"}, nil)})
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, uiMCPConfig, claude, uimcp.MCPServerName, uimcp.CodexMCPTable(exe))
		return nil
	}
	dir, _ := os.Getwd()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	m := &uimcp.MCP{
		Call: func(ctx context.Context, method string, params any) (uibus.Result, error) {
			ctx, cancel := context.WithTimeout(ctx, uibus.AckTimeout+5*time.Second)
			defer cancel()
			var res uibus.Result
			err := control.Call(ctx, method, params, &res)
			return res, err
		},
		Version: server.Version, Dir: dir, Connected: toolConnected(uimcp.MCPServerName),
	}
	return m.Serve(ctx, os.Stdin, stdout)
}

const uiMCPConfig = `# 开启「设置 › Agent › 为 Agent 自动注册界面工具」后，Argo 启动 Claude Code / Codex 时会为该会话注册这些工具。
# 其他启动方式可用下面的会话级参数；不会写入任何配置文件。
# Claude Code：claude --mcp-config '<下一行>' …
%s
# Codex：codex -c '<下一行>' …
mcp_servers.%s=%s
`
