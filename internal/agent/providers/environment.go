package providers

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/agent/telemetry"
	"loom/internal/hostenv"
)

// Clear what launched loomd (the terminal, the agent session and its tool
// runtime; see hostenv), the launching Loom run's identity and Loom
// exporter. User provider credentials, model routing and settings outside
// that session are preserved. A launcher without any locale gets a UTF-8 one
// (UTF8Locale), and PATH the user's tool directories (hostenv.ToolPath).
func ChildEnvironment(environ []string) []string {
	environ = hostenv.Strip(telemetry.ChildEnvironment(environ))
	identities := map[string]bool{"LOOM_RUN_ID": true, "LOOM_RUN_DIR": true, "LOOM_LAUNCH_ID": true, "LOOM_TERMINAL_ID": true, "ARGO_CLI_COMMAND": true}
	result := make([]string, 0, len(environ))
	for _, entry := range environ {
		key, _, _ := strings.Cut(entry, "=")
		if !identities[key] {
			result = append(result, entry)
		}
	}
	return UTF8Locale(hostenv.ToolPathEnv(result))
}

// IsNativeCommand identifies the standard executable. A shell alias can
// share its name while selecting a different account, model or home.
func IsNativeCommand(p model.Profile) bool {
	return !p.Alias && (p.Engine == "claude" || p.Engine == "codex") && filepath.Base(p.Command) == p.Engine
}

// AgentHomeEnvironment keeps a standard CLI, a declared profile and a
// verified native continuation on the selected home. An undeclared wrapper
// starting a new conversation keeps the calling shell's environment.
func AgentHomeEnvironment(env []string, m model.Manifest) []string {
	p := m.Profile
	if p.Engine != "claude" && p.Engine != "codex" {
		return env
	}
	home := firstNonEmpty(m.NativeHome, p.NativeHome)
	if p.NativeHome != "" || p.Engine == "codex" && m.ForkSourceID != "" {
		return nativeHomeEnvironment(env, p.Engine, home)
	}
	if IsNativeCommand(p) {
		// Keep an inherited alias or an implicit default when it already
		// selects this account. Only override a different login home.
		if current, _ := EffectiveHome(p, env); SameSessionDir(current, home) {
			return env
		}
	} else if !m.Resume || !SameSessionDir(home, TranscriptHome(p.Engine, m.Transcript)) {
		return env
	}
	return nativeHomeEnvironment(env, p.Engine, home)
}

// RunCLIEnvironment exposes only this run's built-in command; the executable
// and PATH stay in its process environment instead of the model's prompt.
func RunCLIEnvironment(environ []string, run string) ([]string, error) {
	dir, err := store.Dir(run)
	if err != nil {
		return nil, err
	}
	bin := filepath.Join(dir, "bin")
	var out []string
	toolPath := ""
	for _, entry := range environ {
		key, value, _ := strings.Cut(entry, "=")
		switch key {
		case "PATH":
			toolPath = value
		case "ARGO_CLI_COMMAND":
		default:
			out = append(out, entry)
		}
	}
	if toolPath != "" {
		toolPath = bin + string(os.PathListSeparator) + toolPath
	} else {
		toolPath = bin
	}
	return append(out, "PATH="+toolPath, "ARGO_CLI_COMMAND="+filepath.Join(bin, "argo-cli")), nil
}

// localeKeys decide the character set, in this order of precedence.
var localeKeys = []string{"LC_ALL", "LC_CTYPE", "LANG"}

// UTF8Locale adds LANG=<a UTF-8 locale of this machine> when none of
// localeKeys has a value (FT64-05): a loomd started by cron's @reboot or
// launchd has none, and its terminals, Agents and tasks would run in the C
// locale, where bash counts and quotes Chinese file names byte by byte and ls
// in a terminal escapes them. The name is one `locale -a` lists (BG246-02:
// a fixed C.UTF-8 on a system without it, such as CentOS 7, only adds a
// setlocale warning to every program); with none, nothing is added and loomd
// doctor says so. Any value the user has, even a non-UTF-8 one, is left
// alone; empty entries are dropped with the fill so it is the only one.
func UTF8Locale(environ []string) []string {
	for _, entry := range environ {
		key, value, _ := strings.Cut(entry, "=")
		if value != "" && slices.Contains(localeKeys, key) {
			return environ
		}
	}
	lang := availableUTF8()
	if lang == "" {
		return environ
	}
	result := make([]string, 0, len(environ)+1)
	for _, entry := range environ {
		key, _, _ := strings.Cut(entry, "=")
		if !slices.Contains(localeKeys, key) {
			result = append(result, entry)
		}
	}
	return append(result, "LANG="+lang)
}

// availableUTF8 is this machine's UTF-8 locale, asked once per process.
var availableUTF8 = sync.OnceValue(func() string { return pickUTF8Locale(listLocales()) })

// UTF8LocaleName is the locale UTF8Locale adds, "" when the machine has none.
func UTF8LocaleName() string { return availableUTF8() }

// listLocales is `locale -a`; nil when it cannot run.
func listLocales() []string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "locale", "-a")
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LC_ALL=C"}
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return strings.Fields(string(out))
}

func isUTF8Locale(name string) bool {
	n := strings.ToLower(name)
	return strings.HasSuffix(n, ".utf8") || strings.HasSuffix(n, ".utf-8")
}

// pickUTF8Locale prefers C (no language), then en_US, then the first other
// UTF-8 locale listed.
func pickUTF8Locale(names []string) string {
	for _, lang := range []string{"c", "en_us", ""} {
		for _, n := range names {
			if isUTF8Locale(n) && (lang == "" || strings.EqualFold(n[:strings.LastIndexByte(n, '.')], lang)) {
				return n
			}
		}
	}
	return ""
}

// ColorEnvironment removes NO_COLOR, which a long-lived ptyd (or loomd)
// inherited from its own launcher and would otherwise pass to every native
// CLI. The CLIs then decide from their real terminal: ptyd supplies
// TERM/COLORTERM, and their own theme/settings still apply. It never sets a
// color variable itself, and provider settings and credentials are untouched.
// Removing the entry matters: the CLIs treat any value, including an empty
// one, as "colors off", so NO_COLOR= is not equivalent to unset.
func ColorEnvironment(environ []string) []string {
	result := make([]string, 0, len(environ))
	for _, entry := range environ {
		key, _, _ := strings.Cut(entry, "=")
		if key == "NO_COLOR" {
			continue
		}
		result = append(result, entry)
	}
	return result
}
