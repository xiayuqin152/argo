package sessions

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// Claude writes a record's top-level type after message.content, so the
// assistant fixtures below use that order on purpose: a head-only "type"
// check misses a long answer, which is what these tests pin.
func TestClaudeFirstReplySkipsToolsThinkingAndLaterText(t *testing.T) {
	ix, home, _ := newIndex(t)
	sid := "5f0c6a7e-0000-4000-8000-000000000041"
	path := filepath.Join(home, ".claude", "projects", "-p", sid+".jsonl")
	secret := "AbCdEfGhIjKlMnOpQrStUvWxYz1234567890"
	writeFile(t, path, ""+
		`{"parentUuid":null,"isSidechain":false,"type":"user","sessionId":"`+sid+`","cwd":"/p","message":{"role":"user","content":"先看原因"}}`+"\n"+
		`{"parentUuid":null,"isSidechain":false,"message":{"role":"assistant","content":[{"type":"thinking","thinking":"隐藏思考"}]},"type":"assistant","sessionId":"`+sid+`","cwd":"/p"}`+"\n"+
		`{"parentUuid":null,"isSidechain":false,"message":{"role":"assistant","content":[{"type":"tool_use","name":"Bash","input":{"command":"pwd"}}]},"type":"assistant","sessionId":"`+sid+`","cwd":"/p"}`+"\n"+
		`{"parentUuid":null,"isSidechain":true,"message":{"role":"assistant","content":[{"type":"text","text":"子会话回复"}]},"type":"assistant","sessionId":"`+sid+`","cwd":"/p"}`+"\n"+
		`{"parentUuid":null,"isSidechain":false,"message":{"role":"assistant","content":[{"type":"text","text":"第一段\ntoken=`+secret+`"},{"type":"tool_use","name":"Read","input":{}},{"type":"text","text":"同记录的后续文本"}]},"type":"assistant","sessionId":"`+sid+`","cwd":"/p"}`+"\n"+
		`{"parentUuid":null,"isSidechain":false,"message":{"role":"assistant","content":[{"type":"text","text":"后续回复"}]},"type":"assistant","sessionId":"`+sid+`","cwd":"/p"}`+"\n")

	list, err := ix.List(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("sessions: %+v", list)
	}
	got := list[0].FirstReply
	if got != "第一段 token=***" {
		t.Fatalf("first reply = %q", got)
	}
	for _, unwanted := range []string{secret, "隐藏思考", "子会话回复", "同记录的后续文本", "后续回复"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("first reply contains %q: %q", unwanted, got)
		}
	}
}

// A long answer puts the top-level type past the head window; it must still be
// found, not skipped as tool traffic.
func TestClaudeFirstReplyLongRecordInTheCLIsFieldOrder(t *testing.T) {
	ix, home, _ := newIndex(t)
	sid := "5f0c6a7e-0000-4000-8000-000000000043"
	path := filepath.Join(home, ".claude", "projects", "-p", sid+".jsonl")
	long := strings.Repeat("长", 1200) // 3600 bytes, far beyond the 2048-byte head
	writeFile(t, path, ""+
		`{"parentUuid":null,"isSidechain":false,"type":"user","sessionId":"`+sid+`","cwd":"/p","message":{"role":"user","content":"写一段长说明"}}`+"\n"+
		`{"parentUuid":null,"isSidechain":false,"message":{"role":"assistant","content":[{"type":"text","text":"`+long+`"}]},"type":"assistant","sessionId":"`+sid+`","cwd":"/p"}`+"\n")
	list, err := ix.List(context.Background(), "")
	if err != nil || len(list) != 1 {
		t.Fatalf("sessions: %+v err=%v", list, err)
	}
	got := list[0].FirstReply
	if got == "" || !strings.HasPrefix(got, "长") {
		t.Fatalf("long first reply was missed: %q", got)
	}
	if n := utf8.RuneCountInString(got); n > firstReplyLimit {
		t.Fatalf("first reply has %d runes, limit %d", n, firstReplyLimit)
	}
}

