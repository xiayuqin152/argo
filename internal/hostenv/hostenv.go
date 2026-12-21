// Package hostenv keeps whatever happened to launch a long-lived Loom process
// (serve, supervisor, ptyd, the VS Code supervisor, an Agent's _agent
// wrapper) out of what that process starts. It is the one list; every entry
// point scrubs its own environment with it at start-up (Scrub) and every
// child-environment builder filters with it (Strip, providers.ChildEnvironment).
//
// Three kinds of launcher state end up in such an environment:
//   - the terminal: a terminal app exports its own session to the shells it
//     runs. Orca's pane and agent-hook coordinates (ORCA_*) make Orca's
//     Claude/Codex hooks report Argo's CLIs as that Orca pane; TERM_PROGRAM
//     and the other emulator markers; the pane's own HISTFILE (bash appended
//     Argo's history to the Orca pane's) and BROWSER (Orca's opener).
//   - the agent session: a Claude Code or Codex that ran the start command
//     exports its own identity to its tool processes (see sessionKeys).
//   - the tool runtime: Codex sets PAGER=cat, GIT_PAGER=cat, GH_PAGER=cat and
//     CODEX_CI for its tool calls; Orca, an Electron AppImage, runs with its
//     own LD_LIBRARY_PATH and ELECTRON_* switches (TE-1, D72).
//
// Variables the user sets in rc files are set again by the login shell of
// each terminal, so leaving the inherited ones out costs the user nothing.
// Argo's terminals are their own terminal program (TERM_PROGRAM=Argo).
package hostenv

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"loom/internal/paths"
)

// Program is the TERM_PROGRAM of Argo's terminals. Claude Code and Codex only
// change behaviour for terminal names they know (vscode, iTerm.app, ghostty,
// WezTerm, …), so an unknown name behaves exactly like the inherited "Orca".
const Program = "Argo"

// WorktreeKeys belong to the terminal's selected directory. Keep explicit
// assignments for its children, but never copy them from a shared daemon.
func WorktreeKeys() []string {
	return []string{"ARGO_PORT", "ARGO_PORT_RANGE", "ARGO_ROOT_PATH", "ARGO_WORKTREE_PATH"}
}

// hostKeys are host-terminal variables by exact name.
var hostKeys = []string{
	// Generic emulator identity (macOS Terminal, iTerm2, VS Code, Ghostty, …).
	"TERM_PROGRAM", "TERM_PROGRAM_VERSION", "TERM_SESSION_ID",
	"LC_TERMINAL", "LC_TERMINAL_VERSION", "TERMINAL_EMULATOR",
	"VTE_VERSION", "WINDOWID", "WT_SESSION", "WT_PROFILE_ID",
	"TILIX_ID", "TERMINATOR_UUID", "__CFBundleIdentifier",
	// Multiplexer sessions: a shell that sees them believes it runs inside
	// the launcher's tmux/screen/zellij pane.
	"TMUX", "TMUX_PANE", "STY", "ZELLIJ",
	// Per-pane state the launching terminal exported: bash itself never
	// exports HISTFILE, and BROWSER is set by terminal apps to their own
	// opener (Orca: "orca open-url", VS Code: its helper). The login shell's
	// own rc files still set either for the user.
	"HISTFILE", "BROWSER",
}

// sessionKeys are what Claude Code 2.1.289 and Codex give their own child
// processes; in a new session they describe the session that ran the start
// command, not this one (C4). From the Claude Code bundle:
//   - CLAUDECODE, CLAUDE_CODE_CHILD_SESSION, CLAUDE_CODE_SESSION_ATTENDED,
//     CLAUDE_PID, CLAUDE_CODE_SESSION_ID and CLAUDE_EFFORT are the
//     child-process set Claude builds from its own pid, session and effort
//     level (the user's setting is CLAUDE_CODE_EFFORT_LEVEL, kept); a Claude
//     that inherits them
//     counts as that session's child (CHILD_SESSION skips the prompt
//     history), adopts its session id for session refs, and its pkill guard
//     protects the stale CLAUDE_PID.
//   - CLAUDE_CODE_MESSAGING_SOCKET/TOKEN address the launching session's
//     message socket; a new session advertises that socket as its own.
//   - CLAUDE_CODE_ENTRYPOINT and CLAUDE_CODE_EXECPATH are the launcher's
//     client kind and binary (the shell wrappers point at that binary).
//   - CODEX_SESSION_ID, CODEX_THREAD_ID, CODEX_TOOL_CALL_ID are the Codex
//     turn that ran the command; CODEX_CI marks Codex's tool processes.
var sessionKeys = []string{
	"CLAUDECODE", "CLAUDE_CODE_CHILD_SESSION", "CLAUDE_CODE_SESSION_ATTENDED", "CLAUDE_PID", "CLAUDE_CODE_SESSION_ID", "CLAUDE_EFFORT",
	"CLAUDE_CODE_MESSAGING_SOCKET", "CLAUDE_CODE_MESSAGING_TOKEN", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_EXECPATH",
	"CODEX_SESSION_ID", "CODEX_THREAD_ID", "CODEX_TOOL_CALL_ID", "CODEX_CI",
}

