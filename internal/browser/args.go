package browser

import (
	"encoding/json"
	"fmt"
	"loom/internal/control"
	"math"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
)

const ErrTakeover = "用户已接管这个标签"

// takeoverMessage explains a refused write on a tab the user holds. It keeps
// the ErrTakeover prefix for existing callers, then names the tab, the rejected
// operation, the read-only commands that still work and the next steps so an
// Agent does not blindly retry writes on the same tab.
func takeoverMessage(tab, op string) string {
	if tab == "" {
		tab = "当前"
	}
	return fmt.Sprintf("%s（标签 %s，被拒操作：%s）；仍可用的只读命令：tabs、snapshot、text、console、network；请勿对该标签重复重试写操作；可等待用户在 Argo 浏览器点「交还 Agent」，或用 open --new 新开独立标签操作而不打扰用户", ErrTakeover, tab, op)
}

// timeoutOps accept an explicit timeout in milliseconds (1..600000) that
// extends the operation's wait budget and the host command deadline.
var timeoutOps = map[string]bool{
	"eval": true, "snapshot": true, "find": true, "type": true,
	"scroll": true, "screenshot": true, "pdf": true, "upload": true,
}

type opSpec struct {
	readOnly bool     // still allowed while the user has taken the tab over
	keys     []string // args the op accepts
}

var ops = map[string]opSpec{
	"tabs":       {readOnly: true},
	"history":    {readOnly: true, keys: []string{"limit"}},
	"ask-user":   {keys: []string{"message", "timeout", "untilUrl", "point"}},
	"use":        {readOnly: true},
	"batch":      {},
	"open":       {keys: []string{"url", "new", "newTab", "timeout"}},
	"goto":       {keys: []string{"url", "snapshot", "diff", "timeout"}},
	"back":       {keys: []string{"snapshot", "diff", "timeout"}},
	"forward":    {keys: []string{"snapshot", "diff", "timeout"}},
	"reload":     {keys: []string{"hard", "snapshot", "diff", "timeout"}},
	"snapshot":   {readOnly: true, keys: []string{"interactive", "diff", "viewport", "max", "root", "timeout"}},
	"find":       {readOnly: true, keys: []string{"role", "name", "text", "label", "placeholder", "testId", "exact", "limit", "root", "frame", "scroll", "scrollSteps", "timeout"}},
	"locate":     {readOnly: true, keys: []string{"target", "state", "timeout"}},
	"click":      {keys: []string{"ref", "x", "y", "button", "clickCount", "timeout", "snapshot", "diff"}},
	"fill":       {keys: []string{"ref", "text", "timeout", "snapshot", "diff"}},
	"type":       {keys: []string{"text", "snapshot", "diff", "timeout"}},
	"press":      {keys: []string{"key", "ref", "timeout", "snapshot", "diff"}},
	"hover":      {keys: []string{"ref", "x", "y", "timeout", "snapshot", "diff"}},
	"select":     {keys: []string{"ref", "value", "values", "timeout", "snapshot", "diff"}},
	"scroll":     {keys: []string{"ref", "dx", "dy", "snapshot", "diff", "timeout"}},
	"drag":       {keys: []string{"ref", "to", "offset", "by", "timeout", "snapshot", "diff"}},
	"downloads":  {readOnly: true, keys: []string{"wait", "since"}},
	"wait":       {readOnly: true, keys: []string{"ms", "text", "url", "load", "timeout"}},
	"screenshot": {readOnly: true, keys: []string{"full", "annotate", "ref", "selector", "clip", "dpr", "padding", "waitIdle", "copy", "width", "height", "hideSelectors", "scrollSelector", "savePath", "timeout"}},
	"pdf":        {readOnly: true, keys: []string{"paper", "landscape", "timeout"}},
	"eval":       {keys: []string{"script", "timeout"}},
	"text":       {readOnly: true},
	"console":    {readOnly: true, keys: []string{"errors", "since", "limit"}},
	"dialog":     {keys: []string{"action", "text", "snapshot", "diff"}},
	"upload":     {keys: []string{"ref", "paths", "snapshot", "diff", "timeout"}},
	"network":    {readOnly: true, keys: []string{"failed", "filter", "since", "limit"}},
	"close":      {},
}

