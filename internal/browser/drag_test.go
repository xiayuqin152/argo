package browser

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// v1.42: drag @eA (to @eB [offset x,y] | by dx,dy).
func TestDragArgs(t *testing.T) {
	for _, tc := range []struct{ args, want string }{
		{`{"ref":"@e1","to":"@f2e7"}`, `{"ref":"e1","to":"f2e7"}`},
		{`{"ref":"e1","to":"ref=e7","offset":[10,-4],"timeout":0}`, `{"offset":[10,-4],"ref":"e1","timeout":0,"to":"e7"}`},
		{`{"ref":"f1e1","by":[150,0],"diff":true}`, `{"by":[150,0],"diff":true,"ref":"f1e1"}`},
	} {
		got, err := checkArgs("drag", ops["drag"], json.RawMessage(tc.args))
		b, _ := json.Marshal(got)
		if err != nil || string(b) != tc.want {
			t.Errorf("drag %s → %s %v", tc.args, b, err)
		}
	}
	for _, tc := range []struct{ args, msg string }{
		{`{"to":"e1"}`, "drag 需要起点元素 ref"},
		{`{"ref":"e1"}`, "drag 需要终点"},
		{`{"ref":"e1","to":"e2","by":[1,2]}`, "to 和 by 只能用一个"},
		{`{"ref":"e1","by":[1,2],"offset":[1,1]}`, "offset 只和 to 一起用"},
		{`{"ref":"e1","by":[1]}`, "by 应为 x,y 两个数"},
		{`{"ref":"e1","by":[1,"2"]}`, "by 应为 x,y 两个数"},
		{`{"ref":"e1","to":"e2","offset":[1,1e9]}`, "offset 应为 x,y 两个数"},
		{`{"ref":"e1","to":"10,20"}`, "终点应为元素 ref"},
		{`{"ref":"e1","by":[1,2],"x":3}`, `drag 不接受参数 "x"`},
	} {
		_, err := checkArgs("drag", ops["drag"], json.RawMessage(tc.args))
		if err == nil || !strings.Contains(err.Error(), tc.msg) || exitCode(err) != 2 {
			t.Errorf("drag %s → %v (want %q, exit 2)", tc.args, err, tc.msg)
		}
	}
	if ops["drag"].readOnly {
		t.Fatal("drag is a write")
	}
}

// drag reaches the Mac host with normalized refs (frame refs too).
func TestBrokerDrag(t *testing.T) {
	e := newBrokerEnv(t)
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	f.grant("w1")
	tab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://a.test/", false)
	done := make(chan error, 1)
	go func() {
		_, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "drag", Tab: tab.ID, Args: json.RawMessage(`{"ref":"@f2e15","to":"@e3","offset":[5,6]}`)})
		done <- err
	}()
	cmd := f.nextCommand()
	if cmd.Op != "drag" || cmd.Args["ref"] != "f2e15" || cmd.Args["to"] != "e3" {
		t.Fatalf("drag command %+v", cmd)
	}
	f.reply(idOf(t, cmd), map[string]any{"method": "pointer", "from": map[string]any{"x": 1, "y": 2}, "to": map[string]any{"x": 3, "y": 4}})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestFormatDrag(t *testing.T) {
	pt := func(x, y float64) map[string]any { return map[string]any{"x": x, "y": y} }
	for _, tc := range []struct {
		out  map[string]any
		want string
	}{
		{map[string]any{"method": "pointer", "from": pt(10.2, 20), "to": pt(160.6, 20)}, "已拖动（真实鼠标事件）10,20 → 161,20"},
		{map[string]any{"method": "html5-synthetic", "started": true, "accepted": true, "dropped": true, "target": `- region "回收站" [ref=e9]`, "from": pt(1, 2), "to": pt(3, 4)},
			`已拖放（脚本合成的 HTML5 拖放事件，isTrusted 为 false） 1,2 → 3,4，页面接受了放下：- region "回收站" [ref=e9]`},
		{map[string]any{"method": "html5-synthetic", "started": true, "accepted": false, "dropped": false, "from": pt(1, 2), "to": pt(3, 4)},
			"已拖放（脚本合成的 HTML5 拖放事件，isTrusted 为 false） 1,2 → 3,4，终点元素不接受放下（dragover 未调用 preventDefault）"},
		{map[string]any{"method": "html5-synthetic", "switched": true, "started": false},
			"已拖放（页面在按下时启用了原生拖放，改用脚本合成的 HTML5 拖放事件，isTrusted 为 false）：页面取消了 dragstart，没有开始拖动"},
	} {
		if got := Format("drag", tc.out); got != tc.want+"\n" {
			t.Errorf("got %q\nwant %q", got, tc.want)
		}
	}
}

func TestMCPDrag(t *testing.T) {
	var got []Params
	m := &MCP{Call: func(_ context.Context, p Params) (json.RawMessage, error) {
		got = append(got, p)
		return json.RawMessage(`{"method":"pointer","from":{"x":1,"y":2},"to":{"x":3,"y":4}}`), nil
	}}
	text, isErr := direct(t, m, "browser_drag", map[string]any{"ref": "@e1", "by": []any{2.0, 2.0}, "tab": "t3"})
	if isErr || text != "已拖动（真实鼠标事件）1,2 → 3,4\n" {
		t.Fatalf("drag %q %v", text, isErr)
	}
	if got[0].Op != "drag" || got[0].Tab != "t3" || string(got[0].Args) != `{"by":[2,2],"ref":"@e1"}` {
		t.Fatalf("drag params %+v %s", got[0], got[0].Args)
	}
	for _, tool := range MCPTools() {
		if tool["name"] == "browser_drag" {
			props := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
			for _, k := range []string{"ref", "to", "offset", "by", "timeout", "snapshot", "diff", "tab"} {
				if props[k] == nil {
					t.Errorf("browser_drag lacks %s", k)
				}
			}
			return
		}
	}
	t.Fatal("no browser_drag")
}
