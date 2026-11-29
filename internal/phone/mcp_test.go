package phone

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/channel"
	"loom/internal/control"
)

func TestSettingsDefaultOnAndPut(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := &Service{}
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	code, body := doJSON(t, srv.URL, "GET", "")
	if code != http.StatusOK || body != `{"agentTools":true,"defaults":{"agentTools":true}}` {
		t.Fatalf("GET: %d %s", code, body)
	}
	if code, body = doJSON(t, srv.URL, "PUT", `{"agentTools":false}`); code != http.StatusOK || body != `{"agentTools":false,"defaults":{"agentTools":true}}` {
		t.Fatalf("PUT: %d %s", code, body)
	}
	l, err := DefaultLayout()
	if err != nil {
		t.Fatal(err)
	}
	if v, err := l.Settings(); err != nil || v.AgentTools {
		t.Fatalf("saved: %+v %v", v, err)
	}
	if code, _ = doJSON(t, srv.URL, "PUT", `{}`); code != http.StatusBadRequest {
		t.Fatalf("missing agentTools: %d", code)
	}
}

func doJSON(t *testing.T, base, method, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, base+"/api/phone/settings", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, strings.TrimSpace(string(b))
}

func TestServerConfigFollowsSetting(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	cfg, err := ServerConfig("/opt/argo/argo", map[string]string{"LOOM_RUN_ID": "r1"})
	if err != nil || cfg == nil || cfg["command"] != "/opt/argo/argo" {
		t.Fatalf("default config: %+v %v", cfg, err)
	}
	if got := cfg["args"].([]string); len(got) != 2 || got[0] != "phone" || got[1] != "mcp" {
		t.Fatalf("args: %v", got)
	}
	l, _ := DefaultLayout()
	if err := l.SaveSettings(Settings{AgentTools: false}); err != nil {
		t.Fatal(err)
	}
	if cfg, err = ServerConfig("/opt/argo/argo", nil); err != nil || cfg != nil {
		t.Fatalf("off still registers: %+v %v", cfg, err)
	}
}

func TestMCPToolsCoverTheLoop(t *testing.T) {
	names := map[string]bool{}
	for _, tool := range MCPTools() {
		names[tool["name"].(string)] = true
		desc := tool["description"].(string)
		if !strings.Contains(desc, "Mac") && !strings.Contains(desc, "手机") {
			t.Errorf("%s does not say where the phone is", tool["name"])
		}
	}
	for _, want := range []string{"phone_devices", "phone_screenshot", "phone_ui_tree", "phone_tap", "phone_swipe", "phone_text", "phone_key", "phone_shell", "phone_install", "phone_logcat"} {
		if !names[want] {
			t.Errorf("missing tool %s", want)
		}
	}
	if !strings.Contains(mcpInstructions, "等待 handbackInSec 秒再试") || !strings.Contains(mcpInstructions, "不要让用户重启") {
		t.Fatalf("MCP instructions do not explain takeover waits: %s", mcpInstructions)
	}
	for _, tool := range MCPTools() {
		if tool["name"] == "phone_devices" && !strings.Contains(tool["description"].(string), "handbackInSec") {
			t.Fatalf("phone_devices does not describe takeover: %v", tool)
		}
	}
}

func TestMCPTurnsArgumentsIntoOneAction(t *testing.T) {
	type capture struct {
		req Request
	}
	var got capture
	m := &MCP{Call: func(_ context.Context, req Request) (json.RawMessage, error) {
		got.req = req
		return json.RawMessage(`{"ok":true}`), nil
	}, Dir: "/agent/cwd"}
	r := m.call(context.Background(), "phone_tap", map[string]any{"x": float64(10), "y": float64(20), "serial": "abc"})
	if r["isError"] == true {
		t.Fatalf("tap: %v", r)
	}
	if got.req.Op != "tap" || got.req.X == nil || *got.req.X != 10 || got.req.Y == nil || *got.req.Y != 20 || got.req.Serial != "abc" {
		t.Fatalf("tap request: %+v", got.req)
	}
	m.call(context.Background(), "phone_swipe", map[string]any{"x1": float64(1), "y1": float64(2), "x2": float64(3), "y2": float64(4), "duration": float64(250)})
	if got.req.Op != "swipe" || *got.req.X1 != 1 || *got.req.Y2 != 4 || got.req.Duration != 250 {
		t.Fatalf("swipe request: %+v", got.req)
	}
	m.call(context.Background(), "phone_install", map[string]any{"path": "app.apk"})
	if got.req.Path != "/agent/cwd/app.apk" {
		t.Fatalf("install path: %q", got.req.Path)
	}
	m.call(context.Background(), "phone_logcat", map[string]any{"lines": float64(50)})
	if got.req.Op != "logcat" || got.req.Lines != 50 {
		t.Fatalf("logcat request: %+v", got.req)
	}
}

