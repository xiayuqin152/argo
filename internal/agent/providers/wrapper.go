package providers

// Read-only recognition of wrapper scripts (docs/api.md v1.21 revision). A
// wrapper is judged only from its bytes: it is never executed. The analyzer
// finds the commands a script actually invokes, so a comment or an echoed
// string that mentions claude is not evidence.
//
// Supported hand-over forms:
//   - a direct command:        exec claude "$@"
//   - an official npm package: exec npx @anthropic-ai/claude-code "$@"
//                              exec node /path/node_modules/@openai/codex/bin/codex.js
//   - a wrapper chain:         outer -> inner -> claude (at most two hops)
//   - a variable:              REAL="$HOME/.local/bin/codex-real"
//                              exec "$REAL" -c model_provider=x "$@"
//     the script's own simple assignments are expanded (scriptVars), and a
//     resolved path is followed through symlinks to an official package
//     (codex-real -> node_modules/@openai/codex/bin/codex.js)
// Anything else (a shim server, a launcher that only names the CLI in text)
// is left unrecognised rather than guessed.

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	wrapperChainMax  = 2 // wrappers between the named command and the real CLI
	wrapperDepthMax  = wrapperChainMax
	shebangHeaderMax = 512
)

// readScriptRest reads the remainder of an open script file after prefix has
// already been read, bounding total length to scriptMax. Returns (nil, false)
// on read error or when the file exceeds scriptMax.
func readScriptRest(f *os.File, prefix []byte, knownSize int64) ([]byte, bool) {
	if len(prefix) > scriptMax {
		return nil, false
	}
	initCap := len(prefix) + 512
	if knownSize > int64(len(prefix)) && knownSize <= scriptMax {
		initCap = int(knownSize) + 1
	}
	if initCap > scriptMax+1 {
		initCap = scriptMax + 1
	}
	buf := make([]byte, len(prefix), initCap)
	copy(buf, prefix)
	for {
		if len(buf) == cap(buf) {
			if cap(buf) >= scriptMax+1 {
				return nil, false
			}
			nextCap := min(cap(buf)*2, scriptMax+1)
			nb := make([]byte, len(buf), nextCap)
			copy(nb, buf)
			buf = nb
		}
		n, err := f.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if len(buf) > scriptMax {
			return nil, false
		}
		if err == io.EOF {
			return buf, true
		}
		if err != nil {
			return nil, false
		}
	}
}

// readScriptCandidate reads a #! script candidate without reading binary bodies
// or scripts whose shebang is rejected by checkShebang. knownSize < 0 means
// the caller has not stat'd path yet. When the whole script fits in hdr, full
// aliases hdr[:n] with zero heap allocation.
func readScriptCandidate(path string, knownSize int64, hdr *[shebangHeaderMax]byte, checkShebang func([]byte) bool) (shebang, full []byte, isScript, keep bool) {
	if knownSize > scriptMax {
		return nil, nil, false, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, false, false
	}
	defer f.Close()

	n, err := io.ReadFull(f, hdr[:])
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, nil, false, false
	}
	if n < 2 || hdr[0] != '#' || hdr[1] != '!' {
		return nil, nil, false, false
	}
	atEOF := err == io.EOF || err == io.ErrUnexpectedEOF
	prefix := hdr[:n]

	if atEOF {
		shebang, _, _ = bytes.Cut(prefix, []byte("\n"))
		if checkShebang != nil && !checkShebang(shebang) {
			return shebang, nil, true, false
		}
		return shebang, prefix, true, true
	}

	if nl := bytes.IndexByte(prefix, '\n'); nl >= 0 {
		shebang = prefix[:nl]
		if checkShebang != nil && !checkShebang(shebang) {
			return shebang, nil, true, false
		}
		if knownSize < 0 {
			if info, serr := f.Stat(); serr == nil {
				if info.Size() > scriptMax {
					return nil, nil, false, false
				}
				knownSize = info.Size()
			}
		}
		full, ok := readScriptRest(f, prefix, knownSize)
		if !ok {
			return nil, nil, false, false
		}
		return full[:nl], full, true, true
	}

	// Shebang exceeds shebangHeaderMax bytes: read up to scriptMax to find '\n'.
	if knownSize < 0 {
		if info, serr := f.Stat(); serr == nil {
			if info.Size() > scriptMax {
				return nil, nil, false, false
			}
			knownSize = info.Size()
		}
	}
	full, ok := readScriptRest(f, prefix, knownSize)
	if !ok {
		return nil, nil, false, false
	}
	shebang, _, _ = bytes.Cut(full, []byte("\n"))
	if checkShebang != nil && !checkShebang(shebang) {
		return shebang, nil, true, false
	}
	return shebang, full, true, true
}

