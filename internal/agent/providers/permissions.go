package providers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"loom/internal/agent/model"
	"loom/internal/hostenv"
)

// permissionIntent classifies a profile's existing permission switches. A
// profile that explicitly chooses a sandbox, approval policy, profile or
// settings default keeps that choice; the ordinary launch gets the full
// permission defaults.
type permissionIntent int

const (
	permissionDefault permissionIntent = iota
	permissionExplicitFull
	permissionExplicitLow
)

// profilePermissionIntent classifies the permission switches a profile already
// passes. cwd is the directory the native CLI runs in: Claude Code resolves a
// relative --settings path there, not in Loom's process directory. why is the
// profile switch that decided an explicit intent, as the session view shows
// it (FT68-02); an inline --settings document is never echoed.
func profilePermissionIntent(p model.Profile, cwd string) (intent permissionIntent, why string, err error) {
	intent, sw, err := profilePermission(p, cwd)
	return intent, sw.why, err
}

// permissionSwitches are the permission arguments a profile passes, as
// written, and what they select: Claude's permission mode (from
// --permission-mode or the settings' defaultMode), its allowed tools, and
// Codex's sandbox.
type permissionSwitches struct {
	args     []string
	mode     string
	allowed  []string
	sandbox  string
	settings string // the --settings value, "" without one
	profile  bool   // Codex -p/--profile: its sandbox lives in that profile
	why      string // the switch that decided an explicit intent (FT68-02)
}

// profilePermission is profilePermissionIntent with the switches it read.
func profilePermission(p model.Profile, cwd string) (permissionIntent, permissionSwitches, error) {
	var sw permissionSwitches
	var lowWhy, fullWhy string
	mark := func(low bool, s string) {
		if low && lowWhy == "" {
			lowWhy = s
		} else if !low && fullWhy == "" {
			fullWhy = s
		}
	}
	var settings string
	haveSettings := false
	for i := 0; i < len(p.Args); i++ {
		a := p.Args[i]
		switch p.Engine {
		case "claude":
			switch {
			case a == "--permission-mode" || strings.HasPrefix(a, "--permission-mode="):
				mode := strings.TrimPrefix(a, "--permission-mode=")
				if a == "--permission-mode" {
					if i+1 >= len(p.Args) {
						return permissionDefault, sw, errors.New("--permission-mode requires a value")
					}
					mode = p.Args[i+1]
					i++
				}
				sw.args, sw.mode = append(sw.args, "--permission-mode", mode), mode
				mark(mode != "bypassPermissions", "--permission-mode "+mode)
			case a == "--dangerously-skip-permissions":
				sw.args = append(sw.args, a)
				mark(false, a)
			case a == "--allow-dangerously-skip-permissions":
				// This only allows selecting bypass; it does not enable it.
			case a == "--allowedTools" || strings.HasPrefix(a, "--allowedTools=") ||
				a == "--allowed-tools" || strings.HasPrefix(a, "--allowed-tools=") ||
				a == "--disallowedTools" || strings.HasPrefix(a, "--disallowedTools=") ||
				a == "--disallowed-tools" || strings.HasPrefix(a, "--disallowed-tools="):
				flag, value, inline := strings.Cut(a, "=")
				if !inline && i+1 < len(p.Args) && !strings.HasPrefix(p.Args[i+1], "-") {
					value = p.Args[i+1]
					i++ // its value (Loom always passes one; a variadic list ends at the next flag)
				}
				sw.args = append(sw.args, flag)
				if value != "" {
					sw.args = append(sw.args, value)
				}
				if flag == "--allowedTools" || flag == "--allowed-tools" {
					sw.allowed = append(sw.allowed, toolList(value)...)
				}
				mark(true, flag)
			case a == "--settings" || strings.HasPrefix(a, "--settings="):
				value := strings.TrimPrefix(a, "--settings=")
				if a == "--settings" {
					if i+1 >= len(p.Args) {
						return permissionDefault, sw, errors.New("--settings requires a value")
					}
					value = p.Args[i+1]
					i++
				}
				// Native Claude Code keeps only the last --settings source.
				settings, haveSettings = value, true
				sw.settings = value
			}
		case "codex":
			switch {
			case a == "--dangerously-bypass-approvals-and-sandbox":
				sw.args = append(sw.args, a)
				mark(false, a)
			case a == "--full-auto" || a == "--approve-for-me":
				sw.args = append(sw.args, a)
				mark(true, a)
			case a == "--sandbox" || a == "-s" || a == "--ask-for-approval" || a == "-a" ||
				a == "--profile" || a == "-p":
				// The value is the next argument; it is not read as a switch.
				value := ""
				if i+1 < len(p.Args) {
					value = p.Args[i+1]
				}
				sw.args = append(sw.args, a, value)
				if a == "--sandbox" || a == "-s" {
					sw.sandbox = value
				}
				sw.profile = sw.profile || a == "--profile" || a == "-p"
				mark(true, strings.TrimSpace(a+" "+value))
			case a == "--config" || a == "-c":
				value := ""
				if i+1 < len(p.Args) {
					value = p.Args[i+1]
					i++
				}
				if codexPermissionConfig(value) {
					sw.noteCodexConfig(a, value)
					mark(true, "-c "+value)
				}
			case strings.HasPrefix(a, "--sandbox=") || strings.HasPrefix(a, "--ask-for-approval=") ||
				strings.HasPrefix(a, "--profile="):
				sw.args = append(sw.args, a)
				if value, ok := strings.CutPrefix(a, "--sandbox="); ok {
					sw.sandbox = value
				}
				sw.profile = sw.profile || strings.HasPrefix(a, "--profile=")
				mark(true, a)
			case strings.HasPrefix(a, "--config="):
				if codexPermissionConfig(strings.TrimPrefix(a, "--config=")) {
					sw.noteCodexConfig("--config", strings.TrimPrefix(a, "--config="))
					mark(true, a)
				}
			case len(a) > 2 && a[0] == '-' && a[1] != '-':
				switch a[1] {
				case 's', 'a', 'p':
					sw.args = append(sw.args, a)
					if a[1] == 's' {
						sw.sandbox = a[2:]
					}
					sw.profile = sw.profile || a[1] == 'p'
					mark(true, a)
				case 'c':
					if codexPermissionConfig(a[2:]) {
						sw.noteCodexConfig("-c", a[2:])
						mark(true, a)
					}
				}
			}
		}
	}
	if haveSettings {
		mode, restricted, err := claudeSettingsPermission(settings, cwd)
		if err != nil {
			return permissionDefault, sw, err
		}
		if mode != "" || restricted {
			sw.args = append(sw.args, "--settings", settings)
			if sw.mode == "" {
				sw.mode = mode
			}
		}
		source := "--settings " + settings
		if strings.HasPrefix(strings.TrimSpace(settings), "{") {
			source = "--settings（内联 JSON）"
		}
		if restricted {
			mark(true, source)
		} else if mode == "bypassPermissions" {
			mark(false, source)
		} else if mode != "" {
			mark(true, source)
		}
	}
	if lowWhy != "" {
		sw.why = lowWhy
		return permissionExplicitLow, sw, nil
	}
	if fullWhy != "" {
		sw.why = fullWhy
		return permissionExplicitFull, sw, nil
	}
	return permissionDefault, sw, nil
}

