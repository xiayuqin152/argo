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
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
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

// LoginShellCommand is how an alias or shell function is started: the user's
// login shell reads its RC files and then runs the command, so the alias
// expands exactly as it would in the user's own terminal. The shell stays as
// the parent process so the alias can be a function too.
func LoginShellCommand(argv []string) []string {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
	}
	return []string{shell, "-ilc", shellJoin(argv)}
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
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
	}
	out, err := readShellDefinitions(shell)
	if err != nil {
		return nil, err.Error()
	}
	engineByName := map[string]string{}
	for _, a := range out.aliases {
		if e := engineFromShellText(a.value, dirs); e != "" {
			engineByName[a.name] = e
		}
	}
	for _, f := range out.functions {
		if e := engineFromShellText(f.body, dirs); e != "" {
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
	return list, ""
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
	for _, line := range shellLines(text) {
		for _, inv := range lineCommands(line) {
			if e, _, ok := invocationEngine(inv, "", dirs, 0, map[string]bool{}); ok {
				return e
			}
		}
	}
	return ""
}
