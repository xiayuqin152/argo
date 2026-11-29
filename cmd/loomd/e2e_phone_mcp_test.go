package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/gateway"
)

// phoneADB is the Mac's adb server behind the gateway's adb channel. It
// records every request and can change the device list so the test can walk
// the no-device and unauthorized error paths.
type phoneADB struct {
	t    *testing.T
	mu   sync.Mutex
	devs string
	got  []string
	// shot is what screencap returns (a 1440×3200 device screenshot).
	shot []byte
	// install receives the pushed APK path and bytes.
	installPath string
	installData []byte
}

func (p *phoneADB) setDevices(s string) { p.mu.Lock(); p.devs = s; p.mu.Unlock() }

// killed lists the commands the client ended before the phone finished them.
func (p *phoneADB) killed() []string {
	var out []string
	for _, r := range p.requests() {
		if strings.HasPrefix(r, "killed:") {
			out = append(out, r)
		}
	}
	return out
}

func (p *phoneADB) requests() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.got...)
}

func (p *phoneADB) record(req string) {
	p.mu.Lock()
	p.got = append(p.got, req)
	p.mu.Unlock()
}

func phoneReadRequest(r *bufio.Reader) (string, error) {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return "", err
	}
	var n uint64
	if _, err := fmt.Sscanf(string(head[:]), "%04x", &n); err != nil {
		return "", err
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", err
	}
	return string(b), nil
}

func (p *phoneADB) serve(r *bufio.Reader, w net.Conn) {
	for {
		req, err := phoneReadRequest(r)
		if err != nil {
			return
		}
		p.record(req)
		// One-shot commands travel as shell v2 (the phone advertises it) or, on
		// a phone without it, exec:; the old shell: service is not used.
		command, v2 := strings.CutPrefix(req, "shell,v2,raw:")
		legacyCommand, legacy := strings.CutPrefix(req, "exec:")
		if legacy {
			command = legacyCommand
		}
		if v2 || legacy {
			// A command takes time on the phone, and the adb server ends the
			// whole stream when the client half-closes it (adb 1.0.41): a
			// command still running then is killed and prints nothing. A shell
			// v2 client closes stdin with a packet, which is not a half-close.
			fmt.Fprint(w, "OKAY")
			gone := make(chan struct{})
			go func() { io.Copy(io.Discard, r); close(gone) }()
			select {
			case <-gone:
				p.record("killed:" + req)
				return
			case <-time.After(30 * time.Millisecond):
			}
			out := p.commandOutput(command)
			if v2 {
				var h [5]byte
				h[0] = 1 // stdout
				binary.LittleEndian.PutUint32(h[1:], uint32(len(out)))
				if len(out) > 0 {
					w.Write(append(h[:], out...))
				}
				w.Write([]byte{3, 1, 0, 0, 0, 0}) // exit packet: code 0
				return
			}
			w.Write(out)
			return
		}
		switch {
		case req == "host:version":
			fmt.Fprint(w, "OKAY00040029")
			return
		case req == "host:features" || (strings.HasPrefix(req, "host-serial:") && strings.HasSuffix(req, ":features")):
			fmt.Fprintf(w, "OKAY%04x%s", len("cmd,shell_v2"), "cmd,shell_v2")
			return
		case req == "host:devices-l":
			p.mu.Lock()
			s := p.devs
			p.mu.Unlock()
			fmt.Fprintf(w, "OKAY%04x%s", len(s), s)
			return
		case strings.HasPrefix(req, "host:transport"):
			fmt.Fprint(w, "OKAY")
		case req == "sync:":
			fmt.Fprint(w, "OKAY")
			p.readSync(r, w)
			return
		default:
			msg := "unsupported: " + req
			fmt.Fprintf(w, "FAIL%04x%s", len(msg), msg)
			return
		}
	}
}

