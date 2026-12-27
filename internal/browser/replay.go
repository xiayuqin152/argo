package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// Demo is a portable, versioned user demonstration. Refs deliberately never
// persist: each target is resolved anew in its recorded frame document.
type Demo struct {
	Version int        `json:"version"`
	URL     string     `json:"url"`
	Steps   []DemoStep `json:"steps"`
}
type DemoTarget struct {
	TestID    string `json:"testId,omitempty"`
	Role      string `json:"role,omitempty"`
	Name      string `json:"name"`
	CSS       string `json:"css,omitempty"`
	FramePath []int  `json:"framePath"`
	FrameURL  string `json:"frameURL,omitempty"`
}
type DemoStep struct {
	Op       string         `json:"op,omitempty"`
	Args     map[string]any `json:"args,omitempty"`
	By       []float64      `json:"by,omitempty"`
	Action   string         `json:"action"`
	Target   *DemoTarget    `json:"target,omitempty"`
	To       *DemoTarget    `json:"to,omitempty"`
	Offset   []float64      `json:"offset,omitempty"`
	Text     string         `json:"text,omitempty"`
	Secret   string         `json:"secret,omitempty"`
	Values   []string       `json:"values,omitempty"`
	Checked  *bool          `json:"checked,omitempty"`
	Key      string         `json:"key,omitempty"`
	Files    []string       `json:"files,omitempty"`
	Paths    []string       `json:"paths,omitempty"`
	URL      string         `json:"url,omitempty"`
	Observe  bool           `json:"observe,omitempty"`
	State    string         `json:"state,omitempty"`
	Optional bool           `json:"optional,omitempty"`
}
type ReplayArgs struct {
	Demo Demo `json:"demo"`
	// Ref names a demo in the caller workspace's library (FT127-02):
	// "demo:<id>" or "demo:<name>"; the hub loads it into Demo.
	Ref    string            `json:"ref,omitempty"`
	From   int               `json:"from,omitempty"`
	To     int               `json:"to,omitempty"`
	Vars   map[string]string `json:"vars,omitempty"`
	DryRun bool              `json:"dryRun,omitempty"`
}

var demoVar = regexp.MustCompile(`\{\{([A-Za-z_][A-Za-z0-9_]*)\}\}`)

// LoadDemo reads on the CLI/MCP machine, never asks the daemon to open an
// arbitrary client-supplied file. Upload scopes still apply during replay.
func LoadDemo(path string) (Demo, error) {
	var d Demo
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return d, usage("读取演示失败：%v", err)
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() {
		return d, usage("演示必须是普通 JSON 文件")
	}
	b, err := io.ReadAll(io.LimitReader(f, (2<<20)+1))
	if err != nil || len(b) > 2<<20 {
		return d, usage("演示读取失败或超过 2 MiB")
	}
	if err := decode(b, &d); err != nil {
		return d, usage("demo.json 格式错误：%v", err)
	}
	return d, nil
}

