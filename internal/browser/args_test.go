package browser

import (
	"encoding/json"
	"strings"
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

func TestScreenshotWidescreenArgs(t *testing.T) {
	t.Parallel()
	maxHide := make([]string, 20)
	for i := range maxHide {
		maxHide[i] = ".s"
	}
	maxHideJSON, _ := json.Marshal(maxHide)
	tooManyHideJSON, _ := json.Marshal(append(maxHide, ".extra"))
	exact500, _ := json.Marshal([]string{strings.Repeat("a", 500)})
	over500, _ := json.Marshal([]string{strings.Repeat("a", 501)})
	exact2000, _ := json.Marshal(strings.Repeat("b", 2000))
	over2000, _ := json.Marshal(strings.Repeat("b", 2001))
	exact4096, _ := json.Marshal("/" + strings.Repeat("p", 4095))
	over4096, _ := json.Marshal("/" + strings.Repeat("p", 4096))

	for _, tc := range []struct {
		args, want string
	}{
		{`{"width":320}`, `{"width":320}`},
		{`{"width":3840}`, `{"width":3840}`},
		{`{"height":240}`, `{"height":240}`},
		{`{"height":2160}`, `{"height":2160}`},
		{`{"width":1440,"height":900,"full":true,"scrollSelector":"  #main-scroll  ","hideSelectors":[" .nav ",".sidebar"]}`,
			`{"full":true,"height":900,"hideSelectors":[".nav",".sidebar"],"scrollSelector":"#main-scroll","width":1440}`},
		{`{"width":1440,"annotate":false,"selector":".card"}`, `{"annotate":false,"selector":".card","width":1440}`},
		{`{"hideSelectors":` + string(maxHideJSON) + `}`, `{"hideSelectors":` + string(maxHideJSON) + `}`},
		{`{"hideSelectors":` + string(exact500) + `}`, `{"hideSelectors":` + string(exact500) + `}`},
		{`{"full":true,"scrollSelector":` + string(exact2000) + `}`, `{"full":true,"scrollSelector":` + string(exact2000) + `}`},
		{`{"selector":".card","scrollSelector":".scroller"}`, `{"scrollSelector":".scroller","selector":".card"}`},
		{`{"full":true,"annotate":false,"scrollSelector":".scroller"}`, `{"annotate":false,"full":true,"scrollSelector":".scroller"}`},
		{`{"savePath":"/work/out/shot.png","width":1440}`, `{"savePath":"/work/out/shot.png","width":1440}`},
		{`{"savePath":` + string(exact4096) + `}`, `{"savePath":` + string(exact4096) + `}`},
	} {
		got, err := checkArgs("screenshot", ops["screenshot"], json.RawMessage(tc.args))
		b, _ := json.Marshal(got)
		if err != nil || string(b) != tc.want {
			t.Errorf("screenshot %s → %s %v", tc.args, b, err)
		}
	}

	// Mutual exclusion exact messages.
	const wantAnnotateErr = "指定宽屏视口或隐藏元素时不能同时开启 --annotate；请先取消宽屏/隐藏参数或直接用 --selector"
	const wantRefErr = "指定宽屏视口或隐藏元素时请用 --selector 代替 --ref（后台宽屏视图不复用当前标签的临时 ref）"
	const wantScrollAnnotateErr = "scrollSelector 不能与 annotate 同时使用"
	const wantScrollRefErr = "scrollSelector 不能与 ref 同时使用；请改用 --selector 配合 --scroll-selector，或单独使用 --ref"
	const wantScrollModeErr = "scrollSelector 只能配合 full=true 或 selector 使用"
	for _, tc := range []struct {
		args, want string
	}{
		{`{"width":1440,"annotate":true}`, wantAnnotateErr},
		{`{"height":900,"annotate":true}`, wantAnnotateErr},
		{`{"hideSelectors":[".nav"],"annotate":true}`, wantAnnotateErr},
		{`{"width":1440,"ref":"@e1"}`, wantRefErr},
		{`{"height":900,"ref":"e2"}`, wantRefErr},
		{`{"hideSelectors":[".nav"],"ref":"ref=e3"}`, wantRefErr},
		// Offscreen mutual-exclusion takes precedence over scrollSelector rules.
		{`{"width":1440,"annotate":true,"scrollSelector":".scroller"}`, wantAnnotateErr},
		{`{"width":1440,"ref":"@e1","scrollSelector":".scroller"}`, wantRefErr},
		// scrollSelector restrictions (Q05 + Q17).
		{`{"scrollSelector":".scroller"}`, wantScrollModeErr},
		{`{"full":false,"scrollSelector":".scroller"}`, wantScrollModeErr},
		{`{"width":1440,"scrollSelector":".scroller"}`, wantScrollModeErr},
		{`{"clip":[0,0,100,100],"scrollSelector":".scroller"}`, wantScrollModeErr},
		{`{"ref":"@e5","scrollSelector":".scroller"}`, wantScrollRefErr},
		{`{"annotate":true,"scrollSelector":".scroller"}`, wantScrollAnnotateErr},
		{`{"full":true,"annotate":true,"scrollSelector":".scroller"}`, wantScrollAnnotateErr},
		{`{"selector":".card","annotate":true,"scrollSelector":".scroller"}`, wantScrollAnnotateErr},
	} {
		_, err := checkArgs("screenshot", ops["screenshot"], json.RawMessage(tc.args))
		if err == nil || err.Error() != tc.want {
			t.Errorf("screenshot %s: got %v, want %q", tc.args, err, tc.want)
		}
	}

	for _, bad := range []string{
		`{"width":319}`,
		`{"width":3841}`,
		`{"width":1440.5}`,
		`{"width":"1440"}`,
		`{"width":true}`,
		`{"width":null}`,
		`{"height":239}`,
		`{"height":2161}`,
		`{"height":900.25}`,
		`{"height":"900"}`,
		`{"height":false}`,
		`{"height":null}`,
		`{"hideSelectors":[]}`,
		`{"hideSelectors":` + string(tooManyHideJSON) + `}`,
		`{"hideSelectors":[""]}`,
		`{"hideSelectors":["   "]}`,
		`{"hideSelectors":` + string(over500) + `}`,
		`{"hideSelectors":[123]}`,
		`{"hideSelectors":".nav"}`,
		`{"hideSelectors":null}`,
		`{"scrollSelector":""}`,
		`{"scrollSelector":"   "}`,
		`{"scrollSelector":` + string(over2000) + `}`,
		`{"scrollSelector":123}`,
		`{"scrollSelector":null}`,
		`{"savePath":""}`,
		`{"savePath":"relative/out.png"}`,
		`{"savePath":"/work/dir/"}`,
		`{"savePath":"/"}`,
		`{"savePath":"/work/a\u0000b.png"}`,
		`{"savePath":"/work/a\nb.png"}`,
		`{"savePath":"/work/a\rb.png"}`,
		`{"savePath":"/work/sub/."}`,
		`{"savePath":"/work/sub/.."}`,
		`{"savePath":` + string(over4096) + `}`,
		`{"savePath":123}`,
	} {
		if _, err := checkArgs("screenshot", ops["screenshot"], json.RawMessage(bad)); err == nil {
			t.Errorf("screenshot %s accepted", bad)
		}
	}
}

func TestFormatScreenshotSavedPathAndOffscreen(t *testing.T) {
	t.Parallel()
	// Existing output format stays identical when neither savedPath nor offscreen is set.
	got := Format("screenshot", map[string]any{"path": "/w/a.png", "width": 1280, "height": 800, "bytes": 4096})
	if want := "已保存 /w/a.png（1280×800，4096 字节）\n"; got != want {
		t.Fatalf("basic format = %q, want %q", got, want)
	}
	// savedPath fallback + offscreen notice.
	gotOff := Format("screenshot", map[string]any{"savedPath": "/w/wide.png", "width": 1440, "height": 900, "bytes": 8192, "offscreen": true})
	wantOff := "已保存 /w/wide.png（1440×900，8192 字节）\n已使用后台宽屏离屏视图截图（未改动可见浏览器窗格）\n"
	if gotOff != wantOff {
		t.Fatalf("offscreen format = %q, want %q", gotOff, wantOff)
	}
}

func TestScreenshotMutates(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		args string
		want bool
	}{
		{`{}`, false},
		{`{"full":false}`, false},
		{`{"annotate":true}`, false},
		{`{"padding":0}`, false},
		{`{"width":1440,"full":true}`, false},
		{`{"height":900,"selector":".card"}`, false},
		{`{"hideSelectors":[".nav"],"full":true}`, false},
		{`{"width":1440,"padding":24}`, false},
		{`{"hideSelectors":[".nav"],"full":true,"scrollSelector":"#main"}`, false},
		{`{"full":true}`, true},
		{`{"ref":"@e3"}`, true},
		{`{"selector":".card"}`, true},
		{`{"clip":[0,0,100,100]}`, true},
		{`{"padding":16}`, true},
		{`{"full":true,"scrollSelector":"#main"}`, true},
		{`{"selector":".card","scrollSelector":"#main"}`, true},
	} {
		parsed, err := checkArgs("screenshot", ops["screenshot"], json.RawMessage(tc.args))
		if err != nil {
			t.Fatalf("checkArgs(%s): %v", tc.args, err)
		}
		if got := screenshotMutates(parsed); got != tc.want {
			t.Errorf("screenshotMutates(%s) = %v, want %v", tc.args, got, tc.want)
		}
	}
	// Direct helper check for scrollSelector alone (in sync with BrowserCapturePolicy.mutates).
	if !screenshotMutates(map[string]any{"scrollSelector": ".panel"}) {
		t.Error("screenshotMutates(scrollSelector) = false, want true")
	}
	if screenshotMutates(map[string]any{"scrollSelector": "   "}) {
		t.Error("screenshotMutates(whitespace scrollSelector) = true, want false")
	}
}