// A prompt that merely contains a type spelling is still a prompt: the decoded
// record's own type decides, not a substring of its text.
func TestClaudePromptContainingATypeSpellingStaysAPrompt(t *testing.T) {
	ix, home, _ := newIndex(t)
	sid := "5f0c6a7e-0000-4000-8000-000000000044"
	path := filepath.Join(home, ".claude", "projects", "-p", sid+".jsonl")
	fake := `请检查 "type":"assistant" 这个字段`
	jsonFake := strings.ReplaceAll(fake, `"`, `\"`)
	writeFile(t, path, ""+
		`{"parentUuid":null,"isSidechain":false,"type":"user","sessionId":"`+sid+`","cwd":"/p","message":{"role":"user","content":"第一个问题"}}`+"\n"+
		`{"parentUuid":null,"isSidechain":false,"message":{"role":"assistant","content":[{"type":"text","text":"第一条回复"}]},"type":"assistant","sessionId":"`+sid+`","cwd":"/p"}`+"\n"+
		`{"parentUuid":null,"isSidechain":false,"type":"user","sessionId":"`+sid+`","cwd":"/p","message":{"role":"user","content":"`+jsonFake+`"}}`+"\n")
	list, err := ix.List(context.Background(), "")
	if err != nil || len(list) != 1 {
		t.Fatalf("sessions: %+v err=%v", list, err)
	}
	got := list[0]
	if got.FirstReply != "第一条回复" || got.Messages != 2 || got.RecentPrompt != fake {
		t.Fatalf("prompt was mistaken for an assistant record: %+v", got)
	}
}

// The search path already refuses API-error records as messages; the reply
// summary must follow the same rule, and the first real answer after the error
// must win.
func TestClaudeFirstReplySkipsApiErrorRecords(t *testing.T) {
	ix, home, _ := newIndex(t)
	sid := "5f0c6a7e-0000-4000-8000-000000000045"
	path := filepath.Join(home, ".claude", "projects", "-p", sid+".jsonl")
	writeFile(t, path, ""+
		`{"parentUuid":null,"isSidechain":false,"type":"user","sessionId":"`+sid+`","cwd":"/p","message":{"role":"user","content":"开始"}}`+"\n"+
		`{"parentUuid":null,"isSidechain":false,"isApiErrorMessage":true,"error":"server_error","message":{"role":"assistant","content":[{"type":"text","text":"API Error: 503 no eligible upstream account"}]},"type":"assistant","sessionId":"`+sid+`","cwd":"/p"}`+"\n"+
		`{"parentUuid":null,"isSidechain":false,"message":{"role":"assistant","content":[{"type":"text","text":"重试后的真正回复"}]},"type":"assistant","sessionId":"`+sid+`","cwd":"/p"}`+"\n")
	list, err := ix.List(context.Background(), "")
	if err != nil || len(list) != 1 {
		t.Fatalf("sessions: %+v err=%v", list, err)
	}
	got := list[0].FirstReply
	if got != "重试后的真正回复" || strings.Contains(got, "API Error") {
		t.Fatalf("API error became the first reply: %q", got)
	}
}

