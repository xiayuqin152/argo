package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

func replayDemo() Demo {
	t := &DemoTarget{Role: "textbox", Name: "用户", CSS: "#user", FramePath: []int{0, 1}}
	return Demo{Version: 1, URL: "https://a.test/", Steps: []DemoStep{
		{Action: "fill", Target: t, Text: "alice"},
		{Action: "fill", Target: t, Text: "{{password}}", Secret: "password"},
		{Action: "click", Target: &DemoTarget{Role: "button", Name: "登录", CSS: "#login", FramePath: []int{}}},
		{Action: "click", Target: &DemoTarget{Role: "link", Name: "下载", CSS: "#download", FramePath: []int{}}},
	}}
}
func TestReplayArgsValidate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*ReplayArgs)
		want   string
	}{
		{"valid", func(a *ReplayArgs) {}, ""},
		{"missing variable even outside range", func(a *ReplayArgs) { a.Vars = nil; a.From = 3 }, "缺少演示变量：password"},
		{"missing dry run variable", func(a *ReplayArgs) { a.Vars = nil; a.DryRun = true }, "缺少演示变量：password"},
		{"version", func(a *ReplayArgs) { a.Demo.Version = 2 }, "不支持的演示版本"},
		{"range", func(a *ReplayArgs) { a.To = 5 }, "--from/--to"},
		{"unsafe url", func(a *ReplayArgs) { a.Demo.URL = "file:///etc/passwd" }, "只能打开"},
		{"no target", func(a *ReplayArgs) { a.Demo.Steps[0].Target = nil }, "缺少 target"},
		{"unknown action", func(a *ReplayArgs) { a.Demo.Steps[0].Action = "eval" }, "不支持 action"},
		{"drag destination", func(a *ReplayArgs) { a.Demo.Steps[0].Action = "drag" }, "缺少拖放终点"},
		{"check value", func(a *ReplayArgs) { a.Demo.Steps[0].Action = "check" }, "缺少 checked"},
		{"wait state", func(a *ReplayArgs) { a.Demo.Steps[0].Action = "wait" }, "wait.state"},
		{"upload variables", func(a *ReplayArgs) { a.Demo.Steps[0].Action = "upload" }, "缺少文件路径变量"},
		// A ref of the recording's page means nothing to the page being replayed.
		{"ask-user point", func(a *ReplayArgs) {
			a.Demo.Steps[0] = DemoStep{Action: "command", Op: "ask-user", Args: map[string]any{"message": "请改责任人", "point": "e12"}}
		}, "不保存易失 ref"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := ReplayArgs{Demo: replayDemo(), Vars: map[string]string{"password": "p"}}
			tc.mutate(&a)
			err := a.Validate()
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) || exitCode(err) != 2 {
				t.Fatalf("%v want %q exit 2", err, tc.want)
			}
		})
	}
}
func TestLoadDemo(t *testing.T) {
	p := filepath.Join(t.TempDir(), "demo.json")
	b, _ := json.Marshal(replayDemo())
	if err := os.WriteFile(p, b, 0600); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(t.TempDir(), "demo.fifo")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDemo(fifo); err == nil || exitCode(err) != 2 {
		t.Fatalf("FIFO: %v", err)
	}
	d, err := LoadDemo(p)
	if err != nil || !reflect.DeepEqual(d, replayDemo()) {
		t.Fatalf("%+v %v", d, err)
	}
	for _, bad := range []string{`{}`, `{"version":1,"extra":true}`, strings.Repeat("x", (2<<20)+1)} {
		os.WriteFile(p, []byte(bad), 0600)
		d, err = LoadDemo(p)
		if err == nil && len(d.Steps) > 0 {
			t.Fatal("accepted invalid demo")
		}
	}
}
func TestHubReplay(t *testing.T) {
	t.Run("history commands and relative drag", func(t *testing.T) {
		e := newBrokerEnv(t)
		f := e.dial(t)
		defer f.conn.CloseNow()
		e.waitReady(t, f)
		f.grant("w1")
		tab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://a.test/", false)
		target := &DemoTarget{Role: "button", Name: "保存", CSS: "#save", FramePath: []int{0}}
		a := ReplayArgs{Demo: Demo{Version: 1, URL: tab.URL, Steps: []DemoStep{
			{Action: "command", Op: "hover", Target: target},
			{Action: "command", Op: "scroll", Target: target, Args: map[string]any{"dx": float64(0), "dy": float64(100)}},
			{Action: "drag", Target: target, By: []float64{20, 30}},
			{Action: "command", Op: "eval", Args: map[string]any{"script": "{{script}}"}},
			{Action: "command", Op: "ask-user", Args: map[string]any{"message": "请登录"}},
		}}, Vars: map[string]string{"script": "2+2"}}
		args, _ := json.Marshal(a)
		done := make(chan error, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		go func() {
			out, err := e.h.Do(ctx, mustCaller("w1", "r1"), Params{Op: "replay", Tab: tab.ID, Args: args})
			if err == nil && out.(map[string]any)["ok"] != true {
				err = fmt.Errorf("%v", out)
			}
			done <- err
		}()
		for _, op := range []string{"goto", "snapshot", "locate", "hover", "locate", "scroll", "locate", "drag", "eval", "ask-user"} {
			cmd := f.nextCommand()
			if cmd.Op != op {
				t.Fatalf("got %s want %s", cmd.Op, op)
			}
			if op == "drag" && !reflect.DeepEqual(cmd.Args["by"], []any{float64(20), float64(30)}) {
				t.Fatalf("by %v", cmd.Args)
			}
			if op == "scroll" && cmd.Args["ref"] != "f1e1" {
				t.Fatal(cmd.Args)
			}
			if op == "eval" && cmd.Args["script"] != "2+2" {
				t.Fatal(cmd.Args)
			}
			f.reply(idOf(t, cmd), map[string]any{"ref": "f1e1", "via": "role+名称"})
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
	t.Run("drag preserves target offset", func(t *testing.T) {
		e := newBrokerEnv(t)
		f := e.dial(t)
		defer f.conn.CloseNow()
		e.waitReady(t, f)
		f.grant("w1")
		tab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://a.test/", false)
		target := &DemoTarget{Role: "slider", Name: "进度", CSS: "#slider", FramePath: []int{0}}
		a := ReplayArgs{Demo: Demo{Version: 1, URL: tab.URL, Steps: []DemoStep{{Action: "drag", Target: target, To: target, Offset: []float64{75, 12}}}}}
		args, _ := json.Marshal(a)
		done := make(chan error, 1)
		go func() {
			out, err := e.h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "replay", Tab: tab.ID, Args: args})
			if err == nil && out.(map[string]any)["ok"] != true {
				err = fmt.Errorf("%v", out)
			}
			done <- err
		}()
		for _, op := range []string{"goto", "snapshot", "locate", "locate", "drag"} {
			cmd := f.nextCommand()
			if cmd.Op != op {
				t.Fatalf("%s want %s", cmd.Op, op)
			}
			if op == "drag" && !reflect.DeepEqual(cmd.Args["offset"], []any{float64(75), float64(12)}) {
				t.Fatalf("offset %v", cmd.Args)
			}
			f.reply(idOf(t, cmd), map[string]any{"ref": "f1e1", "via": "CSS"})
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})

	t.Run("popup inherits its opener owner and excludes preexisting tab", func(t *testing.T) {
		e := newBrokerEnv(t)
		f := e.dial(t)
		defer f.conn.CloseNow()
		e.waitReady(t, f)
		f.grant("w1")
		tab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://a.test/", false)
		old := f.adoptTab("w1", "https://b.test/pop?token=existing&page=2")
		a := ReplayArgs{Demo: Demo{Version: 1, URL: tab.URL, Steps: []DemoStep{
			{Action: "click", Target: &DemoTarget{Role: "link", Name: "打开", CSS: "#open", FramePath: []int{}}},
			{Action: "popup", URL: "https://b.test/pop?token=***&page=2", Observe: true},
			{Action: "click", Target: &DemoTarget{Role: "button", Name: "继续", CSS: "#next", FramePath: []int{}}},
		}}}
		args, _ := json.Marshal(a)
		done := make(chan map[string]any, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		go func() {
			out, err := e.h.Do(ctx, mustCaller("w1", "r1"), Params{Op: "replay", Tab: tab.ID, Args: args})
			if err != nil {
				done <- map[string]any{"error": err.Error()}
				return
			}
			done <- out.(map[string]any)
		}()
		popup := ""
		for i, op := range []string{"goto", "snapshot", "locate", "click", "wait", "locate", "click"} {
			cmd := f.nextCommand()
			if cmd.Op != op {
				t.Fatalf("next %s want %s", cmd.Op, op)
			}
			if i == 3 {
				f.send(map[string]any{"type": "adopt", "requestId": "popup", "provisional": "p-popup", "opener": tab.ID, "url": "https://b.test/pop?token=new-secret&page=2"})
				adopted := f.readType("adopted")
				popup = adopted.Tab.(map[string]any)["id"].(string)
				if popup == old.ID {
					t.Fatal("reused old tab")
				}
			}
			if i >= 4 && cmd.Tab != popup {
				t.Fatalf("routed to %v want new popup %s", cmd.Tab, popup)
			}
			f.reply(idOf(t, cmd), map[string]any{"ref": "e1", "via": "role+名称"})
		}
		out := <-done
		if out["ok"] != true || out["tab"] != popup {
			t.Fatalf("popup result %v", out)
		}
	})
	for _, mode := range []string{"success", "fail3", "dry", "takeover", "missing", "optional-revoked", "optional-miss"} {
		t.Run(mode, func(t *testing.T) {
			e := newBrokerEnv(t)
			f := e.dial(t)
			defer f.conn.CloseNow()
			e.waitReady(t, f)
			f.grant("w1")
			tab, _ := sessionOpenPage(t, e, f, mustCaller("w1", "r1"), "https://a.test/", false)
			a := ReplayArgs{Demo: replayDemo(), Vars: map[string]string{"password": "sensitive-value"}, DryRun: mode == "dry"}
			if mode == "optional-revoked" || mode == "optional-miss" {
				a.Demo.Steps[0].Action = "wait"
				a.Demo.Steps[0].State = "visible"
				a.Demo.Steps[0].Optional = true
			}
			if mode == "missing" {
				a.Vars = nil
			}
			if mode == "takeover" {
				a.From = 3
				e.h.mu.Lock()
				e.h.findLocked(tab.ID).Takeover = true
				e.h.mu.Unlock()
			}
			args, _ := json.Marshal(a)
			type result struct {
				out any
				err error
			}
			done := make(chan result, 1)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			go func() {
				out, err := e.h.Do(ctx, mustCaller("w1", "r1"), Params{Op: "replay", Tab: tab.ID, Args: args})
				done <- result{out, err}
			}()
			if mode == "missing" {
				r := <-done
				if exitCode(r.err) != 2 {
					t.Fatal(r.err)
				}
				return
			}
			ops := []string{}
			locates := 0
			expected := []string{"goto", "snapshot", "locate", "fill", "locate", "fill", "locate", "click", "locate", "click"}
			switch mode {
			case "fail3":
				expected = []string{"goto", "snapshot", "locate", "fill", "locate", "fill", "locate", "snapshot"}
			case "dry":
				expected = []string{"snapshot", "locate", "locate", "locate", "locate"}
			case "optional-revoked":
				expected = []string{"goto", "snapshot", "locate", "snapshot"}
			case "optional-miss":
				expected = []string{"goto", "snapshot", "locate", "locate", "fill", "locate", "click", "locate", "click"}
			case "takeover":
				expected = []string{"snapshot", "locate", "snapshot"}
			}
			for _, op := range expected {
				cmd := f.nextCommand()
				ops = append(ops, cmd.Op)
				if cmd.Op != op {
					t.Fatalf("ops %v want next %s", ops, op)
				}
				if op == "locate" {
					locates++
					if locates == 1 && (mode == "optional-revoked" || mode == "optional-miss") {
						code := "failed"
						if mode == "optional-revoked" {
							code = "control_revoked"
						}
						f.send(map[string]any{"type": "reply", "id": idOf(t, cmd), "ok": false, "code": code, "error": "等待失败"})
						continue
					}
					target := cmd.Args["target"].(map[string]any)
					if locates == 1 && mode != "takeover" && !reflect.DeepEqual(target["framePath"], []any{float64(0), float64(1)}) {
						t.Fatalf("lost frame path: %v", target)
					}
					if mode == "fail3" && locates == 3 {
						f.send(map[string]any{"type": "reply", "id": idOf(t, cmd), "ok": false, "code": "failed", "error": "找不到 button 登录（定位用了 role+名称；CSS）"})
						continue
					}
					f.reply(idOf(t, cmd), map[string]any{"ref": "f2e1", "via": "role+名称"})
					continue
				}
				if op == "fill" && locates == 2 && cmd.Args["text"] != "sensitive-value" {
					t.Fatalf("variable not expanded: %v", cmd.Args)
				}
				f.reply(idOf(t, cmd), map[string]any{"value": "sensitive-value", "snapshot": "+ button 登录失败"})
			}
			r := <-done
			if r.err != nil {
				t.Fatal(r.err)
			}
			b, _ := json.Marshal(r.out)
			var out map[string]any
			json.Unmarshal(b, &out)
			if strings.Contains(string(b), "sensitive-value") {
				t.Fatalf("leaked output %s", b)
			}
			wantOK := mode == "success" || mode == "dry" || mode == "optional-miss"
			if out["ok"] != wantOK {
				t.Fatalf("out %s", b)
			}
			if mode == "optional-revoked" && len(out["results"].([]any)) != 1 {
				t.Fatalf("ignored revoked grant: %s", b)
			}
			if mode == "fail3" && len(out["results"].([]any)) != 3 {
				t.Fatalf("did not stop at step 3: %s", b)
			}
			text := Format("replay", out)
			if mode == "fail3" || mode == "takeover" {
				if !strings.Contains(text, "第 3 步 点击 button 登录 失败") || !strings.Contains(text, "快照 diff") {
					t.Fatal(text)
				}
			}
			if mode == "dry" && !strings.Contains(text, "定位通过") {
				t.Fatal(text)
			}
		})
	}
}
func TestRedactReplay(t *testing.T) {
	out := redactReplay(map[string]any{"step": 1, "password": "x", "results": []map[string]any{{"value": "prefix x"}}}, map[string]string{"password": "x"})
	if out["password"] != "***" || out["step"] != 1 || out["results"].([]map[string]any)[0]["value"] != "prefi*** ***" {
		t.Fatalf("%v", out)
	}
}

func TestDemoURLMatches(t *testing.T) {
	for _, tc := range []struct {
		expected, actual string
		want             bool
	}{
		{"https://a.test/x?token=***&page=2#otp=***", "https://u:p@a.test/x?token=secret&page=2#otp=12", true},
		{"https://a.test/x?token=***&page=2", "https://a.test/x?token=secret&page=3", false},
		{"https://a.test/x", "https://b.test/x", false},
		{"https://a.test/x#one", "https://a.test/x#two", false},
	} {
		if got := demoURLMatches(tc.expected, tc.actual); got != tc.want {
			t.Fatalf("%s %s got %v", tc.expected, tc.actual, got)
		}
	}
}

func TestReplayNonObservePopupRespectsAgentTabLimit(t *testing.T) {
	e, f := sessionBrowser(t)
	c := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
	var ids []string
	for _, u := range []string{"https://r.test/1", "https://r.test/2", "https://r.test/3"} {
		reply, op := openReply(t, e, f, c, u, true)
		if op != "open" {
			t.Fatalf("seed page op=%s", op)
		}
		ids = append(ids, reply["tab"].(Tab).ID)
		time.Sleep(2 * time.Millisecond)
	}
	// Make ids[2] current and ids[0] least recently used.
	if _, err := e.h.Do(context.Background(), c, Params{Op: "use", Tab: ids[1]}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	if _, err := e.h.Do(context.Background(), c, Params{Op: "use", Tab: ids[2]}); err != nil {
		t.Fatal(err)
	}

	demo := ReplayArgs{Demo: Demo{
		Version: 1,
		URL:     "https://r.test/3",
		Steps: []DemoStep{
			{Action: "popup", URL: "https://r.test/pop", Observe: false},
		},
	}}
	args, _ := json.Marshal(demo)
	done := make(chan map[string]any, 1)
	errCh := make(chan error, 1)
	go func() {
		out, err := e.h.Do(context.Background(), c, Params{Op: "replay", Tab: ids[2], Args: args})
		if err != nil {
			errCh <- err
			return
		}
		done <- out.(map[string]any)
	}()

	// Step sequence: initial goto on ids[2], snapshot on ids[2], then popup open
	// hits AgentTabLimit and moves LRU ids[0] via goto instead of opening a 4th tab.
	expected := []struct {
		op  string
		tab string
	}{
		{"goto", ids[2]},
		{"snapshot", ids[2]},
		{"goto", ids[0]},
	}
	for _, want := range expected {
		cmd := f.nextCommand()
		if cmd.Op != want.op || messageTabID(cmd.Tab) != want.tab {
			t.Fatalf("replay command = (%s, %s), want (%s, %s)", cmd.Op, messageTabID(cmd.Tab), want.op, want.tab)
		}
		if cmd.Op == "goto" {
			replySessionPage(f, cmd)
		} else {
			f.reply(idOf(t, cmd), map[string]any{"snapshot": "+ page"})
		}
	}

	select {
	case err := <-errCh:
		t.Fatalf("replay failed: %v", err)
	case out := <-done:
		if out["ok"] != true || out["tab"] != ids[0] {
			t.Fatalf("replay popup result = %v, want ok=true tab=%s", out, ids[0])
		}
	case <-time.After(5 * time.Second):
		t.Fatal("replay timed out")
	}
	if n := len(ownTabs(e, c)); n != DefaultTabLimit {
		t.Fatalf("own tabs after replay popup = %d, want %d", n, DefaultTabLimit)
	}
}
