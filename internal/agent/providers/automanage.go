package providers

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"

	"loom/internal/agent/model"
	"loom/internal/agent/usage"
	"loom/internal/configfile"
	"loom/internal/install"
)

// AutoManageKey is config.json's host-level toggle for automatically managing
// interactive Claude Code / Codex CLI invocations typed inside Argo plain
// terminals. Absent or null defaults to true.
const AutoManageKey = "autoManageCLI"

const autoManageDefault = true

// DefaultAutoManageEnabled is the default value of AutoManageKey.
func DefaultAutoManageEnabled() bool { return autoManageDefault }

// AutoManageEnabled reads config.json's AutoManageKey switch.
func AutoManageEnabled() (bool, error) {
	cfg, _, err := configfile.Read()
	if err != nil {
		return false, err
	}
	raw, ok := cfg[AutoManageKey]
	if !ok || string(raw) == "null" {
		return autoManageDefault, nil
	}
	var on bool
	if err := json.Unmarshal(raw, &on); err != nil {
		return false, fmt.Errorf("config.json 里的 %q 必须是 true 或 false", AutoManageKey)
	}
	return on, nil
}

// SetAutoManageEnabled writes AutoManageKey through config.json's serialized
// read-modify-write path.
func SetAutoManageEnabled(on bool) error {
	return configfile.Update(func(cfg map[string]json.RawMessage) error {
		raw, err := json.Marshal(on)
		if err != nil {
			return err
		}
		if old, ok := cfg[AutoManageKey]; ok && string(old) == string(raw) {
			return configfile.ErrNoChange
		}
		cfg[AutoManageKey] = raw
		return nil
	})
}

// InvocationPlan is the engine-aware classification of a user-typed CLI
// invocation before in-place auto-management merges Argo's observer/tool flags.
type InvocationPlan struct {
	Interactive                   bool
	Reason                        string
	HasSessionFlag                bool
	UserSessionID                 string
	ExplicitSessionID             string
	HasDangerouslySkipPermissions bool
	HasFallbackModel              bool
	HasStrictMCPConfig            bool
	CodexTopEnd                   int
	CodexCD                       string
}

var claudeNonInteractiveFlags = map[string]bool{
	"-p":                        true,
	"--print":                   true,
	"--output-format":           true,
	"--input-format":            true,
	"--json-schema":             true,
	"--max-budget-usd":          true,
	"--no-session-persistence":  true,
	"--include-partial-messages": true,
	"--forward-subagent-text":   true,
	"--replay-user-messages":    true,
	"--permission-prompts":      true,
	"-h":                        true,
	"--help":                    true,
	"-v":                        true,
	"--version":                 true,
	"--sdk-url":                 true,
	"--bg":                      true,
	"--background":              true,
	"--desktop":                 true,
	"--cloud":                   true,
	"--bare":                    true,
	"--safe-mode":               true,
	"--tmux":                    true,
	"--environment":             true,
	"--restricted":              true,
}

var claudeNonInteractiveSubcommands = map[string]bool{
	"agents":            true,
	"attach":            true,
	"auth":              true,
	"auto-mode":         true,
	"config":            true,
	"doctor":            true,
	"gateway":           true,
	"help":              true,
	"import":            true,
	"install":           true,
	"kill":              true,
	"login":             true,
	"logout":            true,
	"logs":              true,
	"mcp":               true,
	"migrate-installer": true,
	"plugin":            true,
	"plugins":           true,
	"purge":             true,
	"respawn":           true,
	"rm":                true,
	"setup-token":       true,
	"stop":              true,
	"ultrareview":       true,
	"update":            true,
	"upgrade":           true,
}

var claudeSingleValueFlags = map[string]bool{
	"--agent":                            true,
	"--agents":                           true,
	"--append-system-prompt":             true,
	"--append-system-prompt-file":        true,
	"--autocompact":                      true,
	"--debug-file":                       true,
	"--effort":                           true,
	"--environment":                      true,
	"--fallback-model":                   true,
	"--input-format":                     true,
	"--json-schema":                      true,
	"--max-budget-usd":                   true,
	"--max-turns":                        true,
	"--model":                            true,
	"-n":                                 true,
	"--name":                             true,
	"--output-format":                    true,
	"--permission-mode":                  true,
	"--permission-prompts":               true,
	"--permission-prompt-tool":           true,
	"--plugin-dir":                       true,
	"--plugin-url":                       true,
	"--remote-control-session-name-prefix": true,
	"--session-id":                       true,
	"--setting-sources":                  true,
	"--settings":                         true,
	"--system-prompt":                    true,
	"--system-prompt-file":               true,
	"--system-prompt-snapshot":           true,
	"--sdk-url":                          true,
}

