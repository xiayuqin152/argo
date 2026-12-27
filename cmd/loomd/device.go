package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"loom/internal/control"
)

func DeviceMain(args []string) error {
	if len(args) == 0 {
		fmt.Println("argo device bridge list [--json] | enable <adb|hdc|usbmux> [--tcp PORT] | disable <adb|hdc|usbmux>")
		return macUsageErr("缺少子命令；运行 argo device --help")
	}
	if args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Println("argo device bridge list [--json] | enable <adb|hdc|usbmux> [--tcp PORT] | disable <adb|hdc|usbmux>")
		return nil
	}
	if args[0] != "bridge" || len(args) < 2 {
		return macUsageErr("用法：argo device bridge list|enable|disable")
	}
	if args[1] == "-h" || args[1] == "--help" || args[1] == "help" {
		fmt.Println("argo device bridge list [--json] | enable <adb|hdc|usbmux> [--tcp PORT] | disable <adb|hdc|usbmux>")
		return nil
	}
	f := flag.NewFlagSet("argo device bridge", flag.ContinueOnError)
	tcp := f.Int("tcp", 0, "远程回环 TCP 端口（Mac 单独确认）")
	asJSON := f.Bool("json", false, "JSON")
	pos, err := parseInterspersed(f, args[2:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return macUsageErr(err.Error())
	}
	op := args[1]
	if op != "list" && op != "enable" && op != "disable" {
		return macUsageErr("未知设备桥操作")
	}
	p := map[string]any{}
	if op == "list" {
		if len(pos) != 0 || *tcp != 0 {
			return macUsageErr("list 不接受设备名或 TCP 端口")
		}
	} else {
		if len(pos) != 1 {
			return macUsageErr("请指定 adb、hdc 或 usbmux")
		}
		p["name"] = pos[0]
		if op == "enable" {
			p["tcp"] = *tcp
		} else if *tcp != 0 {
			return macUsageErr("disable 不接受 --tcp")
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	var result json.RawMessage
	if err := control.Call(ctx, "device.bridge."+op, p, &result); err != nil {
		return err
	}
	if *asJSON || op == "list" {
		return json.NewEncoder(os.Stdout).Encode(result)
	}
	fmt.Println(string(result))
	return nil
}
