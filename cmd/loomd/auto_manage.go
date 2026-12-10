package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/control"
)

const autoManageCallTimeout = 1500 * time.Millisecond

type autoPromoteParams struct {
	Command  string            `json:"command"`
	Args     []string          `json:"args,omitempty"`
	CWD      string            `json:"cwd,omitempty"`
	EnvHints map[string]string `json:"envHints,omitempty"`
	Alias    bool              `json:"alias,omitempty"`
}

type autoPromoteResult struct {
	Promote  bool     `json:"promote"`
	Reason   string   `json:"reason,omitempty"`
	Run      string   `json:"run,omitempty"`
	Launch   string   `json:"launch,omitempty"`
	ExecPath string   `json:"execPath,omitempty"`
	Argv     []string `json:"argv,omitempty"`
	ExtraEnv []string `json:"extraEnv,omitempty"`
}

func parseAutoManageArgs(args []string) (checkOnly, isAlias bool, cmd string, userArgs []string, err error) {
	i := 0
	for i < len(args) {
		switch args[i] {
		case "--check":
			checkOnly = true
			i++
		case "--alias":
			isAlias = true
			i++
		case "--":
			i++
			if i >= len(args) || args[i] == "" {
				return false, false, "", nil, errors.New("usage: argo _auto [--check] [--alias] -- <cmd> [args...]")
			}
			return checkOnly, isAlias, args[i], args[i+1:], nil
		default:
			return false, false, "", nil, errors.New("usage: argo _auto [--check] [--alias] -- <cmd> [args...]")
		}
	}
	return false, false, "", nil, errors.New("usage: argo _auto [--check] [--alias] -- <cmd> [args...]")
}

func autoManageLocalEligible() bool {
	if os.Getenv("ARGO_NO_AUTO_MANAGE") != "" {
		return false
	}
	if os.Getenv("LOOM_TERMINAL_ID") == "" {
		return false
	}
	if os.Getenv("LOOM_RUN_ID") != "" || os.Getenv("LOOM_TASK_ID") != "" {
		return false
	}
	if os.Getenv("TMUX") != "" || os.Getenv("STY") != "" {
		return false
	}
	if !isTTY(0) || !isTTY(1) {
		return false
	}
	fg, ok := tcgetpgrp(0)
	if !ok || fg != syscall.Getpgrp() {
		return false
	}
	return true
}

// mergeEnv overlays KEY=VALUE entries in overlay onto base while preserving
// every other environment variable (VIRTUAL_ENV, PATH, inline VAR=val, HC_*).
func mergeEnv(base, overlay []string) []string {
	out := append([]string(nil), base...)
	for _, entry := range overlay {
		key, val, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		out = replaceOrAppendEnv(out, key, val)
	}
	return out
}

func execAutoFallback(cmd string, userArgs []string, isAlias bool) error {
	if isAlias {
		inner := providers.LoginShellCommand(append([]string{cmd}, userArgs...))
		bin := inner[0]
		if !filepath.IsAbs(bin) {
			resolved, err := exec.LookPath(bin)
			if err != nil && !(errors.Is(err, exec.ErrDot) && resolved != "") {
				fmt.Fprintf(os.Stderr, "%s: command not found\n", cmd)
				os.Exit(127)
			}
			bin = resolved
		}
		env := mergeEnv(os.Environ(), []string{"ARGO_NO_AUTO_MANAGE=1"})
		if err := syscall.Exec(bin, inner, env); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", cmd, err)
			os.Exit(126)
		}
		return nil
	}
	realPath, err := exec.LookPath(cmd)
	if err != nil && !(errors.Is(err, exec.ErrDot) && realPath != "") {
		fmt.Fprintf(os.Stderr, "%s: command not found\n", cmd)
		os.Exit(127)
	}
	argv := append([]string{cmd}, userArgs...)
	if err := syscall.Exec(realPath, argv, os.Environ()); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", cmd, err)
		os.Exit(126)
	}
	return nil
}

// autoManageCommand implements the hidden foreground helper invoked by Argo's
// interactive shell aliases:
//
//	argo _auto [--check] [--alias] -- <cmd> [args...]
//
// On promotion it syscall.Execs `<stableExe> _agent <run> -- <cli> ...` in the
// exact same PID; on any decline, refusal, timeout, or exec failure it
// transparently falls back to syscall.Execing the real command so the user's
// invocation never breaks.
func autoManageCommand(args []string) error {
	checkOnly, isAlias, cmd, userArgs, err := parseAutoManageArgs(args)
	if err != nil {
		if checkOnly {
			os.Exit(1)
		}
		return usageError(err)
	}
	if !autoManageLocalEligible() {
		if checkOnly {
			os.Exit(1)
		}
		return execAutoFallback(cmd, userArgs, isAlias)
	}

	cwd, _ := os.Getwd()
	envHints := map[string]string{}
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		if v := os.Getenv(k); v != "" {
			envHints[k] = v
		}
	}
	if v, ok := os.LookupEnv("PATH"); ok {
		envHints["PATH"] = v
	}
	params := autoPromoteParams{
		Command:  cmd,
		Args:     userArgs,
		CWD:      cwd,
		EnvHints: envHints,
		Alias:    isAlias,
	}

	ctx, cancel := context.WithTimeout(context.Background(), autoManageCallTimeout)
	defer cancel()

	var resp autoPromoteResult
	method := "terminal.promote"
	if checkOnly {
		method = "terminal.promote.check"
	}
	if err := control.Call(ctx, method, params, &resp); err != nil || !resp.Promote {
		if checkOnly {
			os.Exit(1)
		}
		return execAutoFallback(cmd, userArgs, isAlias)
	}
	if checkOnly {
		os.Exit(0)
	}
	if resp.ExecPath == "" || len(resp.Argv) == 0 {
		return execAutoFallback(cmd, userArgs, isAlias)
	}

	mergedEnv := mergeEnv(os.Environ(), resp.ExtraEnv)
	if err := syscall.Exec(resp.ExecPath, resp.Argv, mergedEnv); err != nil {
		return execAutoFallback(cmd, userArgs, isAlias)
	}
	return nil
}
