package browser

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// bigSnapshotLines is the size from which a snapshot tells the Agent how to
// ask for less next time.
const bigSnapshotLines = 120

// Format renders one command result the way `loomd browser` prints it; the
// MCP tools return the same text, so an Agent sees one compact form.
func Format(op string, out map[string]any) string {
	var b strings.Builder
	str := func(k string) string { s, _ := out[k].(string); return s }
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	switch op {
	case "history":
		entries, _ := out["entries"].([]any)
		for _, v := range entries {
			e, _ := v.(map[string]any)
			state := "成功"
			if e["ok"] != true {
				state = fmt.Sprint(e["error"])
			}
			line("#%v %v %v：%s　%v　%v", e["seq"], e["at"], e["command"], state, e["target"], e["url"])
		}
		if len(entries) == 0 {
			line("（没有 Agent 操作记录）")
		}
	case "replay":
		results, _ := out["results"].([]any)
		for _, v := range results {
			r, _ := v.(map[string]any)
			if r["ok"] == true {
				mode := "完成"
				if out["dryRun"] == true {
					mode = "定位通过"
				}
				line("第 %v 步 %v：%s（定位用了 %v）", r["step"], r["description"], mode, r["locator"])
				if result, ok := r["result"].(map[string]any); ok {
					b, _ := json.Marshal(result)
					line("  %s", b)
				}
			} else {
				line("%v", r["error"])
				if r["optional"] == true {
					line("  [可选等待提示，继续]")
				}
			}
			if diff, ok := r["diff"].(string); ok {
				line("快照 diff：\n%s", diff)
			}
		}
	case "tabs":
		cur := str("current")
		if host, _ := out["host"].(map[string]any); host != nil {
			connected, _ := host["connected"].(bool)
			available, _ := host["available"].(bool)
			if !connected {
				line("本地 Argo 客户端未连接；下面是上次保存的只读目录，网页操作不可用。")
			} else if !available {
				line("本地浏览器已连接，但当前连接/工作区未允许 Agent 操作。")
			}
		}
		tabs, _ := out["tabs"].([]any)
		if len(tabs) == 0 {
			line("（没有标签）")
		}
		for _, t := range tabs {
			m, _ := t.(map[string]any)
			id, _ := m["id"].(string)
			mark := " "
			if id == cur {
				mark = "*"
			}
			owner, _ := m["owner"].(string)
			title, _ := m["title"].(string)
			u, _ := m["url"].(string)
			extra := ""
			if g, _ := m["granted"].(bool); g {
				extra = " [用户交办]"
			}
			if tk, _ := m["takeover"].(bool); tk {
				extra += " [用户接管中]"
			}
			line("%s %s\t%s%s\t%s\t%s", mark, id, owner, extra, title, u)
		}
	case "open", "use":
		t, _ := out["tab"].(map[string]any)
		id, _ := t["id"].(string)
		u, _ := t["url"].(string)
		line("%s\t%s", id, u)
		switch {
		case out["reason"] == reasonTabLimit:
			line("没有新开页面：你的标签已达上限（%v 个），改在最久没用的标签里打开；要并排比较请先 close 不用的标签（上限在设置 › 浏览器里调）", out["limit"])
		case out["reused"] == true:
			line("已有同一页面：复用并切到前台，没有重新加载（要刷新用 reload，要另开一份用 open --new）")
		}
		if nav, _ := out["navigation"].(map[string]any); nav != nil && nav["state"] != "loaded" {
			line("%s", navigationLine(nav))
		}
	case "snapshot":
		text := strings.TrimRight(str("snapshot"), "\n")
		line("%s", text)
		if n := strings.Count(text, "\n") + 1; n > bigSnapshotLines {
			line("[快照 %d 行；只为操作用 snapshot -i，只看某个区域用 --root @ref，操作后只看变化用 --diff，比整页重拍省 token]", n)
		}
	case "find":
		matches, _ := out["matches"].([]any)
		if len(matches) == 0 {
			line("没有匹配的元素（%s）", str("selector"))
		}
		for _, m := range matches {
			mm, _ := m.(map[string]any)
			l, _ := mm["line"].(string)
			line("%s", l)
		}
		if total, _ := out["total"].(float64); int(total) > len(matches) {
			line("[共 %d 个匹配，只列出前 %d 个；用 --limit、--exact 或 --root 缩小范围]", int(total), len(matches))
		}
		if errs, _ := out["frameErrors"].([]any); len(errs) > 0 {
			parts := make([]string, 0, len(errs))
			for _, e := range errs {
				m, _ := e.(map[string]any)
				parts = append(parts, fmt.Sprintf("%v（%v）", m["frame"], m["error"]))
			}
			line("[这些 frame 没能查找：%s]", strings.Join(parts, "；"))
		}
		if search, _ := out["search"].(map[string]any); search != nil {
			state := "搜索结束"
			if search["limited"] == true {
				state = "达到搜索上限；用 --root/--frame 缩小范围，或提高 --scroll-steps（最多 200）"
			}
			line("[滚动查找 %v 次；%s]", search["steps"], state)
			ranges, _ := search["containers"].([]any)
			for _, v := range ranges {
				c, _ := v.(map[string]any)
				line("  %v @%v %v：y=%v → %v / %v", c["frame"], c["ref"], c["label"], c["from"], c["to"], c["end"])
			}
		}
	case "downloads":
		list, _ := out["downloads"].([]any)
		for _, d := range list {
			m, _ := d.(map[string]any)
			line("%s", downloadLine(m))
		}
		switch timedOut, _ := out["timedOut"].(bool); {
		case timedOut && len(list) == 0:
			line("[等待 %v 秒没有新的下载]", out["waited"])
		case timedOut:
			line("[等待 %v 秒后仍有 %v 个下载未完成]", out["waited"], out["pending"])
		case len(list) == 0:
			line("（没有 Agent 下载）")
		}
	case "console", "network":
		entries, _ := out["entries"].([]any)
		if len(entries) == 0 {
			line("（没有记录）")
		}
		for _, e := range entries {
			m, _ := e.(map[string]any)
			line("%s", observeLine(op, m))
		}
		if op == "network" {
			for _, l := range networkSummary(entries) {
				line("失败汇总：%s", l)
			}
		}
		last, _ := out["last"].(float64)
		note := fmt.Sprintf("[最新序号 %d；下次加 --since %d 只看新的", int(last), int(last))
		if total, _ := out["total"].(float64); int(total) > len(entries) {
			note += fmt.Sprintf("；共 %d 条匹配，只列出最新 %d 条", int(total), len(entries))
		}
		if dropped, _ := out["dropped"].(float64); dropped > 0 {
			note += fmt.Sprintf("；有 %d 条更早或过密的记录已丢弃", int(dropped))
		}
		line("%s]", note)
	case "text":
		line("%s", strings.TrimRight(str("text"), "\n"))
	case "eval":
		v, _ := json.Marshal(out["value"])
		line("%s", v)
	case "screenshot":
		w, h := out["width"], out["height"]
		if w != nil && h != nil {
			line("已保存 %s（%v×%v，%v 字节）", out["path"], w, h, out["bytes"])
		} else {
			line("已保存 %s（%v 字节）", out["path"], out["bytes"])
		}
		if c, _ := out["copied"].(bool); c {
			line("已放进 Mac 剪贴板，可以直接 Cmd+V 粘贴")
		}
		if idle, ok := out["idle"].(bool); ok && !idle {
			line("注意：等待超时，页面仍未空闲（%v），截图可能缺内容", out["pending"])
		}
	case "pdf":
		line("已保存 %s（%v 字节）", out["path"], out["bytes"])
	case "dialog":
		if _, handled := out["handled"]; !handled {
			if d, _ := out["dialog"].(map[string]any); d != nil {
				line("%s", dialogLine(d))
			} else {
				line("没有待处理的对话框")
			}
			break
		}
		line("%s", actionLine(op, out))
		writeFeedback(&b, out)
	case "ask-user", "click", "hover", "fill", "select", "type", "press", "scroll", "goto", "back", "forward", "reload", "upload", "drag":
		line("%s", actionLine(op, out))
		writeFeedback(&b, out)
	default:
		line("ok")
	}
	// BG51-01: the Mac reloaded the tab after its web process crashed.
	if out["crashed"] == true {
		return "注意：这个标签的网页进程崩溃过，Argo 已重新加载；之前的页面状态（表单内容、滚动位置）可能已丢失，请重新 snapshot 确认。\n" + b.String()
	}
	return b.String()
}