var (
	tabID = regexp.MustCompile(`^t[1-9][0-9]{0,9}$`)
	refID = regexp.MustCompile(`^(f[0-9]{1,6})?e[0-9]{1,9}$`)
	// frameID names an iframe of the tab (find --frame f2, v1.42).
	frameID = regexp.MustCompile(`^f[0-9]{1,6}$`)
	runID   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	// ariaRole is a role name for find --role (button, textbox, …).
	ariaRole = regexp.MustCompile(`^[a-z]{2,32}$`)
)

// NormalizeTab accepts t3 or 3.
func NormalizeTab(s string) (string, bool) {
	if s != "" && s[0] >= '1' && s[0] <= '9' {
		s = "t" + s
	}
	return s, tabID.MatchString(s)
}

// NormalizeRef accepts @e3, e3 and ref=e3; refs inside an iframe carry its
// frame name (f2e3, v1.42).
func NormalizeRef(s string) (string, bool) {
	s = strings.TrimPrefix(strings.TrimPrefix(s, "ref="), "@")
	return s, refID.MatchString(s)
}

// CheckURL allows what an agent may open: http(s) and about:blank.
func CheckURL(raw string) error {
	if raw == "about:blank" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return usage("只能打开 http/https 地址或 about:blank：%q", raw)
	}
	return nil
}

func usage(format string, args ...any) error {
	return &control.Error{Msg: fmt.Sprintf(format, args...), Code: control.CodeUsage}
}

func failed(format string, args ...any) error {
	return &control.Error{Msg: fmt.Sprintf(format, args...), Code: control.CodeFailed}
}

