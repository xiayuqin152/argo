package browser

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// v1.42: iframe refs (f2e15), find --frame and scroll @eN.
func TestFrameArgs(t *testing.T) {
	for _, tc := range []struct{ op, args, want string }{
		{"find", `{"role":"button","frame":"f2"}`, `{"frame":"f2","role":"button"}`},
		{"find", `{"text":"登录","frame":"@f12"}`, `{"frame":"f12","text":"登录"}`},
		{"scroll", `{"ref":"@f3e9","dx":0,"dy":200}`, `{"dx":0,"dy":200,"ref":"f3e9"}`},
		{"click", `{"ref":"ref=f3e9"}`, `{"ref":"f3e9"}`},
	} {
		got, err := checkArgs(tc.op, ops[tc.op], json.RawMessage(tc.args))
		b, _ := json.Marshal(got)
		if err != nil || string(b) != tc.want {
			t.Errorf("%s %s → %s %v", tc.op, tc.args, b, err)
		}
	}
	for _, tc := range []struct{ op, args, msg string }{
		{"find", `{"role":"button","frame":"main"}`, "--frame 应为 f2 这样的 frame 名"},
		{"find", `{"role":"button","frame":"f2","root":"e1"}`, "--frame 和 --root 只能用一个"},
		{"scroll", `{"ref":"x1","dx":0,"dy":1}`, "元素 ref 应形如"},
	} {
		_, err := checkArgs(tc.op, ops[tc.op], json.RawMessage(tc.args))
		if err == nil || !strings.Contains(err.Error(), tc.msg) || exitCode(err) != 2 {
			t.Errorf("%s %s → %v (want %q, exit 2)", tc.op, tc.args, err, tc.msg)
		}
	}
	if !ops["find"].readOnly {
		t.Fatal("find stays read-only")
	}
}

// Frame refs reach the Mac host as normalized args; the host's stale-frame
// error comes back with its message (code mapped to failed).
func TestBrokerFrameRefsAndStaleFrameError(t *testing.T) {
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	f.grant("w1")
	tab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://a.test/", false)
	done := make(chan error, 1)

	go func() {
		_, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "click", Tab: tab.ID, Args: json.RawMessage(`{"ref":"@f2e15"}`)})
		done <- err
	}()
	cmd := f.nextCommand()
	if cmd.Args["ref"] != "f2e15" {
		t.Fatalf("click ref %v", cmd.Args)
	}
	f.send(map[string]any{"type": "reply", "id": idOf(t, cmd), "ok": false, "code": "frame_reloaded", "error": "@f2e15 所在的 iframe 已重新加载，请重新 snapshot"})
	err := <-done
	if err == nil || err.Error() != "@f2e15 所在的 iframe 已重新加载，请重新 snapshot" || exitCode(err) != 1 {
		t.Fatalf("stale frame error %v", err)
	}

	go func() {
		_, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "find", Tab: tab.ID, Args: json.RawMessage(`{"role":"button","frame":"f2"}`)})
		done <- err
	}()
	cmd = f.nextCommand()
	if cmd.Op != "find" || cmd.Args["frame"] != "f2" {
		t.Fatalf("find command %+v", cmd)
	}
	f.reply(idOf(t, cmd), map[string]any{"matches": []any{}, "total": 0})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestFormatFrames(t *testing.T) {
	find := Format("find", map[string]any{"matches": []any{map[string]any{"line": `- button "登录" [ref=f2e3]`}}, "total": 1.0,
		"frameErrors": []any{map[string]any{"frame": "f4", "error": "frame 已变化"}}})
	if find != "- button \"登录\" [ref=f2e3]\n[这些 frame 没能查找：f4（frame 已变化）]\n" {
		t.Errorf("find %q", find)
	}
	console := Format("console", map[string]any{"entries": []any{
		map[string]any{"seq": 3.0, "level": "error", "text": "框内出错", "frame": "f2", "frameURL": "https://sso.test/login"},
		map[string]any{"seq": 4.0, "level": "log", "text": "无名", "frameURL": "https://x.test/"},
		map[string]any{"seq": 5.0, "level": "log", "text": "主框架"},
		map[string]any{"seq": 6.0, "level": "error", "text": "TypeError: x", "stack": "f@https://a.test/app.js:1:2\ng@https://a.test/app.js:3:4"},
	}, "last": 6.0})
	// FT119-01: an error's stack follows it, indented.
	for _, want := range []string{"#3  [error] [f2] 框内出错", "#4  [log] [frame https://x.test/] 无名", "#5  [log] 主框架",
		"#6  [error] TypeError: x\n    f@https://a.test/app.js:1:2\n    g@https://a.test/app.js:3:4\n"} {
		if !strings.Contains(console, want) {
			t.Errorf("console %q lacks %q", console, want)
		}
	}
	// FT119-02: a failed response's body head follows its line, indented.
	network := Format("network", map[string]any{"entries": []any{
		map[string]any{"seq": 7.0, "method": "POST", "url": "http://localhost:3000/api/save", "status": 500.0, "body": "{\"error\":\"字段 name 不能为空\"}\ntrace line"},
	}, "last": 7.0})
	if !strings.Contains(network, "POST 500") || !strings.Contains(network, "\n    响应：{\"error\":\"字段 name 不能为空\"}\n    trace line\n") {
		t.Errorf("network %q", network)
	}
	if d := dialogLine(map[string]any{"kind": "alert", "message": "hi", "frameURL": "https://pay.test/"}); !strings.Contains(d, "alert 对话框（来自 iframe https://pay.test/）「hi」") {
		t.Errorf("dialog %q", d)
	}
	scroll := Format("scroll", map[string]any{"scroll": map[string]any{"x": 0.0, "y": 120.0, "scroller": "div.list 300×200"}})
	if !strings.HasPrefix(scroll, "已滚动（div.list 300×200），当前滚动位置 0,120\n") {
		t.Errorf("scroll %q", scroll)
	}
}

func TestMCPFrameArgs(t *testing.T) {
	var got []Params
	m := &MCP{Call: func(_ context.Context, p Params) (json.RawMessage, error) {
		got = append(got, p)
		return json.RawMessage(`{}`), nil
	}}
	direct(t, m, "browser_find", map[string]any{"role": "button", "frame": "f2"})
	direct(t, m, "browser_scroll", map[string]any{"ref": "f2e1", "dx": 0.0, "dy": 50.0})
	if string(got[0].Args) != `{"frame":"f2","role":"button"}` || string(got[1].Args) != `{"dx":0,"dy":50,"ref":"f2e1"}` {
		t.Fatalf("find/scroll %s %s", got[0].Args, got[1].Args)
	}
}
