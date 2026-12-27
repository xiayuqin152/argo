// Package mac is the dev-machine side of Loom's Mac capabilities (docs/api.md
// v1.13 正式版): agents run `loomd mac …`, which reaches serve over the
// control socket; serve forwards each call to the Mac app, connected as the
// single "Mac host" over WebSocket /api/mac/host (through the v1.14 gateway's
// http stream). The Mac app enforces the capability switch, writes the audit
// log and picks the execution level; loomd checks the shape and size of
// every call and result, and pushes macActivity to pages on /api/mac/events.
// The wire protocol with the Mac app is in PROTOCOL.md.
package mac

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"loom/internal/channel"
	"loom/internal/control"
)

// MethodPrefix starts every control method of `loomd mac`: "mac.<op>".
const MethodPrefix = "mac."

// Limits.
const (
	MaxFile        = 32 << 20 // whole file through fs read/write
	MaxChunk       = 4 << 20  // one fs.read / fs.write call
	MaxScreenshot  = 8 << 20  // decoded PNG
	MaxClipboard   = 1 << 20  // clip.set text
	MaxText        = 64 << 10 // type / setvalue / key text
	maxHostMessage = 16 << 20 // largest base64 payload plus its envelope
	maxFindLimit   = 1000
	maxTreeDepth   = 50
	maxPath        = 4096
	DefaultTimeout = 30 * time.Second
	SlowTimeout    = 2 * time.Minute  // screenshots, fs
	ForegroundWait = 10 * time.Minute // the user may answer the takeover card later ("等我空闲")
	pingEvery      = 20 * time.Second
)

// argKind is the JSON type an argument must have.
type argKind int

const (
	kString argKind = iota
	kInt
	kBool
	kStrings
)

type arg struct {
	kind     argKind
	required bool
	min, max int64 // kInt bounds; kString max length in bytes (0 = maxPath)
}

// opSpec describes one op the host executes.
type opSpec struct {
	args       map[string]arg
	target     bool // ref | x,y target (click, press, …): needs ref or x+y
	needTarget bool
	path       []string // string args that must be Mac paths
	timeout    time.Duration
	summary    string
}

var (
	coordArgs = map[string]arg{
		"ref": {kind: kString, max: 64},
		"x":   {kind: kInt, min: -100000, max: 100000},
		"y":   {kind: kInt, min: -100000, max: 100000},
		"win": {kind: kString, max: 128},
		// Retained as an explicitly rejected CLI option; no foreground takeover.
		"allowForeground": {kind: kBool},
	}
	refPattern = regexp.MustCompile(`^e[0-9]{1,9}$`)
	runPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	appPattern = regexp.MustCompile(`^[^/:\x00-\x1f]{1,128}$`)
)