// analyzeWrapper reads path (a #! script) and returns the engine it hands over
// to. source is "direct", "package" or "chain" for the finding, for the UI's
// source label.
func analyzeWrapper(path string, dirs []string, depth int, seen map[string]bool) (engine, source string, ok bool) {
	return analyzeWrapperWithCache(path, dirs, depth, seen, nil)
}

func analyzeWrapperWithCache(path string, dirs []string, depth int, seen map[string]bool, nonWrapper map[string]bool) (engine, source string, ok bool) {
	if depth > wrapperDepthMax {
		return "", "", false
	}
	if nonWrapper != nil && nonWrapper[path] {
		return "", "", false
	}
	// A wrapper may invoke any binary on PATH. Peek only the header first so
	// binaries and non-shell scripts are rejected without reading their bodies.
	var hdr [shebangHeaderMax]byte
	_, head, isScript, keep := readScriptCandidate(path, -1, &hdr, shellOrNodeShebang)
	if !isScript || !keep {
		if nonWrapper != nil {
			nonWrapper[path] = true
		}
		return "", "", false
	}
	return analyzeWrapperBytes(path, head, dirs, depth, seen, nonWrapper)
}

func analyzeWrapperBytes(path string, head []byte, dirs []string, depth int, seen map[string]bool, nonWrapper map[string]bool) (engine, source string, ok bool) {
	if depth > wrapperDepthMax || !bytes.HasPrefix(head, []byte("#!")) {
		return "", "", false
	}
	// The shebang is not shell text for the purposes of this scan.
	shebang, body := head, []byte(nil)
	if i := bytes.IndexByte(head, '\n'); i >= 0 {
		shebang, body = head[:i], head[i+1:]
	}
	// Only interpreters whose syntax this analyzer understands can hand over to
	// another command in a way we can prove. Perl/Python/Ruby helpers in PATH
	// are neither wrappers nor cheap to parse (a full PATH scan must stay
	// bounded). Check both before calling EvalSymlinks.
	if !shellOrNodeShebang(shebang) || !possibleWrapper(body) {
		if nonWrapper != nil {
			nonWrapper[path] = true
		}
		return "", "", false
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		real = path
	}
	if seen == nil {
		seen = map[string]bool{}
	}
	if seen[real] {
		return "", "", false
	}
	seen[real] = true
	defer delete(seen, real)

	vars := newScriptVars()
	for _, line := range shellLines(string(body)) {
		vars.assign(line)
		for _, inv := range lineCommands(line) {
			inv = vars.invocation(inv)
			if e, s, ok := invocationEngine(inv, path, dirs, depth, seen, nonWrapper); ok {
				return e, s, true
			}
		}
	}
	if nonWrapper != nil && depth == 0 && len(seen) == 1 {
		nonWrapper[path] = true
	}
	return "", "", false
}

// shellOrNodeShebang reports that the script's interpreter is one this
// analyzer can read as command invocations.
func shellOrNodeShebang(line []byte) bool {
	text := strings.TrimPrefix(string(line), "#!")
	fields := strings.Fields(text)
	if len(fields) < 1 {
		return false
	}
	i := 0
	if filepath.Base(fields[0]) == "env" && len(fields) > 1 {
		i = 1
	}
	name := strings.ToLower(filepath.Base(fields[i]))
	name = strings.TrimSuffix(name, ".exe")
	switch name {
	case "sh", "bash", "dash", "zsh", "ksh", "ash", "mksh", "node", "nodejs", "bun", "deno":
		return true
	}
	return false
}

var wrapperNeedles = buildWrapperNeedles()

func buildWrapperNeedles() [][]byte {
	seen := map[string]bool{}
	var out [][]byte
	add := func(s string) {
		s = strings.ToLower(s)
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, []byte(s))
	}
	for _, s := range agentCatalog {
		for _, c := range s.Commands {
			if len(c) >= 3 {
				add(c)
			}
		}
		for _, p := range s.Packages {
			add(p)
		}
	}
	for _, launcher := range []string{"exec", "npx", "bunx", "pnpm", "npm", "yarn", "node", "deno", "bun "} {
		add(launcher)
	}
	return out
}

