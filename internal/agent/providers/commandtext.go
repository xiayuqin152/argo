package providers

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
)

// The shell reading a CommandReader needs (BG463-01): the simple commands of
// a command line, the commands of a Codex code-mode script, a call's exit.
// Which tools matter is the reader's business; nothing here names one.

// eachCommand calls fn with the command name and arguments of every simple
// command in a shell command line, wrappers (env, timeout …) removed and
// `bash -c 'script'` read as its script; `bash script.sh …` is script.sh.
func eachCommand(command string, fn func(name string, rest []string)) {
	for _, line := range strings.Split(joinContinued(command), "\n") {
		for _, segment := range splitCommands(line) {
			words, _ := unwrapCommand(shellWords(segment))
			if len(words) == 0 {
				continue
			}
			name, rest := filepath.Base(words[0]), words[1:]
			if name == "bash" || name == "sh" || name == "zsh" {
				if script := shellScript(rest); script != "" {
					eachCommand(script, fn)
					continue
				}
				if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
					continue
				}
				name, rest = filepath.Base(rest[0]), rest[1:]
			}
			fn(name, rest)
		}
	}
}

// execScriptCommands joins the commands a Codex code-mode script runs
// (`cmd:` values in "…", '…' or `…`), one per line.
func execScriptCommands(input string) string {
	var cmds []string
	for rest := input; ; {
		i := strings.Index(rest, "cmd")
		if i < 0 {
			return strings.Join(cmds, "\n")
		}
		rest = rest[i+len("cmd"):]
		value, ok := strings.CutPrefix(strings.TrimLeft(rest, " \t\n"), ":")
		if !ok {
			continue
		}
		value = strings.TrimLeft(value, " \t\n")
		if value == "" {
			continue
		}
		quoted := jsQuoted(value)
		if quoted == "" {
			continue
		}
		rest = value[len(quoted):]
		if quoted[0] == '"' {
			var s string
			if json.Unmarshal([]byte(quoted), &s) == nil {
				cmds = append(cmds, s)
			}
			continue
		}
		cmds = append(cmds, jsUnescape(quoted[1:len(quoted)-1]))
	}
}

// jsQuoted is the string literal s starts with ("…", '…' or `…`), escapes
// kept, or "".
func jsQuoted(s string) string {
	q := s[0]
	if q != '"' && q != '\'' && q != '`' {
		return ""
	}
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case q:
			return s[:i+1]
		case '\\':
			i++
		}
	}
	return ""
}

var jsEscapes = strings.NewReplacer(`\n`, "\n", `\t`, "\t", `\'`, "'", "\\`", "`", `\"`, `"`, `\\`, `\`)

func jsUnescape(s string) string { return jsEscapes.Replace(s) }

var exitCodeRE = regexp.MustCompile(`"exit_code"\s*:\s*(-?\d+)|Process exited with code (-?\d+)`)

// codexCommandResult reads an exec/exec_command result: failed for any
// non-zero exit code; exit 0, a command still running (only a session id) or
// no exit code at all is not. The text is the output with its quotes undone.
func codexCommandResult(out string) (bool, string) {
	out = strings.ReplaceAll(out, `\"`, `"`)
	for _, m := range exitCodeRE.FindAllStringSubmatch(out, -1) {
		if code := m[1] + m[2]; code != "0" {
			return true, out
		}
	}
	return false, out
}

// claudeResultText is a tool_result's text, whether a string or blocks.
func claudeResultText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	var parts []string
	for _, chunk := range arr(v) {
		if t := str(obj(chunk)["text"]); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n")
}

// EachCommand, FlagValue, AsksHelp and CLIPath are the parsers' own reading
// of a command line, for a CommandReader.
func EachCommand(command string, fn func(name string, args []string)) { eachCommand(command, fn) }
func FlagValue(words []string, names ...string) string                { return flagValue(words, names...) }
func AsksHelp(words []string) bool                                    { return asksHelp(words) }
func CLIPath(args []string, valueFlags map[string]bool) []string      { return cliPath(args, valueFlags) }