func TestMCPMapsErrors(t *testing.T) {
	m := &MCP{Call: func(_ context.Context, req Request) (json.RawMessage, error) {
		if req.Op == "devices" {
			return nil, &control.Error{Msg: "Mac 能力已关闭", Code: control.CodeDisconnected}
		}
		return nil, &control.Error{Msg: "x 应为整数", Code: control.CodeUsage}
	}}
	r := m.call(context.Background(), "phone_tap", map[string]any{"x": "no", "y": float64(1)})
	if r["isError"] != true || !strings.Contains(textOf(r), "参数错误") {
		t.Fatalf("usage: %v", r)
	}
	r = m.call(context.Background(), "phone_devices", map[string]any{})
	if r["isError"] != true || !strings.Contains(textOf(r), "手机当前不可用") {
		t.Fatalf("disconnected: %v", r)
	}
}

// An empty shell answer is a result, not an unreadable `{"output":""}`; the
// Agent needs to know the tool has no exit code.
// A phone without shell v2 has no exit code: an empty result says success is
// unknown and how to find out; with the exit code it says the command succeeded.
func TestMCPShellWithoutOutputSaysSo(t *testing.T) {
	for _, tc := range []struct {
		name, result string
		want, reject []string
	}{
		{"legacy phone", `{"output":"","exitKnown":false}`, []string{"没有输出", "不支持 shell v2", "成败未知", "echo rc=$?"}, []string{`{"output"`}},
		{"shell v2 phone", `{"output":"","exitKnown":true,"exit":0}`, []string{"没有输出", "退出码 0"}, []string{"echo rc=$?", "不支持 shell v2"}},
		{"stderr beside stdout", `{"output":"a\n","stderr":"warning: x\n","exitKnown":true,"exit":0}`, []string{"a\n", "stderr：\nwarning: x"}, []string{"不支持 shell v2"}},
		{"legacy phone with output", `{"output":"a\n","exitKnown":false}`, []string{"a\n", "不支持 shell v2", "从输出判断"}, nil},
	} {
		m := &MCP{Call: func(_ context.Context, _ Request) (json.RawMessage, error) { return json.RawMessage(tc.result), nil }}
		r := m.call(context.Background(), "phone_shell", map[string]any{"command": "true"})
		got := textOf(r)
		if r["isError"] == true {
			t.Fatalf("%s: %v", tc.name, r)
		}
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: result lacks %q:\n%s", tc.name, w, got)
			}
		}
		for _, w := range tc.reject {
			if strings.Contains(got, w) {
				t.Errorf("%s: result must not contain %q:\n%s", tc.name, w, got)
			}
		}
	}
}

// A silent input on a phone that cannot report exit codes is not a confirmed
// success; with exit codes it is plain.
func TestMCPInputResultSaysWhetherTheExitCodeIsKnown(t *testing.T) {
	if got := formatResult("tap", map[string]any{"ok": true, "output": "", "exitKnown": true, "exit": 0}); got != "完成" {
		t.Fatalf("v2 input: %q", got)
	}
	if got := formatResult("tap", map[string]any{"ok": true, "output": "", "exitKnown": false}); !strings.Contains(got, "不支持 shell v2") || !strings.Contains(got, "无法确认") {
		t.Fatalf("legacy input: %q", got)
	}
}