func (a *ReplayArgs) Validate() error {
	if a.Demo.Version != 1 {
		return usage("不支持的演示版本 %d（需要 version:1）", a.Demo.Version)
	}
	if len(a.Demo.Steps) == 0 || len(a.Demo.Steps) > 500 {
		return usage("演示需要 1..500 步")
	}
	if err := CheckURL(a.Demo.URL); err != nil {
		return err
	}
	if a.From == 0 {
		a.From = 1
	}
	if a.To == 0 {
		a.To = len(a.Demo.Steps)
	}
	if a.From < 1 || a.To < a.From || a.To > len(a.Demo.Steps) {
		return usage("--from/--to 应为 1..%d，且 from ≤ to", len(a.Demo.Steps))
	}
	for i, s := range a.Demo.Steps {
		switch s.Action {
		case "click", "dblclick", "contextmenu", "fill", "select", "check", "press", "upload", "drag", "wait":
			if s.Target == nil {
				return usage("第 %d 步缺少 target", i+1)
			}
		case "command":
			allowed := map[string]bool{"hover": true, "scroll": true, "back": true, "forward": true, "reload": true, "eval": true, "dialog": true, "ask-user": true}
			if !allowed[s.Op] {
				return usage("第 %d 步不支持 command %q", i+1, s.Op)
			}
			if s.Op == "hover" && s.Target == nil {
				return usage("第 %d 步 hover 缺少目标", i+1)
			}
			args := map[string]any{}
			for k, v := range s.Args {
				if k == "ref" || k == "x" || k == "y" || k == "point" {
					return usage("command.args 不保存易失 ref 或坐标")
				}
				args[k] = v
			}
			if s.Target != nil {
				args["ref"] = "e1"
			}
			b, _ := json.Marshal(args)
			if _, err := checkArgs(s.Op, ops[s.Op], b); err != nil {
				return usage("第 %d 步：%v", i+1, err)
			}
		case "navigate", "popup":
			if err := CheckURL(s.URL); err != nil {
				return usage("第 %d 步：%v", i+1, err)
			}
		default:
			return usage("第 %d 步不支持 action %q", i+1, s.Action)
		}
		if s.Action == "drag" && s.To == nil && len(s.By) != 2 {
			return usage("第 %d 步缺少拖放终点", i+1)
		}
		if s.By != nil {
			if s.Action != "drag" || s.To != nil || len(s.By) != 2 {
				return usage("第 %d 步 by 应为拖放 dx,dy", i+1)
			}
			for _, v := range s.By {
				if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > 100000 {
					return usage("第 %d 步 by 无效", i+1)
				}
			}
		}
		if s.Offset != nil {
			if s.Action != "drag" || s.To == nil || len(s.Offset) != 2 {
				return usage("第 %d 步 offset 应为拖放终点的 x,y", i+1)
			}
			for _, v := range s.Offset {
				if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > 100000 {
					return usage("第 %d 步 offset 无效", i+1)
				}
			}
		}
		if s.Action == "check" && s.Checked == nil {
			return usage("第 %d 步缺少 checked", i+1)
		}
		if s.Action == "select" && len(s.Values) == 0 {
			return usage("第 %d 步缺少选项值", i+1)
		}
		if s.Action == "upload" && len(s.Paths) == 0 {
			return usage("第 %d 步缺少文件路径变量 paths", i+1)
		}
		if s.Action == "press" && s.Key == "" {
			return usage("第 %d 步缺少 key", i+1)
		}
		if s.Action == "wait" && s.State != "visible" && s.State != "hidden" {
			return usage("第 %d 步 wait.state 应为 visible/hidden", i+1)
		}
		if s.Optional && s.Action != "wait" {
			return usage("只有等待提示可选（第 %d 步）", i+1)
		}
		for _, t := range []*DemoTarget{s.Target, s.To} {
			if t == nil {
				continue
			}
			if t.TestID == "" && t.Role == "" && t.CSS == "" {
				return usage("第 %d 步没有可用的语义定位", i+1)
			}
			if len(t.FramePath) > 64 {
				return usage("第 %d 步 frame 路径过深", i+1)
			}
			for _, n := range t.FramePath {
				if n < 0 {
					return usage("第 %d 步 frame 路径无效", i+1)
				}
			}
		}
	}
	// Validate the whole document before any browser effect, including a
	// selected range and --dry-run. Missing variables are always usage/2.
	b, _ := json.Marshal(a.Demo)
	missing := []string{}
	seen := map[string]bool{}
	for _, m := range demoVar.FindAllStringSubmatch(string(b), -1) {
		if _, ok := a.Vars[m[1]]; !ok && !seen[m[1]] {
			missing = append(missing, m[1])
			seen[m[1]] = true
		}
	}
	if len(missing) > 0 {
		return usage("缺少演示变量：%s（用 --var name=value 提供）", strings.Join(missing, ", "))
	}
	return nil
}
func (a ReplayArgs) expand(s string) string {
	return demoVar.ReplaceAllStringFunc(s, func(v string) string { return a.Vars[demoVar.FindStringSubmatch(v)[1]] })
}
func demoDescription(s DemoStep) string {
	names := map[string]string{"click": "点击", "dblclick": "双击", "contextmenu": "右键", "fill": "填写", "select": "选择", "check": "勾选", "press": "按键", "upload": "上传", "drag": "拖放", "navigate": "跳转", "popup": "新标签/弹窗", "wait": "等待"}
	label := s.URL
	if s.Target != nil {
		label = s.Target.Role + " " + s.Target.Name
		if strings.TrimSpace(label) == "" {
			label = s.Target.CSS
		}
	}
	if s.Action == "wait" && s.Text != "" {
		label += " " + s.Text
	}
	if s.Action == "command" {
		return s.Op + " " + strings.TrimSpace(label)
	}
	return names[s.Action] + " " + strings.TrimSpace(label)
}

