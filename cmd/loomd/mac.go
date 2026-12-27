package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"loom/internal/control"
	"loom/internal/mac"
	"loom/internal/server"
)

const macHelp = `argo mac — 通过 Argo 通道操作 Mac（需在 Mac 上开启「Mac 能力」）

用法：
  argo mac status | apps                       能力开关、系统权限、运行中的 App
  argo mac windows [--app NAME]                窗口列表
  argo mac tree <app|win> [--depth N] [--max-nodes N]
                                               后台读取辅助功能树，默认最多 200 个节点
  argo mac screenshot <win> [-o FILE] [--max-size N]
                                               单窗口 PNG，默认长边 1280 像素
  argo mac click <ref|x,y> [--win W] [--button left|right|middle] [--count N]
                                               后台点击；坐标点击必须给 --win
  argo mac press <ref>                         AXPress
  argo mac setvalue <ref> <value>              设置值并读回
  argo mac type [<ref|x,y>] <text> [--win W]    只用目标已有输入焦点
  argo mac key [<ref|x,y>] <keys> [--win W]     后台按键，如 cmd+s、Enter
  argo mac open <url|app|path>                 已运行的 App 不重复打开；App 自己可能显示窗口
  argo mac fs ls|stat <path>                   Mac 路径：绝对路径或 ~/…
  argo mac fs read <path> [-o FILE]            最多 32 MiB，默认输出到 stdout
  argo mac fs write <path> [--from FILE] [--overwrite]
  argo mac fs find <path> <pattern> [--limit N] [--max-depth N]
  argo mac clip get | clip set [text]          显式读取/写入 Mac 剪贴板
  argo mac run [--timeout 10m] TOOL [ARGS…]     运行允许的 Mac 工具
  argo mac mcp                                stdio MCP

  电脑操作只在后台执行；你在输入或使用目标 App 时会暂停。
  --allow-foreground 已停用；后台做不了的步骤请你操作。
  截图坐标先除以返回的 scale，再作为窗口内的点传给 click --win。
  --json 输出完整结果；execution/feedback 标明投递方式及是否已读回。
  退出码 3：Mac 未连接、能力关闭或后台接口不可用。
`

// macCall runs one op through serve.
func macCall(ctx context.Context, op string, args map[string]any) (*mac.Reply, error) {
	fg, _ := args["allowForeground"].(bool)
	ctx, cancel := context.WithTimeout(ctx, mac.Timeout(op, fg)+30*time.Second)
	defer cancel()
	var rep mac.Reply
	if err := control.Call(ctx, mac.MethodPrefix+op, args, &rep); err != nil {
		return nil, err
	}
	return &rep, nil
}