// commandOutput is what the phone prints for a command.
func (p *phoneADB) commandOutput(command string) []byte {
	switch {
	case strings.HasPrefix(command, "screencap"):
		if len(p.shot) > 0 {
			return p.shot
		}
		var b bytes.Buffer
		png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2, 3)))
		return b.Bytes()
	case command == "wm size":
		return []byte("Physical size: 16x16\n")
	case strings.HasPrefix(command, "dumpsys input"):
		return []byte("  SurfaceOrientation: 0\n")
	case strings.HasPrefix(command, "uiautomator"):
		return []byte("<hierarchy><node class=\"android.widget.Button\" text=\"OK\" resource-id=\"id/ok\" clickable=\"true\" bounds=\"[1,2][3,4]\"/></hierarchy>")
	case strings.HasPrefix(command, "pm install"):
		return []byte("Success")
	case strings.HasPrefix(command, "logcat"):
		return []byte("line one\nline two\n")
	case strings.HasPrefix(command, "getprop"):
		return []byte("Pixel 9\n15\n")
	}
	return nil // input, rm and anything else print nothing
}

// deviceShot is a real-sized Android screenshot: 1440×3200 is over both MCP
// image budgets, so the service must shrink it before returning it.
func deviceShot(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.NRGBA{R: 30, G: 60, B: 90, A: 255}
			if y >= h/2 {
				c = color.NRGBA{R: 200, G: 210, B: 220, A: 255}
			}
			img.SetNRGBA(x, y, c)
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func (p *phoneADB) readSync(r *bufio.Reader, w net.Conn) {
	var hdr [8]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return
	}
	n := binary.LittleEndian.Uint32(hdr[4:])
	name := make([]byte, n)
	if _, err := io.ReadFull(r, name); err != nil {
		return
	}
	var data []byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return
		}
		id, n := string(hdr[:4]), binary.LittleEndian.Uint32(hdr[4:])
		if id == "DONE" {
			break
		}
		if id != "DATA" {
			return
		}
		chunk := make([]byte, n)
		if _, err := io.ReadFull(r, chunk); err != nil {
			return
		}
		data = append(data, chunk...)
	}
	p.mu.Lock()
	p.installPath, p.installData = string(name), data
	p.mu.Unlock()
	w.Write([]byte("OKAY\x00\x00\x00\x00"))
}

// fakePhoneHost is the Mac app's WebSocket: it answers channel.open and can
// refuse it the way the real app does when the switch is off or the user
// denies the phone.
type fakePhoneHost struct {
	t      *testing.T
	conn   *websocket.Conn
	mu     sync.Mutex
	refuse string // "" allows; "off" / "grant-off" / "denied" refuses
	ops    []string
	// activity are loomd's {type:"activity"} frames (PM-03: device operations
	// the Mac does not run itself, for its menu bar).
	activity []map[string]any
}

func (h *fakePhoneHost) activityFrames() []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]map[string]any(nil), h.activity...)
}

func (h *fakePhoneHost) setRefuse(code string) { h.mu.Lock(); h.refuse = code; h.mu.Unlock() }

func startPhoneMCP(t *testing.T, e *e2e) *stdioMCP {
	t.Helper()
	cmd := execCommand(e.bin, "phone", "mcp")
	// Started by the test, not inside an Agent: it claims no run or terminal
	// (loomd refuses ids the process does not belong to, BG9-01).
	cmd.Env = append(append([]string(nil), e.env...), "LOOM_RUN_ID=", "LOOM_TERMINAL_ID=")
	return startStdioMCP(t, cmd)
}