func textOf(r map[string]any) string {
	content, _ := r["content"].([]map[string]any)
	var parts []string
	for _, c := range content {
		if s, ok := c["text"].(string); ok {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "")
}

func TestMCPReturnsStructuredTakeoverError(t *testing.T) {
	m := &MCP{Call: func(_ context.Context, _ Request) (json.RawMessage, error) {
		return nil, &control.Error{Msg: "用户正在手动操作这台手机", Code: control.CodeFailed,
			Details: json.RawMessage(`{"active":true,"source":"pane_input","idleSec":42,"handbackInSec":258,"handback":"在手机窗格点「交还」"}`)}
	}}
	r := m.call(context.Background(), "phone_tap", map[string]any{"x": float64(1), "y": float64(2)})
	var out struct {
		Error    string `json:"error"`
		Takeover struct {
			Active        bool   `json:"active"`
			Source        string `json:"source"`
			IdleSec       int    `json:"idleSec"`
			HandbackInSec int    `json:"handbackInSec"`
			Handback      string `json:"handback"`
		} `json:"takeover"`
	}
	if r["isError"] != true || json.Unmarshal([]byte(textOf(r)), &out) != nil {
		t.Fatalf("structured error: %v", r)
	}
	if out.Error != "用户正在手动操作这台手机" || !out.Takeover.Active || out.Takeover.Source != "pane_input" ||
		out.Takeover.IdleSec != 42 || out.Takeover.HandbackInSec != 258 || out.Takeover.Handback == "" {
		t.Fatalf("structured error payload: %+v", out)
	}
}

func TestMCPFormatsDeviceTakeover(t *testing.T) {
	m := &MCP{Call: func(_ context.Context, _ Request) (json.RawMessage, error) {
		return json.RawMessage(`{"devices":[{"serial":"R1","model":"Pixel","android":"15","state":"device","takeover":{"active":true,"idleSec":42,"handbackInSec":258}}]}`), nil
	}}
	r := m.call(context.Background(), "phone_devices", map[string]any{})
	for _, want := range []string{`"active":true`, `"idleSec":42`, `"handbackInSec":258`} {
		if !strings.Contains(textOf(r), want) {
			t.Fatalf("device result missing %s: %s", want, textOf(r))
		}
	}
}

func TestScreenshotToolReturnsImage(t *testing.T) {
	// 1×1 transparent PNG.
	const png1 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="
	m := &MCP{Call: func(_ context.Context, _ Request) (json.RawMessage, error) {
		return json.RawMessage(`{"image":"` + png1 + `","format":"png","deviceWidth":100,"deviceHeight":200,"width":1,"height":2,"scale":100}`), nil
	}}
	r := m.call(context.Background(), "phone_screenshot", map[string]any{})
	if r["isError"] == true {
		t.Fatalf("screenshot: %v", r)
	}
	content, _ := r["content"].([]map[string]any)
	if len(content) != 2 || content[0]["type"] != "image" || content[0]["mimeType"] != "image/png" {
		t.Fatalf("content: %v", r)
	}
	text := textOf(r)
	for _, want := range []string{"设备分辨率 100×200", "图片 1×2", "k=100.0000", "设备坐标 = 图片坐标 × k"} {
		if !strings.Contains(text, want) {
			t.Fatalf("screenshot text missing %q: %s", want, text)
		}
	}
}

func TestScreenshotToolAcceptsJPEG(t *testing.T) {
	jpeg1 := "/9j/4AAQSkZJRgABAQAAAQABAAD/2wBDAP//////////////////////////////////////////////////////////////////////////////////////2wBDAf//////////////////////////////////////////////////////////////////////////////////////wAARCAABAAEDASIAAhEBAxEB/8QAFQABAQAAAAAAAAAAAAAAAAAAAAX/xAAUEAEAAAAAAAAAAAAAAAAAAAAA/9oADAMBAAIQAxAAAAF//8QAFBABAAAAAAAAAAAAAAAAAAAAAP/aAAgBAQABBQJ//8QAFBEBAAAAAAAAAAAAAAAAAAAAAP/aAAgBAwEBPwF//8QAFBEBAAAAAAAAAAAAAAAAAAAAAP/aAAgBAgEBPwF//8QAFBABAAAAAAAAAAAAAAAAAAAAAP/aAAgBAQAGPwJ//8QAFBABAAAAAAAAAAAAAAAAAAAAAP/aAAgBAQABPyF//9oADAMBAAIAAwAAABD/xAAUEQEAAAAAAAAAAAAAAAAAAAAA/9oACAEDAQE/EH//xAAUEQEAAAAAAAAAAAAAAAAAAAAA/9oACAECAQE/EH//xAAUEAEAAAAAAAAAAAAAAAAAAAAA/9oACAEBAAE/EH//2Q=="
	m := &MCP{Call: func(_ context.Context, _ Request) (json.RawMessage, error) {
		return json.RawMessage(`{"image":"` + jpeg1 + `","format":"jpeg","deviceWidth":100,"deviceHeight":100,"width":10,"height":10,"scale":10}`), nil
	}}
	r := m.call(context.Background(), "phone_screenshot", map[string]any{})
	content, _ := r["content"].([]map[string]any)
	if r["isError"] == true || len(content) != 2 || content[0]["mimeType"] != "image/jpeg" {
		t.Fatalf("jpeg content: %v", r)
	}
}

func TestNormalizeKeyAndExplain(t *testing.T) {
	for in, want := range map[string]string{"back": "KEYCODE_BACK", "KEYCODE_HOME": "KEYCODE_HOME", "4": "4", "volume_up": "KEYCODE_VOLUME_UP"} {
		got, err := normalizeKey(in)
		if err != nil || got != want {
			t.Errorf("%q -> %q %v", in, got, err)
		}
	}
	if _, err := normalizeKey("a b"); err == nil {
		t.Fatal("bad key accepted")
	}
	err := explain(&control.Error{Msg: "这台远程的「Mac 能力」没有开启", Code: control.CodeDisconnected})
	if !strings.Contains(err.Error(), "打开「Mac 能力」") {
		t.Fatalf("explain: %v", err)
	}
	err = explain(&control.Error{Msg: "adb 版本不一致：远程 40，Mac 41", Code: control.CodeFailed})
	if !strings.Contains(err.Error(), "argo adb install") {
		t.Fatalf("version hint: %v", err)
	}
	err = explain(&control.Error{Msg: "手机未授权", Code: control.CodeDisconnected})
	if !strings.Contains(err.Error(), "允许 USB 调试") {
		t.Fatalf("unauthorized hint: %v", err)
	}
}

func TestExplainStepsAndNoDeviceOutputMatching(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"mac adb missing", &control.Error{Msg: "Mac 上没有找到 adb", Code: control.CodeFailed}, "Android platform-tools"},
		{"mac adb server down", &control.Error{Msg: "Mac 上的 adb server 没有响应（i/o timeout）", Code: control.CodeFailed}, "启动 adb server"},
		{"mac refused", &control.Error{Msg: "Mac 拒绝打开手机通道：Mac 上没有打开通道 adb", Code: control.CodeFailed}, "允许这台远程使用手机通道"},
		{"client not connected", &control.Error{Msg: "Argo 客户端未连接，手机不可用", Code: control.CodeDisconnected}, "Argo 已连接这台远程"},
	}
	for _, tc := range cases {
		if got := explain(tc.err).Error(); !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q missing %q", tc.name, got, tc.want)
		}
	}
	// The device's own words are never pattern-matched: a ROM saying
	// 「未授权」 during an install must not produce the USB-debugging hint.
	de := &channel.DeviceOutputError{
		Summary: "安装失败",
		Hint:    "检查 APK 与设备是否兼容。",
		Output:  "INSTALL_FAILED_VERIFICATION_FAILURE 未授权 离线",
	}
	got := explain(de).Error()
	if !strings.Contains(got, "检查 APK 与设备是否兼容") {
		t.Fatalf("device hint lost: %s", got)
	}
	if strings.Contains(got, "允许 USB 调试") || strings.Contains(got, "重新插拔 USB") {
		t.Fatalf("device output was matched as a state: %s", got)
	}
	if i, j := strings.Index(got, "检查 APK"), strings.Index(got, "设备输出"); i < 0 || j < i {
		t.Fatalf("device output is not a separate later paragraph: %s", got)
	}
}

