package providers

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
)

func TestComposerIdle(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		engine string
		lines  []string
		x, y   int
		want   bool
	}{
		{"empty claude prompt", "claude", []string{"done", "╭──╮", "❯ ", "╰──╯"}, 2, 2, true},
		{"empty codex prompt", "codex", []string{"done", "› "}, 2, 1, true},
		{"draft typed", "claude", []string{"❯ fix the bug"}, 14, 0, false},
		{"single line caret home", "claude", []string{"❯ 已有草稿"}, 2, 0, false},
		{"multi line caret home", "claude", []string{"❯ 第一行", "  第二行", "────────────────"}, 2, 0, false},
		{"blank first line caret home", "codex", []string{"› ", "  第二行", ""}, 2, 0, false},
		{"blank continuation before text", "codex", []string{"› ", "", "  草稿", ""}, 2, 0, false},
		{"codex known placeholder", "codex", []string{"› Ask Codex to do anything", "", "  ? for shortcuts"}, 2, 0, true},
		{"codex unknown placeholder", "codex", []string{"› Something not recognised", ""}, 2, 0, false},
		{"cursor before input", "codex", []string{"› "}, 0, 0, false},
		{"cursor not on prompt", "claude", []string{"❯ ", "other"}, 5, 1, false},
		{"turn running", "claude", []string{"✻ Thinking… (esc to interrupt)", "❯ "}, 2, 1, false},
		{"permission dialog", "claude", []string{"Do you want to proceed?", "❯ 1. Yes", "  2. No"}, 4, 1, false},
		{"no prompt", "claude", []string{"plain shell $ "}, 13, 0, false},
		{"wrong engine marker", "codex", []string{"❯ "}, 2, 0, false},
		{"no recogniser (engine other)", "", []string{"❯ "}, 2, 0, false},
	} {
		if got := ComposerIdle(tc.engine, tc.lines, tc.x, tc.y); got != tc.want {
			t.Errorf("%s: got %v", tc.name, got)
		}
	}
}

func TestComposerRunning(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, engine string
		lines        []string
		y            int
		want         bool
	}{
		{"codex working", "codex", []string{"• Working (13s • esc to interrupt)", "› "}, 1, true},
		{"claude working", "claude", []string{"✻ Thinking… (esc to interrupt)", "❯ "}, 1, true},
		{"control-c hint", "codex", []string{"• Working (ctrl+c to interrupt)", "› "}, 1, true},
		{"permission overrides hint", "codex", []string{"• Working (esc to interrupt)", "› 1. Yes, proceed", "  2. No", "Esc to cancel"}, 1, false},
		{"question in draft", "codex", []string{"› esc to interrupt"}, 0, false},
		{"earlier turn", "claude", []string{"✻ Thinking… (esc to interrupt)", "❯ earlier prompt", "Done", "❯ "}, 3, false},
		{"completed question", "codex", []string{"• Continue?", "Worked for 45m 26s", "› "}, 2, false},
		{"cursor off input", "codex", []string{"• Working (esc to interrupt)", "› "}, 0, false},
		{"unknown cli", "other", []string{"Working (esc to interrupt)", "❯ "}, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ComposerRunning(tc.engine, tc.lines, tc.y); got != tc.want {
				t.Fatalf("running = %v, want %v", got, tc.want)
			}
		})
	}
}