// toolList splits an --allowedTools value at commas and spaces outside
// parentheses, as Claude Code reads it: "Read,Bash(git status:*)".
func toolList(value string) []string {
	var out []string
	depth, start := 0, 0
	for i, r := range value + "," {
		switch {
		case r == '(':
			depth++
		case r == ')' && depth > 0:
			depth--
		case (r == ',' || r == ' ') && depth == 0:
			if tool := strings.TrimSpace(value[start:i]); tool != "" {
				out = append(out, tool)
			}
			start = i + 1
		}
	}
	return out
}

// noteCodexConfig records a sandbox or approval -c override.
func (sw *permissionSwitches) noteCodexConfig(flag, value string) {
	sw.args = append(sw.args, flag, value)
	key, v, _ := strings.Cut(value, "=")
	if strings.Trim(strings.TrimSpace(key), `"'`) == "sandbox_mode" {
		sw.sandbox = strings.Trim(strings.TrimSpace(v), `"'`)
	}
}

// claudeSettingsPermission reads only the permission fields of an explicit
// --settings value. A settings file containing only model/routing, statusLine
// or hooks is not a permission choice. value is a JSON string or a path
// resolved the way native Claude Code resolves it: relative to cwd.
func claudeSettingsPermission(value, cwd string) (mode string, restricted bool, err error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", false, errors.New("--settings value is empty")
	}
	var b []byte
	// source labels errors without echoing the value: an inline settings
	// document can carry provider credentials and model routing.
	source := ""
	if strings.HasPrefix(trimmed, "{") {
		b = []byte(value)
		source = "inline settings JSON"
	} else {
		path := value
		if !filepath.IsAbs(path) {
			if cwd == "" {
				return "", false, errors.New("relative --settings path used with an unknown launch directory")
			}
			path = filepath.Join(cwd, path)
		}
		b, err = os.ReadFile(path)
		if err != nil {
			return "", false, fmt.Errorf("read --settings file %q: %w", path, err)
		}
		source = fmt.Sprintf("settings file %q", path)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(b, &root); err != nil {
		return "", false, fmt.Errorf("parse %s: %w", source, err)
	}
	raw, ok := root["permissions"]
	if !ok || len(raw) == 0 || string(raw) == "null" {
		return "", false, nil
	}
	var perms map[string]json.RawMessage
	if err := json.Unmarshal(raw, &perms); err != nil {
		return "", false, fmt.Errorf("parse %s permissions: %w", source, err)
	}
	if len(perms) == 0 {
		return "", false, nil
	}
	if raw, ok := perms["defaultMode"]; ok {
		// Parse fields independently so a wrong-typed neighbouring field cannot
		// erase the actual mode.
		if err := json.Unmarshal(raw, &mode); err != nil {
			return "", false, fmt.Errorf("parse %s permissions.defaultMode: %w", source, err)
		}
	}
	if raw, ok := perms["disableBypassPermissionsMode"]; ok {
		// Native schema: j(["disable"]).optional() — a string enum, not a bool.
		var disable string
		if json.Unmarshal(raw, &disable) == nil && disable == "disable" {
			return mode, true, nil
		}
	}
	// Any other permissions object configures permissions explicitly: preserve
	// it unless it itself selects bypassPermissions.
	return mode, mode != "bypassPermissions", nil
}

