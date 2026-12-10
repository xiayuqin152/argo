package browser

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// mcpClient speaks newline JSON-RPC to an MCP server over pipes.
type mcpClient struct {
	t   *testing.T
	w   io.Writer
	mu  sync.Mutex
	got map[int]chan map[string]any
}

func serveMCP(t *testing.T, m *MCP) *mcpClient {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	c := &mcpClient{t: t, w: inW, got: map[int]chan map[string]any{}}
	go func() {
		m.Serve(context.Background(), inR, outW)
		outW.Close()
	}()
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(nil, 64<<20)
		for sc.Scan() {
			var r map[string]any
			if json.Unmarshal(sc.Bytes(), &r) != nil {
				continue
			}
			id, _ := r["id"].(float64)
			c.slot(int(id)) <- r
		}
	}()
	t.Cleanup(func() { inW.Close() })
	return c
}

func (c *mcpClient) slot(id int) chan map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.got[id] == nil {
		c.got[id] = make(chan map[string]any, 1)
	}
	return c.got[id]
}

func (c *mcpClient) send(id int, method string, params any) {
	c.t.Helper()
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if _, err := c.w.Write(append(b, '\n')); err != nil {
		c.t.Fatal(err)
	}
}

func (c *mcpClient) reply(id int) map[string]any {
	c.t.Helper()
	select {
	case r := <-c.slot(id):
		return r
	case <-time.After(10 * time.Second):
		c.t.Fatalf("no reply to %d", id)
		return nil
	}
}

// callResult is the text and isError of a tools/call reply.
func callResult(t *testing.T, r map[string]any) (string, bool) {
	t.Helper()
	res, ok := r["result"].(map[string]any)
	if !ok {
		t.Fatalf("tools/call reply %v", r)
	}
	var text []string
	for _, c := range res["content"].([]any) {
		if s, ok := c.(map[string]any)["text"].(string); ok {
			text = append(text, s)
		}
	}
	isErr, _ := res["isError"].(bool)
	return strings.Join(text, ""), isErr
}

// direct calls a tool in process, its result decoded as a client sees it.
func direct(t *testing.T, m *MCP, tool string, args map[string]any) (string, bool) {
	t.Helper()
	b, _ := json.Marshal(m.call(context.Background(), tool, args))
	var res map[string]any
	json.Unmarshal(b, &res)
	return callResult(t, map[string]any{"result": res})
}

func hubCall(e *brokerEnv) func(context.Context, Params) (json.RawMessage, error) {
	return func(ctx context.Context, p Params) (json.RawMessage, error) {
		v, err := e.h.Do(ctx, mustCaller("w1", "r1"), p)
		if err != nil {
			return nil, err
		}
		return json.Marshal(v)
	}
}