var claudeVariadicFlags = map[string]bool{
	"--add-dir":          true,
	"--allowedTools":     true,
	"--allowed-tools":    true,
	"--disallowedTools":  true,
	"--disallowed-tools": true,
	"--betas":            true,
	"--file":             true,
	"--mcp-config":       true,
	"--tools":            true,
}

var claudeOptionalValueFlags = map[string]bool{
	"-d":                   true,
	"--debug":              true,
	"-r":                   true,
	"--resume":             true,
	"-w":                   true,
	"--worktree":           true,
	"--from-pr":            true,
	"--teleport":           true,
	"--remote-control":     true,
	"--cloud":              true,
	"--prompt-suggestions": true,
}

var codexNonInteractiveFlags = map[string]bool{
	"-h":        true,
	"--help":    true,
	"-V":        true,
	"--version": true,
	"--remote":  true,
}

var codexNonInteractiveSubcommands = map[string]bool{
	"exec":            true,
	"e":               true,
	"review":          true,
	"login":           true,
	"logout":          true,
	"mcp":             true,
	"mcp-server":      true,
	"plugin":          true,
	"app-server":      true,
	"remote-control":  true,
	"exec-server":     true,
	"completion":      true,
	"update":          true,
	"doctor":          true,
	"sandbox":         true,
	"debug":           true,
	"apply":           true,
	"a":               true,
	"agents":          true,
	"queue":           true,
	"archive":         true,
	"unarchive":       true,
	"delete":          true,
	"migrate-rollouts": true,
	"migrate-nfs-db":  true,
	"cloud":           true,
	"features":        true,
	"help":            true,
	"proto":           true,
}

var codexSingleValueFlags = map[string]bool{
	"-c":                      true,
	"--config":                true,
	"--enable":                true,
	"--disable":               true,
	"--remote":                true,
	"--remote-auth-token-env": true,
	"-m":                      true,
	"--model":                 true,
	"--local-provider":        true,
	"-p":                      true,
	"--profile":               true,
	"-s":                      true,
	"--sandbox":               true,
	"-C":                      true,
	"--cd":                    true,
	"--add-dir":               true,
	"-a":                      true,
	"--ask-for-approval":      true,
}

// ClassifyInvocation classifies whether userArgs for engine ("claude" or
// "codex") represent an interactive TUI session eligible for in-place
// auto-management, accurately skipping flag values before "--".
func ClassifyInvocation(engine string, userArgs []string) InvocationPlan {
	switch engine {
	case "claude":
		return classifyClaudeInvocation(userArgs)
	case "codex":
		return classifyCodexInvocation(userArgs)
	default:
		return InvocationPlan{Interactive: false, Reason: "unsupported_engine"}
	}
}

