package ptyd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"loom/internal/agent/providers"
	"loom/internal/hostenv"
	"loom/internal/paths"
)

// Shell integration: a login shell started by ptyd (bash or zsh) loads a
// minimal rc file of Loom's that first sources the user's own startup files
// as the shell would, then reports the working directory (OSC 7) and the
// prompt and command boundaries (OSC 133 A, C, D, and E with the command
// line, see blocks.go). The user's files are
// never changed; Loom's live in its private state directory.

// shellIntegration makes sure the rc files are in place (they are checked
// at every start, so a removed or edited file comes back) and returns their
// directory, <state>/shell.
func shellIntegration() (string, error) {
	state, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(state, "shell")
	return dir, writeShellFiles(dir)
}

// Both hooks keep their existing bounded, control-free OSC E text. The
// optional named companion records any loss before ptyd can observe it.
// This syntax is shared by bash and zsh; no command text is evaluated.
const shellCommandText = `    local captured=${l:0:1000} command_text_state=complete
    [[ $captured == "$l" ]] || command_text_state=truncated
    l=${captured//[[:cntrl:]]/ }
    if [[ $command_text_state == complete && $l != "$captured" ]]; then
      command_text_state=normalized
    fi
    printf '\033]133;E;%s\007\033]133;LoomCommandTextState;%s\007' "$l" "$command_text_state"
`

const bashRC = `# Argo shell integration, written by argo ptyd. Not a user file: it is
# loaded with --init-file instead of the login files, which it sources
# itself first, exactly as a login bash would.
[ -r /etc/profile ] && . /etc/profile
if [ -r ~/.bash_profile ]; then . ~/.bash_profile
elif [ -r ~/.bash_login ]; then . ~/.bash_login
elif [ -r ~/.profile ]; then . ~/.profile
fi
` + hostenv.ToolPathShell + `if [ -z "$__loom_si" ]; then
  __loom_si=1
  __loom_first=1
  __loom_prompt() {
    local ec=$?
    [ -n "${LOOM_DEVICE_ENV:-}" ] && [ -r "$LOOM_DEVICE_ENV" ] && . "$LOOM_DEVICE_ENV"
    [ -z "$__loom_first" ] && printf '\033]133;D;%s\007' "$ec"
    __loom_first=
    __loom_hn=$HISTCMD
    printf '\033]7;file://%s%s\007' "${HOSTNAME:-}" "$PWD"
    printf '\033]133;A\007'
    return $ec
  }
  # The command line (OSC 133;E): history's newest entry, when it is this
  # command's (a command history leaves out, by HISTCONTROL or set +o
  # history, has no newer entry than the one before the prompt).
  __loom_cmd() {
    local l
    [[ -o history ]] || return 0
    # Keep data newlines: command substitution would otherwise strip all
    # trailing newlines. Remove only the sentinel and history's terminator.
    l=$(HISTTIMEFORMAT= builtin history 1 2>/dev/null && printf .) || return 0
    l=${l%.}
    l=${l%$'\n'}
    [[ $l =~ ^\ *([0-9]+)[\ \*]\ (.*)$ ]] || return 0
    (( BASH_REMATCH[1] >= __loom_hn )) || return 0
    l=${BASH_REMATCH[2]}
` + shellCommandText + `  }
  PROMPT_COMMAND="__loom_prompt${PROMPT_COMMAND:+;$PROMPT_COMMAND}"
  if shopt -q promptvars; then
    PS0="${PS0:-}"'$(__loom_cmd)'$'\033]133;C\007'
  else
    PS0="${PS0:-}"$'\033]133;C\007'
  fi
fi
`

// zshStartup sources the user's file of the same name with ZDOTDIR set to
// the user's, then points ZDOTDIR back here for the next file.
func zshStartup(name string) string {
	return fmt.Sprintf(`# Argo shell integration, written by argo ptyd. Not a user file.
__loom_zd=$ZDOTDIR
ZDOTDIR=${LOOM_USER_ZDOTDIR:-$HOME}
[[ -r $ZDOTDIR/%[1]s ]] && . $ZDOTDIR/%[1]s
LOOM_USER_ZDOTDIR=$ZDOTDIR
ZDOTDIR=$__loom_zd
unset __loom_zd
`, name)
}

