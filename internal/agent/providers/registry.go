package providers

import (
	"path/filepath"
	"strings"
)

// The public agent CLI catalog (docs/api.md v1.21 revision). It replaces the
// previous hand-written list of one user's private wrappers: any executable
// whose name is one of these public commands is an agent, and a wrapper script
// is recognised by what it invokes, never by a private alias list.
//
// Every entry below is a publicly documented CLI command. The launch flags
// are the official "skip approvals" switch where the vendor documents one;
// a missing flag means "unknown", not a guessed one. Prompt says how the
// first prompt can be delivered: "argv" for a positional argument, "paste"
// for an interactive TUI (the caller pastes after startup), "none" when the
// CLI has no documented interactive first-prompt path.

// PromptMode is how a CLI accepts its first prompt at launch.
type PromptMode string

const (
	PromptArgv  PromptMode = "argv"
	PromptPaste PromptMode = "paste"
)

// AgentSpec is one public agent CLI.
type AgentSpec struct {
	ID       string     // stable id, the canonical command
	Commands []string   // canonical command and public aliases
	Name     string     // display name
	Engine   string     // claude, codex or other
	Process  []string   // runtime process names, default Commands
	Prompt   PromptMode // first prompt delivery
	Bypass   []string   // official skip-approvals arguments; nil when undocumented
	Packages []string   // official npm package names for npx/node invocation
}

// agentCatalog is ordered: the ＋ menu keeps this order inside an engine group.
// Names, commands and flags come from the vendors' public documentation (the
// same public catalog Orca publishes); private wrapper names deliberately do
// not appear here.
var agentCatalog = []AgentSpec{
	{
		ID: "claude", Commands: []string{"claude"}, Name: "Claude Code", Engine: "claude",
		Prompt: PromptArgv, Bypass: []string{"--dangerously-skip-permissions"},
		Packages: []string{"@anthropic-ai/claude-code"},
	},
	{
		ID: "codex", Commands: []string{"codex"}, Name: "Codex", Engine: "codex",
		Prompt: PromptArgv, Bypass: []string{"--dangerously-bypass-approvals-and-sandbox"},
		Packages: []string{"@openai/codex"},
	},
	{
		ID: "gemini", Commands: []string{"gemini"}, Name: "Gemini CLI", Engine: "other",
		Prompt: PromptPaste, Bypass: []string{"--yolo"},
		Packages: []string{"@google/gemini-cli"},
	},
	{
		ID: "opencode", Commands: []string{"opencode"}, Name: "OpenCode", Engine: "other",
		Prompt: PromptPaste, Bypass: []string{"--dangerously-skip-permissions"},
		Packages: []string{"opencode-ai"},
	},
	{
		ID: "cursor-agent", Commands: []string{"cursor-agent"}, Name: "Cursor CLI", Engine: "other",
		Prompt: PromptArgv, Bypass: []string{"--yolo"},
	},
	{
		ID: "amp", Commands: []string{"amp"}, Name: "Amp", Engine: "other",
		Prompt: PromptPaste, Bypass: []string{"--dangerously-allow-all"},
	},
	{
		ID: "qwen", Commands: []string{"qwen"}, Name: "Qwen Code", Engine: "other",
		Prompt: PromptPaste, Bypass: []string{"--approval-mode", "yolo"},
		Packages: []string{"@qwen-code/qwen-code"},
	},
	{
		ID: "copilot", Commands: []string{"copilot"}, Name: "GitHub Copilot CLI", Engine: "other",
		Prompt: PromptPaste, Bypass: []string{"--yolo"},
		Packages: []string{"@github/copilot"},
	},
	{
		ID: "kimi", Commands: []string{"kimi"}, Name: "Kimi", Engine: "other",
		Prompt: PromptPaste, Bypass: []string{"--yolo"},
	},
	{
		ID: "crush", Commands: []string{"crush"}, Name: "Crush", Engine: "other",
		Prompt: PromptPaste, Bypass: []string{"--yolo"},
	},
	{
		ID: "goose", Commands: []string{"goose"}, Name: "Goose", Engine: "other",
		Prompt: PromptPaste, Bypass: []string{"--yolo"},
	},
	{
		ID: "aider", Commands: []string{"aider"}, Name: "Aider", Engine: "other",
		Prompt: PromptPaste, Bypass: []string{"--yes-always"},
	},
	{
		ID: "droid", Commands: []string{"droid"}, Name: "Droid", Engine: "other",
		Prompt: PromptArgv,
	},
	{
		ID: "kiro-cli", Commands: []string{"kiro-cli"}, Name: "Kiro CLI", Engine: "other",
		Prompt: PromptPaste, Bypass: []string{"--trust-all-tools"},
	},
	{
		ID: "agy", Commands: []string{"agy"}, Name: "Antigravity", Engine: "other",
		Prompt: PromptPaste, Bypass: []string{"--dangerously-skip-permissions"},
	},
}