func classifyClaudeInvocation(userArgs []string) InvocationPlan {
	plan := InvocationPlan{Interactive: true}
	seenPositional := false
	for i := 0; i < len(userArgs); i++ {
		arg := userArgs[i]
		if arg == "--" {
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			if !seenPositional {
				seenPositional = true
				if claudeNonInteractiveSubcommands[arg] {
					return InvocationPlan{Interactive: false, Reason: "subcommand:" + arg}
				}
			}
			continue
		}

		// Long flags (--flag or --flag=value) or single-char short flags (-p, -p=val).
		flagName, eqVal, hasEq := strings.Cut(arg, "=")
		if strings.HasPrefix(arg, "--") || len(flagName) == 2 {
			if claudeNonInteractiveFlags[flagName] {
				return InvocationPlan{Interactive: false, Reason: "flag:" + flagName}
			}
			switch flagName {
			case "--dangerously-skip-permissions":
				plan.HasDangerouslySkipPermissions = true
			case "--fallback-model":
				plan.HasFallbackModel = true
			case "--strict-mcp-config":
				plan.HasStrictMCPConfig = true
			case "-c", "--continue", "--fork-session", "--from-pr", "--teleport":
				plan.HasSessionFlag = true
			case "-r", "--resume":
				plan.HasSessionFlag = true
				if hasEq {
					plan.UserSessionID = eqVal
				}
			case "--session-id":
				plan.HasSessionFlag = true
				if hasEq {
					plan.UserSessionID = eqVal
					plan.ExplicitSessionID = eqVal
				}
			}
			if hasEq {
				continue
			}
			if claudeSingleValueFlags[flagName] {
				if i+1 < len(userArgs) {
					i++
					if flagName == "--session-id" {
						plan.UserSessionID = userArgs[i]
						plan.ExplicitSessionID = userArgs[i]
					}
				}
				continue
			}
			if claudeVariadicFlags[flagName] {
				for i+1 < len(userArgs) && !strings.HasPrefix(userArgs[i+1], "-") {
					i++
				}
				continue
			}
			if claudeOptionalValueFlags[flagName] {
				if i+1 < len(userArgs) && !strings.HasPrefix(userArgs[i+1], "-") {
					i++
					if flagName == "-r" || flagName == "--resume" {
						plan.UserSessionID = userArgs[i]
					}
				}
				continue
			}
			continue
		}

		// Multi-char single-dash short option cluster or attached value (e.g. -cp, -nfoo, -r123).
		rest := arg[1:]
		for idx := 0; idx < len(rest); idx++ {
			ch := rest[idx]
			switch ch {
			case 'p':
				return InvocationPlan{Interactive: false, Reason: "flag:-p"}
			case 'h':
				return InvocationPlan{Interactive: false, Reason: "flag:-h"}
			case 'v':
				return InvocationPlan{Interactive: false, Reason: "flag:-v"}
			case 'c':
				plan.HasSessionFlag = true
			case 'r':
				plan.HasSessionFlag = true
				if val := strings.TrimPrefix(rest[idx+1:], "="); val != "" {
					plan.UserSessionID = val
				} else if idx == len(rest)-1 && i+1 < len(userArgs) && !strings.HasPrefix(userArgs[i+1], "-") {
					i++
					plan.UserSessionID = userArgs[i]
				}
				idx = len(rest)
			case 'n':
				if idx == len(rest)-1 && i+1 < len(userArgs) {
					i++
				}
				idx = len(rest)
			case 'd', 'w':
				if idx == len(rest)-1 && i+1 < len(userArgs) && !strings.HasPrefix(userArgs[i+1], "-") {
					i++
				}
				idx = len(rest)
			default:
				idx = len(rest)
			}
		}
	}
	return plan
}