func TestFirstReplyIsFilledByAnIncrementalAppend(t *testing.T) {
	ix, home, _ := newIndex(t)
	sid := "5f0c6a7e-0000-4000-8000-000000000042"
	path := filepath.Join(home, ".claude", "projects", "-p", sid+".jsonl")
	writeFile(t, path, `{"parentUuid":null,"isSidechain":false,"type":"user","sessionId":"`+sid+`","cwd":"/p","message":{"role":"user","content":"开始"}}`+"\n")
	ctx := context.Background()
	list, err := ix.List(ctx, "")
	if err != nil || len(list) != 1 || list[0].FirstReply != "" {
		t.Fatalf("before reply: %+v err=%v", list, err)
	}
	appendFile(t, path, `{"parentUuid":null,"isSidechain":false,"message":{"role":"assistant","content":[{"type":"thinking","thinking":"思考"},{"type":"tool_use","name":"Bash","input":{}}]},"type":"assistant","sessionId":"`+sid+`","cwd":"/p"}`+"\n")
	list, err = ix.List(ctx, "")
	if err != nil || list[0].FirstReply != "" {
		t.Fatalf("tool-only append: %+v", list)
	}
	appendFile(t, path, `{"parentUuid":null,"isSidechain":false,"message":{"role":"assistant","content":[{"type":"text","text":"追加后到达的首条回复"}]},"type":"assistant","sessionId":"`+sid+`","cwd":"/p"}`+"\n")
	list, err = ix.List(ctx, "")
	if err != nil || list[0].FirstReply != "追加后到达的首条回复" {
		t.Fatalf("reply append: %+v", list)
	}
	appendFile(t, path, `{"parentUuid":null,"isSidechain":false,"message":{"role":"assistant","content":[{"type":"text","text":"不能覆盖首条"}]},"type":"assistant","sessionId":"`+sid+`","cwd":"/p"}`+"\n")
	list, err = ix.List(ctx, "")
	if err != nil || list[0].FirstReply != "追加后到达的首条回复" {
		t.Fatalf("later reply replaced the first: %+v", list)
	}
}

func TestCodexFirstReplyMessageForms(t *testing.T) {
	for _, tc := range []struct {
		name string
		line string
		want string
	}{
		{"response item", `{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Codex 首段"},{"type":"output_text","text":"不要拼接"}]}}`, "Codex 首段"},
		{"legacy event", `{"type":"event_msg","payload":{"type":"agent_message","message":"旧格式首条回复"}}`, "旧格式首条回复"},
		{"completed item", `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","content":[{"type":"Text","text":"分页记录首条回复"}]}}}`, "分页记录首条回复"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ix, home, _ := newIndex(t)
			id := "0199aaaa-0000-7000-8000-000000000041"
			path := filepath.Join(home, ".codex", "sessions", "2026", "11", "11", "rollout-"+id+".jsonl")
			writeFile(t, path, ""+
				`{"type":"session_meta","payload":{"id":"`+id+`","cwd":"/p"}}`+"\n"+
				`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"开始"}]}}`+"\n"+
				`{"type":"response_item","payload":{"type":"reasoning","summary":[{"type":"summary_text","text":"思考"}]}}`+"\n"+
				`{"type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{}"}}`+"\n"+
				tc.line+"\n"+
				`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"后续回复"}]}}`+"\n")
			list, err := ix.List(context.Background(), "")
			if err != nil || len(list) != 1 || list[0].FirstReply != tc.want {
				t.Fatalf("first reply: %+v err=%v, want %q", list, err, tc.want)
			}
			if strings.Contains(list[0].FirstReply, "不要拼接") || strings.Contains(list[0].FirstReply, "后续回复") {
				t.Fatalf("first reply included later text: %q", list[0].FirstReply)
			}
		})
	}
}

func TestCodexFirstReplySkipsControlEvents(t *testing.T) {
	for name, parse := range map[string]func(string, *fileState, []byte) string{"wire": parseLine, "object": parseLineObject} {
		st := fileState{FirstPrompt: "Check"}
		for _, line := range []string{
			`{"type":"event_msg","metadata":{"compaction_output":true},"payload":{"type":"item_completed","item":{"type":"AgentMessage","content":[{"type":"Text","text":"Private summary"}]}}}`,
			`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","delivery":"async","content":"Question echo"}}}`,
			`{"type":"event_msg","metadata":{"compaction_output":false},"payload":{"type":"item_completed",` + strings.Repeat(" ", 4096) + `"item":{"type":"AgentMessage","content":[{"type":"Text","text":"Visible reply"}]}}}`,
		} {
			parse("codex", &st, []byte(line))
		}
		if st.FirstReply != "Visible reply" {
			t.Errorf("%s first reply = %q", name, st.FirstReply)
		}
	}
}

