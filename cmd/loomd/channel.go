package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"loom/internal/channel"
	"loom/internal/control"
)

const channelHelp = `argo channel — port channels between this dev machine and the Mac

Usage:
  argo channel open --from-mac HOST:PORT [--tcp PORT] [--name N]
                     reach a Mac service (127.0.0.1/localhost/::1 only) from
                     here through the private channel socket alias;
                     --tcp also listens on 127.0.0.1:PORT (the Mac asks the user)
  argo channel open --to-mac PORT [--host HOST] [--local-port PORT] [--name N] [--label TEXT]
                     forward HOST:PORT on this machine to the Mac's loopback listener
  argo channel edit NAME --from-mac HOST:PORT | --to-mac PORT [options]
                     replace a saved forwarding configuration (name stays the same)
  argo channel list [--json]
  argo channel close <name>

Channels stay open (and come back after sleep or a restart) until closed.
--local-port chooses the listener port for either direction; 0 allocates one.
Without --local-port, legacy same-port (to-mac) / private socket (from-mac) behavior applies.
Mac targets must use loopback. --label names the mapping for display.
`

// ChannelMain runs `argo channel <args>`.
func ChannelMain(args []string) error { return channelMain(args, "argo") }

func channelMain(args []string, command string) error {
	help := strings.ReplaceAll(channelHelp, "argo channel", command+" channel")
	if len(args) == 0 {
		fmt.Print(help)
		return usageError(errors.New("缺少子命令；运行 " + command + " channel --help"))
	}
	if args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Print(help)
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	switch args[0] {
	case "open", "edit":
		operation := "channel.open"
		if args[0] == "edit" {
			if len(args) < 2 {
				return macUsageErr("用法：" + command + " channel edit NAME [映射参数]")
			}
			operation = "channel.update"
		}
		f := flag.NewFlagSet(command+" channel "+args[0], flag.ContinueOnError)
		var p channel.OpenParams
		f.StringVar(&p.FromMac, "from-mac", "", "Mac host:port")
		f.IntVar(&p.ToMac, "to-mac", 0, "dev-machine port")
		f.IntVar(&p.TCP, "tcp", 0, "also listen on 127.0.0.1:PORT here")
		f.StringVar(&p.Name, "name", "", "channel name")
		f.StringVar(&p.Label, "label", "", "display label")
		f.StringVar(&p.Host, "host", "", "destination host on the dev machine (to-mac)")
		f.Func("local-port", "listener port; 0 allocates automatically", func(value string) error {
			port, err := strconv.Atoi(value)
			if err != nil {
				return err
			}
			p.LocalPort = &port
			return nil
		})
		asJSON := f.Bool("json", false, "print JSON")
		pos, err := parseInterspersed(f, args[1:])
		if err != nil {
			return err
		}
		if args[0] == "edit" {
			if len(pos) != 1 {
				return macUsageErr("用法：" + command + " channel edit NAME [映射参数]")
			}
			editName := pos[0]
			if p.Name != "" && p.Name != editName {
				return macUsageErr("编辑不能修改通道名称")
			}
			p.Name = editName
		} else if len(pos) > 0 {
			return macUsageErr("用法：" + command + " channel open --from-mac HOST:PORT | --to-mac PORT")
		}
		if _, err := channel.SpecFor(p); err != nil {
			return err
		}
		var info channel.Info
		if err := control.Call(ctx, operation, p, &info); err != nil {
			return err
		}
		return printChannel(info, *asJSON)
	case "list":
		f := flag.NewFlagSet(command+" channel list", flag.ContinueOnError)
		asJSON := f.Bool("json", false, "print JSON")
		if err := parseCommand(f, args[1:]); err != nil {
			return err
		}
		if f.NArg() != 0 {
			return macUsageErr("用法：" + command + " channel list [--json]")
		}
		var out struct {
			Channels []channel.Info `json:"channels"`
		}
		if err := control.Call(ctx, "channel.list", nil, &out); err != nil {
			return err
		}
		if *asJSON {
			return json.NewEncoder(os.Stdout).Encode(out)
		}
		if len(out.Channels) == 0 {
			fmt.Println("没有打开的通道")
		}
		for _, c := range out.Channels {
			printChannel(c, false)
		}
		return nil
	case "close":
		f := flag.NewFlagSet(command+" channel close", flag.ContinueOnError)
		f.SetOutput(io.Discard)
		pos, err := parseInterspersed(f, args[1:])
		if errors.Is(err, flag.ErrHelp) {
			fmt.Print(help)
			return nil
		}
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return macUsageErr("用法：" + command + " channel close <name>")
		}
		if err := control.Call(ctx, "channel.close", map[string]string{"name": pos[0]}, nil); err != nil {
			return err
		}
		fmt.Println("已关闭", pos[0])
		return nil
	}
	return macUsageErr(fmt.Sprintf("未知命令 %s channel %s（%s channel --help）", command, args[0], command))
}

func printChannel(c channel.Info, asJSON bool) error {
	if asJSON {
		return json.NewEncoder(os.Stdout).Encode(c)
	}
	where := c.Socket
	switch c.Kind {
	case channel.ToMac:
		where = fmt.Sprintf("Mac 127.0.0.1:%d → 远程 %s", c.MacPort(), c.Destination())
	case channel.FromMac, channel.ADB:
		where += " → Mac " + c.Target
	case channel.Phone:
		where += fmt.Sprintf(" → 手机端口 %d", c.Port)
	}
	if c.TCP != 0 {
		where += fmt.Sprintf("（另监听 127.0.0.1:%d）", c.TCP)
	}
	status := fmt.Sprintf("%s · %d 个连接 · 收 %d B / 发 %d B", c.State, c.Conns, c.BytesIn, c.BytesOut)
	if c.LastError != "" {
		status += " · 最近错误：" + c.LastError
	}
	if r := c.Refused; r != nil {
		status += fmt.Sprintf(" · 已拒绝 %d 个连接（最近 %s", r.Count, r.Last.Local().Format("01-02 15:04:05"))
		if r.Peer != "" {
			status += "，来自 " + r.Peer
		}
		status += "）"
	}
	if c.Error != "" {
		status = "失败：" + c.Error
	}
	if c.Label != "" {
		where = c.Label + " · " + where
	}
	fmt.Printf("%-16s %-8s %s  %s\n", c.Name, c.Kind, where, status)
	return nil
}