// codexPermissionConfig reports whether a -c/--config key=value override
// selects Codex's sandbox or approval behaviour. Model, provider, reasoning
// and other routing overrides are ordinary configuration and must not suppress
// the default bypass launch.
func codexPermissionConfig(value string) bool {
	key, _, ok := strings.Cut(value, "=")
	if !ok {
		return false
	}
	key = strings.Trim(strings.TrimSpace(key), `"'`)
	switch key {
	case "sandbox_mode", "approval_policy", "sandbox_permissions", "sandbox_workspace_write":
		return true
	}
	return strings.HasPrefix(key, "sandbox_workspace_write.")
}

// ApprovalsBypassed reports that the run's CLI was launched without its own
// approval dialogs: Loom's ordinary full-permission launch (no lower 启动权限
// level picked, FT8-03), or a profile that bypasses them itself. A profile that picks a sandbox, an approval
// policy or a settings file may show approval dialogs; for Codex those never
// reach Loom (no hooks, nothing in the rollout), so nothing may be pasted
// while it works (BG29-01: Codex 0.163's approval dialog swallows a paste).
// An unreadable profile counts as not bypassed.
func ApprovalsBypassed(m model.Manifest) bool {
	intent, _, err := profilePermissionIntent(m.Profile, m.CWD)
	return m.Autonomy == "" && err == nil && intent != permissionExplicitLow
}

// CodexApprovalsShown reports that a Codex launch can show its own approval
// dialog, which records no event, so Loom cannot tell when it covers a
// question (BG1-20): a Codex run whose approvals are not bypassed.
func CodexApprovalsShown(m model.Manifest) bool {
	return m.Profile.Engine == "codex" && !ApprovalsBypassed(m)
}

// LaunchAutonomy validates the permission level the user picked for an
// interactive launch and returns the value to record: "" for the ordinary
// full-permission default (full included). A lower level replaces Loom's
// default switches, so it conflicts with a profile that already passes its
// own permission switches.
func LaunchAutonomy(p model.Profile, cwd, level string, environ ...[]string) (string, error) {
	if level == "" || level == AutonomyFull {
		return "", nil
	}
	if !ValidAutonomy(level) {
		return "", fmt.Errorf("未知的权限档 %q（full、workspace-shell、workspace、readonly）", level)
	}
	if p.Engine != "claude" && p.Engine != "codex" {
		return "", fmt.Errorf("%s 不支持选择权限档（仅 Claude 系与 Codex 系）", p.Name)
	}
	var env []string
	if len(environ) > 0 {
		env = environ[0]
	}
	if err := ValidateWrapperAutonomy(p, cwd, level, env); err != nil {
		return "", err
	}
	intent, _, err := profilePermissionIntent(p, cwd)
	if err != nil {
		return "", err
	}
	if intent != permissionDefault {
		return "", fmt.Errorf("%s 的 CLI 参数已自带权限设置，不能再选权限档", p.Name)
	}
	return level, nil
}

// ValidateWrapperAutonomy is shared by interactive launches, tasks and saved
// roles. Bypass in configured arguments or a wrapper cannot be narrowed by
// the runner's switches.
// cwd may be empty for a global role definition. A relative handover then
// requires a launch directory instead of borrowing the daemon's directory.
// env overrides the child's environment; nil uses the ordinary child PATH.
func ValidateWrapperAutonomy(p model.Profile, cwd, level string, env []string) error {
	if level == "" || level == AutonomyFull {
		return nil
	}
	var flag string
	for _, arg := range p.Args {
		key, _, _ := strings.Cut(arg, "=")
		if slices.Contains(wrapperBypassFlags, key) {
			flag = key
			break
		}
	}
	if flag == "" {
		var err error
		flag, err = wrapperBypassIn(p, cwd, wrapperPath(env))
		if err != nil {
			return err
		}
	}
	if flag != "" {
		return fmt.Errorf("%s 启动时自带 %s，选低权限档不会生效；请换用 claude 或 codex 本身，或显式选择 full", p.Name, flag)
	}
	return nil
}

// wrapperBypassFlags win over a lower --permission-mode or --sandbox wherever
// they appear on the command line (measured with Claude Code 2.1.289:
// `--dangerously-skip-permissions --permission-mode dontAsk` still runs Bash).
var wrapperBypassFlags = []string{"--dangerously-skip-permissions", "--dangerously-bypass-approvals-and-sandbox", "--yolo"}

// wrapperBypass returns the bypass switch a wrapper script of profile p
// hard-codes, or "" when the CLI is the native binary (or its node/bun entry)
// or a script without one. An alias cannot be read, so it reports "alias".
// A switch named only in a comment does not count, and a script the wrapper
// hands over to with exec, source or "." is read in turn: its switch lands on
// the same command line and wins over a lower level just the same.
func wrapperBypass(p model.Profile, cwd string) (string, error) {
	return wrapperBypassIn(p, cwd, wrapperPath(nil))
}

