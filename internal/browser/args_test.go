package browser

import (
	"encoding/json"
	"testing"
)

func TestActionArgs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		op, args, want string
	}{
		{"click", `{"ref":"@f2e31","timeout":0}`, `{"ref":"f2e31","timeout":0}`},
		{"hover", `{"ref":"e1","timeout":120000}`, `{"ref":"e1","timeout":120000}`},
		{"press", `{"key":"Enter","ref":"ref=e9"}`, `{"key":"Enter","ref":"e9"}`},
		{"fill", `{"ref":"e1","text":"","timeout":2500}`, `{"ref":"e1","text":"","timeout":2500}`},
		{"reload", `{"hard":true,"diff":true}`, `{"diff":true,"hard":true}`},
		{"reload", `{"hard":false}`, `{"hard":false}`},
	} {
		got, err := checkArgs(tc.op, ops[tc.op], json.RawMessage(tc.args))
		b, _ := json.Marshal(got)
		if err != nil || string(b) != tc.want {
			t.Errorf("%s %s → %s %v", tc.op, tc.args, b, err)
		}
	}
	for _, tc := range []struct{ op, args string }{
		{"click", `{"ref":"e1","timeout":-1}`},
		{"click", `{"ref":"e1","timeout":"5s"}`},
		{"select", `{"ref":"e1","value":"a","timeout":600001}`},
		{"click", `{"ref":"g1e1"}`},
		{"type", `{"text":"a","timeout":10}`},
		{"reload", `{"hard":"true"}`},
		{"reload", `{"hard":1}`},
		{"reload", `{"hard":null}`},
		{"back", `{"hard":true}`},
	} {
		if _, err := checkArgs(tc.op, ops[tc.op], json.RawMessage(tc.args)); err == nil {
			t.Errorf("%s %s accepted", tc.op, tc.args)
		}
	}
}