// possibleWrapper is a cheap pre-scan: without an agent name, an official
// package or a launcher verb the file cannot hand over to an agent. It keeps
// a full PATH scan from parsing every unrelated shell script.
func possibleWrapper(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	text := bytes.ToLower(body)
	for _, needle := range wrapperNeedles {
		if bytes.Contains(text, needle) {
			return true
		}
	}
	return false
}

// invocation is one command position and the arguments after it.
type invocation struct {
	exec        bool // replaces this shell; retained for permission handover checks
	word        string
	args        []string
	env         []string // command-prefix assignments; empty word means assignments only
	conditional bool     // preceding &&, ||, pipe or background operator
}

// lineCommands tokenizes one shell line and returns its command positions.
// The tokenizer is deliberately small: it understands quotes, comments and
// the separators that start a new command, and leaves anything ambiguous
// unrecognised.
func lineCommands(line string) []invocation {
	return lineCommandsFromTokens(shellTokens(line))
}

func lineCommandsFromTokens(toks []string) []invocation {
	var out []invocation
	command := true
	replaces := false
	var assignments []string
	conditional := false
	flushAssignments := func() {
		if command && len(assignments) > 0 {
			out = append(out, invocation{env: assignments, conditional: conditional})
		}
		assignments = nil
	}
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		switch {
		case t == "":
			continue
		case t == ";" || t == "&&" || t == "||" || t == "|" || t == "&" || t == "(" || t == ")" || t == "{" || t == "}":
			flushAssignments()
			conditional = t == "&&" || t == "||" || t == "|" || t == "&"
			command = true
			replaces = false
			continue
		case strings.HasSuffix(t, ";") && len(t) > 1:
			toks[i] = strings.TrimSuffix(t, ";")
			i--
			command = true
			replaces = false
			continue
		case t == "then" || t == "do" || t == "else" || t == "elif":
			flushAssignments()
			command = true
			replaces = false
			continue
		case t == "if" || t == "while" || t == "until" || t == "for" || t == "case" || t == "esac" || t == "fi" || t == "done":
			continue
		case isRedirect(t):
			// The redirection target is data, not a command.
			if i+1 < len(toks) && !isSeparator(toks[i+1]) {
				i++
			}
			continue
		}
		if !command {
			continue
		}
		// Leading assignments and transparent launchers do not change which
		// program runs next.
		if assignmentWord(t) {
			assignments = append(assignments, t)
			continue
		}
		if t == "!" {
			continue
		}
		if launcherWord(t) {
			replaces = replaces || filepath.Base(t) == "exec"
			continue
		}
		end := i + 1
		for end < len(toks) && !isSeparator(toks[end]) {
			end++
		}
		out = append(out, invocation{word: t, args: toks[i+1 : end], exec: replaces, env: assignments, conditional: conditional})
		assignments = nil
		command = false
	}
	flushAssignments()
	return out
}

func isSeparator(t string) bool {
	switch t {
	case ";", "&&", "||", "|", "&", "(", ")", "{", "}":
		return true
	}
	return false
}

func isRedirect(t string) bool {
	switch t {
	case ">", ">>", "<", "<<", "<<<", ">&", "&>":
		return true
	}
	// 2>, 2>>, 1>… and &>file forms.
	if len(t) > 1 && (t[0] == '>' || t[0] == '<' || t[0] == '&') {
		return true
	}
	if len(t) > 2 && t[0] >= '0' && t[0] <= '9' && (t[1] == '>' || t[1] == '<') {
		return true
	}
	return false
}

func assignmentWord(t string) bool {
	eq := strings.IndexByte(t, '=')
	if eq <= 0 {
		return false
	}
	for i, r := range t[:eq] {
		if r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || i > 0 && r >= '0' && r <= '9' {
			continue
		}
		return false
	}
	return true
}

// launcherWord runs the next command itself; it is not the agent.
func launcherWord(t string) bool {
	switch filepath.Base(t) {
	case "exec", "command", "builtin", "nohup", "time", "sudo", "doas", "env", "\"exec\"":
		return true
	}
	return false
}