func classifyCodexInvocation(userArgs []string) InvocationPlan {
	plan := InvocationPlan{Interactive: true, CodexTopEnd: len(userArgs)}
	seenTail := false
	for i := 0; i < len(userArgs); i++ {
		arg := userArgs[i]
		if arg == "--" {
			if !seenTail {
				plan.CodexTopEnd = i
			}
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			if !seenTail {
				plan.CodexTopEnd = i
				seenTail = true
				if codexNonInteractiveSubcommands[arg] {
					return InvocationPlan{Interactive: false, Reason: "subcommand:" + arg}
				}
			}
			continue
		}

		flagName, eqVal, hasEq := strings.Cut(arg, "=")
		if strings.HasPrefix(arg, "--") || len(flagName) == 2 {
			if codexNonInteractiveFlags[flagName] {
				return InvocationPlan{Interactive: false, Reason: "flag:" + flagName}
			}
			if flagName == "-C" || flagName == "--cd" {
				if hasEq {
					plan.CodexCD = eqVal
					continue
				}
				if i+1 < len(userArgs) {
					i++
					plan.CodexCD = userArgs[i]
				}
				continue
			}
			if hasEq {
				continue
			}
			if flagName == "-i" || flagName == "--image" {
				for i+1 < len(userArgs) && !strings.HasPrefix(userArgs[i+1], "-") {
					i++
				}
				continue
			}
			if codexSingleValueFlags[flagName] {
				if i+1 < len(userArgs) {
					i++
				}
				continue
			}
			continue
		}

		// Multi-char single-dash short option cluster or attached value (e.g. -C/tmp, -pwork, -mmodel, -hV).
		rest := arg[1:]
		for idx := 0; idx < len(rest); idx++ {
			ch := rest[idx]
			switch ch {
			case 'h':
				return InvocationPlan{Interactive: false, Reason: "flag:-h"}
			case 'V':
				return InvocationPlan{Interactive: false, Reason: "flag:-V"}
			case 'C':
				if val := strings.TrimPrefix(rest[idx+1:], "="); val != "" {
					plan.CodexCD = val
				} else if idx == len(rest)-1 && i+1 < len(userArgs) {
					i++
					plan.CodexCD = userArgs[i]
				}
				idx = len(rest)
			case 'c', 'm', 'p', 's', 'a':
				// Attached value consumes rest of token; if at end, consumes next arg.
				if idx == len(rest)-1 && i+1 < len(userArgs) {
					i++
				}
				idx = len(rest)
			case 'i':
				if idx == len(rest)-1 {
					for i+1 < len(userArgs) && !strings.HasPrefix(userArgs[i+1], "-") {
						i++
					}
				}
				idx = len(rest)
			default:
				// Unknown short flag letter: stop scanning cluster conservatively.
				idx = len(rest)
			}
		}
	}
	return plan
}

// ClassifyInPlacePermission derives the persisted Autonomy level, cached
// Permission, and KitPermission for an in-place auto-managed launch.
// It leaves autonomy empty ONLY when explicit bypass is present (a real
// bypass flag in wrapperBypassIn != "alias", or profilePermission returning
// permissionExplicitFull with no lower switch); all other in-place launches
// record AutonomyReadonly or AutonomyWorkspace so ControlGate, fork, and
// restore never silently escalate permissions.
func ClassifyInPlacePermission(m model.Manifest, userArgs []string, env []string) (autonomy string, perm Permission, kit model.KitPermission) {
	if m.Profile.Engine != "claude" && m.Profile.Engine != "codex" {
		return AutonomyReadonly, Permission{}, model.KitPermission{Source: model.PermissionProfileLow, Args: "in-place"}
	}
	if flag, wrapperErr := wrapperBypassIn(m.Profile, m.CWD, wrapperPath(env)); wrapperErr == nil && flag != "" && flag != "alias" {
		return "", Permission{Level: PermissionFull, Args: []string{flag}, From: "wrapper"}, model.KitPermission{Source: model.PermissionProfileFull, Args: flag}
	}
	plan := ClassifyInvocation(m.Profile.Engine, userArgs)
	profileArgs := m.Profile.Args
	if idx := slices.Index(profileArgs, "--"); idx >= 0 {
		profileArgs = profileArgs[:idx]
	}
	combined := append(append([]string(nil), profileArgs...), inPlaceFlagArgs(m.Profile.Engine, userArgs, plan)...)
	intent, sw, err := profilePermission(model.Profile{
		Engine: m.Profile.Engine,
		Args:   combined,
	}, m.CWD)
	if err != nil {
		return AutonomyReadonly, Permission{}, model.KitPermission{Source: model.PermissionProfileLow, Args: "in-place"}
	}
	if intent == permissionExplicitFull {
		return "", Permission{Level: PermissionFull, Args: sw.args, From: "profile"}, model.KitPermission{Source: model.PermissionProfileFull, Args: sw.why}
	}
	v := lowerPermission(m, sw)
	v.From = "profile"
	if v.Level == PermissionFull {
		v.Level = PermissionEdits
	}
	kitArgs := "in-place"
	if intent == permissionExplicitLow && sw.why != "" {
		kitArgs = sw.why
	}
	kit = model.KitPermission{Source: model.PermissionProfileLow, Args: kitArgs}
	switch v.Level {
	case PermissionReadonly, PermissionLimited, "":
		return AutonomyReadonly, v, kit
	default:
		return AutonomyWorkspace, v, kit
	}
}

