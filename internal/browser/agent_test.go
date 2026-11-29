package browser

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// openTab opens an Agent tab for run r1 in w1 through the fake host.
func openTab(t *testing.T, e *brokerEnv, f *fakeHost) string {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "open", Args: json.RawMessage(`{"url":"https://example.com/"}`)})
		done <- err
	}()
	cmd := f.nextCommand()
	f.reply(f.commandID(cmd), map[string]any{"tabState": map[string]any{"url": "https://example.com/", "title": "Example", "seq": 1}})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	return messageTabID(cmd.Tab)
}

func TestBrokerUploadSendsCheckedFiles(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	var seen []string
	e.h.opts.Upload = func(_ context.Context, c Caller, paths []string) ([]UploadFile, error) {
		if c.WS != "w1" || c.Run != "r1" {
			t.Errorf("caller %+v", c)
		}
		seen = paths
		if strings.Contains(paths[0], "outside") {
			return nil, fault(403, "forbidden", "只能上传 workspace 或 Agent 当前目录里的文件："+paths[0])
		}
		return []UploadFile{{Path: paths[0], Name: "a.png", Size: 3, Terminal: "t9"}}, nil
	}
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	f.grant("w1")
	tab := openTab(t, e, f)
	done := make(chan error, 1)
	go func() {
		_, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "upload", Args: json.RawMessage(`{"ref":"@e3","paths":["/w/a.png"]}`)})
		done <- err
	}()
	cmd := f.nextCommand()
	if cmd.Op != "upload" || messageTabID(cmd.Tab) != tab || cmd.Args["ref"] != "e3" || cmd.Args["paths"] != nil {
		t.Fatalf("upload command %+v", cmd)
	}
	files, _ := json.Marshal(cmd.Args["files"])
	if string(files) != `[{"name":"a.png","path":"/w/a.png","size":3,"terminal":"t9"}]` {
		t.Fatalf("files %s", files)
	}
	if cmd.DeadlineMS != uploadTimeout.Milliseconds() {
		t.Fatalf("deadline %d", cmd.DeadlineMS)
	}
	f.reply(f.commandID(cmd), map[string]any{"files": []string{"a.png"}, "via": "input"})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || seen[0] != "/w/a.png" {
		t.Fatalf("paths %v", seen)
	}
	_, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "upload", Args: json.RawMessage(`{"paths":["/outside/x"]}`)})
	if err == nil || exitCode(err) != 1 || !strings.Contains(err.Error(), "只能上传") {
		t.Fatalf("outside path: %v", err)
	}
	for _, args := range []string{`{"paths":[]}`, `{"paths":["rel/x"]}`, `{"ref":"e1"}`, `{"paths":["/a","/b","/c","/d","/e","/f","/g","/h","/i","/j","/k"]}`} {
		if _, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "upload", Args: json.RawMessage(args)}); err == nil || exitCode(err) != 2 {
			t.Errorf("upload %s: %v", args, err)
		}
	}
}

func TestBrokerDialogArgs(t *testing.T) {
	t.Parallel()
	for _, args := range []string{`{}`, `{"action":"accept"}`, `{"action":"accept","text":"张三"}`, `{"action":"dismiss","diff":true}`} {
		if _, err := checkArgs("dialog", ops["dialog"], json.RawMessage(args)); err != nil {
			t.Errorf("dialog %s: %v", args, err)
		}
	}
	for _, args := range []string{`{"action":"ok"}`, `{"action":null}`, `{"text":"x"}`, `{"action":"dismiss","text":"x"}`} {
		if _, err := checkArgs("dialog", ops["dialog"], json.RawMessage(args)); err == nil {
			t.Errorf("dialog %s accepted", args)
		}
	}
	if ops["dialog"].readOnly || ops["upload"].readOnly {
		t.Error("dialog/upload are writes")
	}
}

func TestFormatDialogs(t *testing.T) {
	t.Parallel()
	got := Format("click", map[string]any{"page": map[string]any{"url": "u", "title": "t"},
		"dialog": map[string]any{"kind": "confirm", "message": "确定删除？"}})
	if got != "已点击\n页面（未导航）：t  u\n页面弹出 confirm 对话框「确定删除？」，等待 Agent 处理（argo browser dialog accept|dismiss）\n" {
		t.Errorf("click %q", got)
	}
	if got := Format("dialog", map[string]any{"dialog": nil}); got != "没有待处理的对话框\n" {
		t.Errorf("status %q", got)
	}
	if got := Format("dialog", map[string]any{"dialog": map[string]any{"kind": "prompt", "message": "名字", "defaultPrompt": "无名"}}); !strings.Contains(got, "accept --text 回答，默认值「无名」") {
		t.Errorf("prompt %q", got)
	}
	if got := Format("dialog", map[string]any{"handled": "accept", "answered": map[string]any{"kind": "confirm"}, "page": map[string]any{"url": "u", "title": "t", "navigated": true}}); got != "已确认对话框\n页面（已导航）：t  u\n" {
		t.Errorf("accept %q", got)
	}
	if got := Format("upload", map[string]any{"files": []any{"a.png"}, "page": map[string]any{"url": "u", "title": "t"}}); got != "已选择文件 [\"a.png\"]\n页面（未导航）：t  u\n" {
		t.Errorf("upload %q", got)
	}
}
