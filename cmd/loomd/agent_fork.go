package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"loom/internal/control"
)

const agentHelp = `argo agent — operate the agent this command runs in (docs/api.md v1.20, v1.45)

Usage:
  argo agent fork [--prompt <text>] [--cli <name>] [--readonly] [--placement right|down|tab] [--json]
        open another agent with this agent's context, next to its terminal in Argo.
        Same engine (Claude family, Codex): a native fork of the session up to its
        latest finished message. Another CLI: a handoff text as its first message.
        --prompt is typed in once the new CLI is ready; --readonly prefixes it with
        「只读调查，不修改文件」. --cli defaults to this agent's CLI.

  argo agent continue --cancel <run> [--json]
        stop this run's automatic continuation for the current plan version.
        The run must belong to a live Agent terminal.

The source is the agent of LOOM_RUN_ID (fork) or the explicit <run>
(continue). Exit status: 0 ok, 1 failed, 2 usage.
`

// agentCLI runs `loomd agent …`.
func agentCLI(args []string, stdout io.Writer) error {
	if len(args) > 0 {
		if args[0] == "wake" {
			return argoAgentWake(args[1:], stdout, os.Stderr)
		}
		if args[0] == "queue" {
			return argoAgentQueue(args[1:], stdout, os.Stderr)
		}
	}
	if len(args) == 0 {
		fmt.Fprint(stdout, agentHelp, agentWakeHelp, agentQueueHelp)
		return usageError(errors.New("缺少子命令；运行 argo agent --help"))
	}
	if args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(stdout, agentHelp, agentWakeHelp, agentQueueHelp)
		return nil
	}
	if args[0] == "continue" {
		return agentContinueCLI(args[1:], stdout)
	}
	if args[0] != "fork" {
		return &control.Error{Msg: fmt.Sprintf("未知子命令 %q（argo agent --help）", args[0]), Code: control.CodeUsage}
	}
	f := flag.NewFlagSet("argo agent fork", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	prompt := f.String("prompt", "", "instruction for the new agent")
	cli := f.String("cli", "", "CLI or profile name of the new agent")
	readonly := f.Bool("readonly", false, "read-only investigation")
	placement := f.String("placement", "", "right, down or tab")
	asJSON := f.Bool("json", false, "print the result as JSON")
	if err := parseCommand(f, args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, agentHelp, agentWakeHelp, agentQueueHelp)
			return nil
		}
		return &control.Error{Msg: err.Error() + "（argo agent --help）", Code: control.CodeUsage}
	}
	if f.NArg() > 0 {
		// `loomd agent fork 看下日志` reads as the prompt.
		if *prompt != "" {
			return &control.Error{Msg: "指令只能给一次（--prompt 或参数）", Code: control.CodeUsage}
		}
		*prompt = strings.Join(f.Args(), " ")
	}
	if os.Getenv("LOOM_RUN_ID") == "" {
		return &control.Error{Msg: "只能在 Argo 启动的 Agent 里分叉（缺少 LOOM_RUN_ID）", Code: control.CodeUsage}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var res struct {
		Run      string `json:"run"`
		Terminal string `json:"terminal"`
		Profile  string `json:"profile"`
		Mode     string `json:"mode"`
		CWD      string `json:"cwd"`
	}
	params := map[string]any{"prompt": *prompt, "cli": *cli, "readonly": *readonly, "placement": *placement}
	if err := control.Call(ctx, "agent.fork", params, &res); err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(stdout).Encode(res)
	}
	how := "原生分叉"
	if res.Mode == "handoff" {
		how = "交接文本"
	}
	fmt.Fprintf(stdout, "已分叉：%s（%s，run %s，终端 %s）\n", res.Profile, how, res.Run, res.Terminal)
	return nil
}