// TestE2EPhoneMCP runs the real stdio phone MCP against serve, a fake Mac
// host and the gateway's adb server: zero-setup channel opening, the whole
// tool loop over the adb protocol, macActivity, and the refusal error paths.
func TestE2EPhoneMCP(t *testing.T) {
	e := newE2E(t)
	// Both fake adb versions are executable fixtures. They must exist before
	// t.Parallel(): writing an executable while another test's fork is in
	// flight exposes its write fd until that child execs, and a later exec
	// fails ETXTBSY (golang/go#22315). Mid-test switching only changes a
	// symlink, which never opens the target for writing.
	for _, version := range []string{"1.0.40", "1.0.41"} {
		if err := os.WriteFile(fakeADBPath(e.base, version), []byte("#!/bin/sh\necho 'Android Debug Bridge version "+version+"'\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := switchFakeADB(e.base, "1.0.41"); err != nil {
		t.Fatal(err)
	}
	t.Parallel()
	gwPort := freePort(t)
	os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(fmt.Sprintf(`{"gateway":{"listen":"127.0.0.1:%d"}}`, gwPort)), 0600)
	e.startDaemon()
	tok, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(tok)
	out, err := e.loomd("pair", "--host", "127.0.0.1", "--no-qr")
	if err != nil {
		t.Fatalf("pair: %v %s", err, out)
	}
	var code gateway.Code
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "argo1:") {
			code, err = gateway.ParseCode(line)
		}
	}
	if err != nil {
		t.Fatalf("code: %v %s", err, out)
	}
	m := &macClient{t: t, addr: fmt.Sprintf("127.0.0.1:%d", code.Port), fp: code.Fingerprint}
	conn, _, reply, err := m.open(map[string]any{"op": "pair", "secret": code.Secret, "name": "e2e Mac"}, nil)
	if err != nil || reply["ok"] != true {
		t.Fatalf("pair: %v %v", reply, err)
	}
	conn.Close()
	m.device, m.token = reply["device"].(string), reply["token"].(string)

	// Control stream: every {type:"open"} gets an attach stream served by the
	// fake adb server.
	adb := &phoneADB{t: t, devs: "R58M123 device usb:1-1 product:x model:Pixel_9\n", shot: deviceShot(t, 1440, 3200)}
	ctl, ctlR, reply, err := m.open(map[string]any{"op": "control"}, nil)
	if err != nil || reply["ok"] != true {
		t.Fatalf("control: %v %v", reply, err)
	}
	defer ctl.Close()
	ctl.SetDeadline(time.Time{})
	fmt.Fprintf(ctl, `{"type":"hello","version":"e2e","capabilities":[]}`+"\n")
	go func() {
		for {
			line, err := ctlR.ReadBytes('\n')
			if err != nil {
				return
			}
			var msg struct{ Type, Stream, Channel string }
			json.Unmarshal(line, &msg)
			if msg.Type != "open" {
				continue
			}
			go func() {
				s, r, reply, err := m.open(map[string]any{"op": "attach", "stream": msg.Stream}, nil)
				if err != nil || reply["ok"] != true {
					t.Errorf("attach: %v %v", reply, err)
					return
				}
				defer s.Close()
				if msg.Channel == "adb" {
					adb.serve(r, s)
				}
			}()
		}
	}()

	// The Mac host: allows channel.open until asked otherwise.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	hostConn, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/api/mac/host", e.port()), &websocket.DialOptions{
		HTTPClient: client,
		HTTPHeader: http.Header{"Authorization": {"Bearer " + e.token}, "Origin": {fmt.Sprintf("http://127.0.0.1:%d", e.port())}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer hostConn.CloseNow()
	host := &fakePhoneHost{t: t, conn: hostConn}
	go func() {
		for {
			_, b, err := hostConn.Read(context.Background())
			if err != nil {
				return
			}
			var r struct {
				ID   int64  `json:"id"`
				Op   string `json:"op"`
				Type string `json:"type"`
			}
			json.Unmarshal(b, &r)
			if r.Type == "activity" {
				var frame map[string]any
				json.Unmarshal(b, &frame)
				host.mu.Lock()
				host.activity = append(host.activity, frame)
				host.mu.Unlock()
				continue
			}
			host.mu.Lock()
			host.ops = append(host.ops, r.Op)
			refuse := host.refuse
			host.mu.Unlock()
			var out map[string]any
			switch refuse {
			case "off":
				out = map[string]any{"id": r.ID, "error": "这台远程的「Mac 能力」没有开启（在 Argo 菜单栏或状态栏打开）", "code": "off", "effect": "L0"}
			case "grant-off":
				// PM-02: the Mac's 「不允许」 grant for 「手机」 (MacCapPolicyEngine.decide).
				out = map[string]any{"id": r.ID, "error": "这台远程没有开放「手机」（在 Mac 上的 Argo 菜单栏 › Mac 能力 › 设置与审计记录 › 高级设置里修改）", "code": "off", "effect": "L0"}
			case "denied":
				out = map[string]any{"id": r.ID, "error": "用户拒绝了（手机）", "code": "denied", "effect": "L0"}
			default:
				out = map[string]any{"id": r.ID, "result": map[string]any{}, "effect": "L0"}
			}
			b, _ = json.Marshal(out)
			hostConn.Write(context.Background(), websocket.MessageText, b)
		}
	}()
	// macActivity is the visibility cue: subscribe before the first tool call.
	evCtx, evCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer evCancel()
	events, _, err := websocket.Dial(evCtx, fmt.Sprintf("ws://127.0.0.1:%d/api/mac/events", e.port()), &websocket.DialOptions{
		HTTPClient: client,
		HTTPHeader: http.Header{"Authorization": {"Bearer " + e.token}, "Origin": {fmt.Sprintf("http://127.0.0.1:%d", e.port())}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer events.CloseNow()

	mcp := startPhoneMCP(t, e)
	if out, err := e.loomd("phone", "mcp", "--print-config"); err != nil || !strings.Contains(out, `"args":["phone","mcp"]`) || !strings.Contains(out, "mcp_servers.argo_phone={command=") {
		t.Fatalf("print-config: %v %s", err, out)
	}
	id := mcp.request("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "e2e", "version": "1"}})
	if init := mcp.reply(id)["result"].(map[string]any); init["serverInfo"].(map[string]any)["name"] != "argo-phone" {
		t.Fatalf("initialize %v", init)
	}
	mcp.notify("notifications/initialized")
	id = mcp.request("tools/list", map[string]any{})
	if tools := mcp.reply(id)["result"].(map[string]any)["tools"].([]any); len(tools) != 10 {
		t.Fatalf("%d phone tools", len(tools))
	}

	call := func(name string, args map[string]any) (string, bool) {
		t.Helper()
		id := mcp.request("tools/call", map[string]any{"name": name, "arguments": args})
		return toolText(t, mcp.reply(id))
	}

	// Master switch off, then the user denies the phone: both must say what
	// the user has to do, and neither may open a channel.
	host.setRefuse("off")
	if text, isErr := call("phone_devices", map[string]any{}); !isErr || !strings.Contains(text, "Mac 能力") || !strings.Contains(text, "打开「Mac 能力」") {
		t.Fatalf("switch off: %v %q", isErr, text)
	}
	host.setRefuse("grant-off")
	if text, isErr := call("phone_devices", map[string]any{}); !isErr || !strings.Contains(text, "没有开放「手机」") || !strings.Contains(text, "高级设置") || strings.Contains(text, "重新打开「Mac 能力」") {
		t.Fatalf("grant off: %v %q", isErr, text)
	}
	host.setRefuse("denied")
	if text, isErr := call("phone_devices", map[string]any{}); !isErr || !strings.Contains(text, "允许「手机」") {
		t.Fatalf("denied: %v %q", isErr, text)
	}
	if _, err := os.Stat(e.channelSocket("adb")); !os.IsNotExist(err) {
		t.Fatalf("refused call left an adb.sock behind: %v", err)
	}
	host.setRefuse("")

	// Allowed: the first tool call opens the channel itself.
	text, isErr := call("phone_devices", map[string]any{})
	if isErr || !strings.Contains(text, "R58M123") || !strings.Contains(text, "Pixel 9") {
		t.Fatalf("devices: %v %q", isErr, text)
	}
	if _, err := os.Stat(e.channelSocket("adb")); err != nil {
		t.Fatalf("channel socket: %v", err)
	}

	// No device and unauthorized are explicit, not a silent empty list.
	adb.setDevices("")
	if text, isErr := call("phone_devices", map[string]any{}); !isErr || !strings.Contains(text, "没有发现 Android 手机") {
		t.Fatalf("no device: %v %q", isErr, text)
	}
	adb.setDevices("b unauthorized\n")
	if text, isErr := call("phone_devices", map[string]any{}); !isErr || !strings.Contains(text, "未授权") {
		t.Fatalf("unauthorized: %v %q", isErr, text)
	}
	adb.setDevices("R58M123 device usb:1-1 product:x model:Pixel_9\n")

	// The whole loop: tap / text / key / swipe / shell / logcat / ui tree.
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"phone_tap", map[string]any{"x": float64(10), "y": float64(20)}},
		{"phone_swipe", map[string]any{"x1": float64(1), "y1": float64(2), "x2": float64(3), "y2": float64(4), "duration": float64(100)}},
		{"phone_text", map[string]any{"text": "hello world"}},
		{"phone_key", map[string]any{"key": "BACK"}},
		{"phone_shell", map[string]any{"command": "getprop ro.product.model"}},
		{"phone_logcat", map[string]any{"lines": float64(5)}},
	} {
		if text, isErr := call(c.tool, c.args); isErr {
			t.Fatalf("%s: %s", c.tool, text)
		}
	}
	text, isErr = call("phone_ui_tree", map[string]any{})
	if isErr || !strings.Contains(text, "android.widget.Button") || !strings.Contains(text, "bounds=[1,2][3,4]") {
		t.Fatalf("ui tree: %v %q", isErr, text)
	}
	// Non-ASCII input is refused with the follow-up action, never silently.
	if text, isErr := call("phone_text", map[string]any{"text": "你好"}); !isErr || !strings.Contains(text, "只支持 ASCII") {
		t.Fatalf("non-ASCII text: %v %q", isErr, text)
	}

	// Screenshot comes back as an image block shrunk to the MCP image budget,
	// and its text carries the device→image scale used for taps.
	id = mcp.request("tools/call", map[string]any{"name": "phone_screenshot", "arguments": map[string]any{}})
	shot := mcp.reply(id)["result"].(map[string]any)
	content := shot["content"].([]any)
	if len(content) != 2 || content[0].(map[string]any)["type"] != "image" {
		t.Fatalf("screenshot content: %v", shot)
	}
	imgBlock := content[0].(map[string]any)
	textBlock := content[1].(map[string]any)["text"].(string)
	data, err := base64.StdEncoding.DecodeString(imgBlock["data"].(string))
	if err != nil {
		t.Fatal(err)
	}
	var iw, ih int
	switch imgBlock["mimeType"] {
	case "image/png":
		cfg, err := png.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("returned PNG: %v", err)
		}
		iw, ih = cfg.Width, cfg.Height
	case "image/jpeg":
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("returned JPEG: %v", err)
		}
		iw, ih = cfg.Width, cfg.Height
	default:
		t.Fatalf("mimeType %v", imgBlock["mimeType"])
	}
	if iw != 705 || ih != 1568 {
		t.Fatalf("returned image %dx%d, want 705x1568", iw, ih)
	}
	if iw > 1568 || ih > 1568 || iw*ih > 1150000 {
		t.Fatalf("returned image is outside the MCP budget: %dx%d", iw, ih)
	}
	for _, want := range []string{"设备分辨率 1440×3200", "图片 705×1568", "设备坐标 = 图片坐标 × k"} {
		if !strings.Contains(textBlock, want) {
			t.Fatalf("screenshot text missing %q: %s", want, textBlock)
		}
	}
	match := regexp.MustCompile(`k=([0-9.]+)`).FindStringSubmatch(textBlock)
	if match == nil {
		t.Fatalf("no k in %s", textBlock)
	}
	k, err := strconv.ParseFloat(match[1], 64)
	if err != nil || math.Abs(k-2.0426) > 1e-9 {
		t.Fatalf("k=%q (%v), want 2.0426", match[1], err)
	}
	// The model estimates a point in the returned image; converting with the
	// published k must produce exactly the device pixels adb receives.
	tapX := int(math.Round(500 * k))
	tapY := int(math.Round(800 * k))
	if text, isErr := call("phone_tap", map[string]any{"x": float64(tapX), "y": float64(tapY)}); isErr {
		t.Fatalf("tap after screenshot: %s", text)
	}
	if want := fmt.Sprintf("shell,v2,raw:input tap %d %d", tapX, tapY); !strings.Contains(strings.Join(adb.requests(), "\n"), want) {
		t.Fatalf("adb did not receive %q", want)
	}

	// Install: the APK is pushed with the sync protocol and pm install runs.
	apk := filepath.Join(t.TempDir(), "app.apk")
	if err := os.WriteFile(apk, []byte("PK\x03\x04payload"), 0600); err != nil {
		t.Fatal(err)
	}
	if text, isErr := call("phone_install", map[string]any{"path": apk}); isErr {
		t.Fatalf("install: %s", text)
	}
	adb.mu.Lock()
	pushedPath, pushedData := adb.installPath, append([]byte(nil), adb.installData...)
	adb.mu.Unlock()
	if !strings.HasPrefix(pushedPath, "/data/local/tmp/argo-") || !strings.HasSuffix(pushedPath, filepath.Base(apk)+",0644") {
		t.Fatalf("pushed path %q", pushedPath)
	}
	if string(pushedData) != "PK\x03\x04payload" {
		t.Fatalf("pushed data %q", pushedData)
	}
	requests := strings.Join(adb.requests(), "\n")
	for _, want := range []string{
		"shell,v2,raw:input tap 10 20", "shell,v2,raw:input swipe 1 2 3 4 100", "shell,v2,raw:input text 'hello%sworld'", "shell,v2,raw:input keyevent KEYCODE_BACK",
		"shell,v2,raw:getprop ro.product.model", "shell,v2,raw:logcat -d -t 5", "sync:", "shell,v2,raw:pm install -r '/data/local/tmp/argo-",
	} {
		if !strings.Contains(requests, want) {
			t.Errorf("adb never saw %q:\n%s", want, requests)
		}
	}

	// F-P2: the Agent/phone-tool path ignores the dev machine's adb client
	// (the tools speak the smart-socket protocol themselves). The terminal
	// path `loomd phone enable` still compares it and names the upgrade step.
	if err := switchFakeADB(e.base, "1.0.40"); err != nil {
		t.Fatal(err)
	}
	if out, err := e.loomd("phone", "disable"); err != nil {
		t.Fatalf("disable: %v %s", err, out)
	}
	if out, err := e.loomd("phone", "enable"); err == nil || !strings.Contains(out, "版本不一致") || !strings.Contains(out, "argo adb install") {
		t.Fatalf("CLI phone enable must compare versions: %v %s", err, out)
	}
	if text, isErr := call("phone_devices", map[string]any{}); isErr || !strings.Contains(text, "R58M123") {
		t.Fatalf("Agent phone tools must not compare the local adb: %v %q", isErr, text)
	}
	if err := switchFakeADB(e.base, "1.0.41"); err != nil {
		t.Fatal(err)
	}

	// macActivity shows the Agent operating the phone (start and done).
	deadline := time.Now().Add(10 * time.Second)
	seen, coords := false, false
	for time.Now().Before(deadline) {
		readCtx, readCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, b, err := events.Read(readCtx)
		readCancel()
		if err != nil {
			break
		}
		var ev struct {
			Type, Op string
			Done     bool `json:"done"`
			X, Y     *int
		}
		if json.Unmarshal(b, &ev) == nil && ev.Type == "macActivity" && ev.Op == "phone.tap" && ev.Done {
			seen = true
			if ev.X != nil && ev.Y != nil {
				coords = true
				if *ev.X == tapX && *ev.Y == tapY {
					break
				}
			}
		}
	}
	if !seen {
		t.Fatal("no done macActivity for phone.tap")
	}
	if !coords {
		t.Fatal("macActivity for phone.tap has no device coordinates")
	}

	// PM-03: the Mac host was told about each phone operation, start and end
	// with one id, so its menu bar shows 「正在操作」 for them too.
	pairedTaps := func(frames []map[string]any) int {
		starts, ends := map[float64]string{}, map[float64]bool{}
		for _, f := range frames {
			id, _ := f["id"].(float64)
			if f["done"] == true {
				ends[id] = true
			} else {
				starts[id], _ = f["op"].(string)
			}
		}
		n := 0
		for id, op := range starts {
			if op == "phone.tap" && ends[id] {
				n++
			}
		}
		return n
	}
	frames := host.activityFrames()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && pairedTaps(frames) < 2; frames = host.activityFrames() {
		time.Sleep(20 * time.Millisecond)
	}
	if pairedTaps(frames) < 2 {
		t.Fatalf("host did not get both phone_tap start/end pairs: %v", frames)
	}

	// PM-04: the user takes the phone over from its pane. The Agent's input
	// tools are refused with what to do; reads still answer; 「交还」 ends it.
	var take map[string]any
	if code := e.api(http.MethodPost, "/api/phone/takeover", map[string]any{"serial": "", "action": "take"}, &take); code != http.StatusOK || take["active"] != true {
		t.Fatalf("take: %d %v", code, take)
	}
	// FT157-02: the takeover is kept in the state directory for a restart.
	takeovers := filepath.Join(e.state, "loom", "phone", "takeovers.json")
	if b, err := os.ReadFile(takeovers); err != nil || !strings.Contains(string(b), `"serial": ""`) {
		t.Fatalf("takeovers.json after take: %s %v", b, err)
	}
	before := len(adb.requests())
	if text, isErr := call("phone_devices", map[string]any{}); isErr ||
		!strings.Contains(text, `takeover={"active":true,"idleSec":`) || !strings.Contains(text, `"handbackInSec":`) {
		t.Fatalf("devices during takeover: %v %q", isErr, text)
	}
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"phone_tap", map[string]any{"x": float64(10), "y": float64(20)}},
		{"phone_text", map[string]any{"text": "hi"}},
		{"phone_shell", map[string]any{"command": "id"}},
	} {
		if text, isErr := call(c.tool, c.args); !isErr || !strings.Contains(text, "用户正在手动操作这台手机") ||
			!strings.Contains(text, `"handbackInSec":`) || !strings.Contains(text, "不要让用户重启") {
			t.Fatalf("%s while taken over: %v %q", c.tool, isErr, text)
		}
	}
	for _, r := range adb.requests()[before:] {
		if strings.Contains(r, "input") || strings.Contains(r, "shell,v2,raw:id") {
			t.Fatalf("a refused Agent call reached the phone: %q", r)
		}
	}
	if text, isErr := call("phone_ui_tree", map[string]any{}); isErr {
		t.Fatalf("ui tree while taken over: %s", text)
	}
	var back map[string]any
	if code := e.api(http.MethodPost, "/api/phone/takeover", map[string]any{"serial": "", "action": "back"}, &back); code != http.StatusOK || back["agentWaiting"] != true {
		t.Fatalf("the refused Agent is not shown as waiting: %d %v", code, back)
	}
	if code := e.api(http.MethodPost, "/api/phone/takeover", map[string]any{"serial": "", "action": "release"}, &back); code != http.StatusOK || back["active"] != false {
		t.Fatalf("release: %d %v", code, back)
	}
	if b, err := os.ReadFile(takeovers); err != nil || strings.Contains(string(b), `"serial"`) {
		t.Fatalf("takeovers.json after release: %s %v", b, err)
	}
	if text, isErr := call("phone_tap", map[string]any{"x": float64(11), "y": float64(21)}); isErr {
		t.Fatalf("tap after release: %s", text)
	}

	if code := e.api(http.MethodGet, "/api/phone/live", nil, nil); code != http.StatusNotFound {
		t.Fatalf("removed live route: %d", code)
	}

	// Every tool call above took time on the phone; none may have been ended by
	// the client before it finished.
	if killed := adb.killed(); len(killed) > 0 {
		t.Fatalf("the client ended streams before the phone finished: %v", killed)
	}

}