// checkArgs decodes args and keeps only what the op accepts.
func checkArgs(op string, spec opSpec, raw json.RawMessage) (map[string]any, error) {
	args := map[string]any{}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, usage("%s 的参数应为 JSON 对象", op)
		}
	}
	for k := range args {
		allowed := false
		for _, a := range spec.keys {
			allowed = allowed || a == k
		}
		if !allowed {
			return nil, usage("%s 不接受参数 %q", op, k)
		}
	}
	str := func(k string) (string, bool) { s, ok := args[k].(string); return s, ok }
	switch op {
	case "reload":
		if v, exists := args["hard"]; exists {
			if _, ok := v.(bool); !ok {
				return nil, usage("reload hard 应为 boolean")
			}
		}
	case "history":
		if n, exists := args["limit"]; exists {
			v, ok := n.(float64)
			if !ok || v < 1 || v > 200 || v != math.Trunc(v) {
				return nil, usage("history limit 应为 1..200")
			}
		}
	case "ask-user":
		message, ok := str("message")
		if !ok || strings.TrimSpace(message) == "" || len([]rune(message)) > 200 {
			return nil, usage("ask-user 需要 1..200 字的说明")
		}
		if n, exists := args["timeout"]; exists {
			v, ok := n.(float64)
			if !ok || v < 1 || v > 3600 || v != math.Trunc(v) {
				return nil, usage("ask-user timeout 应为 1..3600 秒")
			}
		} else {
			args["timeout"] = float64(600)
		}
		// B-02: finished on its own once the main frame reaches this URL prefix.
		if _, exists := args["untilUrl"]; exists {
			u, ok := str("untilUrl")
			if !ok || len(u) > 2048 {
				return nil, usage("ask-user untilUrl 应为 http(s) URL 前缀（最多 2048 字节）")
			}
			if err := CheckURL(u); err != nil {
				return nil, err
			}
		}
		// Outline this element until the request ends. Only a ref of the
		// tab's own snapshot can name it, so nothing here reaches a page the
		// Agent may not operate; the Mac says why when it cannot be shown.
		if v, exists := args["point"]; exists {
			s, _ := v.(string)
			id, ok := NormalizeRef(s)
			if !ok {
				return nil, usage("ask-user point 应为元素 ref（如 @e12）：%q", s)
			}
			args["point"] = id
		}
	case "open", "goto":
		for _, key := range []string{"new", "newTab"} {
			if v, exists := args[key]; exists {
				if _, ok := v.(bool); !ok {
					return nil, usage("%s 应为 boolean", key)
				}
			}
		}
		u, ok := str("url")
		if !ok {
			return nil, usage("%s 需要 url", op)
		}
		if err := CheckURL(u); err != nil {
			return nil, err
		}
	case "click", "hover":
		if v, ok := args["button"]; ok && v != "left" && v != "right" {
			return nil, usage("button 应为 left/right")
		}
		if v, ok := args["clickCount"]; ok && v != float64(1) && v != float64(2) {
			return nil, usage("clickCount 应为 1/2")
		}
		if _, ok := args["ref"]; ok {
			break
		}
		_, xok := args["x"].(float64)
		_, yok := args["y"].(float64)
		if !xok || !yok {
			return nil, usage("%s 需要 ref 或 x,y", op)
		}
	case "fill", "select":
		key := map[string]string{"fill": "text", "select": "value"}[op]
		_, single := str(key)
		values, multi := args["values"].([]any)
		if !single && !(op == "select" && multi && len(values) > 0) {
			return nil, usage("%s 需要 ref 和 %s", op, key)
		}
		for _, v := range values {
			if _, ok := v.(string); !ok {
				return nil, usage("select values 应为字符串数组")
			}
		}
		if _, ok := args["ref"]; !ok {
			return nil, usage("%s 需要 ref", op)
		}
	case "type":
		if _, ok := str("text"); !ok {
			return nil, usage("type 需要文本")
		}
	case "press":
		if k, ok := str("key"); !ok || k == "" {
			return nil, usage("press 需要键名")
		}
	case "eval":
		if s, ok := str("script"); !ok || s == "" {
			return nil, usage("eval 需要脚本")
		}
	case "scroll":
		_, xok := args["dx"].(float64)
		_, yok := args["dy"].(float64)
		if !xok || !yok {
			return nil, usage("scroll 需要 dx dy")
		}
	case "snapshot":
		for _, k := range []string{"interactive", "diff", "viewport"} {
			if v, ok := args[k]; ok {
				if _, ok = v.(bool); !ok {
					return nil, usage("%s 应为 boolean", k)
				}
			}
		}
		if v, ok := args["max"]; ok {
			if n, ok := v.(float64); !ok || n < 1 || n > 100000 || n != float64(int(n)) {
				return nil, usage("max 应为 1..100000 的行数")
			}
		}
		if err := checkRoot(args); err != nil {
			return nil, err
		}
	case "find":
		if v, exists := args["scroll"]; exists {
			if _, ok := v.(bool); !ok {
				return nil, usage("find scroll 应为 boolean")
			}
		}
		if v, exists := args["scrollSteps"]; exists {
			n, ok := v.(float64)
			if !ok || n < 1 || n > 200 || n != math.Trunc(n) || args["scroll"] != true {
				return nil, usage("scrollSteps 应为 1..200，且需要 scroll=true")
			}
		}
		kinds := 0
		for _, k := range []string{"role", "text", "label", "placeholder", "testId"} {
			if v, ok := args[k]; ok {
				s, ok := v.(string)
				if !ok || strings.TrimSpace(s) == "" || len(s) > 1000 {
					return nil, usage("find 的 %s 应为非空字符串（最多 1000 字节）", k)
				}
				kinds++
			}
		}
		if kinds != 1 {
			return nil, usage("find 需要 role、text、label、placeholder、testId 之一")
		}
		if v, ok := args["role"]; ok && !ariaRole.MatchString(v.(string)) {
			return nil, usage("不是 ARIA 角色名：%q", v)
		}
		if v, ok := args["name"]; ok {
			if s, ok := v.(string); !ok || len(s) > 1000 {
				return nil, usage("find 的 name 应为字符串")
			}
			if _, ok := args["role"]; !ok {
				return nil, usage("find 的 name 只和 role 一起用")
			}
		}
		if v, ok := args["exact"]; ok {
			if _, ok := v.(bool); !ok {
				return nil, usage("exact 应为 boolean")
			}
		}
		if v, ok := args["limit"]; ok {
			if n, ok := v.(float64); !ok || n < 1 || n > 200 || n != float64(int(n)) {
				return nil, usage("limit 应为 1..200")
			}
		}
		if err := checkRoot(args); err != nil {
			return nil, err
		}
		if v, ok := args["frame"]; ok {
			if s, ok := v.(string); !ok || !frameID.MatchString(strings.TrimPrefix(s, "@")) {
				return nil, usage("--frame 应为 f2 这样的 frame 名：%v", v)
			}
			if _, ok := args["root"]; ok {
				return nil, usage("find 的 --frame 和 --root 只能用一个")
			}
			args["frame"] = strings.TrimPrefix(args["frame"].(string), "@")
		}
	case "drag":
		if err := checkDragArgs(args); err != nil {
			return nil, err
		}
	case "downloads":
		if v, ok := args["wait"]; ok {
			if n, ok := v.(float64); !ok || n < 0 || n > MaxDownloadWait {
				return nil, usage("wait 应为 0..%d 秒", MaxDownloadWait)
			}
		}
		if v, ok := args["since"]; ok {
			if n, ok := v.(float64); !ok || n < 0 || n != float64(int64(n)) {
				return nil, usage("since 应为非负整数序号")
			}
		}
	case "console", "network":
		for _, k := range []string{"errors", "failed"} {
			if v, ok := args[k]; ok {
				if _, ok := v.(bool); !ok {
					return nil, usage("%s 应为 boolean", k)
				}
			}
		}
		if v, ok := args["since"]; ok {
			if n, ok := v.(float64); !ok || n < 0 || n != float64(int64(n)) {
				return nil, usage("since 应为非负整数序号")
			}
		}
		if v, ok := args["limit"]; ok {
			if n, ok := v.(float64); !ok || n < 1 || n > 500 || n != float64(int(n)) {
				return nil, usage("limit 应为 1..500")
			}
		}
		if v, ok := args["filter"]; ok {
			if s, ok := v.(string); !ok || len(s) > 500 {
				return nil, usage("filter 应为字符串（最多 500 字节）")
			}
		}
	case "dialog":
		action := ""
		if v, ok := args["action"]; ok {
			action, _ = v.(string)
			if action != "accept" && action != "dismiss" {
				return nil, usage("dialog 只接受 accept 或 dismiss")
			}
		}
		if v, ok := args["text"]; ok {
			if s, ok := v.(string); !ok || len(s) > 64<<10 {
				return nil, usage("dialog 的 text 应为字符串（最多 64 KiB）")
			}
			if action != "accept" {
				return nil, usage("--text 只和 dialog accept 一起用（回答 prompt）")
			}
		}
	case "upload":
		list, ok := args["paths"].([]any)
		if !ok || len(list) == 0 || len(list) > MaxUploadFiles {
			return nil, usage("upload 需要 1 到 %d 个文件路径", MaxUploadFiles)
		}
		for _, v := range list {
			s, ok := v.(string)
			if !ok || !strings.HasPrefix(s, "/") || len(s) > 4096 || strings.ContainsAny(s, "\x00\r\n") {
				return nil, usage("upload 的文件路径应为远程上的绝对路径：%v", v)
			}
		}
	case "wait":
		modes := 0
		if v, ok := args["url"]; ok {
			s, ok := v.(string)
			if !ok {
				return nil, usage("wait url 应为字符串")
			}
			if err := CheckURL(s); err != nil {
				return nil, err
			}
			modes++
		}
		if v, ok := args["ms"]; ok {
			n, ok := v.(float64)
			if !ok || n < 0 || n > 600000 {
				return nil, usage("wait ms 应为 0..600000")
			}
			modes++
		}
		if v, ok := args["text"]; ok {
			if _, ok := v.(string); !ok {
				return nil, usage("wait text 应为字符串")
			}
			modes++
		}
		if v, ok := args["load"]; ok {
			if v != true {
				return nil, usage("wait load 应为 true")
			}
			modes++
		}
		if modes != 1 {
			return nil, usage("wait 需要 ms、text 或 load 之一")
		}
		if v, ok := args["timeout"]; ok {
			n, ok := v.(float64)
			if !ok || n <= 0 || n > 600000 {
				return nil, usage("wait timeout 应为 1..600000")
			}
		}
	case "locate":
		b, err := json.Marshal(args["target"])
		if err != nil {
			return nil, usage("locate target 无效")
		}
		var target DemoTarget
		if err := decode(b, &target); err != nil || (target.Role == "" && target.TestID == "" && target.CSS == "") {
			return nil, usage("locate 需要语义 target")
		}
		if state, ok := str("state"); !ok || (state != "visible" && state != "hidden") {
			return nil, usage("locate state 应为 visible/hidden")
		}

	case "screenshot":
		if err := checkScreenshotArgs(args); err != nil {
			return nil, err
		}
	case "pdf":
		if err := checkPDFArgs(args); err != nil {
			return nil, err
		}
	}
	if op != "snapshot" {
		// Write ops: --snapshot (interactive snapshot after the action) or
		// --diff (changes since the last snapshot).
		for _, k := range []string{"snapshot", "diff"} {
			if v, ok := args[k]; ok {
				if _, ok := v.(bool); !ok {
					return nil, usage("%s 的 %s 应为布尔值", op, k)
				}
			}
		}
		if args["snapshot"] == true && args["diff"] == true {
			return nil, usage("%s 的 snapshot 和 diff 只能选一个", op)
		}
	}
	if op != "wait" {
		if v, ok := args["timeout"]; ok {
			switch {
			case op == "open" || navigates(op):
				if n, ok := v.(float64); !ok || n < 1 || n > float64(MaxNavigationTimeout.Milliseconds()) || n != math.Trunc(n) {
					return nil, usage("%s 的 timeout 应为 1..%d 整数毫秒", op, MaxNavigationTimeout.Milliseconds())
				}
			case timeoutOps[op]:
				if n, ok := v.(float64); !ok || n < 1 || n > float64(MaxTimeout.Milliseconds()) || n != math.Trunc(n) {
					return nil, usage("%s 的 timeout 应为 1..%d 整数毫秒", op, MaxTimeout.Milliseconds())
				}
			default:
				if n, ok := v.(float64); !ok || n < 0 || n > float64(MaxTimeout.Milliseconds()) {
					return nil, usage("%s 的 timeout 应为 0..600000 毫秒", op)
				}
			}
		}
	}
	if r, ok := args["ref"]; ok {
		s, _ := r.(string)
		id, ok := NormalizeRef(s)
		if !ok {
			return nil, usage("元素 ref 应形如 @e12：%q", s)
		}
		args["ref"] = id
	}
	return args, nil
}