// geminiScreen is a screen of the real Gemini CLI 0.59.0 (testdata, read
// through ptyd against a mock model API, cli_more r3).
func geminiScreen(t *testing.T, name string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "gemini-0.59", name+".txt"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

// BG14-01: Gemini CLI has no hooks; Loom types into it only at its empty
// input box, presses Enter only while its draft is still in that box, and
// sees its approval dialog as blocking. Real screens first, then variants.
func TestGeminiComposer(t *testing.T) {
	t.Parallel()
	empty, draft, dialog, long := geminiScreen(t, "1-empty"), geminiScreen(t, "2-draft"), geminiScreen(t, "3-dialog"), geminiScreen(t, "6-long-draft")
	replace := func(lines []string, row int, text string) []string {
		out := append([]string(nil), lines...)
		out[row] = text
		return out
	}
	for _, tc := range []struct {
		name                string
		lines               []string
		y                   int
		draft               string
		idle, open, blocked bool
	}{
		{"real empty input", empty, 18, "", true, false, false},
		{"real draft", draft, 18, "删除 build 目录", false, true, false},
		{"real approval dialog (history > line above)", dialog, 28, "删除 build 目录", false, false, true},
		{"real long paste placeholder", long, 26, "第一行很长的说明文字\n第二行", false, true, false},
		// BG32-02: the cursor sits at the end of a draft that spans rows.
		{"real 3-line draft", geminiScreen(t, "7-multi-0"), 20, "第一行说明\n第二行说明\n第三行说明", false, true, false},
		{"real wrapped one-line draft", geminiScreen(t, "7-multi-1"), 25, strings.Repeat("请把这个仓库里所有的单元测试跑一遍并修好失败的用例", 3), false, true, false},
		{"real 2-line draft below a sent message", geminiScreen(t, "7-multi-2"), 25, "line one\nline two", false, true, false},
		{"real empty box after a multi-line send", geminiScreen(t, "8-after-multi-enter"), 24, "", true, false, false},
		// BG57-01: blank lines of a draft are blank rows inside the box.
		{"real draft with a blank line", geminiScreen(t, "9-blank-0"), 20, "先看日志。\n\n然后修测试。", false, true, false},
		{"real draft with two blank lines and an indent", geminiScreen(t, "9-blank-1"), 26, "第一段\n\n\n第二段\n  缩进行", false, true, false},
		{"cursor below the box", geminiScreen(t, "7-multi-0"), 22, "第一行说明\n第二行说明\n第三行说明", false, false, false},
		{"a quoted line inside the draft", replace(replace(geminiScreen(t, "7-multi-2"), 24, " > 引用如下"), 25, "   > 原文"), 25, "引用如下\n> 原文", false, true, false},
		{"cursor off the input line", empty, 20, "", false, false, false},
		{"draft, cursor off the input line", draft, 20, "删除 build 目录", false, false, false},
		{"another draft than ours", draft, 18, "完全不同的话", false, false, false},
		{"YOLO prefix", replace(empty, 18, " *   Type your message or @path/to/file"), 18, "", true, false, false},
		{"vim NORMAL placeholder", replace(empty, 18, " >   Press 'i' for INSERT mode."), 18, "", false, false, false},
		{"shell mode", replace(empty, 18, " !   Type your shell command"), 18, "", false, false, false},
		{"turn running", replace(empty, 14, "⠏ Thinking… (esc to cancel, 3s)"), 18, "", false, false, false},
	} {
		if got := ComposerIdle("gemini", tc.lines, 3, tc.y); got != tc.idle {
			t.Errorf("%s: idle %v", tc.name, got)
		}
		if got := ComposerOpen("gemini", tc.lines, tc.y, tc.draft); got != tc.open {
			t.Errorf("%s: open %v", tc.name, got)
		}
		if got := ComposerBlocked("gemini", tc.lines); got != tc.blocked {
			t.Errorf("%s: blocked %v", tc.name, got)
		}
	}
	// A kind without a recogniser never reports an input box Loom may use.
	if ComposerIdle("", empty, 3, 18) || ComposerOpen("", draft, 18, "删除 build 目录") || ComposerBlocked("", dialog) {
		t.Error("an unrecognised CLI was typed into")
	}
}

func TestComposerKind(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		p    model.Profile
		want string
	}{
		{model.Profile{Engine: "claude", Command: "dscc"}, "claude"},
		{model.Profile{Engine: "codex", Command: "codex-alt"}, "codex"},
		{model.Profile{Engine: "other", Command: "gemini"}, "gemini"},
		{model.Profile{Engine: "other", Command: "/opt/bin/gemini"}, "gemini"},
		{model.Profile{Engine: "other", Command: "gem", Path: "/usr/lib/node_modules/@google/gemini-cli/bundle/gemini.js"}, "gemini"},
		{model.Profile{Engine: "other", Command: "utility", Path: "/usr/lib/node_modules/@google/gemini-cli/node_modules/helper/utility.js"}, ""},
		{model.Profile{Engine: "other", Command: "gem", Path: "/usr/lib/node_modules/helper/node_modules/@google/gemini-cli/bundle/gemini.js"}, "gemini"},
		{model.Profile{Engine: "other", Command: "opencode"}, ""},
		{model.Profile{Engine: "other", Command: "agy"}, ""},
		{model.Profile{Engine: "other", Command: "my-wrapper"}, ""},
	} {
		if got := ComposerKind(tc.p); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.p, got, tc.want)
		}
	}
}

