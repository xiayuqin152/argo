package browser

import (
	"encoding/json"
	"strings"
	"testing"
)

// A write's reply used to repeat the page's title and URL every time (a
// quarter of its tokens in a real session). The Hub marks a reply whose page
// is what the last reply on that tab already said to the same caller.
func TestNotePageMarksAPageTheLastReplyAlreadyDescribed(t *testing.T) {
	h := &Hub{}
	a, b := mustCaller("w1", "a"), mustCaller("w1", "b")
	reply := func(c Caller, tab string, page map[string]any) map[string]any {
		out := map[string]any{"page": page}
		h.notePage(c, tab, out)
		return out
	}
	page := func(title string, extra map[string]any) map[string]any {
		p := map[string]any{"url": "https://a.test/x", "title": title, "navigated": false}
		for k, v := range extra {
			p[k] = v
		}
		return p
	}
	if reply(a, "t1", page("任务", nil))["pageSame"] != nil {
		t.Error("the first reply on a tab is never 'same'")
	}
	if reply(a, "t1", page("任务", nil))["pageSame"] != true {
		t.Error("an unchanged page is not marked")
	}
	if reply(a, "t1", page("任务（已保存）", nil))["pageSame"] != nil {
		t.Error("a new title is the page changing")
	}
	if reply(a, "t1", page("任务（已保存）", nil))["pageSame"] != true {
		t.Error("the changed page, said once, is the same again")
	}
	if reply(a, "t1", page("任务（已保存）", map[string]any{"navigated": true}))["pageSame"] != nil {
		t.Error("a navigation always says where it went")
	}
	if reply(a, "t1", page("任务（已保存）", map[string]any{"loading": true}))["pageSame"] != nil {
		t.Error("a page that is still loading is not settled")
	}
	if reply(b, "t1", page("任务（已保存）", nil))["pageSame"] != nil {
		t.Error("another caller never saw the page described")
	}
	if reply(a, "t1", page("任务（已保存）", nil))["pageSame"] != nil {
		t.Error("the page was last described to someone else")
	}
	reply(a, "t2", page("别的", nil))
	if reply(a, "t1", page("任务（已保存）", nil))["pageSame"] != true {
		t.Error("another tab's replies do not disturb this tab's record")
	}
	out := map[string]any{}
	h.notePage(a, "t1", out)
	if len(out) != 0 {
		t.Errorf("a reply without a page was changed: %v", out)
	}
}

func TestFormatPrintsPageSameInsteadOfRepeatingTitleAndURL(t *testing.T) {
	page := map[string]any{"url": "https://a.test/x?token=1", "title": "任务开发 - 一站式大数据研发平台", "navigated": false}
	full := Format("click", map[string]any{"page": page})
	if !strings.Contains(full, "页面（未导航）：任务开发 - 一站式大数据研发平台  https://a.test/x?token=1") {
		t.Fatalf("first reply:\n%s", full)
	}
	same := Format("click", map[string]any{"page": page, "pageSame": true})
	if strings.Contains(same, "任务开发") || strings.Contains(same, "https://") || !strings.Contains(same, "页面同上（未导航）") {
		t.Fatalf("same page:\n%s", same)
	}
	if len(same) > len(full)/2 {
		t.Errorf("reply %d bytes → %d, expected much shorter", len(full), len(same))
	}
	// The --json reply keeps its page object.
	raw, _ := json.Marshal(map[string]any{"page": page, "pageSame": true})
	if !strings.Contains(string(raw), "任务开发") {
		t.Error("page object lost")
	}
}

