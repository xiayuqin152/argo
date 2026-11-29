package main

// `loomd agent continue` (docs/api.md v1.45): cancel a run's automatic
// continuation through the daemon's control socket. This process only asks;
// the daemon owns the state and the PTY.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"loom/internal/control"
)

func agentContinueCLI(args []string, stdout io.Writer) error {
	var run string
	var cancel bool
	var asJSON bool
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--cancel":
			cancel = true
		case "--json":
			asJSON = true
		case "-h", "--help":
			fmt.Fprint(stdout, "用法：argo agent continue --cancel <run> [--json]\n")
			return nil
		default:
			if len(args[i]) > 0 && args[i][0] == '-' {
				return &control.Error{Msg: "无法识别的参数 " + args[i] + "（argo agent --help）", Code: control.CodeUsage}
			}
			if run != "" {
				return &control.Error{Msg: "只能指定一个 run（argo agent --help）", Code: control.CodeUsage}
			}
			run = args[i]
		}
	}
	if run == "" || !cancel {
		return &control.Error{Msg: "需要 --cancel 和 <run>（argo agent --help）", Code: control.CodeUsage}
	}
	ctx, cancelCtx := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelCtx()
	var res struct {
		Run    string            `json:"run"`
		Action string            `json:"action"`
		Status map[string]string `json:"status"`
	}
	params := map[string]any{"run": run, "action": "cancel"}
	if err := control.Call(ctx, "agent.continue", params, &res); err != nil {
		return err
	}
	if asJSON {
		return json.NewEncoder(stdout).Encode(res)
	}
	fmt.Fprintf(stdout, "已取消 run %s 的自动续跑（计划 %s）\n", run, res.Status["plan"])
	return nil
}
