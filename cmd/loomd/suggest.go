package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"loom/internal/argocli"
	"loom/internal/control"
	"loom/internal/extmgr"
)

// cliBinName is the name users actually typed: argo-cli keeps its own prefix
// in usage lines so a hint can be re-run verbatim.
func cliBinName() string {
	if filepath.Base(os.Args[0]) == "argo-cli" {
		return "argo-cli"
	}
	return "argo"
}

// suggestionDetails is the machine-readable companion of a friendly usage
// error. It rides on control.Error.Details, so JSON callers (and the control
// socket transport) receive the same hint the text user sees.
type suggestionDetails struct {
	Group      string `json:"group"`
	Typed      string `json:"typed"`
	Suggestion string `json:"suggestion,omitempty"`
}

// suggestSubcommandError replaces the old "dump the whole help as the error"
// pattern with one line: a registry-based did-you-mean when the typo is close,
// otherwise just the pointer to --help. The full help stays behind --help.
// The invocation name follows the running binary, so the same native parser
// gives argo/argo-cli hints correctly under either entry point.
func suggestSubcommandError(groupPath, typed string, known []string) error {
	return suggestUsageError(cliBinName(), groupPath, typed, known)
}

// suggestCLISubcommandError is the argo-cli entry point's variant: its usage
// lines always name argo-cli even when argoCLI is exercised in-process.
func suggestCLISubcommandError(groupPath, typed string, known []string) error {
	return suggestUsageError("argo-cli", groupPath, typed, known)
}

func suggestUsageError(bin, groupPath, typed string, known []string) error {
	suggestion := argocli.Suggest(typed, known)
	var msg string
	if suggestion != "" {
		msg = fmt.Sprintf("未知命令 %s %q；你是不是想用 %q？\n用法：%s %s --help", groupPath, typed, suggestion, bin, groupPath)
	} else {
		msg = fmt.Sprintf("未知命令 %s %q；运行 %s %s --help 查看可用命令", groupPath, typed, bin, groupPath)
	}
	details, _ := json.Marshal(suggestionDetails{Group: groupPath, Typed: typed, Suggestion: suggestion})
	return &control.Error{Msg: msg, Code: control.CodeUsage, Details: details}
}

// suggestGroupError is the top-level variant: no enclosing group, so the
// usage line points at the root help.
func suggestGroupError(typed string, known []string) error {
	return suggestGroupErrorFor(cliBinName(), typed, known)
}

// suggestCLIGroupError is the argo-cli variant of suggestGroupError.
func suggestCLIGroupError(typed string, known []string) error {
	return suggestGroupErrorFor("argo-cli", typed, known)
}

func suggestGroupErrorFor(bin, typed string, known []string) error {
	suggestion := argocli.Suggest(typed, known)
	var msg string
	if suggestion != "" {
		msg = fmt.Sprintf("未知命令组 %q；你是不是想用 %q？\n用法：%s --help", typed, suggestion, bin)
	} else {
		msg = fmt.Sprintf("未知命令组 %q；运行 %s --help 查看可用命令组", typed, bin)
	}
	details, _ := json.Marshal(suggestionDetails{Group: "", Typed: typed, Suggestion: suggestion})
	return &control.Error{Msg: msg, Code: control.CodeUsage, Details: details}
}

// nativeSubcommandNames returns the suggestion candidates for one native
// module group, including registered aliases.
func nativeSubcommandNames(group string) []string {
	return argocli.SortedSubcommands(group)
}

// argoCLIGroups lists every first-level token argo-cli accepts, including the
// legacy aliases, so a mistyped group gets a registry-backed hint.
func argoCLIGroups() []string {
	seen := map[string]bool{}
	for _, spec := range argoCommands {
		seen[spec.group] = true
	}
	for _, spec := range argoCustomSchema {
		seen[strings.Fields(spec.command)[0]] = true
	}
	for group := range argoNativeHelp {
		seen[group] = true
	}
	for _, g := range []string{"version", "agent-context", "doctor", "recipe", "skills", "context", "status",
		"api", "timeline", "ld", "settings", "open-url", "repo", "workspaces", "sessions", "worker", "profiles", "config"} {
		seen[g] = true
	}
	out := make([]string, 0, len(seen))
	for g := range seen {
		out = append(out, g)
	}
	sort.Strings(out)
	return out
}