// Rows of real dialogs (BG20-03): Claude Code 2.1.289 permission and question
// (quickcmd_enter r3/r5 probes), Gemini CLI 0.59.0 approval (cli_more r3),
// Codex 0.163 approval (composer round4). An Enter or a digit answers each
// of them. Only rows below the last row of the CLI's input box count
// (BG43-01): a dialog takes the box's place, the Agent's own answer sits
// above it.
func TestDialogShown(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		engine string
		lines  []string
		want   bool
	}{
		{"claude permission", "claude", []string{"❯ please run the command", " touch probe-made-this", " Do you want to proceed?", " ❯ 1. Yes", "   4. No", " Esc to cancel · Tab to amend"}, true},
		{"claude menu rows alone", "claude", []string{" ❯ 1. Yes", "   2. No"}, true},
		{"claude question", "claude", []string{"❯ please run the command", " ☐ Pick", "Which one should I use?", "❯ 1. Alpha", "     first", "  4. Type something.", "  5. Chat about this", "Enter to select · ↑/↓ to navigate · Esc to cancel"}, true},
		{"gemini approval", "other", []string{" > 删除 build 目录", "│ Allow execution of [Shell]?        │", "│ ● 1. Allow once                     │", "│   2. Allow for this session         │", "  Action Required (main)"}, true},
		{"codex approval", "codex", []string{"› please ask me a question", "$ touch probe-made-this", " › 1. Yes, proceed (y)", "   2. Yes, and don't ask again (p)", "Press enter to confirm or esc to cancel"}, true},
		{"claude prompt with history", "claude", []string{"❯ please run the command", "  Ran 1 shell command", "● PROBE-DONE", "❯ "}, false},
		{"turn running", "claude", []string{"✻ Thinking… (esc to interrupt)", "❯ "}, false},
		{"numbered list in output", "other", []string{"1. Create GEMINI.md files", "2. /help for more information", " >   Type your message or @path/to/file"}, false},
		{"answer asks, input box below", "claude", []string{"● Done. Do you want to also update the tests?", "❯\u00a0", "  ⏸ manual mode on · ? for shortcuts"}, false},
		{"answer is a numbered list", "claude", []string{"● 1. Fixed the parser", "  2. Added a test", "❯ "}, false},
		{"codex answer asks, composer below", "codex", []string{"• Do you want to rerun the suite?", "› "}, false},
	} {
		if got := DialogShown(tc.engine, tc.lines); got != tc.want {
			t.Errorf("%s: got %v", tc.name, got)
		}
	}
}

func TestComposerAtPrompt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		engine string
		lines  []string
		y      int
		want   bool
	}{
		{"empty claude prompt", "claude", []string{"● PROBE-DONE", "❯ "}, 1, true},
		{"draft in the box", "claude", []string{"❯ make check"}, 0, true},
		{"claude 2.1.289 empty box (no-break space)", "claude", []string{"❯\u00a0"}, 0, true},
		{"turn running", "codex", []string{"• Working (esc to interrupt)", "› "}, 1, true},
		{"cursor on a menu row", "claude", []string{"❯ please run the command", " Do you want to proceed?", " ❯ 1. Yes"}, 2, false},
		{"cursor below the prompt", "claude", []string{"❯ ", "starting…"}, 1, false},
		{"other marker", "codex", []string{"❯ "}, 0, false},
		{"no rows", "claude", nil, 0, false},
	} {
		if got := ComposerAtPrompt(tc.engine, tc.lines, tc.y); got != tc.want {
			t.Errorf("%s: got %v", tc.name, got)
		}
	}
}

