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
	rule := "────────────────────────────────────────────────────────────────────────────────"
	for _, tc := range []struct {
		name, engine string
		lines        []string
		y            int
		want         bool
	}{
		{"codex working", "codex", []string{"• Working (13s • esc to interrupt)", "› "}, 1, true},
		{"claude working", "claude", []string{"✻ Thinking… (esc to interrupt)", "❯ "}, 1, true},
		{"control-c hint", "codex", []string{"• Working (ctrl+c to interrupt)", "› "}, 1, true},
		{"claude workflow waiting banner above prompt", "claude", []string{"* Waiting for 1 dynamic workflow to finish", rule, "❯ ", rule, "  ? for shortcuts"}, 2, true},
		{"claude background waiting banner above prompt", "claude", []string{"Waiting for 2 background tasks to finish", rule, "❯ ", rule}, 2, true},
		{"claude running in the background banner", "claude", []string{"1 agent running in the background", rule, "❯ ", rule}, 2, true},
		{"claude bottom workflow progress row", "claude", []string{rule, "❯ ", rule, "○ my-workflow 1/3 · 17m17s"}, 1, true},
		{"claude bottom workflow progress with cursor on footer", "claude", []string{rule, "❯ ", rule, "○ my-workflow 1/3 · 17m17s"}, 3, true},
		{"claude bottom workflow progress with multi-line draft", "claude", []string{rule, "❯ draft line 1", "  draft line 2", rule, "○ my-workflow 1/3 · 17m17s"}, 2, true},
		{"claude completed workflow row below border is not running", "claude", []string{rule, "❯ ", rule, "✓ my-workflow 3/3 · 17m17s"}, 1, false},
		{"claude user draft with waiting banner must be false", "claude", []string{rule, "❯ * Waiting for 1 dynamic workflow to finish", rule, "  ? for shortcuts"}, 1, false},
		{"claude multi-line user draft with workflow lines must be false", "claude", []string{rule, "❯ check this:", "  * Waiting for 1 dynamic workflow to finish", "  ○ my-workflow 1/3 · 17m17s", "  running in the background", rule, "  ? for shortcuts"}, 3, false},
		{"claude dialog overrides workflow banner", "claude", []string{"* Waiting for 1 dynamic workflow to finish", "Do you want to proceed?", "❯ 1. Yes", "  2. No", "Esc to cancel"}, 2, false},
		{"claude permission menu overrides bottom workflow line", "claude", []string{"❯ 1. Yes", "  2. No", "○ my-workflow 1/3 · 17m17s"}, 0, false},
		{"permission overrides hint", "codex", []string{"• Working (esc to interrupt)", "› 1. Yes, proceed", "  2. No", "Esc to cancel"}, 1, false},
		{"question in draft", "codex", []string{"› esc to interrupt"}, 0, false},
		{"earlier turn", "claude", []string{"✻ Thinking… (esc to interrupt)", "❯ earlier prompt", "Done", "❯ "}, 3, false},
		{"earlier workflow banner before previous prompt", "claude", []string{"* Waiting for 1 dynamic workflow to finish", "❯ earlier prompt", "Done", rule, "❯ ", rule}, 4, false},
		{"completed question", "codex", []string{"• Continue?", "Worked for 45m 26s", "› "}, 2, false},
		{"cursor off input", "codex", []string{"• Working (esc to interrupt)", "› "}, 0, false},
		{"unknown cli", "other", []string{"Working (esc to interrupt)", "❯ "}, 1, false},
		// Regression tests: assistant prose above prompt must NOT trigger ComposerRunning.
		{"assistant prose running in the background directly above border", "claude", []string{"● The server is now running in the background on port 8080.", rule, "❯ ", rule}, 2, false},
		{"assistant prose dynamic workflow directly above border", "claude", []string{"● I updated the dynamic workflow runner to handle retries.", rule, "❯ ", rule}, 2, false},
		{"assistant prose waiting for build to finish directly above border", "claude", []string{"We are waiting for the build to finish before deploying.", rule, "❯ ", rule}, 2, false},
		{"assistant bullet prefixed banner text is prose not spinner", "claude", []string{"● Waiting for 1 dynamic workflow to finish", rule, "❯ ", rule}, 2, false},
		{"codex assistant prose running in the background above prompt", "codex", []string{"• The server is now running in the background on port 8080.", "› "}, 1, false},
		{"quoted workflow banner far above live status band", "claude", []string{"* Waiting for 1 dynamic workflow to finish", "Above is the CLI banner format.", "Let me know if you want changes.", rule, "❯ ", rule}, 4, false},
		{"quoted workflow banner separated by two blank rows from top border", "claude", []string{"* Waiting for 1 dynamic workflow to finish", "", "", rule, "❯ ", rule}, 4, false},
		{"spinner glyph with workflow waiting banner and 1 blank gap", "claude", []string{"✳ Waiting for 1 dynamic workflow to finish", "", rule, "❯ ", rule}, 3, true},
		{"spinner glyph with dynamic workflow running", "claude", []string{"◐ 2 dynamic workflows running", rule, "❯ ", rule}, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ComposerRunning(tc.engine, tc.lines, tc.y); got != tc.want {
				t.Fatalf("running = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestComposerWorkflowBanner(t *testing.T) {
	t.Parallel()
	rule := "────────────────────────────────────────────────────────────────────────────────"
	for _, tc := range []struct {
		name, engine string
		lines        []string
		y            int
		want         bool
	}{
		{"anchored waiting for dynamic workflow", "claude", []string{"* Waiting for 1 dynamic workflow to finish", rule, "❯ ", rule}, 2, true},
		{"anchored waiting for background tasks", "claude", []string{"Waiting for 2 background tasks to finish", rule, "❯ ", rule}, 2, true},
		{"anchored running in the background", "claude", []string{"· 2 agents running in the background", rule, "❯ ", rule}, 2, true},
		{"bottom workflow progress row", "claude", []string{rule, "❯ ", rule, "○ my-workflow 1/3 · 17m17s"}, 1, true},
		{"turn interrupt spinner is not a workflow banner", "claude", []string{"✻ Thinking… (esc to interrupt)", rule, "❯ ", rule}, 2, false},
		{"codex turn interrupt spinner is not a workflow banner", "codex", []string{"• Working (13s • esc to interrupt)", "› "}, 1, false},
		{"assistant prose mentioning running in the background", "claude", []string{"● The server is now running in the background on port 8080.", rule, "❯ ", rule}, 2, false},
		{"assistant prose mentioning dynamic workflow", "claude", []string{"● We designed a dynamic workflow engine.", rule, "❯ ", rule}, 2, false},
		{"assistant prose mentioning waiting for build to finish", "claude", []string{"Waiting for the build to finish before tagging.", rule, "❯ ", rule}, 2, false},
		{"quoted banner above 2-row status band", "claude", []string{"* Waiting for 1 dynamic workflow to finish", "line 1", "line 2", rule, "❯ ", rule}, 4, false},
		{"dialog overrides workflow banner", "claude", []string{"* Waiting for 1 dynamic workflow to finish", "Do you want to proceed?", "❯ 1. Yes", "  2. No", "Esc to cancel"}, 2, false},
		{"draft box text is never matched", "claude", []string{rule, "❯ * Waiting for 1 dynamic workflow to finish", rule}, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ComposerWorkflowBanner(tc.engine, tc.lines, tc.y); got != tc.want {
				t.Fatalf("workflow banner = %v, want %v", got, tc.want)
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

func TestComposerInputOpen(t *testing.T) {
	t.Parallel()
	empty, draft, dialog, long := geminiScreen(t, "1-empty"), geminiScreen(t, "2-draft"), geminiScreen(t, "3-dialog"), geminiScreen(t, "6-long-draft")
	replace := func(lines []string, row int, text string) []string {
		out := append([]string(nil), lines...)
		out[row] = text
		return out
	}
	for _, tc := range []struct {
		name  string
		kind  string
		lines []string
		y     int
		want  bool
	}{
		{"empty gemini box", "gemini", empty, 18, true},
		{"gemini box with typed draft", "gemini", draft, 18, true},
		{"gemini box with long paste", "gemini", long, 26, true},
		{"gemini box with 3-line draft", "gemini", geminiScreen(t, "7-multi-0"), 20, true},
		{"gemini box with wrapped draft", "gemini", geminiScreen(t, "7-multi-1"), 25, true},
		{"gemini box with blank lines", "gemini", geminiScreen(t, "9-blank-1"), 26, true},
		{"gemini YOLO prefix", "gemini", replace(empty, 18, " *   existing draft"), 18, true},
		{"gemini dialog", "gemini", dialog, 28, false},
		{"gemini busy/running", "gemini", replace(empty, 14, "⠏ Thinking… (esc to cancel, 3s)"), 18, false},
		{"gemini vim NORMAL", "gemini", replace(empty, 18, " >   Press 'i' for INSERT mode."), 18, false},
		{"gemini shell mode", "gemini", replace(empty, 18, " !   Type your shell command"), 18, false},
		{"cursor below box", "gemini", geminiScreen(t, "7-multi-0"), 22, false},
		{"cursor off empty box", "gemini", empty, 20, false},
		{"cursor above box", "gemini", draft, 10, false},
		{"gemini dialog shown (numbered menu below prompt)", "gemini", []string{"▄▄▄▄▄▄▄▄▄▄▄▄▄▄▄▄", " > old prompt", " ● 1. Allow once", "   2. Deny", "▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀"}, 1, false},
		{"gemini missing top box edge", "gemini", []string{"plain output", " > draft", "▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀"}, 1, false},
		{"gemini prompt at row 0 without top edge", "gemini", []string{" > draft", "▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀"}, 0, false},
		{"gemini missing closing bottom edge", "gemini", []string{"▄▄▄▄▄▄▄▄▄▄▄▄▄▄▄▄", " > draft", "   more text"}, 2, false},
		{"gemini rounded box frame", "gemini", []string{"╭──────────────╮", "│ > draft      │", "╰──────────────╯"}, 1, true},
		{"gemini rule box frame", "gemini", []string{"────────────────", " > draft", "────────────────"}, 1, true},
		{"unknown kind empty", "", draft, 18, false},
		{"non-gemini kind", "claude", draft, 18, false},
	} {
		if got := ComposerInputOpen(tc.kind, tc.lines, tc.y); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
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

func TestComposerInBox(t *testing.T) {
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
		{"claude single-line prompt", "claude", []string{"● PROBE-DONE", "❯ "}, 2, 1, true},
		{"claude single-line draft", "claude", []string{"", "❯ fix the bug"}, 15, 1, true},
		{"codex single-line prompt", "codex", []string{"", "› Ask Codex to do anything", "", "  ? for shortcuts"}, 2, 1, true},
		{"codex single-line draft", "codex", []string{"", "› fix the bug"}, 15, 1, true},
		{"claude wrapped draft with border", "claude", []string{rule, "❯ " + please, "  please please please", rule}, 23, 2, true},
		{"claude multi-line draft with border", "claude", []string{"  ctrl+g to edit in Vim", rule, "❯ first line", "  second line", rule}, 13, 3, true},
		{"claude blank Shift+Enter row with border", "claude", []string{rule, "❯ first line", "  ", rule}, 2, 2, true},
		{"claude blank Shift+Enter after empty prompt with border", "claude", []string{rule, "❯ ", "  ", rule}, 2, 2, true},
		{"claude rounded box Shift+Enter", "claude", []string{"╭──╮", "❯ first line", "  ", "╰──╯"}, 2, 2, true},
		{"claude multi-line draft while running", "claude", []string{"✻ Thinking… (esc to interrupt)", rule, "❯ first line", "  second line", rule}, 13, 3, true},
		{"codex wrapped draft borderless", "codex", []string{"› " + please, "  please please please", ""}, 23, 1, true},
		{"codex multi-line draft with model footer", "codex", []string{"› first line", "  second line", "", "  gpt-5.1-codex-mini default"}, 13, 1, true},
		{"codex blank Shift+Enter row after draft", "codex", []string{"› first line", "  "}, 2, 1, true},
		{"codex blank Shift+Enter row with shortcuts footer", "codex", []string{"› first line", "  ", "", "  ? for shortcuts"}, 2, 1, true},
		// Negative cases
		{"claude empty prompt then working status", "claude", []string{"", "❯ ", "  working…"}, 10, 2, false},
		{"codex empty prompt then working status", "codex", []string{"", "› ", "  working…"}, 10, 2, false},
		{"claude empty prompt then blank borderless", "claude", []string{"", "❯ ", "  "}, 2, 2, false},
		{"cursor on bottom border rule", "claude", []string{rule, "❯ first line", rule, "  ⏵⏵ auto mode on"}, 4, 2, false},
		{"cursor below bottom border rule", "claude", []string{rule, "❯ first line", rule, "  ⏵⏵ auto mode on"}, 10, 3, false},
		{"codex cursor on separator above shortcuts with placeholder", "codex", []string{"› Ask Codex to do anything", "", "  ? for shortcuts"}, 0, 1, false},
		{"codex cursor on shortcuts footer", "codex", []string{"› first line", "", "  ? for shortcuts"}, 4, 2, false},
		{"claude permission dialog", "claude", []string{"Do you want to proceed?", "❯ 1. Yes", "  2. No"}, 4, 1, false},
		{"claude dialog below earlier prompt", "claude", []string{"❯ run command", "Do you want to proceed?", "❯ 1. Yes", "  2. No"}, 4, 0, false},
		{"codex approval dialog", "codex", []string{"› run command", "› 1. Yes, proceed (y)", "Press enter to confirm or esc to cancel"}, 4, 1, false},
		{"cursor before prompt", "claude", []string{"output line", rule, "❯ first line", rule}, 5, 0, false},
		{"unindented assistant output below earlier prompt", "claude", []string{"❯ fix the bug", "● Looking into it…", "  working…"}, 10, 2, false},
		{"claude borderless draft continuation rejected", "claude", []string{"❯ first line", "  second line"}, 13, 1, false},
		{"claude missing top border rejected", "claude", []string{"plain text", "❯ first line", "  second line", rule}, 13, 2, false},
		{"claude short rule is not box border", "claude", []string{"───", "❯ first line", "  second line", "───"}, 13, 2, false},
		{"claude heavy 10-rune rule accepted", "claude", []string{"━━━━━━━━━━", "❯ first line", "  second line", "━━━━━━━━━━"}, 13, 2, true},
		{"claude unindented row inside box borders rejected", "claude", []string{rule, "❯ first line", "not indented", rule}, 10, 2, false},
		{"codex blank separator right above shortcuts with draft rejected", "codex", []string{"› first line", "", "  ? for shortcuts"}, 2, 1, false},
		{"codex blank separator right above model footer with draft rejected", "codex", []string{"› first line", "", "  gpt-5.1-codex-mini default"}, 2, 1, false},
		{"codex working status row below draft rejected", "codex", []string{"› fix the bug", "  working…"}, 10, 1, false},
		{"codex continuation row requires cursor x >= 2", "codex", []string{"› first line", "  second line", ""}, 0, 1, false},
		{"codex continuation row cursor x=1 rejected", "codex", []string{"› first line", "  second line", ""}, 1, 1, false},
		{"codex unindented row below draft rejected", "codex", []string{"› first line", "output line", "", "  ? for shortcuts"}, 5, 1, false},
		{"codex empty placeholder then slash menu before shortcuts rejected", "codex", []string{"› Ask Codex to do anything", "  /model  Choose model", "  ? for shortcuts"}, 4, 1, false},
		{"codex empty placeholder then model footer before shortcuts rejected", "codex", []string{"› Ask Codex to do anything", "  gpt-5.1-codex-mini default", "  ? for shortcuts"}, 4, 1, false},
		{"codex empty placeholder then double blank before shortcuts rejected", "codex", []string{"› Ask Codex to do anything", "", "", "  ? for shortcuts"}, 2, 1, false},
		{"codex empty prompt then double blank before shortcuts rejected", "codex", []string{"› ", "", "", "  ? for shortcuts"}, 2, 1, false},
		{"codex slash draft then slash autocomplete menu rejected", "codex", []string{"› /mod", "  /model  Choose model", "  ? for shortcuts"}, 4, 1, false},
		{"codex draft with intervening slash menu before shortcuts rejected", "codex", []string{"› first line", "  second line", "  /model  Choose model", "  ? for shortcuts"}, 4, 1, false},
		{"codex cursor on model footer row rejected", "codex", []string{"› first line", "  gpt-5.1-codex-mini default", "  ? for shortcuts"}, 4, 1, false},
		{"codex borderless echoed prompt then running output status rejected", "codex", []string{"› run the suite", "  Running tests..."}, 4, 1, false},
		{"codex borderless echoed prompt then bullet tool output rejected", "codex", []string{"› run the suite", "  • Ran go test"}, 4, 1, false},
		{"cursor too far below prompt", "codex", []string{"› a", "  b", "  c", "  d", "  e", "  f", "  g", "  h", "  i", "  j", "  k", "  l"}, 2, 11, false},
		{"unknown engine", "gemini", []string{"> draft", "  line 2"}, 8, 1, false},
	} {
		if got := ComposerInBox(tc.engine, tc.lines, tc.x, tc.y); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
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

// FT118-02: Codex built-in and single-line custom slash commands skip `codex queue`,
// while filesystem paths and multi-line text remain ordinary prompts.
func TestCodexSlashCommand(t *testing.T) {
	for text, want := range map[string]bool{
		"/compact": true, " /compact\n": true, "/model gpt-5.1": true, "/new": true,
		"/compacts": true, "/my-skill arg": true, "/plugin:cmd_1 foo": true,
		"/tmp/x.log 看一下": false, "/tmp/a.png": false, "/usr/local/bin/go": false,
		"/./foo": false, "/../bar": false, "/foo\nbar": false,
		"compact": false, "请 /compact": false, "/": false,
	} {
		if got := CodexSlashCommand(text); got != want {
			t.Errorf("%q: %v, want %v", text, got, want)
		}
	}
}

func TestIsSlashCommandText(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"/compact", true},
		{" /compact\n", true},
		{"/foo bar", true},
		{"/foo\tbar baz", true},
		{"/plugin:skill-name_2 /tmp/a.png", true},
		{"/tmp/a.png", false},
		{"/usr/local/bin/go", false},
		{"/Users/a/b", false},
		{"/etc/hosts", false},
		{"/./foo", false},
		{"/../bar", false},
		{"//comment", false},
		{"/", false},
		{"/123", false},
		{"/compact\nsecond line", false},
		{"/foo\rbar", false},
		{"compact", false},
		{"请 /compact", false},
		{"", false},
		{"   ", false},
	} {
		if got := IsSlashCommandText(tc.text); got != tc.want {
			t.Errorf("IsSlashCommandText(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}
	if SlashCommandOf("codex", "/compacts") != nil {
		t.Fatal("SlashCommandOf must remain restricted to built-in command table")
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
		{"claude", `{"type":"user","isSidechain":true,"message":{"role":"user","content":"sidechain prompt"}}`, false},
		{"claude", `{"type":"user","isVisibleInTranscriptOnly":true,"message":{"role":"user","content":"transcript only"}}`, false},
		{"claude", `{"type":"user","queueTranscriptOnly":true,"message":{"role":"user","content":"queue transcript only"}}`, false},
		{"claude", `{"type":"user","promptSource":"system","message":{"role":"user","content":"system prompt"}}`, false},
		{"claude", `{"type":"user","turnOrigin":"scheduled","message":{"role":"user","content":"scheduled wakeup"}}`, false},
		{"claude", `{"type":"user","turnOrigin":"task_notification","message":{"role":"user","content":"task done"}}`, false},
		{"claude", `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"<system-reminder>injected</system-reminder>"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]}}`, false},
		{"claude", `{"type":"user","message":{"role":"user","content":"<div>hello</div>"}}`, true},
		{"claude", `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"<system-reminder>hook</system-reminder>"},{"type":"text","text":"real prompt"}]}}`, true},
		{"claude", `{"type":"attachment","attachment":{"type":"queued_command","isMeta":true,"prompt":"synthetic meta","commandMode":"prompt","origin":{"kind":"human"}}}`, false},
		{"codex", `{"timestamp":"t","ordinal":23,"type":"event_msg","payload":{"type":"item_completed","thread_id":"a","turn_id":"b","item":{"type":"UserMessage","id":"c","client_id":"d","content":[{"type":"text","text":"改过再发","text_elements":[]}]}}}`, true},
		{"codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"<div>fix navbar</div>"}]}}}`, true},
		{"codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"<system-reminder>hook</system-reminder>"},{"type":"text","text":"real codex prompt"}]}}}`, true},
		{"codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"<send_user_message_question_reply>\n[{\"answer\":\"blue\",\"question\":\"Pick a color\",\"questionItemId\":\"[\\\"request_user_input_async\\\",\\\"call_Pl2vX34GaspJDgvgXnPvOGfu\\\",0]\"}]\n</send_user_message_question_reply>","text_elements":[]}]}}}`, false},
		{"codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"# AGENTS.md instructions for /work\n<INSTRUCTIONS>rules</INSTRUCTIONS>"}]}}}`, false},
		{"codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"<environment_context>x</environment_context>"},{"type":"image"}]}}}`, false},
		{"codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"<pasted_content id=\"1\"><system-reminder>user log</system-reminder></pasted_content id=\"1\">"}]}}}`, true},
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

	// Real lines 10-11 of testdata/codex-async-ask.jsonl must never count as a
	// manual edit, while a real follow-up UserMessage still does.
	data, err := os.ReadFile("testdata/codex-async-ask.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(data), "\n")
	replyLines := lines[9] + lines[10]
	path := filepath.Join(t.TempDir(), "real-async.jsonl")
	if err := os.WriteFile(path, []byte(replyLines), 0600); err != nil {
		t.Fatal(err)
	}
	if seen, edited, next, err := SawPromptOrAny("codex", path, 0, "pasted draft"); err != nil || seen || edited || next != int64(len(replyLines)) {
		t.Fatalf("real lines 10-11: seen=%v edited=%v next=%d err=%v", seen, edited, next, err)
	}
	manual := `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"edited draft"}]}}}` + "\n"
	if err := os.WriteFile(path, []byte(replyLines+manual), 0600); err != nil {
		t.Fatal(err)
	}
	if seen, edited, _, err := SawPromptOrAny("codex", path, int64(len(replyLines)), "pasted draft"); err != nil || !seen || !edited {
		t.Fatalf("manual edit after real lines 10-11: seen=%v edited=%v err=%v", seen, edited, err)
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

func TestComposerFoldASCIIAndEdgeCases(t *testing.T) {
	t.Parallel()
	// ASCII folding must not corrupt punctuation like '%' (0x25 | 0x20 == 0x25,
	// while 0x05 | 0x20 == 0x25; explicit 'A'..'Z' range check rejects 0x05).
	if containsFoldASCII("\x05 left", "% left") {
		t.Fatal("containsFoldASCII matched control byte against '%'")
	}
	if !containsFoldASCII("92% LEFT", "% left") || !containsFoldASCII("ESC to INTERRUPT", "esc to interrupt") {
		t.Fatal("containsFoldASCII failed case-insensitive ASCII match")
	}
	if !hasPrefixFoldASCII("WORKING…", "working…") || hasPrefixFoldASCII("work", "working…") {
		t.Fatal("hasPrefixFoldASCII mismatch")
	}
	// ComposerIdle must NOT return early on lines[y+1:] rule before checking
	// busy text below the rule or a later prompt row.
	rule := strings.Repeat("─", 40)
	if ComposerIdle("claude", []string{"done", rule, "❯ ", rule, "esc to interrupt"}, 2, 2) {
		t.Fatal("ComposerIdle missed busy text below closing rule")
	}
	if ComposerIdle("claude", []string{"done", rule, "❯ ", rule, "❯ later"}, 2, 2) {
		t.Fatal("ComposerIdle missed later prompt row below closing rule")
	}
	if ComposerIdle("gemini", []string{" > Type your message or @path/to/file"}, 3, -1) ||
		ComposerIdle("gemini", []string{" > Type your message or @path/to/file"}, 3, 5) {
		t.Fatal("ComposerIdle(gemini) accepted out-of-bounds y")
	}
	// ComposerAtPrompt preserves default "❯" for engines other than "codex".
	if !ComposerAtPrompt("other", []string{"❯ hello"}, 0) {
		t.Fatal("ComposerAtPrompt(other) did not preserve default ❯ marker")
	}
}

func TestComposerZeroAllocsOnLargeCJKScreen(t *testing.T) {
	rule := strings.Repeat("─", 80)
	lines := make([]string, 140)
	for i := range 134 {
		if i%3 == 0 {
			lines[i] = "│ 编译与测试进展正常：已完成核心路径优化并验证并发安全 0 error(s) │"
		} else {
			lines[i] = "  ● Checked internal/agent/providers/composer.go (80x140 box-drawing 文本)"
		}
	}
	lines[134] = "  ◐ medium · /effort"
	lines[135] = rule
	lines[136] = "❯ "
	lines[137] = rule
	lines[138] = "  ⏵⏵ auto mode on · ? for shortcuts"
	lines[139] = ""

	draftLines := append([]string(nil), lines...)
	draftLines[135] = rule
	draftLines[136] = "❯ 第一行草稿"
	draftLines[137] = "  第二行继续输入"
	draftLines[138] = rule
	draftLines[139] = "  ? for shortcuts"

	codexLines := append([]string(nil), lines...)
	codexLines[135] = rule
	codexLines[136] = "› 第一行草稿"
	codexLines[137] = "  第二行继续输入"
	codexLines[138] = rule
	codexLines[139] = "  ? for shortcuts"

	borderlessCodexLines := append([]string(nil), lines...)
	borderlessCodexLines[135] = ""
	borderlessCodexLines[136] = "› 请检查这句提示："
	borderlessCodexLines[137] = "  Do you want to proceed?"
	borderlessCodexLines[138] = ""
	borderlessCodexLines[139] = "  ? for shortcuts"

	checks := []struct {
		name string
		fn   func()
	}{
		{"ComposerIdle(claude)", func() {
			if !ComposerIdle("claude", lines, 2, 136) {
				t.Fatal("expected idle")
			}
		}},
		{"ComposerAtPrompt(claude)", func() {
			if !ComposerAtPrompt("claude", lines, 136) {
				t.Fatal("expected at prompt")
			}
		}},
		{"ComposerInBox(codex)", func() {
			if !ComposerInBox("codex", codexLines, 10, 137) {
				t.Fatal("expected in box")
			}
		}},
		{"ComposerInBox(claude)", func() {
			if !ComposerInBox("claude", draftLines, 10, 137) {
				t.Fatal("expected in box")
			}
		}},
		{"ClaudeInputBoxOpen", func() {
			if !ClaudeInputBoxOpen(draftLines) {
				t.Fatal("expected open input box")
			}
		}},
		{"ClaudeInputBoxEmpty", func() {
			if !ClaudeInputBoxEmpty(lines) {
				t.Fatal("expected empty input box")
			}
		}},
		{"CodexInputBoxOpen", func() {
			if !CodexInputBoxOpen(codexLines) {
				t.Fatal("expected open codex input box")
			}
		}},
		{"boxedDraftEnd", func() {
			if end := boxedDraftEnd("claude", draftLines, 136); end != 138 {
				t.Fatalf("boxedDraftEnd = %d, want 138", end)
			}
		}},
		{"isIndentedBoxRow", func() {
			if !isIndentedBoxRow(draftLines[137]) {
				t.Fatal("expected indented row")
			}
		}},
		{"claudeInputBoxBounds", func() {
			if p, e, ok := claudeInputBoxBounds(draftLines); !ok || p != 136 || e != 138 {
				t.Fatalf("bounds = %d,%d,%v", p, e, ok)
			}
		}},
		{"ComposerDraft(claude)", func() {
			if !ComposerDraft("claude", draftLines, 10, 137) {
				t.Fatal("expected draft")
			}
		}},
		{"DialogShown(claude)", func() {
			if DialogShown("claude", lines) {
				t.Fatal("expected no dialog")
			}
		}},
		{"DialogShown(codex borderless draft)", func() {
			if DialogShown("codex", borderlessCodexLines) {
				t.Fatal("expected no dialog on borderless codex draft")
			}
		}},
		{"CodexInputBoxOpen(borderless draft)", func() {
			if !CodexInputBoxOpen(borderlessCodexLines) {
				t.Fatal("expected open borderless codex input box")
			}
		}},
		{"ComposerRunning(codex)", func() {
			if ComposerRunning("codex", codexLines, 137) {
				t.Fatal("expected not running")
			}
		}},
		{"ComposerWorkflowBanner(codex)", func() {
			if ComposerWorkflowBanner("codex", codexLines, 137) {
				t.Fatal("expected no workflow banner")
			}
		}},
		{"ComposerBlocked(gemini)", func() {
			if ComposerBlocked("gemini", lines) {
				t.Fatal("expected not blocked")
			}
		}},
	}
	for _, tc := range checks {
		if allocs := testing.AllocsPerRun(50, tc.fn); allocs != 0 {
			t.Errorf("%s on 80x140 CJK screen: allocs = %v, want 0", tc.name, allocs)
		}
	}
}

func TestComposerClaudeInputBoxOpenAndIndentedRows(t *testing.T) {
	t.Parallel()
	rule := "────────────────────────────────────────────────────────────────────────────────"
	dashed := strings.Repeat("╌", 80)

	deepDraft := []string{rule, "❯ line 1"}
	for i := 2; i <= 16; i++ {
		deepDraft = append(deepDraft, fmt.Sprintf("  line %d", i))
	}
	deepDraft = append(deepDraft, rule, "  ⏵⏵ auto mode on")

	tooDeepDraft := []string{rule, "❯ line 1"}
	for i := 2; i <= 33; i++ {
		tooDeepDraft = append(tooDeepDraft, fmt.Sprintf("  line %d", i))
	}
	tooDeepDraft = append(tooDeepDraft, rule)

	for _, tc := range []struct {
		name  string
		lines []string
		want  bool
	}{
		{"empty boxed prompt with footer", []string{rule, "❯ ", rule, "  ⏵⏵ auto mode on"}, true},
		{"NBSP and box-drawing continuation rows", []string{rule, "❯ first line", "  wrapped nbsp", "│ bordered row", "┃ heavy row", rule, "  footer"}, true},
		{"over 10 wrapped rows", deepDraft, true},
		{"rounded box borders", []string{"╭────────────────────╮", "❯ draft", "  more", "╰────────────────────╯", "  status"}, true},
		{"six non-blank footer rows allowed", []string{rule, "❯ draft", rule, "f1", "f2", "f3", "f4", "f5", "f6"}, true},
		{"more than six statusLine/workflow footer rows allowed", []string{rule, "❯ draft", rule, "  ⏸ manual mode on · esc to interrupt", "  statusLine 1", "  statusLine 2", "  statusLine 3", "  statusLine 4", "  statusLine 5", "  ○ wf 1/3 · 2m10s"}, true},
		{"draft quoting esc to interrupt or do you want to inside box allowed", []string{rule, "❯ quote:", "  Do you want to proceed?", "  esc to interrupt", rule, "  status"}, true},
		{"empty lines", nil, false},
		{"dialog shown", []string{rule, "❯ 1. Yes", "  2. No", "Enter to confirm or Esc to cancel", rule}, false},
		{"permission prompt shown", []string{rule, "Do you want to proceed?", "❯ 1. Yes", "  2. No", rule}, false},
		{"dashed dialog border rejected", []string{dashed, "❯ draft", "  more", dashed}, false},
		{"unindented non-draft row inside box rejected", []string{rule, "❯ first line", "not indented", rule}, false},
		{"prompt scrolled above transcript output rejected", []string{rule, "❯ old", rule, "● Done.", "  next"}, false},
		{"prompt above claude tool transcript bullet rejected", []string{rule, "❯ old", rule, "  ⏺ Read(file.go)", "  ⎿  42 lines"}, false},
		{"prompt above nested border rejected", []string{rule, "❯ old", rule, "  footer", rule}, false},
		{"prompt above dashed border rejected", []string{rule, "❯ old", rule, dashed}, false},
		{"prompt above modal overlay hint rejected", []string{rule, "❯ old", rule, "  Enter to select · Esc to close"}, false},
		{"prompt above vim normal mode rejected", []string{rule, "❯ old", rule, "  -- NORMAL --"}, false},
		{"no borders rejected", []string{"❯ draft", "  more"}, false},
		{"missing closing border rejected", []string{rule, "❯ draft", "  more"}, false},
		{"box deeper than 30 rows rejected", tooDeepDraft, false},
	} {
		if got := ClaudeInputBoxOpen(tc.lines); got != tc.want {
			t.Errorf("ClaudeInputBoxOpen(%s): got %v, want %v", tc.name, got, tc.want)
		}
	}

	// ClaudeInputBoxEmpty accepts only an empty single-row closed box.
	for _, tc := range []struct {
		name  string
		lines []string
		want  bool
	}{
		{"empty space prompt", []string{rule, "❯ ", rule, "  status"}, true},
		{"empty nbsp prompt", []string{rule, "❯ ", rule, "  status"}, true},
		{"single-line draft rejected", []string{rule, "❯ hello", rule, "  status"}, false},
		{"multi-line blank Shift+Enter draft rejected", []string{rule, "❯ ", "  ", rule, "  status"}, false},
		{"dialog rejected", []string{rule, "❯ 1. Yes", "  2. No", "Esc to cancel", rule}, false},
	} {
		if got := ClaudeInputBoxEmpty(tc.lines); got != tc.want {
			t.Errorf("ClaudeInputBoxEmpty(%s): got %v, want %v", tc.name, got, tc.want)
		}
	}

	// DialogShown skips dialog phrases quoted inside a proven closed box,
	// while still detecting unboxed dialogs and dialogs below a closed box.
	if DialogShown("claude", []string{rule, "❯ please check:", "  Do you want to proceed?", "  Enter to confirm or Esc to cancel", rule, "  status"}) {
		t.Fatal("DialogShown(claude) false-triggered on closed boxed draft quoting dialog text")
	}
	if !DialogShown("claude", []string{rule, "❯ please check", rule, "Do you want to proceed?"}) {
		t.Fatal("DialogShown(claude) missed dialog below closed box")
	}
	if DialogShown("codex", []string{rule, "› check this:", "  Do you want to proceed?", rule, "  ? for shortcuts"}) {
		t.Fatal("DialogShown(codex) false-triggered on closed boxed draft quoting dialog text")
	}
	// Borderless Codex multi-line/wrapped drafts with positive footer closure
	// must not false-trigger DialogShown, while unclosed/unindented/menu/status
	// rows or dialogs below the footer still trigger DialogShown == true.
	for _, tc := range []struct {
		name  string
		lines []string
		want  bool
	}{
		{"borderless draft quoting do you want to with shortcuts footer", []string{"› check this:", "  Do you want to proceed?", "", "  ? for shortcuts"}, false},
		{"borderless wrapped draft quoting enter/esc with model footer", []string{"› review this message:", "  Press enter to confirm or esc to cancel", "  gpt-5.4 high · 95% left · ~/repo"}, false},
		{"borderless draft without closing footer still triggers", []string{"› check this:", "  Do you want to proceed?"}, true},
		{"borderless unindented text before footer still triggers", []string{"› run command", "Do you want to proceed?", "  ? for shortcuts"}, true},
		{"borderless indented menu choice before footer still triggers", []string{"› run command", "  Do you want to proceed?", "  › 1. Yes, proceed (y)", "    2. No", "  ? for shortcuts"}, true},
		{"borderless slash menu row before footer still triggers", []string{"› /model", "  /model  Choose model", "  Do you want to proceed?", "  ? for shortcuts"}, true},
		{"borderless composer status row before footer still triggers", []string{"› run command", "  • Ran go test", "  Do you want to proceed?", "  ? for shortcuts"}, true},
		{"borderless placeholder with dialog before footer still triggers", []string{"› Ask Codex to do anything", "  Do you want to proceed?", "  ? for shortcuts"}, true},
		{"dialog below borderless footer still triggers", []string{"› draft", "  line 2", "  ? for shortcuts", "Do you want to proceed?"}, true},
		{"dialog hint sharing footer row still triggers", []string{"› draft", "  line 2", "  Esc to cancel · ? for shortcuts"}, true},
	} {
		if got := DialogShown("codex", tc.lines); got != tc.want {
			t.Errorf("DialogShown(codex, %s): got %v, want %v", tc.name, got, tc.want)
		}
	}
	if !CodexInputBoxOpen([]string{"› review:", "  Do you want to proceed?", "", "  ? for shortcuts"}) {
		t.Fatal("CodexInputBoxOpen rejected borderless draft quoting dialog phrase")
	}
	if !ComposerInBox("codex", []string{"› review:", "  Do you want to proceed?", "", "  ? for shortcuts"}, 10, 1) {
		t.Fatal("ComposerInBox(codex) rejected borderless draft quoting dialog phrase")
	}

	// CodexInputBoxOpen supports both boxed and borderless Codex composers while
	// rejecting running status, slash menus, and echoed tool output.
	for _, tc := range []struct {
		name  string
		lines []string
		want  bool
	}{
		{"boxed draft", []string{rule, "› line 1", "  line 2", rule, "  ? for shortcuts"}, true},
		{"borderless empty with shortcuts", []string{"", "› Ask Codex to do anything", "", "  ? for shortcuts"}, true},
		{"borderless multi-paragraph with model footer", []string{"› para 1", "", "  para 2", "", "  gpt-5.1-codex-mini default · 92% left"}, true},
		{"borderless with interrupt footer below", []string{"› draft", "  ? for shortcuts", "  esc to interrupt"}, true},
		{"working status rejected", []string{"", "› ", "  working…"}, false},
		{"slash menu inside rejected", []string{"› /mod", "  /model  Choose model", "  ? for shortcuts"}, false},
		{"slash menu below footer rejected", []string{"› /mod", "  ? for shortcuts", "  /model  Choose model"}, false},
		{"echoed bullet output below footer rejected", []string{"› run", "  ? for shortcuts", "  • Ran go test"}, false},
		{"non-footer status below footer rejected", []string{"› run", "  ? for shortcuts", "  working…"}, false},
		{"modal hint below footer rejected", []string{"› run", "  ? for shortcuts", "  Tab/Arrow keys to navigate"}, false},
		{"dialog rejected", []string{"› run", "› 1. Yes", "Press enter to confirm or esc to cancel"}, false},
	} {
		if got := CodexInputBoxOpen(tc.lines); got != tc.want {
			t.Errorf("CodexInputBoxOpen(%s): got %v, want %v", tc.name, got, tc.want)
		}
	}

	// ComposerInBox accepts NBSP / │ / ┃ continuation rows, >10 wrapped rows,
	// and quoted dialog/interrupt text inside closed boxes for claude, as well
	// as boxed codex drafts and multi-paragraph codex pastes above model footers.
	if !ComposerInBox("claude", []string{rule, "❯ first", "  second", "│ third", rule}, 6, 3) {
		t.Fatal("ComposerInBox(claude) rejected NBSP / │ continuation rows")
	}
	if !ComposerInBox("claude", []string{rule, "❯ quote", "  esc to interrupt", "  do you want to", rule}, 6, 2) {
		t.Fatal("ComposerInBox(claude) rejected draft quoting busy/dialog text inside box")
	}
	if !ComposerInBox("claude", deepDraft, 6, 15) {
		t.Fatal("ComposerInBox(claude) rejected 15-row wrapped draft")
	}
	if !ComposerInBox("codex", []string{"› first", "  second", "", "  ? for shortcuts"}, 6, 1) {
		t.Fatal("ComposerInBox(codex) rejected NBSP continuation row")
	}
	if !ComposerInBox("codex", []string{rule, "› para 1", "", "  esc to interrupt", rule}, 6, 3) {
		t.Fatal("ComposerInBox(codex) rejected boxed draft")
	}
	if !ComposerInBox("codex", []string{"› para 1", "", "  para 2", "", "  gpt-5.1-codex-mini default"}, 6, 2) {
		t.Fatal("ComposerInBox(codex) rejected multi-paragraph draft with interior blank line above model footer")
	}
}

func TestComposerBusy(t *testing.T) {
	t.Parallel()
	rule := "────────────────────────────────────────────────────────────────────────────────"
	for _, tc := range []struct {
		name   string
		engine string
		lines  []string
		want   bool
	}{
		{
			name:   "claude active turn with >=2 non-blank rows above input box",
			engine: "claude",
			lines: []string{
				"✻ Thinking… (12s · esc to interrupt)",
				"  ⎿  Running go test ./...",
				"◐ medium · /effort",
				rule,
				"❯ ",
				rule,
				"status",
			},
			want: true,
		},
		{
			name:   "claude active turn with >=2 blank rows above input box",
			engine: "claude",
			lines: []string{
				"✻ Working… (ctrl+c to interrupt)",
				"",
				"",
				rule,
				"❯ ",
				rule,
			},
			want: true,
		},
		{
			name:   "claude active turn with bordered block between spinner and input box",
			engine: "claude",
			lines: []string{
				"✻ Working… (12s · esc to interrupt)",
				"╭────────────────────╮",
				"│ tool output        │",
				"╰────────────────────╯",
				rule,
				"❯ ",
				rule,
			},
			want: true,
		},
		{
			name:   "claude dialog footer above prompt",
			engine: "claude",
			lines: []string{
				"Enter to confirm · Esc to cancel",
				"",
				"",
				rule,
				"❯ ",
				rule,
			},
			want: true,
		},
		{
			name:   "codex active turn with >=2 non-blank rows above borderless prompt",
			engine: "codex",
			lines: []string{
				"• Working (13s • esc to interrupt)",
				"  Ran go test ./...",
				"  queued tool output",
				"› Ask Codex to do anything",
				"",
				"  ? for shortcuts",
			},
			want: true,
		},
		{
			name:   "codex active turn with >=2 blank rows above borderless prompt",
			engine: "codex",
			lines: []string{
				"• Working (13s • esc to interrupt)",
				"",
				"",
				"› Ask Codex to do anything",
				"",
				"  ? for shortcuts",
			},
			want: true,
		},
		{
			name:   "codex borderless workflow banner in footer below shortcuts",
			engine: "codex",
			lines: []string{
				"",
				"› Ask Codex to do anything",
				"",
				"  ? for shortcuts",
				"  1 agent running in the background",
			},
			want: true,
		},
		{
			name:   "codex borderless workflow progress row in footer below shortcuts",
			engine: "codex",
			lines: []string{
				"",
				"› Ask Codex to do anything",
				"",
				"  ? for shortcuts",
				"  ○ my-workflow 1/3 · 17m17s",
			},
			want: true,
		},
		{
			name:   "codex borderless interrupt footer without shortcuts row",
			engine: "codex",
			lines: []string{
				"",
				"› Ask Codex to do anything",
				"",
				"  esc to interrupt",
			},
			want: true,
		},
		{
			name:   "earlier turn interrupt above previous prompt is ignored",
			engine: "claude",
			lines: []string{
				"✻ Thinking… (esc to interrupt)",
				"❯ earlier prompt",
				"● Done.",
				rule,
				"❯ ",
				rule,
			},
			want: false,
		},
		{
			name:   "boxed user draft containing interrupt or workflow text is ignored",
			engine: "claude",
			lines: []string{
				rule,
				"❯ check:",
				"  esc to interrupt",
				"  ○ my-workflow 1/3 · 17m17s",
				rule,
				"  status",
			},
			want: false,
		},
		{
			name:   "idle claude screen with assistant prose asking do you want to",
			engine: "claude",
			lines: []string{
				"● Fixed it. Do you want to run the remaining checks?",
				rule,
				"❯ ",
				rule,
				"  status",
			},
			want: false,
		},
		{
			name:   "idle borderless codex screen with shortcuts and model footer",
			engine: "codex",
			lines: []string{
				"• Done.",
				"› Ask Codex to do anything",
				"",
				"  ? for shortcuts",
				"  gpt-5.4 high · 90% left",
			},
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ComposerBusy(tc.engine, tc.lines); got != tc.want {
				t.Fatalf("ComposerBusy(%s, %s) = %v, want %v", tc.engine, tc.name, got, tc.want)
			}
		})
	}
}

func TestComposerLabeledTopBorder(t *testing.T) {
	t.Parallel()
	const ultracodeTop = "───────────────────────────────────────────────────────────────────────────────ultracode─"
	const plainRule = "────────────────────────────────────────────────────────────────────────────────"

	if !isTopBoxBorder(ultracodeTop) {
		t.Fatalf("isTopBoxBorder rejected Claude ultracode top border %q", ultracodeTop)
	}
	if isBoxBorder(ultracodeTop) {
		t.Fatalf("isBoxBorder must remain strict and reject labeled top border %q", ultracodeTop)
	}
	for _, tc := range []struct {
		name string
		line string
		want bool
	}{
		{"real ultracode border", ultracodeTop, true},
		{"heavy rule with hyphenated label", "━━━━━━━━━━fast-mode──", true},
		{"fewer than 10 leading dashes", "─────────ultracode─", false},
		{"missing trailing dash", "───────────────────────────────────────────────────────────────────────────────ultracode", false},
		{"label with space", "───────────────────────────────────────────────────────ultra code─", false},
		{"centered section divider", "────────────────────ultracode────────────────────", false},
		{"multiple rule segments", "────────────────────foo───bar─", false},
	} {
		if got := isTopBoxBorder(tc.line); got != tc.want {
			t.Errorf("isTopBoxBorder(%s %q) = %v, want %v", tc.name, tc.line, got, tc.want)
		}
	}

	emptyBox := []string{"● Done.", ultracodeTop, "❯ ", plainRule, "  ⏵⏵ auto mode on"}
	if !ClaudeInputBoxOpen(emptyBox) {
		t.Fatal("ClaudeInputBoxOpen rejected empty box with ultracode top border")
	}
	if !ClaudeInputBoxEmpty(emptyBox) {
		t.Fatal("ClaudeInputBoxEmpty rejected empty box with ultracode top border")
	}

	draftBox := []string{"● Done.", ultracodeTop, "❯ first line", "  second line", plainRule, "  status"}
	if !ClaudeInputBoxOpen(draftBox) {
		t.Fatal("ClaudeInputBoxOpen rejected draft box with ultracode top border")
	}
	if !ComposerInBox("claude", draftBox, 4, 3) {
		t.Fatal("ComposerInBox rejected continuation row inside ultracode-bordered box")
	}
	if got := PastedInBox("claude", draftBox, "first line\nsecond line", ""); got != PasteExact {
		t.Fatalf("PastedInBox with ultracode top border = %v, want PasteExact", got)
	}

	// A labeled top border below the prompt must NOT act as a closing border.
	unclosed := []string{ultracodeTop, "❯ draft", ultracodeTop}
	if ClaudeInputBoxOpen(unclosed) {
		t.Fatal("ClaudeInputBoxOpen accepted labeled top border as closing bottom border")
	}
}

func TestSuggestionBoxIdleWithoutDimAndAcceptHint(t *testing.T) {
	t.Parallel()
	rule := strings.Repeat("─", 60)

	idleCases := []struct {
		name   string
		engine string
		lines  []string
		x, y   int
		want   bool
	}{
		{
			name:   "claude_cursor_right_after_prompt_with_ghost_text",
			engine: "claude",
			lines:  []string{"● Done.", rule, "❯ Run the unit tests", rule, "  status"},
			x:      2, y: 2,
			want:   true,
		},
		{
			name:   "claude_side_bordered_cursor_right_after_prompt",
			engine: "claude",
			lines:  []string{"╭" + strings.Repeat("─", 30) + "╮", "│ ❯ Run tests                  │", "╰" + strings.Repeat("─", 30) + "╯"},
			x:      4, y: 1,
			want:   true,
		},
		{
			name:   "claude_real_draft_cursor_after_text_rejected",
			engine: "claude",
			lines:  []string{"● Done.", rule, "❯ Run the unit tests", rule, "  status"},
			x:      20, y: 2,
			want:   false,
		},
		{
			name:   "claude_ink_parked_cursor_on_footer_single_row",
			engine: "claude",
			lines:  []string{"● Done.", rule, "❯ Run the unit tests", rule, "  status"},
			x:      8, y: 4,
			want:   true,
		},
		{
			name:   "claude_ink_parked_cursor_at_origin_single_row",
			engine: "claude",
			lines:  []string{"● Done.", rule, "❯ Run the unit tests", rule, "  status"},
			x:      0, y: 0,
			want:   true,
		},
		{
			name:   "claude_ink_parked_cursor_on_footer_two_rows",
			engine: "claude",
			lines:  []string{"● Done.", rule, "❯ Run unit tests in", "  internal/server", rule, "  status"},
			x:      8, y: 5,
			want:   true,
		},
		{
			name:   "claude_ink_parked_cursor_at_origin_two_rows",
			engine: "claude",
			lines:  []string{"● Done.", rule, "❯ Run unit tests in", "  internal/server", rule, "  status"},
			x:      0, y: 0,
			want:   true,
		},
		{
			name:   "claude_two_row_draft_cursor_inside_box_rejected",
			engine: "claude",
			lines:  []string{"● Done.", rule, "❯ line 1", "  line 2", rule, "  status"},
			x:      8, y: 3,
			want:   false,
		},
		{
			name:   "claude_three_row_draft_cursor_parked_on_footer_rejected",
			engine: "claude",
			lines:  []string{"● Done.", rule, "❯ line 1", "  line 2", "  line 3", rule, "  status"},
			x:      8, y: 6,
			want:   false,
		},
		{
			name:   "claude_three_row_draft_cursor_at_origin_rejected",
			engine: "claude",
			lines:  []string{"● Done.", rule, "❯ line 1", "  line 2", "  line 3", rule, "  status"},
			x:      0, y: 0,
			want:   false,
		},
		{
			name:   "claude_tab_to_accept_hint_cursor_parked_elsewhere",
			engine: "claude",
			lines:  []string{"● Done.", rule, "❯ 推送并合并 PR            tab to accept", rule, "  status"},
			x:      8, y: 4,
			want:   true,
		},
		{
			name:   "claude_tab_to_accept_enter_symbol_hint",
			engine: "claude",
			lines:  []string{"● Done.", rule, "❯ Run go test ./...      tab to accept · ↵ send", rule, "  status"},
			x:      0, y: 0,
			want:   true,
		},
		{
			name:   "claude_tab_to_accept_return_symbol_hint",
			engine: "claude",
			lines:  []string{"● Done.", rule, "❯ Run go test ./...      tab to accept · ⏎ send", rule, "  status"},
			x:      0, y: 0,
			want:   true,
		},
		{
			name:   "claude_wrapped_tab_to_accept_hint",
			engine: "claude",
			lines:  []string{"● Done.", rule, "❯ Run tests in", "  internal/server      tab to accept · ↵ send", rule, "  status"},
			x:      0, y: 0,
			want:   true,
		},
		{
			name:   "claude_user_prose_ending_with_single_space_tab_to_accept_rejected",
			engine: "claude",
			lines:  []string{"● Done.", rule, "❯ explain how to use tab to accept", rule, "  status"},
			x:      34, y: 2,
			want:   false,
		},
		{
			name:   "claude_busy_screen_rejected",
			engine: "claude",
			lines:  []string{"✻ Thinking… (esc to interrupt)", rule, "❯ Run tests      tab to accept", rule},
			x:      2, y: 2,
			want:   false,
		},
		{
			name:   "claude_dialog_screen_rejected",
			engine: "claude",
			lines:  []string{"Do you want to proceed?", "❯ 1. Yes", "  2. No", "Esc to cancel"},
			x:      2, y: 1,
			want:   false,
		},
		{
			name:   "codex_borderless_newer_footer_cursor_at_prompt_start",
			engine: "codex",
			lines:  []string{"• Done.", "› Explain this codebase", "", "  GPT-6.2-Sol max · 475K window · Context 51% used · 718K used · Standard ·"},
			x:      2, y: 1,
			want:   true,
		},
		{
			name:   "codex_borderless_newer_footer_real_draft_cursor_past_start_rejected",
			engine: "codex",
			lines:  []string{"• Done.", "› fix the bug", "", "  GPT-6.2-Sol max · 475K window · Context 51% used · 718K used · Standard ·"},
			x:      13, y: 1,
			want:   false,
		},
		{
			name:   "codex_borderless_multiline_draft_rejected_even_with_cursor_at_start",
			engine: "codex",
			lines:  []string{"• Done.", "› line 1", "  line 2", "", "  GPT-6.2-Sol max · 475K window · Context 51% used · 718K used · Standard ·"},
			x:      2, y: 1,
			want:   false,
		},
		{
			name:   "codex_borderless_parked_cursor_on_footer_single_row",
			engine: "codex",
			lines:  []string{"• Done.", "› Explain this codebase", "", "  GPT-6.2-Sol max · 475K window · Context 51% used · 718K used · Standard ·"},
			x:      0, y: 3,
			want:   true,
		},
		{
			name:   "codex_borderless_parked_cursor_at_origin_two_rows",
			engine: "codex",
			lines:  []string{"• Done.", "› Explain this codebase", "  in more detail", "", "  GPT-6.2-Sol max · 475K window · Context 51% used · 718K used · Standard ·"},
			x:      0, y: 0,
			want:   true,
		},
		{
			name:   "codex_borderless_three_row_draft_parked_cursor_rejected",
			engine: "codex",
			lines:  []string{"• Done.", "› line 1", "  line 2", "  line 3", "", "  GPT-6.2-Sol max · 475K window · Context 51% used · 718K used · Standard ·"},
			x:      0, y: 5,
			want:   false,
		},
		{
			name:   "unsupported_engine_rejected",
			engine: "gemini",
			lines:  []string{rule, "❯ Run tests", rule},
			x:      2, y: 1,
			want:   false,
		},
	}

	for _, tc := range idleCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SuggestionBoxIdleWithoutDim(tc.engine, tc.lines, tc.x, tc.y); got != tc.want {
				t.Fatalf("SuggestionBoxIdleWithoutDim(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}

	hintCases := []struct {
		name   string
		engine string
		lines  []string
		want   string
	}{
		{
			name:   "extract_cjk_tab_to_accept",
			engine: "claude",
			lines:  []string{rule, "❯ 推送并合并 PR            tab to accept", rule},
			want:   "推送并合并 PR",
		},
		{
			name:   "extract_combined_enter_hint",
			engine: "claude",
			lines:  []string{rule, "❯ Run go test ./...      tab to accept · ↵ send", rule},
			want:   "Run go test ./...",
		},
		{
			name:   "extract_combined_return_hint",
			engine: "claude",
			lines:  []string{rule, "❯ Run go test ./...      tab to accept · ⏎ send", rule},
			want:   "Run go test ./...",
		},
		{
			name:   "extract_wrapped_accept_hint",
			engine: "claude",
			lines:  []string{rule, "❯ Run unit tests in", "  internal/server      tab to accept", rule},
			want:   "Run unit tests in internal/server",
		},
		{
			name:   "bare_tab_to_accept_returns_empty",
			engine: "claude",
			lines:  []string{rule, "❯ tab to accept", rule},
			want:   "",
		},
		{
			name:   "no_accept_hint_returns_empty",
			engine: "claude",
			lines:  []string{rule, "❯ Run go test ./...", rule},
			want:   "",
		},
		{
			name:   "static_placeholder_with_hint_returns_empty",
			engine: "claude",
			lines:  []string{rule, `❯ Try "fix lint"      tab to accept`, rule},
			want:   "",
		},
		{
			name:   "codex_not_extracted_by_claude_hint_helper",
			engine: "codex",
			lines:  []string{"", "› Run tests      tab to accept", "", "  ? for shortcuts"},
			want:   "",
		},
	}

	for _, tc := range hintCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := PromptSuggestionFromAcceptHint(tc.engine, tc.lines); got != tc.want {
				t.Fatalf("PromptSuggestionFromAcceptHint(%s) = %q, want %q", tc.name, got, tc.want)
			}
		})
	}

	// Context-saving /clear hints must also never be returned as Tier 1 native suggestions when DimRows is present.
	for _, row := range []string{
		"❯ new task? /clear to save 831.3k tokens",
		"❯                             /clear to save 831.3k tokens",
	} {
		if got := PromptSuggestion("claude", []string{rule, row, rule}, []int{1}); got != "" {
			t.Fatalf("PromptSuggestion(%q) = %q, want empty", row, got)
		}
	}

	// Overlapping prefix/suffix spaces without a token count must return false cleanly without panicking.
	for _, s := range []string{
		"/clear to save tokens",
		"/clear to save token",
		"new task? /clear to save tokens",
		"new task? /clear to save token",
		"NEW TASK? /CLEAR TO SAVE TOKENS",
		"/clear to save  tokens",
	} {
		if isClaudeClearTokensPlaceholder(s) {
			t.Fatalf("isClaudeClearTokensPlaceholder(%q) = true, want false", s)
		}
		if got := PromptSuggestion("claude", []string{rule, "❯ " + s, rule}, []int{1}); got != "" {
			t.Fatalf("PromptSuggestion(%q) = %q, want empty", s, got)
		}
	}
}