// runtimeKeys are the launcher application's runtime: Orca's AppImage
// libraries (LD_LIBRARY_PATH=<orca release>/usr/lib makes every program in an
// Argo terminal load them first). Only the entries inside the launcher go
// (launcherLib); a user's own library directories from the rc stay
// (BG495-01: CUDA, a self-built gcc).
var runtimeKeys = []string{"LD_LIBRARY_PATH"}

// launcherLib reports a library directory of the launcher itself: inside an
// AppImage's mount (/tmp/.mount_*), an extracted AppImage (squashfs-root, how
// Orca releases run) or the AppImage's $APPDIR (appDir, "" when unknown).
func launcherLib(dir, appDir string) bool {
	if appDir != "" && (dir == appDir || strings.HasPrefix(dir, strings.TrimSuffix(appDir, "/")+"/")) {
		return true
	}
	return strings.Contains(dir, "/.mount_") || slices.Contains(strings.Split(dir, "/"), "squashfs-root")
}

// userLibs is value without the launcher's directories; dropped is whether
// any went.
func userLibs(value, appDir string) (kept string, dropped bool) {
	var keep []string
	for _, d := range strings.Split(value, ":") {
		if launcherLib(d, appDir) {
			dropped = true
		} else if d != "" {
			keep = append(keep, d)
		}
	}
	return strings.Join(keep, ":"), dropped
}

// toolValues are inherited only with exactly this value: Codex's tool-call
// pagers. A user's own PAGER=less passes through.
var toolValues = map[string]string{"PAGER": "cat", "GIT_PAGER": "cat", "GH_PAGER": "cat"}

// prefixes are inherited by prefix: terminal apps and Electron switches
// (ELECTRON_DISABLE_SANDBOX, ELECTRON_RUN_AS_NODE, …).
// HERDR_* belongs to classic herdr and must never leak into Argo terminals or
// hijack HC_TERMINAL_ID in Persona.
var prefixes = []string{"ORCA_", "HERDR_", "ITERM_", "KITTY_", "WEZTERM_", "GHOSTTY_", "ALACRITTY_", "KONSOLE_", "ZELLIJ_", "VSCODE_", "ELECTRON_"}

// herdrKeys are classic herdr pane/session variables blanked in Overrides for
// compatibility with any long-lived daemon predating the prefix rule.
var herdrKeys = []string{
	"HERDR_PANE_ID", "HERDR_SESSION", "HERDR_SOCKET_PATH",
	"HERDR_WINDOW_ID", "HERDR_TAB_ID", "HERDR_WORKSPACE_ID",
}

// orcaKeys are the ORCA_* names Orca 1.4.240 exports to a pane plus the ones
// its agent-hook scripts read (~/.orca/agent-hooks). A prefix cannot be unset
// through a CreateSpec, so Overrides blanks these names one by one; the hook
// scripts report only when ORCA_PANE_KEY (or ORCA_AGENT_PANE) is non-empty.
var orcaKeys = []string{
	"ORCA_PANE_KEY", "ORCA_AGENT_PANE", "ORCA_TAB_ID", "ORCA_TERMINAL_HANDLE", "ORCA_WORKTREE_ID", "ORCA_WORKSPACE_ID",
	"ORCA_AGENT_HOOK_PORT", "ORCA_AGENT_HOOK_TOKEN", "ORCA_AGENT_HOOK_ENDPOINT", "ORCA_AGENT_HOOK_ROOT",
	"ORCA_AGENT_HOOK_ENV", "ORCA_AGENT_HOOK_VERSION", "ORCA_AGENT_HOOK_TRANSPORT", "ORCA_AGENT_HOOK_OPENCODE_TUI",
	"ORCA_AGENT_LAUNCH", "ORCA_AGENT_LAUNCH_TOKEN", "ORCA_HOOK_AGENT_PID",
	"ORCA_APP_VERSION", "ORCA_CLAUDE_PROFILE_POINTER", "ORCA_CLI_BIN_DIR", "ORCA_HISTFILE", "ORCA_IMAGE_PROTOCOL",
	"ORCA_NODE_OPTIONS", "ORCA_NODE_REPL_EXTERNAL_MODULE", "ORCA_OMP_FRESH_CONFIG", "ORCA_OMP_STATUS_EXTENSION",
	"ORCA_OPENCODE_AGENT", "ORCA_RENDERER_HEAP_MB", "ORCA_RUNTIME_SOURCE_ID", "ORCA_RUNTIME_SOURCE_INCARNATION",
	"ORCA_RUNTIME_SOURCE_PROFILE_PATH", "ORCA_SERVE_RUNTIME", "ORCA_USER_DATA_PATH",
	"ORCA_COMPUTER_SIDECAR", "ORCA_OPENCODE_CONFIG_DIR", "ORCA_SHELL_FEATURES", "ORCA_WATCHER_CANARY_DIR",
}