func actionLine(op string, out map[string]any) string {
	switch op {
	case "click":
		return "已点击"
	case "hover":
		return "已悬停"
	case "fill":
		v, _ := out["value"].(string)
		return "已填写，当前值：" + clip(v, 200)
	case "select":
		v, _ := json.Marshal(out["selected"])
		return "已选择 " + string(v)
	case "type":
		return fmt.Sprintf("已输入 %v 个字符", out["typed"])
	case "press":
		return fmt.Sprintf("已按 %v", out["pressed"])
	case "dialog":
		if out["handled"] == "accept" {
			return "已确认对话框"
		}
		return "已取消对话框"
	case "upload":
		names, _ := json.Marshal(out["files"])
		return "已选择文件 " + string(names)
	case "scroll":
		if s, _ := out["scroll"].(map[string]any); s != nil {
			where := ""
			if sc, _ := s["scroller"].(string); sc != "" && sc != "document" {
				where = "（" + clip(sc, 80) + "）"
			}
			return fmt.Sprintf("已滚动%s，当前滚动位置 %v,%v", where, s["x"], s["y"])
		}
		return "已滚动"
	case "drag":
		return dragLine(out)
	case "ask-user":
		// `point` outlines are a courtesy: the request itself was served, but
		// the user saw no frame, so the Agent should not assume they found it.
		if pointed, ok := out["pointed"].(bool); ok && !pointed {
			note, _ := out["pointNote"].(string)
			return "已完成。没能在页面上描出 point 指的控件（" + clip(note, 160) + "），用户只看到了说明文字"
		}
	}
	return "已完成"
}

