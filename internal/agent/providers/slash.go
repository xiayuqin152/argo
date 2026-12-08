package providers

import (
	"slices"
	"strings"
)

// SlashCommand is a built-in command of an agent CLI's TUI (FT118-01).
// Picker: typed without arguments it opens a choice or a panel in the
// terminal, which the user answers there.
type SlashCommand struct {
	Name    string   `json:"name"`
	Aliases []string `json:"aliases,omitempty"`
	Desc    string   `json:"desc"`
	Picker  bool     `json:"picker,omitempty"`
}

// The built-in commands loomd offers, by engine. Claude Code 2.1.289 and
// Codex 0.163: names and aliases from their binaries' command lists, what
// a pasted command does measured in their TUIs (composer report r10, r12:
// round10/codex_slash_probe.py, round12/slash_probe.py). Both run a command
// pasted and submitted at their prompt; neither sends it to the model. Only
// Codex's TUI runs them: `codex queue --message /compact` hands the model
// the text (FT118-02).
var slashCommands = map[string][]SlashCommand{
	"claude": {
		{Name: "compact", Desc: "压缩上下文：把到目前为止的对话总结成摘要"},
		{Name: "clear", Aliases: []string{"reset", "new"}, Desc: "清空上下文，开始新会话（旧会话可用 /resume 续接）"},
		{Name: "model", Desc: "选择模型", Picker: true},
		{Name: "effort", Desc: "调整推理强度", Picker: true},
		{Name: "usage", Aliases: []string{"cost", "stats"}, Desc: "查看本会话的费用和额度用量", Picker: true},
		{Name: "context", Desc: "查看上下文占用"},
		{Name: "status", Desc: "查看版本、模型、账号和连接状态", Picker: true},
		{Name: "resume", Aliases: []string{"continue"}, Desc: "续接之前的会话", Picker: true},
		{Name: "rename", Aliases: []string{"name"}, Desc: "给当前会话改名（--resume 列表里显示）"},
		{Name: "exit", Aliases: []string{"quit"}, Desc: "退出 Claude Code"},
	},
	"codex": {
		{Name: "compact", Desc: "压缩上下文：总结对话，避免超出上下文"},
		{Name: "new", Desc: "在当前会话里开始新的对话"},
		{Name: "clear", Desc: "清屏并开始新的对话"},
		{Name: "model", Desc: "选择模型和推理强度", Picker: true},
		{Name: "status", Desc: "查看当前会话配置和 token 用量"},
		{Name: "init", Desc: "生成 AGENTS.md 说明文件"},
		{Name: "review", Desc: "审阅当前改动，找出问题"},
		{Name: "diff", Desc: "查看 git diff（含未跟踪文件）"},
		{Name: "permissions", Desc: "选择 Codex 可以做哪些事", Picker: true},
		{Name: "plan", Desc: "切换到计划模式"},
		{Name: "mcp", Desc: "列出 MCP 工具"},
		{Name: "resume", Desc: "续接保存的会话", Picker: true},
		{Name: "fork", Desc: "分叉当前会话"},
		{Name: "rename", Desc: "重命名当前会话"},
		{Name: "exit", Aliases: []string{"quit"}, Desc: "退出 Codex"},
	},
}

// SlashCommands is engine's command table (nil for a CLI loomd has none for).
func SlashCommands(engine string) []SlashCommand {
	return slashCommands[engine]
}

// SlashCommandOf is the built-in command text is for engine's CLI: a slash,
// a known name or alias, then nothing or its arguments (nil otherwise). With
// arguments nothing is left to choose: Picker is false.
func SlashCommandOf(engine, text string) *SlashCommand {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "/") {
		return nil
	}
	name, rest, _ := strings.Cut(strings.ReplaceAll(text[1:], "\n", " "), " ")
	for _, c := range slashCommands[engine] {
		if c.Name == name || slices.Contains(c.Aliases, name) {
			c.Picker = c.Picker && strings.TrimSpace(rest) == ""
			return &c
		}
	}
	return nil
}

// IsSlashCommandText reports whether trimmed text is a single-line slash
// command invocation ("/" followed by [A-Za-z][A-Za-z0-9_:-]* and either
// end-of-string or horizontal whitespace plus single-line args). Filesystem
// paths such as "/tmp/foo", "/Users/a/b", "/./x", "/../x" and multi-line inputs
// return false.
func IsSlashCommandText(text string) bool {
	trimmed := strings.TrimSpace(text)
	if len(trimmed) < 2 || trimmed[0] != '/' {
		return false
	}
	if strings.ContainsAny(trimmed, "\r\n") {
		return false
	}
	rest := trimmed[1:]
	c0 := rest[0]
	if !((c0 >= 'A' && c0 <= 'Z') || (c0 >= 'a' && c0 <= 'z')) {
		return false
	}
	for i := 1; i < len(rest); i++ {
		c := rest[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == ':' || c == '-' {
			continue
		}
		return c == ' ' || c == '\t'
	}
	return true
}

// CodexSlashCommand reports a message that is one of Codex's built-in commands
// or a single-line slash command ("/compact", "/model gpt-5.1", "/my-skill"):
// it must go to the TUI, not to `codex queue` (FT118-02).
func CodexSlashCommand(text string) bool {
	return SlashCommandOf("codex", text) != nil || IsSlashCommandText(text)
}