// CMP-Q: rows are the bottom of real screens (Claude Code 2.1.289, Codex
// 0.163.0-alpha.5, 80 columns) rebuilt by ptyd's emulator from the CLIs'
// own output with a draft typed and not sent (composer report r3).
func TestComposerDraft(t *testing.T) {
	t.Parallel()
	rule := "────────────────────────────────────────────────────────────────────────────────"
	please := "please please please please please please please please please please please"
	for _, tc := range []struct {
		name   string
		engine string
		lines  []string
		x, y   int
		want   bool
	}{
		{"claude empty", "claude", []string{"  ◐ medium · /effort", rule, "❯", rule, "  ⏵⏵ auto mode on"}, 2, 2, false},
		{"claude one line", "claude", []string{"  ◐ medium · /effort", rule, "❯ fix the login bug", rule, "  ⏵⏵ auto mode on"}, 19, 2, true},
		{"claude two lines", "claude", []string{"  ctrl+g to edit in Vim", rule, "❯ first line", "  second line", rule}, 13, 3, true},
		{"claude wrapped", "claude", []string{rule, "❯ " + please, "  please please please", rule}, 23, 2, true},
		{"codex empty with placeholder", "codex", []string{"", "› Ask Codex to do anything", "", "  ? for shortcuts"}, 2, 1, false},
		{"codex one line", "codex", []string{"", "› fix the login bug", ""}, 19, 1, true},
		{"codex two lines", "codex", []string{"› first line", "  second line", "", "  gpt-5.1-codex-mini default"}, 13, 1, true},
		{"codex wrapped", "codex", []string{"› " + please, "  please please please", ""}, 23, 1, true},
		{"cursor in the footer", "claude", []string{"❯", rule, "  ⏵⏵ auto mode on"}, 10, 2, false},
		{"no prompt on screen", "claude", []string{"Welcome", "loading…"}, 8, 1, false},
		{"menu, not a prompt", "claude", []string{"Do you want to proceed?", "❯ 1. Yes", "  2. No"}, 8, 1, false},
		{"unknown CLI", "gemini", []string{"> half typed"}, 12, 0, false},
	} {
		if got := ComposerDraft(tc.engine, tc.lines, tc.x, tc.y); got != tc.want {
			t.Errorf("%s: got %v", tc.name, got)
		}
	}
}

// FT118-02: only Codex's own commands skip `codex queue`.
func TestCodexSlashCommand(t *testing.T) {
	for text, want := range map[string]bool{
		"/compact": true, " /compact\n": true, "/model gpt-5.1": true, "/new": true,
		"/compacts": false, "/tmp/x.log 看一下": false, "compact": false, "请 /compact": false, "/": false,
	} {
		if got := CodexSlashCommand(text); got != want {
			t.Errorf("%q: %v, want %v", text, got, want)
		}
	}
}

// BG200-01/02: where a pasted queued message is, read off Claude Code
// 2.1.289's real screens (composer report r11, round11/paste_probe.py): as
// pasted (verbatim, wrapped, multi-line, or folded into "[Pasted text #N
// +M lines]"), edited in the box, gone from it, or not to be seen (a dialog
// in place of the box).
func TestPastedInBox(t *testing.T) {
	var screens map[string]struct {
		Lines []string `json:"lines"`
	}
	b, err := os.ReadFile("testdata/claude-paste-screens.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &screens); err != nil {
		t.Fatal(err)
	}
	short := "先别删 build 目录"
	long := "审阅意见：" + strings.Repeat("handler 里的空指针要先判空，", 12)
	multi := "第一行：先别删 build\n第二行：跑一下单测\n第三行：再提交"
	var huge []string
	for i := range 40 {
		huge = append(huge, fmt.Sprintf("line %d: some reviewed code", i))
	}
	h, h39 := strings.Join(huge, "\n"), strings.Join(huge[:39], "\n")
	const own = "[Pasted text #1 +39 lines]" // the placeholder seen after loomd's paste
	for _, tc := range []struct {
		screen, text, placeholder string
		want                      PasteState
	}{
		{"short", short, "", PasteExact},
		{"long", long, "", PasteExact},
		{"multi", multi, "", PasteExact},
		{"huge", h, own, PasteExact},
		{"huge", h, "", PasteUnverified},                       // folded, its number never seen: cannot tell
		{"huge", h, "[Pasted text #2 +39 lines]", PasteGone},   // BG244-02: another paste of as many lines
		{"huge", h39, "[Pasted text #1 +38 lines]", PasteGone}, // another line count
		{"short-edited", short, "", PasteEdited},
		{"huge-edited", h, own, PasteEdited},
		{"short-cleared", short, "", PasteGone},
		{"short", "另一条消息", "", PasteGone},
		{"dialog", short, "", PasteUnknown},
		{"no-screen", short, "", PasteUnknown}, // nothing read: no input box
	} {
		if got := PastedInBox("claude", screens[tc.screen].Lines, tc.text, tc.placeholder); got != tc.want {
			t.Errorf("%s / %.12q / %q: %v, want %v", tc.screen, tc.text, tc.placeholder, got, tc.want)
		}
	}
	// The number is what the box shows for this paste alone.
	for screen, want := range map[string]string{"huge": own, "huge-edited": "", "short": "", "dialog": ""} {
		if got := PastePlaceholder("claude", screens[screen].Lines, h); got != want {
			t.Errorf("placeholder on %s: %q, want %q", screen, got, want)
		}
	}
	if got := PastedInBox("codex", screens["short"].Lines, short, ""); got != PasteUnknown {
		t.Errorf("codex: %v", got)
	}
}