// checkDragArgs: drag @eA (to @eB [offset x,y] | by dx,dy) (v1.42).
func checkDragArgs(args map[string]any) error {
	if _, ok := args["ref"]; !ok {
		return usage("drag 需要起点元素 ref（如 @e12）")
	}
	pair := func(k string) error {
		v, ok := args[k]
		if !ok {
			return nil
		}
		arr, ok := v.([]any)
		if ok && len(arr) == 2 {
			x, xok := arr[0].(float64)
			y, yok := arr[1].(float64)
			if xok && yok && math.Abs(x) <= 100000 && math.Abs(y) <= 100000 {
				return nil
			}
		}
		return usage("drag 的 %s 应为 x,y 两个数（绝对值不超过 100000）", k)
	}
	if err := pair("offset"); err != nil {
		return err
	}
	if err := pair("by"); err != nil {
		return err
	}
	to, hasTo := args["to"]
	_, hasBy := args["by"]
	switch {
	case hasTo && hasBy:
		return usage("drag 的 to 和 by 只能用一个")
	case !hasTo && !hasBy:
		return usage("drag 需要终点：@eB、--to @eB 或 --by dx,dy")
	case hasBy && args["offset"] != nil:
		return usage("drag 的 offset 只和 to 一起用")
	}
	if hasTo {
		s, _ := to.(string)
		id, ok := NormalizeRef(s)
		if !ok {
			return usage("drag 的终点应为元素 ref（如 @e12）：%q", s)
		}
		args["to"] = id
	}
	return nil
}