func with(base map[string]arg, extra map[string]arg) map[string]arg {
	out := map[string]arg{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// Ops are the host operations agents may call (control method "mac."+op).
var Ops = map[string]opSpec{
	"run":           {args: map[string]arg{"tool": {kind: kString, required: true, max: 4096}, "argv": {kind: kStrings, required: true}, "timeoutMs": {kind: kInt, min: 1, max: 3600000}}, summary: "执行 Mac 允许列表中的工具（逐次或本会话确认，流式输出）"},
	"device.status": {summary: "Mac 设备工具可用性与版本"},
	"status":        {summary: "Mac 能力开关、系统权限与各项状态"},
	"apps":          {summary: "正在运行的 App"},
	"windows":       {args: map[string]arg{"app": {kind: kString, max: 256}}, summary: "窗口列表（可按 App 过滤）"},
	"tree": {args: map[string]arg{
		"target":   {kind: kString, required: true, max: 256},
		"depth":    {kind: kInt, min: 1, max: maxTreeDepth},
		"maxNodes": {kind: kInt, min: 1, max: 1200},
	}, summary: "后台读取 App 或窗口的辅助功能树，默认最多 200 个节点；先拿 ref 再操作"},
	"screenshot": {args: map[string]arg{"target": {kind: kString, required: true, max: 256}, "maxSize": {kind: kInt, min: 256, max: 2560}}, timeout: SlowTimeout, summary: "截单个窗口（被遮挡也能截），默认长边最多 1280 像素；坐标请按 scale 换算成窗口内的点"},
	"click": {args: with(coordArgs, map[string]arg{
		"button": {kind: kString, max: 8},
		"count":  {kind: kInt, min: 1, max: 3},
	}), target: true, needTarget: true, summary: "点击 ref 或窗口内坐标 x,y"},
	"press":    {args: coordArgs, target: true, needTarget: true, summary: "对 ref 执行 AXPress"},
	"setvalue": {args: with(coordArgs, map[string]arg{"value": {kind: kString, required: true, max: MaxText}}), target: true, needTarget: true, summary: "设置 ref 的 AXValue"},
	"type":     {args: with(coordArgs, map[string]arg{"text": {kind: kString, required: true, max: MaxText}}), target: true, summary: "向后台目标的已有输入焦点输入文本；需要 ref 或 win，不会主动聚焦"},
	"key":      {args: with(coordArgs, map[string]arg{"keys": {kind: kString, required: true, max: 256}}), target: true, summary: "向后台目标的已有焦点投递按键组合；你在输入时暂停，不抢前台"},
	"open": {args: map[string]arg{
		"target": {kind: kString, required: true, max: maxPath},
		// Retained to return an explicit refusal for the foreground-only UI opener.
		"in": {kind: kString, max: 64},
	}, summary: "请求 Mac 默认 App 后台打开；已运行的 App 直接返回 pid，不重复打开。新启动或打开 URL/文件时，App 可能自己显示窗口"},
	"fs.ls":   {args: map[string]arg{"path": {kind: kString, required: true}}, path: []string{"path"}, timeout: SlowTimeout, summary: "列目录"},
	"fs.stat": {args: map[string]arg{"path": {kind: kString, required: true}}, path: []string{"path"}, timeout: SlowTimeout, summary: "文件信息"},
	"fs.read": {args: map[string]arg{
		"path":   {kind: kString, required: true},
		"offset": {kind: kInt, min: 0, max: MaxFile},
		"length": {kind: kInt, min: 1, max: MaxChunk},
	}, path: []string{"path"}, timeout: SlowTimeout, summary: "读文件的一段（base64），整文件上限 32 MiB"},
	"fs.write": {args: map[string]arg{
		"path":      {kind: kString, required: true},
		"data":      {kind: kString, max: (MaxChunk + 2) / 3 * 4},
		"offset":    {kind: kInt, min: 0, max: MaxFile},
		"total":     {kind: kInt, required: true, min: 0, max: MaxFile},
		"upload":    {kind: kString, required: true, max: 64},
		"overwrite": {kind: kBool},
	}, path: []string{"path"}, timeout: SlowTimeout, summary: "分段写文件（base64），最后一段到齐后原子替换，上限 32 MiB"},
	"fs.find": {args: map[string]arg{
		"path":       {kind: kString, required: true},
		"name":       {kind: kString, required: true, max: 256},
		"maxResults": {kind: kInt, min: 1, max: maxFindLimit},
		"maxDepth":   {kind: kInt, min: 1, max: 32},
	}, path: []string{"path"}, timeout: SlowTimeout, summary: "按文件名通配符查找"},
	"clip.get": {summary: "读 Mac 剪贴板文本"},
	"clip.set": {args: map[string]arg{"text": {kind: kString, required: true, max: MaxClipboard}}, summary: "写 Mac 剪贴板文本"},
}

// OpNames lists Ops sorted.
func OpNames() []string {
	names := make([]string, 0, len(Ops))
	for n := range Ops {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Reply is a host result as `loomd mac` returns it: the op's result plus
// how it was executed (effect, e.g. "L1") and any escalation the Mac app
// reported (e.g. "L3" when the user was asked to allow a foreground step).
type Reply struct {
	Result     json.RawMessage `json:"result"`
	Effect     string          `json:"effect,omitempty"`
	Escalation string          `json:"escalation,omitempty"`
	hostEpoch  uint64
}

// Caller identifies who ran `loomd mac` (for the Mac's audit log).
type Caller struct {
	Run      string `json:"run,omitempty"`
	Terminal string `json:"terminal,omitempty"`
}

func usage(format string, args ...any) error {
	return &control.Error{Msg: fmt.Sprintf(format, args...), Code: control.CodeUsage}
}

func failed(format string, args ...any) error {
	return &control.Error{Msg: fmt.Sprintf(format, args...), Code: control.CodeFailed}
}

func disconnected() error { return control.Disconnected("Mac 能力") }

// Options configure a Hub.
type Options struct {
	// Token returns serve's access token, which the host must present as
	// a Bearer header (a page's cookie is not enough to become the host).
	Token func() string
	// Channels returns this daemon's current channel state, sent before any
	// live host requests so an offline close cannot be undone on reconnect.
	Channels       func() []channel.Info
	RevokeChannels func(phoneOnly bool)
	ChannelStats   func([]channel.Stats)
	HostChanged    func(bool)
}

// Hub is the Mac host state of one serve.
type Hub struct {
	opts Options

	// cbMu guards the ordered per-Hub callback queue and on-demand worker that
	// serializes HostChanged, ChannelStats, and RevokeChannels off serveHost's
	// WebSocket read goroutine. Never nest cbMu and mu.
	cbMu          sync.Mutex
	cbQueue       []hostCallback
	cbRunning     bool
	cbClosed      bool
	cbDone        chan struct{}
	cbActiveEpoch atomic.Uint64

	mu        sync.Mutex
	host      *host
	lastHost  *host
	hostEpoch uint64
	subs      map[*sub]struct{}
	nextID   int64
	closed   bool
	// inflight is every Agent call that started and has not ended, by its
	// activity id: a page or host that connects meanwhile gets it first.
	inflight map[int64]inflightActivity
	actID    int64
	// phoneControl is the Mac-wide effective hold. Desired records takeovers by
	// browser-session owner; ByOwner is that owner's effective page presence.
	phoneControl        bool
	phoneControlDesired map[string]bool
	phoneControlByOwner map[string]bool
}

// New returns a hub.
func New(opts Options) *Hub {
	return &Hub{opts: opts, subs: map[*sub]struct{}{}, inflight: map[int64]inflightActivity{}}
}

// Register adds the HTTP routes (behind serve's auth guard).
func (h *Hub) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/mac/host", h.serveHost)
	mux.HandleFunc("GET /api/mac/events", h.serveEvents)
}

// RegisterControl adds "mac.<op>" for every op to the control socket.
func (h *Hub) RegisterControl(s *control.Server) {
	for _, op := range OpNames() {
		s.Handle(MethodPrefix+op, func(ctx context.Context, req control.Request) (any, error) {
			if req.Run != "" && !runPattern.MatchString(req.Run) {
				return nil, usage("LOOM_RUN_ID 不合法")
			}
			if req.Terminal != "" && !runPattern.MatchString(req.Terminal) {
				return nil, usage("LOOM_TERMINAL_ID 不合法")
			}
			return h.Do(ctx, Caller{Run: req.Run, Terminal: req.Terminal}, op, req.Params)
		})
	}
}

// Connected reports whether a Mac host is connected.
func (h *Hub) Connected() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.host != nil
}

// Close disconnects the host and the pages.
func (h *Hub) Close() {
	h.mu.Lock()
	h.closed = true
	hs := h.host
	h.host = nil
	subs := h.subs
	h.subs = map[*sub]struct{}{}
	h.mu.Unlock()
	if hs != nil {
		hs.conn.Close(websocket.StatusGoingAway, "argo stopping")
	}
	for s := range subs {
		s.stop()
	}
	h.closeCallbacks()
}

// Do validates and runs one op for caller.
func (h *Hub) Do(ctx context.Context, caller Caller, op string, raw json.RawMessage) (*Reply, error) {
	spec, ok := Ops[op]
	if !ok {
		return nil, usage("未知的 Mac 命令 %q", op)
	}
	args, err := CheckArgs(op, raw)
	if err != nil {
		return nil, err
	}
	if !h.Connected() {
		return nil, disconnected()
	}
	timeout := spec.timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	if fg, _ := args["allowForeground"].(bool); fg {
		timeout = ForegroundWait
	}
	if op == "run" {
		ms, ok := args["timeoutMs"].(int64)
		if !ok {
			ms = 600000
			args["timeoutMs"] = ms
		}
		timeout = time.Duration(ms)*time.Millisecond + 65*time.Second
	}
	target := activityTarget(args)
	// The Mac counts its own ops for the menu bar; this pair is for the pages.
	start := h.beginActivity(activity{Type: "macActivity", Run: caller.Run, Terminal: caller.Terminal, Op: op, Target: target}, false)
	rep, err := h.call(ctx, op, args, caller, timeout)
	done := start
	done.OK = err == nil
	if rep != nil {
		done.Effect, done.Escalation = rep.Effect, rep.Escalation
	}
	h.endActivity(done)
	if err != nil {
		return nil, err
	}
	if err := checkResult(op, args, rep.Result); err != nil {
		return nil, err
	}
	return rep, nil
}

// Request runs an internal op (channel.open / channel.close) on the host for
// the channel package; it is not reachable from the control socket.
func (h *Hub) Request(ctx context.Context, op string, args any) error {
	_, err := h.RequestResult(ctx, op, args)
	return err
}

func (h *Hub) RequestResult(ctx context.Context, op string, args any) (json.RawMessage, error) {
	res, _, err := h.RequestEpoch(ctx, op, args)
	return res, err
}

func (h *Hub) RequestEpoch(ctx context.Context, op string, args any) (json.RawMessage, uint64, error) {
	b, err := json.Marshal(args)
	if err != nil {
		return nil, 0, err
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, 0, err
	}
	caller := control.CallerFromContext(ctx)
	reply, err := h.call(ctx, op, m, Caller{Run: caller.Run, Terminal: caller.Terminal}, ForegroundWait)
	if err != nil {
		return nil, 0, err
	}
	return reply.Result, reply.hostEpoch, nil
}

func (h *Hub) CurrentHostEpoch() (uint64, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.host == nil {
		return h.hostEpoch, false
	}
	return h.host.epoch, true
}

func (h *Hub) ActiveCallbackEpoch() uint64 {
	return h.cbActiveEpoch.Load()
}

// CheckArgs decodes the params of op and checks every argument.
func CheckArgs(op string, raw json.RawMessage) (map[string]any, error) {
	spec := Ops[op]
	args := map[string]any{}
	if len(raw) > 0 && string(raw) != "null" {
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.UseNumber()
		if err := dec.Decode(&args); err != nil {
			return nil, usage("%s 的参数应为 JSON 对象", op)
		}
	}
	for k, v := range args {
		a, ok := spec.args[k]
		if !ok {
			return nil, usage("%s 不接受参数 %s", op, k)
		}
		switch a.kind {
		case kString:
			s, ok := v.(string)
			if !ok {
				return nil, usage("%s 的 %s 应为字符串", op, k)
			}
			limit := a.max
			if limit == 0 {
				limit = maxPath
			}
			if int64(len(s)) > limit {
				return nil, usage("%s 的 %s 超过 %d 字节", op, k, limit)
			}
			if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
				return nil, usage("%s 的 %s 含有非法字符", op, k)
			}
		case kInt:
			n, ok := v.(json.Number)
			if !ok {
				return nil, usage("%s 的 %s 应为整数", op, k)
			}
			i, err := n.Int64()
			if err != nil || i < a.min || i > a.max {
				return nil, usage("%s 的 %s 应为 %d 到 %d 的整数", op, k, a.min, a.max)
			}
			args[k] = i
		case kStrings:
			items, ok := v.([]any)
			if !ok || len(items) > 256 {
				return nil, usage("%s 的 %s 应为最多 256 项的字符串数组", op, k)
			}
			size := 0
			for _, item := range items {
				s, ok := item.(string)
				if !ok || !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
					return nil, usage("工具参数应为有效字符串")
				}
				size += len(s)
			}
			if size > MaxText {
				return nil, usage("工具参数总长超过 64 KiB")
			}
		case kBool:
			if _, ok := v.(bool); !ok {
				return nil, usage("%s 的 %s 应为 true 或 false", op, k)
			}
		}
	}
	for k, a := range spec.args {
		if _, ok := args[k]; a.required && !ok {
			return nil, usage("%s 缺少参数 %s", op, k)
		}
	}
	if foreground, _ := args["allowForeground"].(bool); foreground {
		return nil, usage("电脑操作只在后台执行，--allow-foreground 已停用；这一步请你在 Mac 上操作")
	}
	if op == "open" && args["in"] != nil {
		return nil, usage("mac open --in 会使用前台打开器，电脑操作不调用它；请在页面里点击「在 Mac 上打开」")
	}
	for _, k := range spec.path {
		if err := CheckPath(args[k].(string)); err != nil {
			return nil, err
		}
	}
	if spec.target {
		if err := checkTarget(op, spec, args); err != nil {
			return nil, err
		}
	}
	switch op {
	case "click":
		if b, ok := args["button"].(string); ok && b != "left" && b != "right" && b != "middle" {
			return nil, usage("click 的 button 只能是 left、right 或 middle")
		}
	case "open":
		if err := CheckOpenTarget(args["target"].(string)); err != nil {
			return nil, err
		}
	case "fs.read":
		off, _ := args["offset"].(int64)
		n, ok := args["length"].(int64)
		if !ok {
			n = MaxChunk
			args["length"] = n
		}
		if off+n > MaxFile {
			return nil, usage("fs read 只能读文件的前 %d MiB", MaxFile>>20)
		}
	case "fs.write":
		if err := checkWrite(args); err != nil {
			return nil, err
		}
	}
	return args, nil
}