func TestMCPToolsList(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	c := serveMCP(t, &MCP{Call: hubCall(e), Version: "test"})
	c.send(1, "initialize", map[string]any{"protocolVersion": "2025-03-26"})
	init := c.reply(1)["result"].(map[string]any)
	if init["protocolVersion"] != "2025-03-26" || init["serverInfo"].(map[string]any)["name"] != "argo-browser" ||
		!strings.Contains(init["instructions"].(string), "先 browser_snapshot 或 browser_find 拿 ref，再按 ref 操作；优先用 diff=true 省 token") {
		t.Fatalf("initialize %v", init)
	}
	c.send(2, "tools/list", nil)
	tools := c.reply(2)["result"].(map[string]any)["tools"].([]any)
	var names []string
	for _, tl := range tools {
		tool := tl.(map[string]any)
		names = append(names, tool["name"].(string))
		schema := tool["inputSchema"].(map[string]any)
		if schema["additionalProperties"] != false || schema["properties"].(map[string]any)["tab"] == nil {
			t.Errorf("%s schema %v", tool["name"], schema)
		}
		// The Agent learns about `point` from the tool's own description and schema.
		if tool["name"] == "browser_ask_user" {
			point, _ := schema["properties"].(map[string]any)["point"].(map[string]any)
			if point == nil || !strings.Contains(point["description"].(string), "描边") || !strings.Contains(tool["description"].(string), "用 point 指出") {
				t.Errorf("browser_ask_user does not offer point: %v %q", schema, tool["description"])
			}
		}
		if strings.Contains("browser_click browser_fill browser_hover browser_select browser_snapshot", tool["name"].(string)) &&
			!strings.Contains(tool["description"].(string), "先 browser_snapshot 或 browser_find 拿 ref") {
			t.Errorf("%s description %q", tool["name"], tool["description"])
		}
		if tool["name"] == "browser_navigate" {
			hard, _ := schema["properties"].(map[string]any)["hard"].(map[string]any)
			if hard == nil || hard["type"] != "boolean" || !strings.Contains(hard["description"].(string), "action=reload") || !strings.Contains(tool["description"].(string), "hard") {
				t.Errorf("browser_navigate does not offer hard: %v %q", schema, tool["description"])
			}
		}
		if tool["name"] == "browser_open" || tool["name"] == "browser_navigate" {
			timeout, _ := schema["properties"].(map[string]any)["timeout"].(map[string]any)
			if timeout["type"] != "integer" || timeout["minimum"] != float64(1) || timeout["maximum"] != float64(585000) || timeout["default"] != float64(15000) {
				t.Errorf("%s navigation timeout schema: %v", tool["name"], timeout)
			}
		}
	}
	want := "browser_history browser_ask_user browser_replay browser_tabs browser_open browser_navigate browser_snapshot browser_find browser_click browser_fill browser_select browser_press browser_type browser_hover browser_scroll browser_drag browser_wait browser_screenshot browser_console browser_network browser_dialog browser_upload browser_downloads browser_eval"
	if strings.Join(names, " ") != want {
		t.Fatalf("tools %v", names)
	}
}

// The MCP schema advertises hard only for reload; the existing op arg check
// is the one that rejects it for goto/back/forward (no parallel validator).
func TestMCPHardReloadOnlyForReload(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ op, args string }{
		{"goto", `{"url":"https://a/","hard":true}`},
		{"back", `{"hard":true}`},
		{"forward", `{"hard":true}`},
	} {
		if _, err := checkArgs(tc.op, ops[tc.op], json.RawMessage(tc.args)); err == nil {
			t.Errorf("%s accepted hard: %s", tc.op, tc.args)
		}
	}
	for _, args := range []string{`{"hard":true}`, `{"hard":false}`} {
		if _, err := checkArgs("reload", ops["reload"], json.RawMessage(args)); err != nil {
			t.Errorf("reload rejected hard: %s: %v", args, err)
		}
	}
}

func TestMCPNavigationTimeoutUsesBrokerValidation(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	m := &MCP{Call: hubCall(e)}
	for _, op := range []string{"open", "goto", "back", "forward", "reload"} {
		for _, timeout := range []any{0, 585001, 600000, 1.5} {
			tool := "browser_navigate"
			args := map[string]any{"timeout": timeout}
			switch op {
			case "open":
				tool = "browser_open"
				args["url"] = "https://a.test/"
			case "goto":
				args["url"] = "https://a.test/"
			default:
				args["action"] = op
			}
			text, isError := direct(t, m, tool, args)
			if !isError || !strings.Contains(text, "1..585000") {
				t.Errorf("%s timeout %v: %q, error=%v", op, timeout, text, isError)
			}
		}
	}
}

