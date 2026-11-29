package main

import (
	"errors"
	"flag"
	"io"
	"testing"

	"loom/internal/control"
)

// docs/api.md「loomd CLI 退出码」: every bad flag or missing/unknown
// subcommand is exit 2; an explicit --help is success.
func TestCLIUsageErrorsExitTwo(t *testing.T) {
	cases := [][]string{
		{"nope"},
		{"--nope"},
		{"task"},
		{"task", "list", "--no-such-flag"},
		{"task", "status", "--no-such-flag"},
		{"task", "wait", "--no-such-flag", "x"},
		{"task", "race", "start", "--name", "x", "--no-such-flag"},
		{"task", "race", "nope"},
		{"slot"},
		{"slot", "nope"},
		{"slot", "run", "--no-such-flag"},
		{"slot", "list", "--no-such-flag"},
		{"ledger"},
		{"ledger", "nope"},
		{"ledger", "list", "--no-such-flag"},
		{"channel"},
		{"channel", "nope"},
		{"channel", "list", "--no-such-flag"},
		{"phone"},
		{"phone", "nope"},
		{"phone", "forward", "--no-such-flag"},
		{"mac"},
		{"mac", "nope"},
		{"agent"},
		{"agent", "nope"},
		{"vscode"},
		{"vscode", "nope"},
		{"vscode", "status", "--no-such-flag"},
		{"browser"},
		{"browser", "nope"},
		{"terminal"},
		{"terminal", "nope"},
		{"terminal", "read", "--no-such-flag", "x"},
		{"terminal", "read", "x", "--since", "abc"},
		{"devices"},
		{"devices", "nope"},
		{"autostart", "nope"},
		{"tailcat", "nope"},
		{"rg"},
		{"rg", "nope"},
		{"install", "--no-such-flag"},
		{"status", "--no-such-flag"},
		{"pair", "--transport", "bogus"},
		{"serve", "--port", "0"},
		{"serve", "--no-such-flag"},
		{"setup", "--no-such-flag"},
		{"doctor", "--no-such-flag"},
		{"logs", "--no-such-flag"},
		{"adb"},
		{"ext"},
		{"stop", "extra"},
		{"ptyd", "extra"},
		{"hook", "extra"},
		{"statusline", "extra"},
		{"version", "extra"},
		{"token", "extra"},
		{"rg", "status", "extra"},
		{"vscode", "status", "extra"},
		{"vscode", "stop", "extra"},
		{"channel", "list", "extra"},
		{"phone", "enable", "extra"},
		{"phone", "disable", "extra"},
		{"phone", "devices", "extra"},
		{"phone", "doctor", "extra"},
		{"phone", "install", "--no-such-flag"},
		{"phone", "screenshot", "--no-such-flag"},
		{"phone", "logcat", "--no-such-flag"},
		{"mac", "run", "--no-such-flag"},
		{"digest", "--no-such-flag"},
		{"digest", "extra"},
		{"digest", "--json", "--markdown"},
		{"digest", "send", "--no-such-flag"},
		{"digest", "send", "extra"},
		{"worktree"},
		{"worktree", "nope"},
		{"worktree", "list", "--no-such-flag"},
		{"worktree", "remove", "/tmp/x", "--no-such-flag"},
		{"worktree", "prune", "--no-such-flag"},
		{"worktree", "setup"},
		{"worktree", "setup", "nope"},
		{"worktree", "setup", "show"},
		{"worktree", "setup", "show", "/tmp/x", "--no-such-flag"},
		{"worktree", "setup", "set", "/tmp/x", "--no-such-flag"},
		{"worktree", "setup", "run", "/tmp/x", "--no-such-flag"},
		{"device"},
		{"device", "bridge"},
		{"device", "bridge", "list", "--no-such-flag"},
		{"device", "nope"},
		{"agent", "continue"},
		{"agent", "continue", "--no-such-flag"},
		{"agent", "continue", "--cancel"},
		{"index"},
		{"index", "refs", "x"},
		{"index", "def"},
		{"index", "symbols", "a", "b"},
		{"index", "def", "x", "--no-such-flag"},
	}
	for _, args := range cases {
		err := run(args)
		if code := commandExitCode(err); code != control.CodeUsage {
			t.Errorf("argo %v: exit %d, want %d (err %v)", args, code, control.CodeUsage, err)
		}
	}
	// reviewMain exits the process, so exercise its command function directly.
	if code := commandExitCode(reviewCommand([]string{"reply", "--no-such-flag"})); code != control.CodeUsage {
		t.Errorf("review reply bad flag: exit %d", code)
	}
	for _, args := range [][]string{{"list", "extra"}, {"comment", "extra"}} {
		if code := commandExitCode(reviewCommand(args)); code != control.CodeUsage {
			t.Errorf("review %v: exit %d", args, code)
		}
	}
}

func TestCLIHelpAndSuccessExitZero(t *testing.T) {
	if err := run([]string{"-h"}); err != nil {
		t.Fatalf("top-level -h: %v", err)
	}
	for _, args := range [][]string{
		{"task", "-h"},
		{"task", "list", "-h"},
		{"slot", "--help"},
		{"slot", "run", "-h"},
		{"ledger", "--help"},
		{"channel", "help"},
		{"phone", "-h"},
		{"mac", "--help"},
		{"vscode", "-h"},
		{"terminal", "--help"},
		{"terminal", "wait", "-h"},
		{"index", "--help"},
		{"index", "def", "-h"},
		{"worktree", "setup", "-h"},
		{"worktree", "setup", "show", "-h"},
		{"worktree", "setup", "run", "--help"},
		{"rg", "--help"}, // unknown subcommand for rg is a usage error; see below
	} {
		err := run(args)
		if args[0] == "rg" {
			// rg has no per-subcommand FlagSet; --help is usage here.
			if commandExitCode(err) != control.CodeUsage {
				t.Errorf("argo %v: exit %d, want %d", args, commandExitCode(err), control.CodeUsage)
			}
			continue
		}
		if err != nil && !errors.Is(err, flag.ErrHelp) {
			t.Errorf("argo %v: %v", args, err)
		}
		if code := commandExitCode(err); code != 0 {
			t.Errorf("argo %v: exit %d, want 0", args, code)
		}
	}
	if code := uiMain([]string{"-h"}, io.Discard, io.Discard); code != 0 {
		t.Errorf("ui -h: exit %d", code)
	}
	if code := uiMain([]string{"open", "-h"}, io.Discard, io.Discard); code != 0 {
		t.Errorf("ui open -h: exit %d", code)
	}
	if err := reviewCommand([]string{"reply", "-h"}); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("review reply -h: %v", err)
	}
	if code := commandExitCode(run([]string{"serve", "-h"})); code != 0 {
		t.Errorf("serve -h: exit %d", code)
	}
	if code := commandExitCode(run([]string{"agent", "fork", "-h"})); code != 0 {
		t.Errorf("agent fork -h: exit %d", code)
	}
	if code := uiMain([]string{"nope"}, io.Discard, io.Discard); code != control.CodeUsage {
		t.Errorf("ui nope: exit %d", code)
	}
}