// BG200-02: after a pasted message only something the user typed clears it.
// Record shapes from real Claude Code 2.1.289 transcripts and a Codex 0.163
// rollout (composer report r11), keys in their real order.
func TestSawAnyPrompt(t *testing.T) {
	for _, tc := range []struct {
		engine, line string
		want         bool
	}{
		{"claude", `{"parentUuid":"p","type":"user","message":{"role":"user","content":"先别删 build 目录 plus more"},"promptId":"x"}`, true},
		{"claude", `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"[Image #1] 看下这个"}]},"origin":{"kind":"human"}}`, true},
		{"claude", `{"type":"attachment","attachment":{"type":"queued_command","prompt":"补一句","commandMode":"prompt","origin":{"kind":"human"}}}`, true},
		{"claude", `{"type":"user","message":{"role":"user","content":"Caveat: the messages below"},"isMeta":true}`, false},
		{"claude", `{"type":"user","message":{"role":"user","content":"This session is being continued"},"isCompactSummary":true,"isVisibleInTranscriptOnly":true}`, false},
		{"claude", `{"type":"user","message":{"role":"user","content":"<task-notification>\n<task-id>b6</task-id>"},"origin":{"kind":"task-notification"}}`, false},
		{"claude", `{"type":"user","message":{"role":"user","content":"<command-name>/compact</command-name>"}}`, false},
		{"claude", `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]}}`, false},
		{"claude", `{"type":"user","message":{"role":"user","content":[{"tool_use_id":"t","type":"tool_result","content":"ok"}]}}`, false},
		{"claude", `{"type":"user","message":{"role":"user","content":"hi"},"isMeta":true,"origin":{"kind":"peer"}}`, false},
		{"claude", `{"type":"user","message":{"role":"user","content":"heavy 队列卡死"},"origin":{"kind":"peer"}}`, false},
		{"codex", `{"timestamp":"t","ordinal":23,"type":"event_msg","payload":{"type":"item_completed","thread_id":"a","turn_id":"b","item":{"type":"UserMessage","id":"c","client_id":"d","content":[{"type":"text","text":"改过再发","text_elements":[]}]}}}`, true},
		{"codex", `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>x</environment_context>"}]}}`, false},
	} {
		path := filepath.Join(t.TempDir(), "t.jsonl")
		if err := os.WriteFile(path, []byte(tc.line+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if got, _, err := SawAnyPrompt(tc.engine, path, 0); err != nil || got != tc.want {
			t.Errorf("%s %.60s: %v %v, want %v", tc.engine, tc.line, got, err, tc.want)
		}
	}
}

// FT118-01: one table of built-in commands per CLI, names and aliases as
// in Claude Code 2.1.289's and Codex 0.163's binaries (composer report r12);
// a command matches by name or alias, with or without arguments.
func TestSlashCommandOf(t *testing.T) {
	for _, tc := range []struct {
		engine, text, want string
		picker             bool
	}{
		{"claude", "/compact", "compact", false},
		{"claude", "/cost", "usage", true}, // an alias
		{"claude", "/model", "model", true},
		{"claude", "/model opus", "model", false}, // arguments: no choice left to make
		{"claude", "/resume", "resume", true},
		{"claude", "/new", "clear", false},
		{"claude", "/status", "status", true},
		{"claude", "/review", "", false}, // Codex's, not Claude's
		{"codex", "/review", "review", false},
		{"codex", "/model", "model", true},
		{"codex", "/cost", "", false},
		{"gemini", "/compact", "", false},
		{"claude", "/tmp/x.log 看一下", "", false},
	} {
		c := SlashCommandOf(tc.engine, tc.text)
		got := ""
		if c != nil {
			got = c.Name
		}
		if got != tc.want || (c != nil && c.Picker != tc.picker) {
			t.Errorf("%s %q: %+v, want %q picker %v", tc.engine, tc.text, c, tc.want, tc.picker)
		}
	}
	for _, e := range []string{"claude", "codex"} {
		for _, c := range SlashCommands(e) {
			if c.Name == "" || c.Desc == "" {
				t.Errorf("%s: %+v", e, c)
			}
		}
	}
}
