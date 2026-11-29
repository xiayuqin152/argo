package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"loom/internal/control"
	"loom/internal/mac"
)

func macRunMain(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("argo mac run", flag.ContinueOnError)
	timeout := f.Duration("timeout", 10*time.Minute, "执行超时，最多 1 小时")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() == 0 || *timeout <= 0 || *timeout > time.Hour {
		return macUsageErr("用法：argo mac run [--timeout 10m] <Mac 工具名称或绝对路径> [参数…]")
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout+2*time.Minute)
	defer cancel()
	argv := append([]string{}, f.Args()[1:]...)
	var reply mac.Reply
	err := control.CallStream(ctx, "mac.run", map[string]any{"tool": f.Arg(0), "argv": argv, "timeoutMs": timeout.Milliseconds()}, &reply, func(c control.Chunk) error {
		target := os.Stdout
		if c.Stream == "stderr" {
			target = os.Stderr
		}
		written := make(chan error, 1)
		go func() { _, e := target.Write(c.Data); written <- e }()
		select {
		case err := <-written:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if err != nil {
		return err
	}
	var result struct {
		ExitCode *int   `json:"exitCode"`
		Warning  string `json:"warning"`
	}
	if err := json.Unmarshal(reply.Result, &result); err != nil || result.ExitCode == nil || *result.ExitCode < 0 || *result.ExitCode > 255 {
		return fmt.Errorf("Mac 工具未返回有效退出码")
	}
	if result.Warning != "" {
		fmt.Fprintln(os.Stderr, "argo:", result.Warning)
	}
	if *result.ExitCode != 0 {
		return &control.Error{Msg: fmt.Sprintf("Mac 工具退出码 %d", *result.ExitCode), Code: *result.ExitCode}
	}
	return nil
}
