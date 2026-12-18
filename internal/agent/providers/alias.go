package providers

// Login-shell aliases and functions (docs/api.md v1.21 revision). The shell is
// run exactly the way the user's terminals are: $SHELL as a login, interactive
// shell with -c and no TTY. Only the printed definitions are read; nothing in
// them is executed by Loom. A timeout or a broken shell skips this source and
// leaves PATH/wrapper detection untouched.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/agent/model"
)

var (
	aliasTimeout = 5 * time.Second // bounded; a slow rc file never blocks detection
	aliasOutput  = 1 << 20
)

const shellNamePattern = `[A-Za-z0-9_.:+-]+`

const shellDefinitionBoundary = "\x00ARGO_SHELL_DEFS\x00"
const printShellDefinitionBoundary = `command printf '\000ARGO_SHELL_DEFS\000'`

var (
	shellCommandName = regexp.MustCompile(`^` + shellNamePattern + `$`)
	aliasLine        = regexp.MustCompile(`^\s*alias\s+(` + shellNamePattern + `)=(.*)$`)
	fishAlias        = regexp.MustCompile(`^\s*alias\s+(` + shellNamePattern + `)\s+(.*)$`)
	// Match the whole shell-quoted value, including any embedded newlines.
	posixAlias = regexp.MustCompile(`(?m)^(?:alias[ \t]+)?([^=\n]+)=((?:'[^']*'|"(?:\\.|[^"\\])*"|\\.|[^'"\\\n])*)$`)
	funcBash   = regexp.MustCompile(`^(` + shellNamePattern + `)\s*\(\)\s*\{?\s*$`)
	funcZsh    = regexp.MustCompile(`^function\s+(` + shellNamePattern + `)\s*(?:\(\))?\s*\{?\s*$`)
)

var (
	aliasSystemRCFiles = []string{
		"/etc/profile",
		"/etc/bash.bashrc",
		"/etc/zshenv",
		"/etc/zprofile",
		"/etc/zshrc",
		"/etc/zsh/zshenv",
		"/etc/zsh/zprofile",
		"/etc/zsh/zshrc",
	}
	aliasUserRCFiles = []string{
		".profile",
		".bash_profile",
		".bash_login",
		".bashrc",
	}
	aliasZshRCFiles = []string{".zshenv", ".zprofile", ".zshrc", ".zlogin"}
)

func currentShell() string {
	shell := os.Getenv("SHELL")
	if shell == "" {
		return "/bin/sh"
	}
	return shell
}

func shellBase(shell string) string {
	return strings.TrimSuffix(strings.ToLower(filepath.Base(shell)), ".exe")
}

// A list can run before login PATH is ready. Both rc files and executable
// interpreters see the actual PATH even when LOOM_CLI_PATH fixes the scan dirs.
func cliEnvironmentStamp(home string) string {
	real, _ := filepath.EvalSymlinks(home)
	config := os.Getenv("XDG_CONFIG_HOME")
	// Creating config.json can create its parent directory. Only a link
	// target changes the identity beyond the configured path itself.
	var configReal string
	if config != "" {
		if target, err := filepath.EvalSymlinks(config); err == nil && target != filepath.Clean(config) {
			configReal = target
		}
	}
	return fmt.Sprintf("HOME=%q|%q|XDG_CONFIG_HOME=%q|%q|PATH=%q", home, real, config, configReal, os.Getenv("PATH"))
}