func checkTarget(op string, spec opSpec, args map[string]any) error {
	ref, hasRef := args["ref"].(string)
	_, hasX := args["x"]
	_, hasY := args["y"]
	if hasX != hasY {
		return usage("%s 的坐标要同时给 x 和 y", op)
	}
	if hasRef && hasX {
		return usage("%s 只能给 ref 或 x,y 之一", op)
	}
	if hasRef {
		norm, ok := NormalizeRef(ref)
		if !ok {
			return usage("ref 应形如 e12：%q", ref)
		}
		args["ref"] = norm
	}
	if spec.needTarget && !hasRef && !hasX {
		return usage("%s 需要 ref 或 x,y", op)
	}
	if op == "press" || op == "setvalue" {
		if !hasRef {
			return usage("%s 只接受 ref（坐标请用 click）", op)
		}
	}
	return nil
}

func checkWrite(args map[string]any) error {
	data, _ := args["data"].(string)
	b, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return usage("fs write 的 data 不是合法的 base64")
	}
	if len(b) > MaxChunk {
		return usage("fs write 每段最多 %d MiB", MaxChunk>>20)
	}
	off, _ := args["offset"].(int64)
	total := args["total"].(int64)
	if off+int64(len(b)) > total {
		return usage("fs write 的分段超出 total")
	}
	if len(b) == 0 && off != total {
		return usage("fs write 的空分段只能是最后一段")
	}
	if up := args["upload"].(string); !runPattern.MatchString(up) {
		return usage("fs write 的 upload 不合法")
	}
	return nil
}