func TestReplyPreviewMasksBeforeBounding(t *testing.T) {
	secret := "AbCdEfGhIjKlMnOpQrStUvWxYz1234567890"
	raw := strings.Repeat("字", firstReplyLimit-10) + " token=" + secret + strings.Repeat("尾", 20)
	got := replyPreview([]any{map[string]any{"type": "text", "text": raw}})
	if utf8.RuneCountInString(got) > firstReplyLimit {
		t.Fatalf("reply length = %d, limit %d", utf8.RuneCountInString(got), firstReplyLimit)
	}
	if !strings.Contains(got, "***") || strings.Contains(got, secret) || strings.Contains(got, "AbCdEf") {
		t.Fatalf("credential was not masked before clipping: %q", got)
	}
}

func TestRelevantSkipsAssistantRecordsAfterFirstReply(t *testing.T) {
	// Claude's own order: message first, top-level type last.
	claudeAssistant := []byte(`{"parentUuid":null,"isSidechain":false,"message":{"role":"assistant","content":[{"type":"text","text":"later"}]},"type":"assistant"}`)
	codexAssistant := []byte(`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"later"}]}}`)
	codexCompleted := []byte(`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","content":[{"type":"Text","text":"later"}]}}}`)
	claudeUser := []byte(`{"parentUuid":null,"isSidechain":false,"type":"user","message":{"role":"user","content":"next"}}`)
	claudeUserFakeType := []byte(`{"parentUuid":null,"isSidechain":false,"type":"user","message":{"role":"user","content":"检查 \"type\":\"assistant\" 字段"}}`)
	// A nested object field can carry an unescaped "type":"assistant" in the
	// raw line; the record's leading type still says user.
	claudeUserNestedType := []byte(`{"parentUuid":null,"isSidechain":false,"type":"user","message":{"role":"user","content":"next"},"toolUseResult":{"type":"assistant","path":"/x"}}`)
	codexUser := []byte(`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"next"}]}}`)
	st := &fileState{}
	for _, line := range [][]byte{claudeAssistant, codexAssistant, codexCompleted} {
		if !relevant("claude", st, line) && !relevant("codex", st, line) {
			t.Fatalf("the first assistant record must be decoded: %s", line)
		}
	}
	st.FirstReply = "known"
	// A prompt whose text spells a type is a user record: the leading fields
	// decide, not a substring of the content.
	if !relevant("claude", st, claudeUserFakeType) {
		t.Fatal("a user prompt containing a type spelling must stay a prompt")
	}
	// A nested object can write an unescaped type spelling into the raw line;
	// the leading top-level type still decides.
	if !relevant("claude", st, claudeUserNestedType) {
		t.Fatal("a user record with a nested type spelling must stay a user record")
	}
	for _, line := range [][]byte{claudeAssistant, codexAssistant, codexCompleted} {
		if relevant("claude", st, line) || relevant("codex", st, line) {
			t.Fatalf("later assistant records must stay out of the JSON decode path: %s", line)
		}
	}
	for _, line := range [][]byte{claudeUser, codexUser} {
		if !relevant("claude", st, line) && !relevant("codex", st, line) {
			t.Fatalf("later user prompts still belong in the incremental index: %s", line)
		}
	}
}

