package providers

import (
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"loom/internal/binname"
)

// loopBody finds where a loop's body starts; pollSleep a sleep inside it.
var (
	loopBody  = regexp.MustCompile(`(?:;|\n)\s*do\s`)
	pollSleep = regexp.MustCompile(`(?:\bdo|;|&&|\n)\s*sleep\s+[0-9.]+`)
)

// describeCommand turns a shell command an agent runs into what it is doing:
// "跑测试 ./internal/tui", "读 dashboard.go", "搜 SyncFocus". Setup such as cd,
// export or env assignments is dropped; a command it does not recognize keeps
// its own text after "$ ".
func describeCommand(command string) string {
	command = strings.TrimSpace(joinContinued(command))
	full := command
	multi := strings.Contains(command, "\n")
	if multi {
		command, _, _ = strings.Cut(command, "\n")
	}
	segment, words := firstAction(command)
	if len(words) == 0 {
		return ""
	}
	if text := knownCommand(words); text != "" {
		return text
	}
	// A loop that waits for workers one by one says so; one that sleeps
	// between checks polls for something (EX1-02).
	if loopWords[words[0]] {
		if at := loopBody.FindStringIndex(full); at != nil {
			if inner := describeCommand(full[at[1]:]); strings.HasPrefix(inner, "等 worker") || strings.HasPrefix(inner, "等任一 worker") {
				return inner
			}
		}
		if pollSleep.MatchString(full) {
			return "轮询等待"
		}
	}
	if multi {
		return "$ " + segment + " …"
	}
	return "$ " + segment
}

// firstAction returns the first segment of a command line that does real
// work, skipping cd, export, source, set and similar setup: its text as
// written and its words without quotes.
func firstAction(command string) (string, []string) {
	for _, segment := range splitCommands(command) {
		words, _ := unwrapCommand(shellWords(segment))
		if len(words) == 0 || setupCommands[words[0]] {
			continue
		}
		return segment, words
	}
	return "", nil
}

// commandWords is a segment's words without leading assignments and
// wrappers such as sudo, env, flock or timeout: the command and its
// arguments.
func commandWords(segment string) []string {
	words, _ := unwrapCommand(shellWords(segment))
	return words
}

// splitCommands splits a command line at ;, &&, || and | outside quotes.
func splitCommands(command string) []string {
	var parts []string
	var quote byte
	start, depth := 0, 0
	for i := 0; i < len(command); i++ {
		c := command[i]
		switch {
		case quote == 0 && c == '$' && i+1 < len(command) && command[i+1] == '(':
			depth++
			i++
		case quote == 0 && depth > 0 && c == ')':
			depth--
		case depth > 0:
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
		case c == ';' || c == '|' || c == '&':
			if part := strings.TrimSpace(command[start:i]); part != "" {
				parts = append(parts, part)
			}
			for i+1 < len(command) && (command[i+1] == '|' || command[i+1] == '&') {
				i++
			}
			start = i + 1
		}
	}
	if part := strings.TrimSpace(command[start:]); part != "" {
		parts = append(parts, part)
	}
	return parts
}

// shellWords splits a segment into words, removing quotes; it is enough to
// read command names and arguments, not a full shell parser.
func shellWords(s string) []string {
	var words []string
	var b strings.Builder
	var quote byte
	in, depth := false, 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote == 0 && c == '$' && i+1 < len(s) && s[i+1] == '(':
			depth++
			b.WriteString("$(")
			i++
			in = true
		case quote == 0 && depth > 0 && c == ')':
			depth--
			b.WriteByte(c)
		case depth > 0:
			b.WriteByte(c) // a command substitution stays one word
		case quote != 0:
			if c == quote {
				quote = 0
			} else if c == '\\' && quote == '"' && i+1 < len(s) {
				i++
				b.WriteByte(s[i])
			} else {
				b.WriteByte(c)
			}
		case c == '\'' || c == '"':
			quote, in = c, true
		case c == ' ' || c == '\t':
			if in {
				words = append(words, b.String())
				b.Reset()
				in = false
			}
		default:
			if c == '\\' && i+1 < len(s) {
				i++
				c = s[i]
			}
			b.WriteByte(c)
			in = true
		}
	}
	if in {
		words = append(words, b.String())
	}
	return words
}

