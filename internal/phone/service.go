package phone

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"loom/internal/channel"
	"loom/internal/control"
	iosdevice "loom/internal/ios"
)

// Service runs phone tool calls on behalf of an Agent. Every call goes
// through serve's control socket, so the channel authorization, the Mac
// capability switch and the Mac app's audit stay the only trust boundary.
type Service struct {
	Channels *channel.Manager
	// Activity publishes the start of the same macActivity the Mac ops use,
	// so pages (and the Mac menu bar) show that an Agent is operating the
	// phone; the returned func publishes its end.
	Activity func(caller control.Caller, a Activity) (end func(ok bool))
	// Control publishes a page/session owner and whether it holds at least one
	// phone control session. Empty owner is a non-cookie API client.
	Control func(owner string, active bool)
	// OnWaitingChange wakes the existing Agent attention poll when a managed
	// Agent starts or stops waiting for a phone hand-back.
	OnWaitingChange func()
	// screenshots bounds concurrent capture+resize calls: each holds a
	// decoded device image, so an unbounded number would multiply memory.
	screenshots chan struct{}
	shotOnce    sync.Once
	// opening shares one channel open between concurrent callers.
	opening    socketFlight
	iosOpening socketFlight
	// StateDir is loomd's state directory; the takeovers are kept under it
	// (FT157-02). Empty keeps them in memory only.
	StateDir string
	// takes are the user's takeovers by device serial (takeover.go), loaded
	// from StateDir on startup (LoadTakeovers) or first use.
	// Lock order: controlMu -> takeMu, saveMu -> takeMu (never nested with each
	// other); takeMu guards pure in-memory state only.
	controlMu   sync.Mutex
	controlOn   map[string]bool
	saveMu      sync.Mutex
	takesLoaded atomic.Bool
	takeMu      sync.Mutex
	takes       map[string]*takeover
	waitSeq     uint64
	// now and after are the takeover clock and timer; nil is the real one.
	now       func() time.Time
	after     func(time.Duration, func()) *time.Timer
	afterHard func(time.Duration, func()) *time.Timer
}

// Request is one phone tool call. Coordinates are pointers because 0 is a
// valid position and a missing argument must be reported.
type Request struct {
	Op       string `json:"op"`
	Platform string `json:"platform,omitempty"`
	Original bool   `json:"original,omitempty"`
	Serial   string `json:"serial,omitempty"`
	X        *int   `json:"x,omitempty"`
	Y        *int   `json:"y,omitempty"`
	X1       *int   `json:"x1,omitempty"`
	Y1       *int   `json:"y1,omitempty"`
	X2       *int   `json:"x2,omitempty"`
	Y2       *int   `json:"y2,omitempty"`
	Duration int    `json:"duration,omitempty"`
	Text     string `json:"text,omitempty"`
	Key      string `json:"key,omitempty"`
	Command  string `json:"command,omitempty"`
	Path     string `json:"path,omitempty"`
	Lines    int    `json:"lines,omitempty"`
	Max      int    `json:"max,omitempty"`
}

type androidDeviceView struct {
	channel.Device
	Takeover TakeoverStatus `json:"takeover"`
}

type iosDeviceView struct {
	iosdevice.Device
	Takeover TakeoverStatus `json:"takeover"`
}

// Register adds settings and device input routes to serve's HTTP mux.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/phone/settings", s.getSettings)
	mux.HandleFunc("PUT /api/phone/settings", s.putSettings)
	mux.HandleFunc("POST /api/phone/devices", s.handleDevices)
	mux.HandleFunc("POST /api/phone/action", s.handleAction)
	mux.HandleFunc("POST /api/phone/takeover", s.handleTakeover)
	mux.HandleFunc("POST /api/phone/disable", s.handleDisable)
}

// RegisterControl adds phone.action, one control method for every tool, so
// the CLI/MCP process never touches the phone socket directly.
func (s *Service) RegisterControl(c *control.Server) {
	c.Handle("phone.action", func(ctx context.Context, req control.Request) (any, error) {
		var p Request
		if len(req.Params) > 0 && string(req.Params) != "null" {
			if err := json.Unmarshal(req.Params, &p); err != nil {
				return nil, usage("参数不是合法的 JSON")
			}
		}
		if p.Op == "" {
			return nil, usage("缺少 op")
		}
		caller := control.CallerFromContext(ctx)
		target := p.Serial
		if target == "" {
			target = "手机"
		}
		a := Activity{Op: "phone." + p.Op, Target: target, Serial: p.Serial,
			Run: caller.Run, Terminal: caller.Terminal,
			X: p.X, Y: p.Y, X1: p.X1, Y1: p.Y1, X2: p.X2, Y2: p.Y2}
		end := s.activity(caller, a)
		v, err := s.agentDo(ctx, p)
		end(err == nil)
		return v, err
	})
}