// argoCLIActions lists the accepted actions inside one argo-cli group: the
// HTTP-backed table, the custom parsers, native module verbs and the handful
// of hand-written specials.
func argoCLIActions(group string) []string {
	seen := map[string]bool{}
	for _, spec := range argoCommands {
		if spec.group == group {
			seen[spec.action] = true
		}
	}
	prefix := group + " "
	for _, spec := range argoCustomSchema {
		if rest, ok := strings.CutPrefix(spec.command, prefix); ok {
			seen[strings.Fields(rest)[0]] = true
		}
	}
	switch group {
	case "workspace":
		seen["current"], seen["status"], seen["notes"], seen["links"] = true, true, true, true
	case "agent":
		seen["wake"], seen["queue"], seen["continue"], seen["fork"] = true, true, true, true
	case "terminal":
		seen["split"], seen["focus"], seen["set-title"], seen["switch"], seen["set-pane-title"], seen["read"], seen["wait"] = true, true, true, true, true, true, true
	case "project":
		seen["remove-root"] = true
	case "review":
		seen["debate"] = true
	}
	if names := nativeSubcommandNames(group); len(names) > 0 {
		for _, name := range names {
			seen[name] = true
		}
	}
	// Legacy action spellings are accepted by the dispatcher only when it can
	// rename them onto a canonical action the group really implements. Suggest
	// them only in that case, so every hint stays runnable instead of pointing
	// at an alias that would fail again as an unknown command.
	if seen["set"] {
		seen["update"] = true
	}
	if seen["remove"] {
		seen["delete"] = true
	}
	if seen["create"] {
		seen["new"] = true
	}
	out := make([]string, 0, len(seen))
	for a := range seen {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

// topLevelCommands mirrors the switch in run(); keep the two in sync when a
// new top-level module lands. Internal underscore verbs are excluded from
// suggestions even though run() accepts them.
var topLevelCommands = []string{
	"adb", "agent", "app", "autostart", "browser", "channel", "cli", "device", "devices",
	"digest", "doctor", "hc", "hook", "index", "install", "ledger", "logs", "mac", "pair", "phone",
	"ptyd", "review", "rg", "rollbacks", "serve", "sessions", "setup", "slot", "state", "status",
	"statusline", "stop", "tailcat", "task", "terminal", "token", "ui", "uninstall", "update", "upstream", "version", "worktree",
}

// suggestTopLevelError handles `argo <typo>` where no module matched at all.
func suggestTopLevelError(typed string) error {
	known := append(append([]string(nil), topLevelCommands...), extmgr.CLICommandNames()...)
	suggestion := argocli.Suggest(typed, known)
	var msg string
	if suggestion != "" {
		msg = fmt.Sprintf("未知命令 %q；你是不是想用 %q？\n用法：argo --help", typed, suggestion)
	} else {
		msg = fmt.Sprintf("未知命令 %q；运行 argo --help 查看可用命令", typed)
	}
	details, _ := json.Marshal(suggestionDetails{Typed: typed, Suggestion: suggestion})
	return &control.Error{Msg: msg, Code: control.CodeUsage, Details: details}
}

// suggestSubcommandAliasError handles well-known misspellings whose intended
// command has a different name, naming both the suggestion and a runnable usage.
func suggestSubcommandAliasError(groupPath, typed, suggestion, command string) error {
	bin := cliBinName()
	use := "argo-cli " + command
	if bin != "argo-cli" {
		use += "（或 " + bin + " " + command + "）"
	}
	msg := fmt.Sprintf("未知命令 %s %q；你是不是想用 %q？请改用：%s\n用法：%s %s --help", groupPath, typed, suggestion, use, bin, groupPath)
	details, _ := json.Marshal(suggestionDetails{Group: groupPath, Typed: typed, Suggestion: suggestion})
	return &control.Error{Msg: msg, Code: control.CodeUsage, Details: details}
}

// suggestCLILegacyGroupError keeps the compatible "你是不是想用" hint for the
// plural terminal/host groups and appends the full canonical command.
func suggestCLILegacyGroupError(typed, canonical string, rest []string) error {
	args := rest
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		args = append([]string{"list"}, rest...)
	}
	command := "argo-cli " + canonical + " " + strings.Join(args, " ")
	msg := fmt.Sprintf("未知命令组 %q；你是不是想用 %q？\n完整命令：%s\n用法：argo-cli %s --help", typed, canonical, command, canonical)
	details, _ := json.Marshal(suggestionDetails{Group: "", Typed: typed, Suggestion: canonical})
	return &control.Error{Msg: msg, Code: control.CodeUsage, Details: details}
}

// suggestCLIRedundantCLIError catches `argo-cli cli <subcmd>` instead of
// suggesting an unrelated group such as "api".
func suggestCLIRedundantCLIError(rest []string) error {
	example := "argo-cli <命令> [参数]"
	if len(rest) > 0 {
		if strings.HasPrefix(rest[0], "-") {
			// Flags before the subcommand cannot be run at the top level; show
			// a legal form instead of joining an unparseable argo-cli --flag.
			example = "argo-cli <命令> [参数]（选项写在子命令之后，例如 argo-cli task list --json）"
		} else {
			example = "argo-cli " + strings.Join(rest, " ")
		}
	}
	msg := fmt.Sprintf("\"cli\" 是多余的；请去掉多余的 cli，直接运行：%s\n用法：argo-cli --help", example)
	details, _ := json.Marshal(suggestionDetails{Group: "", Typed: "cli"})
	return &control.Error{Msg: msg, Code: control.CodeUsage, Details: details}
}