// replay composes ordinary broker operations. Every lookup, snapshot and
// action rechecks the current grant, workspace and takeover rules.
func (h *Hub) replay(ctx context.Context, c Caller, p Params) (any, error) {
	var a ReplayArgs
	if err := decode(p.Args, &a); err != nil {
		return nil, usage("replay 参数错误：%v", err)
	}
	if err := a.resolve(h.layout, c.WS); err != nil {
		return nil, err
	}
	if err := a.Validate(); err != nil {
		return nil, err
	}
	tab := p.Tab
	callTab := func(targetTab, op string, args map[string]any) (map[string]any, error) {
		raw, _ := json.Marshal(args)
		v, err := h.Do(ctx, c, Params{Op: op, Tab: targetTab, Args: raw, TimeoutMS: p.TimeoutMS, GrantWaitMS: p.GrantWaitMS})
		if err != nil {
			return nil, err
		}
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		var out map[string]any
		err = json.Unmarshal(b, &out)
		return out, err
	}
	call := func(op string, args map[string]any) (map[string]any, error) {
		return callTab(tab, op, args)
	}
	results := []map[string]any{}
	finish := func(ok bool) map[string]any {
		return map[string]any{"ok": ok, "dryRun": a.DryRun, "results": results, "tab": tab}
	}
	// Pick the Agent's current tab once; later `use` by a concurrent caller
	// cannot redirect the remaining steps to another page.
	meta, err := call("tabs", nil)
	if err != nil {
		return nil, err
	}
	if tab == "" {
		tab, _ = meta["current"].(string)
	}
	if tab == "" && !a.DryRun {
		opened, e := call("open", map[string]any{"url": a.expand(a.Demo.URL)})
		if e != nil {
			return nil, e
		}
		t, _ := opened["tab"].(map[string]any)
		tab, _ = t["id"].(string)
	} else if a.From == 1 && !a.DryRun {
		if _, e := call("goto", map[string]any{"url": a.expand(a.Demo.URL)}); e != nil {
			return nil, e
		}
	}
	if _, err = call("snapshot", map[string]any{"interactive": true}); err != nil {
		return nil, err
	}
	knownTabs := map[string]bool{}
	for _, v := range meta["tabs"].([]any) {
		knownTabs[v.(map[string]any)["id"].(string)] = true
	}
	knownTabs[tab] = true
	for i := a.From - 1; i < a.To; i++ {
		s := a.Demo.Steps[i]
		via := "URL"
		var out map[string]any
		locate := func(t *DemoTarget, state string) (map[string]any, error) {
			b, _ := json.Marshal(t)
			var target map[string]any
			_ = json.Unmarshal(b, &target)
			for k, v := range target {
				if str, ok := v.(string); ok {
					target[k] = a.expand(str)
				}
			}
			return call("locate", map[string]any{"target": target, "state": state, "timeout": float64(5000)})
		}
		var located map[string]any
		err = nil
		if s.Target != nil {
			via = "testid → role+名称 → CSS"
			state := "visible"
			if s.Action == "wait" {
				state = s.State
			}
			located, err = locate(s.Target, state)
			if err == nil {
				via, _ = located["via"].(string)
			}
		}
		var dest map[string]any
		if err == nil && s.To != nil {
			dest, err = locate(s.To, "visible")
			if err == nil {
				via += " → " + fmt.Sprint(dest["via"])
			}
		}
		if err == nil && !a.DryRun {
			ref := any(nil)
			if located != nil {
				ref = located["ref"]
			}
			switch s.Action {
			case "command":
				args := map[string]any{}
				for k, v := range s.Args {
					if text, ok := v.(string); ok {
						args[k] = a.expand(text)
					} else {
						args[k] = v
					}
				}
				if s.Target != nil {
					args["ref"] = ref
				}
				out, err = call(s.Op, args)
			case "click", "dblclick", "contextmenu":
				args := map[string]any{"ref": ref}
				if s.Action == "dblclick" {
					args["clickCount"] = float64(2)
				}
				if s.Action == "contextmenu" {
					args["button"] = "right"
				}
				out, err = call("click", args)
			case "fill":
				out, err = call("fill", map[string]any{"ref": ref, "text": a.expand(s.Text)})
			case "select":
				values := make([]string, len(s.Values))
				for j, v := range s.Values {
					values[j] = a.expand(v)
				}
				out, err = call("select", map[string]any{"ref": ref, "values": values})
			case "check":
				if current, ok := located["checked"].(bool); !ok {
					err = fmt.Errorf("元素不是 checkbox/radio/switch")
				} else if current != *s.Checked {
					out, err = call("click", map[string]any{"ref": ref})
					if err == nil {
						var after map[string]any
						after, err = locate(s.Target, "visible")
						if err == nil && after["checked"] != *s.Checked {
							err = fmt.Errorf("点击后 checked 未变为 %v", *s.Checked)
						}
					}
				} else {
					out = map[string]any{"checked": current, "unchanged": true}
				}
			case "press":
				out, err = call("press", map[string]any{"ref": ref, "key": a.expand(s.Key)})
			case "drag":
				args := map[string]any{"ref": ref}
				if dest != nil {
					args["to"] = dest["ref"]
				} else {
					args["by"] = s.By
				}
				if s.Offset != nil {
					args["offset"] = s.Offset
				}
				out, err = call("drag", args)
			case "upload":
				paths := []string{}
				for _, v := range s.Paths {
					paths = append(paths, a.expand(v))
				}
				out, err = call("upload", map[string]any{"ref": ref, "paths": paths})
			case "navigate":
				if s.Observe {
					out, err = call("wait", map[string]any{"url": a.expand(s.URL), "timeout": float64(5000)})
				} else {
					out, err = call("goto", map[string]any{"url": a.expand(s.URL)})
				}
			case "popup":
				if !s.Observe {
					out, err = callTab("", "open", map[string]any{"url": a.expand(s.URL), "new": true})
					if err == nil {
						t, _ := out["tab"].(map[string]any)
						tab, _ = t["id"].(string)
					}
				} else {
					deadline := time.Now().Add(5 * time.Second)
					h.mu.Lock()
					opener := h.findLocked(tab)
					owner := ""
					if opener != nil {
						owner = opener.Owner
					}
					h.mu.Unlock()
					var pollTimer *time.Timer
					for {
						found := ""
						h.mu.Lock()
						_, _, err = h.requireGrantLocked(c.WS)
						if err == nil {
							for _, t := range h.state.Tabs {
								if !knownTabs[t.ID] && t.WS == c.WS && t.Owner == owner && demoURLMatches(a.expand(s.URL), t.URL) {
									if found != "" {
										err = fmt.Errorf("出现多个相同地址的新标签，无法确定演示弹窗")
										break
									}
									found = t.ID
								}
							}
						}
						h.mu.Unlock()
						if err != nil {
							break
						}
						if found != "" {
							tab = found
							knownTabs[tab] = true
							out, err = call("wait", map[string]any{"url": a.expand(s.URL), "timeout": float64(5000)})
							if err == nil {
								_, err = call("use", nil)
							}
							break
						}
						if time.Now().After(deadline) {
							err = fmt.Errorf("等待新标签/弹窗超时：%s", s.URL)
							break
						}
						if pollTimer == nil {
							pollTimer = time.NewTimer(50 * time.Millisecond)
						} else {
							pollTimer.Reset(50 * time.Millisecond)
						}
						select {
						case <-ctx.Done():
							pollTimer.Stop()
							err = ctx.Err()
						case <-pollTimer.C:
						}
						if err != nil {
							break
						}
					}
					if pollTimer != nil {
						pollTimer.Stop()
					}
				}
			case "wait":
				out = located
			}
		}
		r := map[string]any{"step": i + 1, "description": demoDescription(s), "ok": err == nil, "locator": via}
		if a.DryRun {
			r["result"] = located
		} else {
			r["result"] = out
		}
		if err != nil {
			r["error"] = fmt.Sprintf("第 %d 步 %s 失败：%v（定位用了 %s）", i+1, demoDescription(s), err, via)
			if s.Optional && exitCode(err) != 3 && ctx.Err() == nil {
				r["optional"] = true
				results = append(results, r)
				continue
			}
			diff, e := call("snapshot", map[string]any{"interactive": true, "diff": true})
			if e == nil {
				r["diff"] = diff["snapshot"]
			} else {
				r["diff"] = "快照 diff 获取失败：" + e.Error()
			}
			results = append(results, r)
			return redactReplay(finish(false), a.Vars), nil
		}
		results = append(results, r)
	}
	return redactReplay(finish(true), a.Vars), nil
}

