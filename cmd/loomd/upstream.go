package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/control"
	"loom/internal/usagestats"
)

const upstreamHelp = `argo upstream — 被动上游健康（不调用模型）

用法：
  argo upstream status [--days 1|7|30] [--json]
                       按 CLI / 模型 / 类别显示错误率、24 小时序列和最近爆发
  argo upstream gate [--wait 10m] [--json]
                       可派时退出码 0；暂缓时说明原因，等待超时退出码 1
`

// installUpstreamGateClient gives standalone argo/argo-cli task processes the
// same admission decision as serve. Default-off needs no daemon; an enabled
// gate fails explicitly when its API cannot be reached.
func installUpstreamGateClient() {
	providers.SetUpstreamGate(func() (providers.UpstreamGate, error) {
		limits, err := providers.LoadTaskLimits()
		if err != nil {
			return providers.UpstreamGate{}, err
		}
		if !limits.Upstream {
			return providers.UpstreamGate{Allowed: true, Mode: providers.UpstreamOpen, Limit: limits.Total}, nil
		}
		raw, err := argoRequest("GET", "/api/upstream/gate", nil)
		if err != nil {
			return providers.UpstreamGate{}, err
		}
		var gate usagestats.UpstreamGateResponse
		if err := json.Unmarshal(raw, &gate); err != nil {
			return providers.UpstreamGate{}, err
		}
		return gate.UpstreamGate, nil
	})
}

func upstreamCommand(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		_, err := io.WriteString(stdout, upstreamHelp)
		return err
	}
	switch args[0] {
	case "status":
		return upstreamStatusCommand(args[1:], stdout, stderr)
	case "gate":
		return upstreamGateCommand(args[1:], stdout, stderr)
	default:
		return usageError(fmt.Errorf("未知命令 upstream %s；运行 argo upstream --help", args[0]))
	}
}

func upstreamStatusCommand(args []string, stdout, stderr io.Writer) error {
	f := flag.NewFlagSet("argo upstream status", flag.ContinueOnError)
	f.SetOutput(stderr)
	asJSON := f.Bool("json", false, "机器可读 JSON")
	days := f.Int("days", 7, "统计天数：1、7 或 30")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 || (*days != 1 && *days != 7 && *days != 30) {
		return usageError(fmt.Errorf("用法：argo upstream status [--days 1|7|30] [--json]"))
	}
	raw, err := argoRequest("GET", fmt.Sprintf("/api/usage/upstream?days=%d", *days), nil)
	if err != nil {
		return err
	}
	if *asJSON {
		return argoPrint(stdout, raw)
	}
	var status usagestats.UpstreamStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "上游错误 %d 次，错误率 %.1f%%（近 %d 天）\n", status.Errors, status.ErrorRate, status.Days); err != nil {
		return err
	}
	if status.Burst != nil {
		if _, err := fmt.Fprintln(stdout, status.Burst.Text+"；多个会话同类错误，优先检查共享上游"); err != nil {
			return err
		}
	}
	for _, row := range status.ByKind {
		if _, err := fmt.Fprintf(stdout, "%s：%d 次 / %d 个会话\n", row.Label, row.Errors, row.Sessions); err != nil {
			return err
		}
	}
	if status.Errors == 0 {
		_, err = io.WriteString(stdout, "这段时间没有上游错误\n")
	}
	return err
}

func upstreamGateCommand(args []string, stdout, stderr io.Writer) error {
	f := flag.NewFlagSet("argo upstream gate", flag.ContinueOnError)
	f.SetOutput(stderr)
	wait := f.Duration("wait", 0, "等待上游暂缓结束的最长时间，例如 10m")
	asJSON := f.Bool("json", false, "机器可读 JSON")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 || *wait < 0 {
		return usageError(fmt.Errorf("用法：argo upstream gate [--wait 10m] [--json]"))
	}
	deadline := time.Now().Add(*wait)
	for {
		raw, err := argoRequest("GET", "/api/upstream/gate", nil)
		if err != nil {
			return err
		}
		var gate usagestats.UpstreamGateResponse
		if err := json.Unmarshal(raw, &gate); err != nil {
			return err
		}
		if gate.Allowed {
			if *asJSON {
				return argoPrint(stdout, raw)
			}
			_, err := fmt.Fprintf(stdout, "可派：%s（后台任务名额 %d）\n", gate.Mode, gate.Limit)
			return err
		}
		if time.Now().After(deadline) {
			if *asJSON {
				if err := argoPrint(stdout, raw); err != nil {
					return err
				}
			}
			return &control.Error{Msg: gate.Reason, Code: control.CodeFailed}
		}
		pause := 2 * time.Second
		if left := time.Until(deadline); left < pause {
			pause = left
		}
		time.Sleep(pause)
	}
}