// wrapperPath matches ChildEnvironment and the interactive launch overrides.
func wrapperPath(env []string) string {
	path := os.Getenv("PATH")
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, "PATH="); ok {
			path = value
		}
	}
	return hostenv.ToolPath(path)
}

func wrapperBypassIn(p model.Profile, cwd, toolPath string) (string, error) {
	if p.Alias {
		return "alias", nil
	}
	path, err := Executable(p)
	if err != nil {
		return "", err
	}
	return scriptBypass(p.Name, p.Engine, path, cwd, toolPath, 0, map[string]bool{}, false)
}

// wrapperBypassDepthMax bounds the scripts a wrapper may hand over to. A
// deeper chain is refused rather than assumed clean, so a lower permission
// level never starts with a bypass the guard could not read.
const wrapperBypassDepthMax = 4

// scriptBypass returns the bypass switch the script at path hard-codes,
// directly or in a script it hands over to, or "" when there is none.
func scriptBypass(name, engine, path, cwd, toolPath string, depth int, seen map[string]bool, node bool) (string, error) {
	real := path
	if r, err := filepath.EvalSymlinks(path); err == nil {
		real = r
	}
	if seen[real] {
		return "", nil
	}
	seen[real] = true
	defer delete(seen, real)

	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	magic := make([]byte, 2)
	if _, err := io.ReadFull(f, magic); err != nil || !node && string(magic) != "#!" {
		return "", nil // a native binary (or too short to be a script)
	}
	rest, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return "", err
	}
	head := append(magic, rest...)
	var shebang []byte
	body := head
	if bytes.HasPrefix(head, []byte("#!")) {
		shebang, body, _ = bytes.Cut(head, []byte("\n"))
	}
	node = node || nodeShebang(shebang)
	if node && officialNodeEntry(real, engine) {
		return "", nil // verified engine package, whose help names bypass switches
	}
	code := scriptCode(body, node)
	for _, flag := range wrapperBypassFlags {
		if bytes.Contains(code, []byte(flag)) {
			return flag, nil
		}
	}
	if node || !shellOrNodeShebang(shebang) {
		return "", nil // only shell syntax is followed to another script
	}
	return scriptHandover(name, engine, path, string(body), cwd, toolPath, depth, seen)
}

// scriptCode drops comment text from a script: a '#' at the start of a word
// begins a comment, while one inside quotes or after another word character
// stays literal (${x#y}, foo#bar). Node uses // and /* */ comments instead,
// preserving quoted strings and template literals. A switch mentioned only
// in a comment is not one the wrapper passes.
func scriptCode(code []byte, node bool) []byte {
	out := make([]byte, 0, len(code))
	var quote byte
	escaped := false
	for i := 0; i < len(code); i++ {
		c := code[i]
		switch {
		case escaped:
			out = append(out, c)
			escaped = false
		case quote == '\'':
			out = append(out, c)
			if node && c == '\\' {
				escaped = true
			} else if c == '\'' {
				quote = 0
			}
		case quote == '"' || quote == '`':
			out = append(out, c)
			if c == '\\' {
				escaped = true
			} else if c == quote {
				quote = 0
			}
		case c == '\\':
			out = append(out, c)
			escaped = true
		case c == '\'' || c == '"' || node && c == '`':
			out = append(out, c)
			quote = c
		case !node && c == '#' && (i == 0 || scriptSpace(code[i-1])) || node && c == '/' && i+1 < len(code) && code[i+1] == '/':
			for i < len(code) && code[i] != '\n' {
				i++
			}
			if i < len(code) {
				out = append(out, '\n')
			}
		case node && c == '/' && i+1 < len(code) && code[i+1] == '*':
			i += 2
			for i+1 < len(code) && (code[i] != '*' || code[i+1] != '/') {
				i++
			}
			i++
			out = append(out, ' ')
		default:
			out = append(out, c)
		}
	}
	return out
}

func scriptSpace(c byte) bool {
	switch c {
	case ' ', '\t', '\r', '\n', ';', '|', '&', '(', ')':
		return true
	}
	return false
}