// parseInterspersed parses flags anywhere among the positional arguments
// (agents write `click e3 --allow-foreground`); after "--" all are positional.
func parseInterspersed(f *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := parseCommand(f, args); err != nil {
			return nil, err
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

var coordPattern = regexp.MustCompile(`^(-?[0-9]{1,6}),(-?[0-9]{1,6})$`)

// target puts a <ref|x,y> argument into args.
func target(args map[string]any, s string) error {
	if m := coordPattern.FindStringSubmatch(s); m != nil {
		x, _ := strconv.Atoi(m[1])
		y, _ := strconv.Atoi(m[2])
		args["x"], args["y"] = x, y
		return nil
	}
	ref, ok := mac.NormalizeRef(s)
	if !ok {
		return &control.Error{Msg: fmt.Sprintf("目标应为 ref（e12、@e12）或坐标 x,y：%q", s), Code: control.CodeUsage}
	}
	args["ref"] = ref
	return nil
}

func macUsageErr(msg string) error { return &control.Error{Msg: msg, Code: control.CodeUsage} }

// MacMain runs `loomd mac <args>`.
func MacMain(args []string) error {
	if len(args) == 0 {
		fmt.Print(macHelp)
		return usageError(errors.New("缺少子命令；运行 argo mac --help"))
	}
	if args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Print(macHelp)
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if args[0] == "run" {
		return macRunMain(ctx, args[1:])
	}
	cmd := args[0]
	if cmd == "mcp" {
		m := &mac.MCP{Call: macCall, Version: server.Version}
		return m.Serve(ctx, os.Stdin, os.Stdout)
	}
	if cmd == "fs" || cmd == "clip" {
		if len(args) < 2 {
			return macUsageErr("用法：argo mac " + cmd + " <子命令>（argo mac --help）")
		}
		if args[1] == "-h" || args[1] == "--help" || args[1] == "help" {
			fmt.Print(macHelp)
			return nil
		}
		cmd, args = cmd+"."+args[1], args[1:]
	}
	f := flag.NewFlagSet("argo mac "+cmd, flag.ContinueOnError)
	asJSON := f.Bool("json", false, "print the full reply as JSON")
	op := cmd
	call := map[string]any{}
	var (
		app, win, button, out, from                      string
		in                                               string
		depth, count, limit, maxDepth, maxNodes, maxSize int
		allowForeground, overwrite                       bool
	)
	operating := false
	switch cmd {
	case "windows":
		f.StringVar(&app, "app", "", "only this App")
	case "tree":
		f.IntVar(&depth, "depth", 0, "最大深度")
		f.IntVar(&maxNodes, "max-nodes", 0, "最多节点数，默认 200，上限 1200")
	case "screenshot":
		f.StringVar(&out, "o", "", "PNG 输出文件")
		f.IntVar(&maxSize, "max-size", 0, "截图长边像素，默认 1280，范围 256–2560")
	case "click", "press", "setvalue", "type", "key":
		operating = true
		f.StringVar(&win, "win", "", "window the ref or x,y belongs to")
		f.BoolVar(&allowForeground, "allow-foreground", false, "已停用；电脑操作只在后台执行")
		if cmd == "click" {
			f.StringVar(&button, "button", "", "left, right or middle")
			f.IntVar(&count, "count", 0, "clicks (2 = double click)")
		}
	case "fs.read":
		f.StringVar(&out, "o", "", "output file (default stdout)")
	case "fs.write":
		f.StringVar(&from, "from", "", "input file (default stdin)")
		f.BoolVar(&overwrite, "overwrite", false, "replace an existing file")
	case "fs.find":
		f.IntVar(&limit, "limit", 0, "maximum results")
		f.IntVar(&maxDepth, "max-depth", 0, "maximum directory depth")
	case "status", "apps", "open", "fs.ls", "fs.stat", "clip.get", "clip.set":
		if cmd == "open" {
			f.StringVar(&in, "in", "", "已停用；指定 App 打开请在页面里操作")
		}
	default:
		return macUsageErr(fmt.Sprintf("未知命令 argo mac %s（argo mac --help）", strings.ReplaceAll(cmd, ".", " ")))
	}
	pos, err := parseInterspersed(f, args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return macUsageErr(err.Error())
	}
	want := func(n ...int) error {
		for _, k := range n {
			if len(pos) == k {
				return nil
			}
		}
		return macUsageErr(fmt.Sprintf("argo mac %s 的参数个数不对（argo mac --help）", strings.ReplaceAll(cmd, ".", " ")))
	}
	set := func(k string, v any, ok bool) {
		if ok {
			call[k] = v
		}
	}
	switch cmd {
	case "status", "apps", "clip.get":
		err = want(0)
	case "windows":
		err = want(0)
		set("app", app, app != "")
	case "tree", "screenshot", "open":
		err = want(1)
		if err == nil {
			call["target"] = pos[0]
		}
		set("in", in, in != "")
		set("depth", depth, depth != 0)
		set("maxNodes", maxNodes, maxNodes != 0)
		set("maxSize", maxSize, maxSize != 0)
	case "click", "press":
		if err = want(1); err == nil {
			err = target(call, pos[0])
		}
		set("button", button, button != "")
		set("count", count, count != 0)
	case "setvalue":
		if err = want(2); err == nil {
			if err = target(call, pos[0]); err == nil {
				call["value"] = pos[1]
			}
		}
	case "type", "key":
		key := map[string]string{"type": "text", "key": "keys"}[cmd]
		if err = want(1, 2); err == nil {
			if len(pos) == 2 {
				err = target(call, pos[0])
			}
			call[key] = pos[len(pos)-1]
		}
	case "fs.ls", "fs.stat", "fs.read", "fs.write":
		if err = want(1); err == nil {
			call["path"] = pos[0]
		}
	case "fs.find":
		if err = want(2); err == nil {
			// The CLI keeps `pattern`/`--limit`; the Mac host calls them
			// name/maxResults. Sending the old names makes the host fall back
			// to name "*"/maxResults 200 and ignore the user's filter.
			call["path"], call["name"] = pos[0], pos[1]
		}
		set("maxResults", limit, limit != 0)
		set("maxDepth", maxDepth, maxDepth != 0)
	case "clip.set":
		if err = want(0, 1); err == nil {
			if len(pos) == 1 {
				call["text"] = pos[0]
			} else {
				b, rerr := io.ReadAll(io.LimitReader(os.Stdin, mac.MaxClipboard+1))
				if rerr != nil {
					return rerr
				}
				call["text"] = string(b)
			}
		}
	}
	if err != nil {
		return err
	}
	if operating {
		set("win", win, win != "")
		set("allowForeground", true, allowForeground)
	}

	var rep *mac.Reply
	fsPath, _ := call["path"].(string)
	switch op {
	case "fs.read":
		data, err := mac.ReadFile(ctx, macCall, fsPath)
		if err != nil {
			return enrichMacFSError(op, fsPath, err)
		}
		if out == "" {
			_, err = os.Stdout.Write(data)
			return err
		}
		if err := os.WriteFile(out, data, 0600); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "已写入 %s（%d 字节）\n", out, len(data))
		return nil
	case "fs.write":
		var src io.Reader = os.Stdin
		if from != "" && from != "-" {
			file, err := os.Open(from)
			if err != nil {
				return err
			}
			defer file.Close()
			src = file
		}
		data, err := io.ReadAll(io.LimitReader(src, mac.MaxFile+1))
		if err != nil {
			return err
		}
		if len(data) > mac.MaxFile {
			return macUsageErr(fmt.Sprintf("最多写 %d MiB", mac.MaxFile>>20))
		}
		if rep, err = mac.WriteFile(ctx, macCall, fsPath, data, overwrite); err != nil {
			return enrichMacFSError(op, fsPath, err)
		}
	default:
		if rep, err = macCall(ctx, op, call); err != nil {
			return enrichMacFSError(op, fsPath, err)
		}
	}
	return printReply(op, rep, *asJSON, out)
}

func appendControlErrorHint(err error, hint string) error {
	if err == nil || hint == "" || strings.Contains(err.Error(), hint) {
		return err
	}
	var ce *control.Error
	if errors.As(err, &ce) && ce != nil {
		cp := *ce
		cp.Msg = cp.Msg + hint
		return &cp
	}
	return fmt.Errorf("%w%s", err, hint)
}

func enrichMacFSError(op, rawPath string, err error) error {
	return enrichMacFSErrorForOS(runtime.GOOS, localHomeDirs(), op, rawPath, err)
}

func localHomeDirs() []string {
	var out []string
	add := func(p string) {
		p = filepath.Clean(strings.TrimSpace(p))
		if p == "" || p == "/" || strings.HasPrefix(p, "/Users/") || p == "/Users" {
			return
		}
		for _, existing := range out {
			if existing == p {
				return
			}
		}
		out = append(out, p)
	}
	if h, err := os.UserHomeDir(); err == nil {
		add(h)
		if real, rerr := filepath.EvalSymlinks(h); rerr == nil {
			add(real)
		}
	}
	return out
}

func enrichMacFSErrorForOS(goos string, localHomes []string, op, rawPath string, err error) error {
	if err == nil || goos == "darwin" || !strings.HasPrefix(op, "fs.") || rawPath == "" {
		return err
	}
	msg := err.Error()
	if !strings.Contains(msg, "不存在") || strings.Contains(msg, "展开为") {
		return err
	}
	clean := filepath.Clean(rawPath)
	if strings.HasPrefix(clean, "/Users/") || clean == "/Users" {
		return err
	}
	matchedLocalHome := strings.HasPrefix(clean, "/home/") || strings.HasPrefix(clean, "/root/") || clean == "/root"
	if !matchedLocalHome {
		for _, h := range localHomes {
			if clean == h || strings.HasPrefix(clean, h+"/") {
				matchedLocalHome = true
				break
			}
		}
	}
	if !matchedLocalHome {
		return err
	}
	return appendControlErrorHint(err, "（提示：未加引号的 ~ 已被当前主机 shell 展开为本地路径；访问 Mac 主目录请传 '~/...' 或 /Users/...）")
}

func printReply(op string, rep *mac.Reply, asJSON bool, out string) error {
	if op == "screenshot" {
		var r struct {
			PNG string `json:"png"`
		}
		if err := json.Unmarshal(rep.Result, &r); err != nil {
			return err
		}
		b, err := base64.StdEncoding.DecodeString(r.PNG)
		if err != nil {
			return err
		}
		if out == "" {
			f, err := os.CreateTemp("", "loom-mac-*.png")
			if err != nil {
				return err
			}
			out = f.Name()
			_, err = f.Write(b)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
		} else if err := os.WriteFile(out, b, 0600); err != nil {
			return err
		}
		if asJSON {
			var meta map[string]any
			if err := json.Unmarshal(rep.Result, &meta); err != nil {
				return err
			}
			delete(meta, "png")
			meta["file"], meta["bytes"], meta["effect"], meta["escalation"] = out, len(b), rep.Effect, rep.Escalation
			return json.NewEncoder(os.Stdout).Encode(meta)
		}
		fmt.Println(out)
		return nil
	}
	if asJSON {
		return json.NewEncoder(os.Stdout).Encode(rep)
	}
	if rep.Escalation != "" {
		fmt.Fprintf(os.Stderr, "执行方式 %s，升级 %s\n", rep.Effect, rep.Escalation)
	}
	// tree carries useful metadata (nodes/truncated/window/note), but its
	// primary output is still the compact text. Keep --json lossless; default
	// output prints only the tree field.
	if op == "tree" {
		var fields map[string]json.RawMessage
		if json.Unmarshal(rep.Result, &fields) == nil {
			if raw, ok := fields["tree"]; ok {
				var tree string
				if json.Unmarshal(raw, &tree) == nil {
					fmt.Println(strings.TrimRight(tree, "\n"))
					return nil
				}
			}
		}
	}
	// Results that are one text (clip get) print as that text.
	var one map[string]json.RawMessage
	if json.Unmarshal(rep.Result, &one) == nil && len(one) == 1 {
		for _, k := range []string{"tree", "text"} {
			var s string
			if raw, ok := one[k]; ok && json.Unmarshal(raw, &s) == nil {
				fmt.Println(strings.TrimRight(s, "\n"))
				return nil
			}
		}
	}
	if len(one) == 0 && string(rep.Result) == "{}" {
		return nil
	}
	b, err := json.MarshalIndent(rep.Result, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	return nil
}
