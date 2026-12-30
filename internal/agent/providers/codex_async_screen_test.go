package providers

import (
	"strings"
	"testing"

	"loom/internal/agent/model"
)

func TestCodexAsyncPanel(t *testing.T) {
	q := model.AskItem{Text: "现在切换吗？", Options: []string{"立即切换并验证", "继续等待空闲，不强制切换"}}
	const menu = "• Queued follow-up inputs\n\n  现在切\n  换吗？\n\n  › 1. 立即切换并验证\n    2. 继续等待空闲，不强制切换\n    3. Other\n\n  enter submit   ^] skip   shift+→ main prompt\n"
	const prompt = "• Queued follow-up inputs\n  ? 1 question\n    shift+← to answer\n──────────────────────────────────────────\n› Ask Codex to do anything\n──────────────────────────────────────────\n  GPT-6.3-Astra default · /tmp/demo\n  ← for agents · ? for shortcuts"
	if !CodexAsyncPrompt(strings.Split(prompt, "\n"), 1) || CodexAsyncPrompt(strings.Split(prompt, "\n"), 2) {
		t.Fatal("expected closed panel for one question")
	}
	draft := strings.Replace(prompt, "Ask Codex to do anything", "用户正在编辑的内容", 1)
	if CodexAsyncPrompt(strings.Split(draft, "\n"), 1) {
		t.Fatal("composer draft must not be displaced")
	}
	for _, c := range []struct {
		name, screen string
		want         bool
	}{
		{"focused", menu, true},
		{"composer", prompt, false},
		{"partial", strings.Replace(menu, "› ", "", 1), false},
		{"stale", menu + prompt, false},
		{"different", strings.Replace(menu, "换吗", "换吧", 1), false},
		{"different options", strings.Replace(menu, "立即", "稍后", 1), false},
		{"draft", strings.Replace(menu, "Other", "draft", 1), false},
		{"approval", menu + "Would you like to run the following command?", false},
	} {
		if got := CodexAsyncPanel(strings.Split(c.screen, "\n"), q, 1, ""); got != c.want {
			t.Errorf("%s: got %t", c.name, got)
		}
	}
}

func TestCodexAsyncPanelMultipleQuestionsAndFreeText(t *testing.T) {
	const question = "补充说明？"
	q := model.AskItem{Text: question}
	lines := []string{"• Queued follow-up inputs", "1 of 2", question, "Type your answer",
		"enter submit   ^] skip   shift+→ main prompt   shift+← next question"}
	if !CodexAsyncPanel(lines, q, 2, "") || CodexAsyncPanel(lines, q, 1, "") || CodexAsyncPanel(lines, q, 2, "已填写") {
		t.Fatal("free text prompt did not match the expected step and draft")
	}
	lines[3] = "已填写"
	if CodexAsyncPanel(lines, q, 2, "") || !CodexAsyncPanel(lines, q, 2, "已填写") || CodexAsyncPanel(lines, q, 2, "不同内容") {
		t.Fatal("expected exact draft before submit")
	}
	lines[1] = "2 of 2"
	if CodexAsyncPanel(lines, q, 2, "已填写") {
		t.Fatal("accepted a different focused question")
	}
}