// checkRoot normalizes snapshot/find --root @eN.
func checkRoot(args map[string]any) error {
	v, ok := args["root"]
	if !ok {
		return nil
	}
	s, _ := v.(string)
	id, ok := NormalizeRef(s)
	if !ok {
		return usage("root 应为元素 ref（如 @e12）：%q", s)
	}
	args["root"] = id
	return nil
}

// checkScreenshotArgs validates the v1.24 capture options. The region selectors
// are mutually exclusive: a document figure is either the whole page, one
// element (ref or CSS selector) or an explicit page-coordinate rectangle.
// copy asks the Mac to also put the PNG on its clipboard; the Mac allows it
// only while its Mac-capability clipboard switch is on (v1.13).
func checkScreenshotArgs(args map[string]any) error {
	for _, k := range []string{"full", "annotate", "waitIdle", "copy"} {
		if v, ok := args[k]; ok {
			if _, ok := v.(bool); !ok {
				return usage("screenshot 的 %s 应为布尔值", k)
			}
		}
	}
	regions := 0
	if b, _ := args["full"].(bool); b {
		regions++
	}
	for _, k := range []string{"ref", "selector", "clip"} {
		if _, ok := args[k]; ok {
			regions++
		}
	}
	if regions > 1 {
		return usage("screenshot 一次只能用 full、ref、selector、clip 之一")
	}
	if v, ok := args["selector"]; ok {
		s, ok := v.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return usage("selector 需要 CSS 选择器")
		}
		if len(s) > 2000 {
			return usage("selector 太长（最多 2000 字符）")
		}
	}
	if v, ok := args["clip"]; ok {
		if err := checkClip(v); err != nil {
			return err
		}
	}
	if v, ok := args["dpr"]; ok {
		n, ok := v.(float64)
		if !ok || (n != 1 && n != 2) {
			return usage("dpr 只能是 1 或 2")
		}
	}
	if v, ok := args["padding"]; ok {
		n, ok := v.(float64)
		if !ok || n < 0 || n > 1000 {
			return usage("padding 应为 0 到 1000 的像素数")
		}
	}
	hasWidth := false
	if v, ok := args["width"]; ok {
		n, ok := v.(float64)
		if !ok || !(n >= 320 && n <= 3840 && n == math.Trunc(n)) {
			return usage("width 应为 320..3840 的整数像素")
		}
		hasWidth = true
	}
	hasHeight := false
	if v, ok := args["height"]; ok {
		n, ok := v.(float64)
		if !ok || !(n >= 240 && n <= 2160 && n == math.Trunc(n)) {
			return usage("height 应为 240..2160 的整数像素")
		}
		hasHeight = true
	}
	hasHide := false
	if v, ok := args["hideSelectors"]; ok {
		list, ok := v.([]any)
		if !ok || len(list) == 0 || len(list) > 20 {
			return usage("hideSelectors 应为 1..20 个非空 CSS 选择器")
		}
		cleaned := make([]string, 0, len(list))
		for _, item := range list {
			s, ok := item.(string)
			trimmed := strings.TrimSpace(s)
			if !ok || trimmed == "" || len(trimmed) > 500 {
				return usage("hideSelectors 的每一项应为非空 CSS 选择器（最多 500 字节）")
			}
			cleaned = append(cleaned, trimmed)
		}
		args["hideSelectors"] = cleaned
		hasHide = true
	}
	hasScroll := false
	if v, ok := args["scrollSelector"]; ok {
		s, ok := v.(string)
		trimmed := strings.TrimSpace(s)
		if !ok || trimmed == "" || len(trimmed) > 2000 {
			return usage("scrollSelector 应为非空 CSS 选择器（最多 2000 字节）")
		}
		args["scrollSelector"] = trimmed
		hasScroll = true
	}
	if v, ok := args["savePath"]; ok {
		s, ok := v.(string)
		if !ok || s == "" || !filepath.IsAbs(s) || len(s) > 4096 ||
			strings.ContainsAny(s, "\x00\r\n") || strings.HasSuffix(s, "/") ||
			strings.HasSuffix(s, string(filepath.Separator)) ||
			strings.HasSuffix(s, "/.") || strings.HasSuffix(s, "/..") {
			return usage("savePath 应为非空绝对文件路径（最多 4096 字节，不能以 / 结尾）")
		}
	}
	offscreen := hasWidth || hasHeight || hasHide
	if offscreen {
		if ann, _ := args["annotate"].(bool); ann {
			return usage("指定宽屏视口或隐藏元素时不能同时开启 --annotate；请先取消宽屏/隐藏参数或直接用 --selector")
		}
		if _, hasRef := args["ref"]; hasRef {
			return usage("指定宽屏视口或隐藏元素时请用 --selector 代替 --ref（后台宽屏视图不复用当前标签的临时 ref）")
		}
	}
	if hasScroll {
		if ann, _ := args["annotate"].(bool); ann {
			return usage("scrollSelector 不能与 annotate 同时使用")
		}
		if _, hasRef := args["ref"]; hasRef {
			return usage("scrollSelector 不能与 ref 同时使用；请改用 --selector 配合 --scroll-selector，或单独使用 --ref")
		}
		_, hasSelector := args["selector"]
		if args["full"] != true && !hasSelector {
			return usage("scrollSelector 只能配合 full=true 或 selector 使用")
		}
	}
	return nil
}

