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
	cmdIndex map[string]int // >= 0: latest index in Commands; -1: background sentinel
}

func (s *streamTools) addClaudeBash(cmd model.Command) {
	idx := len(s.Commands)
	s.Commands = append(s.Commands, cmd)
	if s.cmdIndex == nil {
		s.cmdIndex = make(map[string]int)
	}
	if cmd.Background {
		s.cmdIndex[cmd.ID] = -1
		return
	}
	if cur, exists := s.cmdIndex[cmd.ID]; exists && cur == -1 {
		return
	}
	s.cmdIndex[cmd.ID] = idx
}

func (s *streamTools) endClaudeBash(toolUseID string, failed bool, at time.Time) {
	idx, ok := s.cmdIndex[toolUseID]
	if !ok || idx < 0 || idx >= len(s.Commands) {
		return
	}
	c := &s.Commands[idx]
	c.Done, c.Failed, c.ExitCode, c.At = true, failed, nil, at
	if !c.Started.IsZero() && at.After(c.Started) {
		c.Duration = at.Sub(c.Started)
	}
}

func (s *streamTools) apply(o object, engine string) {
	// Match the root-only boundary of streamResult.apply/taskAssistantTexts.
	// Child tool IDs are not root IDs, even when their strings are identical.
	if str(o["parent_tool_use_id"]) != "" {
		return
	}
	typ := str(o["type"])
	switch engine {
	case "claude":
		if typ != "assistant" && typ != "user" {
			return
		}
		var at time.Time
		atParsed := false
		getAt := func() time.Time {
			if !atParsed {
				at = when(o["timestamp"])
				atParsed = true
			}
			return at
		}
		for _, c := range arr(nested(o["message"], "content")) {
			part := obj(c)
			partType := str(part["type"])
			if typ == "assistant" && partType == "tool_use" {
				s.Tools++
				if str(part["name"]) == "Bash" {
					if cmd, ok := claudeBashCommand(part, getAt(), ""); ok {
						s.addClaudeBash(cmd)
					}
				}
			} else if typ == "user" && partType == "tool_result" {
				s.Tools++
				id := str(part["tool_use_id"])
				if idx, ok := s.cmdIndex[id]; ok && idx >= 0 {
					failed, _ := part["is_error"].(bool)
					s.endClaudeBash(id, failed, getAt())
				}
			}
		}
	case "codex":
		if typ != "item.completed" {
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

func codexScriptString(text string) string {
	words := shellWords(text)
	if len(words) == 3 && (words[1] == "-lc" || words[1] == "-c") {
		switch filepath.Base(words[0]) {
		case "bash", "sh", "zsh":
			return words[2]
		}
	}
	return text
}

// codexScript is the script of a Codex command: exec --json reports one
// string, "/bin/bash -lc '<script>'", older streams an argv array.
func codexScript(v any) string {
	text := str(v)
	if text == "" {
		return commandText(v)
	}
	return codexScriptString(text)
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
		last := words[len(words)-1]
		if (strings.IndexByte(last, '>') >= 0 || strings.IndexByte(last, '<') >= 0) && redirection.MatchString(last) {
			words = words[:len(words)-1]
			continue
		}
		// `> file` as two words
		if len(words) > 1 {
			prevWord := words[len(words)-2]
			if strings.IndexByte(prevWord, '>') >= 0 || strings.IndexByte(prevWord, '<') >= 0 {
				if prev := redirection.FindStringSubmatch(prevWord); prev != nil && prev[1] == "" {
					words = words[:len(words)-2]
					continue
				}
			}
		}
		break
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

func evalRealPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

type workdirMatcher struct {
	workdir     string
	realWorkdir string
	resolved    bool
	cache       map[string]bool
}

func (m *workdirMatcher) same(dir string) bool {
	if dir == "" || m.workdir == "" {
		return false
	}
	if filepath.IsAbs(dir) && dir == m.workdir {
		return true
	}
	if m.cache != nil {
		if eq, ok := m.cache[dir]; ok {
			return eq
		}
	}
	if !m.resolved {
		m.realWorkdir = evalRealPath(m.workdir)
		m.resolved = true
	}
	target := dir
	if !filepath.IsAbs(target) {
		target = filepath.Join(m.workdir, target)
	}
	eq := evalRealPath(target) == m.realWorkdir
	if m.cache == nil {
		m.cache = make(map[string]bool)
	}
	m.cache[dir] = eq
	return eq
}

// sameDir reports whether dir (relative to workdir when not absolute) is the
// task's own directory, through symlinks.
func sameDir(dir, workdir string) bool {
	m := workdirMatcher{workdir: workdir}
	return m.same(dir)
}

type parsedUnit struct {
	core       string
	pipeCores  []string // populated only when len(pipe) > 1
	background bool
	elsewhere  bool
}

type parsedRun struct {
	line            string
	hasWhole        bool
	wholeLine       string
	parsed          bool
	innerWholeLines []string
	redefined       bool
	normalized      string
	units           []parsedUnit
	ops             []string
}

func wholeLineForm(line string) string {
	return strings.Join(strings.Fields(strings.TrimSuffix(strings.TrimSpace(line), "2>&1")), " ")
}

func (p *parsedRun) initWhole() {
	if p.hasWhole {
		return
	}
	p.wholeLine = wholeLineForm(p.line)
	p.hasWhole = true
}

func (p *parsedRun) initDeep(wd *workdirMatcher) {
	if p.parsed {
		return
	}
	p.parsed = true
	cur := p.line
	for {
		words := shellWords(strings.TrimSpace(cur))
		if len(words) != 3 || (words[1] != "-c" && words[1] != "-lc") {
			break
		}
		switch filepath.Base(words[0]) {
		case "sh", "bash", "zsh":
			cur = words[2]
			p.innerWholeLines = append(p.innerWholeLines, wholeLineForm(cur))
		default:
			goto unwrapped
		}
	}
unwrapped:
	if redefines(cur) {
		p.redefined = true
		p.normalized = normalizeVerifiedCmd(cur)
		return
	}
	units, ops := shellList(cur)
	for len(units) > 1 && (ops[1] == "&&" || ops[1] == ";") {
		dir, isCd := cdTarget(units[0])
		if !isCd || !wd.same(dir) {
			break
		}
		units = units[1:]
		ops = ops[1:]
		ops[0] = ""
	}
	if _, isCd := cdTarget(units[0]); isCd && len(units) == 1 {
		return
	}
	p.units = make([]parsedUnit, len(units))
	p.ops = ops
	elsewhere := false
	for k, rawUnit := range units {
		unit, background := strings.CutSuffix(strings.TrimSpace(rawUnit), "&")
		unit = strings.TrimSpace(unit)
		u := parsedUnit{
			core:       commandCore(unit),
			background: background,
			elsewhere:  elsewhere,
		}
		if strings.IndexByte(unit, '|') >= 0 {
			if pipe := pipeElements(unit); len(pipe) > 1 {
				u.pipeCores = make([]string, len(pipe))
				for i, elem := range pipe {
					u.pipeCores[i] = commandCore(elem)
				}
			}
		}
		p.units[k] = u
		if _, isCd := cdTarget(rawUnit); isCd {
			elsewhere = true
		}
	}
}

func (p *parsedRun) match(res, want string, wd *workdirMatcher) string {
	known := res == CrossOK || res == CrossFailed
	// The whole line is the reported command (only its own cd prefix, which
	// the report would carry too, is judged below).
	p.initWhole()
	if p.wholeLine == want {
		if known {
			return res
		}
		return CrossUnknown
	}
	// sh -c 'SCRIPT' exits with its script's status.
	p.initDeep(wd)
	for _, inner := range p.innerWholeLines {
		if inner == want {
			if known {
				return res
			}
			return CrossUnknown
		}
	}
	if p.redefined {
		if strings.Contains(p.normalized, want) {
			return CrossUnknown
		}
		return ""
	}
	for k := len(p.units) - 1; k >= 0; k-- {
		u := &p.units[k]
		if u.core != want {
			if len(u.pipeCores) > 0 && slices.Contains(u.pipeCores, want) {
				return CrossUnknown // a pipeline's status is its last element's
			}
			continue
		}
		if u.background || !known || u.elsewhere {
			return CrossUnknown
		}
		status := res
		for i := len(p.units) - 1; i > k; i-- {
			switch {
			case p.ops[i] == "&&" && status == CrossOK, p.ops[i] == "||" && status == CrossFailed:
			default:
				return CrossUnknown
			}
		}
		switch {
		case k == 0, p.ops[k] == ";":
			return status
		case p.ops[k] == "&&" && status == CrossOK, p.ops[k] == "||" && status == CrossFailed:
			return status
		}
		return CrossUnknown
	}
	return ""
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
	wd := workdirMatcher{workdir: workdir}
	p := parsedRun{line: line}
	return p.match(result, want, &wd)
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
	wd := workdirMatcher{workdir: workdir}
	parsed := make([]parsedRun, len(tools.Commands))
	for i, v := range r.Verified {
		want := normalizeVerifiedCmd(v.Cmd)
		x := VerifiedCrosscheck{Cmd: v.Cmd, Found: CrossMissing}
		if tools.Tools == 0 {
			x.Found = CrossUnknown
		}
		for j := len(tools.Commands) - 1; j >= 0 && want != ""; j-- {
			c := tools.Commands[j]
			p := &parsed[j]
			if !p.hasWhole {
				p.line = c.Command
			}
			res := result(c)
			if found := p.match(res, want, &wd); found != "" {
				x.Found = found
				if found == res {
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
