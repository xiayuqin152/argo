package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"loom/internal/control"
	"loom/internal/server"
	"loom/internal/uibus"
)

const terminalHelp = `argo terminal — read and wait on the other terminals of this workspace (read-only, FT107-01)

Usage:
  argo terminal list [--json]
        the terminals and Agents of the caller's workspace: id, status, CLI, title, cwd
  argo terminal read <id> [--lines 200] [--screen] [--since <mark>] [--json]
        the terminal's recent output as plain text (scrollback included, at most
        2000 lines); --screen reads what it shows now (better for full-screen TUIs);
        stderr ends with the mark of this read, --since <mark> reads only what came after
  argo terminal read <id> --diagnostics [--json]
        saved/page/instance scrollback, viewport rows and normal physical buffer
        length from the current workspace's active page (JSON, no terminal text).
        No page, timeout, released/missing pane or unreadable setting is unknown;
        never opens/focuses/restores a pane. Normal capacity is history N + rows R.
        switchTiming is the last page-local reveal/flush/parser/grid/next-rAF event
        for this terminal, or null. next-rAF is not first paint or API latency.
  argo terminal wait <id> --for exit|idle|text:<regex> [--timeout 100] [--since <mark>] [--json]
        wait until the terminal exits, its Agent is idle (waiting for you or done, by
        the Agent's state, not the screen), or its output after the wait starts (or
        after --since) matches the RE2 expression; --timeout in seconds or a duration
        (default 100 s, under the Agent CLIs' 2-minute shell timeout; at most 30m;
        a nonzero timeout must be at least 1ms)
        To wait for what something you are about to trigger prints, read first, then
        trigger, then wait --since <that read's mark>: output printed before the wait
        starts is otherwise not looked at.

Only terminals of the caller's verified workspace (run, terminal or background
task's recorded team) are readable; text is masked for credentials.
Run shell commands with native shell tools; task --check runs headless checks.
These reads never create a terminal. Nothing is ever typed into a terminal.
Background tasks below full autonomy may not use these commands (the control
socket refuses them, BG9-01).
Exit status: 0 ok/met, 1 failed or refused (also: the terminal ended before the
condition), 2 usage, 124 wait timed out (the terminal goes on; call wait again).
`

func init() {
	featureHelp = append(featureHelp, func() string {
		return "  argo terminal list|read|wait   read and wait on this workspace's terminals (argo terminal --help)\n"
	})
}

func terminalUsage(format string, args ...any) error {
	return usageError(fmt.Errorf(format+"（argo terminal --help）", args...))
}

func terminalCommand(args []string) error {
	return terminalRun(args, os.Stdout, os.Stderr)
}