// dragLine says how the drag was done: trusted mouse, or script HTML5
// events and whether the page accepted the drop.
func dragLine(out map[string]any) string {
	at := func(k string) string {
		p, _ := out[k].(map[string]any)
		x, _ := p["x"].(float64)
		y, _ := p["y"].(float64)
		return fmt.Sprintf("%d,%d", int(x+0.5), int(y+0.5))
	}
	if m, _ := out["method"].(string); m != "html5-synthetic" {
		return fmt.Sprintf("已拖动（真实鼠标事件）%s → %s", at("from"), at("to"))
	}
	how := "已拖放（脚本合成的 HTML5 拖放事件，isTrusted 为 false）"
	if sw, _ := out["switched"].(bool); sw {
		how = "已拖放（页面在按下时启用了原生拖放，改用脚本合成的 HTML5 拖放事件，isTrusted 为 false）"
	}
	switch {
	case out["started"] == false:
		return how + "：页面取消了 dragstart，没有开始拖动"
	case out["dropped"] == true:
		return fmt.Sprintf("%s %s → %s，页面接受了放下：%s", how, at("from"), at("to"), clip(fmt.Sprint(out["target"]), 120))
	case out["accepted"] == true:
		return fmt.Sprintf("%s %s → %s，目标接受拖入但没有处理 drop", how, at("from"), at("to"))
	}
	return fmt.Sprintf("%s %s → %s，终点元素不接受放下（dragover 未调用 preventDefault）", how, at("from"), at("to"))
}