// Through the real Do: the second click on the same page is marked, a
// navigation is not, and closing the tab forgets what was said.
func TestWriteRepliesMarkTheUnchangedPageThroughDo(t *testing.T) {
	e, f := sessionBrowser(t)
	c := mustCaller("w1", "a")
	tab, _ := sessionOpenPage(t, e, f, c, "https://a.test/form", false)
	write := func(op string, page map[string]any) map[string]any {
		t.Helper()
		args := map[string]any{"ref": "e1"}
		if op == "fill" {
			args["text"] = "汇总"
		}
		arg, _ := json.Marshal(args)
		ch := e.doAsync(c, Params{Op: op, Tab: tab.ID, Args: arg})
		m := f.nextCommand()
		f.reply(f.commandID(m), map[string]any{"page": page})
		r := <-ch
		if r.err != nil {
			t.Fatal(r.err)
		}
		return r.v.(map[string]any)
	}
	still := func() map[string]any {
		return map[string]any{"url": "https://a.test/form", "title": "表单", "navigated": false}
	}
	if write("click", still())["pageSame"] != nil {
		t.Error("first click marked")
	}
	second := write("click", still())
	if second["pageSame"] != true || !strings.Contains(Format("click", second), "页面同上") {
		t.Errorf("second click: %+v", second)
	}
	if got := write("fill", map[string]any{"url": "https://a.test/form", "title": "表单（已改）", "navigated": false}); got["pageSame"] != nil {
		t.Errorf("title changed but marked: %+v", got)
	}
	if got := write("click", map[string]any{"url": "https://a.test/done", "title": "完成", "navigated": true}); got["pageSame"] != nil {
		t.Errorf("a navigating click marked: %+v", got)
	}
	// Read-only commands never carry the mark and do not disturb the record.
	ch := e.doAsync(c, Params{Op: "snapshot", Tab: tab.ID, Args: json.RawMessage(`{}`)})
	f.reply(f.commandID(f.nextCommand()), map[string]any{"snapshot": "- button"})
	if r := <-ch; r.err != nil || r.v.(map[string]any)["pageSame"] != nil {
		t.Errorf("snapshot: %+v %v", r.v, r.err)
	}
	// Closing the tab forgets the record the writes above left.
	e.h.mu.Lock()
	_, had := e.h.pageSeen[tab.ID]
	e.h.removeTabLocked(tab.ID)
	_, kept := e.h.pageSeen[tab.ID]
	e.h.mu.Unlock()
	if !had || kept {
		t.Errorf("record before closing: %v, after: %v", had, kept)
	}
}

// The plain text a page added is one line per frame, not one line per item:
// a date picker's calendar cells used to print the label thirty times.
func TestWriteNoticesJoinPlainTextAndKeepSemanticMessages(t *testing.T) {
	notices := []any{
		map[string]any{"role": "text", "text": "2026 年"},
		map[string]any{"role": "text", "text": "11 月"},
		map[string]any{"role": "text", "text": "一"},
		map[string]any{"role": "alert", "text": "保存失败：余额不足"},
		map[string]any{"role": "text", "text": "已保存"},
		map[string]any{"role": "text", "text": "框内提示", "frame": "f2"},
		map[string]any{"role": "text", "text": "框内第二条", "frame": "f2"},
		map[string]any{"role": "status", "text": "请稍候", "frame": "f2"},
	}
	var b strings.Builder
	writeNotices(&b, notices)
	want := "页面新增文本：2026 年 | 11 月 | 一\n" +
		"页面提示（alert）：保存失败：余额不足\n" +
		"页面新增文本：已保存\n" +
		"页面新增文本 [f2]：框内提示 | 框内第二条\n" +
		"页面提示（status） [f2]：请稍候\n"
	if b.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", b.String(), want)
	}
	b.Reset()
	writeNotices(&b, nil)
	if b.Len() != 0 {
		t.Errorf("no notices printed %q", b.String())
	}
	// Two plain-text runs in different frames stay two lines.
	b.Reset()
	writeNotices(&b, []any{
		map[string]any{"role": "text", "text": "甲"},
		map[string]any{"role": "text", "text": "乙", "frame": "f3"},
	})
	if b.String() != "页面新增文本：甲\n页面新增文本 [f3]：乙\n" {
		t.Errorf("frames: %q", b.String())
	}
}

// The MCP tools carry what the CLI help says: an Agent on MCP never sees the help.
func TestMCPDescriptionsTellTheTokenSavers(t *testing.T) {
	by := map[string]mcpTool{}
	for _, tool := range mcpTools {
		by[tool.name] = tool
	}
	for _, name := range []string{"browser_click", "browser_fill", "browser_press"} {
		if d := by[name].desc; !strings.Contains(d, "页面同上") || !strings.Contains(d, "合并成一行") {
			t.Errorf("%s: %q", name, d)
		}
	}
	snap := by["browser_snapshot"]
	if !strings.Contains(snap.desc, "与上次快照相同的行占 N%") {
		t.Errorf("browser_snapshot: %q", snap.desc)
	}
	if d, _ := snap.props["diff"].(map[string]any)["description"].(string); !strings.Contains(d, "改为按上次的读法重读") {
		t.Errorf("browser_snapshot diff: %q", d)
	}
}