// invocationEngine maps one command position to an engine.
func invocationEngine(inv invocation, scriptPath string, dirs []string, depth int, seen map[string]bool, nonWrapper map[string]bool) (engine, source string, ok bool) {
	base := filepath.Base(inv.word)
	switch base {
	case "npx", "bunx":
		return packageInvocation(inv.args)
	case "pnpm":
		if startsWith(inv.args, "dlx") {
			return packageInvocation(inv.args[1:])
		}
		return "", "", false
	case "npm", "yarn", "bun":
		// npm exec, npm x, yarn dlx, bun x
		if len(inv.args) > 0 && (inv.args[0] == "exec" || inv.args[0] == "x" || inv.args[0] == "dlx") {
			return packageInvocation(inv.args[1:])
		}
		return "", "", false
	case "node", "nodejs", "deno":
		return nodeInvocation(inv.args)
	case "sh", "bash", "dash", "zsh", "ksh":
		return shellInvocation(inv.args, scriptPath, dirs, depth, seen, nonWrapper)
	}
	// The script may run another wrapper by name or path (including a wrapper
	// named after a catalog CLI such as claude or codex). Resolve the target
	// before falling back to the catalog name so chained wrappers are reported
	// as "chain" rather than "direct". Only regular script files are read;
	// binaries end the chain and prove nothing.
	target := resolveInvocation(inv.word, scriptPath, dirs, seen)
	if target != "" {
		// A link into an official package is the CLI itself, whatever the
		// link is called.
		if real, err := filepath.EvalSymlinks(target); err == nil {
			if spec, found := agentPackageSpec(real); found {
				return spec.Engine, "package", true
			}
		}
		if e, _, found := analyzeWrapperWithCache(target, dirs, depth+1, seen, nonWrapper); found {
			return e, "chain", true
		}
	}
	if spec, found := agentCommandSpec(base); found {
		return spec.Engine, "direct", true
	}
	return "", "", false
}

// packageInvocation finds an official package or a public command in the
// arguments of npx/bunx/pnpm dlx, skipping option flags.
func packageInvocation(args []string) (engine, source string, ok bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			continue
		}
		if strings.HasPrefix(a, "-") {
			// npx options may take a value; those we know are boolean here.
			continue
		}
		if spec, found := agentPackageSpec(a); found {
			return spec.Engine, "package", true
		}
		if spec, found := agentCommandSpec(filepath.Base(a)); found {
			return spec.Engine, "package", true
		}
		// The package spec is the first positional; later words are arguments.
		return "", "", false
	}
	return "", "", false
}

// nodeInvocation finds the script node runs and checks it for an official
// package path.
func nodeInvocation(args []string) (engine, source string, ok bool) {
	script := ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			if i+1 < len(args) {
				script = args[i+1]
			}
			break
		}
		if strings.HasPrefix(a, "-") {
			// Options that consume the next token (--require, --loader, ...)
			// are skipped together with their value when present.
			if nodeOptionTakesValue(a) && !strings.Contains(a, "=") && i+1 < len(args) {
				i++
			}
			continue
		}
		script = a
		break
	}
	if script == "" {
		return "", "", false
	}
	if spec, found := agentPackageSpec(script); found {
		return spec.Engine, "package", true
	}
	name := scriptEntrypointName(script)
	if spec, found := agentCommandSpec(name); found {
		return spec.Engine, "package", true
	}
	return "", "", false
}

func isShellCFlag(arg string) bool {
	if arg == "-c" {
		return true
	}
	if len(arg) < 2 || arg[0] != '-' || strings.HasPrefix(arg, "--") {
		return false
	}
	return strings.ContainsRune(arg[1:], 'c')
}

// shellInvocation handles sh -c '<script>' (and combined short flags like -lc) strings.
func shellInvocation(args []string, scriptPath string, dirs []string, depth int, seen map[string]bool, nonWrapper map[string]bool) (engine, source string, ok bool) {
	for i := 0; i < len(args); i++ {
		if !isShellCFlag(args[i]) || i+1 >= len(args) {
			continue
		}
		for _, line := range shellLines(args[i+1]) {
			for _, inv := range lineCommands(line) {
				if e, _, found := invocationEngine(inv, scriptPath, dirs, depth, seen, nonWrapper); found {
					return e, "chain", true
				}
			}
		}
	}
	return "", "", false
}

func nodeOptionTakesValue(a string) bool {
	name, _, hasValue := strings.Cut(a, "=")
	if hasValue {
		return false
	}
	switch name {
	case "-r", "--require", "--import", "--loader", "--experimental-loader", "--env-file",
		"--icu-data-dir", "--title", "--max-old-space-size", "--experimental-policy":
		return true
	}
	return false
}

func startsWith(list []string, first string) bool {
	return len(list) > 0 && list[0] == first
}