func observeLine(op string, m map[string]any) string {
	seq, _ := m["seq"].(float64)
	at, _ := m["at"].(string)
	if t, err := time.Parse(time.RFC3339Nano, at); err == nil {
		at = t.Local().Format("15:04:05")
	}
	// v1.42: records from an iframe name it.
	from := ""
	if f, _ := m["frame"].(string); f != "" {
		from = " [" + f + "]"
	} else if u, _ := m["frameURL"].(string); u != "" {
		from = " [frame " + clip(u, 80) + "]"
	}
	if op == "console" {
		level, _ := m["level"].(string)
		text, _ := m["text"].(string)
		// FT119-01: an error's stack (the Mac keeps at most 20 lines), indented.
		if stack, _ := m["stack"].(string); stack != "" {
			text += "\n    " + strings.ReplaceAll(strings.TrimRight(stack, "\n"), "\n", "\n    ")
		}
		return fmt.Sprintf("#%d %s [%s]%s %s", int(seq), at, level, from, text)
	}
	method, _ := m["method"].(string)
	u, _ := m["url"].(string)
	status := fmt.Sprintf("%v", m["status"])
	if e, _ := m["error"].(string); e != "" {
		status = "失败(" + e + ")"
	}
	extra := []string{}
	if c, _ := m["contentType"].(string); c != "" {
		extra = append(extra, c)
	}
	if s, ok := m["size"].(float64); ok {
		extra = append(extra, fmt.Sprintf("%dB", int(s)))
	}
	if d, ok := m["duration"].(float64); ok {
		extra = append(extra, fmt.Sprintf("%dms", int(d)))
	}
	line := fmt.Sprintf("#%d %s%s %s %s %s %s", int(seq), at, from, method, status, strings.Join(extra, " "), u)
	// A request the server redirected elsewhere (a sign-in page, usually).
	if to, _ := m["redirect"].(string); to != "" {
		line += " → " + to
	}
	// FT119-02: what a local or project host answered a failed request with.
	if body, _ := m["body"].(string); body != "" {
		line += "\n    响应：" + strings.ReplaceAll(strings.TrimRight(body, "\n"), "\n", "\n    ")
	}
	return line
}

// writeFeedback adds what a write op changed: the page after it, and the
// snapshot or diff when --snapshot/--diff asked for one.
func writeFeedback(b *strings.Builder, out map[string]any) {
	if nav, _ := out["navigation"].(map[string]any); nav != nil {
		fmt.Fprintf(b, "%s\n", navigationLine(nav))
	}
	if target, _ := out["relocated"].(map[string]any); target != nil {
		if target["via"] == "role+name" {
			fmt.Fprintf(b, "已按 role/name 重新定位：@%v → @%v（整页只有这一个 %v「%v」；不是你要的控件时重新 snapshot）\n", target["from"], target["to"], target["role"], target["name"])
		} else {
			fmt.Fprintf(b, "目标已重新定位：@%v → @%v（原语义范围唯一匹配，%v）\n", target["from"], target["to"], target["locator"])
		}
	}
	if effect, _ := out["effect"].(map[string]any); effect != nil {
		writeEffect(b, effect)
	}
	writeNotices(b, out["notices"])
	if p, _ := out["page"].(map[string]any); p != nil {
		title, _ := p["title"].(string)
		u, _ := p["url"].(string)
		state := "未导航"
		if nav, _ := p["navigated"].(bool); nav {
			state = "已导航"
		}
		if loading, _ := p["loading"].(bool); loading {
			state += "，仍在加载"
		}
		if out["pageSame"] == true {
			// The reply before this one on the tab already gave this title and URL.
			fmt.Fprintf(b, "页面同上（%s）\n", state)
		} else {
			fmt.Fprintf(b, "页面（%s）：%s  %s\n", state, clip(title, 120), u)
		}
	}
	if d, _ := out["dialog"].(map[string]any); d != nil {
		fmt.Fprintf(b, "%s\n", dialogLine(d))
	}
	if n, _ := out["consoleErrors"].(float64); n > 0 {
		since, _ := out["consoleSince"].(float64)
		fmt.Fprintf(b, "动作期间新增 %d 条 console 错误（argo browser console --errors --since %d）\n", int(n), int(since))
	}
	if n, _ := out["networkFailed"].(float64); n > 0 {
		since, _ := out["networkSince"].(float64)
		var shown []string
		items, _ := out["networkFailures"].([]any)
		for _, v := range items {
			if m, _ := v.(map[string]any); m != nil {
				shown = append(shown, failureLine(m))
			}
		}
		detail := ""
		if len(shown) > 0 {
			detail = "：" + strings.Join(shown, "；")
		}
		fmt.Fprintf(b, "动作期间 %d 个请求失败%s（argo browser network --failed --since %d）\n", int(n), detail, int(since))
	}
	if list, _ := out["downloads"].([]any); len(list) > 0 {
		names := make([]string, 0, len(list))
		first := 0
		for i, d := range list {
			m, _ := d.(map[string]any)
			names = append(names, fmt.Sprint(m["name"]))
			if seq, _ := m["seq"].(float64); i == 0 {
				first = int(seq)
			}
		}
		fmt.Fprintf(b, "页面开始下载 %s（argo browser downloads --since %d --wait 30）\n", strings.Join(names, "、"), first-1)
	}
	if s, _ := out["snapshot"].(string); s != "" {
		b.WriteString(strings.TrimRight(s, "\n") + "\n")
	}
}

