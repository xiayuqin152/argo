package server

import (
	"fmt"
	"strconv"
	"strings"

	"loom/internal/agent/providers"
	"loom/internal/procid"
)

// An external browser caller (an Agent CLI, or its MCP server, that Argo did
// not start) is told apart from every other one by the session key the gate
// derives from the connecting process. The key decides which browser tab
// (group) the caller owns, so it must name one Agent, not one command:
//
//   - A Claude Code or Codex Bash tool starts every command in a session of its
//     own, so the session's first process changes with each command, while the
//     CLI that runs them (and the MCP servers it started) stays one process.
//     The nearest ancestor that is an Agent CLI, recognised by engine as
//     terminal.unmanaged does, is therefore the key. Subagents live in that
//     process and share it; a CLI started later from the same shell is another
//     process and gets another key.
//   - Without an Agent ancestor (a command typed into an ordinary terminal) the
//     key stays the session's first process, normally the user's shell.
//   - When that process has exited (a background command outliving the shell
//     that started it) the key is the outermost live ancestor still in the
//     caller's session, else the caller itself. Neither can be shared with an
//     unrelated process: the reaper that adopted an orphan (init, a user
//     service manager) is in a session of its own and is never used.
//
// A key is "pid:start", the pair that changes when a pid is reused, and the
// browser hub drops the tabs of a key whose process is gone (BrowserSessionGone).

// browserSessionKey is the key of the external browser caller behind peer.
func browserSessionKey(peer int) (string, error) {
	chain := peerChain(peer)
	if len(chain) == 0 {
		return "", fmt.Errorf("无法读取浏览器 caller 进程")
	}
	classify := providers.NewProcessClassifier()
	for _, p := range chain {
		if !classify.MayBeAgent(p.Name) {
			continue
		}
		if engine, _ := classify.Engine(providers.ForegroundProcess{PID: p.PID, Name: p.Name, Argv: p.Argv}); engine != "" {
			return browserSessionOf(p), nil
		}
	}
	caller := chain[0]
	leader := caller.Session
	if leader <= 1 {
		leader = caller.PPID
	}
	if root, ok := procid.Stat(leader); ok && !root.Zombie {
		return browserSessionOf(root), nil
	}
	outer := caller
	for _, p := range chain[1:] {
		if sameSession(caller, p) {
			outer = p
		}
	}
	return browserSessionOf(outer), nil
}

// sameSession reports that a and b are in one session; where the kernel gives
// no session number (Darwin) the process group stands in.
func sameSession(a, b procid.Info) bool {
	if a.Session > 0 && b.Session > 0 {
		return a.Session == b.Session
	}
	return a.PGID > 0 && a.PGID == b.PGID
}

// peerChain is peer and its live ancestors, nearest first. It ends at init,
// at an ancestor that cannot be read (another user's) and after
// maxGateAncestors.
func peerChain(peer int) []procid.Info {
	var chain []procid.Info
	for pid, n := peer, 0; pid > 1 && n < maxGateAncestors; n++ {
		p, ok := procid.Stat(pid)
		if !ok || p.Zombie {
			break
		}
		chain = append(chain, p)
		if p.PPID == pid {
			break
		}
		pid = p.PPID
	}
	return chain
}

func browserSessionOf(p procid.Info) string { return fmt.Sprintf("%d:%s", p.PID, p.Start) }

// BrowserSessionGone reports that the process behind an external browser
// caller's session key has exited (a zombie has) or its pid belongs to another
// process now. An unreadable key is not gone: it is not one this package made.
func BrowserSessionGone(key string) bool {
	pid, start, ok := strings.Cut(key, ":")
	n, err := strconv.Atoi(pid)
	if !ok || err != nil || n <= 1 || start == "" {
		return false
	}
	return providers.ProcessStart(n) != start || procid.Zombie(n)
}