func isSeenInvocationPath(path string, seen map[string]bool) bool {
	if len(seen) == 0 {
		return false
	}
	if seen[path] {
		return true
	}
	if real, err := filepath.EvalSymlinks(path); err == nil && seen[real] {
		return true
	}
	return false
}

// resolveInvocation resolves a command token the way the shell would within
// the wrapper's own directory and the detected CLI directories. Paths already
// present in seen are skipped so an outer wrapper named after a catalog CLI
// (e.g. claude or codex) can resolve the next executable with that name on PATH.
func resolveInvocation(word, scriptPath string, dirs []string, seen map[string]bool) string {
	if word == "" || strings.HasPrefix(word, "-") {
		return ""
	}
	if strings.ContainsAny(word, "/\\") {
		if !filepath.IsAbs(word) {
			if scriptPath == "" {
				return ""
			}
			word = filepath.Join(filepath.Dir(scriptPath), word)
		}
		if info, err := os.Stat(word); err == nil && info.Mode().IsRegular() && info.Mode()&0111 != 0 {
			if isSeenInvocationPath(word, seen) {
				return ""
			}
			return word
		}
		return ""
	}
	candidates := dirs
	if scriptPath != "" {
		candidates = append([]string{filepath.Dir(scriptPath)}, dirs...)
	}
	for _, dir := range candidates {
		if dir == "" {
			continue
		}
		p := filepath.Join(dir, word)
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() && info.Mode()&0111 != 0 {
			if isSeenInvocationPath(p, seen) {
				continue
			}
			return p
		}
	}
	return ""
}

// --- the script's own variables ---

// scriptVars holds a wrapper's simple assignments in reading order: a line
// that is only NAME=value (optionally after export/readonly/declare/local).
// A value is kept only when it expands without running anything: literal
// text, $HOME, ~/, earlier script variables and ${NAME:-default}. A command
// substitution, an unknown variable or a second, different assignment makes
// the name unknown, and an invocation through an unknown name stays
// unrecognised rather than guessed.
type scriptVars struct {
	env            map[string]string // known launch context, below script assignments
	vals           map[string]string
	unknown        map[string]bool
	strictExternal bool // when true, ${UNSET:-default}/${UNSET-default} fails for unknown external vars
}

func newScriptVars() *scriptVars {
	return &scriptVars{vals: map[string]string{}, unknown: map[string]bool{}}
}

func (v *scriptVars) assign(line string) {
	toks := shellTokens(line)
	if len(toks) > 0 {
		switch toks[0] {
		case "export", "readonly", "declare", "typeset", "local":
			toks = toks[1:]
			for len(toks) > 0 && strings.HasPrefix(toks[0], "-") {
				toks = toks[1:]
			}
		}
	}
	if len(toks) == 0 {
		return
	}
	v.assignWords(toks)
}

func (v *scriptVars) assignWords(toks []string) {
	for _, t := range toks {
		if !assignmentWord(t) {
			return // NAME=value cmd: an environment prefix for cmd, not a variable
		}
	}
	for _, t := range toks {
		name, raw, _ := strings.Cut(t, "=")
		val, ok := v.expand(raw)
		if old, seen := v.vals[name]; !ok || v.unknown[name] || seen && old != val {
			delete(v.vals, name)
			v.unknown[name] = true
			continue
		}
		v.vals[name] = val
	}
}

// lookup is a variable's value: the script's own, else HOME from the
// environment. Other environment variables are unknown here.
func (v *scriptVars) lookup(name string) (string, bool) {
	if v.unknown[name] {
		return "", false
	}
	if val, ok := v.vals[name]; ok {
		return val, true
	}
	if val, ok := v.env[name]; ok {
		return val, true
	}
	if name == "HOME" {
		home, err := os.UserHomeDir()
		return home, err == nil && home != ""
	}
	return "", false
}

