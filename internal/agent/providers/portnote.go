package providers

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"loom/internal/agent/model"
	"loom/internal/worktreesetup"
)

// portNote is the sentence an Agent started in an Argo worktree with a port
// range gets in its system prompt (FT128-02): ARGO_PORT is in its
// environment, but nothing told it, so parallel workers started every dev
// server on the project's default port and killed each other's. "" outside
// such a worktree.
func portNote(dir string) string {
	r := worktreesetup.ParseEnvEntries(worktreesetup.EnvForDir(dir))["ARGO_PORT_RANGE"]
	if r == "" {
		return ""
	}
	return "这个工作树分配了本地端口 " + strings.Replace(r, "-", "–", 1) + "（环境变量 ARGO_PORT、ARGO_PORT_RANGE），起本地服务请用这些端口，不要结束不属于你的进程。"
}

// joinPrompts joins the non-empty parts of an appended system prompt.
func joinPrompts(parts ...string) string {
	var kept []string
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "\n\n")
}

// appendClaudePrompt adds text with --append-system-prompt. The flag takes
// one value, so a profile's own one is extended instead of replaced.
func appendClaudePrompt(args []string, text string) []string {
	if text == "" {
		return args
	}
	for i, a := range args {
		if a == "--append-system-prompt" && i+1 < len(args) {
			args[i+1] = joinPrompts(args[i+1], text)
			return args
		}
		if v, ok := strings.CutPrefix(a, "--append-system-prompt="); ok {
			args[i] = "--append-system-prompt=" + joinPrompts(v, text)
			return args
		}
	}
	return append(args, "--append-system-prompt", text)
}

var codexInstructionsKey = regexp.MustCompile(`(?m)^\s*developer_instructions\s*=`)

// codexOwnInstructions reports whether the user already sets Codex's
// developer_instructions (profile arguments, config.toml at top level or in
// a profile): `-c developer_instructions=` would replace it, there is no
// appending form.
func codexOwnInstructions(args []string, home string) bool {
	for i, a := range args {
		if strings.HasPrefix(a, "developer_instructions=") && i > 0 && (args[i-1] == "-c" || args[i-1] == "--config") ||
			strings.HasPrefix(a, "--config=developer_instructions=") {
			return true
		}
	}
	b, err := os.ReadFile(filepath.Join(home, "config.toml"))
	return err == nil && codexInstructionsKey.Match(b)
}

// taskCodexHome is the Codex home a task runs with.
func taskCodexHome(t TaskMeta) string {
	if t.NativeHome != "" {
		return t.NativeHome
	}
	return codexHome(model.Manifest{})
}