// NormalizeRef accepts @e3, e3 and ref=e3.
func NormalizeRef(s string) (string, bool) {
	s = strings.TrimPrefix(strings.TrimPrefix(s, "ref="), "@")
	return s, refPattern.MatchString(s)
}

// CheckPath allows absolute Mac paths and ~/… (the Mac app expands ~,
// resolves symlinks and applies the directory policy).
func CheckPath(p string) error {
	if p == "" || len(p) > maxPath || strings.ContainsRune(p, 0) {
		return usage("路径无效")
	}
	if !strings.HasPrefix(p, "/") && p != "~" && !strings.HasPrefix(p, "~/") {
		return usage("Mac 路径必须是绝对路径或 ~/ 开头：%q", p)
	}
	return nil
}

// CheckOpenTarget allows what `loomd mac open` may hand to NSWorkspace:
// http(s) URLs, Mac paths and App names. Other URL schemes are refused,
// since a custom scheme can make an App act without any further question.
func CheckOpenTarget(t string) error {
	if strings.HasPrefix(t, "/") || t == "~" || strings.HasPrefix(t, "~/") {
		return CheckPath(t)
	}
	if strings.Contains(t, ":") {
		u, err := url.Parse(t)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return usage("只能打开 http/https 地址、Mac 路径或 App 名称：%q", t)
		}
		return nil
	}
	if !appPattern.MatchString(t) {
		return usage("App 名称无效：%q", t)
	}
	return nil
}

