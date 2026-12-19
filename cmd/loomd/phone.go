package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"loom/internal/adbtools"
	"loom/internal/channel"
	"loom/internal/control"
	"loom/internal/devicetools"
	"loom/internal/fetch"
	"loom/internal/install"
	"loom/internal/mcpconfig"
	"loom/internal/paths"
	"loom/internal/phone"
	"loom/internal/server"
)

const phoneHelp = `argo phone — the Android phone plugged into the Mac, through adb

Usage:
  argo phone enable [--tcp]   open the adb channel (refused when the adb versions differ);
                               new terminals get ADB_SERVER_SOCKET, so plain adb works.
                               --tcp also listens on 127.0.0.1:15037 for tools that only
                               speak TCP (only your own uid's processes are let in; any of them can use the phone)
  argo phone disable          close it (and the port forwards)
  argo phone devices [--platform android|ios] [--json] adb devices -l, through the channel
  argo phone screenshot [--platform android|ios] [-s SERIAL] [-o FILE]  save a PNG on this dev machine
  argo phone logcat [-s SERIAL] [-- ARGS…]   stream until Ctrl-C
  argo phone install [-s SERIAL] [--timeout 10m] APK  no automatic retry
  argo phone doctor [--json]  compare this machine's adb with the Mac's adb server
  argo phone forward <phone port> [--serial S] [--tcp PORT] [--name N]
                               reach a port on the phone through the private channel socket alias
  argo phone mcp [--print-config]
                               stdio MCP server (phone_devices, phone_screenshot, phone_tap…);
                               开启自动注册后，Argo 启动 Claude/Codex 时按会话注册。--print-config 只打印手动注册参数。

  argo adb install [--zip FILE]
                               install the pinned platform-tools ` + adbtools.Version + ` (sha256 verified)
`

func adbSocket() (string, error) {
	dir, err := channel.DefaultDir()
	if err != nil {
		return "", err
	}
	return paths.EnsureSocketPath(filepath.Join(dir, channel.ADBName+".sock"))
}

