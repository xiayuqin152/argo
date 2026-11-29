package providers

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"loom/internal/agent/model"
)

// FT29-02: the worker's report lists the commands it says it verified with.
// At the end of an execution the runner looks each one up among the shell
// commands this execution's own event stream records, and keeps what the
// stream says next to the claim. The outcome stays the worker's report.

// What the stream says about one reported command.
const (
	CrossOK      = "ok"      // found; its last run succeeded
	CrossFailed  = "failed"  // found; its last run failed
	CrossMissing = "missing" // no such command in this execution
	CrossUnknown = "unknown" // cannot tell: piped or chained, in the background, no result, or a stream without tool records
)

// VerifiedCrosscheck is the stream's view of Report.Verified[i].
type VerifiedCrosscheck struct {
	Cmd      string `json:"cmd"`
	Found    string `json:"found"`
	ExitCode *int   `json:"exit_code,omitempty"`
}

// streamTools collects the shell commands of a task's event stream, in the
// shared structure (model.Command, FT48-02). Unlike the Agent snapshot's
// list it keeps every root command of the execution (BG92-01): a verification
// followed by many more commands must still be found. Tools counts every
// root tool record seen: zero means the stream says nothing either way, so no
// claim is called missing.
type streamTools struct {
	Commands model.Commands
	Tools    int
}

func (s *streamTools) apply(o object, engine string) {
	// Match the root-only boundary of streamResult.apply/taskAssistantTexts.
	// Child tool IDs are not root IDs, even when their strings are identical.
	if str(o["parent_tool_use_id"]) != "" {
		return
	}
	switch engine {
	case "claude":
		at := when(o["timestamp"])
		for _, c := range arr(nested(o["message"], "content")) {
			part := obj(c)
			switch str(o["type"]) + "/" + str(part["type"]) {
			case "assistant/tool_use":
				s.Tools++
				if cmd, ok := claudeBashCommand(part, at, ""); ok {
					s.Commands = append(s.Commands, cmd)
				}
			case "user/tool_result":
				s.Tools++
				claudeBashResult(s.Commands, part, at)
			}
		}
	case "codex":
		if str(o["type"]) != "item.completed" {
			return
		}
		item := obj(o["item"])
		switch str(item["type"]) {
		case "file_change", "mcp_tool_call", "web_search":
			s.Tools++
		case "command_execution":
			s.Tools++
			s.Commands = append(s.Commands, codexCommand(item, time.Time{}))
		}
	}
}

// result is a command's outcome for matching: ok, failed, or unknown while
// it runs (a background start never ends here).
func result(c model.Command) string {
	switch {
	case !c.Done:
		return CrossUnknown
	case c.Failed:
		return CrossFailed
	}
	return CrossOK
}

// codexScript is the script of a Codex command: exec --json reports one
// string, "/bin/bash -lc '<script>'", older streams an argv array.
func codexScript(v any) string {
	text := str(v)
	if text == "" {
		return commandText(v)
	}
	words := shellWords(text)
	if len(words) == 3 && (words[1] == "-lc" || words[1] == "-c") {
		switch filepath.Base(words[0]) {
		case "bash", "sh", "zsh":
			return words[2]
		}
	}
	return text
}

var leadingCd = regexp.MustCompile(`^cd\s+(?:"[^"]*"|'[^']*'|[^\s;&|]+)\s*&&\s*`)

// normalizeVerifiedCmd is the form two commands are compared in: outer
// whitespace and any leading `cd DIR &&` dropped, a trailing 2>&1 dropped,
// runs of whitespace collapsed.
func normalizeVerifiedCmd(s string) string {
	s = strings.TrimSpace(s)
	for {
		t := strings.TrimSpace(leadingCd.ReplaceAllString(s, ""))
		if t == s {
			break
		}
		s = t
	}
	s = strings.TrimSuffix(s, "2>&1")
	return strings.Join(strings.Fields(s), " ")
}

// A command line as the shell runs it: pipelines joined by ;, newline, &&
// and || (left-associative, quotes respected). ops[i] joins units[i-1] and
// units[i]; ops[0] is "".
func shellList(s string) (units, ops []string) {
	var quote byte
	start, op := 0, ""
	cut := func(i, width int, next string) {
		units, ops = append(units, strings.TrimSpace(s[start:i])), append(ops, op)
		start, op = i+width, next
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == '\\' && quote == '"' {
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '\\':
			i++
		case c == ';' || c == '\n':
			cut(i, 1, ";")
		case (c == '|' || c == '&') && i+1 < len(s) && s[i+1] == c:
			cut(i, 2, string([]byte{c, c}))
			i++
		}
	}
	units, ops = append(units, strings.TrimSpace(s[start:])), append(ops, op)
	return units, ops
}

