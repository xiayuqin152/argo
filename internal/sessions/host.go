package sessions

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"loom/internal/agent/providers"
	"loom/internal/procid"
)

func isShell(name string) bool {
	switch strings.TrimPrefix(name, "-") {
	case "sh", "bash", "zsh", "fish", "dash", "ksh":
		return true
	}
	return false
}

// nonSessionCommand concerns invocation mode, never words in a prompt or
// option values. The process classifier already established the CLI engine.
func nonSessionCommand(engine string, argv []string) bool {
	argv = providers.InvocationArgs(argv)
	for i := 0; i < len(argv); i++ {
		a, _, _ := strings.Cut(argv[i], "=")
		switch a {
		case "--managed-daemon", "--listen", "--print", "--help", "-h", "--version", "-v":
			return true
		case "--":
			return false // the remaining words are the user's prompt
		case "-p":
			if engine == "claude" {
				return true // Claude print; Codex uses -p for its profile
			}
			if !strings.Contains(argv[i], "=") {
				i++
			}
		case "-c":
			if engine == "codex" && !strings.Contains(argv[i], "=") {
				i++
			}
		case "--config", "--model", "-m", "--profile", "--settings", "--resume", "-r", "--session-id", "--cwd", "--cd", "-C", "--permission-mode", "--add-dir":
			if !strings.Contains(argv[i], "=") {
				i++
			}
		default:
			if strings.HasPrefix(a, "-") {
				continue
			}
			switch a {
			case "exec", "e", "app-server", "mcp", "mcp-server", "serve", "daemon", "agents", "auth", "login", "logout", "update", "doctor", "completion":
				return true
			}
			// The first positional argument is either the command or the
			// interactive prompt. Later prompt words cannot select a mode.
			return false
		}
	}
	return false
}

func (g agentTree) interactive() bool {
	// A CLI without a controlling terminal is a script/service, even if it
	// omitted an explicit exec/print flag. Bound script sessions still have
	// rows; only the "unbound interactive session" warning uses this test.
	if g.top.TPGID <= 0 {
		return false
	}
	for _, p := range g.members {
		if nonSessionCommand(g.engine, p.Argv) {
			return false
		}
	}
	return true
}

func hostText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

// tmux provides only a numeric session id and pane id in the environment.
// Ask its local socket for display names, bounded and read-only. Missing
// tmux/socket access leaves the numeric label; no host is a dependency.
func tmuxHost(ctx context.Context, value, pane string) string {
	socket, rest, ok := strings.Cut(value, ",")
	_, session, _ := strings.Cut(rest, ",")
	label := "tmux"
	if session != "" || pane != "" {
		label += ":" + hostText(session) + "." + hostText(pane)
	}
	if !ok || !filepath.IsAbs(socket) || !strings.HasPrefix(pane, "%") {
		return label
	}
	ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	b, err := exec.CommandContext(ctx, "tmux", "-S", socket, "display-message", "-p", "-t", pane, "#{session_name}:#{window_index}.#{pane_index}").Output()
	if err == nil {
		if name := strings.TrimSpace(hostText(string(b))); name != "" {
			label = "tmux:" + name
		}
	}
	return label
}

func (t procTable) hostOf(ctx context.Context, p procid.Info, engine, entrypoint string) string {
	if strings.HasPrefix(entrypoint, "sdk-") || nonSessionCommand(engine, p.Argv) {
		return "脚本"
	}
	ancestorHost := ""
	interactiveShell := false
	cur := p
	for depth := 0; depth < 64; depth++ {
		parent, ok := t.byPID[cur.PPID]
		if !ok || parent.PID == cur.PID || parent.PID <= 1 || isHerdrHolder(parent) || isPtyd(parent) {
			break
		}
		name := strings.ToLower(parent.Name)
		switch {
		case strings.HasPrefix(name, "tmux"):
			ancestorHost = "tmux"
		case name == "screen" || strings.HasPrefix(name, "screen-"):
			ancestorHost = "screen"
		case name == "zellij" || name == "dvtm" || name == "abduco":
			ancestorHost = "其他终端复用器"
		case isShell(name):
			if interactiveShell || t.engines[parent.PID] != "" {
				break // configured interactive CLI wrapper, not a script host
			}
			for i, a := range parent.Argv {
				if i == 0 {
					continue
				}
				if a == "-c" || (!strings.HasPrefix(a, "-") && a != "") {
					return "脚本"
				}
			}
			// The nearest interactive shell owns the launch. Its own
			// ancestors may have bootstrapped the terminal with a script.
			interactiveShell = true
		case name == "python" || strings.HasPrefix(name, "python3") || name == "ruby":
			if !interactiveShell {
				return "脚本"
			}
		}
		if ancestorHost != "" {
			break
		}
		cur = parent
	}
	env, _ := processEnv(p.PID, p.Start, "TMUX", "TMUX_PANE", "STY", "ORCA_TERMINAL_HANDLE", "TERM_PROGRAM", "ZELLIJ", "HERDR_PANE_ID", "HC_TERMINAL_ID")
	switch {
	case env["TMUX"] != "":
		return tmuxHost(ctx, env["TMUX"], env["TMUX_PANE"])
	case env["STY"] != "":
		return "screen:" + hostText(env["STY"])
	case env["ZELLIJ"] != "":
		return "其他终端复用器"
	case ancestorHost != "":
		return ancestorHost
	case env["ORCA_TERMINAL_HANDLE"] != "" || strings.EqualFold(env["TERM_PROGRAM"], "orca"):
		return "Orca 终端"
	case env["HERDR_PANE_ID"] != "":
		return "Herdr (" + hostText(env["HERDR_PANE_ID"]) + ")"
	case env["HC_TERMINAL_ID"] != "":
		return "Herdr (" + hostText(env["HC_TERMINAL_ID"]) + ")"
	default:
		return "其他终端"
	}
}
