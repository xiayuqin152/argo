package hostenv

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// U175: every process Argo starts finds the CLIs the user installed into
// their own tool directories (extcli, libra-cli, spc, chat-cli …) by name.
// A loomd started by systemd or launchd has PATH=/usr/bin:/bin, and a login
// shell's /etc/profile may set PATH afresh (Debian), so the directories are
// put back in front wherever a PATH is built: the process's own (serve and
// _agent at start), every child environment, an Agent's login-shell PATH,
// and after the rc files of a terminal shell or a worktree script
// (ToolPathShell).

// ToolDirs are the user's tool directories, in the order they go in front.
func ToolDirs() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	return []string{filepath.Join(home, ".local", "bin"), filepath.Join(home, ".npm-global", "bin")}
}

// ToolPath is path with each existing ToolDir it lacks put in front.
func ToolPath(path string) string {
	have := filepath.SplitList(path)
	var add []string
	for _, d := range ToolDirs() {
		if info, err := os.Stat(d); err == nil && info.IsDir() && !slices.Contains(have, d) {
			add = append(add, d)
		}
	}
	if len(add) == 0 {
		return path
	}
	if path == "" {
		return strings.Join(add, string(filepath.ListSeparator))
	}
	return strings.Join(append(add, path), string(filepath.ListSeparator))
}

// EnsureToolPath gives this process ToolPath(PATH): what it runs and its own
// exec.LookPath see the tool directories.
func EnsureToolPath() {
	if p := ToolPath(os.Getenv("PATH")); p != os.Getenv("PATH") {
		os.Setenv("PATH", p)
	}
}

// LoginPath puts the login shell's PATH in front of path (the process's own):
// loginPath's entries in their order, then the ones path has besides, each
// directory once, with ToolPath as the fallback. A process that started from
// systemd, launchd or another daemon rather than a terminal reads the user's
// rc directories through it (CLI detection, checks, the children it starts),
// and nothing is tied to this machine's directory names.
func LoginPath(loginPath, path string) string {
	seen := map[string]bool{}
	var out []string
	for _, list := range []string{loginPath, path} {
		for _, d := range filepath.SplitList(list) {
			if d == "" {
				continue
			}
			d = filepath.Clean(d)
			if !seen[d] {
				seen[d] = true
				out = append(out, d)
			}
		}
	}
	return ToolPath(strings.Join(out, string(filepath.ListSeparator)))
}

// ToolPathEnv rewrites every PATH entry of env with ToolPath.
func ToolPathEnv(env []string) []string {
	for i, e := range env {
		if v, ok := strings.CutPrefix(e, "PATH="); ok {
			env[i] = "PATH=" + ToolPath(v)
		}
	}
	return env
}

// ToolPathShell is ToolPath in POSIX sh (bash and zsh read it too), for after
// the user's rc files ran.
const ToolPathShell = `for __argo_d in "$HOME/.npm-global/bin" "$HOME/.local/bin"; do
  case ":$PATH:" in *":$__argo_d:"*) ;; *) [ -d "$__argo_d" ] && PATH="$__argo_d${PATH:+:$PATH}" ;; esac
done
unset __argo_d
export PATH
`

// LookPath finds an executable name in path the way a shell would.
func LookPath(name, path string) string {
	for _, d := range filepath.SplitList(path) {
		if d == "" {
			continue
		}
		p := filepath.Join(d, name)
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() && info.Mode()&0111 != 0 {
			return p
		}
	}
	return ""
}