// pipeElements splits a pipeline at its top-level single |.
func pipeElements(s string) []string {
	var parts []string
	var quote byte
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == '\\' && quote == '"' {
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '\\':
			i++
		case c == '|':
			parts, start = append(parts, strings.TrimSpace(s[start:i])), i+1
		}
	}
	return append(parts, strings.TrimSpace(s[start:]))
}

// rawWords splits at unquoted blanks, keeping each word's quotes.
func rawWords(s string) []string {
	var words []string
	var quote byte
	start := -1
	for i := 0; i < len(s); i++ {
		c := s[i]
		if start < 0 && c != ' ' && c != '\t' {
			start = i
		}
		switch {
		case quote != 0:
			if c == '\\' && quote == '"' {
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '\\':
			i++
		case (c == ' ' || c == '\t') && start >= 0:
			words, start = append(words, s[start:i]), -1
		}
	}
	if start >= 0 {
		words = append(words, s[start:])
	}
	return words
}

var (
	assignment  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
	redirection = regexp.MustCompile(`^(?:[0-9]*|&)(?:>>?|<)(?:&[0-9]+|&-)?(.*)$`)
	duration    = regexp.MustCompile(`^[0-9.]+[smhd]?$`)
)

// commandCore is a simple command with the wrappers that pass its exit
// status through stripped off the front (VAR=x, env, nice [-n N], timeout
// [opts] DUR, time [-p], command, exec, nohup, …/sandbox.sh … --,
// …/heavy.sh) and its redirections off the end. Any other first word is the
// command itself, so `echo go test` stays an echo.
func commandCore(unit string) string {
	words := rawWords(unit)
	for len(words) > 0 {
		w, n := words[0], 1
		switch base := filepath.Base(w); {
		case assignment.MatchString(w), w == "command", w == "exec", w == "nohup", w == "env", w == "npx":
		case w == "time":
			if len(words) > 1 && words[1] == "-p" {
				n = 2
			}
		case w == "nice":
			if len(words) > 2 && words[1] == "-n" {
				n = 3
			} else if len(words) > 1 && strings.HasPrefix(words[1], "-") {
				n = 2
			}
		case w == "timeout":
			for n < len(words) && strings.HasPrefix(words[n], "-") {
				if (words[n] == "-s" || words[n] == "-k" || words[n] == "--signal" || words[n] == "--kill-after") && n+1 < len(words) {
					n++
				}
				n++
			}
			if n < len(words) && duration.MatchString(words[n]) {
				n++
			}
		case base == "heavy.sh":
		case base == "sandbox.sh":
			for n < len(words) && words[n] != "--" {
				n++
			}
			n++
		default:
			n = 0
		}
		if n == 0 {
			break
		}
		words = words[min(n, len(words)):]
	}
	for len(words) > 0 {
		m := redirection.FindStringSubmatch(words[len(words)-1])
		if m == nil {
			// `> file` as two words
			if len(words) > 1 && redirection.MatchString(words[len(words)-2]) && redirection.FindStringSubmatch(words[len(words)-2])[1] == "" {
				words = words[:len(words)-2]
				continue
			}
			break
		}
		words = words[:len(words)-1]
	}
	return normalizeVerifiedCmd(strings.Join(words, " "))
}

// unquoted blanks quoted spans and escaped characters, so syntax checks see
// only what the shell itself parses: 'Test(A|B)' is no group.
func unquoted(s string) string {
	b := []byte(s)
	var quote byte
	for i := 0; i < len(b); i++ {
		c := b[i]
		switch {
		case quote != 0:
			if c == '\\' && quote == '"' && i+1 < len(b) {
				b[i], b[i+1] = ' ', ' '
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			b[i] = ' '
		case c == '\'' || c == '"':
			quote, b[i] = c, ' '
		case c == '\\' && i+1 < len(b):
			b[i], b[i+1] = ' ', ' '
			i++
		}
	}
	return string(b)
}

// redefines reports shell syntax the list parser does not model and that
// can change what a command name means before it runs (BG55-01): groups,
// function definitions, subshells, command substitution, control flow,
// alias/eval/source.
func redefines(s string) bool {
	u := unquoted(s)
	if strings.ContainsAny(u, "(){}`") {
		return true
	}
	for _, w := range strings.Fields(u) {
		switch w {
		case "if", "then", "for", "while", "until", "do", "case", "function", "alias", "eval", "source", ".":
			return true
		}
	}
	return false
}

// cdTarget is the directory a `cd`/`pushd` unit changes to, ok=false when
// the unit is not one; dir is "" when it cannot be judged ($VAR, ~, -).
func cdTarget(unit string) (dir string, ok bool) {
	words := shellWords(strings.TrimSpace(unit))
	if len(words) == 0 || words[0] != "cd" && words[0] != "pushd" && words[0] != "popd" {
		return "", false
	}
	if len(words) != 2 || words[0] == "popd" || strings.ContainsAny(words[1], "$~") || words[1] == "-" {
		return "", true
	}
	return words[1], true
}

// sameDir reports whether dir (relative to workdir when not absolute) is the
// task's own directory, through symlinks.
func sameDir(dir, workdir string) bool {
	if dir == "" || workdir == "" {
		return false
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(workdir, dir)
	}
	real := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}
	return real(dir) == real(workdir)
}

// matchRun says what one shell command line tells about reported, given the
// line's own result: CrossOK/CrossFailed when the structure proves the
// reported command ran and with which status, CrossUnknown when it ran or may
// have run but its status is hidden, "" when the line does not run it.
// Status inference walks the left-associative list from the end: a; b, a &&
// b and a || b each pass on what their result says about a. A leading
// `cd <task directory> &&` is transparent; a cd anywhere else means the
// command ran in another directory, which is unknown (BG55-01).
func matchRun(line string, result, want, workdir string) string {
	known := result == CrossOK || result == CrossFailed
	// The whole line is the reported command (only its own cd prefix, which
	// the report would carry too, is judged below).
	if line := strings.Join(strings.Fields(strings.TrimSuffix(strings.TrimSpace(line), "2>&1")), " "); line == want {
		if known {
			return result
		}
		return CrossUnknown
	}
	// sh -c 'SCRIPT' exits with its script's status.
	if words := shellWords(strings.TrimSpace(line)); len(words) == 3 && (words[1] == "-c" || words[1] == "-lc") {
		switch filepath.Base(words[0]) {
		case "sh", "bash", "zsh":
			return matchRun(words[2], result, want, workdir)
		}
	}
	if redefines(line) {
		if strings.Contains(normalizeVerifiedCmd(line), want) {
			return CrossUnknown
		}
		return ""
	}
	units, ops := shellList(line)
	for len(units) > 1 && (ops[1] == "&&" || ops[1] == ";") {
		dir, isCd := cdTarget(units[0])
		if !isCd || !sameDir(dir, workdir) {
			break
		}
		units, ops = units[1:], append([]string{""}, ops[2:]...)
	}
	elsewhere := make([]bool, len(units)) // a cd before unit k left the task directory
	for k := 1; k < len(units); k++ {
		_, isCd := cdTarget(units[k-1])
		elsewhere[k] = elsewhere[k-1] || isCd
	}
	if _, isCd := cdTarget(units[0]); isCd && len(units) == 1 {
		return ""
	}
	for k := len(units) - 1; k >= 0; k-- {
		unit, background := strings.CutSuffix(strings.TrimSpace(units[k]), "&")
		pipe := pipeElements(unit)
		if commandCore(unit) != want && !(len(pipe) == 1 && commandCore(pipe[0]) == want) {
			if len(pipe) > 1 && slices.ContainsFunc(pipe, func(e string) bool { return commandCore(e) == want }) {
				return CrossUnknown // a pipeline's status is its last element's
			}
			continue
		}
		if background || !known || elsewhere[k] {
			return CrossUnknown
		}
		status := result
		for i := len(units) - 1; i > k; i-- {
			switch {
			case ops[i] == "&&" && status == CrossOK, ops[i] == "||" && status == CrossFailed:
			default:
				return CrossUnknown
			}
		}
		switch {
		case k == 0, ops[k] == ";":
			return status
		case ops[k] == "&&" && status == CrossOK, ops[k] == "||" && status == CrossFailed:
			return status
		}
		return CrossUnknown
	}
	return ""
}

// crosscheckVerified looks every reported command up in the stream. The
// latest line that runs it decides: a worker that fixed a failure and ran it
// again is judged on the rerun. A command printed by echo, or only
// mentioned in another command's arguments, is not a run of it. workdir is
// the task's directory, for judging cd.
func crosscheckVerified(r *TaskReport, tools streamTools, workdir string) []VerifiedCrosscheck {
	if r == nil || len(r.Verified) == 0 {
		return nil
	}
	out := make([]VerifiedCrosscheck, len(r.Verified))
	for i, v := range r.Verified {
		want := normalizeVerifiedCmd(v.Cmd)
		x := VerifiedCrosscheck{Cmd: v.Cmd, Found: CrossMissing}
		if tools.Tools == 0 {
			x.Found = CrossUnknown
		}
		for j := len(tools.Commands) - 1; j >= 0 && want != ""; j-- {
			c := tools.Commands[j]
			if found := matchRun(c.Command, result(c), want, workdir); found != "" {
				x.Found = found
				if found == result(c) {
					x.ExitCode = c.ExitCode
				}
				break
			}
		}
		out[i] = x
	}
	return out
}

// CrosscheckMismatches counts the commands the worker marked ok that its
// own process ran and failed, or never ran.
func CrosscheckMismatches(r *TaskReport, cross []VerifiedCrosscheck) int {
	n := 0
	for i, x := range cross {
		if r != nil && i < len(r.Verified) && r.Verified[i].OK && (x.Found == CrossFailed || x.Found == CrossMissing) {
			n++
		}
	}
	return n
}