// browserName is the program Argo's BROWSER names.
const browserName = "argo-browser"

// WriteBrowser writes dir/argo-browser, the BROWSER of Argo's terminals and
// Agents (FT64-02): links that Python's webbrowser, sensible-browser, gh and
// the like open go to `loomd ui url`, which the window opens like a
// ⌘/Ctrl+click on a terminal link, instead of the launcher's opener (Orca's
// `orca open-url`). It is one word on purpose: sensible-browser runs
// "$BROWSER" as a single command and Python (3.11, measured) runs a BROWSER
// with spaces only when it carries %s. The file is rewritten only when its
// content changes.
func WriteBrowser(dir, loomd string) (string, error) {
	if err := paths.PrivateDir(dir); err != nil {
		return "", err
	}
	path := filepath.Join(dir, browserName)
	quoted := "'" + strings.ReplaceAll(loomd, "'", `'\''`) + "'"
	body := "#!/bin/sh\n# Argo: open a link in the Argo window (FT64-02). Written by argo serve.\nexec " + quoted + " ui url \"$@\"\n"
	if old, err := paths.ReadIdentity(path); err == nil && string(old) == body {
		return path, nil
	}
	tmp, err := os.CreateTemp(dir, "."+browserName+".tmp-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0700); err != nil {
		tmp.Close()
		return "", err
	}
	if _, err := tmp.WriteString(body); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return "", err
	}
	return path, nil
}

// OwnBrowser is this process's BROWSER when it is Argo's (serve sets it at
// start-up), else "".
func OwnBrowser() string {
	if v := os.Getenv("BROWSER"); ownBrowser(v) {
		return v
	}
	return ""
}

func ownBrowser(v string) bool { return filepath.IsAbs(v) && filepath.Base(v) == browserName }

// Inherited reports whether key=value is launcher state rather than the
// user's. Argo's own TERM_PROGRAM and BROWSER are not.
func Inherited(key, value string) bool {
	if key == "TERM_PROGRAM" && value == Program || key == "BROWSER" && ownBrowser(value) {
		return false
	}
	if slices.Contains(runtimeKeys, key) {
		_, dropped := userLibs(value, "")
		return dropped
	}
	if slices.Contains(hostKeys, key) || slices.Contains(sessionKeys, key) {
		return true
	}
	if want, ok := toolValues[key]; ok {
		return value == want
	}
	for _, p := range prefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

// Strip returns env without inherited entries; a library path keeps the
// user's directories.
func Strip(env []string) []string {
	appDir := lookup(env, "APPDIR")
	kept := make([]string, 0, len(env))
	for _, e := range env {
		key, value, _ := strings.Cut(e, "=")
		if slices.Contains(runtimeKeys, key) {
			if v, _ := userLibs(value, appDir); v != "" {
				kept = append(kept, key+"="+v)
			}
			continue
		}
		if !Inherited(key, value) {
			kept = append(kept, e)
		}
	}
	return kept
}

func lookup(env []string, key string) string {
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, key+"="); ok {
			return v
		}
	}
	return ""
}

// DropBlank removes the empty entries Overrides produces. ptyd applies it to
// a new terminal's merged environment: it turns those blanks into real
// unsets, which only an older ptyd cannot do.
func DropBlank(env []string) []string {
	kept := make([]string, 0, len(env))
	for _, e := range env {
		if key, value, _ := strings.Cut(e, "="); value != "" || !Inherited(key, value) && !slices.Contains(runtimeKeys, key) {
			kept = append(kept, e)
		}
	}
	return kept
}

// Scrub removes the inherited variables from this process's own
// environment, so nothing it starts later inherits them. Each long-lived
// entry point calls it first.
func Scrub() {
	env := os.Environ()
	appDir := lookup(env, "APPDIR")
	for _, e := range env {
		key, value, _ := strings.Cut(e, "=")
		if slices.Contains(runtimeKeys, key) {
			if v, dropped := userLibs(value, appDir); v == "" {
				os.Unsetenv(key)
			} else if dropped {
				os.Setenv(key, v)
			}
			continue
		}
		if Inherited(key, value) {
			os.Unsetenv(key)
		}
	}
}

