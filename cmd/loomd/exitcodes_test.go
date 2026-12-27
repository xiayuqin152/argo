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
		{"task", "race"},
		{"task", "race", "start", "--name", "x", "--no-such-flag"},
		{"task", "race", "nope"},
		{"task", "worktree"},
		{"task", "worktree", "nope"},
		{"slot"},
		{"slot", "nope"},
		{"slot", "run", "--no-such-flag"},
		{"slot", "list", "--no-such-flag"},
		{"ledger"},
		{"ledger", "nope"},
		{"ledger", "list", "--no-such-flag"},
		{"channel"},
		{"channel", "nope"},
		{"channel", "nope", "--help"},
		{"channel", "list", "--no-such-flag"},
		{"channel", "close", "--no-such-flag"},
		{"channel", "edit", "--no-such-flag"},
		{"phone"},
		{"phone", "nope"},
		{"phone", "forward", "--no-such-flag"},
		{"mac"},
		{"mac", "nope"},
		{"agent"},
		{"agent", "nope"},
		{"vscode", "--help"},
		{"vscode", "install", "--help"},
		{"browser"},
		{"browser", "nope"},
		{"browser", "nope", "--help"},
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
		{"setup", "--vscode-tarball", "unused", "--help"},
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
		{"task", "race", "-h"},
		{"task", "race", "--help"},
		{"task", "race", "help"},
		{"task", "race", "status", "-h"},
		{"task", "race", "status", "--help"},
		{"task", "race", "pick", "-h"},
		{"task", "race", "pick", "--help"},
		{"task", "worktree", "-h"},
		{"task", "worktree", "--help"},
		{"task", "worktree", "help"},
		{"slot", "--help"},
		{"slot", "run", "-h"},
		{"ledger", "--help"},
		{"channel", "help"},
		{"channel", "close", "--help"},
		{"channel", "close", "-h"},
		{"channel", "edit", "--help"},
		{"channel", "edit", "-h"},
		{"browser", "type", "--help"},
		{"browser", "screenshot", "-h"},
		{"browser", "batch", "--help"},
		{"browser", "mcp", "--help"},
		{"phone", "-h"},
		{"mac", "--help"},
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