// PhoneMain runs `loomd phone <args>`.
func PhoneMain(args []string) error {
	if len(args) == 0 {
		fmt.Print(phoneHelp)
		return usageError(errors.New("缺少子命令；运行 argo phone --help"))
	}
	if args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Print(phoneHelp)
		return nil
	}
	signalCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if args[0] == "screenshot" || args[0] == "logcat" || args[0] == "install" {
		return phoneOperation(signalCtx, args)
	}
	if args[0] == "mcp" {
		return phoneMCP(signalCtx, args[1:])
	}
	ctx, cancel := context.WithTimeout(signalCtx, 3*time.Minute)
	defer cancel()
	switch args[0] {
	case "enable":
		f := flag.NewFlagSet("argo phone enable", flag.ContinueOnError)
		tcp := f.Bool("tcp", false, "also listen on 127.0.0.1:15037")
		if err := parseCommand(f, args[1:]); err != nil {
			return err
		}
		if f.NArg() != 0 {
			return macUsageErr("用法：argo phone enable [--tcp]")
		}
		if f.NArg() != 0 {
			return macUsageErr("不接受额外位置参数")
		}
		var st channel.PhoneStatus
		if err := control.Call(ctx, "phone.enable", map[string]bool{"tcp": *tcp}, &st); err != nil {
			return err
		}
		fmt.Printf("手机通道已开启：%s → Mac %s（adb 版本 %d）\n", st.Channel.Socket, st.Channel.Target, st.Remote)
		if st.Local == 0 {
			fmt.Println("远程没有安装 adb：Agent 手机工具走内置协议，不受影响；在终端里直接运行 adb 才需要 argo adb install")
		}
		if st.Channel.TCP != 0 {
			fmt.Printf("另监听 127.0.0.1:%d\n", st.Channel.TCP)
		}
		fmt.Println("新开的终端会自动设置 ADB_SERVER_SOCKET；已开的终端里可执行：")
		if st.Channel.TCP != 0 {
			fmt.Printf("  export ADB_SERVER_SOCKET=tcp:127.0.0.1:%d ANDROID_ADB_SERVER_PORT=%d\n", st.Channel.TCP, st.Channel.TCP)
		} else {
			fmt.Printf("  export ADB_SERVER_SOCKET=localfilesystem:%s\n", st.Channel.Socket)
		}
		return nil
	case "disable":
		if len(args) != 1 {
			return macUsageErr("用法：argo phone disable")
		}
		if err := control.Call(ctx, "phone.disable", nil, nil); err != nil {
			return err
		}
		fmt.Println("手机通道已关闭")
		return nil
	case "devices":
		f := flag.NewFlagSet("argo phone devices", flag.ContinueOnError)
		asJSON := f.Bool("json", false, "print JSON")
		platform := f.String("platform", "android", "android or ios")
		if err := parseCommand(f, args[1:]); err != nil {
			return err
		}
		if f.NArg() != 0 {
			return macUsageErr("用法：argo phone devices [--platform android|ios] [--json]")
		}
		if f.NArg() != 0 {
			return macUsageErr("不接受额外位置参数")
		}
		if *platform != "android" && *platform != "ios" {
			return macUsageErr("platform 应为 android 或 ios")
		}
		var result map[string]any
		if err := control.Call(ctx, "phone.action", map[string]any{"op": "devices", "platform": *platform}, &result); err != nil {
			return err
		}
		if *asJSON {
			return json.NewEncoder(os.Stdout).Encode(result)
		}
		devices, _ := result["devices"].([]any)
		for _, value := range devices {
			d, _ := value.(map[string]any)
			version := d["android"]
			if *platform == "ios" {
				version = d["ios"]
			}
			fmt.Printf("%v\t%v\t%v\t%s %v\n", d["serial"], d["state"], d["model"], *platform, version)
			if err, _ := d["error"].(string); err != "" {
				fmt.Println(err)
			}
		}
		return nil
	case "doctor":
		f := flag.NewFlagSet("argo phone doctor", flag.ContinueOnError)
		asJSON := f.Bool("json", false, "print JSON")
		if err := parseCommand(f, args[1:]); err != nil {
			return err
		}
		if f.NArg() != 0 {
			return macUsageErr("用法：argo phone doctor [--json]")
		}
		if f.NArg() != 0 {
			return macUsageErr("不接受额外位置参数")
		}
		return phoneDoctor(ctx, *asJSON)
	case "forward":
		f := flag.NewFlagSet("argo phone forward", flag.ContinueOnError)
		var p channel.OpenParams
		f.StringVar(&p.Serial, "serial", os.Getenv("ANDROID_SERIAL"), "device serial (default: the only device)")
		f.StringVar(&p.Serial, "s", os.Getenv("ANDROID_SERIAL"), "device serial")
		f.IntVar(&p.TCP, "tcp", 0, "also listen on 127.0.0.1:PORT here")
		f.StringVar(&p.Name, "name", "", "channel name (default phone-<port>)")
		pos, err := parseInterspersed(f, args[1:])
		if err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return err
			}
			return macUsageErr(err.Error())
		}
		if len(pos) != 1 {
			return macUsageErr("用法：argo phone forward <手机端口>")
		}
		if p.Phone, err = strconv.Atoi(pos[0]); err != nil {
			return macUsageErr("手机端口应为数字：" + pos[0])
		}
		var info channel.Info
		if err := control.Call(ctx, "phone.forward", p, &info); err != nil {
			return err
		}
		return printChannel(info, false)
	}
	return macUsageErr(fmt.Sprintf("未知命令 argo phone %s（argo phone --help）", args[0]))
}

type doctorReport struct {
	ADB      string   `json:"adb"`
	Local    int      `json:"local,omitempty"`
	Channel  bool     `json:"channel"`
	Socket   string   `json:"socket"`
	Remote   int      `json:"remote,omitempty"`
	OK       bool     `json:"ok"`
	Notes    []string `json:"notes,omitempty"`
	Problems []string `json:"problems,omitempty"`
}

func phoneDoctor(ctx context.Context, asJSON bool) error {
	r := doctorReport{ADB: adbtools.Find()}
	socket, err := adbSocket()
	if err != nil {
		return err
	}
	r.Socket = socket
	if r.ADB == "" {
		r.Notes = append(r.Notes, "远程上没有 adb：Agent 手机工具走内置 adb 协议，不需要它；在终端里直接运行 adb 才需要 argo adb install")
	} else if v, err := adbtools.LocalVersion(); err != nil {
		r.Problems = append(r.Problems, err.Error())
	} else {
		r.Local = v
	}
	if _, err := os.Stat(socket); err != nil {
		r.Problems = append(r.Problems, "手机通道未开启：argo phone enable")
	} else {
		r.Channel = true
		if v, err := channel.ServerVersion(ctx, socket); err != nil {
			r.Problems = append(r.Problems, "Mac 上的 adb server 没有响应："+err.Error())
		} else {
			r.Remote = v
		}
	}
	if r.Local != 0 && r.Remote != 0 && r.Local != r.Remote {
		r.Problems = append(r.Problems, fmt.Sprintf("adb 版本不一致：远程 %d，Mac %d", r.Local, r.Remote))
	}
	r.OK = len(r.Problems) == 0
	if asJSON {
		if err := json.NewEncoder(os.Stdout).Encode(r); err != nil {
			return err
		}
	} else {
		fmt.Printf("远程 adb：%s（版本 %d）\n", orNone(r.ADB), r.Local)
		fmt.Printf("手机通道：%s（%v）\n", r.Socket, r.Channel)
		fmt.Printf("Mac adb server：版本 %d\n", r.Remote)
		for _, n := range r.Notes {
			fmt.Println("说明：", n)
		}
		for _, p := range r.Problems {
			fmt.Println("问题：", p)
		}
		if r.OK {
			fmt.Println("正常")
		}
	}
	if !r.OK {
		return &control.Error{Msg: "phone doctor 发现问题", Code: control.CodeFailed}
	}
	return nil
}