func TestClaudePastedContentFirstPromptAndReplyAlignment(t *testing.T) {
	ix, home, _ := newIndex(t)
	sid := "5f0c6a7e-0000-4000-8000-000000000051"
	path := filepath.Join(home, ".claude", "projects", "-p", sid+".jsonl")
	// Single-turn pasted content with attributes (including closing-tag attrs),
	// followed by turn #1 reply and turn #2 prompt/reply.
	writeFile(t, path, ""+
		`{"parentUuid":null,"isSidechain":false,"type":"user","sessionId":"`+sid+`","cwd":"/p","message":{"role":"user","content":"<pasted_content id=\"ec50\">\n  panic: nil pointer dereference\n</pasted_content id=\"ec50\">\nplease fix"}}`+"\n"+
		`{"parentUuid":null,"isSidechain":false,"message":{"role":"assistant","content":[{"type":"text","text":"第一轮回复：定位到空指针"}]},"type":"assistant","sessionId":"`+sid+`","cwd":"/p"}`+"\n"+
		`{"parentUuid":null,"isSidechain":false,"type":"user","sessionId":"`+sid+`","cwd":"/p","message":{"role":"user","content":"第二轮追问"}}`+"\n"+
		`{"parentUuid":null,"isSidechain":false,"message":{"role":"assistant","content":[{"type":"text","text":"第二轮回复"}]},"type":"assistant","sessionId":"`+sid+`","cwd":"/p"}`+"\n")

	list, err := ix.List(context.Background(), "")
	if err != nil || len(list) != 1 {
		t.Fatalf("sessions: %+v err=%v", list, err)
	}
	got := list[0]
	if got.FirstPrompt != "panic: nil pointer dereference please fix" {
		t.Fatalf("first prompt = %q", got.FirstPrompt)
	}
	if got.FirstReply != "第一轮回复：定位到空指针" {
		t.Fatalf("first reply = %q", got.FirstReply)
	}
	if got.Messages != 2 || got.RecentPrompt != "第二轮追问" {
		t.Fatalf("messages/recent: %+v", got)
	}

	// Single-turn pasted-content session must not disappear from /api/sessions.
	sid2 := "5f0c6a7e-0000-4000-8000-000000000052"
	path2 := filepath.Join(home, ".claude", "projects", "-p", sid2+".jsonl")
	writeFile(t, path2, ""+
		`{"parentUuid":null,"isSidechain":false,"type":"user","sessionId":"`+sid2+`","cwd":"/p","message":{"role":"user","content":"<pasted_content id=\"a1\"><system-reminder>user pasted log</system-reminder></pasted_content id=\"a1\">"}}`+"\n"+
		`{"parentUuid":null,"isSidechain":false,"message":{"role":"assistant","content":[{"type":"text","text":"单轮粘贴回复"}]},"type":"assistant","sessionId":"`+sid2+`","cwd":"/p"}`+"\n")

	list, err = ix.List(context.Background(), "")
	if err != nil || len(list) != 2 {
		t.Fatalf("single-turn pasted session missing: %+v err=%v", list, err)
	}
	var single Session
	for _, s := range list {
		if s.ID == sid2 {
			single = s
		}
	}
	if single.FirstPrompt != "<system-reminder>user pasted log</system-reminder>" || single.FirstReply != "单轮粘贴回复" || single.Empty {
		t.Fatalf("single-turn pasted session: %+v", single)
	}
}