func (s *Service) activity(caller control.Caller, a Activity) (end func(ok bool)) {
	var macEnd func(bool)
	if s.Activity != nil {
		macEnd = s.Activity(caller, a)
	}
	return func(ok bool) {
		if macEnd != nil {
			macEnd(ok)
		}
	}
}

// socket returns the adb channel's socket. A channel that is not ready is
// (re)opened, and concurrent callers share that one open: the Mac asks the
// user once, not once per pane or Agent call. Every caller still waits under
// its own context.
func (s *Service) socket(ctx context.Context) (string, error) {
	if s.Channels == nil {
		return "", disconnected("手机通道")
	}
	if socket, ok := s.readySocket(); ok {
		return socket, nil
	}
	start := time.Now()
	socket, err := s.opening.do(ctx, s.openSocket)
	if err != nil && err == ctx.Err() && errors.Is(err, context.DeadlineExceeded) {
		// The caller's own deadline ran out while the Mac did not answer (a pane's
		// input has two minutes, the device list thirty seconds): say so instead of
		// the bare "context deadline exceeded".
		return "", macConnectTimeoutError(time.Since(start))
	}
	return socket, err
}

func (s *Service) readySocket() (string, bool) {
	info, ok := s.Channels.Get(channel.ADBName)
	if ok && info.State == "ready" && info.Error == "" && info.Socket != "" {
		return info.Socket, true
	}
	return "", false
}

func (s *Service) openSocket(ctx context.Context) (string, error) {
	if socket, ok := s.readySocket(); ok {
		return socket, nil
	}
	if info, ok := s.Channels.Get(channel.ADBName); ok {
		// Reopen the existing spec, not a fresh TCP-less one: a channel opened
		// by `loomd phone enable --tcp` must keep that listener, and the Agent
		// must never be told to run `loomd channel close adb`.
		if _, err := s.Channels.Open(ctx, info.Spec); err != nil {
			return "", explain(err)
		}
		if socket, ok := s.readySocket(); ok {
			return socket, nil
		}
		return "", disconnected("手机通道")
	}
	st, err := s.Channels.EnablePhoneForTools(ctx)
	if err != nil {
		return "", explain(err)
	}
	return st.Channel.Socket, nil
}

// socketFlight runs one channel open at a time for all callers. The open runs
// under a context of its own (it keeps the first caller's values, such as the
// Agent run the Mac card names, but not its cancellation) and is cancelled only
// when every caller has given up, so a pane that closes while the Mac card is
// up cannot fail the other panes waiting for the same card.
type socketFlight struct {
	mu   sync.Mutex
	call *socketCall
}

type socketCall struct {
	done   chan struct{}
	cancel context.CancelFunc
	refs   int
	socket string
	err    error
}

func (f *socketFlight) do(ctx context.Context, open func(context.Context) (string, error)) (string, error) {
	f.mu.Lock()
	call := f.call
	if call == nil {
		callCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		call = &socketCall{done: make(chan struct{}), cancel: cancel}
		f.call = call
		go func() {
			call.socket, call.err = open(callCtx)
			f.mu.Lock()
			if f.call == call {
				f.call = nil
			}
			f.mu.Unlock()
			cancel()
			close(call.done)
		}()
	}
	call.refs++
	f.mu.Unlock()
	select {
	case <-call.done:
		return call.socket, call.err
	case <-ctx.Done():
		f.mu.Lock()
		call.refs--
		if call.refs == 0 {
			if f.call == call {
				f.call = nil // a caller arriving now starts a fresh open
			}
			call.cancel()
		}
		f.mu.Unlock()
		return "", ctx.Err()
	}
}

func (s *Service) do(ctx context.Context, p Request) (any, error) {
	// Validate everything that does not need the device before opening the
	// channel: a bad argument must not pop a Mac authorization card.
	if err := validate(p); err != nil {
		return nil, err
	}
	if p.Platform == "ios" {
		return s.runIOS(ctx, p)
	}
	socket, err := s.socket(ctx)
	if err != nil {
		return nil, err
	}
	return s.run(ctx, socket, p)
}

