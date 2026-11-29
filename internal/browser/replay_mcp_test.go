package browser

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMCPReplay(t *testing.T) {
	dir := t.TempDir()
	b, _ := json.Marshal(replayDemo())
	os.WriteFile(filepath.Join(dir, "demo.json"), b, 0600)
	calls := 0
	m := &MCP{Dir: dir, Call: func(_ context.Context, p Params) (json.RawMessage, error) {
		calls++
		var a ReplayArgs
		json.Unmarshal(p.Args, &a)
		if p.Op != "replay" || p.Tab != "t2" || a.From != 3 || a.To != 4 || a.Vars["password"] != "secret" || !a.DryRun {
			t.Errorf("%+v %+v", p, a)
		}
		return json.RawMessage(`{"ok":false,"results":[{"step":3,"ok":false,"description":"点击 button 登录","error":"第 3 步 点击 button 登录 失败：找不到元素","diff":"+ 提示"}]}`), nil
	}}
	text, isErr := direct(t, m, "browser_replay", map[string]any{"path": "demo.json", "from": 3.0, "to": 4.0, "vars": map[string]any{"password": "secret"}, "dryRun": true, "tab": "t2"})
	if !isErr || !strings.Contains(text, "第 3 步") || !strings.Contains(text, "快照 diff") || calls != 1 {
		t.Fatal(text, isErr, calls)
	}
	text, isErr = direct(t, m, "browser_replay", map[string]any{"path": "demo.json"})
	if !isErr || !strings.HasPrefix(text, "参数错误：缺少演示变量") || calls != 1 {
		t.Fatal(text, isErr, calls)
	}
	// FT127-02: a library reference goes to loomd as is.
	m.Call = func(_ context.Context, p Params) (json.RawMessage, error) {
		var a ReplayArgs
		json.Unmarshal(p.Args, &a)
		if a.Ref != "demo:d1234abcd" || len(a.Demo.Steps) != 0 || a.Vars["password"] != "s" {
			t.Errorf("ref %+v", a)
		}
		return json.RawMessage(`{"ok":true,"results":[]}`), nil
	}
	if text, isErr = direct(t, m, "browser_replay", map[string]any{"path": "demo:d1234abcd", "vars": map[string]any{"password": "s"}}); isErr {
		t.Fatal(text)
	}
}