// Regression for cli-task-race-help-exit2-and-collectids-double-dash:
// collectIDs must stop parsing flags once a standalone "--" delimiter is
// reached while still allowing non-bool flags whose value is literally "--".
func TestCollectIDsHonorsDoubleDash(t *testing.T) {
	newFS := func() (*flag.FlagSet, *bool, *string) {
		f := flag.NewFlagSet("test-collect", flag.ContinueOnError)
		f.SetOutput(io.Discard)
		active := f.Bool("active", false, "active")
		runFlag := f.String("run", "", "run")
		return f, active, runFlag
	}

	// 1) Flags after "--" stay positional arguments (including "--help").
	f, active, _ := newFS()
	got, err := collectIDs(f, []string{"--", "t1", "--active", "--help"})
	if err != nil {
		t.Fatalf("collectIDs(-- t1 --active --help): %v", err)
	}
	if *active {
		t.Fatal("--active after -- was parsed as a flag")
	}
	if strings.Join(got, "|") != "t1|--active|--help" {
		t.Fatalf("got %q, want t1|--active|--help", got)
	}

	// 2) "--" after a positional arg stops subsequent flag parsing.
	f, active, _ = newFS()
	got, err = collectIDs(f, []string{"t1", "--", "--active", "--help"})
	if err != nil || *active || strings.Join(got, "|") != "t1|--active|--help" {
		t.Fatalf("collectIDs(t1 -- --active --help) = %q active=%v err=%v", got, *active, err)
	}

	// 3) A flag taking "--" as its value is NOT an end-of-flags delimiter.
	f, active, runFlag := newFS()
	got, err = collectIDs(f, []string{"--run", "--", "t1", "--active"})
	if err != nil || *runFlag != "--" || !*active || strings.Join(got, "|") != "t1" {
		t.Fatalf("collectIDs(--run -- t1 --active) = %q run=%q active=%v err=%v", got, *runFlag, *active, err)
	}

	// 4) Real commands reject post-"--" flags as extra positional arguments (exit 2)
	// rather than activating --force / --yes / --merge.
	for _, args := range [][]string{
		{"task", "worktree", "remove", "--", "t1", "--force"},
		{"task", "check", "--", "t1", "--yes"},
		{"task", "race", "pick", "--", "r1", "m1", "--merge"},
	} {
		err := run(args)
		if code := commandExitCode(err); code != control.CodeUsage {
			t.Errorf("argo %v: exit %d, want %d (err %v)", args, code, control.CodeUsage, err)
		}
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
		{"", []string{"\n  argo tailcat enable|disable|status|code", "[--rg-tarball PATH] [--confirm-terminals CODE]", "argo install [--link PATH] [--confirm-terminals CODE] [--json]", "legacy autostart entries with argo serve --daemon"}},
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
		{"setup", []string{"argo setup", "-confirm-terminals", "-rg-tarball"}},
		{"install", []string{"argo install", "-json"}},
		{"pair --transport tailcat", []string{"argo pair", "-no-qr"}},
		{"status --json", []string{"argo status"}},
		{"token --revoke-sessions", []string{"argo token"}},
		{"version", []string{"argo version"}},
		{"update", []string{"argo update", "-check", "-binary", "-link", "-json"}},
		{"update --json", []string{"argo update", "-check", "-binary", "-link", "-json"}},
		{"logs -f", []string{"argo logs", "argo|ptyd|supervise"}},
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

func TestCLIParseInterleavedSubcommandHelp(t *testing.T) {
	t.Run("terminalRun", func(t *testing.T) {
		for _, base := range [][]string{
			{"list"},
			{"read"},
			{"read", "t1"},
			{"wait"},
			{"wait", "t1"},
		} {
			for _, hf := range []string{"--help", "-h"} {
				args := append(append([]string(nil), base...), hf)
				var out, errb strings.Builder
				err := terminalRun(args, &out, &errb)
				if commandExitCode(err) != 0 {
					t.Errorf("terminalRun(%v): exit %d (err %v), want 0", args, commandExitCode(err), err)
				}
				if out.String() != terminalHelp {
					t.Errorf("terminalRun(%v): stdout = %q, want terminalHelp", args, out.String())
				}
				if errb.Len() != 0 {
					t.Errorf("terminalRun(%v): unexpected stderr = %q", args, errb.String())
				}
			}
		}
	})

	t.Run("argoCLI", func(t *testing.T) {
		cases := []struct {
			base []string
			want string
		}{
			{base: []string{"terminal", "read"}, want: "argo terminal read"},
			{base: []string{"terminal", "wait"}, want: "argo terminal wait"},
			{base: []string{"skills", "list"}, want: "argo-cli skills list"},
			{base: []string{"skills", "show"}, want: "argo-cli skills show"},
			{base: []string{"skills", "install"}, want: "argo-cli skills install"},
			{base: []string{"skills", "rollback"}, want: "argo-cli skills rollback"},
			{base: []string{"skills", "uninstall"}, want: "argo-cli skills uninstall"},
			{base: []string{"recipe", "list"}, want: "argo-cli recipe list"},
			{base: []string{"recipe", "run"}, want: "argo-cli recipe run"},
			{base: []string{"recipe", "run", "r1"}, want: "argo-cli recipe run"},
			{base: []string{"project", "remove-root"}, want: "argo-cli project remove-root"},
			{base: []string{"project", "remove-root", "p1"}, want: "argo-cli project remove-root"},
			{base: []string{"repo", "remove-root"}, want: "argo-cli project remove-root"},
			{base: []string{"api", "GET"}, want: "argo-cli api METHOD /api/path"},
			{base: []string{"api", "GET", "/api/health"}, want: "支持的 JSON 接口"},
			{base: []string{"review", "debate", "status"}, want: "argo review debate status"},
			{base: []string{"review", "debate", "status", "d1"}, want: "argo review debate status"},
			{base: []string{"review", "debate", "stop"}, want: "argo review debate stop"},
			{base: []string{"review", "debate", "stop", "d1"}, want: "argo review debate stop"},
		}
		for _, tc := range cases {
			for _, hf := range []string{"--help", "-h"} {
				args := append(append([]string(nil), tc.base...), hf)
				var out, errb strings.Builder
				err := argoCLI(args, strings.NewReader(""), &out, &errb)
				if !errors.Is(err, flag.ErrHelp) {
					t.Errorf("argoCLI(%v): err = %v, want flag.ErrHelp", args, err)
				}
				if commandExitCode(err) != 0 {
					t.Errorf("argoCLI(%v): exit %d (err %v), want 0", args, commandExitCode(err), err)
				}
				if !strings.Contains(out.String(), tc.want) {
					t.Errorf("argoCLI(%v): stdout = %q, want substring %q", args, out.String(), tc.want)
				}
				if errb.Len() != 0 {
					t.Errorf("argoCLI(%v): unexpected stderr = %q", args, errb.String())
				}
			}
		}
	})

	t.Run("argoReviewDebateAbsorbsErrHelpForReviewMain", func(t *testing.T) {
		for _, action := range []string{"status", "stop"} {
			for _, hf := range []string{"--help", "-h"} {
				var out, errb strings.Builder
				err := argoReviewDebate([]string{action, hf}, strings.NewReader(""), &out, &errb)
				if err != nil {
					t.Errorf("argoReviewDebate(%s %s): err = %v, want nil", action, hf, err)
				}
				if out.String() != reviewDebateHelp {
					t.Errorf("argoReviewDebate(%s %s): stdout = %q, want reviewDebateHelp", action, hf, out.String())
				}
				if errb.Len() != 0 {
					t.Errorf("argoReviewDebate(%s %s): unexpected stderr = %q", action, hf, errb.String())
				}
			}
		}
	})

	t.Run("reviewDebateShowDirect", func(t *testing.T) {
		for _, action := range []string{"status", "stop"} {
			var out, errb strings.Builder
			err := reviewDebateShow(action, []string{"d123", "--json", "--help"}, &out, &errb)
			if !errors.Is(err, flag.ErrHelp) {
				t.Errorf("reviewDebateShow(%s): err = %v, want flag.ErrHelp", action, err)
			}
			if out.String() != reviewDebateHelp {
				t.Errorf("reviewDebateShow(%s): stdout = %q, want reviewDebateHelp", action, out.String())
			}
			if errb.Len() != 0 {
				t.Errorf("reviewDebateShow(%s): unexpected stderr = %q", action, errb.String())
			}
		}
	})

	t.Run("badFlagsKeepStdoutCleanAndExitTwo", func(t *testing.T) {
		for _, args := range [][]string{
			{"terminal", "read", "--no-such-flag"},
			{"skills", "list", "--no-such-flag"},
			{"recipe", "list", "--no-such-flag"},
			{"recipe", "run", "--no-such-flag"},
			{"project", "remove-root", "--no-such-flag"},
			{"api", "GET", "--no-such-flag"},
			{"review", "debate", "status", "--no-such-flag"},
		} {
			var out, errb strings.Builder
			err := argoCLI(args, strings.NewReader(""), &out, &errb)
			if commandExitCode(err) != control.CodeUsage {
				t.Errorf("argoCLI(%v): exit %d (err %v), want %d", args, commandExitCode(err), err, control.CodeUsage)
			}
			if out.Len() != 0 {
				t.Errorf("argoCLI(%v): bad flag polluted stdout with %q", args, out.String())
			}
		}
	})
}