// run is one validated operation on the ready channel at socket.
func (s *Service) run(ctx context.Context, socket string, p Request) (any, error) {
	// The channel may wait for a Mac authorization card; the operation that
	// follows must still end. Install is longer because it pushes the APK.
	timeout := 60 * time.Second
	switch p.Op {
	case "devices":
		timeout = 30 * time.Second
	case "screenshot":
		timeout = 2 * time.Minute
	case "install":
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	switch p.Op {
	case "devices":
		list, err := channel.Devices(ctx, socket)
		if err != nil {
			return nil, opError(err, timeout)
		}
		if len(list) == 0 {
			return nil, unavailable(channel.NoDeviceText)
		}
		unauthorized := 0
		for _, d := range list {
			if d.State == "unauthorized" {
				unauthorized++
			}
		}
		if unauthorized == len(list) {
			return nil, unavailable("手机未授权：在手机上点「允许 USB 调试」，再重试")
		}
		serials := make([]string, len(list))
		for i, d := range list {
			serials[i] = d.Serial
		}
		takeovers := s.deviceTakeovers(serials)
		devices := make([]androidDeviceView, len(list))
		for i, d := range list {
			devices[i] = androidDeviceView{Device: d, Takeover: takeovers[d.Serial]}
		}
		return map[string]any{"devices": devices}, nil
	case "screenshot":
		release, err := s.screenshotSlot(ctx)
		if err != nil {
			return nil, opError(err, timeout)
		}
		defer release()
		b, img, w, h, err := channel.ScreenshotPNG(ctx, socket, p.Serial)
		if err != nil {
			return nil, opError(err, timeout)
		}
		if p.Original {
			return map[string]any{"image": base64.StdEncoding.EncodeToString(b), "format": "png", "deviceWidth": w, "deviceHeight": h, "width": w, "height": h, "scale": 1, "platform": "android"}, nil
		}
		fit, err := fitScreenshot(b, img)
		if err != nil {
			return nil, opError(err, timeout)
		}
		return map[string]any{
			"image": base64.StdEncoding.EncodeToString(fit.Data), "format": fit.Format,
			"deviceWidth": w, "deviceHeight": h, "width": fit.Width, "height": fit.Height, "scale": fit.Scale,
		}, nil
	case "ui_tree":
		tree, err := channel.DumpUITree(ctx, socket, p.Serial, p.Max)
		if err != nil {
			return nil, opError(err, timeout)
		}
		return map[string]any{"tree": tree}, nil
	case "tap":
		if p.X == nil || p.Y == nil {
			return nil, usage("phone_tap 需要 x 和 y")
		}
		out, err := channel.Run(ctx, socket, p.Serial, fmt.Sprintf("input tap %d %d", *p.X, *p.Y))
		return action(out, err, timeout)
	case "swipe":
		if p.X1 == nil || p.Y1 == nil || p.X2 == nil || p.Y2 == nil {
			return nil, usage("phone_swipe 需要 x1、y1、x2、y2")
		}
		if p.Duration < 0 || p.Duration > 60000 {
			return nil, usage("phone_swipe 的 duration 应在 0–60000 毫秒")
		}
		cmd := fmt.Sprintf("input swipe %d %d %d %d", *p.X1, *p.Y1, *p.X2, *p.Y2)
		if p.Duration > 0 {
			cmd += " " + strconv.Itoa(p.Duration)
		}
		out, err := channel.Run(ctx, socket, p.Serial, cmd)
		return action(out, err, timeout)
	case "text":
		if p.Text == "" {
			return nil, usage("phone_text 需要 text")
		}
		if !isASCII(p.Text) {
			return nil, usage("Android 的 input text 只支持 ASCII；中文等非 ASCII 文本请先用 phone_shell 安装并使用 ADBKeyboard 等输入法，或改用 phone_shell 的 input text（需要设备支持）")
		}
		textService, err := inputTextService(p.Text)
		if err != nil {
			return nil, err
		}
		out, err := channel.Run(ctx, socket, p.Serial, textService)
		return action(out, err, timeout)
	case "key":
		key, err := normalizeKey(p.Key)
		if err != nil {
			return nil, err
		}
		out, err := channel.Run(ctx, socket, p.Serial, "input keyevent "+key)
		return action(out, err, timeout)
	case "shell":
		if strings.TrimSpace(p.Command) == "" {
			return nil, usage("phone_shell 需要 command")
		}
		if len(p.Command) > 8192 {
			return nil, usage("phone_shell 的命令过长（上限 8192 字节）")
		}
		out, err := channel.Run(ctx, socket, p.Serial, p.Command)
		if err != nil {
			return nil, opError(err, timeout)
		}
		if out.Failed() {
			return nil, shellFailure(out)
		}
		return shellResult(out), nil
	case "install":
		out, err := channel.InstallAPK(ctx, socket, p.Serial, p.Path)
		if err != nil {
			return nil, opError(err, timeout)
		}
		return map[string]any{"output": out}, nil
	case "logcat":
		lines := p.Lines
		if lines == 0 {
			lines = 200
		}
		if lines < 1 || lines > 2000 {
			return nil, usage("phone_logcat 的 lines 应在 1–2000")
		}
		out, err := channel.Run(ctx, socket, p.Serial, fmt.Sprintf("logcat -d -t %d", lines))
		if err == nil {
			err = out.Err("logcat 失败")
		}
		if err != nil {
			return nil, opError(err, timeout)
		}
		return map[string]any{"output": out.Stdout}, nil
	}
	return nil, usage("未知的手机操作 %q", p.Op)
}

// MacADBInstall is the one command that gives the Mac the adb server the
// phone channel needs (PM-08); the pane offers to copy it.
const MacADBInstall = "brew install android-platform-tools"

// inputHint is the next step for an input that did not work (PM-08). It is
// fixed by the operation, never read from the device text: some Chinese ROMs
// refuse injected input until a second developer switch is on.
const inputHint = "部分国产 ROM（小米、OPPO、vivo 等）还要在「开发者选项」里打开「USB 调试（安全设置）」才允许点按和输入"

// action is the result of tap/swipe/text/key. With shell v2 a non-zero exit of
// `input` is the failure. `input` prints nothing when it works, so on any phone
// output with an exit code of 0 still comes back with the hint: some ROMs print
// the refusal and exit 0. A phone without shell v2 has no exit code at all; the
// result says so.
func action(out channel.Output, err error, timeout time.Duration) (any, error) {
	if err == nil {
		err = out.Err("手机命令失败")
	}
	if err != nil {
		e := opError(err, timeout)
		// Only the phone's own refusal; a closed channel or a Mac switch
		// has its own next step.
		var de *channel.DeviceOutputError
		var ce *control.Error
		if errors.As(err, &de) && errors.As(e, &ce) && !strings.Contains(ce.Msg, inputHint) {
			ce.Msg += "。" + inputHint
		}
		return nil, e
	}
	res := shellResult(out)
	res["ok"] = true
	if strings.TrimSpace(out.Stdout+out.Stderr) != "" {
		res["hint"] = "手机返回了输出，这次输入可能没有生效：" + inputHint
	}
	return res, nil
}

// shellResult is a phone_shell command that exited 0 (or whose exit code the
// phone cannot report).
func shellResult(out channel.Output) map[string]any {
	res := map[string]any{"output": out.Stdout, "exitKnown": out.ExitKnown}
	if out.ExitKnown {
		res["exit"] = out.Exit
	}
	if out.Stderr != "" {
		res["stderr"] = out.Stderr
	}
	return res
}

// shellFailure is a phone_shell command that exited non-zero: the exit code,
// then what the command wrote to stderr and stdout.
func shellFailure(out channel.Output) error {
	var b strings.Builder
	fmt.Fprintf(&b, "手机命令失败，退出码 %d", out.Exit)
	for _, part := range []struct{ name, text string }{{"stderr", out.Stderr}, {"stdout", out.Stdout}} {
		if strings.TrimSpace(part.text) != "" {
			fmt.Fprintf(&b, "\n\n%s：\n%s", part.name, strings.ToValidUTF8(part.text, "?"))
		}
	}
	return &control.Error{Msg: b.String(), Code: control.CodeFailed}
}

// opError keeps the operation's configured timeout visible in Chinese and
// leaves every other error to explain.
func opError(err error, timeout time.Duration) error {
	if err == nil {
		return nil
	}
	if isTimeout(err) {
		return &control.Error{Msg: fmt.Sprintf("手机操作超时（%d 秒）：解锁并点亮屏幕，确认手机和 Mac 仍然连接后重试", int(timeout.Seconds())), Code: control.CodeFailed, Err: err}
	}
	return explain(err)
}

// screenshotSlot bounds concurrent capture+resize calls; each one holds a
// decoded device image.
func (s *Service) screenshotSlot(ctx context.Context) (func(), error) {
	s.shotOnce.Do(func() { s.screenshots = make(chan struct{}, 2) })
	select {
	case s.screenshots <- struct{}{}:
		return func() { <-s.screenshots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// validate rejects bad arguments before the channel is opened, so a typo or
// a hostile control caller cannot make a Mac authorization card appear.
func validate(p Request) error {
	if p.Platform != "" && p.Platform != "android" && p.Platform != "ios" {
		return usage("platform 应为 android 或 ios")
	}
	if p.Platform == "ios" {
		if len(p.Serial) > 256 || strings.ContainsAny(p.Serial, "/\\\x00") {
			return usage("iOS 序列号无效")
		}
		if p.Op != "devices" && p.Op != "screenshot" {
			return usage("iOS 当前支持设备发现和截图；点按、滑动、输入和 UI 树需要单独的 WebDriverAgent 后端")
		}
		return nil
	}
	if p.Op != "devices" && p.Serial != "" && !channel.ValidSerial(p.Serial) {
		return usage("设备序列号无效：%q", p.Serial)
	}
	switch p.Op {
	case "devices", "screenshot":
		return nil
	case "ui_tree":
		if p.Max < 0 || p.Max > 100000 {
			return usage("phone_ui_tree 的 max 应在 1–100000")
		}
		return nil
	case "tap":
		if p.X == nil || p.Y == nil {
			return usage("phone_tap 需要 x 和 y")
		}
		return nil
	case "swipe":
		if p.X1 == nil || p.Y1 == nil || p.X2 == nil || p.Y2 == nil {
			return usage("phone_swipe 需要 x1、y1、x2、y2")
		}
		if p.Duration < 0 || p.Duration > 60000 {
			return usage("phone_swipe 的 duration 应在 0–60000 毫秒")
		}
		return nil
	case "text":
		if p.Text == "" {
			return usage("phone_text 需要 text")
		}
		if len(p.Text) > 4096 {
			return usage("phone_text 的文本过长（上限 4096 字节）")
		}
		if !isASCII(p.Text) {
			return usage("Android 的 input text 只支持 ASCII；中文等非 ASCII 文本请先用 phone_shell 安装并使用 ADBKeyboard 等输入法，或改用 phone_shell 的 input text（需要设备支持）")
		}
		_, err := inputTextService(p.Text)
		return err
	case "key":
		_, err := normalizeKey(p.Key)
		return err
	case "shell":
		if strings.TrimSpace(p.Command) == "" {
			return usage("phone_shell 需要 command")
		}
		if len(p.Command) > 8192 {
			return usage("phone_shell 的命令过长（上限 8192 字节）")
		}
		return nil
	case "install":
		return validateAPK(p.Path)
	case "logcat":
		lines := p.Lines
		if lines == 0 {
			lines = 200
		}
		if lines < 1 || lines > 2000 {
			return usage("phone_logcat 的 lines 应在 1–2000")
		}
		return nil
	}
	return usage("未知的手机操作 %q", p.Op)
}

func (s *Service) iosSocket(ctx context.Context) (string, error) {
	if s.Channels == nil {
		return "", disconnected("iOS 通道")
	}
	if socket, ok := s.readyIOSSocket(); ok {
		return socket, nil
	}
	start := time.Now()
	socket, err := s.iosOpening.do(ctx, s.openIOSSocket)
	if err != nil && err == ctx.Err() && errors.Is(err, context.DeadlineExceeded) {
		return "", macConnectTimeoutError(time.Since(start))
	}
	return socket, err
}

func (s *Service) readyIOSSocket() (string, bool) {
	info, ok := s.Channels.Get(channel.USBMux)
	if ok && info.State == "ready" && info.Error == "" && info.Socket != "" {
		return info.Socket, true
	}
	return "", false
}

func (s *Service) openIOSSocket(ctx context.Context) (string, error) {
	if socket, ok := s.readyIOSSocket(); ok {
		return socket, nil
	}
	spec := channel.Spec{Name: channel.USBMux, Kind: channel.USBMux, Target: channel.USBMuxTarget}
	if info, ok := s.Channels.Get(channel.USBMux); ok {
		// Reuse the existing usbmux spec so an existing TCP listener or label
		// is preserved instead of failing with a conflicting-spec usage error.
		spec = info.Spec
	}
	info, err := s.Channels.Open(ctx, spec)
	if err != nil {
		return "", explain(err)
	}
	if socket, ok := s.readyIOSSocket(); ok {
		return socket, nil
	}
	if info.Socket != "" {
		return info.Socket, nil
	}
	return "", disconnected("iOS 通道")
}

func (s *Service) runIOS(ctx context.Context, p Request) (any, error) {
	socket, err := s.iosSocket(ctx)
	if err != nil {
		return nil, err
	}
	timeout := 30 * time.Second
	if p.Op == "screenshot" {
		timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := iosdevice.NewScreenshotClient(socket)
	if p.Op == "devices" {
		devices, err := client.Devices(ctx)
		if err != nil {
			return nil, opError(err, timeout)
		}
		serials := make([]string, len(devices))
		for i, d := range devices {
			serials[i] = d.UDID
		}
		takeovers := s.deviceTakeovers(serials)
		out := make([]iosDeviceView, len(devices))
		for i, d := range devices {
			out[i] = iosDeviceView{Device: d, Takeover: takeovers[d.UDID]}
		}
		return map[string]any{"devices": out, "platform": "ios"}, nil
	}
	release, err := s.screenshotSlot(ctx)
	if err != nil {
		return nil, opError(err, timeout)
	}
	defer release()
	data, err := client.Capture(ctx, p.Serial)
	if err != nil {
		return nil, opError(err, timeout)
	}
	data, img, width, height, err := iosdevice.NormalizeScreenshot(data)
	if err != nil {
		return nil, opError(err, timeout)
	}
	if p.Original {
		return map[string]any{"image": base64.StdEncoding.EncodeToString(data), "format": "png", "deviceWidth": width, "deviceHeight": height, "width": width, "height": height, "scale": 1, "platform": "ios"}, nil
	}
	fit, err := fitScreenshot(data, img)
	if err != nil {
		return nil, opError(err, timeout)
	}
	return map[string]any{"image": base64.StdEncoding.EncodeToString(fit.Data), "format": fit.Format, "deviceWidth": width, "deviceHeight": height, "width": fit.Width, "height": fit.Height, "scale": fit.Scale, "platform": "ios"}, nil
}

// inputTextService builds adb's `input text` service string. Smart-socket
// frames carry a 4-hex length, so the whole request must stay ≤ 0xFFFF bytes.
func inputTextService(text string) (string, error) {
	service := "input text " + channel.ShellQuote(strings.ReplaceAll(text, " ", "%s"))
	if len(service) > channel.MaxCommandBytes {
		return "", usage("phone_text 生成的手机命令过长（上限 %d 字节）", channel.MaxCommandBytes)
	}
	return service, nil
}

// validateAPK checks the path is a regular file whose first bytes are a ZIP
// local-file header; Android APKs are ZIP archives.
func validateAPK(path string) error {
	if path == "" {
		return usage("phone_install 需要 APK 路径")
	}
	// Stat before Open: opening a FIFO without a writer blocks in the kernel
	// and cannot be interrupted by ctx, which would pin a handler goroutine.
	st, err := os.Stat(path)
	if err != nil {
		return usage("读不到 APK：%v", err)
	}
	if !st.Mode().IsRegular() {
		return usage("APK 必须是普通文件")
	}
	f, err := os.Open(path)
	if err != nil {
		return usage("读不到 APK：%v", err)
	}
	defer f.Close()
	// The path may have been swapped between Stat and Open; require the same
	// inode before trusting the regular-file check.
	fst, err := f.Stat()
	if err != nil {
		return usage("读不到 APK：%v", err)
	}
	if !os.SameFile(st, fst) {
		return usage("APK 在检查时被替换，请重试")
	}
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return usage("读不到 APK：%v", err)
	}
	if string(magic[:]) != "PK\x03\x04" {
		return usage("不是 APK：文件缺少 ZIP 魔数 PK\\x03\\x04")
	}
	return nil
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// normalizeKey accepts a numeric key code, KEYCODE_* or a short name (HOME,
// BACK, ENTER). The character check runs before the KEYCODE_ prefix is
// accepted, so "KEYCODE_BACK; X" cannot become a raw keyevent argument.
func normalizeKey(key string) (string, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return "", usage("phone_key 需要 key，例如 BACK、HOME、ENTER 或 4")
	}
	if _, err := strconv.Atoi(key); err == nil {
		return key, nil
	}
	upper := strings.ToUpper(key)
	body := strings.TrimPrefix(upper, "KEYCODE_")
	if body == "" {
		return "", usage("无法识别的按键 %q：用 KEYCODE_BACK、BACK 或数字键码", key)
	}
	for _, r := range body {
		if !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_') {
			return "", usage("无法识别的按键 %q：用 KEYCODE_BACK、BACK 或数字键码", key)
		}
	}
	if strings.HasPrefix(upper, "KEYCODE_") {
		return upper, nil
	}
	return "KEYCODE_" + upper, nil
}

func usage(format string, args ...any) error {
	return &control.Error{Msg: fmt.Sprintf(format, args...), Code: control.CodeUsage}
}

func unavailable(msg string) error {
	return &control.Error{Msg: msg, Code: control.CodeDisconnected, Blocked: true}
}

func disconnected(what string) error {
	return control.Disconnected(what)
}

// explain keeps the Mac's own Chinese reason and appends the step the user
// has to take using this Argo connection. Device output is carried by channel.DeviceOutputError and is
// never pattern-matched here: its hint is fixed by the operation.
func explain(err error) error {
	if err == nil {
		return nil
	}
	var de *channel.DeviceOutputError
	if errors.As(err, &de) {
		return &control.Error{Msg: de.Error(), Code: control.CodeFailed, Err: err}
	}
	code := control.ExitCode(err)
	msg := err.Error()
	var ce *control.Error
	blocked := errors.As(err, &ce) && ce.Blocked
	var hint string
	switch {
	case strings.Contains(msg, "没有开启"):
		hint = "在 Mac 菜单栏的 Argo 里打开「Mac 能力」，并允许「手机」。"
		blocked = true
	case strings.Contains(msg, "Mac 能力已关闭"):
		hint = "在 Mac 菜单栏的 Argo 里重新打开「Mac 能力」，再重试。"
		blocked = true
	case strings.Contains(msg, "用户拒绝") || strings.Contains(msg, "60 秒"):
		hint = "在 Mac 上 Argo 的「Mac 能力」中允许「手机」后重试。"
		blocked = true
	case strings.Contains(msg, "版本不一致"):
		hint = "在远程执行 argo adb install，或把 Mac 的 platform-tools 升到同一版本。"
		blocked = true
	case strings.Contains(msg, "Mac 上没有找到 adb"):
		hint = "在 Mac 上安装 Android platform-tools：在 Mac 的终端里执行 " + MacADBInstall + "（或安装 Android Studio），装好后重试。"
		blocked = true
	case strings.Contains(msg, "Mac 上的 adb server 没有响应") || strings.Contains(msg, "Mac 上的 adb server 不可用"):
		hint = "在 Mac 上启动 adb server（重新连接 Mac 或重开「Mac 能力」）后重试。"
		blocked = true
	case strings.Contains(msg, "连接 Mac 超时") || strings.Contains(msg, "Mac 命令") && strings.Contains(msg, "超时"):
		hint = "检查 Mac 上的 Argo 是否在线、网络是否正常，再重试。"
	case strings.Contains(msg, "Mac 打开手机通道失败"):
		hint = "确认 Mac 上的 Argo 在线且「手机」已开启，稍后再试；反复出现时重新连接 Mac。"
	case strings.Contains(msg, "Mac 拒绝打开手机通道"):
		hint = "在 Mac 菜单栏的 Argo 里确认「Mac 能力」和「手机」已开启，并允许这台远程使用手机通道。"
		blocked = true
	case strings.Contains(msg, "Argo 客户端未连接"):
		hint = "确认 Mac 上的 Argo 已连接这台远程。"
	case strings.Contains(msg, "未授权"):
		hint = "解锁手机，在「允许 USB 调试」弹窗里点允许，再重试。"
		blocked = true
	case strings.Contains(msg, "离线"):
		hint = "重新插拔 USB 线，确认手机保持解锁。"
		blocked = true
	}
	if hint != "" && !strings.Contains(msg, hint) {
		msg += "。" + hint
	}
	return &control.Error{Msg: msg, Code: code, Blocked: blocked, Err: err}
}

// isTimeout recognises both a cancelled context deadline and a network
// handshake deadline (os.ErrDeadlineExceeded / net.Error.Timeout), including
// when channel.DeviceError has localized the message.
func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