func orNone(s string) string {
	if s == "" {
		return "无"
	}
	return s
}

// phoneMCP runs `loomd phone mcp`: the phone operations as MCP tools on
// stdin/stdout, or with --print-config the session-scoped registration lines.
func phoneMCP(ctx context.Context, args []string) error {
	printConfig := false
	for _, a := range args {
		switch a {
		case "--print-config":
			printConfig = true
		default:
			return usageErr("用法：argo phone mcp [--print-config]")
		}
	}
	if printConfig {
		exe, err := paths.Executable()
		if err != nil {
			return err
		}
		exe = install.StablePath(exe)
		claude, err := mcpconfig.ClaudeJSON(map[string]map[string]any{
			phone.MCPServerName: mcpconfig.Server(exe, []string{"phone", "mcp"}, nil),
		})
		if err != nil {
			return err
		}
		fmt.Printf(phoneMCPConfig, claude, phone.MCPServerName, phone.CodexMCPTable(exe))
		return nil
	}
	dir, _ := os.Getwd()
	m := &phone.MCP{
		Call: func(ctx context.Context, req phone.Request) (json.RawMessage, error) {
			// Longer than the longest server op (install 10m) plus the Mac
			// authorization wait (2m), so the MCP side never gives up first.
			ctx, cancel := context.WithTimeout(ctx, 13*time.Minute)
			defer cancel()
			var out json.RawMessage
			err := control.Call(ctx, "phone.action", req, &out)
			return out, err
		},
		Version: server.Version, Dir: dir, Connected: toolConnected(phone.MCPServerName),
	}
	return m.Serve(ctx, os.Stdin, os.Stdout)
}

const phoneMCPConfig = `# 开启「设置 › 手机 › 为 Agent 自动注册手机工具」后，Argo 启动 Claude Code / Codex 时会为该会话注册这些工具。
# 其他启动方式可用下面的会话级参数；不会写入任何配置文件。
# Claude Code：claude --mcp-config '<下一行>' …
%s
# Codex：codex -c '<下一行>' …
mcp_servers.%s=%s
`

var adbCurrentPlatform = devicetools.CurrentPlatform

// AdbMain runs `loomd adb install [--zip FILE]`.
func AdbMain(args []string) error {
	if len(args) == 0 {
		fmt.Print(phoneHelp)
		return usageError(errors.New("缺少子命令；运行 argo adb install --help"))
	}
	if args[0] != "install" {
		fmt.Print(phoneHelp)
		return macUsageErr("用法：argo adb install [--zip FILE]")
	}
	f := flag.NewFlagSet("argo adb install", flag.ContinueOnError)
	zip := f.String("zip", "", "platform-tools_r"+adbtools.Version+" archive (offline install)")
	if err := parseCommand(f, args[1:]); err != nil {
		return err
	}
	if f.NArg() > 0 {
		return macUsageErr("用法：argo adb install [--zip FILE]")
	}
	if err := requireOperatorCLI("argo adb install", false, "安装本机 adb 工具属于 write-global，仅允许用户交互终端直接执行（或改用 argo-cli api POST /api/device-tools/update 提交用户审批）"); err != nil {
		return err
	}
	archive := *zip
	if archive == "" {
		art, err := adbtools.Spec().ArtifactFor(adbCurrentPlatform())
		if err != nil {
			return err
		}
		dir, err := adbtools.DataDir()
		if err != nil {
			return err
		}
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
		fmt.Fprintln(os.Stderr, "下载", art.URL)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		path, err := fetch.Download(ctx, fetch.File{URL: art.URL, SHA256: art.SHA256, Max: art.Size}, dir, nil)
		if err != nil {
			return err
		}
		defer os.Remove(path)
		archive = path
	}
	adb, err := adbtools.Install(archive)
	if err != nil {
		return err
	}
	fmt.Println("已安装", adb)
	return nil
}