func TestTimeoutErrorIsChineseAndNamesTheSeconds(t *testing.T) {
	err := opError(context.DeadlineExceeded, 60*time.Second)
	if !strings.Contains(err.Error(), "手机操作超时（60 秒）") {
		t.Fatalf("timeout: %v", err)
	}
}

func TestInputValidation(t *testing.T) {
	if _, err := normalizeKey("KEYCODE_BACK; X"); err == nil {
		t.Fatal("a keyevent argument escaped the character check")
	}
	if _, err := normalizeKey("KEYCODE_"); err == nil {
		t.Fatal("empty KEYCODE_ accepted")
	}
	if _, err := inputTextService(strings.Repeat("a", 70000)); err == nil || !strings.Contains(err.Error(), strconv.Itoa(channel.MaxCommandBytes)) {
		t.Fatalf("oversized service string: %v", err)
	}
	if err := validate(Request{Op: "text", Text: strings.Repeat("a", 4097)}); err == nil || !strings.Contains(err.Error(), "4096") {
		t.Fatalf("oversized text: %v", err)
	}
	// A bad argument is rejected before the channel is opened: Controls is
	// nil here, so reaching socket() would return a disconnected error.
	svc := &Service{}
	if _, err := svc.do(context.Background(), Request{Op: "text", Text: "你好"}); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("non-ASCII text reached the channel: %v", err)
	}
	if _, err := svc.do(context.Background(), Request{Op: "nope"}); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("unknown op reached the channel: %v", err)
	}
}

func TestValidateAPKMagic(t *testing.T) {
	dir := t.TempDir()
	notAPK := dir + "/x.apk"
	os.WriteFile(notAPK, []byte("not a zip"), 0600)
	if err := validate(Request{Op: "install", Path: notAPK}); err == nil || !strings.Contains(err.Error(), "ZIP 魔数") {
		t.Fatalf("non-ZIP accepted: %v", err)
	}
	apk := dir + "/y.apk"
	os.WriteFile(apk, []byte("PK\x03\x04payload"), 0600)
	if err := validate(Request{Op: "install", Path: apk}); err != nil {
		t.Fatalf("valid APK rejected: %v", err)
	}
}

// FT68-02: the server reports its client's initialize (「已连上」).
func TestMCPReportsConnected(t *testing.T) {
	t.Parallel()
	n := 0
	m := &MCP{Version: "test", Connected: func() { n++ }}
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n")
	if err := m.Serve(context.Background(), in, io.Discard); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("Connected ran %d times", n)
	}
}