const zshHooks = `if [[ -z $__loom_si ]]; then
  __loom_si=1
  __loom_ran=
  __loom_precmd() {
    local ec=$?
    [[ -n ${LOOM_DEVICE_ENV:-} && -r $LOOM_DEVICE_ENV ]] && source "$LOOM_DEVICE_ENV"
    [[ -n $__loom_ran ]] && printf '\033]133;D;%s\007' $ec
    __loom_ran=
    printf '\033]7;file://%s%s\007' "$HOST" "$PWD"
    printf '\033]133;A\007'
  }
  __loom_preexec() {
    __loom_ran=1
    local l=$3
` + shellCommandText + `    printf '\033]133;C\007'
  }
  autoload -Uz add-zsh-hook
  add-zsh-hook precmd __loom_precmd
  add-zsh-hook preexec __loom_preexec
fi
`

// zshDone hands ZDOTDIR back to the user once the last startup file ran.
const zshDone = `ZDOTDIR=$LOOM_USER_ZDOTDIR
unset LOOM_USER_ZDOTDIR
`

func shellFiles() map[string]string {
	return map[string]string{
		"bash/rc.bash":  bashRC,
		"zsh/.zshenv":   zshStartup(".zshenv"),
		"zsh/.zprofile": zshStartup(".zprofile"),
		// U175: after the user's files, which may set PATH afresh.
		"zsh/.zshrc":  zshStartup(".zshrc") + hostenv.ToolPathShell + zshHooks + "[[ -o login ]] || {\n" + zshDone + "}\n",
		"zsh/.zlogin": zshStartup(".zlogin") + hostenv.ToolPathShell + zshDone,
	}
}

// writeShellFiles (re)writes the rc files into dir when they differ.
func writeShellFiles(dir string) error {
	for _, d := range []string{filepath.Dir(dir), dir, filepath.Join(dir, "bash"), filepath.Join(dir, "zsh")} {
		if err := paths.PrivateDir(d); err != nil {
			return err
		}
	}
	for name, content := range shellFiles() {
		path := filepath.Join(dir, name)
		if old, err := os.ReadFile(path); err == nil && string(old) == content {
			continue
		}
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, []byte(content), 0600); err != nil {
			return err
		}
		if err := os.Rename(tmp, path); err != nil {
			os.Remove(tmp)
			return err
		}
	}
	return nil
}

// integrateShell rewrites a login shell's argv and environment so it loads
// Loom's rc files. Shells other than bash and zsh run unchanged.
func integrateShell(dir string, argv, env []string) ([]string, []string) {
	switch filepath.Base(argv[0]) {
	case "bash":
		// --init-file replaces the login files, which the rc file sources.
		return []string{argv[0], "--init-file", filepath.Join(dir, "bash", "rc.bash"), "-i"}, env
	case "zsh":
		user := lookupEnv(env, "ZDOTDIR")
		if user == "" {
			user = lookupEnv(env, "HOME")
		}
		return argv, append(env, "LOOM_USER_ZDOTDIR="+user, "ZDOTDIR="+filepath.Join(dir, "zsh"))
	}
	return argv, env
}

// lookupEnv is the last value of key in env.
func lookupEnv(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if k, v, ok := strings.Cut(env[i], "="); ok && k == key {
			return v
		}
	}
	return ""
}

// FallbackShellHandoff computes the integrated login-shell argv and environment
// pre-written by `argo _agent` into <runDir>/shell-handoff.json so an exiting
// CLI still hands its terminal back to a shell even if ptyd is temporarily down.
func FallbackShellHandoff(terminalID, termContext string, baseEnv []string) ([]string, []string) {
	argv := []string{LoginShell(), "-l"}
	cleaned := hostenv.StripHC(providers.ChildEnvironment(baseEnv))
	kept := make([]string, 0, len(cleaned)+6)
	for _, e := range cleaned {
		key, _, _ := strings.Cut(e, "=")
		switch key {
		case "TERM", "COLORTERM", "NO_COLOR", "LOOM_TERMINAL_ID", "LOOM_CONTEXT", "LOOM_USER_ZDOTDIR":
		default:
			kept = append(kept, e)
		}
	}
	kept = append(kept,
		"TERM_PROGRAM="+hostenv.Program,
		"TERM=xterm-256color",
		"COLORTERM=truecolor",
		"LOOM_TERMINAL_ID="+terminalID,
		"LOOM_CONTEXT="+termContext,
	)
	env := hostenv.DropBlank(providers.ColorEnvironment(kept))
	if dir, err := shellIntegration(); err == nil {
		return integrateShell(dir, argv, env)
	}
	return argv, env
}