func TestMCPToolArgsMapToCommands(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		tool string
		args string
		want string
	}{
		{"browser_history", `{"tab":"t2","limit":7}`, `{"op":"history","tab":"t2","args":{"limit":7}}`},
		{"browser_ask_user", `{"tab":"t2","message":"请登录","timeout":3600}`, `{"op":"ask-user","tab":"t2","args":{"message":"请登录","timeout":3600}}`},
		{"browser_ask_user", `{"message":"请把责任人改成 USDS 同事","point":"@e12"}`, `{"op":"ask-user","args":{"message":"请把责任人改成 USDS 同事","point":"@e12"}}`},
		{"browser_tabs", `{}`, `{"op":"tabs"}`},
		{"browser_tabs", `{"action":"use","tab":"t2"}`, `{"op":"use","tab":"t2"}`},
		{"browser_open", `{"url":"https://a.test/","new":true,"timeout":45000}`, `{"op":"open","args":{"new":true,"timeout":45000,"url":"https://a.test/"}}`},
		{"browser_navigate", `{"url":"https://a.test/","diff":true}`, `{"op":"goto","args":{"diff":true,"url":"https://a.test/"}}`},
		{"browser_navigate", `{"url":"https://a.test/","timeout":45000}`, `{"op":"goto","args":{"timeout":45000,"url":"https://a.test/"}}`},
		{"browser_navigate", `{"action":"back","timeout":45000}`, `{"op":"back","args":{"timeout":45000}}`},
		{"browser_navigate", `{"action":"forward","timeout":45000}`, `{"op":"forward","args":{"timeout":45000}}`},
		{"browser_navigate", `{"action":"reload","hard":true,"timeout":585000}`, `{"op":"reload","args":{"hard":true,"timeout":585000}}`},
		{"browser_navigate", `{"action":"reload"}`, `{"op":"reload"}`},
		{"browser_navigate", `{"action":"reload","hard":true}`, `{"op":"reload","args":{"hard":true}}`},
		{"browser_navigate", `{"action":"reload","hard":false}`, `{"op":"reload","args":{"hard":false}}`},
		{"browser_click", `{"ref":"@e3","diff":true,"tab":"t1"}`, `{"op":"click","tab":"t1","args":{"diff":true,"ref":"@e3"}}`},
		{"browser_find", `{"role":"button","name":"提交"}`, `{"op":"find","args":{"name":"提交","role":"button"}}`},
		{"browser_find", `{"text":"客户","scroll":true,"scrollSteps":120,"frame":"f2"}`, `{"op":"find","args":{"frame":"f2","scroll":true,"scrollSteps":120,"text":"客户"}}`},
		{"browser_upload", `{"paths":["a.png","/abs/b.txt"]}`, `{"op":"upload","args":{"paths":["/work/a.png","/abs/b.txt"]}}`},
		{"browser_dialog", `{"action":"accept","text":"张三"}`, `{"op":"dialog","args":{"action":"accept","text":"张三"}}`},
	} {
		var got Params
		m := &MCP{Dir: "/work", GrantWait: 60 * time.Second, Call: func(_ context.Context, p Params) (json.RawMessage, error) {
			got = p
			return json.RawMessage(`{}`), nil
		}}
		var args map[string]any
		json.Unmarshal([]byte(tc.args), &args)
		if _, isErr := direct(t, m, tc.tool, args); isErr {
			t.Errorf("%s %s failed", tc.tool, tc.args)
			continue
		}
		if got.GrantWaitMS != 60000 {
			t.Errorf("%s grant wait %d", tc.tool, got.GrantWaitMS)
		}
		got.GrantWaitMS = 0
		if b, _ := json.Marshal(got); string(b) != tc.want {
			t.Errorf("%s %s\n got %s\nwant %s", tc.tool, tc.args, b, tc.want)
		}
	}
	m := &MCP{Call: func(context.Context, Params) (json.RawMessage, error) { t.Fatal("must not call"); return nil, nil }}
	for _, tc := range []struct{ tool, args, want string }{
		{"browser_navigate", `{}`, "参数错误：browser_navigate 需要 url 或 action=back|forward|reload 之一"},
		{"browser_navigate", `{"url":"https://a/","action":"back"}`, "参数错误："},
		{"browser_tabs", `{"action":"open"}`, "参数错误：action 只能是"},
		{"browser_upload", `{"paths":["rel.txt"]}`, "参数错误：不知道当前目录"},
		{"browser_click", `{"tab":3}`, "参数错误：tab 应为字符串"},
		{"nope", `{}`, "没有这个工具：nope"},
	} {
		var args map[string]any
		json.Unmarshal([]byte(tc.args), &args)
		text, isErr := direct(t, m, tc.tool, args)
		if !isErr || !strings.HasPrefix(text, tc.want) {
			t.Errorf("%s %s: %v %q", tc.tool, tc.args, isErr, text)
		}
	}
}