// inPlaceFlagArgs returns only the permission-relevant flag portion of
// userArgs before "--" (and before plan.CodexTopEnd for Codex), skipping
// values of unrelated flags so prompt text or unrelated flag values cannot
// spoof bypass flags.
func inPlaceFlagArgs(engine string, userArgs []string, plan InvocationPlan) []string {
	switch engine {
	case "claude":
		var out []string
		for i := 0; i < len(userArgs); i++ {
			arg := userArgs[i]
			if arg == "--" {
				break
			}
			if !strings.HasPrefix(arg, "-") || arg == "-" {
				continue
			}
			flagName, _, hasEq := strings.Cut(arg, "=")
			if strings.HasPrefix(arg, "--") || len(flagName) == 2 {
				switch flagName {
				case "--dangerously-skip-permissions", "--allow-dangerously-skip-permissions":
					out = append(out, arg)
					continue
				case "--permission-mode", "--settings":
					out = append(out, arg)
					if !hasEq && i+1 < len(userArgs) {
						i++
						out = append(out, userArgs[i])
					}
					continue
				case "--allowedTools", "--allowed-tools", "--disallowedTools", "--disallowed-tools":
					out = append(out, arg)
					if !hasEq {
						for i+1 < len(userArgs) && !strings.HasPrefix(userArgs[i+1], "-") {
							i++
							out = append(out, userArgs[i])
						}
					}
					continue
				}
				if hasEq {
					continue
				}
				if claudeSingleValueFlags[flagName] {
					if i+1 < len(userArgs) {
						i++
					}
				} else if claudeVariadicFlags[flagName] {
					for i+1 < len(userArgs) && !strings.HasPrefix(userArgs[i+1], "-") {
						i++
					}
				} else if claudeOptionalValueFlags[flagName] {
					if i+1 < len(userArgs) && !strings.HasPrefix(userArgs[i+1], "-") {
						i++
					}
				}
				continue
			}
			// Short option cluster: skip any following value arg if last char takes one.
			rest := arg[1:]
			for idx := 0; idx < len(rest); idx++ {
				switch rest[idx] {
				case 'c', 'p', 'h', 'v':
				case 'n':
					if idx == len(rest)-1 && i+1 < len(userArgs) {
						i++
					}
					idx = len(rest)
				case 'r', 'd', 'w':
					if idx == len(rest)-1 && i+1 < len(userArgs) && !strings.HasPrefix(userArgs[i+1], "-") {
						i++
					}
					idx = len(rest)
				default:
					idx = len(rest)
				}
			}
		}
		return out
	case "codex":
		end := plan.CodexTopEnd
		if end > len(userArgs) {
			end = len(userArgs)
		}
		if end < 0 {
			end = 0
		}
		top := userArgs[:end]
		var out []string
		for i := 0; i < len(top); i++ {
			arg := top[i]
			if arg == "--" {
				break
			}
			if !strings.HasPrefix(arg, "-") || arg == "-" {
				continue
			}
			flagName, _, hasEq := strings.Cut(arg, "=")
			if strings.HasPrefix(arg, "--") || len(flagName) == 2 {
				switch flagName {
				case "--dangerously-bypass-approvals-and-sandbox", "--full-auto", "--approve-for-me", "--yolo":
					out = append(out, arg)
					continue
				case "-s", "--sandbox", "-a", "--ask-for-approval", "-p", "--profile", "-c", "--config":
					out = append(out, arg)
					if !hasEq && i+1 < len(top) {
						i++
						out = append(out, top[i])
					}
					continue
				}
				if hasEq {
					continue
				}
				if flagName == "-i" || flagName == "--image" {
					for i+1 < len(top) && !strings.HasPrefix(top[i+1], "-") {
						i++
					}
					continue
				}
				if codexSingleValueFlags[flagName] {
					if i+1 < len(top) {
						i++
					}
				}
				continue
			}
			// Attached short flag (e.g. -sread-only, -pwork, -csandbox_mode=read-only).
			switch arg[1] {
			case 's', 'a', 'p', 'c':
				out = append(out, arg)
			}
		}
		return out
	default:
		return nil
	}
}