// args returns the words after the command that are not flags.
func args(words []string) []string {
	var out []string
	for _, w := range words {
		if !strings.HasPrefix(w, "-") && !strings.HasPrefix(w, "<") && !strings.HasPrefix(w, ">") && !strings.HasPrefix(w, "2>") {
			out = append(out, w)
		}
	}
	return out
}

func withTarget(verb string, target string) string {
	if target = strings.TrimSpace(target); target == "" || target == "." || target == "./..." {
		return verb
	}
	return verb + " " + target
}

func baseNames(paths []string) string {
	var names []string
	for _, p := range paths {
		if strings.ContainsAny(p, "*?$") && !strings.Contains(p, "/") {
			names = append(names, p)
			continue
		}
		names = append(names, filepath.Base(p))
	}
	return countMore(firstOr(names), len(names))
}

func firstOr(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

// DiscardStep is how a command that puts working-tree files back to HEAD is
// described; loomd's checkout watch looks for it (BG67-02).
const DiscardStep = "撤销改动"

func discardStep(target string) string {
	if target == "" {
		return DiscardStep
	}
	return DiscardStep + " " + target
}

// looksLikePath tells a `git checkout` path from a branch name without
// looking at the disk: ".", a relative path, a glob, or a file extension
// with a letter (v1.2 stays a branch).
func looksLikePath(w string) bool {
	if w == "." || w == ".." || strings.HasPrefix(w, "./") || strings.HasPrefix(w, "../") || strings.ContainsAny(w, "*?[") {
		return true
	}
	ext := filepath.Ext(w)
	return len(ext) > 1 && len(ext) <= 6 && strings.ContainsAny(ext[1:2], "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ")
}

// gitSubcommand drops git's global options (-C dir, -c key=value,
// --no-pager …), returning the subcommand and its arguments.
func gitSubcommand(words []string) []string {
	for len(words) > 0 && strings.HasPrefix(words[0], "-") {
		if (words[0] == "-C" || words[0] == "-c") && len(words) > 1 {
			words = words[1:]
		}
		words = words[1:]
	}
	return words
}

func knownCommand(words []string) string {
	name := filepath.Base(words[0])
	rest := words[1:]
	if target := redirectTarget(rest); target != "" && (name == "cat" || name == "tee" || name == "echo" || name == "printf") {
		return "写 " + filepath.Base(target)
	}
	if name == "tee" {
		if files := args(rest); len(files) > 0 {
			return "写 " + baseNames(files)
		}
	}
	sub := firstOr(args(rest))
	switch name {
	case "go":
		switch sub {
		case "test":
			return withTarget("跑测试", firstOr(args(rest[1:])))
		case "build", "install":
			return "编译"
		case "vet":
			return "检查代码"
		case "run":
			if target := firstOr(args(rest[1:])); strings.Contains(target, "staticcheck") || strings.Contains(target, "lint") {
				return "检查代码"
			}
			return "运行程序"
		case "mod", "get":
			return "整理依赖"
		}
	case "pytest", "jest", "vitest":
		return withTarget("跑测试", firstOr(args(rest)))
	case "cargo", "npm", "pnpm", "yarn", "make", "bazel", "mvn", "gradle":
		switch {
		case strings.Contains(sub, "test") || sub == "check":
			return withTarget("跑测试", firstOr(args(rest)[1:]))
		case sub == "" || strings.Contains(sub, "build") || sub == "install" || sub == "ci":
			return "编译"
		case strings.Contains(sub, "lint") || sub == "vet" || sub == "clippy":
			return "检查代码"
		}
	case "gofmt", "goimports", "prettier", "black":
		return "格式化代码"
	case "staticcheck", "golangci-lint", "eslint", "ruff", "mypy", "tsc", "shellcheck":
		return "检查代码"
	case "cat", "head", "tail", "less", "bat", "wc", "nl", "od", "xxd", "file", "stat":
		if files := args(rest); len(files) > 0 {
			return "读 " + baseNames(files)
		}
	case "sed":
		if len(rest) > 0 && (rest[0] == "-n" || strings.HasPrefix(rest[0], "-n")) {
			if files := args(rest); len(files) > 1 {
				return "读 " + baseNames(files[1:])
			}
		}
		if len(rest) > 0 && strings.HasPrefix(rest[0], "-i") {
			if files := args(rest); len(files) > 1 {
				return "改 " + baseNames(files[1:])
			}
		}
	case "grep", "rg", "ag", "ack", "egrep", "fgrep":
		if pattern := firstOr(args(rest)); pattern != "" {
			return "搜 " + pattern
		}
		return "搜索"
	case "find", "fd", "ls", "tree", "du":
		return withTarget("看目录", filepath.Base(firstOr(args(rest))))
	case "git":
		rest = gitSubcommand(rest)
		sub = firstOr(rest)
		switch sub {
		case "status", "diff", "log", "show", "blame", "branch":
			return "看 git " + sub
		case "checkout", "switch":
			// FT33-04: in a shared checkout these change every Agent's files.
			if i := slices.Index(rest, "--"); i >= 0 {
				return discardStep(firstOr(rest[i+1:]))
			}
			targets := args(rest[1:])
			// BG67-02: `git checkout <tree-ish> <path>…` or a lone path.
			if sub == "checkout" && len(targets) > 1 {
				return discardStep(targets[1])
			}
			if sub == "checkout" && len(targets) == 1 && looksLikePath(targets[0]) {
				return discardStep(targets[0])
			}
			return withTarget("切分支", firstOr(targets))
		case "restore":
			targets := args(rest[1:])
			if slices.ContainsFunc(rest[1:], func(w string) bool { return w == "--staged" || w == "-S" }) && !slices.ContainsFunc(rest[1:], func(w string) bool { return w == "--worktree" || w == "-W" }) {
				return withTarget("取消暂存", firstOr(targets))
			}
			return discardStep(firstOr(targets))
		case "stash":
			switch firstOr(args(rest[1:])) {
			case "pop", "apply":
				return "取回暂存"
			case "list", "show":
				return "看 git stash"
			}
			return "暂存改动"
		case "reset":
			return "重置"
		case "":
		default:
			return "git " + sub
		}
	case "curl", "wget", "http":
		for _, w := range args(rest) {
			if u, err := url.Parse(w); err == nil && u.Host != "" {
				return "请求 " + u.Host
			}
		}
		return "请求网络"
	case "ssh":
		return sshText(rest)
	case "bash", "sh", "zsh":
		// bash -lc 'script' does what its script does.
		for i, w := range rest {
			if strings.HasPrefix(w, "-") && strings.HasSuffix(w, "c") && i+1 < len(rest) {
				if text := describeCommand(rest[i+1]); text != "" {
					return text
				}
				break
			}
		}
		if target := firstOr(args(rest)); target != "" {
			return "跑脚本 " + filepath.Base(target)
		}
		return "跑脚本"
	case "python", "python3", "node", "ruby", "perl":
		if target := firstOr(args(rest)); target != "" {
			return "跑脚本 " + filepath.Base(target)
		}
		return "跑脚本"
	case "sleep":
		if d := sleepFor(rest); d > 0 {
			return "等待 " + spanText(d)
		}
		return "等待"
	case "strace", "perf", "pprof", "ltrace":
		return "性能采样"
	case "ps", "top", "htop", "pgrep", "lsof", "free", "uptime", "nproc":
		return "看进程"
	case "kill", "pkill", "killall":
		return "结束进程"
	case "cp", "mv", "ln":
		if files := args(rest); len(files) > 0 {
			return name + " " + filepath.Base(files[0])
		}
	case "rm", "touch", "chmod", "tar", "unzip":
		if files := args(rest); len(files) > 0 {
			return name + " " + baseNames(files)
		}
	case "tmux":
		return "操作 tmux"
	case "docker", "kubectl":
		return withTarget(name, sub)
	case binname.Name, binname.Legacy, "agentdesk":
		if w, ok := taskWaitOf(words); ok {
			return w.text()
		}
	case "codex":
		if sub == "exec" {
			return "交给 Codex 执行"
		}
	default:
		if text, _, ok := classifyCLIRule(name, rest); ok {
			return text
		}
	}
	if strings.HasSuffix(name, "-task") {
		if w, ok := taskWaitOf(words); ok {
			return w.text()
		}
		return withTarget(name, sub) // fake-task start
	}
	return ""
}

// redirectTarget is the file a command writes with > or >>, or "".
func redirectTarget(words []string) string {
	for i, w := range words {
		switch {
		case w == ">" || w == ">>":
			if i+1 < len(words) {
				return words[i+1]
			}
		case strings.HasPrefix(w, ">>") && len(w) > 2:
			return w[2:]
		case strings.HasPrefix(w, ">") && len(w) > 1 && w[1] != '&':
			return w[1:]
		}
	}
	return ""
}

// Command effects (FT4-02): commands that act outside the machine or cannot
// be undone. The rules are a short allowlist; everything else is no effect.
const (
	effectExternal    = "external"
	effectDestructive = "destructive"
)

// effect is what a command does beyond its working tree: Kind is
// effectExternal or effectDestructive, What says it in a few words.
type effect struct {
	Kind string
	What string
}

// commandEffects is the strongest effect of any command in a shell command
// line, every line and segment included (a push after `cd x &&` counts),
// with `bash -c` scripts read through.
func commandEffects(command string) effect {
	var out effect
	sc := &scope{vars: map[string]string{}}
	for _, line := range commandLines(command) {
		for _, segment := range splitCommands(line) {
			sc.note(shellWords(segment))
			e := commandEffect(commandWords(segment), sc)
			if e.Kind == effectDestructive {
				return e
			}
			if out.Kind == "" {
				out = e
			}
		}
	}
	return out
}

// heredoc finds a here-document operator: <<EOF, <<'EOF', <<"EOF", <<-EOF.
var heredoc = regexp.MustCompile(`<<(-?)\s*(?:'([^']+)'|"([^"]+)"|\\?([A-Za-z_][A-Za-z0-9_]*))`)

// commandLines is a script's lines without here-document bodies, which are
// data (a file's text, a Python program), not commands.
func commandLines(script string) []string {
	var out []string
	var ends []string
	strip := false
	for _, line := range strings.Split(script, "\n") {
		if len(ends) > 0 {
			check := line
			if strip {
				check = strings.TrimLeft(line, "\t")
			}
			if check == ends[0] {
				ends = ends[1:]
			}
			continue
		}
		out = append(out, line)
		for _, m := range heredoc.FindAllStringSubmatch(line, -1) {
			strip = m[1] == "-"
			ends = append(ends, m[2]+m[3]+m[4])
		}
	}
	return out
}

// scope is what earlier segments of a command line said about paths: the
// directory a cd went to and variables set to a path, so `T=$(mktemp -d)`
// then `rm -rf $T` is known to delete a temporary directory. "" is unknown.
type scope struct {
	dir  string
	vars map[string]string
}

func (sc *scope) note(words []string) {
	if len(words) > 0 && (words[0] == "export" || words[0] == "local" || words[0] == "readonly") {
		words = words[1:]
	}
	for len(words) > 0 {
		name, value, ok := strings.Cut(words[0], "=")
		if !ok || name == "" || strings.ContainsAny(name, "$-/") {
			break
		}
		if call, ok := strings.CutPrefix(value, "$(mktemp"); ok {
			// An absolute template (or -p dir) is where it creates the
			// file; without one it is the temporary directory.
			value = filepath.Join(os.TempDir(), "mktemp")
			for _, f := range strings.Fields(strings.TrimSuffix(call, ")")) {
				if filepath.IsAbs(f) {
					value = f
				}
			}
		}
		sc.vars[name] = sc.path(value)
		words = words[1:]
	}
	if len(words) == 2 && (words[0] == "cd" || words[0] == "pushd") {
		sc.dir = sc.path(words[1])
	}
}

// path is p with known variables expanded and made absolute, or "" when it
// still depends on something unknown.
func (sc *scope) path(p string) string {
	for name, value := range sc.vars {
		if value != "" {
			p = strings.ReplaceAll(strings.ReplaceAll(p, "${"+name+"}", value), "$"+name, value)
		}
	}
	if strings.ContainsAny(p, "$`~") || p == "" {
		return ""
	}
	if !filepath.IsAbs(p) {
		if sc.dir == "" {
			return ""
		}
		p = filepath.Join(sc.dir, p)
	}
	return p
}

// commandEffect classifies one command's words (wrappers already removed);
// sc may be nil. Asking a command for its help does nothing.
func commandEffect(words []string, sc *scope) effect {
	if len(words) == 0 || slices.Contains(words, "--help") || slices.Contains(words, "-h") || len(words) > 1 && words[1] == "help" {
		return effect{}
	}
	name, rest := filepath.Base(words[0]), words[1:]
	switch name {
	case "git":
		return gitEffect(rest)
	case "rm":
		return rmEffect(rest, sc)
	case "gh", "glab":
		sub := args(rest)
		if len(sub) >= 2 && (sub[0] == "pr" || sub[0] == "mr") {
			switch sub[1] {
			case "create":
				return effect{effectExternal, "创建 MR"}
			case "merge":
				return effect{effectExternal, "合并 MR"}
			}
		}
	case "curl", "wget":
		if writesRemote(rest) && !loopbackOnly(rest) {
			return effect{effectExternal, "向网络发送数据"}
		}
	case "bash", "sh", "zsh":
		for i, w := range rest {
			if strings.HasPrefix(w, "-") && strings.HasSuffix(w, "c") && i+1 < len(rest) {
				return commandEffects(rest[i+1])
			}
		}
	default:
		return cliRuleEffect(name, rest)
	}
	return effect{}
}

// gitSub skips git's global options (-C dir, -c key=value, --git-dir=…) and
// returns the subcommand and its arguments.
func gitSub(words []string) (string, []string) {
	for i := 0; i < len(words); i++ {
		w := words[i]
		switch {
		case w == "-C" || w == "-c" || w == "--git-dir" || w == "--work-tree" || w == "--namespace":
			i++
		case strings.HasPrefix(w, "-"):
		default:
			return w, words[i+1:]
		}
	}
	return "", nil
}

// hasFlag reports a long flag (also as --flag=value) or a short letter, alone
// or bundled (-fd).
func hasFlag(words []string, long string, short byte) bool {
	for _, w := range words {
		if w == "--" {
			return false
		}
		if long != "" && (w == long || strings.HasPrefix(w, long+"=")) {
			return true
		}
		if short != 0 && len(w) > 1 && w[0] == '-' && w[1] != '-' && strings.IndexByte(w[1:], short) >= 0 {
			return true
		}
	}
	return false
}

func gitEffect(words []string) effect {
	sub, rest := gitSub(words)
	switch sub {
	case "push":
		for _, w := range args(rest) {
			if strings.HasPrefix(w, "+") {
				return effect{effectDestructive, "强制推送"}
			}
			if strings.HasPrefix(w, ":") && len(w) > 1 {
				return effect{effectDestructive, "删除远端分支"}
			}
		}
		switch {
		case hasFlag(rest, "--force", 'f'), hasFlag(rest, "--force-with-lease", 0), hasFlag(rest, "--mirror", 0):
			return effect{effectDestructive, "强制推送"}
		case hasFlag(rest, "--delete", 'd'):
			return effect{effectDestructive, "删除远端分支"}
		}
		return effect{effectExternal, "推送到远端"}
	case "reset":
		if hasFlag(rest, "--hard", 0) {
			return effect{effectDestructive, "丢弃本地改动"}
		}
	case "clean":
		if hasFlag(rest, "--force", 'f') {
			return effect{effectDestructive, "删除未跟踪文件"}
		}
	case "checkout":
		for i, w := range rest {
			if w == "--" && i+1 < len(rest) || w == "." {
				return effect{effectDestructive, "丢弃文件改动"}
			}
		}
	case "branch":
		if hasFlag(rest, "", 'D') || hasFlag(rest, "--delete", 'd') && hasFlag(rest, "--force", 'f') {
			return effect{effectDestructive, "强删分支"}
		}
	case "worktree":
		if a := args(rest); len(a) > 0 && a[0] == "remove" && hasFlag(rest, "--force", 'f') {
			return effect{effectDestructive, "强删工作树"}
		}
	}
	return effect{}
}

// rmEffect: a recursive rm whose targets are not all under a temporary
// directory.
func rmEffect(words []string, sc *scope) effect {
	if !hasFlag(words, "--recursive", 'r') && !hasFlag(words, "", 'R') {
		return effect{}
	}
	targets := args(words)
	for _, t := range targets {
		if sc != nil && !strings.ContainsAny(t, "*?[") {
			if p := sc.path(t); p != "" {
				t = p
			}
		}
		if !underTemp(t) {
			return effect{effectDestructive, "递归删除"}
		}
	}
	return effect{}
}

// tempRoots are directories whose contents are scratch by convention.
var tempRoots = []string{"/tmp", "/private/tmp", "/var/folders", "/private/var/folders"}

func underTemp(path string) bool {
	// A variable or a glob names something inside the literal directory
	// before it (/tmp/x-* is inside /tmp).
	inside := false
	if i := strings.IndexAny(path, "$`*?["); i >= 0 {
		path, inside = filepath.Dir(path[:i]+"x"), true
	}
	if !filepath.IsAbs(path) || strings.Contains(path, "..") {
		return false
	}
	path = filepath.Clean(path)
	for _, root := range append(tempRoots, filepath.Clean(os.TempDir())) {
		if root != "/" && (strings.HasPrefix(path, root+"/") || inside && path == root) {
			return true
		}
	}
	return false
}

// loopbackOnly: every URL of a curl or wget names this machine.
func loopbackOnly(words []string) bool {
	n := 0
	for _, w := range args(words) {
		m := urlArgHost.FindStringSubmatch(w)
		if m == nil {
			continue
		}
		if host := m[1]; host != "localhost" && host != "[::1]" && !strings.HasPrefix(host, "127.") {
			return false
		}
		n++
	}
	return n > 0
}

// urlArgHost is the host of a URL argument, with or without a scheme
// (localhost:8080/x); the port may be a variable.
var urlArgHost = regexp.MustCompile(`^(?:https?://)?(localhost|\[::1\]|[0-9]{1,3}(?:\.[0-9]{1,3}){3}|[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+)(?:[:/]|$)`)

// writesRemote: a curl or wget that sends a body or uses a writing method.
func writesRemote(words []string) bool {
	for i, w := range words {
		method := ""
		switch {
		case w == "-X" || w == "--request" || w == "--method":
			if i+1 < len(words) {
				method = words[i+1]
			}
		case strings.HasPrefix(w, "-X"):
			method = w[2:]
		case strings.HasPrefix(w, "--request=") || strings.HasPrefix(w, "--method="):
			_, method, _ = strings.Cut(w, "=")
		case w == "-d" || strings.HasPrefix(w, "--data") || w == "-F" || strings.HasPrefix(w, "--form") || w == "--json" || w == "-T" || w == "--upload-file" || strings.HasPrefix(w, "--post-"):
			return true
		case strings.HasPrefix(w, "-d") && len(w) > 2 && w[1] != '-':
			return true // -d'{"a":1}'
		}
		switch strings.ToUpper(method) {
		case "POST", "PUT", "PATCH", "DELETE":
			return true
		}
	}
	return false
}

// Secret-looking parts of a command line, masked before the command is shown
// anywhere (FT4-01): values of secret-named flags and variables,
// Authorization headers, URL credentials and well-known token formats.
var (
	secretAssign = regexp.MustCompile(`(?i)((?:--?[a-z0-9-]*(?:token|secret|password|passwd|api-?key|access-?key|cookie|credential)[a-z0-9-]*[= ])|(?:\b[A-Z0-9_]*(?:TOKEN|SECRET|PASSWORD|PASSWD|API_?KEY|ACCESS_?KEY|COOKIE|CREDENTIAL)[A-Z0-9_]*=))("[^"]*"|'[^']*'|\S+)`)
	secretHeader = regexp.MustCompile(`(?i)((?:authorization|x-[a-z-]*(?:token|key|secret)[a-z-]*|cookie)\s*:\s*(?:(?:bearer|basic|token)\s+)?)[^\s'"]+`)
	secretURL    = regexp.MustCompile(`(://)[^/\s:@'"]+:[^/\s@'"]+@`)
	secretToken  = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|glpat-[A-Za-z0-9_-]{16,}|xox[abprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]*)`)
	secretOpaque = regexp.MustCompile(`[A-Za-z0-9+/_=-]{40,}`)
	assignName   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
)

// redactCommand masks the secret-looking parts of a command line. Long hex
// strings (commit ids) stay; other long opaque strings with letters and
// digits are masked.
func redactCommand(s string) string {
	s = secretAssign.ReplaceAllString(s, "${1}***")
	s = secretHeader.ReplaceAllString(s, "${1}***")
	s = secretURL.ReplaceAllString(s, "${1}***@")
	s = secretToken.ReplaceAllString(s, "***")
	return secretOpaque.ReplaceAllStringFunc(s, func(w string) string {
		name := ""
		if m := assignName.FindString(w); m != "" {
			name, w = m, w[len(m):] // REF=<commit id>: judge the value
		}
		if strings.Trim(w, "0123456789abcdefABCDEF") == "" || strings.Contains(w, "/") || len(w) < 40 {
			return name + w // a commit id, a path, or short
		}
		if strings.IndexFunc(w, func(r rune) bool { return r >= '0' && r <= '9' }) < 0 {
			return name + w
		}
		return name + "***"
	})
}
