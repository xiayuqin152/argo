package phone

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"loom/internal/channel"
	"loom/internal/control"
)

// PM-08: what the user has to do on the phone, the Mac and a Chinese ROM.
func TestPhoneHintsNameTheNextStep(t *testing.T) {
	adb := newFakeADB(t)
	s := newPhoneService(t, adb)
	ctx := context.Background()

	adb.setDevices("")
	_, err := s.do(ctx, Request{Op: "devices"})
	for _, want := range []string{"能传数据的 USB 线", "连点「版本号」7 次", "打开「USB 调试」", "允许 USB 调试"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("no device: %q lacks %q", err, want)
		}
	}
	if !strings.Contains(channel.NoDeviceText, "没有发现 Android 手机") {
		t.Fatal("the pane's isMissingDevice keys on this prefix")
	}
	adb.setDevices("R58M123 device usb:1-1 product:x model:Pixel_9\n")

	x, y := 1, 2
	v, err := s.do(ctx, Request{Op: "tap", X: &x, Y: &y})
	if err != nil || v.(map[string]any)["hint"] != nil {
		t.Fatalf("a silent input is a plain success: %v %v", v, err)
	}
	adb.mu.Lock()
	adb.inputOut = "java.lang.SecurityException: Injecting to another application requires INJECT_EVENTS permission\n"
	adb.mu.Unlock()
	v, err = s.do(ctx, Request{Op: "tap", X: &x, Y: &y})
	if hint, _ := v.(map[string]any)["hint"].(string); err != nil || !strings.Contains(hint, "USB 调试（安全设置）") {
		t.Fatalf("input that printed: %v %v", v, err)
	}
	if text := formatResult("tap", v.(map[string]any)); !strings.Contains(text, "INJECT_EVENTS") || !strings.Contains(text, "USB 调试（安全设置）") {
		t.Fatalf("the Agent sees the output and the hint: %q", text)
	}

	// Shell v2: the exit code is the verdict, and the phone's stderr comes with it.
	adb.mu.Lock()
	adb.inputOut, adb.inputErr, adb.inputExit = "", "java.lang.SecurityException: INJECT_EVENTS\n", 255
	adb.mu.Unlock()
	if v, err = s.do(ctx, Request{Op: "tap", X: &x, Y: &y}); err == nil || v != nil ||
		!strings.Contains(err.Error(), "退出码 255") || !strings.Contains(err.Error(), "INJECT_EVENTS") || !strings.Contains(err.Error(), "USB 调试（安全设置）") {
		t.Fatalf("a failed input must be an error with the exit code, stderr and the ROM hint: %v %v", v, err)
	}
	// A phone without shell v2 has no exit code: silence is a success the
	// result flags as unconfirmed, and output still comes with the hint.
	adb.mu.Lock()
	adb.legacy, adb.inputOut, adb.inputErr, adb.inputExit = true, "", "", 0
	adb.mu.Unlock()
	if v, err = s.do(ctx, Request{Op: "tap", X: &x, Y: &y}); err != nil || v.(map[string]any)["exitKnown"] != false || v.(map[string]any)["hint"] != nil {
		t.Fatalf("legacy silent input: %v %v", v, err)
	}
	if text := formatResult("tap", v.(map[string]any)); !strings.Contains(text, "不支持 shell v2") {
		t.Fatalf("legacy input must say the exit code is unavailable: %q", text)
	}
	adb.mu.Lock()
	adb.legacy = false
	adb.mu.Unlock()

	// A refusal by the phone gets the ROM hint; a Mac/channel error keeps its own step.
	if _, err := action(channel.Output{}, &channel.DeviceOutputError{Summary: "手机拒绝了输入"}, time.Minute); err == nil || !strings.Contains(err.Error(), "USB 调试（安全设置）") {
		t.Fatalf("device refusal: %v", err)
	}
	if _, err := action(channel.Output{}, &control.Error{Msg: "Mac 能力已关闭", Code: control.CodeDisconnected}, time.Minute); err == nil || strings.Contains(err.Error(), "安全设置") {
		t.Fatalf("Mac error got the ROM hint: %v", err)
	}
	if err := explain(&control.Error{Msg: "Mac 上没有找到 adb", Code: control.CodeDisconnected}); !strings.Contains(err.Error(), MacADBInstall) {
		t.Fatalf("no adb on the Mac: %v", err)
	}
}