// LaunchArgsInPlace builds merged CLI arguments for an in-place auto-managed
// Claude Code or Codex CLI invocation. Unlike LaunchArgs, it NEVER injects
// Argo's default bypass permission flags (--dangerously-skip-permissions or
// --dangerously-bypass-approvals-and-sandbox), preserving the user's exact
// permission posture and typed flags while merging hooks, MCP servers,
// statusLine settings, system prompts, and Codex project trust cleanly.
func LaunchArgsInPlace(m model.Manifest, executable string, userArgs []string, environ ...[]string) ([]string, error) {
	var env []string
	if len(environ) > 0 {
		env = environ[0]
	}
	_, _, perm := ClassifyInPlacePermission(m, userArgs, env)
	return LaunchArgsInPlaceWithPermission(m, executable, userArgs, perm, environ...)
}

// LaunchArgsInPlaceWithPermission is LaunchArgsInPlace using a caller-computed
// KitPermission (from ClassifyInPlacePermission) to avoid redundant scanning.
func LaunchArgsInPlaceWithPermission(m model.Manifest, executable string, userArgs []string, perm model.KitPermission, environ ...[]string) ([]string, error) {
	executable = install.StablePath(executable)
	plan := ClassifyInvocation(m.Profile.Engine, userArgs)
	if !plan.Interactive {
		return nil, fmt.Errorf("invocation is not interactive (%s)", plan.Reason)
	}
	switch m.Profile.Engine {
	case "codex":
		return launchCodexInPlace(m, executable, userArgs, plan, perm, environ...)
	case "claude":
		return launchClaudeInPlace(m, executable, userArgs, plan, perm, environ...)
	default:
		return nil, fmt.Errorf("unsupported engine %q", m.Profile.Engine)
	}
}

func launchClaudeInPlace(m model.Manifest, executable string, userArgs []string, plan InvocationPlan, perm model.KitPermission, environ ...[]string) ([]string, error) {
	profilePlan := ClassifyInvocation("claude", m.Profile.Args)
	prefix := append([]string(nil), m.Profile.Args...)
	if !plan.HasFallbackModel && !profilePlan.HasFallbackModel {
		prefix = append(prefix, fallbackArgs(m.Profile)...)
	}
	plugin, err := writeClaudeObserverPlugin(m.ID, executable)
	if err != nil {
		return nil, err
	}
	env := map[string]string{"LOOM_RUN_ID": m.ID}
	if v := os.Getenv("XDG_STATE_HOME"); v != "" {
		env["XDG_STATE_HOME"] = v
	}
	tools, kit, err := launchToolArgs("claude", executable, env)
	if err != nil {
		return nil, err
	}
	if plan.HasStrictMCPConfig || profilePlan.HasStrictMCPConfig {
		tools = nil
		for i := range kit {
			kit[i].Registered = false
		}
	}
	cliContext, err := argoCLIContext(m, executable, kit)
	if err != nil {
		return nil, err
	}
	if err := writeKit(m, kit, perm, nil); err != nil {
		return nil, err
	}
	// Place --mcp-config strictly before --plugin-dir so variadic --mcp-config
	// can never swallow a user positional prompt.
	prefix = append(prefix, tools...)
	if !plan.HasSessionFlag && !profilePlan.HasSessionFlag && m.RootSessionID != "" {
		prefix = append(prefix, "--session-id", m.RootSessionID)
	}
	prefix = append(prefix, "--plugin-dir", plugin)

	skipDangerous := plan.HasDangerouslySkipPermissions || profilePlan.HasDangerouslySkipPermissions || profileArgsBypassFlag(m.Profile.Args) != ""
	status, err := usage.LaunchArgsWithUserArgs(m, executable, m.Profile.Command, skipDangerous, userArgs, environ...)
	if err != nil {
		return nil, err
	}
	prefix = append(prefix, status...)

	note := joinPrompts(portNote(m.CWD), strings.TrimSpace(argoToolContext(kit)+" "+cliContext))
	prefix, mergedUser := mergeClaudeInPlacePrompt(prefix, userArgs, note)
	return append(prefix, mergedUser...), nil
}

