package server

import (
	"strings"
	"testing"
	"unicode/utf8"

	"loom/internal/agent/model"
)

// FT79-01: the turn's last reply asks when its last non-empty paragraph,
// without code blocks and Markdown marks, ends with ？ or ?. That paragraph
// is quoted, masked and cut to 140 characters.
func TestEndsAsking(t *testing.T) {
	reply := func(texts ...string) model.Agent {
		a := model.Agent{}
		for i, s := range texts {
			role := "assistant"
			if strings.HasPrefix(s, "user:") {
				role, s = "user", strings.TrimPrefix(s, "user:")
			}
			a.Entries = append(a.Entries, model.Entry{Role: role, Text: s, NativeID: string(rune('a' + i))})
		}
		return a
	}
	long := strings.Repeat("改", 150) + "？"
	for _, c := range []struct {
		name string
		lead model.Agent
		want string
	}{
		{"full-width", reply("user:改一下", "改完了，测试通过。\n\n现在改动还在本地，要我 push 到 !1651 跑 CI 吗？"), "现在改动还在本地，要我 push 到 !1651 跑 CI 吗？"},
		{"ascii", reply("Done.\n\nShall I push?\n\n"), "Shall I push?"},
		{"markdown marks", reply("结果如下。\n\n> **要我继续改 `web/` 下的[页面](https://x/y)吗？**"), "要我继续改 web/ 下的页面吗？"},
		{"list item", reply("- 改了 a\n- 要不要也改 b?"), "改了 a 要不要也改 b?"},
		{"trailing code block", reply("要我按这个补丁改吗？\n\n```diff\n- a?\n+ b\n```"), "要我按这个补丁改吗？"},
		{"question inside code only", reply("改完了。\n\n```sh\nread -p 'ok?'\n```"), ""},
		{"earlier question", reply("要改吗？\n\n已经改好了。"), ""},
		{"user spoke last", reply("要改吗？", "user:好"), ""},
		{"question mark mid-sentence", reply("用 a? 还是 b，我选了 b。"), ""},
		{"empty", reply(), ""},
		{"masked", reply("要我用 token=sk-abcdefghijklmnopqrstuvwxyz 登录吗？"), ""}, // see below
		{"cut at 140 characters", reply(long), strings.Repeat("改", 139) + "…"},
	} {
		got := endsAsking(c.lead)
		if c.name == "masked" {
			if !strings.HasSuffix(got, "吗？") || strings.Contains(got, "sk-abcdefghijklmnopqrstuvwxyz") {
				t.Errorf("%s: %q leaks or lost the question", c.name, got)
			}
			continue
		}
		if got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
		if !utf8.ValidString(got) || utf8.RuneCountInString(got) > askingMax {
			t.Errorf("%s: %q is not a clean ≤%d-character cut", c.name, got, askingMax)
		}
	}
}

// BG108-01: the question is quoted in a notice outside the machine, so it goes
// through the shared outbound masking: Chinese field names, Google API keys
// and Feishu tokens included.
func TestEndsAskingMasksSecrets(t *testing.T) {
	for _, secret := range []string{"Abc123xyz9", "AIzaSyA1b2C3d4E5f6G7h8I9j0KlMnOpQrStUvW", "t-g1044abcdEFGH5678ijkl9012mnop"} {
		for _, line := range []string{"密码：" + secret + "，要我用它登录吗？", "token " + secret + " 还有效，要我继续吗？"} {
			got := endsAsking(model.Agent{Entries: []model.Entry{{Role: "assistant", Text: line}}})
			if got == "" || strings.Contains(got, secret) {
				t.Errorf("%q → %q", line, got)
			}
		}
	}
}

// FT74-02: 「完成了」 says what was done: the turn's last reply without code
// blocks and Markdown marks, masked, cut to 140 characters.
func TestDoneReply(t *testing.T) {
	reply := func(texts ...string) model.Agent {
		a := model.Agent{}
		for _, s := range texts {
			role := "assistant"
			if strings.HasPrefix(s, "user:") {
				role, s = "user", strings.TrimPrefix(s, "user:")
			}
			a.Entries = append(a.Entries, model.Entry{Role: role, Text: s})
		}
		return a
	}
	for _, c := range []struct {
		name string
		lead model.Agent
		want string
	}{
		{"plain", reply("user:修", "## 结果\n\n修好了 **登录超时**，测试全过。\n\n```go\nx := 1\n```\n\n- 改了 a.go"), "结果 修好了 登录超时，测试全过。 改了 a.go"},
		{"user spoke last", reply("修好了", "user:再看看"), ""},
		{"masked", reply("配置好了，密码：Abc123xyz9"), ""},
		{"long", reply(strings.Repeat("好", 200)), strings.Repeat("好", 139) + "…"},
	} {
		got := doneReply(c.lead)
		if c.name == "masked" {
			if strings.Contains(got, "Abc123xyz9") || !strings.HasPrefix(got, "配置好了") {
				t.Errorf("masked: %q", got)
			}
			continue
		}
		if got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