// The scenario Agents hit: not allowed yet → the call asks the Mac user and
// waits → allowed → the click runs and returns the page diff.
func TestMCPWaitsForGrantThenClicksWithDiff(t *testing.T) {
	t.Parallel()
	e, f := grantEnv(t)
	now := &MCP{Call: hubCall(e), Version: "test"}
	text, isErr := direct(t, now, "browser_open", map[string]any{"url": "https://example.com/"})
	if !isErr || !strings.HasPrefix(text, "浏览器当前不可用：") {
		t.Fatalf("no wait: %v %q", isErr, text)
	}
	c := serveMCP(t, &MCP{Call: hubCall(e), Version: "test", GrantWait: 5 * time.Second})
	c.send(1, "tools/call", map[string]any{"name": "browser_open", "arguments": map[string]any{"url": "https://example.com/"}})
	req := f.readMap("grantRequest")
	if req["workspace"] != "w1" {
		t.Fatalf("grantRequest %v", req)
	}
	f.send(map[string]any{"type": "grant", "token": "g_test", "workspace": "w1"})
	cmd := f.nextCommand()
	if cmd.Op != "open" {
		t.Fatalf("command %+v", cmd)
	}
	f.reply(f.commandID(cmd), map[string]any{"tabState": map[string]any{"url": "https://example.com/", "title": "Example", "seq": 1}})
	if text, isErr := callResult(t, c.reply(1)); isErr {
		t.Fatalf("open: %s", text)
	}

	c.send(2, "tools/call", map[string]any{"name": "browser_click", "arguments": map[string]any{"ref": "@e3", "diff": true}})
	cmd = f.nextCommand()
	if cmd.Op != "click" || cmd.Args["ref"] != "e3" || cmd.Args["diff"] != true {
		t.Fatalf("click %+v", cmd)
	}
	f.reply(f.commandID(cmd), map[string]any{"x": 10, "y": 20,
		"page":     map[string]any{"url": "https://example.com/done", "title": "完成", "navigated": true},
		"snapshot": "[与上次快照相比：+1 -0 行]\n+ - heading \"完成\" [level=1] [ref=e9]\n"})
	text, isErr = callResult(t, c.reply(2))
	if isErr || text != "已点击\n页面（已导航）：完成  https://example.com/done\n[与上次快照相比：+1 -0 行]\n+ - heading \"完成\" [level=1] [ref=e9]\n" {
		t.Fatalf("click result %v %q", isErr, text)
	}

	c.send(3, "tools/call", map[string]any{"name": "browser_screenshot", "arguments": map[string]any{}})
	cmd = f.nextCommand()
	const onePNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a0x8AAAAASUVORK5CYII="
	f.reply(f.commandID(cmd), map[string]any{"png": onePNG, "width": 1, "height": 1})
	shot := c.reply(3)["result"].(map[string]any)
	content := shot["content"].([]any)
	if img := content[0].(map[string]any); img["type"] != "image" || img["data"] != onePNG || img["mimeType"] != "image/png" || shot["isError"] != false {
		t.Fatalf("screenshot %v", shot)
	}

	// The broker's own validation comes back as a fixable argument error.
	c.send(4, "tools/call", map[string]any{"name": "browser_click", "arguments": map[string]any{"ref": "not a ref"}})
	if text, isErr := callResult(t, c.reply(4)); !isErr || !strings.HasPrefix(text, "参数错误：元素 ref 应形如 @e12") {
		t.Fatalf("bad ref %v %q", isErr, text)
	}
}