// mergeClaudeInPlacePrompt appends note via --append-system-prompt, merging
// into an existing user or profile flag before "--" when present so neither
// the user's nor Argo's prompt note is overwritten.
func mergeClaudeInPlacePrompt(prefix, userArgs []string, note string) ([]string, []string) {
	if note == "" {
		return prefix, append([]string(nil), userArgs...)
	}
	uArgs := append([]string(nil), userArgs...)
	userIdx := findClaudeAppendPromptIndex(uArgs)
	if userIdx >= 0 {
		var profilePrompt string
		prefix, profilePrompt = stripClaudeAppendPrompt(prefix)
		if uArgs[userIdx] == "--append-system-prompt" && userIdx+1 < len(uArgs) {
			uArgs[userIdx+1] = joinPrompts(profilePrompt, uArgs[userIdx+1], note)
		} else if v, ok := strings.CutPrefix(uArgs[userIdx], "--append-system-prompt="); ok {
			uArgs[userIdx] = "--append-system-prompt=" + joinPrompts(profilePrompt, v, note)
		}
		return prefix, uArgs
	}
	return appendClaudePrompt(prefix, note), uArgs
}

func findClaudeAppendPromptIndex(args []string) int {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if a == "--append-system-prompt" && i+1 < len(args) {
			return i
		}
		if strings.HasPrefix(a, "--append-system-prompt=") {
			return i
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			continue
		}
		flagName, _, hasEq := strings.Cut(a, "=")
		if hasEq {
			continue
		}
		if claudeSingleValueFlags[flagName] {
			i++
		} else if claudeVariadicFlags[flagName] {
			for i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
		} else if claudeOptionalValueFlags[flagName] {
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
		}
	}
	return -1
}

func stripClaudeAppendPrompt(args []string) ([]string, string) {
	out := make([]string, 0, len(args))
	var existing []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			out = append(out, args[i:]...)
			break
		}
		if a == "--append-system-prompt" && i+1 < len(args) {
			existing = append(existing, args[i+1])
			i++
			continue
		}
		if v, ok := strings.CutPrefix(a, "--append-system-prompt="); ok {
			existing = append(existing, v)
			continue
		}
		out = append(out, a)
	}
	return out, joinPrompts(existing...)
}

func launchCodexInPlace(m model.Manifest, executable string, userArgs []string, plan InvocationPlan, perm model.KitPermission, environ ...[]string) ([]string, error) {
	topFlags := append([]string(nil), userArgs[:plan.CodexTopEnd]...)
	tail := append([]string(nil), userArgs[plan.CodexTopEnd:]...)

	shellCWD := ""
	if len(environ) > 0 {
		for i := len(environ[0]) - 1; i >= 0; i-- {
			if v, ok := strings.CutPrefix(environ[0][i], "PWD="); ok && v != "" {
				shellCWD = v
				break
			}
		}
	}
	tools, kit, err := launchToolArgs("codex", executable, nil)
	if err != nil {
		return nil, err
	}
	cliContext, err := argoCLIContext(m, executable, kit)
	if err != nil {
		return nil, err
	}
	if err := writeKit(m, kit, perm, nil); err != nil {
		return nil, err
	}
	prefix := append([]string(nil), m.Profile.Args...)
	prefix = append(prefix, codexTrustDirsArgs(m.CWD, shellCWD)...)
	prefix = append(prefix, tools...)
	prefix = append(prefix, topFlags...)
	prefix, err = appendCodexInstructionsWithExtra(prefix, tail, codexHome(m), joinPrompts(portNote(m.CWD), strings.TrimSpace(argoToolContext(kit)+" "+cliContext)))
	if err != nil {
		return nil, err
	}
	return append(prefix, tail...), nil
}

// codexTrustDirsArgs builds one session-scoped `-c projects={...}` override
// trusting every unique canonical path across dirs (e.g. both effective -C
// directory and the shell's working directory).
func codexTrustDirsArgs(dirs ...string) []string {
	seen := map[string]bool{}
	var projects []string
	for _, d := range dirs {
		for _, p := range launchPaths(d) {
			if seen[p] {
				continue
			}
			seen[p] = true
			projects = append(projects, tomlString(p)+`={trust_level="trusted"}`)
		}
	}
	if len(projects) == 0 {
		return nil
	}
	return []string{"-c", "projects={" + strings.Join(projects, ",") + "}"}
}