// writeNotices prints what the page said during the action: each alert/status
// message on its own line, and the plain text that appeared (no ARIA, so no
// claim about what it means) as one line per frame, items joined by " | ", so a
// date picker's thirty calendar cells do not repeat the label thirty times.
func writeNotices(b *strings.Builder, raw any) {
	notices, _ := raw.([]any)
	var texts []string
	textFrame := ""
	flush := func() {
		if len(texts) == 0 {
			return
		}
		label := "页面新增文本"
		if textFrame != "" {
			label += " [" + textFrame + "]"
		}
		fmt.Fprintf(b, "%s：%s\n", label, strings.Join(texts, " | "))
		texts = nil
	}
	for _, v := range notices {
		m, _ := v.(map[string]any)
		frame, _ := m["frame"].(string)
		if m["role"] == "text" {
			if len(texts) > 0 && frame != textFrame {
				flush()
			}
			textFrame = frame
			texts = append(texts, fmt.Sprint(m["text"]))
			continue
		}
		flush()
		label := "页面提示（" + fmt.Sprint(m["role"]) + "）"
		if frame != "" {
			label += " [" + frame + "]"
		}
		fmt.Fprintf(b, "%s：%v\n", label, m["text"])
	}
	flush()
}

// writeEffect lists what the action changed on the page (the reply's
// `effect`): controls that now hold another value, dialogs that opened or
// closed, dropdown options that appeared, validation errors. Each line carries
// a ref the Agent can act on at once, so a follow-up snapshot is rarely needed.
func writeEffect(b *strings.Builder, effect map[string]any) {
	list := func(key string, in map[string]any) []map[string]any {
		var rows []map[string]any
		items, _ := in[key].([]any)
		for _, v := range items {
			if m, _ := v.(map[string]any); m != nil {
				rows = append(rows, m)
			}
		}
		return rows
	}
	control := func(m map[string]any) string {
		line := fmt.Sprintf("%v", m["role"])
		if name, _ := m["name"].(string); name != "" {
			line += " " + strconv.Quote(name)
		}
		if ref, _ := m["ref"].(string); ref != "" {
			line += " [ref=" + ref + "]"
		}
		return line
	}
	for _, m := range list("changed", effect) {
		line := "状态变化：" + control(m)
		if m["masked"] == true {
			line += " 已变化（内容不回显）"
		}
		if v, ok := m["value"].(string); ok {
			line += " 值=" + strconv.Quote(v)
		}
		if sel, _ := m["selected"].([]any); sel != nil {
			line += " 已选=" + strconv.Quote(joinAny(sel, "、"))
		}
		for _, f := range []string{"checked", "expanded", "pressed", "invalid", "disabled"} {
			if v, ok := m[f].(bool); ok {
				line += fmt.Sprintf(" %s=%v", f, v)
			}
		}
		b.WriteString(line + "\n")
	}
	if dialogs, _ := effect["dialogs"].(map[string]any); dialogs != nil {
		for _, m := range list("opened", dialogs) {
			line := "弹出对话框：" + control(map[string]any{"role": m["role"], "name": m["name"]})
			if text, _ := m["text"].(string); text != "" {
				line += "：" + clip(text, 120)
			}
			b.WriteString(line + "\n")
			for _, f := range list("fields", m) {
				req := ""
				if f["required"] == true {
					req = " 必填"
				}
				b.WriteString("  - 输入 " + control(f) + req + "\n")
			}
			for _, btn := range list("buttons", m) {
				b.WriteString("  - 按钮 " + control(map[string]any{"role": "button", "name": btn["name"], "ref": btn["ref"]}) + "\n")
			}
		}
		for _, m := range list("closed", dialogs) {
			b.WriteString("对话框已关闭：" + control(map[string]any{"role": m["role"], "name": m["name"]}) + "\n")
		}
	}
	if options, _ := effect["options"].(map[string]any); options != nil {
		items := list("items", options)
		total, _ := options["total"].(float64)
		head := fmt.Sprintf("出现 %d 个选项", len(items))
		if int(total) > len(items) {
			head = fmt.Sprintf("出现 %d 个选项（列前 %d 个，缩小范围用 find --root）", int(total), len(items))
		}
		b.WriteString(head + "：\n")
		for _, m := range items {
			mark := ""
			if m["selected"] == true {
				mark = " 已选中"
			}
			b.WriteString("  - " + control(m) + mark + "\n")
		}
	}
	for _, m := range list("errors", effect) {
		line := "校验错误：" + control(m)
		if msg, _ := m["message"].(string); msg != "" {
			line += "：" + clip(msg, 120)
		}
		b.WriteString(line + "\n")
	}
	if buttons := list("buttons", effect); len(buttons) > 0 {
		parts := make([]string, 0, len(buttons))
		for _, btn := range buttons {
			parts = append(parts, control(map[string]any{"role": "button", "name": btn["name"], "ref": btn["ref"]}))
		}
		b.WriteString("表单按钮：" + strings.Join(parts, "；") + "\n")
	}
}