func TestFeedbackArgs(t *testing.T) {
	t.Parallel()
	if _, err := checkArgs("click", ops["click"], json.RawMessage(`{"ref":"e1","diff":true}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := checkArgs("goto", ops["goto"], json.RawMessage(`{"url":"https://a.test","snapshot":true}`)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ op, args string }{
		{"click", `{"ref":"e1","diff":true,"snapshot":true}`},
		{"type", `{"text":"a","diff":"yes"}`},
		{"eval", `{"script":"1","diff":true}`},
	} {
		if _, err := checkArgs(tc.op, ops[tc.op], json.RawMessage(tc.args)); err == nil {
			t.Errorf("%s %s accepted", tc.op, tc.args)
		}
	}
}

func TestFormatWriteFeedback(t *testing.T) {
	t.Parallel()
	out := map[string]any{"x": 10.0, "y": 20.0,
		"page":     map[string]any{"url": "https://a.test/done", "title": "完成", "navigated": true},
		"snapshot": "[与上次快照相比：+1 -0 行]\n+ - heading \"完成\" [level=1] [ref=e9]\n"}
	want := "已点击\n页面（已导航）：完成  https://a.test/done\n[与上次快照相比：+1 -0 行]\n+ - heading \"完成\" [level=1] [ref=e9]\n"
	if got := Format("click", out); got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
	fill := Format("fill", map[string]any{"value": "张三", "page": map[string]any{"url": "u", "title": "t", "navigated": false, "loading": true}})
	if fill != "已填写，当前值：张三\n页面（未导航，仍在加载）：t  u\n" {
		t.Errorf("fill %q", fill)
	}
}

func TestSnapshotAndFindArgs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ op, args, want string }{
		{"snapshot", `{"diff":true,"viewport":true,"max":200,"root":"@e5"}`, `{"diff":true,"max":200,"root":"e5","viewport":true}`},
		{"find", `{"role":"button","name":"提交","exact":true,"limit":5}`, `{"exact":true,"limit":5,"name":"提交","role":"button"}`},
		{"find", `{"label":"姓名","root":"ref=f1e2"}`, `{"label":"姓名","root":"f1e2"}`},
		{"find", `{"testId":"save"}`, `{"testId":"save"}`},
	} {
		got, err := checkArgs(tc.op, ops[tc.op], json.RawMessage(tc.args))
		b, _ := json.Marshal(got)
		if err != nil || string(b) != tc.want {
			t.Errorf("%s %s → %s %v", tc.op, tc.args, b, err)
		}
	}
	for _, tc := range []struct{ op, args string }{
		{"snapshot", `{"max":0}`},
		{"snapshot", `{"max":1.5}`},
		{"snapshot", `{"root":"div"}`},
		{"snapshot", `{"viewport":"yes"}`},
		{"find", `{}`},
		{"find", `{"role":"button","text":"x"}`},
		{"find", `{"name":"提交"}`},
		{"find", `{"role":"Button!"}`},
		{"find", `{"text":"  "}`},
		{"find", `{"text":"a","limit":500}`},
	} {
		if _, err := checkArgs(tc.op, ops[tc.op], json.RawMessage(tc.args)); err == nil {
			t.Errorf("%s %s accepted", tc.op, tc.args)
		}
	}
	if !ops["find"].readOnly {
		t.Error("find must stay available while the user has taken the tab over")
	}
}

func TestFormatFind(t *testing.T) {
	t.Parallel()
	out := map[string]any{"total": 3.0, "selector": "internal:role=button", "matches": []any{
		map[string]any{"ref": "e1", "line": `- button "保存" [ref=e1]`},
		map[string]any{"ref": "f1e2", "line": `- button "保存草稿" [ref=f1e2]`},
	}}
	want := "- button \"保存\" [ref=e1]\n- button \"保存草稿\" [ref=f1e2]\n[共 3 个匹配，只列出前 2 个；用 --limit、--exact 或 --root 缩小范围]\n"
	if got := Format("find", out); got != want {
		t.Errorf("got %q", got)
	}
	if got := Format("find", map[string]any{"total": 0.0, "selector": `internal:text="x"i`, "matches": []any{}}); got != "没有匹配的元素（internal:text=\"x\"i）\n" {
		t.Errorf("empty %q", got)
	}
}

func TestObserveArgsAndFormat(t *testing.T) {
	t.Parallel()
	if _, err := checkArgs("network", ops["network"], json.RawMessage(`{"failed":true,"filter":"/api/","since":12,"limit":20}`)); err != nil {
		t.Fatal(err)
	}
	for _, args := range []string{`{"since":-1}`, `{"since":1.5}`, `{"limit":0}`, `{"errors":"y"}`} {
		if _, err := checkArgs("console", ops["console"], json.RawMessage(args)); err == nil {
			t.Errorf("console %s accepted", args)
		}
	}
	if !ops["console"].readOnly || !ops["network"].readOnly {
		t.Error("console/network must stay readable during takeover")
	}
	got := Format("network", map[string]any{"last": 9.0, "total": 3.0, "dropped": 0.0, "entries": []any{
		map[string]any{"seq": 8.0, "at": "bad", "method": "GET", "url": "https://a.test/api?token=***", "status": 200.0, "contentType": "application/json", "size": 17.0, "duration": 35.0},
		map[string]any{"seq": 9.0, "at": "bad", "method": "POST", "url": "https://a.test/save", "status": 0.0, "error": "TypeError", "duration": 3.0},
	}})
	want := "#8 bad GET 200 application/json 17B 35ms https://a.test/api?token=***\n#9 bad POST 失败(TypeError) 3ms https://a.test/save\n" +
		"失败汇总：网络错误 ×1（a.test），耗时 ≤300ms：页面层看不到具体原因（WebKit 统一报 TypeError / Load failed）；这么快失败通常是 DNS 解析失败、连接被拒、证书错误，或被跨域/拦截策略挡下（推测）\n" +
		"[最新序号 9；下次加 --since 9 只看新的；共 3 条匹配，只列出最新 2 条]\n"
	if got != want {
		t.Errorf("got %q", got)
	}
	click := Format("click", map[string]any{"page": map[string]any{"url": "u", "title": "t", "navigated": false}, "consoleErrors": 2.0, "consoleSince": 41.0})
	if click != "已点击\n页面（未导航）：t  u\n动作期间新增 2 条 console 错误（argo browser console --errors --since 41）\n" {
		t.Errorf("click %q", click)
	}
}