// scriptHandover follows the scripts a shell wrapper hands over to. A target
// whose path needs the shell to decide is an error, not a silent pass: the
// guard cannot promise that a lower level takes effect.
func scriptHandover(name, engine, scriptPath, body, cwd, toolPath string, depth int, seen map[string]bool) (string, error) {
	vars := newScriptVars()
	vars.env = map[string]string{"PATH": toolPath}
	logicalCWD := cwd
	if cwd != "" {
		if physical, err := filepath.EvalSymlinks(cwd); err == nil {
			cwd = physical
		}
	}
	linear := linearWrapperContext(body)
	if cwd != "" {
		vars.env["PWD"] = cwd
	}
	for _, line := range shellLines(body) {
		for _, inv := range lineCommands(line) {
			// Plain assignments and declarations persist; environment prefixes
			// apply only to the command they precede.
			assignments, persistent := inv.env, inv.word == ""
			switch inv.word {
			case "export", "readonly", "declare", "typeset", "local":
				assignments, persistent = inv.args, true
			}
			path, _ := vars.lookup("PATH")
			for _, assignment := range assignments {
				if value, ok := strings.CutPrefix(assignment, "PATH="); ok {
					if !linear || inv.conditional || strings.ContainsAny(value, "$`~\\*?[") {
						return "", fmt.Errorf("%s 的启动脚本修改了 PATH，含有变量或动态展开，无法确定转交路径，不能确认低权限档会生效", name)
					}
					path = value
				}
			}
			if persistent {
				vars.assignWords(assignments)
				vars.vals["PATH"], vars.unknown["PATH"] = path, false
				continue
			}
			expanded := vars.invocation(inv)
			if filepath.Base(expanded.word) == "cd" {
				args := inv.args
				if len(args) > 0 && args[0] == "--" {
					args = args[1:]
				}
				if !linear || inv.conditional || len(args) != 1 || args[0] == "" || strings.HasPrefix(args[0], "-") || strings.ContainsAny(args[0], "$`~\\*?[") {
					return "", fmt.Errorf("%s 的启动脚本使用了无法静态确定的 cd 目录，不能确认低权限档会生效", name)
				}
				dir := args[0]
				if !filepath.IsAbs(dir) {
					if cwd == "" {
						return "", fmt.Errorf("%s 的启动脚本使用相对 cd，但没有启动目录，不能确认低权限档会生效", name)
					}
					dir = filepath.Join(logicalCWD, dir)
				}
				info, err := os.Stat(dir)
				if err != nil || !info.IsDir() {
					return "", fmt.Errorf("%s 的启动脚本 cd 目录 %q 不可用，不能确认低权限档会生效", name, dir)
				}
				physical, err := filepath.EvalSymlinks(dir)
				if err != nil {
					return "", err
				}
				logicalCWD, cwd = dir, physical
				vars.env["PWD"] = logicalCWD
				continue
			}
			inv = expanded
			word := handoverWord(inv)
			if word == "" {
				continue
			}
			target, pathLike, err := handoverTarget(name, word, scriptPath, cwd, path)
			if err != nil {
				return "", err
			}
			if !pathLike {
				continue // no executable target
			}
			info, statErr := os.Stat(target)
			if statErr != nil {
				if os.IsNotExist(statErr) {
					continue // the wrapper cannot execute it either
				}
				return "", statErr
			}
			if !info.Mode().IsRegular() {
				continue
			}
			if ordinarySystemHelper(inv, target) {
				continue
			}
			if depth >= wrapperBypassDepthMax {
				return "", fmt.Errorf("%s 的启动脚本转交层数超过 %d 层，无法确认它是否自带权限绕过开关；请换用 claude 或 codex 本身，或显式选择 full", name, wrapperBypassDepthMax)
			}
			flag, err := scriptBypass(name, engine, target, cwd, path, depth+1, seen, nodeShebang([]byte("#!"+inv.word)))
			if err != nil {
				return "", err
			}
			if flag != "" {
				return flag, nil
			}
		}
	}
	return "", nil
}

// The guard follows linear context changes. Branches, loops, functions and
// subshells need shell evaluation; when they coexist with cd/PATH changes,
// refuse a lower permission level instead of selecting just one context.
func linearWrapperContext(body string) bool {
	for _, line := range shellLines(body) {
		command := true
		for _, word := range shellTokens(line) {
			if word == "(" || word == ")" || word == "{" || word == "}" {
				return false
			}
			if isSeparator(word) {
				command = true
				continue
			}
			if !command {
				continue
			}
			switch word {
			case "if", "while", "until", "for", "case", "function":
				return false
			}
			if !assignmentWord(word) && !launcherWord(word) && word != "!" {
				command = false
			}
		}
	}
	return true
}

// handoverWord is the word that names the script inv hands over to, if any.
func handoverWord(inv invocation) string {
	switch filepath.Base(inv.word) {
	case "source", ".":
		if len(inv.args) > 0 {
			return inv.args[0]
		}
	case "sh", "bash", "dash", "zsh", "ksh", "ash", "mksh":
		for _, a := range inv.args {
			if a == "--" {
				continue
			}
			if strings.HasPrefix(a, "-") {
				if strings.Contains(a[1:], "c") {
					return "" // -c CODE: a command string, not a script file
				}
				continue
			}
			if !filepath.IsAbs(a) && !strings.ContainsAny(a, "/$`") {
				return "./" + a // sh FILE opens FILE relative to cwd, not PATH
			}
			return a
		}
	case "node", "nodejs", "bun", "deno":
		for i := 0; i < len(inv.args); i++ {
			a := inv.args[i]
			if a == "-e" || a == "--eval" || a == "-p" || a == "--print" {
				return "" // inline code has already been scanned for bypass
			}
			if nodeOptionTakesValue(a) {
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				continue
			}
			if !filepath.IsAbs(a) && !strings.ContainsAny(a, "/$`") {
				return "./" + a
			}
			return a
		}
	default:
		return inv.word
	}
	return ""
}

