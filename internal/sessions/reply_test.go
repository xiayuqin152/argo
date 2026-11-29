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