// PM-10 / BG72-03: Settings › 手机 closes every phone channel, the set the
// Mac menu's 「关闭 X 的手机通道」 closes — adb and hdc here.
func TestDisableClosesThePhoneChannel(t *testing.T) {
	s, _, _, srv := takeoverService(t)
	if _, ok := s.Channels.Get(channel.ADBName); !ok {
		t.Fatal("fixture has no adb channel")
	}
	if _, err := s.Channels.Open(context.Background(), channel.Spec{Name: channel.HDC, Kind: channel.HDC, Target: "127.0.0.1:8710"}); err != nil {
		t.Fatal(err)
	}
	if code, out := postJSON(t, srv.URL+"/api/phone/disable", `{}`); code != http.StatusOK || out["ok"] != true {
		t.Fatalf("disable %d %v", code, out)
	}
	for _, name := range []string{channel.ADBName, channel.HDC} {
		if _, ok := s.Channels.Get(name); ok {
			t.Fatalf("the %s channel is still open", name)
		}
	}
	if code, _ := postJSON(t, srv.URL+"/api/phone/disable", `{}`); code != http.StatusOK {
		t.Fatalf("closing a closed channel is not an error: %d", code)
	}
}

// phone_shell is judged by the command's own exit code: a non-zero exit is an
// error that carries the exit code, stderr and stdout; exit 0 keeps both
// streams apart.
func TestPhoneShellUsesTheExitCode(t *testing.T) {
	adb := newFakeADB(t)
	adb.shell = func(command string) (string, string, byte) {
		switch command {
		case "pm uninstall com.example":
			return "partial\n", "Failure [DELETE_FAILED_INTERNAL_ERROR]\n", 1
		case "ls /missing":
			return "", "ls: /missing: No such file or directory\n", 1
		case "date":
			return "Wed\n", "warning: tz\n", 0
		}
		return "", "", 0
	}
	s := newPhoneService(t, adb)
	ctx := context.Background()

	v, err := s.do(ctx, Request{Op: "shell", Command: "pm uninstall com.example"})
	if err == nil || v != nil || control.ExitCode(err) != control.CodeFailed {
		t.Fatalf("a failing command must be an error: %v %v", v, err)
	}
	for _, want := range []string{"退出码 1", "stderr：\nFailure [DELETE_FAILED_INTERNAL_ERROR]", "stdout：\npartial"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error lacks %q: %v", want, err)
		}
	}
	if _, err = s.do(ctx, Request{Op: "shell", Command: "ls /missing"}); err == nil || !strings.Contains(err.Error(), "No such file or directory") || strings.Contains(err.Error(), "stdout") {
		t.Fatalf("stderr-only failure: %v", err)
	}
	v, err = s.do(ctx, Request{Op: "shell", Command: "date"})
	out, _ := v.(map[string]any)
	if err != nil || out["output"] != "Wed\n" || out["stderr"] != "warning: tz\n" || out["exit"] != 0 || out["exitKnown"] != true {
		t.Fatalf("exit 0: %v %v", v, err)
	}
	if text := formatResult("shell", out); !strings.Contains(text, "Wed") || !strings.Contains(text, "stderr：\nwarning: tz") {
		t.Fatalf("both streams reach the Agent: %q", text)
	}
	// Through MCP a failed command is an error result the Agent can read.
	m := &MCP{Call: func(ctx context.Context, r Request) (json.RawMessage, error) {
		v, err := s.do(ctx, r)
		if err != nil {
			return nil, err
		}
		return json.Marshal(v)
	}}
	r := m.call(ctx, "phone_shell", map[string]any{"command": "pm uninstall com.example"})
	if r["isError"] != true || !strings.Contains(textOf(r), "退出码 1") || !strings.Contains(textOf(r), "DELETE_FAILED_INTERNAL_ERROR") {
		t.Fatalf("mcp failure: %v", r)
	}
}