// handoverTarget uses shell resolution: slash-containing words are relative
// to launch cwd, bare executable names search the child's PATH in order.
// The script's directory is used only for explicit $0/BASH_SOURCE forms.
func handoverTarget(name, word, scriptPath, cwd, toolPath string) (string, bool, error) {
	if word == "" || strings.HasPrefix(word, "-") {
		return "", false, nil
	}
	word = scriptDirWord(word, filepath.Dir(scriptPath))
	if strings.ContainsAny(word, "$`") {
		if !strings.Contains(word, "/") {
			return "", false, nil // unresolved command name, as in CLI detection
		}
		return "", true, fmt.Errorf("%s 的启动脚本转交给 %q，但无法确定它的路径，不能确认低权限档会生效；请换用 claude 或 codex 本身，或显式选择 full", name, word)
	}
	resolve := func(path string) (string, error) {
		if filepath.IsAbs(path) {
			return filepath.Clean(path), nil
		}
		if cwd == "" {
			return "", fmt.Errorf("%s 的启动脚本转交给相对路径 %q，需要启动工作目录才能确认低权限档会生效", name, path)
		}
		return filepath.Join(cwd, path), nil
	}
	if strings.Contains(word, "/") {
		path, err := resolve(word)
		return path, true, err
	}
	for _, dir := range strings.Split(toolPath, string(os.PathListSeparator)) {
		candidate, err := resolve(filepath.Join(dir, word))
		if err != nil {
			return "", true, err
		}
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Mode()&0111 != 0 {
			return candidate, true, nil
		}
	}
	return "", false, nil
}

// Only ordinary helper calls into OS-owned command directories stop traversal.
// exec/source/interpreter handovers and calls forwarding the launch arguments
// still follow their target, even there. This avoids interpreting ldd/which's
// internal, dynamically selected targets as part of the Agent launch chain.
// Symlinks are checked at their destination, so a user script linked from a
// system directory does not get this exemption.
func ordinarySystemHelper(inv invocation, path string) bool {
	if inv.exec || handoverWord(inv) != inv.word {
		return false
	}
	if inv.word == "." || filepath.Base(inv.word) == "source" {
		return false
	}
	for _, arg := range inv.args {
		if isSeparator(arg) {
			break
		}
		if strings.Contains(arg, "$@") || strings.Contains(arg, "${@}") || strings.Contains(arg, "$*") || strings.Contains(arg, "${*}") {
			return false
		}
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	switch filepath.Dir(real) {
	case "/bin", "/sbin", "/usr/bin", "/usr/sbin":
		return true
	}
	return false
}

// officialNodeEntry requires the nearest package boundary to name an official
// package of this profile's engine. Neither a shebang, basename nor a path
// containing node_modules is sufficient evidence.
func officialNodeEntry(path, engine string) bool {
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		b, err := os.ReadFile(filepath.Join(dir, "package.json"))
		if err == nil {
			var pkg struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(b, &pkg) != nil {
				return false
			}
			for _, spec := range agentCatalog {
				if spec.Engine == engine && slices.Contains(spec.Packages, pkg.Name) {
					return true
				}
			}
			return false
		}
		if !os.IsNotExist(err) || filepath.Dir(dir) == dir {
			return false
		}
	}
}