func joinAny(items []any, sep string) string {
	parts := make([]string, 0, len(items))
	for _, v := range items {
		parts = append(parts, fmt.Sprint(v))
	}
	return strings.Join(parts, sep)
}

// downloadLine is one Agent download: sequence, tab, state, name, size and
// where it is on this machine (or why it failed).
func downloadLine(m map[string]any) string {
	seq, _ := m["seq"].(float64)
	tab, _ := m["tab"].(string)
	name, _ := m["name"].(string)
	head := fmt.Sprintf("#%d %s", int(seq), tab)
	switch state, _ := m["state"].(string); state {
	case "completed":
		size, _ := m["size"].(float64)
		path, _ := m["path"].(string)
		return fmt.Sprintf("%s 已完成 %s %s %s", head, name, byteSize(size), path)
	case "failed":
		reason, _ := m["error"].(string)
		return fmt.Sprintf("%s 失败 %s：%s", head, name, reason)
	default:
		got, _ := m["receivedBytes"].(float64)
		total, _ := m["totalBytes"].(float64)
		progress := byteSize(got)
		if total > 0 {
			progress += " / " + byteSize(total)
		}
		return fmt.Sprintf("%s 下载中 %s %s", head, name, progress)
	}
}

func byteSize(n float64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", n/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", n/(1<<10))
	}
	return fmt.Sprintf("%d B", int(n))
}

// dialogLine names a pending page dialog and how to answer it.
func dialogLine(d map[string]any) string {
	kind, _ := d["kind"].(string)
	msg, _ := d["message"].(string)
	if kind == "file" {
		return "页面打开了文件选择框，等待 Agent 处理（argo browser upload <文件>…，或 dialog dismiss 取消）"
	}
	from := ""
	if u, _ := d["frameURL"].(string); u != "" {
		from = "（来自 iframe " + clip(u, 120) + "）"
	}
	s := fmt.Sprintf("页面弹出 %s 对话框%s「%s」，等待 Agent 处理（argo browser dialog accept|dismiss", kind, from, clip(msg, 200))
	if kind == "prompt" {
		dp, _ := d["defaultPrompt"].(string)
		s += fmt.Sprintf("，accept --text 回答，默认值「%s」", clip(dp, 100))
	}
	return s + "）"
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// navigationLine is the one line that says how a navigation ended.
func navigationLine(nav map[string]any) string {
	state, _ := nav["state"].(string)
	reason, _ := nav["reason"].(string)
	message, _ := nav["message"].(string)
	switch state {
	case "timeout":
		return fmt.Sprintf("导航超时（%s）：%s", reason, message)
	case "failed":
		return fmt.Sprintf("导航失败（%s）：%s", reason, message)
	}
	var notes []string
	if n, ok := nav["status"].(float64); ok {
		notes = append(notes, fmt.Sprintf("HTTP %d", int(n)))
	}
	if nav["redirected"] == true {
		notes = append(notes, fmt.Sprintf("重定向自 %v", nav["requested"]))
	}
	if len(notes) == 0 {
		return "导航完成"
	}
	return "导航完成（" + strings.Join(notes, "；") + "）"
}
