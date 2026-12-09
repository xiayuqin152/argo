package providers

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/handoff"
	"loom/internal/agent/model"
)

func testTinyPNGBase64(t *testing.T) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func TestUnwrapPastedContent(t *testing.T) {
	t.Run("zero alloc fast path without tag", func(t *testing.T) {
		for _, in := range []string{"", " ", "hello world", "<system-reminder>hi</system-reminder>", "<pasted_content_extra>x</pasted_content_extra>"} {
			if got := UnwrapPastedContent(in); got != in {
				t.Fatalf("UnwrapPastedContent(%q) = %q, want unchanged", in, got)
			}
		}
		allocs := testing.AllocsPerRun(100, func() {
			if UnwrapPastedContent("ordinary multi-line\nprompt text") == "" {
				t.Fatal("unexpected empty")
			}
		})
		if allocs != 0 {
			t.Fatalf("fast path allocated %.1f times, want 0", allocs)
		}
	})

	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "attributed wrapper with padding and indentation",
			in:   "\n\n<pasted_content id=\"ec50\">\n  panic: nil pointer dereference\n</pasted_content id=\"ec50\">\nplease fix\n\n",
			want: "  panic: nil pointer dereference\nplease fix",
		},
		{
			name: "crlf newlines inside wrapper",
			in:   "<pasted_content id=\"1\">\r\nline1\r\nline2\r\n</pasted_content id=\"1\">\r\n",
			want: "line1\r\nline2",
		},
		{
			name: "multiple sequential wrappers",
			in:   `<pasted_content>part1</pasted_content> and <pasted_content id="2">part2</pasted_content id="2">`,
			want: "part1 and part2",
		},
		{
			name: "empty wrapper returns empty",
			in:   `<pasted_content></pasted_content>`,
			want: "",
		},
		{
			name: "whitespace only wrapper returns empty",
			in:   "<pasted_content id=\"1\">  \n\t  </pasted_content id=\"1\">",
			want: "",
		},
		{
			name: "pasted_content_extra untouched",
			in:   `<pasted_content_extra>keep tag</pasted_content_extra>`,
			want: `<pasted_content_extra>keep tag</pasted_content_extra>`,
		},
		{
			name: "unclosed tag untouched",
			in:   `<pasted_content id="1">no closing tag here`,
			want: `<pasted_content id="1">no closing tag here`,
		},
		{
			name: "fenced code block backticks outside wrapper preserved",
			in:   "Example:\n```xml\n<pasted_content id=\"x\">keep</pasted_content id=\"x\">\n```\nDone",
			want: "Example:\n```xml\n<pasted_content id=\"x\">keep</pasted_content id=\"x\">\n```\nDone",
		},
		{
			name: "fenced code block tildes outside wrapper preserved",
			in:   "   ~~~html\n<pasted_content>keep</pasted_content>\n   ~~~",
			want: "   ~~~html\n<pasted_content>keep</pasted_content>\n   ~~~",
		},
		{
			name: "inline backtick span outside wrapper preserved",
			in:   "Use `<pasted_content id=\"1\">foo</pasted_content id=\"1\">` and ``<pasted_content>bar</pasted_content>`` literally",
			want: "Use `<pasted_content id=\"1\">foo</pasted_content id=\"1\">` and ``<pasted_content>bar</pasted_content>`` literally",
		},
		{
			name: "exact attribute close ignores different id and bare close",
			in:   "<pasted_content id=\"outer\">\nmention </pasted_content id=\"inner\"> and </pasted_content> safely\n</pasted_content id=\"outer\">",
			want: "mention </pasted_content id=\"inner\"> and </pasted_content> safely",
		},
		{
			name: "fenced example with same id inside wrapper does not prematurely close",
			in:   "<pasted_content id=\"same\">\n```xml\n<pasted_content id=\"same\">inner</pasted_content id=\"same\">\n```\nafter fence\n</pasted_content id=\"same\">",
			want: "```xml\n<pasted_content id=\"same\">inner</pasted_content id=\"same\">\n```\nafter fence",
		},
		{
			name: "inline code example with same id inside wrapper does not prematurely close",
			in:   "<pasted_content id=\"same\">tag `</pasted_content id=\"same\">` still inside</pasted_content id=\"same\">",
			want: "tag `</pasted_content id=\"same\">` still inside",
		},
		{
			name: "preserves control chars for CleanWithSpans",
			in:   "<pasted_content id=\"c1\">\n文件引用：@\"/work/a\x00b.txt\" \x1b[31mred\x1b[0m\n</pasted_content id=\"c1\">",
			want: "文件引用：@\"/work/a\x00b.txt\" \x1b[31mred\x1b[0m",
		},
		{
			name: "unmatched backtick still allows unwrapping after it",
			in:   "don't break ` here <pasted_content id=\"1\">hello</pasted_content id=\"1\">",
			want: "don't break ` here hello",
		},
		{
			name: "stray backtick inside pasted content does not pair across newline with later inline code",
			in:   "<pasted_content id=\"1\">\nError: unexpected token ` in line 42\n</pasted_content id=\"1\">\nPlease check `main.go`",
			want: "Error: unexpected token ` in line 42\nPlease check `main.go`",
		},
		{
			name: "stray backtick on preceding line does not pair across newline with later inline code",
			in:   "don't break ` here\n<pasted_content id=\"1\">hello</pasted_content id=\"1\">\ncheck `foo`",
			want: "don't break ` here\nhello\ncheck `foo`",
		},
		{
			name: "unclosed fenced code block inside pasted content still unwraps",
			in:   "<pasted_content id=\"1\">\n```go\nfunc broken() {\n</pasted_content id=\"1\">",
			want: "```go\nfunc broken() {",
		},
		{
			name: "closed fenced code block after unclosed open tag stays untouched",
			in:   "Mention <pasted_content id=\"1\">\n```xml\n</pasted_content id=\"1\">\n```",
			want: "Mention <pasted_content id=\"1\">\n```xml\n</pasted_content id=\"1\">\n```",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := UnwrapPastedContent(tc.in); got != tc.want {
				t.Fatalf("UnwrapPastedContent(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestPastedContentProjectionOrderingAndChatUserTextWanted(t *testing.T) {
	texts := []string{
		"",
		" ",
		"plain user text",
		"<system-reminder>harness injection</system-reminder>",
		"# AGENTS.md\ninstructions",
		"<pasted_content></pasted_content>",
		"<pasted_content id=\"1\">  \n </pasted_content id=\"1\">",
		"<pasted_content id=\"a1\"><system-reminder>user pasted log</system-reminder></pasted_content id=\"a1\">",
		"<pasted_content># AGENTS.md pasted by user</pasted_content>",
		"<pasted_content id=\"p1\">\nfix this bug\n</pasted_content id=\"p1\">",
		"```xml\n<pasted_content id=\"p2\">example</pasted_content id=\"p2\">\n```",
	}

	for _, text := range texts {
		rec := map[string]any{"type": "user", "uuid": "u1", "message": map[string]any{"role": "user", "content": text}}
		items := ChatRecord("claude", rec)
		if got, want := ChatUserTextWanted(text), len(items) > 0; got != want {
			t.Fatalf("ChatUserTextWanted(%q) = %v, ChatRecord len = %d", text, got, len(items))
		}
	}

	// Verify exact unwrapped projection for pasted user log starting with <system-reminder>.
	pastedSys := `<pasted_content id="a1"><system-reminder>user pasted log</system-reminder></pasted_content id="a1">`
	items := ChatRecord("claude", map[string]any{"type": "user", "uuid": "u-sys", "message": map[string]any{"role": "user", "content": pastedSys}})
	if len(items) != 1 || items[0].Text != "<system-reminder>user pasted log</system-reminder>" {
		t.Fatalf("pasted system-reminder projection = %+v", items)
	}

	// Verify queued_command attachment also unwraps cleanly.
	queuedRec := map[string]any{
		"type": "attachment",
		"uuid": "att-1",
		"attachment": map[string]any{
			"type":        "queued_command",
			"commandMode": "prompt",
			"origin":      map[string]any{"kind": "human"},
			"prompt":      "<pasted_content id=\"q1\">\nsteer message\n</pasted_content id=\"q1\">",
		},
	}
	qItems := ChatRecord("claude", queuedRec)
	if len(qItems) != 1 || qItems[0].Text != "steer message" {
		t.Fatalf("queued_command projection = %+v", qItems)
	}
}

func TestPastedContentUserTurnsClaudeEntriesAndPromptTitle(t *testing.T) {
	now := time.Now().UTC()
	var a model.Agent
	addUserTurn(&a, "u1", "<pasted_content id=\"1\">\nhello rail\n</pasted_content id=\"1\">", now, nil)
	addUserTurn(&a, "u2", "<pasted_content id=\"2\">  \n </pasted_content id=\"2\">", now.Add(time.Second), nil)
	addUserTurn(&a, "u3", "<pasted_content id=\"3\"><system-reminder>user log</system-reminder></pasted_content id=\"3\">", now.Add(2*time.Second), nil)
	addUserTurn(&a, "u4", "<system-reminder>harness</system-reminder>", now.Add(3*time.Second), nil)
	addUserTurn(&a, "u5", "<pasted_content id=\"5\">  </pasted_content id=\"5\">", now.Add(4*time.Second), []model.Image{{Type: "image/png", Data: "x"}})
	if len(a.UserTurns) != 3 {
		t.Fatalf("UserTurns = %+v, want 3 entries", a.UserTurns)
	}
	if a.UserTurns[0].Text != "hello rail" || a.UserTurns[1].Text != "<system-reminder>user log</system-reminder>" || a.UserTurns[2].Text != "" || len(a.UserTurns[2].Images) != 1 {
		t.Fatalf("unexpected UserTurns = %+v", a.UserTurns)
	}

	// Claude full Load (wire path) unwraps Entries, UserTurns, and Task title.
	transcript := filepath.Join(t.TempDir(), "session.jsonl")
	lines := []string{
		`{"type":"user","uuid":"u-title","timestamp":"2026-12-09T01:00:00Z","message":{"role":"user","content":"<pasted_content id=\"t1\">\n修复登录超时\n</pasted_content id=\"t1\">"}}`,
		`{"type":"user","uuid":"u-empty","timestamp":"2026-12-09T01:00:01Z","message":{"role":"user","content":"<pasted_content id=\"t2\">\n  \n</pasted_content id=\"t2\">"}}`,
		`{"type":"attachment","uuid":"att-q","timestamp":"2026-12-09T01:00:02Z","attachment":{"type":"queued_command","commandMode":"prompt","origin":{"kind":"human"},"prompt":"<pasted_content id=\"q9\">\n追加检查\n</pasted_content id=\"q9\">"}}`,
	}
	if err := os.WriteFile(transcript, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	snap := Load(model.Manifest{Version: 1, ID: "r1", Profile: model.Profile{Engine: "claude"}, RootSessionID: "s1", Transcript: transcript})
	if len(snap.Agents) != 1 {
		t.Fatalf("agents = %+v", snap.Agents)
	}
	lead := snap.Agents[0]
	if lead.Task != "修复登录超时" {
		t.Fatalf("Task = %q, want 修复登录超时", lead.Task)
	}
	if len(lead.UserTurns) != 2 || lead.UserTurns[0].Text != "修复登录超时" || lead.UserTurns[1].Text != "追加检查" {
		t.Fatalf("UserTurns = %+v", lead.UserTurns)
	}
	for _, e := range lead.Entries {
		if strings.Contains(e.Text, "<pasted_content") {
			t.Fatalf("leaked <pasted_content> in agent.Entries: %+v", e)
		}
	}
	if len(lead.Entries) != 2 || lead.Entries[0].Text != "修复登录超时" || lead.Entries[1].Text != "追加检查" {
		t.Fatalf("Entries = %+v", lead.Entries)
	}

	// promptTitle edge cases
	if got := promptTitle("<pasted_content id=\"1\">\n修复标题\n</pasted_content id=\"1\">"); got != "修复标题" {
		t.Fatalf("promptTitle pasted = %q", got)
	}
	if got := promptTitle("<pasted_content id=\"1\">\n" + handoff.DiscussPrefix + "聊聊设计\n</pasted_content id=\"1\">"); got != "聊聊设计" {
		t.Fatalf("promptTitle pasted discuss = %q", got)
	}
	if got := promptTitle("<system-reminder>ignored</system-reminder>"); got != "" {
		t.Fatalf("promptTitle harness = %q", got)
	}
	if got := promptTitle("<pasted_content id=\"1\">   </pasted_content id=\"1\">"); got != "" {
		t.Fatalf("promptTitle empty pasted = %q", got)
	}
}

func TestSteerAndSawPromptWithPastedContentAndNativeImages(t *testing.T) {
	b64 := testTinyPNGBase64(t)
	path := filepath.Join(t.TempDir(), "claude.jsonl")
	records := []string{
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}`,
		`{"type":"attachment","attachment":{"type":"queued_command","commandMode":"prompt","origin":{"kind":"human"},"prompt":"<pasted_content id=\"s1\">\nSTEER-pasted\n</pasted_content id=\"s1\">"}}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(records, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// Tool result alone must not match empty want or count as user typed.
	if seen, edited, _, err := SawPromptOrAny("claude", path, 0, "STEER-pasted"); err != nil || !seen || edited {
		t.Fatalf("SawPromptOrAny pasted queued_command: seen=%v edited=%v err=%v", seen, edited, err)
	}

	// Image-only user prompt (image block only) counts as anyUser for SawPromptOrAny.
	imgOnlyPath := filepath.Join(t.TempDir(), "imgonly.jsonl")
	imgOnly := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"done"}]}}` + "\n" +
		`{"type":"user","message":{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + b64 + `"}}]}}` + "\n"
	if err := os.WriteFile(imgOnlyPath, []byte(imgOnly), 0600); err != nil {
		t.Fatal(err)
	}
	if seen, edited, _, err := SawPromptOrAny("claude", imgOnlyPath, 0, ""); err != nil || !seen || !edited {
		t.Fatalf("SawPromptOrAny image-only: seen=%v edited=%v err=%v", seen, edited, err)
	}

	// Tool result ONLY must NOT trigger SawPromptOrAny even when want == "".
	toolOnlyPath := filepath.Join(t.TempDir(), "toolonly.jsonl")
	if err := os.WriteFile(toolOnlyPath, []byte(`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"done"}]}}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if seen, edited, _, err := SawPromptOrAny("claude", toolOnlyPath, 0, ""); err != nil || seen || edited {
		t.Fatalf("tool_result matched empty want: seen=%v edited=%v err=%v", seen, edited, err)
	}

	// Standalone [Image #1] text block also counts as anyUser, and [Image #1] + text matches exact.
	imgTextPath := filepath.Join(t.TempDir(), "imgtext.jsonl")
	imgText := `{"type":"user","message":{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + b64 + `"}},{"type":"text","text":"[Image #1]\n\nlook at screenshot"}]}}` + "\n"
	if err := os.WriteFile(imgTextPath, []byte(imgText), 0600); err != nil {
		t.Fatal(err)
	}
	if seen, edited, _, err := SawPromptOrAny("claude", imgTextPath, 0, "look at screenshot"); err != nil || !seen || edited {
		t.Fatalf("SawPromptOrAny claude image+text: seen=%v edited=%v err=%v", seen, edited, err)
	}

	// Codex native image + text steer skips <image ...> / </image> framing blocks.
	codexPath := filepath.Join(t.TempDir(), "codex.jsonl")
	codexLine, _ := json.Marshal(map[string]any{
		"type": "response_item",
		"payload": map[string]any{
			"type": "message",
			"role": "user",
			"content": []any{
				map[string]any{"type": "input_text", "text": `<image name=[Image #1] path="/tmp/a.png">`},
				map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + b64},
				map[string]any{"type": "input_text", "text": "</image>"},
				map[string]any{"type": "input_text", "text": "check this diff"},
			},
		},
	})
	if err := os.WriteFile(codexPath, append(codexLine, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	if seen, _, err := SawPrompt("codex", codexPath, 0, "check this diff"); err != nil || !seen {
		t.Fatalf("CodexSawPrompt with image framing: seen=%v err=%v", seen, err)
	}
}

func TestCodexImageFramingCleanup(t *testing.T) {
	b64 := testTinyPNGBase64(t)
	dataURI := "data:image/png;base64," + b64

	// Image + text: strips paired <image ...> and </image> blocks, keeps text and image.
	rec := map[string]any{
		"type": "response_item",
		"payload": map[string]any{
			"id":   "msg-1",
			"type": "message",
			"role": "user",
			"content": []any{
				map[string]any{"type": "input_text", "text": `<image name=[Image #1] path="/tmp/a.png">`},
				map[string]any{"type": "input_image", "image_url": dataURI},
				map[string]any{"type": "input_text", "text": "</image>"},
				map[string]any{"type": "input_text", "text": `<image name=[Image #2] path="/tmp/b.png">`},
				map[string]any{"type": "local_image", "path": "/tmp/b.png"},
				map[string]any{"type": "input_text", "text": "</image>"},
				map[string]any{"type": "input_text", "text": "对比两张图"},
			},
		},
	}
	items := ChatRecord("codex", rec)
	if len(items) != 1 || items[0].Text != "对比两张图" || len(items[0].Images) != 2 {
		t.Fatalf("codex image+text = %+v", items)
	}
	mime, imgBytes, ok := ExtractChatImage("codex", rec, 0, "msg-1", 0)
	if !ok || mime != "image/png" || len(imgBytes) == 0 {
		t.Fatalf("ExtractChatImage codex image+text = (%q, %d, %v)", mime, len(imgBytes), ok)
	}

	// Image-only Codex message: Text becomes "", Images kept!
	imgOnlyRec := map[string]any{
		"type": "response_item",
		"payload": map[string]any{
			"id":   "msg-2",
			"type": "message",
			"role": "user",
			"content": []any{
				map[string]any{"type": "input_text", "text": `<image name=[Image #1] path="/tmp/a.png">`},
				map[string]any{"type": "input_image", "image_url": dataURI},
				map[string]any{"type": "input_text", "text": "</image>"},
			},
		},
	}
	imgOnlyItems := ChatRecord("codex", imgOnlyRec)
	if len(imgOnlyItems) != 1 || imgOnlyItems[0].Text != "" || len(imgOnlyItems[0].Images) != 1 {
		t.Fatalf("codex image-only = %+v", imgOnlyItems)
	}

	// Standalone user text with <image ...> and NO sibling image block stays intact.
	standaloneRec := map[string]any{
		"type": "response_item",
		"payload": map[string]any{
			"id":   "msg-3",
			"type": "message",
			"role": "user",
			"content": []any{
				map[string]any{"type": "input_text", "text": `<image name="[Image #1]">看一下这个报错截图`},
			},
		},
	}
	standaloneItems := ChatRecord("codex", standaloneRec)
	if len(standaloneItems) != 1 || standaloneItems[0].Text != `<image name="[Image #1]">看一下这个报错截图` {
		t.Fatalf("standalone codex text = %+v", standaloneItems)
	}

	// Codex Load (codex.go wire + generic paths) strips paired <image ...>/</image>
	// framing from Entries, UserTurns, and Task title.
	rolloutDir := t.TempDir()
	rollout := filepath.Join(rolloutDir, "rollout.jsonl")
	metaBytes, _ := json.Marshal(map[string]any{
		"type":      "session_meta",
		"timestamp": "2026-12-09T00:59:59Z",
		"payload":   map[string]any{"id": "cx-s1", "cwd": rolloutDir},
	})
	rLine, _ := json.Marshal(map[string]any{
		"type":      "response_item",
		"timestamp": "2026-12-09T01:00:00Z",
		"payload": map[string]any{
			"id":   "cx-msg-1",
			"type": "message",
			"role": "user",
			"content": []any{
				map[string]any{"type": "input_text", "text": `<image name=[Image #1] path="/tmp/a.png">`},
				map[string]any{"type": "input_image", "image_url": dataURI},
				map[string]any{"type": "input_text", "text": "</image>"},
				map[string]any{"type": "input_text", "text": "帮我看看这个报错"},
			},
		},
	})
	if err := os.WriteFile(rollout, append(append(metaBytes, '\n'), append(rLine, '\n')...), 0600); err != nil {
		t.Fatal(err)
	}
	snap := Load(model.Manifest{Version: 1, ID: "cx-r1", Profile: model.Profile{Engine: "codex"}, RootSessionID: "cx-s1", Transcript: rollout})
	if len(snap.Agents) != 1 {
		t.Fatalf("codex agents = %+v", snap.Agents)
	}
	lead := snap.Agents[0]
	if lead.Task != "帮我看看这个报错" {
		t.Fatalf("codex Task = %q, want 帮我看看这个报错", lead.Task)
	}
	if len(lead.UserTurns) != 1 || lead.UserTurns[0].Text != "帮我看看这个报错" {
		t.Fatalf("codex UserTurns = %+v", lead.UserTurns)
	}
	if len(lead.Entries) != 1 || lead.Entries[0].Text != "帮我看看这个报错" {
		t.Fatalf("codex Entries = %+v", lead.Entries)
	}
}

func TestCountComposerImageChipsAndPastedInBoxWithImages(t *testing.T) {
	rule := strings.Repeat("─", 40)
	claudeBox := func(body ...string) []string {
		lines := []string{rule, "❯ " + body[0]}
		lines = append(lines, body[1:]...)
		lines = append(lines, rule)
		return lines
	}

	if n := CountComposerImageChips("claude", claudeBox("[Image #1] [Image #2] explain")); n != 2 {
		t.Fatalf("claude chips = %d, want 2", n)
	}
	if n := CountComposerImageChips("codex", []string{"› [Image #1] inspect", "", "? for shortcuts"}); n != 1 {
		t.Fatalf("codex chips = %d, want 1", n)
	}
	if n := CountComposerImageChips("claude", []string{"Do you want to proceed?", "❯ 1. Yes", "  2. No"}); n != 0 {
		t.Fatalf("dialog chips = %d, want 0", n)
	}
	if n := CountComposerImageChips("bash", []string{"$ [Image #1]"}); n != 0 {
		t.Fatalf("unknown engine chips = %d, want 0", n)
	}

	// PastedInBoxWithImages: image-only
	if got := PastedInBoxWithImages("claude", claudeBox("[Image #1] [Image #2]"), "", "", 2); got != PasteExact {
		t.Fatalf("image-only exact = %v", got)
	}
	if got := PastedInBoxWithImages("claude", claudeBox("[Image #1]"), "", "", 2); got != PasteEdited {
		t.Fatalf("image-only missing chip = %v", got)
	}
	if got := PastedInBoxWithImages("claude", claudeBox("[Image #1] extra"), "", "", 1); got != PasteEdited {
		t.Fatalf("image-only extra text = %v", got)
	}
	if got := PastedInBoxWithImages("claude", claudeBox("unrelated"), "", "", 1); got != PasteGone {
		t.Fatalf("image-only gone = %v", got)
	}

	// PastedInBoxWithImages: image + text (including prose mentioning [Image #1])
	if got := PastedInBoxWithImages("claude", claudeBox("[Image #1] [Image #2] 对比 [Image #1] 和 [Image #2]"), "对比 [Image #1] 和 [Image #2]", "", 2); got != PasteExact {
		t.Fatalf("image+text prose exact = %v", got)
	}
	if got := PastedInBoxWithImages("claude", claudeBox("[Image #1] check this"), "check this", "", 2); got != PasteEdited {
		t.Fatalf("image+text missing chip = %v", got)
	}
	if got := PastedInBoxWithImages("claude", claudeBox("[Image #1] [Image #2] [Image #3] check this"), "check this", "", 2); got != PasteEdited {
		t.Fatalf("image+text extra chip = %v", got)
	}
	if got := PastedInBoxWithImages("claude", claudeBox("[Image #1] [Image #2]"), "check this", "", 2); got != PasteEdited {
		t.Fatalf("image+text deleted text keeping chips = %v, want PasteEdited", got)
	}
	if got := PastedInBoxWithImages("claude", claudeBox("[Image #1]"), "check this", "", 2); got != PasteEdited {
		t.Fatalf("image+text deleted text and one chip = %v, want PasteEdited", got)
	}
	if got := PastedInBoxWithImages("claude", claudeBox("unrelated"), "check this", "", 2); got != PasteGone {
		t.Fatalf("image+text unrelated no chips = %v, want PasteGone", got)
	}

	// PastedInBoxWithImages + PastePlaceholderWithImages: image + folded paste
	multi := "line1\nline2\nline3\nline4"
	foldedScreen := claudeBox("[Image #1] [Pasted text #2 +3 lines]")
	ph := PastePlaceholderWithImages("claude", foldedScreen, multi, 1)
	if ph != "[Pasted text #2 +3 lines]" {
		t.Fatalf("PastePlaceholderWithImages = %q", ph)
	}
	if got := PastedInBoxWithImages("claude", foldedScreen, multi, ph, 1); got != PasteExact {
		t.Fatalf("image+folded exact = %v", got)
	}
	if got := PastedInBoxWithImages("claude", foldedScreen, multi, "", 1); got != PasteUnverified {
		t.Fatalf("image+folded unverified = %v", got)
	}
}