// checkResult bounds what the host returns for ops with a payload.
func checkResult(op string, args map[string]any, raw json.RawMessage) error {
	switch op {
	case "screenshot":
		var r struct {
			PNG string `json:"png"`
		}
		if json.Unmarshal(raw, &r) != nil {
			return failed("Argo 客户端返回的截图无效")
		}
		b, err := base64.StdEncoding.DecodeString(r.PNG)
		if err != nil || len(b) < 8 || string(b[:8]) != "\x89PNG\r\n\x1a\n" {
			return failed("Argo 客户端返回的截图不是 PNG")
		}
		if len(b) > MaxScreenshot {
			return failed("截图超过 %d MiB", MaxScreenshot>>20)
		}
	case "fs.read":
		var r struct {
			Data string `json:"data"`
			Size *int64 `json:"size"`
		}
		if json.Unmarshal(raw, &r) != nil || r.Size == nil || *r.Size < 0 {
			return failed("Argo 客户端返回的文件内容无效")
		}
		b, err := base64.StdEncoding.DecodeString(r.Data)
		if err != nil {
			return failed("Argo 客户端返回的文件内容不是 base64")
		}
		if int64(len(b)) > args["length"].(int64) {
			return failed("Argo 客户端返回的内容超过请求的长度")
		}
		if *r.Size > MaxFile {
			return failed("文件 %d 字节，超过 %d MiB 上限", *r.Size, MaxFile>>20)
		}
	}
	return nil
}

func activityTarget(args map[string]any) string {
	for _, k := range []string{"tool", "target", "path", "ref", "win", "app"} {
		if s, ok := args[k].(string); ok && s != "" {
			return s
		}
	}
	if x, ok := args["x"].(int64); ok {
		return fmt.Sprintf("%d,%d", x, args["y"].(int64))
	}
	return ""
}

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// Timeout is the longest a call of op with args may wait for the host;
// the CLI uses it for its own deadline.
func Timeout(op string, allowForeground bool) time.Duration {
	if allowForeground {
		return ForegroundWait
	}
	if t := Ops[op].timeout; t > 0 {
		return t
	}
	return DefaultTimeout
}