// expand expands $NAME, ${NAME}, ${NAME:-default}/${NAME-default} and a
// leading ~/ in one word; ok is false for anything else that would need the
// shell (command substitution, positional parameters, other expansions).
func (v *scriptVars) expand(word string) (string, bool) {
	if strings.Contains(word, "`") || strings.Contains(word, "$(") {
		return "", false
	}
	if strings.HasPrefix(word, "~/") {
		home, ok := v.lookup("HOME")
		if !ok {
			return "", false
		}
		word = home + word[1:]
	}
	var b strings.Builder
	for i := 0; i < len(word); {
		if word[i] != '$' {
			b.WriteByte(word[i])
			i++
			continue
		}
		i++
		if i < len(word) && word[i] == '{' {
			end := usageMatchingBrace(word, i+1)
			if end < 0 {
				return "", false
			}
			expr := word[i+1 : end]
			i = end + 1
			name, def, hasDef := expr, "", false
			if j := strings.IndexAny(expr, ":-"); j >= 0 {
				op := expr[j:]
				switch {
				case strings.HasPrefix(op, ":-"):
					name, def, hasDef = expr[:j], op[2:], true
				case strings.HasPrefix(op, "-"):
					name, def, hasDef = expr[:j], op[1:], true
				default:
					return "", false
				}
			}
			if !shellName(name) {
				return "", false
			}
			val, ok := v.lookup(name)
			if ok && (val != "" || !hasDef) {
				b.WriteString(val)
				continue
			}
			if !hasDef || (v.strictExternal && !ok) {
				return "", false
			}
			val, ok = v.expand(def)
			if !ok {
				return "", false
			}
			b.WriteString(val)
			continue
		}
		j := i
		for j < len(word) && (word[j] == '_' || word[j] >= 'a' && word[j] <= 'z' || word[j] >= 'A' && word[j] <= 'Z' || j > i && word[j] >= '0' && word[j] <= '9') {
			j++
		}
		if j == i {
			return "", false // $1, $@, $$ …
		}
		val, ok := v.lookup(word[i:j])
		if !ok {
			return "", false
		}
		b.WriteString(val)
		i = j
	}
	return b.String(), true
}

// invocation expands the command word and the arguments that expand; an
// argument that does not is kept as written.
func (v *scriptVars) invocation(inv invocation) invocation {
	if strings.Contains(inv.word, "$") {
		if w, ok := v.expand(inv.word); ok {
			inv.word = w
		}
	}
	var args []string
	for i, a := range inv.args {
		if !strings.Contains(a, "$") {
			continue
		}
		if args == nil {
			args = append([]string(nil), inv.args...)
		}
		if x, ok := v.expand(a); ok {
			args[i] = x
		}
	}
	if args != nil {
		inv.args = args
	}
	return inv
}

func shellName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		if r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || i > 0 && r >= '0' && r <= '9' {
			continue
		}
		return false
	}
	return true
}

// --- a very small shell tokenizer ---

// shellLines joins backslash continuations and drops heredoc bodies.
func shellLines(text string) []string {
	var out []string
	var pending strings.Builder
	heredoc := ""
	for _, line := range strings.Split(text, "\n") {
		if heredoc != "" {
			if strings.TrimSpace(line) == heredoc {
				heredoc = ""
			}
			continue
		}
		if i, marker := heredocMarker(line); i >= 0 {
			heredoc = marker
			line = line[:i]
		}
		if strings.HasSuffix(line, "\\") {
			pending.WriteString(strings.TrimSuffix(line, "\\"))
			pending.WriteByte(' ')
			continue
		}
		if pending.Len() > 0 {
			pending.WriteString(line)
			line = pending.String()
			pending.Reset()
		}
		out = append(out, line)
	}
	if pending.Len() > 0 {
		out = append(out, pending.String())
	}
	return out
}

// heredocMarker returns the index of a << marker and its delimiter.
func heredocMarker(line string) (int, string) {
	i := strings.Index(line, "<<")
	if i < 0 || strings.HasPrefix(line[i:], "<<<") {
		return -1, ""
	}
	rest := strings.TrimSpace(line[i+2:])
	rest = strings.TrimPrefix(rest, "-")
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return -1, ""
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return -1, ""
	}
	return i, strings.Trim(fields[0], `"'`)
}

// shellTokens splits a line into words, dropping unquoted comments. Quotes
// group words but are removed; an unterminated quote simply ends at EOL.
func shellTokens(line string) []string {
	var out []string
	var cur strings.Builder
	inWord := false
	var quote rune
	flush := func() {
		if inWord {
			out = append(out, cur.String())
			cur.Reset()
			inWord = false
		}
	}
	for _, r := range line {
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
			inWord = true
			continue
		}
		switch r {
		case '\'', '"':
			quote = r
			inWord = true
		case '#':
			if !inWord {
				flush()
				return out
			}
			cur.WriteRune(r)
		case ';', '|', '&', '(', ')':
			// Shell separators are their own tokens, so `echo x; claude` puts
			// claude back in command position.
			flush()
			out = append(out, string(r))
		case ' ', '\t', '\r':
			flush()
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	flush()
	return out
}