// shellRCStamp fingerprints startup selectors and known rc files. An ENV
// expression or ZDOTDIR we cannot resolve still identifies a live scan, but
// its definitions must be reread on refresh instead of reused.
func shellRCStamp(shell string) (string, bool) {
	home, _ := os.UserHomeDir()
	var b strings.Builder
	fmt.Fprintf(&b, "%q|%s", shell, cliEnvironmentStamp(home))
	if info, err := os.Stat(shell); err == nil {
		fmt.Fprintf(&b, "|%d %d", info.Size(), info.ModTime().UnixNano())
	}
	files := append([]string(nil), aliasSystemRCFiles...)
	if home != "" {
		for _, f := range aliasUserRCFiles {
			files = append(files, filepath.Join(home, f))
		}
		for _, f := range aliasZshRCFiles {
			files = append(files, filepath.Join(home, f))
		}
	}
	reusable := true
	switch shellBase(shell) {
	case "zsh":
		if zdotdir, set := os.LookupEnv("ZDOTDIR"); set {
			fmt.Fprintf(&b, "|ZDOTDIR=%q", zdotdir)
			reusable = filepath.IsAbs(zdotdir)
			if reusable && zdotdir != home {
				for _, f := range aliasZshRCFiles {
					files = append(files, zdotdir+string(filepath.Separator)+f)
				}
			}
		}
	case "fish":
		files = append(files, "/etc/fish/config.fish")
		fishBase := os.Getenv("XDG_CONFIG_HOME")
		if fishBase == "" && home != "" {
			fishBase = filepath.Join(home, ".config")
		}
		if fishBase != "" {
			files = append(files, filepath.Join(fishBase, "fish", "config.fish"))
			for _, dir := range []string{
				filepath.Join(fishBase, "fish", "conf.d"),
				filepath.Join(fishBase, "fish", "functions"),
			} {
				files = append(files, dir)
				if entries, err := os.ReadDir(dir); err == nil {
					for _, e := range entries {
						if !e.IsDir() && strings.HasSuffix(e.Name(), ".fish") {
							files = append(files, filepath.Join(dir, e.Name()))
						}
					}
				}
			}
		}
	default:
		if env := os.Getenv("ENV"); env != "" {
			fmt.Fprintf(&b, "|ENV=%q", env)
			startup, ok := shellENVPath(env, home)
			reusable = ok
			if ok {
				files = append(files, startup)
			}
		}
	}
	for _, f := range files {
		if info, err := os.Stat(f); err == nil {
			fmt.Fprintf(&b, "|%q %d %d", f, info.Size(), info.ModTime().UnixNano())
		}
	}
	return b.String(), reusable
}

// Only literal paths and HOME prefixes are resolved here. The shell owns all
// other ENV expansions, which can depend on commands or untracked variables.
func shellENVPath(env, home string) (string, bool) {
	base, tail := "", env
	if suffix, ok := strings.CutPrefix(env, "$HOME/"); ok {
		base, tail = home+"/", suffix
	} else if suffix, ok := strings.CutPrefix(env, "${HOME}/"); ok {
		base, tail = home+"/", suffix
	}
	if (base != "" && !filepath.IsAbs(home)) || strings.ContainsAny(tail, "$`\\'\"") {
		return "", false
	}
	path := base + tail
	return path, filepath.IsAbs(path)
}

func aliasCacheStamp(rcStamp string, dirs []string, configured []model.Profile) string {
	var stamp strings.Builder
	stamp.WriteString("3|" + rcStamp + "||" + strings.Join(dirs, string(filepath.ListSeparator)))
	// A declared engine can identify an otherwise opaque shell function.
	// Only these hints affect the filtered list, not the raw definitions.
	for _, p := range configured {
		if p.Alias && p.Engine != "" {
			fmt.Fprintf(&stamp, "|%q:%s", p.Command, p.Engine)
		}
	}
	return stamp.String()
}

var shellDefsCache struct {
	mu    sync.Mutex
	stamp string
	defs  shellDefinitions
}

// Group the complete script before redirecting descriptors. An alias can
// expand to multiple commands, each of which must use the same streams.
func shellCommandGroup(shell, command string) string {
	if shellBase(shell) == "fish" {
		return "begin\n" + command + "\nend"
	}
	return "{\n" + command + "\n}"
}