// Settings › 浏览器 › 为 Agent 自动注册浏览器工具: default on, enforced by
// loomd, saved in the browser state directory.
func TestBrowserSettingsHTTP(t *testing.T) {
	t.Parallel()
	e := newBrokerEnv(t)
	do := func(method, body string) (int, string) {
		req, _ := http.NewRequest(method, e.srv.URL+"/api/browser/settings", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+brokerToken)
		resp, err := e.srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, strings.TrimSpace(string(b))
	}
	if code, body := do("GET", ""); code != 200 || body != `{"agentTabLimit":3,"agentTools":true,"defaults":{"agentTabLimit":3,"agentTools":true}}` {
		t.Fatalf("default %d %s", code, body)
	}
	if code, body := do("PUT", `{"agentTools":false}`); code != 200 || body != `{"agentTabLimit":3,"agentTools":false,"defaults":{"agentTabLimit":3,"agentTools":true}}` {
		t.Fatalf("put %d %s", code, body)
	}
	if s, err := e.h.layout.Settings(); err != nil || s.AgentTools {
		t.Fatalf("saved %+v %v", s, err)
	}
	for _, bad := range []string{``, `{}`, `{"agentTools":"no"}`, `{"agentTabLimit":0}`, `{"agentTabLimit":21}`, `{"agentTabLimit":"3"}`, `{"agentTabLimit":2.5}`} {
		if code, _ := do("PUT", bad); code != 400 {
			t.Errorf("PUT %q: %d", bad, code)
		}
	}
	// The Agent page limit (「每个 Agent 最多标签数」) is its own field: changing it
	// keeps the switch, changing the switch keeps it, and Hub reads the saved value.
	if code, body := do("PUT", `{"agentTabLimit":5}`); code != 200 || body != `{"agentTabLimit":5,"agentTools":false,"defaults":{"agentTabLimit":3,"agentTools":true}}` {
		t.Fatalf("put limit %d %s", code, body)
	}
	if got := e.h.tabLimit(); got != 5 {
		t.Fatalf("the Hub's limit is %d after saving 5", got)
	}
	if code, body := do("PUT", `{"agentTools":true}`); code != 200 || body != `{"agentTabLimit":5,"agentTools":true,"defaults":{"agentTabLimit":3,"agentTools":true}}` {
		t.Fatalf("put switch %d %s", code, body)
	}
	if s, err := e.h.layout.Settings(); err != nil || !s.AgentTools || s.AgentTabLimit != 5 {
		t.Fatalf("saved %+v %v", s, err)
	}
	if code, body := do("PUT", `{"agentTools":false,"agentTabLimit":3}`); code != 200 || !strings.Contains(body, `"agentTabLimit":3`) {
		t.Fatalf("put both %d %s", code, body)
	}
	if code, body := do("GET", ""); code != 200 || body != `{"agentTabLimit":3,"agentTools":false,"defaults":{"agentTabLimit":3,"agentTools":true}}` {
		t.Fatalf("after %d %s", code, body)
	}
	if err := osWrite(filepathJoin(e.dir, "settings.json"), []byte("{")); err != nil {
		t.Fatal(err)
	}
	// D68: the bad file is set aside (reported in /api/health) and the
	// switch reads off rather than failing the page or failing open.
	if code, body := do("GET", ""); code != 200 || body != `{"agentTabLimit":3,"agentTools":false,"defaults":{"agentTabLimit":3,"agentTools":true}}` {
		t.Fatalf("corrupt %d %s", code, body)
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

func TestMCPScreenshotWidescreenAndSavePath(t *testing.T) {
	t.Parallel()
	const onePNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a0x8AAAAASUVORK5CYII="

	// Schema check: browser_screenshot exposes all new properties.
	var shotTool map[string]any
	for _, tl := range MCPTools() {
		if tl["name"] == "browser_screenshot" {
			shotTool = tl
			break
		}
	}
	if shotTool == nil {
		t.Fatal("browser_screenshot missing")
	}
	props := shotTool["inputSchema"].(map[string]any)["properties"].(map[string]any)
	for _, key := range []string{"width", "height", "hideSelectors", "scrollSelector", "savePath"} {
		if props[key] == nil {
			t.Errorf("browser_screenshot missing prop %q", key)
		}
	}
	desc, _ := shotTool["description"].(string)
	for _, want := range []string{"1440", "900", "离屏", "登录态", "sessionStorage", "POST", "scrollSelector"} {
		if !strings.Contains(desc, want) {
			t.Errorf("browser_screenshot description missing %q: %q", want, desc)
		}
	}

	// Relative savePath resolves against m.Dir; missing m.Dir returns usage error.
	var captured Params
	m := &MCP{Dir: "/work", Call: func(_ context.Context, p Params) (json.RawMessage, error) {
		captured = p
		return json.RawMessage(`{"png":"` + onePNG + `","width":1440,"height":900,"savedPath":"/work/docs/fig.png","offscreen":true,"idle":false,"pending":2}`), nil
	}}
	res := m.call(context.Background(), "browser_screenshot", map[string]any{
		"width":          float64(1440),
		"height":         float64(900),
		"full":           true,
		"scrollSelector": "#content",
		"hideSelectors":  []any{".nav", ".sidebar"},
		"savePath":       "docs/fig.png",
	})
	if res["isError"] != false {
		t.Fatalf("unexpected error result: %+v", res)
	}
	var sentArgs map[string]any
	if err := json.Unmarshal(captured.Args, &sentArgs); err != nil {
		t.Fatal(err)
	}
	if sentArgs["savePath"] != "/work/docs/fig.png" {
		t.Fatalf("relative savePath not resolved: %+v", sentArgs)
	}
	// MUST return BOTH image block AND text block with savedPath, offscreen & idle notes.
	content := res["content"].([]map[string]any)
	if len(content) != 2 {
		t.Fatalf("expected 2 content blocks (image + text), got %d: %+v", len(content), content)
	}
	if content[0]["type"] != "image" || content[0]["data"] != onePNG || content[0]["mimeType"] != "image/png" {
		t.Fatalf("image block wrong: %+v", content[0])
	}
	txt, _ := content[1]["text"].(string)
	for _, want := range []string{"已保存到 /work/docs/fig.png（1440×900", "离屏", "页面仍未空闲"} {
		if !strings.Contains(txt, want) {
			t.Errorf("text block %q missing %q", txt, want)
		}
	}

	// Relative savePath without Dir fails with usage error before calling broker.
	mNoDir := &MCP{Call: func(context.Context, Params) (json.RawMessage, error) {
		t.Fatal("must not call broker")
		return nil, nil
	}}
	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"savePath": "rel.png"}, "参数错误：不知道当前目录，请用绝对路径：rel.png"},
		{map[string]any{"savePath": "/work/dir/"}, "参数错误：savePath"},
		{map[string]any{"savePath": ""}, "参数错误：savePath"},
	} {
		text, isErr := direct(t, mNoDir, "browser_screenshot", tc.args)
		if !isErr || !strings.HasPrefix(text, tc.want) {
			t.Errorf("args %v: got (%q, %v), want prefix %q", tc.args, text, isErr, tc.want)
		}
	}

	// End-to-end Hub + fakeHost + MCP: savePath stripped from Mac, PNG written, MCP gets both image + savedPath text.
	var savedFile []byte
	e := newBrokerEnvWith(t, func(o *Options) {
		o.CheckScreenshotSavePath = func(_ context.Context, _ Caller, path string) (string, error) {
			return path, nil
		}
		o.SaveScreenshot = func(_ context.Context, _ Caller, path string, png []byte) (string, error) {
			savedFile = append([]byte(nil), png...)
			return path, nil
		}
	})
	f := e.dial(t)
	defer f.conn.CloseNow()
	e.waitReady(t, f)
	f.grant("w1")
	tab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://doc.example/", false)
	client := serveMCP(t, &MCP{Call: hubCall(e), Version: "test", Dir: "/work"})
	client.send(10, "tools/call", map[string]any{
		"name": "browser_screenshot",
		"arguments": map[string]any{
			"tab":           tab.ID,
			"width":         1440,
			"hideSelectors": []string{".sidebar"},
			"savePath":      "out/widescreen.png",
		},
	})
	cmd := f.nextCommand()
	if _, leaked := cmd.Args["savePath"]; leaked {
		t.Fatalf("savePath leaked to Mac: %+v", cmd.Args)
	}
	f.reply(f.commandID(cmd), map[string]any{"png": onePNG, "width": 1440, "height": 900, "offscreen": true})
	reply := client.reply(10)["result"].(map[string]any)
	blocks := reply["content"].([]any)
	if reply["isError"] != false || len(blocks) != 2 {
		t.Fatalf("end-to-end screenshot reply: %+v", reply)
	}
	img := blocks[0].(map[string]any)
	txtBlock := blocks[1].(map[string]any)
	if img["type"] != "image" || img["data"] != onePNG || img["mimeType"] != "image/png" {
		t.Fatalf("end-to-end image block: %+v", img)
	}
	if !strings.Contains(txtBlock["text"].(string), "已保存到 /work/out/widescreen.png（1440×900") || !IsPNG(savedFile) {
		t.Fatalf("end-to-end text/file: %q, pngValid=%v", txtBlock["text"], IsPNG(savedFile))
	}
}
