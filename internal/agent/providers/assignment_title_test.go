package providers

import (
	"loom/internal/agent/handoff"
	"testing"
)

func TestPromptTitleFork(t *testing.T) {
	context := handoff.Build(handoff.Source{Task: "修复登录超时"})
	continued, _ := handoff.Compose(context, "", false)
	cases := []struct{ text, want string }{
		{continued, "分叉：修复登录超时"},
		{context + "\n---\n用户的新指令：查日志", "查日志"},
		{context + "\n---\n用户的新指令：" + handoff.ReadonlyPrefix + "查日志", "查日志"},
		{context + "\n---\n先阅读以上上下文，然后等待用户的指令。", "分叉：修复登录超时"},
		{handoff.Build(handoff.Source{Title: "我的手动标题", Task: "原始长任务"}) + "\n---\n先阅读以上上下文，然后等待用户的指令。", "分叉：我的手动标题"},
		{handoff.ReadonlyPrefix + "检查路由", "检查路由"},
		{handoff.DiscussPrefix + "两个 key 行不行", "两个 key 行不行"}, // FT172-01
	}
	for _, c := range cases {
		if got := promptTitle(c.text); got != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
}

// FT67-01: real first lines of LD assignments on this machine
// (/tmp/argo-feedback-20261101/*-prompt.md). A line that only references
// rules elsewhere gives the title to the next non-empty line; a line with
// task text of its own stays, whatever words it uses.
func TestPromptTitleSkipsReferenceLines(t *testing.T) {
	const hdr = "先读 `/tmp/argo-feedback-20261101/hdr-a2-20261104.md`，规则全部适用（核心测试必须覆盖 6 条、测试精简、提交规范）。"
	cases := []struct{ name, text, want string }{
		{"hdr then heading", hdr + "\n# title_skip：派活套话不当标题", "title_skip：派活套话不当标题"},
		{"blank line then sub-heading", "先读 `/tmp/argo-feedback-20261101/review-common-a2.md`，规则全部适用。\n\n## 审查对象\n`git diff a b`", "审查对象 `git diff a b`"},
		{"several references", "参照 `docs/api.md`\n按 `/tmp/a*?[b].md`\n\n补齐 tasks 接口", "补齐 tasks 接口"},
		{"remark-only line", "（交接说明：除了 `/tmp/argo-feedback-20261101/hdr-a2-20261104.md` 以外，再读一遍规则。）\n# or_state：Agent 状态", "or_state：Agent 状态"},
		{"cut multibyte tail", "先读 `/tmp/a.md`，规\xe5\x88\n修复登录页", "修复登录页"},
		{"five chars left", "先读 `a.md`，修复登录页\n第二行", "第二行"},
		{"six chars left", "先读 `a.md`，修复登录页面\n第二行", "先读 `a.md`，修复登录页面 第二行"},
		{"task text after reference", hdr + "上一轮改动保留。\n本轮条目：FT61-01", hdr + "上一轮改动保留。 本轮条目：FT61-01"},
		{"instruction in the same line", "先读 `/tmp/argo-feedback-20261101/bughunt-common-c.md`，规则全部适用。**你只找 bug、写记录，不修改代码。**", "先读 `/tmp/argo-feedback-20261101/bughunt-common-c.md`，规则全部适用。**你只找 bug、写记录，不修改代码。**"},
		{"reference only", "先读 `/tmp/x.md`，规则全部适用。", "先读 `/tmp/x.md`，规则全部适用。"},
		{"short task without reference", "修复登录\n具体是 500", "修复登录 具体是 500"},
		{"heading first line", "# phone_live 第 2 轮\n继续", "phone_live 第 2 轮 继续"},
		{"agents instructions", "# AGENTS.md instructions for /w\n先读 `a.md`", ""},
		// BG100-01: a fixed word inside an ordinary word is task text.
		{"按 inside a word", "按钮没反应\n看一下 sidebar.js", "按钮没反应 看一下 sidebar.js"},
		{"参考 inside a word", "参考线错位了\n第二行", "参考线错位了 第二行"},
		{"先读 without a path", "先读完日志\n再说", "先读完日志 再说"},
		{"phrase away from the path", "先读 `/tmp/argo-feedback-20261101/bughunt-common-a2b.md`，里面的规则全部适用。\n# bughunt：找 bug", "bughunt：找 bug"},
	}
	for _, c := range cases {
		if got := promptTitle(c.text); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	fork := handoff.Build(handoff.Source{Task: hdr + "\n# review_flow：审阅"}) + "\n---\n先阅读以上上下文，然后等待用户的指令。"
	if got := promptTitle(fork); got != "分叉：review_flow：审阅" {
		t.Errorf("fork: got %q", got)
	}
}