// TerminalKeys lists the known launcher variables to clear when a new
// terminal's environment is overlaid on a long-lived host's environment.
func TerminalKeys() []string {
	return slices.Concat(orcaKeys, herdrKeys, hostKeys)
}

// Overrides are CreateSpec.Env entries for a ptyd that may still hold the
// launcher in its own environment (it stays up across loomd upgrades, D56).
// exec keeps the last entry of a key, so a request can only replace an
// inherited value, not remove it. Only names whose empty value reads as
// unset are blanked: the Orca hooks test -n, the emulator markers are tested
// for content, and the dynamic loader ignores an empty LD_LIBRARY_PATH.
// TERM_PROGRAM names Argo and BROWSER is browser (Argo's, or empty).
// HISTFILE gets loginShell's own default instead
// of empty, because an empty HISTFILE makes bash keep no history. The
// session and tool entries are left to _agent's Scrub and a ptyd restart:
// a Codex check for CODEX_CI, for one, sees an empty value as set.
func Overrides(loginShell, browser string) []string {
	keys := TerminalKeys()
	env := make([]string, 0, len(keys)+len(runtimeKeys))
	for _, k := range keys {
		switch k {
		case "TERM_PROGRAM":
			env = append(env, k+"="+Program)
		case "HISTFILE":
			env = append(env, k+"="+defaultHistfile(loginShell))
		case "BROWSER":
			env = append(env, k+"="+browser)
		default:
			env = append(env, k+"=")
		}
	}
	for _, k := range runtimeKeys {
		env = append(env, k+"=")
	}
	return env
}

// ScrubDaemonHC removes inherited HC_* terminal pane variables from a long-lived
// daemon's own process environment (argo serve, argo ptyd) while keeping
// HC_SOCKET, HC_SESSION, HC_LAUNCHD_DIRECT, and ARGO_HC_SOCKET so daemons
// resolve the exact same herdr-core instance as the CLI.
func ScrubDaemonHC() {
	for _, e := range os.Environ() {
		key, _, _ := strings.Cut(e, "=")
		if strings.HasPrefix(key, "HC_") {
			switch key {
			case "HC_LAUNCHD_DIRECT", "HC_SOCKET", "HC_SESSION":
			default:
				os.Unsetenv(key)
			}
		}
	}
}

// StripHC removes all HC_* entries from env (used by ptyd before terminal.run
// so herdr-core itself injects clean HC_TERMINAL_ID, HC_TERMINAL_SOCKET, HC_SCOPE).
func StripHC(env []string) []string {
	kept := make([]string, 0, len(env))
	for _, e := range env {
		key, _, _ := strings.Cut(e, "=")
		if strings.HasPrefix(key, "HC_") {
			continue
		}
		kept = append(kept, e)
	}
	return kept
}

// StripTaskHC removes all HC_* terminal/socket variables from headless task
// environments, and for non-full-autonomy tasks also removes ARGO_HC_SOCKET
// and ARGO_HERDR_CORE_* and sets ARGO_HC_DISABLED=1 so restricted tasks cannot
// fall back to the host user's default herdr-core socket.
func StripTaskHC(env []string, fullAutonomy bool) []string {
	kept := make([]string, 0, len(env)+1)
	for _, e := range env {
		key, _, _ := strings.Cut(e, "=")
		if strings.HasPrefix(key, "HC_") {
			continue
		}
		if !fullAutonomy && (key == "ARGO_HC_SOCKET" || key == "ARGO_HC_DISABLED" || strings.HasPrefix(key, "ARGO_HERDR_CORE_")) {
			continue
		}
		kept = append(kept, e)
	}
	if !fullAutonomy {
		kept = append(kept, "ARGO_HC_DISABLED=1")
	}
	return kept
}

// PreserveAgentHC keeps HC_TERMINAL_ID, HC_TERMINAL_SOCKET, HC_SCOPE (and
// HC_LAUNCHD_DIRECT) for interactive argo _agent terminals while dropping any
// other inherited HC_* keys.
func PreserveAgentHC(env []string) []string {
	kept := make([]string, 0, len(env))
	for _, e := range env {
		key, _, _ := strings.Cut(e, "=")
		if strings.HasPrefix(key, "HC_") {
			switch key {
			case "HC_TERMINAL_ID", "HC_TERMINAL_SOCKET", "HC_SCOPE", "HC_LAUNCHD_DIRECT":
			default:
				continue
			}
		}
		kept = append(kept, e)
	}
	return kept
}

// defaultHistfile is what an interactive shell uses with HISTFILE unset:
// bash ~/.bash_history; zsh and the others keep no file (empty).
func defaultHistfile(shell string) string {
	if home, err := os.UserHomeDir(); err == nil && filepath.Base(shell) == "bash" {
		return filepath.Join(home, ".bash_history")
	}
	return ""
}
