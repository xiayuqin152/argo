package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"loom/internal/control"
	"loom/internal/supervise"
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

func TestLinuxServiceCLIHelp(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux service commands")
	}
	binary := sharedLoomd(t)
	invoke := func(t *testing.T, args []string) (string, error) {
		t.Helper()
		base := t.TempDir()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Dir = base
		cmd.Env = []string{"HOME=" + base, "PATH=" + filepath.Join(base, "bin"), "TMPDIR=" + base, "ARGO_EXTENSIONS_DIR="}
		for _, name := range []string{"CONFIG", "DATA", "STATE", "CACHE"} {
			cmd.Env = append(cmd.Env, "XDG_"+name+"_HOME="+filepath.Join(base, name))
		}
		cmd.Env = append(cmd.Env, "XDG_RUNTIME_DIR="+filepath.Join(base, "run"))
		out, err := cmd.CombinedOutput()
		entries, readErr := os.ReadDir(base)
		if readErr != nil || len(entries) > 0 {
			t.Errorf("argo %v touched its private paths: entries %v, read error %v", args, entries, readErr)
		}
		return string(out), err
	}

	for _, tt := range []struct {
		command string
		want    []string
	}{
		{"", []string{"\n  argo tailcat enable|disable|status|code", "[--vscode-tarball PATH] [--confirm-terminals CODE]", "argo install [--link PATH] [--confirm-terminals CODE] [--json]", "legacy loomd autostart entries with argo serve --daemon"}},
		{"serve --daemon --local", []string{"Usage of argo serve:", "TLS gateway, pairing and Tailcat", "3430", "-link", "-token-file"}},
		{"stop", []string{"argo stop [--if-local PORT PID START", "terminals keep running"}},
		{"stop --if-local 3430 424242", []string{"argo stop [--if-local PORT PID START"}},
		{"devices", []string{"argo devices list | argo devices revoke <id>"}},
		{"devices list", []string{"argo devices list"}},
		{"devices revoke", []string{"argo devices revoke <id>"}},
		{"devices revoke fixture-id", []string{"argo devices revoke <id>"}},
		{"autostart", []string{"argo autostart enable|disable", "lingering", "@reboot"}},
		{"autostart enable", []string{"argo autostart enable|disable"}},
		{"autostart disable", []string{"argo autostart enable|disable"}},
		{"tailcat", []string{"argo tailcat enable|disable|status|code", "code action enables the relay"}},
		{"tailcat code", []string{"code action enables the relay"}},
		{"rollbacks", []string{"argo rollbacks [clear]"}},
		{"rollbacks clear", []string{"argo rollbacks [clear]"}},
		{"setup", []string{"argo setup", "-confirm-terminals", "-vscode-tarball"}},
		{"install", []string{"argo install", "-json"}},
		{"pair --transport tailcat", []string{"argo pair", "-no-qr"}},
		{"status --json", []string{"argo status"}},
		{"token --revoke-sessions", []string{"argo token"}},
		{"version", []string{"argo version"}},
		{"update", []string{"argo update", "-check", "-binary", "-link", "-json"}},
		{"update --json", []string{"argo update", "-check", "-binary", "-link", "-json"}},
		{"logs -f", []string{"argo logs", "supervise"}},
		{"uninstall", []string{"argo uninstall", "--delete-worktrees"}},
	} {
		for _, helpFlag := range []string{"-h", "--help"} {
			t.Run(strings.TrimSpace(tt.command+" "+helpFlag), func(t *testing.T) {
				out, err := invoke(t, append(strings.Fields(tt.command), helpFlag))
				if err != nil {
					t.Fatalf("expected successful help: %v\n%s", err, out)
				}
				for _, s := range tt.want {
					if !strings.Contains(out, s) {
						t.Errorf("missing %q in help:\n%s", s, out)
					}
				}
				if strings.HasPrefix(tt.command, "serve ") && strings.Contains(out, "argo stop") {
					t.Errorf("serve help contains the top-level help:\n%s", out)
				}
			})
		}
	}

	for _, command := range []string{"stop typo", "devices revoke", "devices typo --help", "autostart typo", "tailcat typo", "rollbacks typo", "update --json --no-such-flag"} {
		t.Run(command, func(t *testing.T) {
			out, err := invoke(t, strings.Fields(command))
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != control.CodeUsage {
				t.Fatalf("expected usage exit %d: %v\n%s", control.CodeUsage, err, out)
			}
			if strings.HasPrefix(command, "update ") {
				var response control.Response
				if json.Unmarshal([]byte(out), &response) != nil || response.Code != control.CodeUsage || response.Error == "" {
					t.Errorf("expected one JSON usage error, got %q", out)
				}
			}
		})
	}
}

func TestServeHelpKeepsLauncherEnvironment(t *testing.T) {
	for _, key := range []string{"TERM_PROGRAM", "HC_TERMINAL_ID", supervise.EnvSupervised, supervise.EnvStageUpdate} {
		t.Setenv(key, "launcher")
	}
	if err := run([]string{"serve", "--daemon", "--help"}); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("serve help: %v", err)
	}
	for _, key := range []string{"TERM_PROGRAM", "HC_TERMINAL_ID", supervise.EnvSupervised, supervise.EnvStageUpdate} {
		if value := os.Getenv(key); value != "launcher" {
			t.Errorf("serve help changed %s to %q", key, value)
		}
	}
}
