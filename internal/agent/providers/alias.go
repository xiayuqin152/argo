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
)

var (
	aliasTimeout = 5 * time.Second // bounded; a slow rc file never blocks detection
	aliasOutput  = 1 << 20
)

const shellNamePattern = `[A-Za-z0-9_.:+-]+`

var (
	shellCommandName = regexp.MustCompile(`^` + shellNamePattern + `$`)
	aliasLine        = regexp.MustCompile(`^\s*alias\s+(` + shellNamePattern + `)=(.*)$`)
	fishAlias        = regexp.MustCompile(`^\s*alias\s+(` + shellNamePattern + `)\s+(.*)$`)
	funcBash         = regexp.MustCompile(`^(` + shellNamePattern + `)\s*\(\)\s*\{?\s*$`)
	funcZsh          = regexp.MustCompile(`^function\s+(` + shellNamePattern + `)\s*(?:\(\))?\s*\{?\s*$`)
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
		".zshenv",
		".zprofile",
		".zshrc",
		".zlogin",
	}
)

func currentShell() string {
	shell := os.Getenv("SHELL")
	if shell == "" {
		return "/bin/sh"
	}
	return shell
}

// shellRCStamp fingerprints the login shell binary and its system/user rc
// files (matching loginenv, plus fish config when shell is fish).
func shellRCStamp(shell string) string {
	var b strings.Builder
	b.WriteString(shell)
	if info, err := os.Stat(shell); err == nil {
		fmt.Fprintf(&b, "|%s %d %d", shell, info.Size(), info.ModTime().UnixNano())
	}
	home, _ := os.UserHomeDir()
	files := make([]string, 0, len(aliasSystemRCFiles)+len(aliasUserRCFiles)+4)
	files = append(files, aliasSystemRCFiles...)
	if home != "" {
		for _, f := range aliasUserRCFiles {
			files = append(files, filepath.Join(home, f))
		}
	}
	if strings.TrimSuffix(strings.ToLower(filepath.Base(shell)), ".exe") == "fish" {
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
	}
	for _, f := range files {
		if info, err := os.Stat(f); err == nil {
			fmt.Fprintf(&b, "|%s %d %d", f, info.Size(), info.ModTime().UnixNano())
		}
	}
	return b.String()
}

func aliasCacheStamp(shell string, dirs []string) string {
	return shellRCStamp(shell) + "||" + strings.Join(dirs, string(filepath.ListSeparator))
}

var shellDefsCache struct {
	mu    sync.Mutex
	stamp string
	defs  shellDefinitions
	valid bool
}

// LoginShellCommand is how an alias or shell function is started: the user's
// login shell reads its RC files and then runs the command, so the alias
// expands exactly as it would in the user's own terminal. The shell stays as
// the parent process so the alias can be a function too.
func LoginShellCommand(argv []string) []string {
	return []string{currentShell(), "-ilc", shellJoin(argv)}
}

// shellJoin quotes argv for a Bourne-compatible shell. The first word stays
// bare only when it is a validated alias/function name: quoting it would stop
// the shell expanding the alias, while any other string remains quoted so it
// cannot inject shell syntax. Arguments are always quoted.
func shellJoin(argv []string) string {
	quoted := make([]string, len(argv))
	for i, a := range argv {
		if i == 0 && shellCommandName.MatchString(a) {
			quoted[i] = a
			continue
		}
		quoted[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(quoted, " ")
}

// discoverShellCLIs lists the aliases and functions that point at an agent or
// a recognised wrapper. The second result is a human-readable reason when
// this source was skipped; it never affects the other sources.
func discoverShellCLIs(dirs []string) ([]CLI, string) {
	out, err := readShellDefinitions(currentShell())
	if err != nil {
		return nil, err.Error()
	}
	return aliasCLIsFromDefs(out, dirs), ""
}

// discoverShellCLIsCached reuses parsed shellDefinitions in memory while the
// shell and its rc files have not changed, re-evaluating them against dirs
// without spawning another login shell. Errors and timeouts are never cached.
func discoverShellCLIsCached(dirs []string, force bool) ([]CLI, string) {
	shell := currentShell()
	stamp := shellRCStamp(shell)
	if !force {
		shellDefsCache.mu.Lock()
		if shellDefsCache.valid && shellDefsCache.stamp == stamp {
			defs := shellDefsCache.defs
			shellDefsCache.mu.Unlock()
			return aliasCLIsFromDefs(defs, dirs), ""
		}
		shellDefsCache.mu.Unlock()
	}
	out, err := readShellDefinitions(shell)
	if err != nil {
		return nil, err.Error()
	}
	shellDefsCache.mu.Lock()
	shellDefsCache.stamp = stamp
	shellDefsCache.defs = out
	shellDefsCache.valid = true
	shellDefsCache.mu.Unlock()
	return aliasCLIsFromDefs(out, dirs), ""
}

func aliasCLIsFromDefs(out shellDefinitions, dirs []string) []CLI {
	engineByName := map[string]string{}
	nonWrapper := map[string]bool{}
	for _, a := range out.aliases {
		if e := aliasEngineFromShellText(a.value, dirs, nonWrapper); e != "" {
			engineByName[a.name] = e
		}
	}
	for _, f := range out.functions {
		if e := aliasEngineFromShellText(f.body, dirs, nonWrapper); e != "" {
			if _, ok := engineByName[f.name]; !ok {
				engineByName[f.name] = e
			}
		}
	}
	names := make([]string, 0, len(engineByName))
	for name := range engineByName {
		names = append(names, name)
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
	switch strings.TrimSuffix(strings.ToLower(filepath.Base(shell)), ".exe") {
	case "fish":
		script = "alias; functions"
	case "sh", "dash", "ksh", "mksh", "ash":
		script = "alias; typeset -f 2>/dev/null"
	}
	ctx, cancel := context.WithTimeout(context.Background(), aliasTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, "-ilc", script)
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
	if err != nil && len(bytes.TrimSpace(out.Bytes())) == 0 {
		return shellDefinitions{}, err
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