func TestCodexImageFirstPromptAndCompactionBeforePromptAlignment(t *testing.T) {
	ix, home, _ := newIndex(t)
	id := "0199aaaa-0000-7000-8000-000000000051"
	path := filepath.Join(home, ".codex", "sessions", "2026", "11", "11", "rollout-"+id+".jsonl")
	writeFile(t, path, ""+
		`{"type":"session_meta","payload":{"id":"`+id+`","cwd":"/p"}}`+"\n"+
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<permissions instructions>sandbox</permissions instructions>"}]}}`+"\n"+
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"压缩前或无提示时的助理消息"}]}}`+"\n"+
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<image name=\"[Image #1]\">看一下这个报错截图"}]}}`+"\n"+
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"截图里的报错原因是配置缺失"}]}}`+"\n")

	list, err := ix.List(context.Background(), "")
	if err != nil || len(list) != 1 {
		t.Fatalf("codex image session: %+v err=%v", list, err)
	}
	got := list[0]
	if got.FirstPrompt != `<image name="[Image #1]">看一下这个报错截图` {
		t.Fatalf("first prompt = %q", got.FirstPrompt)
	}
	if got.FirstReply != "截图里的报错原因是配置缺失" {
		t.Fatalf("first reply misaligned before first kept prompt: %q", got.FirstReply)
	}

	// Claude assistant before any kept user prompt must not claim FirstReply either.
	sid := "5f0c6a7e-0000-4000-8000-000000000053"
	cpath := filepath.Join(home, ".claude", "projects", "-p", sid+".jsonl")
	writeFile(t, cpath, ""+
		`{"parentUuid":null,"isSidechain":false,"type":"user","sessionId":"`+sid+`","cwd":"/p","message":{"role":"user","content":"<local-command-caveat>ignore</local-command-caveat>"}}`+"\n"+
		`{"parentUuid":null,"isSidechain":false,"message":{"role":"assistant","content":[{"type":"text","text":"早于首个有效提示的回复"}]},"type":"assistant","sessionId":"`+sid+`","cwd":"/p"}`+"\n"+
		`{"parentUuid":null,"isSidechain":false,"type":"user","sessionId":"`+sid+`","cwd":"/p","message":{"role":"user","content":"真正的第一条问题"}}`+"\n"+
		`{"parentUuid":null,"isSidechain":false,"message":{"role":"assistant","content":[{"type":"text","text":"真正的第一条回复"}]},"type":"assistant","sessionId":"`+sid+`","cwd":"/p"}`+"\n")
	list, err = ix.List(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	var cRow Session
	for _, s := range list {
		if s.ID == sid {
			cRow = s
		}
	}
	if cRow.FirstPrompt != "真正的第一条问题" || cRow.FirstReply != "真正的第一条回复" {
		t.Fatalf("claude assistant-before-prompt misalignment: %+v", cRow)
	}
}

func TestPromptTextHarnessRejectionAndPastedTags(t *testing.T) {
	rejected := []string{
		"",
		"   \n\t ",
		"<system-reminder>harness</system-reminder>",
		"<environment_context>env</environment_context>",
		"<permissions instructions>foo</permissions instructions>",
		"Caveat: local command output",
		"# AGENTS.md instructions",
		"<pasted_content></pasted_content>",
		"<pasted_content id=\"1\">   \n  </pasted_content id=\"1\">",
	}
	for _, raw := range rejected {
		if text, ok := promptText(raw); ok || text != "" {
			t.Errorf("promptText(%q) = (%q, %v), want rejected", raw, text, ok)
		}
	}
	accepted := []struct {
		raw, want string
	}{
		{`<pasted_content id="ec50">hello</pasted_content id="ec50">`, "hello"},
		{`<pasted_content>part1</pasted_content> and <pasted_content id="2">part2</pasted_content id="2">`, "part1 and part2"},
		{`<pasted_content_extra>keep tag</pasted_content_extra>`, `<pasted_content_extra>keep tag</pasted_content_extra>`},
		{`<image>screenshot`, `<image>screenshot`},
		{`<pasted_content># AGENTS.md pasted by user</pasted_content>`, `# AGENTS.md pasted by user`},
	}
	for _, tc := range accepted {
		if text, ok := promptText(tc.raw); !ok || text != tc.want {
			t.Errorf("promptText(%q) = (%q, %v), want (%q, true)", tc.raw, text, ok, tc.want)
		}
	}
}