var fishSingleQuoteReplacer = strings.NewReplacer(`\`, `\\`, `'`, `\'`)

// shellQuoteFor quotes s as a single shell word for shell. Unlike POSIX shells,
// fish interprets \\ and \' as escape sequences inside single-quoted strings.
func shellQuoteFor(shell, s string) string {
	if shellBase(shell) == "fish" {
		return "'" + fishSingleQuoteReplacer.Replace(s) + "'"
	}
	return shellQuote(s)
}

// Login scripts can change the working directory. Restore it without
// invoking a function or alias named cd.
func shellWorkingDir(shell, dir string) string {
	if !filepath.IsAbs(dir) {
		return ""
	}
	cd := "command cd "
	switch shellBase(shell) {
	case "fish", "zsh":
		cd = "builtin cd "
	}
	return cd + shellQuoteFor(shell, dir) + " || exit 1\n"
}

// LoginShellCommandIn keeps interactive launches in the selected workspace.
func LoginShellCommandIn(dir string, argv []string, env ...string) []string {
	cmd := LoginShellCommand(argv, env...)
	cmd[2] = shellWorkingDir(cmd[0], dir) + cmd[2]
	return cmd
}

// LoginShellCommand starts only shell aliases/functions. Discovery may be
// stale or the login environment may differ. Check the definition in the
// shell that will expand the bare word, before it can fall through to PATH.
func LoginShellCommand(argv []string, env ...string) []string {
	shell := currentShell()
	if len(argv) == 0 || !shellCommandName.MatchString(argv[0]) {
		return []string{shell, "-ilc", "echo 'Argo: invalid alias name' >&2; exit 127"}
	}
	name := argv[0]
	missing := "echo 'Argo: no alias or function named " + name + "' >&2; exit 127"
	var command strings.Builder
	switch shellBase(shell) {
	case "fish":
		// Fish implements aliases as functions.
		fmt.Fprintf(&command, "functions -q -- '%s'; or begin; %s; end", name, missing)
	case "bash":
		fmt.Fprintf(&command, `case "$(builtin type -t -- '%s')" in alias|function) ;; *) %s ;; esac`, name, missing)
	case "zsh":
		fmt.Fprintf(&command, `case "$(builtin whence -w -- '%s')" in *': alias'|*': function') ;; *) %s ;; esac`, name, missing)
	default:
		// dash has no type -t or typeset -f. command -v alone would also
		// accept builtins as functions.
		fmt.Fprintf(&command, `case "$(LC_ALL=C command -V -- '%[1]s' 2>/dev/null)" in
  '%[1]s is a shell function'|'%[1]s is a function'*) ;;
  '%[1]s is an alias for '*|'%[1]s is aliased to '*) ;;
  *) %[2]s ;;
esac`, name, missing)
	}
	command.WriteByte('\n')
	// Reapply a declared home after login. Exit on failure: "&&" would
	// guard only the first command of a multi-command alias.
	for _, entry := range env {
		command.WriteString("export " + shellQuoteFor(shell, entry) + " || exit 1\n")
	}
	command.WriteString(name)
	for _, arg := range argv[1:] {
		command.WriteByte(' ')
		command.WriteString(shellQuoteFor(shell, arg))
	}
	return []string{shell, "-ilc", command.String()}
}

// discoverShellCLIs lists the aliases and functions that point at an agent or
// a recognised wrapper. The second result is a human-readable reason when
// this source was skipped; it never affects the other sources.
func discoverShellCLIs(dirs []string) ([]CLI, string) {
	return discoverShellCLIsCached(currentShell(), "", dirs, true, nil)
}

// discoverShellCLIsCached reuses parsed shellDefinitions in memory while the
// shell and its rc files have not changed, re-evaluating them against dirs
// without spawning another login shell. Errors and timeouts are never cached.
func discoverShellCLIsCached(shell, stamp string, dirs []string, force bool, configured []model.Profile) ([]CLI, string) {
	if stamp != "" && !force {
		shellDefsCache.mu.Lock()
		if shellDefsCache.stamp == stamp {
			defs := shellDefsCache.defs
			shellDefsCache.mu.Unlock()
			return aliasCLIsFromDefs(defs, dirs, configured), ""
		}
		shellDefsCache.mu.Unlock()
	}
	out, err := readShellDefinitions(shell)
	if err != nil {
		return nil, err.Error()
	}
	if stamp != "" {
		shellDefsCache.mu.Lock()
		shellDefsCache.stamp = stamp
		shellDefsCache.defs = out
		shellDefsCache.mu.Unlock()
	}
	return aliasCLIsFromDefs(out, dirs, configured), ""
}

func aliasCLIsFromDefs(out shellDefinitions, dirs []string, configured []model.Profile) []CLI {
	engineByName := map[string]string{}
	nonWrapper := map[string]bool{}
	for _, a := range out.aliases {
		// A shell alias shadows a function even when it runs a non-agent.
		engineByName[a.name] = aliasEngineFromShellText(a.value, dirs, nonWrapper)
	}
	for _, f := range out.functions {
		if _, shadowed := engineByName[f.name]; !shadowed {
			engineByName[f.name] = aliasEngineFromShellText(f.body, dirs, nonWrapper)
		}
	}
	// Configuration may supply the engine, never the existence of the name.
	for _, p := range configured {
		if engine, defined := engineByName[p.Command]; p.Alias && defined && engine == "" {
			engineByName[p.Command] = p.Engine
		}
	}
	names := make([]string, 0, len(engineByName))
	for name, engine := range engineByName {
		if engine != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	list := make([]CLI, 0, len(names))
	for _, name := range names {
		list = append(list, CLI{Name: name, Engine: engineByName[name], Command: name, Available: true, Source: "alias", Alias: true})
	}
	return list
}

type shellAlias struct{ name, value string }
type shellFunction struct{ name, body string }

type shellDefinitions struct {
	aliases   []shellAlias
	functions []shellFunction
}

// readShellDefinitions runs `<shell> -ilc` with a bounded output and timeout.
// Bash/Zsh print aliases and functions; fish prints aliases and functions;
// other shells get the portable forms that exist.
func readShellDefinitions(shell string) (shellDefinitions, error) {
	script := "alias; declare -f 2>/dev/null; typeset -f 2>/dev/null"
	builtin := ""
	switch shellBase(shell) {
	case "fish":
		script = "alias; functions"
	case "bash", "zsh":
		builtin = "builtin "
	case "sh", "dash", "ksh", "mksh", "ash":
		builtin = "command "
	}
	if builtin != "" {
		// Some shells list aliases as assignments. Isolate both listings
		// from rc output and from one another, including multiline values.
		script = printShellDefinitionBoundary + "; " + builtin + "alias; " + printShellDefinitionBoundary +
			"; " + builtin + "typeset -f 2>/dev/null || :; " + printShellDefinitionBoundary
	}
	ctx, cancel := context.WithTimeout(context.Background(), aliasTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, "-ilc", script)
	cmd.Dir, _ = os.UserHomeDir()
	cmd.Stdin = nil // /dev/null: never wait for terminal input
	var out limitedBuffer
	out.limit = aliasOutput
	cmd.Stdout = &out
	cmd.Stderr = nil // rc-file chatter is not definition output
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return shellDefinitions{}, errors.New("读取登录 shell 的 alias 超时")
	}
	// A non-zero exit still leaves whatever alias printed; only a shell that
	// could not start at all has nothing to offer.
	if err != nil && len(bytes.TrimSpace(out.buf.Bytes())) == 0 {
		return shellDefinitions{}, err
	}
	if builtin != "" {
		parts := strings.SplitN(out.String(), shellDefinitionBoundary, 4)
		if len(parts) != 4 {
			return shellDefinitions{}, errors.New("登录 shell 未完整输出 alias 定义")
		}
		defs := shellDefinitions{functions: parseShellDefinitions(parts[2]).functions}
		for _, m := range posixAlias.FindAllStringSubmatch(parts[1], -1) {
			if words := shellWords(m[2]); len(words) == 1 && shellCommandName.MatchString(m[1]) {
				defs.aliases = append(defs.aliases, shellAlias{name: m[1], value: words[0]})
			}
		}
		return defs, nil
	}
	return parseShellDefinitions(out.String()), nil
}

// parseShellDefinitions reads the alias and declare -f output.
func parseShellDefinitions(text string) shellDefinitions {
	var defs shellDefinitions
	lines := strings.Split(text, "\n")
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if m := aliasLine.FindStringSubmatch(line); m != nil {
			defs.aliases = append(defs.aliases, shellAlias{name: m[1], value: trimAliasValue(m[2])})
			continue
		}
		if m := fishAlias.FindStringSubmatch(line); m != nil {
			defs.aliases = append(defs.aliases, shellAlias{name: m[1], value: trimAliasValue(m[2])})
			continue
		}
		name := ""
		if m := funcZsh.FindStringSubmatch(line); m != nil {
			name = m[1]
		} else if m := funcBash.FindStringSubmatch(line); m != nil {
			name = m[1]
		}
		if name == "" {
			continue
		}
		// The body runs until a closing brace line. The declaration line may
		// already carry the opening brace.
		var body strings.Builder
		for i++; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) == "}" {
				break
			}
			body.WriteString(lines[i])
			body.WriteByte('\n')
		}
		defs.functions = append(defs.functions, shellFunction{name: name, body: body.String()})
	}
	return defs
}

// trimAliasValue removes the shell's quoting around `alias n=<value>`.
func trimAliasValue(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 && (v[0] == '\'' && v[len(v)-1] == '\'' || v[0] == '"' && v[len(v)-1] == '"') {
		v = v[1 : len(v)-1]
	}
	return v
}

// engineFromShellText scans alias/function text for an agent invocation.
func engineFromShellText(text string, dirs []string) string {
	return aliasEngineFromShellText(text, dirs, nil)
}

func aliasEngineFromShellText(text string, dirs []string, nonWrapper map[string]bool) string {
	for _, line := range shellLines(text) {
		for _, inv := range lineCommands(line) {
			if e, _, ok := invocationEngine(inv, "", dirs, 0, map[string]bool{}, nonWrapper); ok {
				return e
			}
		}
	}
	return ""
}