// execCommand is exec.Command with the shape startStdioMCP expects.
func execCommand(bin string, args ...string) *exec.Cmd { return exec.Command(bin, args...) }

// startStdioMCP starts one loomd MCP process and closes it at test end.
func startStdioMCP(t *testing.T, cmd *exec.Cmd) *stdioMCP {
	t.Helper()
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			cmd.Process.Kill()
			t.Error("argo phone mcp did not exit at end of input")
		}
	})
	sc := bufio.NewScanner(out)
	sc.Buffer(nil, 64<<20)
	return &stdioMCP{t: t, in: in, out: sc}
}

// fakeADBPath is one pre-written fake adb fixture.
func fakeADBPath(base, version string) string {
	return filepath.Join(base, "bin", "adb-"+version)
}

// switchFakeADB points bin/adb at a fixture with a symlink + atomic rename.
// Creating a symlink never opens the target for writing, so a child forked at
// the same time cannot inherit a write fd and later fail exec with ETXTBSY
// (golang/go#22315).
func switchFakeADB(base, version string) error {
	bin := filepath.Join(base, "bin")
	target := "adb-" + version
	if _, err := os.Stat(filepath.Join(bin, target)); err != nil {
		return err
	}
	tmp := filepath.Join(bin, ".adb-link-"+version)
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(bin, "adb"))
}