// screenshotMutates reports whether a validated screenshot command mutates the
// live tab (scrolling, hiding fixed headers, etc.). Explicit offscreen captures
// (width, height, or hideSelectors) run in a separate background view and never
// touch the live tab; plain viewport captures also leave the live tab untouched.
// Mirrors Mac's BrowserCapturePolicy.mutates.
func screenshotMutates(args map[string]any) bool {
	if args["width"] != nil {
		return false
	}
	if args["height"] != nil {
		return false
	}
	switch hs := args["hideSelectors"].(type) {
	case []string:
		if len(hs) > 0 {
			return false
		}
	case []any:
		if len(hs) > 0 {
			return false
		}
	}
	if args["full"] == true {
		return true
	}
	if ref, _ := args["ref"].(string); ref != "" {
		return true
	}
	if sel, _ := args["selector"].(string); strings.TrimSpace(sel) != "" {
		return true
	}
	if args["clip"] != nil {
		return true
	}
	if sc, _ := args["scrollSelector"].(string); strings.TrimSpace(sc) != "" {
		return true
	}
	if pad, _ := args["padding"].(float64); pad > 0 {
		return true
	}
	return false
}

// checkClip accepts [x, y, width, height] in page CSS pixels.
func checkClip(v any) error {
	arr, ok := v.([]any)
	if !ok || len(arr) != 4 {
		return usage("clip 应为 x,y,w,h 四个数字")
	}
	var n [4]float64
	for i, e := range arr {
		f, ok := e.(float64)
		if !ok {
			return usage("clip 应为 x,y,w,h 四个数字")
		}
		n[i] = f
	}
	if n[0] < 0 || n[1] < 0 || n[2] <= 0 || n[3] <= 0 {
		return usage("clip 的 x,y 不能为负，w,h 必须大于 0")
	}
	return nil
}

func checkPDFArgs(args map[string]any) error {
	if v, ok := args["paper"]; ok {
		s, ok := v.(string)
		if !ok {
			return usage("paper 只能是 A4 或 Letter")
		}
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "a4":
			args["paper"] = "A4"
		case "letter":
			args["paper"] = "Letter"
		default:
			return usage("paper 只能是 A4 或 Letter")
		}
	}
	if v, ok := args["landscape"]; ok {
		if _, ok := v.(bool); !ok {
			return usage("landscape 应为布尔值")
		}
	}
	return nil
}

// IsPNG checks the PNG signature.
func IsPNG(b []byte) bool { return len(b) >= 8 && string(b[:8]) == "\x89PNG\r\n\x1a\n" }

// IsPDF checks the PDF header.
func IsPDF(b []byte) bool { return len(b) >= 5 && string(b[:5]) == "%PDF-" }
