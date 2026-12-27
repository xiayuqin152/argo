package ptyd

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/hostenv"
	"loom/internal/install"
	"loom/internal/paths"
)

// Shell integration: a login shell started by ptyd (bash or zsh) loads a
// minimal rc file of Loom's that first sources the user's own startup files
// as the shell would, then reports the working directory (OSC 7) and the
// prompt and command boundaries (OSC 133 A, C, D, and E with the command
// line, see blocks.go). The user's files are
// never changed; Loom's live in its private state directory.

// Only ptyd refreshes installed hooks. An older _agent handing off
// to the first login shell can still supply missing files.
func shellIntegration(refresh bool) (string, error) {
	dir, err := shellDir()
	if err != nil {
		return "", err
	}
	return dir, writeShellFiles(dir, refresh)
}

func shellDir() (string, error) {
	state, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(state, "shell"), nil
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
__argo_auto_rc="${BASH_SOURCE[0]%/*}/../auto-aliases.sh"
[ -r "$__argo_auto_rc" ] && . "$__argo_auto_rc"
unset __argo_auto_rc
`

// zshUserDotDir restores the user's ZDOTDIR, including when it is unset.
const zshUserDotDir = `if (( ${+LOOM_USER_ZDOTDIR} )); then
  ZDOTDIR=$LOOM_USER_ZDOTDIR
else
  unset ZDOTDIR
fi
`

// zshStartup sources the user's file of the same name and saves any change
// to ZDOTDIR before pointing it back here for the next file.
func zshStartup(name string) string {
	return `# Argo shell integration, written by argo ptyd. Not a user file.
__loom_zd=$ZDOTDIR
` + zshUserDotDir + fmt.Sprintf(`[[ -r "${ZDOTDIR-$HOME}/%[1]s" ]] && . "${ZDOTDIR-$HOME}/%[1]s"
if (( ${+ZDOTDIR} )); then
  LOOM_USER_ZDOTDIR=$ZDOTDIR
else
  unset LOOM_USER_ZDOTDIR
fi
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

// zshAutoAliases sources Argo's optional interactive auto-manage aliases while
// ZDOTDIR still points at <state>/shell/zsh.
const zshAutoAliases = `__argo_auto_rc="${ZDOTDIR:-}/../auto-aliases.sh"
[[ -r "$__argo_auto_rc" ]] && . "$__argo_auto_rc"
unset __argo_auto_rc
`

// zshDone hands ZDOTDIR back to the user once the last startup file ran.
const zshDone = zshUserDotDir + "unset LOOM_USER_ZDOTDIR\n"

func shellFiles() map[string]string {
	return map[string]string{
		"bash/rc.bash":  bashRC,
		"zsh/.zshenv":   zshStartup(".zshenv"),
		"zsh/.zprofile": zshStartup(".zprofile"),
		// U175: after the user's files, which may set PATH afresh.
		"zsh/.zshrc":  zshStartup(".zshrc") + hostenv.ToolPathShell + zshHooks + zshAutoAliases + "[[ -o login ]] || {\n" + zshDone + "}\n",
		"zsh/.zlogin": zshStartup(".zlogin") + hostenv.ToolPathShell + zshDone,
	}
}

func writeShellFiles(dir string, refresh bool) error {
	for _, d := range []string{filepath.Dir(dir), dir, filepath.Join(dir, "bash"), filepath.Join(dir, "zsh")} {
		if err := paths.PrivateDir(d); err != nil {
			return err
		}
	}
	for name, content := range shellFiles() {
		if err := writeShellFileAtomic(filepath.Join(dir, name), content, refresh); err != nil {
			return err
		}
	}
	aliases := filepath.Join(dir, "auto-aliases.sh")
	// serve owns the login catalog. A ptyd with a different PATH can fill
	// a missing file, but must not replace the server's discovered aliases.
	if err := existingShellFile(aliases); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Aliases are optional. A bad profile must not disable the prompt hooks
	// or replace the last good aliases with an empty script.
	profiles, err := providers.SnapshotProfiles()
	if err == nil {
		err = writeShellFileAtomic(aliases, autoAliasesContent(profiles), false)
	}
	if err != nil {
		log.Printf("auto-manage: cannot install shell aliases: %v", err)
	}
	return nil
}

// RefreshAutoAliases regenerates <state>/shell/auto-aliases.sh atomically from
// the current profile catalog (called on daemon startup and after profile or
// auto-manage setting edits).
func RefreshAutoAliases(profiles []model.Profile) error {
	dir, err := shellDir()
	if err != nil {
		return err
	}
	for _, d := range []string{filepath.Dir(dir), dir} {
		if err := paths.PrivateDir(d); err != nil {
			return err
		}
	}
	return writeShellFileAtomic(filepath.Join(dir, "auto-aliases.sh"), autoAliasesContent(profiles), true)
}

var validAutoAliasName = regexp.MustCompile(`^[A-Za-z0-9._+-]+$`)

type autoAliasEntry struct {
	cmd     string
	isAlias bool
}

func autoAliasEntries(profiles []model.Profile) []autoAliasEntry {
	hidden := map[string]bool{}
	seen := map[string]int{}
	var entries []autoAliasEntry
	add := func(cmd string, isAlias bool) {
		cmd = strings.TrimSpace(cmd)
		if cmd == "" || strings.ContainsRune(cmd, filepath.Separator) || !validAutoAliasName.MatchString(cmd) {
			return
		}
		if idx, ok := seen[cmd]; ok {
			if isAlias {
				entries[idx].isAlias = true
			}
			return
		}
		seen[cmd] = len(entries)
		entries = append(entries, autoAliasEntry{cmd: cmd, isAlias: isAlias})
	}
	for _, p := range profiles {
		if p.Hidden {
			hidden[strings.TrimSpace(p.Command)] = true
		}
	}
	for _, builtin := range []string{"claude", "codex"} {
		if !hidden[builtin] {
			add(builtin, false)
		}
	}
	for _, p := range profiles {
		if p.Hidden || (p.Engine != "claude" && p.Engine != "codex") {
			continue
		}
		add(p.Command, p.Alias)
	}
	return entries
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func renderAutoAliases(argoBin string, profiles []model.Profile) string {
	entries := autoAliasEntries(profiles)
	var b strings.Builder
	b.WriteString("# Argo auto-manage CLI shell integration, written by argo. Not a user file.\n")
	b.WriteString("__argo_bin=" + shellSingleQuote(argoBin) + "\n\n")
	b.WriteString(`__argo_auto_bypass() {
  [ -n "${ARGO_NO_AUTO_MANAGE:-}" ] && return 0
  [ -z "${LOOM_TERMINAL_ID:-}" ] && return 0
  [ -n "${LOOM_RUN_ID:-}" ] && return 0
  [ -n "${LOOM_TASK_ID:-}" ] && return 0
  [ -n "${TMUX:-}" ] && return 0
  [ -n "${STY:-}" ] && return 0
  [ -t 0 ] && [ -t 1 ] || return 0
  [ -n "${__argo_bin:-}" ] && [ -x "$__argo_bin" ] || return 0
  return 1
}

__argo_auto_cli() {
  local __cmd="$1"
  shift
  if __argo_auto_bypass; then
    command -- "$__cmd" "$@"
    return $?
  fi
  "$__argo_bin" _auto -- "$__cmd" "$@"
}

__argo_auto_cli_fn() {
  local __cmd="$1"
  shift
  if ! __argo_auto_bypass && "$__argo_bin" _auto --check --alias -- "$__cmd" "$@"; then
    "$__argo_bin" _auto --alias -- "$__cmd" "$@"
    return $?
  fi
  local __had=0 __prev="${ARGO_NO_AUTO_MANAGE:-}" __ec=0
  [ -n "${ARGO_NO_AUTO_MANAGE+x}" ] && __had=1
  ARGO_NO_AUTO_MANAGE=1
  export ARGO_NO_AUTO_MANAGE
  "__argo_orig_fn_$__cmd" "$@" || __ec=$?
  if [ "$__had" = "1" ]; then
    ARGO_NO_AUTO_MANAGE="$__prev"
  else
    unset ARGO_NO_AUTO_MANAGE
  fi
  return $__ec
}

__argo_auto_eval_orig() {
  local __cmd="$1" __orig="$2" __ec=0
  shift 2
  local -x ARGO_NO_AUTO_MANAGE=1
  unalias -- "$__cmd" 2>/dev/null || true
  eval "__argo_auto_eval_fn() {
$__orig \"\$@\"
}" || __ec=$?
  alias -- "$__cmd=__argo_auto_cli_alias $__cmd"
  if [ "$__ec" -ne 0 ]; then
    unset -f __argo_auto_eval_fn 2>/dev/null || true
    return "$__ec"
  fi
  __argo_auto_eval_fn "$@" || __ec=$?
  unset -f __argo_auto_eval_fn 2>/dev/null || true
  return "$__ec"
}

if [ -n "${ZSH_VERSION:-}" ]; then
  typeset -gA __argo_orig_aliases 2>/dev/null || true
  __argo_auto_cli_alias() {
    local __cmd="$1"
    shift
    local __orig="${__argo_orig_aliases[$__cmd]:-}"
    if [ -z "$__orig" ]; then
      command -- "$__cmd" "$@"
      return $?
    fi
    if __argo_auto_bypass; then
      __argo_auto_eval_orig "$__cmd" "$__orig" "$@"
      return $?
    fi
    if "$__argo_bin" _auto --check --alias -- "$__cmd" "$@"; then
      "$__argo_bin" _auto --alias -- "$__cmd" "$@"
      return $?
    fi
    __argo_auto_eval_orig "$__cmd" "$__orig" "$@"
  }
  __argo_install_auto_alias() {
    local __cmd="$1" __is_alias="$2" __kind
    __kind=$(whence -w -- "$__cmd" 2>/dev/null) || __kind=""
    case "$__kind" in
      *": alias")
        if [ "$__is_alias" = "1" ]; then
          local __cur="${aliases[$__cmd]:-}"
          case "$__cur" in
            ""|__argo_auto_cli*) ;;
            *)
              __argo_orig_aliases[$__cmd]="$__cur"
              alias -- "$__cmd=__argo_auto_cli_alias $__cmd"
              ;;
          esac
        fi
        ;;
      *": function")
        if [ "$__is_alias" = "1" ]; then
          local __cur="${functions[$__cmd]:-}"
          case "$__cur" in
            ""|*__argo_auto_cli_fn*|*"builtin autoload -X"*) ;;
            *)
              setopt localoptions noaliases 2>/dev/null || true
              functions[__argo_orig_fn_$__cmd]="$__cur"
              functions[$__cmd]="__argo_auto_cli_fn '$__cmd' \"\$@\""
              ;;
          esac
        fi
        ;;
      *": builtin"|*": reserved")
        ;;
      *)
        alias -- "$__cmd=__argo_auto_cli $__cmd"
        ;;
    esac
  }
elif [ -n "${BASH_VERSION:-}" ]; then
  if [ "${BASH_VERSINFO[0]:-0}" -ge 4 ] 2>/dev/null; then
    eval 'declare -A __argo_orig_aliases' 2>/dev/null || true
    __argo_auto_cli_alias() {
      local __cmd="$1"
      shift
      local __orig="${__argo_orig_aliases[$__cmd]:-}"
      if [ -z "$__orig" ]; then
        command -- "$__cmd" "$@"
        return $?
      fi
      if __argo_auto_bypass; then
        __argo_auto_eval_orig "$__cmd" "$__orig" "$@"
        return $?
      fi
      if "$__argo_bin" _auto --check --alias -- "$__cmd" "$@"; then
        "$__argo_bin" _auto --alias -- "$__cmd" "$@"
        return $?
      fi
      __argo_auto_eval_orig "$__cmd" "$__orig" "$@"
    }
  fi
  __argo_install_auto_alias() {
    local __cmd="$1" __is_alias="$2" __kind
    __kind=$(type -t -- "$__cmd" 2>/dev/null) || __kind=""
    case "$__kind" in
      alias)
        if [ "$__is_alias" = "1" ] && [ "${BASH_VERSINFO[0]:-0}" -ge 4 ] 2>/dev/null; then
          local __cur="${BASH_ALIASES[$__cmd]:-}"
          case "$__cur" in
            ""|__argo_auto_cli*) ;;
            *)
              __argo_orig_aliases["$__cmd"]="$__cur"
              alias -- "$__cmd=__argo_auto_cli_alias $__cmd"
              ;;
          esac
        fi
        ;;
      function)
        if [ "$__is_alias" = "1" ]; then
          local __body __had_ea=0
          __body=$(declare -f -- "$__cmd" 2>/dev/null) || __body=""
          case "$__body" in
            ""|*__argo_auto_cli_fn*) ;;
            *)
              if shopt -q expand_aliases 2>/dev/null; then
                __had_ea=1
                shopt -u expand_aliases
              fi
              if eval -- "__argo_orig_fn_${__body}" 2>/dev/null; then
                eval -- "$__cmd () { __argo_auto_cli_fn '$__cmd' \"\$@\"; }"
              fi
              [ "$__had_ea" = "1" ] && shopt -s expand_aliases
              ;;
          esac
        fi
        ;;
      builtin|keyword)
        ;;
      *)
        alias -- "$__cmd=__argo_auto_cli $__cmd"
        ;;
    esac
  }
fi

if [ -n "${ZSH_VERSION:-}${BASH_VERSION:-}" ]; then
`)
	for _, e := range entries {
		flag := "0"
		if e.isAlias {
			flag = "1"
		}
		fmt.Fprintf(&b, "  __argo_install_auto_alias %s %s\n", shellSingleQuote(e.cmd), flag)
	}
	b.WriteString("  unset -f __argo_install_auto_alias 2>/dev/null || true\nfi\n")
	return b.String()
}

func autoAliasesContent(profiles []model.Profile) string {
	exe, err := paths.Executable()
	if err != nil {
		exe = ""
	} else {
		exe = install.StablePath(exe)
	}
	return renderAutoAliases(exe, profiles)
}

func existingShellFile(path string) error {
	info, err := os.Lstat(path)
	if err == nil && (!info.Mode().IsRegular() || info.Mode().Perm()&0400 == 0) {
		return fmt.Errorf("%s is not a readable shell file", path)
	}
	return err
}

func writeShellFileAtomic(path, content string, refresh bool) error {
	if !refresh {
		if err := existingShellFile(path); !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else if old, err := os.ReadFile(path); err == nil && string(old) == content {
		return nil
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err = f.WriteString(content); err == nil {
		err = f.Chmod(0600)
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if refresh {
		return os.Rename(tmp, path)
	}
	// Publish only if no newer file has been installed since the check.
	if err := os.Link(tmp, path); !errors.Is(err, os.ErrExist) {
		return err
	}
	return existingShellFile(path)
}

// integrateShell rewrites a login shell's argv and environment so it loads
// Loom's rc files. Shells other than bash and zsh run unchanged.
func integrateShell(dir string, argv, env []string) ([]string, []string) {
	switch filepath.Base(argv[0]) {
	case "bash":
		// --init-file replaces the login files, which the rc file sources.
		return []string{argv[0], "--init-file", filepath.Join(dir, "bash", "rc.bash"), "-i"}, env
	case "zsh":
		// Terminal overrides follow the base environment. Keep the last
		// assignment, distinguishing ZDOTDIR= from an absent variable.
		zshEnv := make([]string, 0, len(env)+1)
		var saved string
		for _, entry := range env {
			key, _, _ := strings.Cut(entry, "=")
			switch key {
			case "ZDOTDIR":
				saved = "LOOM_USER_" + entry
			case "LOOM_USER_ZDOTDIR":
				continue
			default:
				zshEnv = append(zshEnv, entry)
			}
		}
		if saved != "" {
			zshEnv = append(zshEnv, saved)
		}
		return argv, append(zshEnv, "ZDOTDIR="+filepath.Join(dir, "zsh"))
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

// FallbackShellHandoff builds the integrated login shell from the wrapper's
// environment when ptyd is unavailable at CLI exit.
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
	switch filepath.Base(argv[0]) {
	case "bash", "zsh":
		if dir, err := shellIntegration(false); err == nil {
			return integrateShell(dir, argv, env)
		}
	}
	return argv, env
}
