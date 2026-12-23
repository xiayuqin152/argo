package providers

import (
	"encoding/json"
	"path/filepath"
	"strconv"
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

func codexCommandOutput(output any) (bool, string) {
	if out := obj(output); out != nil {
		text, failed, _, known := chatObjectOutcome(out)
		if !known {
			raw, _ := json.Marshal(out)
			text = string(raw)
		}
		return failed, text
	}
	return codexCommandResult(str(output) + "\n" + contentText(output))
}

// codexCommandResult reads a runner header and any exec result objects returned
// by a code-mode script. Command stdout is kept as text.
func codexCommandResult(out string) (bool, string) {
	line, rest, _ := strings.Cut(strings.TrimLeft(out, "\r\n"), "\n")
	failed, script := codexScriptStatus(line)
	if failed {
		return true, out
	}
	if script {
		line, rest, _ = strings.Cut(rest, "\n")
	}
	for strings.HasPrefix(line, "Chunk ID: ") || strings.HasPrefix(line, "Wall time: ") || strings.HasPrefix(line, "Wall time ") {
		line, rest, _ = strings.Cut(rest, "\n")
	}
	line = strings.TrimSuffix(line, "\r")
	if code, ok := strings.CutPrefix(line, "Process exited with code "); ok {
		n, err := strconv.Atoi(code)
		return err == nil && n != 0, out
	}
	if script && line == "Output:" {
		body := strings.TrimLeft(rest, " \t\r\n")
		if strings.HasPrefix(body, "{") {
			dec := json.NewDecoder(strings.NewReader(body))
			for {
				var result object
				if err := dec.Decode(&result); err != nil {
					break
				}
				_, failed, _, known := chatObjectOutcome(result)
				if known && failed {
					return true, out
				}
			}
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