func TestCodexMixedUserBlocksInIndex(t *testing.T) {
	const line = `{"type":"response_item","payload":{"type":"message","id":"mixed","role":"user","content":[` +
		`{"type":"input_text","text":"<subagent_notification>hiddenneedle</subagent_notification>"},` +
		`{"type":"input_text","text":"<image>"},{"type":"local_image","path":"/work/a.png"},{"type":"input_text","text":"</image>"},` +
		`{"type":"input_text","text":"<pasted_content><system-reminder>copied</system-reminder></pasted_content>"},{"type":"input_text","text":"  "},` +
		`{"type":"input_text","text":"<environment_context>hiddenneedle</environment_context>"},` +
		`{"type":"input_text","text":"then fix layout"},{"type":"input_text","text":"# AGENTS.md instructions for /work"}]}}`
	const prompt = "<system-reminder>copied</system-reminder> then fix layout"
	const body = "<system-reminder>copied</system-reminder>\nthen fix layout"
	for name, parse := range map[string]func(string, *fileState, []byte) string{"wire": parseLine, "object": parseLineObject} {
		var st fileState
		parse("codex", &st, []byte(line))
		if st.Messages != 1 || st.FirstPrompt != prompt || st.RecentPrompt != prompt {
			t.Errorf("%s index got %d messages, first %q, recent %q", name, st.Messages, st.FirstPrompt, st.RecentPrompt)
		}
	}

	ctx := context.Background()
	ix, home, _ := newIndex(t)
	path := filepath.Join(home, ".codex", "sessions", "2026", "12", "09", "rollout-mixed.jsonl")
	const meta = `{"type":"session_meta","payload":{"id":"mixed","cwd":"/work"}}` + "\n"
	writeFile(t, path, meta+line+"\n"+
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","phase":"final_answer","content":[{"type":"Text","text":"Fixed"}]}}}`+"\n")
	live, ok, err := ix.Touch(ctx, "codex", filepath.Join(home, ".codex"), path)
	if err != nil || !ok || live.Messages != 1 || live.FirstPrompt != prompt || live.FirstReply != "Fixed" {
		t.Errorf("live index = %+v, ok=%v err=%v", live, ok, err)
	}
	turns, _, err := ReadChatUserTurns(ctx, "codex", path)
	if err != nil || len(turns) != 1 || turns[0].NativeID != "mixed" || turns[0].Text != body || turns[0].Answer != "Fixed" {
		t.Errorf("turns = %+v, err=%v", turns, err)
	}
	for _, forward := range []bool{true, false} {
		_, items, err := ReadChatNavigation(ctx, "codex", path, 0, forward, "copied", "user")
		if err != nil || len(items) != 1 || items[0].ID != "mixed" || items[0].Text != body || items[0].Offset != int64(len(meta)) {
			t.Errorf("navigation forward=%v: %+v, err=%v", forward, items, err)
		}
	}
	if res := search(t, ix, "layout", "codex", false, false); len(res.Sessions) != 1 || len(res.Sessions[0].Matches) != 1 || res.Sessions[0].Matches[0].Offset != int64(len(meta)) {
		t.Errorf("missing mixed prompt search result: %+v", res)
	}
	for _, query := range []string{"hiddenneedle", "pasted_content"} {
		if res := search(t, ix, query, "codex", false, false); len(res.Sessions) != 0 {
			t.Errorf("injected text or wrapper in search: %+v", res)
		}
	}
}

func TestCodexMixedUserBlocksContentFirst(t *testing.T) {
	ix, home, _ := newIndex(t)
	path := filepath.Join(home, ".codex", "sessions", "2026", "12", "09", "rollout-content-first.jsonl")
	// A long leading block can put both the role and record type outside
	// the prefix used to skip unrelated data. The next scan is incremental.
	prompt := `{"payload":{"content":[{"type":"input_text","text":"<environment_context>` + strings.Repeat("x", 4096) +
		`</environment_context>"},{"type":"input_text","text":"Check status"}],"id":"u","role":"user","type":"message"},"type":"response_item"}` + "\n"
	reply := `{"payload":{"item":{"content":[{"type":"Text","text":"Ready"}],` + strings.Repeat(" ", 4096) +
		`"type":"AgentMessage","phase":"final"},"type":"item_completed"},"type":"event_msg"}` + "\n"
	writeFile(t, path, `{"type":"session_meta","payload":{"id":"content-first","cwd":"/work"}}`+"\n"+prompt+reply)
	ctx := context.Background()
	list, err := ix.List(ctx, "")
	if err != nil || len(list) != 1 || list[0].Messages != 1 || list[0].FirstPrompt != "Check status" || list[0].FirstReply != "Ready" {
		t.Errorf("content-first records missed on initial scan: %+v err=%v", list, err)
	}
	appendFile(t, path, strings.NewReplacer("Check status", "Next task", `"id":"u"`, `"id":"v"`).Replace(prompt))
	list, err = ix.List(ctx, "")
	if err != nil || len(list) != 1 || list[0].Messages != 2 || list[0].RecentPrompt != "Next task" || list[0].FirstReply != "Ready" {
		t.Errorf("content-first prompt missed on incremental scan: %+v err=%v", list, err)
	}
}

func TestCodexPairedImageFramingInSessionIndexAndNavigation(t *testing.T) {
	ix, home, _ := newIndex(t)
	id := "0199aaaa-0000-7000-8000-000000000099"
	path := filepath.Join(home, ".codex", "sessions", "2026", "12", "09", "rollout-"+id+".jsonl")
	writeFile(t, path, ""+
		`{"type":"session_meta","payload":{"id":"`+id+`","cwd":"/p"}}`+"\n"+
		`{"type":"response_item","timestamp":"2026-12-09T01:00:00Z","payload":{"type":"message","id":"m1","role":"user","content":[{"type":"input_text","text":"<image name=[Image #1] path=\"/tmp/a.png\">"},{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgo="},{"type":"input_text","text":"</image>"},{"type":"input_text","text":"修复登录超时"}]}}`+"\n"+
		`{"type":"response_item","timestamp":"2026-12-09T01:00:01Z","payload":{"type":"message","id":"m2","role":"user","content":[{"type":"input_text","text":"<image name=[Image #2] path=\"/tmp/b.png\">"},{"type":"local_image","path":"/tmp/b.png"},{"type":"input_text","text":"</image>"}]}}`+"\n"+
		`{"type":"response_item","timestamp":"2026-12-09T01:00:02Z","payload":{"type":"message","id":"a1","role":"assistant","content":[{"type":"output_text","text":"已定位原因"}]}}`+"\n")

	list, err := ix.List(context.Background(), "")
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v err=%v", list, err)
	}
	if list[0].FirstPrompt != "修复登录超时" || list[0].RecentPrompt != "修复登录超时" || list[0].FirstReply != "已定位原因" {
		t.Fatalf("codex paired image framing leaked into session index: %+v", list[0])
	}

	for _, forward := range []bool{true, false} {
		_, items, err := ReadChatNavigation(context.Background(), "codex", path, 0, forward, "", "user")
		if err != nil || len(items) != 2 || items[0].Text != "修复登录超时" || len(items[0].Images) != 0 {
			t.Fatalf("Codex navigation forward=%v: items=%+v err=%v", forward, items, err)
		}
		if pic := items[1]; pic.ID != "m2" || pic.Text != "" || len(pic.Images) != 1 || pic.Images[0].Path != "/tmp/b.png" {
			t.Fatalf("local image forward=%v: %+v", forward, pic)
		}
	}
}

func TestCodexQuotedAsyncReplyInIndex(t *testing.T) {
	const open = "<send_user_message_question_reply>"
	const reply = open + "blue</send_user_message_question_reply>"
	for _, tc := range []struct{ body, want string }{
		{"    " + reply, reply},
		{open + "blue", open + "blue"},
		{reply, ""},
		{"<pasted_content>" + reply + "</pasted_content>", reply},
		{"<pasted_content>Caveat: example</pasted_content>", "Caveat: example"},
		{"Caveat: local command output", ""},
	} {
		line := []byte(`{"type":"response_item","payload":{"type":"message","id":"user","role":"user","content":[{"type":"input_text","text":"` + tc.body + `"}]}}`)
		for name, parse := range map[string]func(string, *fileState, []byte) string{"wire": parseLine, "object": parseLineObject} {
			var st fileState
			parse("codex", &st, line)
			if st.FirstPrompt != tc.want || st.RecentPrompt != tc.want || (st.Messages == 1) != (tc.want != "") {
				t.Errorf("%s misclassified quoted input %q: %+v", name, tc.body, st.FirstPrompt)
			}
		}
	}
}