// A redacted query value is an explicit wildcard. All other URL parts and
// parameter values must match, including non-secret query parameters.
func demoURLMatches(expected, actual string) bool {
	e, err := url.Parse(expected)
	if err != nil {
		return false
	}
	u, err := url.Parse(actual)
	if err != nil {
		return false
	}
	params := func(want, got url.Values) bool {
		if len(want) != len(got) {
			return false
		}
		for k, list := range want {
			values := got[k]
			if len(list) != len(values) {
				return false
			}
			for i, v := range list {
				if v != "***" && v != values[i] {
					return false
				}
			}
		}
		return true
	}
	if e.Scheme != u.Scheme || e.Host != u.Host || e.EscapedPath() != u.EscapedPath() || !params(e.Query(), u.Query()) {
		return false
	}
	if strings.Contains(e.Fragment, "=") {
		want, _ := url.ParseQuery(e.Fragment)
		got, _ := url.ParseQuery(u.Fragment)
		return params(want, got)
	}
	return e.Fragment == u.Fragment
}

func redactReplay(out map[string]any, vars map[string]string) map[string]any {
	var scrub func(any) any
	scrub = func(value any) any {
		switch v := value.(type) {
		case string:
			for _, secret := range vars {
				if secret != "" {
					v = strings.ReplaceAll(v, secret, "***")
				}
			}
			return v
		case map[string]any:
			for k, x := range v {
				v[k] = scrub(x)
			}
			return v
		case []map[string]any:
			for _, x := range v {
				scrub(x)
			}
			return v
		case []any:
			for i, x := range v {
				v[i] = scrub(x)
			}
			return v
		default:
			return value
		}
	}
	return scrub(out).(map[string]any)
}