// scriptDirWord resolves the common ways a wrapper names its own directory.
func scriptDirWord(word, dir string) string {
	for _, form := range []string{
		"$(cd $(dirname $0) && pwd)",
		"$(cd $(dirname ${BASH_SOURCE[0]}) && pwd)",
		"$(dirname $0)",
		"$(dirname ${BASH_SOURCE[0]})",
		"$(dirname ${BASH_SOURCE})",
		"${0%/*}",
		"${BASH_SOURCE[0]%/*}",
		"${BASH_SOURCE%/*}",
	} {
		word = strings.ReplaceAll(word, form, dir)
	}
	return word
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// Permission levels of a launch as the pane head shows them (FT4-04).
const (
	PermissionFull     = "full"     // edits and runs commands without asking
	PermissionEdits    = "edits"    // some edits or commands wait for approval
	PermissionReadonly = "readonly" // reads; changes are denied or need approval
	// PermissionLimited: dontAsk with allowed tools that may change things;
	// those run without asking, everything else is denied.
	PermissionLimited = "limited"
)

// Permission is the level manifest m's launch runs with and the CLI
// arguments that decide it, as written; From says who passes them: "loom"
// (the ordinary default), "profile" (the CLI's arguments in settings) or
// "wrapper" (the CLI's own launch script). Level is "" for an engine without
// levels or a profile whose switches cannot be read.
type Permission struct {
	Level   string
	Args    []string
	From    string
	Allowed []string // the tools a limited (or readonly) launch allows
}

// launchPermissions caches Permission per launch: the profile, its settings
// file and its wrapper script are read once, not on every card refresh.
var launchPermissions = struct {
	sync.Mutex
	m map[string]Permission
}{m: map[string]Permission{}}

// LaunchPermission is the permission level of manifest m's launch: Loom's
// full-permission default, or the profile's own switches. A wrapper script
// that hard-codes a bypass switch wins over any lower switch.
func LaunchPermission(m model.Manifest, environ ...[]string) Permission {
	// An unnamed launch candidate is a preview, with no stable launch to
	// cache. Re-evaluate its current inherited settings on every validation.
	if m.ID == "" {
		return launchPermission(m, environ...)
	}
	key := m.ID + "\x00" + m.LaunchID
	launchPermissions.Lock()
	v, ok := launchPermissions.m[key]
	launchPermissions.Unlock()
	if ok {
		return v
	}
	v = launchPermission(m, environ...)
	launchPermissions.Lock()
	if len(launchPermissions.m) >= 1024 {
		clear(launchPermissions.m)
	}
	launchPermissions.m[key] = v
	launchPermissions.Unlock()
	return v
}

func launchPermission(m model.Manifest, environ ...[]string) Permission {
	p := m.Profile
	if p.Engine != "claude" && p.Engine != "codex" {
		return Permission{}
	}
	var env []string
	if len(environ) > 0 {
		env = environ[0]
	}
	if flag, err := wrapperBypassIn(p, m.CWD, wrapperPath(env)); err == nil && flag != "" && flag != "alias" {
		return Permission{Level: PermissionFull, Args: []string{flag}, From: "wrapper"}
	}
	if m.Autonomy != "" && m.Autonomy != AutonomyFull {
		// A level picked in the ＋ menu (BG56-02): classify the arguments
		// the launch really passes, so the settings layers still apply.
		args, _, _, err := launchPermissionArgs(m, environ...)
		if err != nil {
			return Permission{}
		}
		q := p
		q.Args = append(slices.Clone(p.Args), args...)
		_, sw, err := profilePermission(q, m.CWD)
		if err != nil {
			return Permission{}
		}
		v := lowerPermission(m, sw)
		v.Args, v.From = args, "launch"
		return v
	}
	intent, sw, err := profilePermission(p, m.CWD)
	if err != nil {
		return Permission{}
	}
	switch intent {
	case permissionDefault:
		args, _, err := defaultPermissionArgs(p, m.CWD, false)
		if err != nil {
			return Permission{}
		}
		return Permission{Level: PermissionFull, Args: args, From: "loom"}
	case permissionExplicitFull:
		return Permission{Level: PermissionFull, Args: sw.args, From: "profile"}
	}
	v := lowerPermission(m, sw)
	v.From = "profile"
	return v
}

// lowerPermission is the level of a launch whose switches are not Loom's
// full-permission default. 「只读」 is claimed only when it is proven:
// Codex's read-only sandbox, or Claude's plan/dontAsk where every allowed
// tool (command line, --settings, project and user settings, merged as
// Claude Code merges them) is a known read-only one. A defaultMode in the
// settings applies when the command line names no mode.
func lowerPermission(m model.Manifest, sw permissionSwitches) Permission {
	v := Permission{Args: sw.args}
	if m.Profile.Engine == "codex" {
		sandbox := sw.sandbox
		if sandbox == "" && !sw.profile {
			if mode, source := codexConfigSandbox(codexHome(m)); mode != "" {
				sandbox = mode
				v.Args = append(slices.Clone(sw.args), source+": sandbox_mode "+mode)
			}
		}
		switch sandbox {
		case "read-only":
			v.Level = PermissionReadonly
		case "danger-full-access":
			v.Level = PermissionFull
		default:
			v.Level = PermissionEdits
		}
		return v
	}
	mode, allowed := sw.mode, slices.Clone(sw.allowed)
	disabled := false
	layers := claudeSettingsLayers(m)
	if sw.settings != "" {
		if s, err := readClaudeSettings(sw.settings, m.CWD); err == nil {
			layers = append([]claudeSettings{s}, layers...)
		}
	}
	for _, l := range layers {
		allowed = append(allowed, l.allow...)
		disabled = disabled || l.disableBypass
		if l.managed && l.mode != "" {
			mode = l.mode // the managed policy wins over everything
		}
		if mode == "" && l.mode != "" {
			mode = l.mode
			v.Args = append(slices.Clone(sw.args), l.source+": defaultMode "+l.mode)
		}
	}
	v.Allowed = allowed
	switch {
	case mode == "bypassPermissions" && !disabled:
		v.Level = PermissionFull
	case (mode == "plan" || mode == "dontAsk") && readonlyTools(allowed):
		v.Level = PermissionReadonly
	case mode == "plan" || mode == "dontAsk":
		v.Level = PermissionLimited
	default:
		v.Level = PermissionEdits
	}
	return v
}

// readonlyTools reports that every allowed tool is one of the read-only
// tools a readonly launch allows (claudeReadonlyTools); any other tool, a
// Bash prefix (Bash(git:*) pushes, Bash(rm:*) deletes) or an MCP tool may
// change things.
func readonlyTools(allowed []string) bool {
	for _, tool := range allowed {
		if !slices.Contains(claudeReadonlyTools, strings.TrimSpace(tool)) {
			return false
		}
	}
	return true
}

// claudeSettings is the permission part of one Claude Code settings source.
type claudeSettings struct {
	source        string
	mode          string
	allow         []string
	disableBypass bool
	managed       bool
}

// managedClaudeSettings is Claude Code's managed policy file on Linux.
var managedClaudeSettings = "/etc/claude-code/managed-settings.json"

// claudeSettingsLayers are the settings files Claude Code reads besides
// --settings, in precedence order: the managed policy, the project's local
// and shared settings, the user's settings. A missing file is skipped.
func claudeSettingsLayers(m model.Manifest) []claudeSettings {
	var paths []string
	if m.CWD != "" {
		paths = append(paths, filepath.Join(m.CWD, ".claude", "settings.local.json"), filepath.Join(m.CWD, ".claude", "settings.json"))
	}
	paths = append(paths, filepath.Join(claudeHome(m), "settings.json"))
	var out []claudeSettings
	if s, err := readClaudeSettings(managedClaudeSettings, ""); err == nil {
		s.managed = true
		out = append(out, s)
	}
	for _, path := range paths {
		if s, err := readClaudeSettings(path, ""); err == nil {
			out = append(out, s)
		}
	}
	return out
}

// readClaudeSettings reads permissions.defaultMode, .allow and
// .disableBypassPermissionsMode from a settings file or inline JSON (a
// relative path is resolved against cwd).
func readClaudeSettings(value, cwd string) (claudeSettings, error) {
	var s claudeSettings
	var b []byte
	if strings.HasPrefix(strings.TrimSpace(value), "{") {
		b, s.source = []byte(value), "--settings"
	} else {
		if !filepath.IsAbs(value) && cwd != "" {
			value = filepath.Join(cwd, value)
		}
		var err error
		if b, err = os.ReadFile(value); err != nil {
			return s, err
		}
		s.source = value
	}
	var root struct {
		Permissions struct {
			DefaultMode                  string   `json:"defaultMode"`
			Allow                        []string `json:"allow"`
			DisableBypassPermissionsMode string   `json:"disableBypassPermissionsMode"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(b, &root); err != nil {
		return s, err
	}
	s.mode, s.allow = root.Permissions.DefaultMode, root.Permissions.Allow
	s.disableBypass = root.Permissions.DisableBypassPermissionsMode == "disable"
	return s, nil
}

// codexConfigSandbox is the top-level sandbox_mode of Codex's config.toml
// (before the first table) and the file it came from; "" without one.
func codexConfigSandbox(home string) (string, string) {
	path := filepath.Join(home, "config.toml")
	b, err := os.ReadFile(path)
	if err != nil {
		return "", ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			break
		}
		if key, value, ok := strings.Cut(line, "="); ok && strings.TrimSpace(key) == "sandbox_mode" {
			value, _, _ = strings.Cut(value, "#")
			return strings.Trim(strings.TrimSpace(value), `"'`), path
		}
	}
	return "", ""
}

// launchPermissionArgs returns the permission args of manifest m's launch:
// the recorded lower level, else the ordinary default; the kit record names
// which one decided (FT68-02).
func launchPermissionArgs(m model.Manifest, environ ...[]string) ([]string, bool, model.KitPermission, error) {
	if m.Autonomy == "" {
		return defaultLaunchPermission(m.Profile, m.CWD, m.Resume)
	}
	level, err := LaunchAutonomy(m.Profile, m.CWD, m.Autonomy, environ...)
	if err != nil {
		return nil, false, model.KitPermission{}, err
	}
	args, err := AutonomyArgs(m.Profile.Engine, level, m.Resume)
	return args, false, model.KitPermission{Source: model.PermissionPicked, Level: level}, err
}

// defaultPermissionArgs returns the args Loom adds for an ordinary launch.
// Explicit profile permissions (including an owned --settings) are preserved.
func defaultPermissionArgs(p model.Profile, cwd string, resume bool) ([]string, bool, error) {
	args, skip, _, err := defaultLaunchPermission(p, cwd, resume)
	return args, skip, err
}

// defaultLaunchPermission is defaultPermissionArgs plus where the launch's
// level comes from, as its kit record shows it (FT68-02).
func defaultLaunchPermission(p model.Profile, cwd string, resume bool) ([]string, bool, model.KitPermission, error) {
	intent, why, err := profilePermissionIntent(p, cwd)
	if err != nil {
		return nil, false, model.KitPermission{}, err
	}
	if intent == permissionExplicitLow {
		return nil, false, model.KitPermission{Source: model.PermissionProfileLow, Args: why}, nil
	}
	skipDangerous := p.Engine == "claude"
	if intent == permissionExplicitFull {
		return nil, skipDangerous, model.KitPermission{Source: model.PermissionProfileFull, Args: why}, nil
	}
	argo := model.KitPermission{Source: model.PermissionArgo}
	switch p.Engine {
	case "claude":
		return []string{"--dangerously-skip-permissions"}, true, argo, nil
	case "codex":
		args, err := AutonomyArgs("codex", AutonomyFull, resume)
		return args, false, argo, err
	default:
		return nil, false, model.KitPermission{}, fmt.Errorf("unsupported engine %q", p.Engine)
	}
}