func terminalRun(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(stdout, terminalHelp)
		if len(args) == 0 {
			return terminalUsage("缺少子命令")
		}
		return nil
	}
	cmd, rest := args[0], args[1:]
	f := flag.NewFlagSet("argo terminal "+cmd, flag.ContinueOnError)
	asJSON := f.Bool("json", false, "print JSON")
	var (
		lines           *int
		screen          *bool
		diagnostics     *bool
		since, what, to *string
	)
	switch cmd {
	case "list":
	case "read":
		lines = f.Int("lines", 0, "lines")
		screen = f.Bool("screen", false, "current screen")
		diagnostics = f.Bool("diagnostics", false, "read page/pane metadata only")
		since = f.String("since", "", "mark")
	case "wait":
		what = f.String("for", "", "exit|idle|text:<regex>")
		to = f.String("timeout", "", "timeout")
		since = f.String("since", "", "mark")
	default:
		return terminalUsage("未知子命令 %q", cmd)
	}
	pos, err := parseInterleaved(f, rest, terminalUsage)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, terminalHelp)
		}
		return err
	}
	mark, err := parseMark(since)
	if err != nil {
		return err
	}
	switch cmd {
	case "list":
		if len(pos) != 0 {
			return terminalUsage("用法：argo terminal list [--json]")
		}
		var res server.TerminalReadList
		if err := terminalCall("terminal.list", nil, &res, 0); err != nil {
			return err
		}
		if *asJSON {
			return uiPrintJSON(stdout, res)
		}
		return printTerminalList(stdout, res)
	case "read":
		if len(pos) != 1 {
			return terminalUsage("用法：argo terminal read <id> [--lines 200] [--screen] [--since <mark>]")
		}
		if *diagnostics {
			var textFlags bool
			f.Visit(func(flag *flag.Flag) {
				if flag.Name == "lines" || flag.Name == "screen" || flag.Name == "since" {
					textFlags = true
				}
			})
			if textFlags {
				return terminalUsage("--diagnostics 不能与 --lines、--screen 或 --since 一起用")
			}
			ctx, cancel := context.WithTimeout(context.Background(), uibus.AckTimeout+5*time.Second)
			defer cancel()
			var res uibus.TerminalDiagnostics
			if err := control.Call(ctx, "ui.terminal.diagnostics", map[string]string{"id": pos[0]}, &res); err != nil {
				return err
			}
			return uiPrintJSON(stdout, res)
		}
		var res server.TerminalReadText
		p := server.TerminalReadParams{ID: pos[0], Lines: *lines, Screen: *screen, Since: mark}
		if err := terminalCall("terminal.read", p, &res, 0); err != nil {
			return err
		}
		if *asJSON {
			return uiPrintJSON(stdout, res)
		}
		if res.Text != "" {
			fmt.Fprintln(stdout, res.Text)
		}
		var notes []string
		if res.Truncated {
			notes = append(notes, fmt.Sprintf("只显示最后 %d 行", res.Lines))
		}
		if res.Gap {
			notes = append(notes, "--since 之后的一部分输出已滚出缓冲区")
		}
		if res.Mark != nil {
			notes = append(notes, fmt.Sprintf("mark %d（--since %d 只读之后的新输出）", *res.Mark, *res.Mark))
		}
		if len(notes) > 0 {
			fmt.Fprintln(stderr, strings.Join(notes, "；"))
		}
		return nil
	}
	// wait
	if len(pos) != 1 {
		return terminalUsage("用法：argo terminal wait <id> --for exit|idle|text:<正则> [--timeout 100]")
	}
	p := server.TerminalWaitParams{ID: pos[0], For: *what, Since: mark}
	if pattern, ok := strings.CutPrefix(*what, "text:"); ok {
		p.For, p.Pattern = "text", pattern
	}
	timeout, err := parseTimeout(*to)
	if err != nil {
		return err
	}
	// Valid seconds/durations have decimal numbers and digit-free units.
	// Keep zero spellings, but reject nonzero input rounded to zero (0.1ns).
	if timeout < time.Millisecond && (timeout != 0 || strings.ContainsAny(*to, "123456789")) {
		return terminalUsage("--timeout 非零时至少为 1ms，0 使用默认等待时间")
	}
	p.TimeoutMs = timeout.Milliseconds()
	if timeout == 0 {
		timeout = 100 * time.Second // the server's default
	}
	var res server.TerminalWaitResult
	if err := terminalCall("terminal.wait", p, &res, timeout); err != nil {
		return err
	}
	if *asJSON {
		if err := uiPrintJSON(stdout, res); err != nil {
			return err
		}
	} else {
		printWaitResult(stdout, res)
	}
	switch {
	case res.Met:
		return nil
	case res.Reason == "timeout":
		msg := fmt.Sprintf("等了 %s 条件还没满足，终端 %s 照常运行；再调一次 argo terminal wait 继续等", timeout, res.ID)
		return &control.Error{Msg: msg, Code: control.CodeWaitTimeout}
	}
	return &control.Error{Msg: fmt.Sprintf("终端 %s 已结束，等待的条件不会再出现", res.ID), Code: control.CodeFailed}
}

// terminalCall calls serve; wait is how long the server may hold the call.
func terminalCall(method string, params, out any, wait time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), wait+30*time.Second)
	defer cancel()
	return control.Call(ctx, method, params, out)
}

func parseMark(v *string) (*int64, error) {
	if v == nil || *v == "" {
		return nil, nil
	}
	n, err := strconv.ParseInt(*v, 10, 64)
	if err != nil || n < 0 {
		return nil, terminalUsage("--since 要用上一次 read/wait 给出的 mark（非负整数），不是 %q", *v)
	}
	return &n, nil
}

func terminalCreatorCells(row server.TerminalReadRow) (creator, taskState string) {
	if row.Creator == nil {
		return "未记录", "未知"
	}
	creator = row.Creator.Name
	if creator == "" {
		creator = row.Creator.Execution
	}
	if row.Creator.Execution != "" && creator != row.Creator.Execution {
		creator += "（" + row.Creator.Execution + "）"
	}
	taskState = row.Creator.State
	if taskState == "" {
		taskState = "未知"
	}
	if row.Creator.Error != "" {
		taskState = "未知（读取失败）"
	} else if row.Creator.Outcome != "" && row.Creator.Outcome != row.Creator.State {
		taskState += "/" + row.Creator.Outcome
	}
	return creator, taskState
}

func printTerminalList(w io.Writer, res server.TerminalReadList) error {
	if len(res.Terminals) == 0 {
		_, err := fmt.Fprintln(w, "这个工作区没有终端")
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\t状态\t任务状态\t创建任务\tCLI\t标题\t目录")
	for _, t := range res.Terminals {
		title := t.Title
		if t.Self {
			title += "（本终端）"
		}
		creator, taskState := terminalCreatorCells(t)
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", t.ID, t.Status, taskState, creator, firstNonEmptyStr(t.CLI, "-"), title, t.CWD)
	}
	return tw.Flush()
}

func printWaitResult(w io.Writer, res server.TerminalWaitResult) {
	switch res.Reason {
	case "exit", "exited":
		code := "未知"
		if res.ExitCode != nil {
			code = strconv.Itoa(*res.ExitCode)
		}
		fmt.Fprintf(w, "终端 %s 已退出（退出码 %s）\n", res.ID, code)
	case "idle":
		fmt.Fprintf(w, "终端 %s 的 Agent 已空闲（%s）\n", res.ID, res.State)
	case "text":
		fmt.Fprintf(w, "终端 %s 出现匹配：%s\n", res.ID, res.Match)
	}
	if res.Mark != nil {
		fmt.Fprintf(w, "mark %d\n", *res.Mark)
	}
}