// agentCommandSpec finds the catalog entry for a command name or alias.
func agentCommandSpec(command string) (AgentSpec, bool) {
	for _, s := range agentCatalog {
		for _, c := range s.Commands {
			if c == command {
				return s, true
			}
		}
	}
	return AgentSpec{}, false
}

// knownCLI is the catalog view used by the CLI list and manual recognition:
// rank, display name and engine. Unknown commands keep their own name.
func knownCLI(command string) (rank int, name, engine string, ok bool) {
	for i, s := range agentCatalog {
		for _, c := range s.Commands {
			if c == command {
				return i, s.Name, s.Engine, true
			}
		}
	}
	return len(agentCatalog), command, "", false
}

// AgentDisplayName returns the public display name of a CLI command or alias,
// or "" for an unknown command.
func AgentDisplayName(command string) string {
	if s, ok := agentCommandSpec(filepath.Base(strings.TrimSpace(command))); ok {
		return s.Name
	}
	return ""
}

// AgentEngine reports the public registry's engine for a display name or
// command. An absent custom profile has no known engine; do not infer one.
func AgentEngine(name string) string {
	for _, s := range agentCatalog {
		if strings.EqualFold(s.Name, name) {
			return s.Engine
		}
		for _, command := range s.Commands {
			if strings.EqualFold(command, name) {
				return s.Engine
			}
		}
	}
	return ""
}

// AgentLabel is the page's cliLabel (web/js/util.js LABELS) for a profile
// name: a catalog id becomes its display name, any other name stays as it is.
func AgentLabel(name string) string {
	for _, s := range agentCatalog {
		if s.ID == name {
			return s.Name
		}
	}
	return name
}

// agentPackageSpec finds the catalog entry for an official npm package path or
// package name (npx @scope/pkg, node .../node_modules/@scope/pkg/...).
func agentPackageSpec(token string) (AgentSpec, bool) {
	for _, s := range agentCatalog {
		for _, p := range s.Packages {
			if token == p || stringsContainsPath(token, p) {
				return s, true
			}
		}
	}
	return AgentSpec{}, false
}

// stringsContainsPath reports whether a path-like token names package p. It
// requires a path boundary so "codex" does not match "codex-extra".
func stringsContainsPath(token, p string) bool {
	// A nested dependency owns its files; its parent package cannot identify
	// them as an agent (for example Codex's platform package also ships rg).
	path := "/" + token
	if at := strings.LastIndex(path, "/node_modules/"); at >= 0 {
		owner := path[at+len("/node_modules/"):]
		return owner == p || strings.HasPrefix(owner, p+"/")
	}
	for i := 0; ; {
		j := strings.Index(token[i:], p)
		if j < 0 {
			return false
		}
		at := i + j
		end := at + len(p)
		if (at == 0 || token[at-1] == '/' || token[at-1] == '=') &&
			(end == len(token) || token[end] == '/' || token[end] == ' ' || token[end] == '\t') {
			return true
		}
		i = at + 1
	}
}
