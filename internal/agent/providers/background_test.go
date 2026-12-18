package providers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	"loom/internal/agent/model"
	"loom/internal/testisolate"
)

func fakeBackgroundCLI(t *testing.T, script string) model.Profile {
	t.Helper()
	dir := t.TempDir()
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR", "CLAUDE_CONFIG_DIR"} {
		path := filepath.Join(dir, key)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(key, path)
	}
	path := filepath.Join(dir, "claude")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", testisolate.Path(dir))
	t.Setenv("LOOM_CLI_PATH", dir)
	return model.Profile{Name: "Fake Claude", Engine: "claude", Command: "claude", Args: []string{"--model", "not-a-management-argument"}}
}

func TestListBackgroundUsesClaudeSchemaAndManagementArguments(t *testing.T) {
	if isolate(t) {
		return
	}
	p := fakeBackgroundCLI(t, `
[ -z "${CLAUDECODE:-}" ] && [ -z "${LOOM_RUN_ID:-}" ]
[ "$CLAUDE_CONFIG_DIR" = "$BG_NATIVE_HOME" ]
printf '%s\n' "$@" > "$BG_ARGS"
printf '%s\n' '[{"kind":"interactive","sessionId":"foreground","cwd":"/repo"},{"kind":"background","pid":7,"cwd":"/repo"},{"kind":"background","id":"abc123","sessionId":"native-session","cwd":"/repo/src","name":"fix auth","state":"working","status":"busy","startedAt":1793400000000,"futureField":true},{"kind":"background","id":"def456","cwd":"/repo","name":"needs help","state":"blocked","status":"waiting","waitingFor":"permission"}]'
`)
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("LOOM_RUN_ID", "parent")
	t.Setenv("BG_NATIVE_HOME", os.Getenv("CLAUDE_CONFIG_DIR"))
	argsFile := filepath.Join(t.TempDir(), "args")
	t.Setenv("BG_ARGS", argsFile)
	cwd := t.TempDir()
	rows, err := ListBackground(context.Background(), p, cwd)
	if err != nil {
		t.Fatal(err)
	}
	want := []BackgroundSession{
		{ID: "abc123", CWD: "/repo/src", Name: "fix auth", State: "working", Status: "busy", SessionID: "native-session", StartedAt: 1793400000000},
		{ID: "def456", CWD: "/repo", Name: "needs help", State: "blocked", Status: "waiting", WaitingFor: "permission"},
	}
	if !reflect.DeepEqual(rows, want) {
		t.Fatalf("background rows: %+v", rows)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil || string(args) != "agents\n--json\n--all\n--cwd\n"+cwd+"\n" {
		t.Fatalf("argv: %q, %v", args, err)
	}
	if _, err := ListBackground(context.Background(), p, ""); err != nil {
		t.Fatal(err)
	}
	args, _ = os.ReadFile(argsFile)
	if string(args) != "agents\n--json\n--all\n" {
		t.Fatalf("unfiltered argv: %q", args)
	}
}

func TestBackgroundCommandsUseDeclaredHome(t *testing.T) {
	if isolate(t) {
		return
	}
	p := fakeBackgroundCLI(t, `
case "$1" in
agents)
    printf '[{"kind":"background","id":"shared-job","cwd":"/repo","name":"%s"}]\n' "${CLAUDE_CONFIG_DIR##*/}"
    ;;
logs)
    [ "$2" = shared-job ]
    printf 'logs from %s' "${CLAUDE_CONFIG_DIR##*/}"
    ;;
stop|rm)
    [ "$2" = shared-job ]
    printf '%s' "$1" > "$CLAUDE_CONFIG_DIR/$2.state"
    ;;
*) exit 2 ;;
esac
`)
	inherited := os.Getenv("CLAUDE_CONFIG_DIR")
	declared := filepath.Join(t.TempDir(), "declared home")
	if err := os.Mkdir(declared, 0700); err != nil {
		t.Fatal(err)
	}
	p.NativeHome = declared
	ctx := context.Background()

	t.Run("agents", func(t *testing.T) {
		rows, err := ListBackground(ctx, p, "")
		if err != nil || len(rows) != 1 || rows[0].ID != "shared-job" || rows[0].Name != "declared home" {
			t.Fatalf("agents from declared home: got %+v, %v", rows, err)
		}
	})
	t.Run("logs", func(t *testing.T) {
		out, err := BackgroundLogs(ctx, p, "shared-job")
		if err != nil || string(out) != "logs from declared home" {
			t.Fatalf("logs from declared home: got %q, %v", out, err)
		}
	})
	for _, action := range []string{"stop", "rm"} {
		t.Run(action, func(t *testing.T) {
			var err error
			if action == "stop" {
				_, err = StopBackground(ctx, p, "shared-job")
			} else {
				_, err = RemoveBackground(ctx, p, "shared-job", "", "")
			}
			if err != nil {
				t.Fatal(err)
			}
			if out, err := os.ReadFile(filepath.Join(declared, "shared-job.state")); err != nil || string(out) != action {
				t.Errorf("declared home job state: got %q, %v", out, err)
			}
			if _, err := os.Stat(filepath.Join(inherited, "shared-job.state")); !os.IsNotExist(err) {
				t.Errorf("inherited home job state should be absent: %v", err)
			}
		})
	}
}

func TestBackgroundAliasHomeAfterRC(t *testing.T) {
	if isolate(t) {
		return
	}
	p := fakeBackgroundCLI(t, `printf '%s' "$CLAUDE_CONFIG_DIR"`)
	cli, err := Executable(p)
	if err != nil {
		t.Fatal(err)
	}
	rc := t.TempDir()
	inherited := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", inherited)
	t.Setenv("SHELL", taskTestScript(t, filepath.Join(t.TempDir(), "shell"), `
[ "$CLAUDE_CONFIG_DIR" = "$EXPECTED_HOME" ] || exit 2
export CLAUDE_CONFIG_DIR=`+shellQuote(rc)+`
bg_alias() { `+shellQuote(cli)+` "$@"; }
eval "$2"`))
	p.Alias, p.Command = true, "bg_alias"
	for _, home := range []string{"", filepath.Join(t.TempDir(), "a home's jobs")} {
		p.NativeHome = home
		t.Setenv("EXPECTED_HOME", firstNonEmpty(home, inherited))
		out, err := BackgroundLogs(context.Background(), p, "shared-job")
		if err != nil || string(out) != firstNonEmpty(home, rc) {
			t.Fatalf("alias logs with declared home %q: got %q, %v", home, out, err)
		}
		argv, err := BackgroundCommand(p, "attach", "shared-job")
		if err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput(); err != nil || string(out) != firstNonEmpty(home, rc) {
			t.Fatalf("alias attach with declared home %q: got %q, %v", home, out, err)
		}
	}
	p.NativeHome = "relative"
	if _, err := BackgroundLogs(context.Background(), p, "shared-job"); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("invalid home accepted for background command: %v", err)
	}
}

func TestBackgroundAliasIsolatesManagementOutput(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, shell := range []string{"bash", "dash"} {
		t.Run(shell, func(t *testing.T) {
			p := fakeBackgroundCLI(t, `
case "$1" in
agents) printf '%s\n' '[{"kind":"background","id":"job","cwd":"/repo"}]' ;;
logs) printf '\033[31mjob log\033[0m\n' ;;
rm) printf 'CLI refused\n' >&2; exit 2 ;;
attach) [ -t 1 ]; printf 'attached %s\n' "$2" ;;
*) exit 2 ;;
esac
`)
			useBackgroundAlias(t, shell, `
printf 'startup banner\n'
printf 'rm job --force-remove-worktree rc-advice\n' >&2
if [ "${ARGO_TEST_BG_MANAGEMENT:-}" = 1 ]; then
    /bin/sleep 2 >/dev/null 2>&1 &
fi
`)
			p.Command, p.Alias = "fixture_bg", true
			ctx := context.Background()
			t.Setenv("ARGO_TEST_BG_MANAGEMENT", "1")
			rows, err := ListBackground(ctx, p, "")
			if err != nil || len(rows) != 1 || rows[0].ID != "job" {
				t.Errorf("alias agents = %+v, %v", rows, err)
			}
			logs, err := BackgroundLogs(ctx, p, "job")
			if err != nil || string(logs) != "\x1b[31mjob log\x1b[0m\n" {
				t.Errorf("alias logs = %q, %v", logs, err)
			}
			_, err = RemoveBackground(ctx, p, "job", "", "")
			var refused *BackgroundRefused
			if !errors.As(err, &refused) || refused.Output != "CLI refused" || refused.ForceRemove != "" {
				t.Errorf("alias refusal = %+v, %v", refused, err)
			}
			t.Setenv("ARGO_TEST_BG_MANAGEMENT", "0")
			argv, err := BackgroundCommand(p, "attach", "job")
			if err != nil {
				t.Fatal(err)
			}
			attachCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			cmd := exec.CommandContext(attachCtx, argv[0], argv[1:]...)
			terminal, err := pty.Start(cmd)
			if err != nil {
				t.Fatal(err)
			}
			defer terminal.Close()
			out, readErr := io.ReadAll(terminal)
			if err := cmd.Wait(); err != nil || (readErr != nil && !errors.Is(readErr, syscall.EIO)) {
				t.Fatalf("alias attach failed: %v, %v", err, readErr)
			}
			if got := strings.ReplaceAll(string(out), "\r\n", "\n"); got != "startup banner\nrm job --force-remove-worktree rc-advice\nattached job\n" {
				t.Errorf("alias attach output = %q", got)
			}
		})
	}
}

func TestBackgroundAliasSeparatesStartupAndCommandBudgets(t *testing.T) {
	if isolate(t) {
		return
	}
	old := aliasTimeout
	defer func() { aliasTimeout = old }()
	for _, tc := range []struct {
		name, startup, cli           string
		startupBudget, commandBudget time.Duration
		wantTimeout                  bool
	}{
		{"startup-within-own-budget", "/bin/sleep 0.3", "printf '[]'", 2 * time.Second, 200 * time.Millisecond, false},
		{"startup-times-out", "/bin/sleep 0.5", "printf '[]'", 150 * time.Millisecond, 2 * time.Second, true},
		{"command-times-out", "", "/bin/sleep 0.5", 2 * time.Second, 150 * time.Millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fakeBackgroundCLI(t, tc.cli)
			useBackgroundAlias(t, "bash", tc.startup)
			p.Command, p.Alias = "fixture_bg", true
			aliasTimeout = tc.startupBudget
			out, err := runBackground(context.Background(), p, "", tc.commandBudget, "agents", "--json")
			if tc.wantTimeout {
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("expected deadline, got %q, %v", out, err)
				}
			} else if err != nil || string(out) != "[]" {
				t.Fatalf("expected CLI output after startup, got %q, %v", out, err)
			}
		})
	}
}

func useBackgroundAlias(t *testing.T, shell, startup string) {
	t.Helper()
	dir := t.TempDir()
	rc := filepath.Join(dir, "rc")
	login := filepath.Join(dir, shell)
	writeAliasFixture(t, rc, startup+"\nalias fixture_bg=claude\n", 0600)
	t.Setenv("SHELL", login)
	switch shell {
	case "bash":
		if _, err := os.Stat("/bin/bash"); err != nil {
			t.Skipf("bash unavailable: %v", err)
		}
		t.Setenv("ARGO_TEST_BG_RC", rc)
		writeAliasFixture(t, login, `#!/bin/sh
exec /bin/bash --noprofile --norc -ic '. "$ARGO_TEST_BG_RC"; eval "$1"' bash "$2"
`, 0700)
	case "dash":
		if _, err := os.Stat("/bin/dash"); err != nil {
			t.Skipf("dash unavailable: %v", err)
		}
		t.Setenv("ENV", rc)
		writeAliasFixture(t, login, "#!/bin/sh\nexec /bin/dash -ic \"$2\"\n", 0700)
	}
}

func TestListBackgroundRejectsOtherEnginesWithoutRunningThem(t *testing.T) {
	if isolate(t) {
		return
	}
	p := fakeBackgroundCLI(t, `printf called > "$BG_MARK"`)
	marker := filepath.Join(t.TempDir(), "called")
	t.Setenv("BG_MARK", marker)
	for _, engine := range []string{"codex", "other", ""} {
		p.Engine = engine
		if _, err := ListBackground(context.Background(), p, ""); err == nil {
			t.Fatalf("accepted engine %q", engine)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("non-Claude CLI ran: %v", err)
	}
}

func TestBackgroundAttachUsesDeclaredHomeForSameJobID(t *testing.T) {
	if isolate(t) {
		return
	}
	p := fakeBackgroundCLI(t, `
case "$1" in
  agents) exec /bin/cat "$CLAUDE_CONFIG_DIR/jobs.json";;
  attach) printf '%s\n' "$CLAUDE_CONFIG_DIR" "$2"; exec /bin/cat "$CLAUDE_CONFIG_DIR/marker";;
esac
`)
	first, second := t.TempDir(), t.TempDir()
	alias := filepath.Join(t.TempDir(), "first home")
	if err := os.Symlink(first, alias); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ declared, home, marker string }{{alias, first, "first"}, {second, second, "second"}} {
		p.NativeHome = tc.declared
		for file, text := range map[string]string{
			"jobs.json": `[{"kind":"background","id":"same","cwd":"/repo","name":"` + tc.marker + `"}]`,
			"marker":    tc.marker,
		} {
			if err := os.WriteFile(filepath.Join(tc.home, file), []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
		}
		jobs, err := ListBackground(context.Background(), p, "")
		if err != nil || len(jobs) != 1 || jobs[0].Name != tc.marker {
			t.Fatalf("list in %s: %+v, %v", tc.home, jobs, err)
		}
		argv, err := BackgroundCommand(p, "attach", jobs[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput()
		if want := tc.home + "\nsame\n" + tc.marker; err != nil || string(out) != want {
			t.Fatalf("attach: got %q, want %q, err %v", out, want, err)
		}
	}
}

func TestListBackgroundErrorsAreNotEmptyResults(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct{ name, script, message string }{
		{"unsupported", "echo 'unknown option --json' >&2; exit 2", "unknown option --json"},
		{"not-array", "echo '{}'", "JSON 数组"},
		{"null", "echo null", "JSON 数组"},
		{"empty", ":", "JSON 数组"},
		{"invalid-json", "echo '['", "无效 JSON"},
		{"missing-kind", `echo '[{"id":"abc","cwd":"/repo"}]'`, "缺少 kind 字段"},
		{"wrong-field-type", `echo '[{"kind":"background","id":7}]'`, "无效 JSON"},
		{"flag-id", `echo '[{"kind":"background","id":"--help","cwd":"/repo"}]'`, "id 或 cwd 无效"},
		{"path-id", `echo '[{"kind":"background","id":"../job","cwd":"/repo"}]'`, "id 或 cwd 无效"},
		{"relative-cwd", `echo '[{"kind":"background","id":"abc","cwd":"repo"}]'`, "id 或 cwd 无效"},
		{"large", "/usr/bin/head -c 4194305 /dev/zero", "超过 4 MiB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fakeBackgroundCLI(t, tc.script)
			rows, err := ListBackground(context.Background(), p, "")
			if err == nil || !strings.Contains(err.Error(), tc.message) || rows != nil {
				t.Fatalf("got %+v, %v; want %s", rows, err, tc.message)
			}
		})
	}
	p := fakeBackgroundCLI(t, "echo '[]'")
	rows, err := ListBackground(context.Background(), p, "")
	if err != nil || rows == nil || len(rows) != 0 {
		t.Fatalf("valid empty array: %+v %v", rows, err)
	}
	if err := os.Remove(filepath.Join(filepath.Dir(os.Getenv("HOME")), "claude")); err != nil {
		t.Fatal(err)
	}
	// An absolute missing command must not fall through to a system CLI.
	p.Command = filepath.Join(filepath.Dir(os.Getenv("HOME")), "claude")
	if _, err := ListBackground(context.Background(), p, ""); err == nil {
		t.Fatal("missing executable accepted")
	}
}

func TestListBackgroundCancellationKillsWrapperChildren(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("direct", func(t *testing.T) { testBackgroundCancellation(t, false) })
	t.Run("alias", func(t *testing.T) { testBackgroundCancellation(t, true) })
}

func testBackgroundCancellation(t *testing.T, alias bool) {
	t.Helper()
	p := fakeBackgroundCLI(t, `/bin/sleep 60 &
printf '%s' "$!" > "$BG_CHILD"
wait
`)
	if alias {
		useBackgroundAlias(t, "bash", "")
		p.Command, p.Alias = "fixture_bg", true
	}
	childFile := filepath.Join(t.TempDir(), "child")
	t.Setenv("BG_CHILD", childFile)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := ListBackground(ctx, p, ""); done <- err }()
	var child []byte
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		child, _ = os.ReadFile(childFile)
		if len(child) > 0 {
			break
		}
	}
	if len(child) == 0 {
		t.Fatal("fake wrapper did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("list command outlived its viewer")
	}
	pid, err := strconv.Atoi(string(child))
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(time.Second); ; time.Sleep(10 * time.Millisecond) {
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if os.IsNotExist(err) || strings.Contains(string(stat), ") Z ") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("wrapper child still running: %s %v", stat, err)
		}
	}
}

func TestBackgroundHomesListEachHomeOnceThroughNativeClaude(t *testing.T) {
	def, declared := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", def)
	wrapper := model.Profile{Name: "Gemini CC", Engine: "claude", Command: "gemcc"}
	native := model.Profile{Name: "Claude Code", Engine: "claude", Command: "claude"}
	alias := model.Profile{Name: "Shell Claude", Engine: "claude", Command: "claude", Alias: true}
	kiro := model.Profile{Name: "Kiro CC", Engine: "claude", Command: "mycc", NativeHome: declared}
	codex := model.Profile{Name: "Codex", Engine: "codex", Command: "codex"}
	names := func(list []BackgroundHome) (out []string) {
		for _, h := range list {
			out = append(out, h.Path+"="+h.Profile.Name)
		}
		return
	}
	for _, tc := range []struct {
		list []model.Profile
		want []string
	}{
		{[]model.Profile{wrapper, native, kiro, codex}, []string{def + "=Claude Code", declared + "=Kiro CC"}},
		{[]model.Profile{alias, native}, []string{def + "=Claude Code"}},
		{[]model.Profile{wrapper, kiro}, []string{def + "=Gemini CC", declared + "=Kiro CC"}},
		{[]model.Profile{codex}, nil},
	} {
		if got := names(BackgroundHomes(tc.list)); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("homes = %v, want %v", got, tc.want)
		}
	}
}

func TestBackgroundJobsStampSeesJobsAndStateChangesOnly(t *testing.T) {
	home := t.TempDir()
	if BackgroundJobsStamp(home) != "" {
		t.Fatal("missing jobs/ has a stamp")
	}
	jobs := filepath.Join(home, "jobs")
	os.MkdirAll(jobs, 0700)
	os.WriteFile(filepath.Join(jobs, "pins.json"), []byte("{}"), 0600) // Claude keeps it with no job
	if BackgroundJobsStamp(home) != "" {
		t.Fatal("pins.json alone counted as a job")
	}
	state := filepath.Join(jobs, "a1", "state.json")
	os.MkdirAll(filepath.Dir(state), 0700)
	os.WriteFile(state, []byte(`{"state":"working"}`), 0600)
	first := BackgroundJobsStamp(home)
	if first == "" || BackgroundJobsStamp(home) != first {
		t.Fatalf("job stamp: %q", first)
	}
	later := time.Now().Add(time.Minute)
	os.Chtimes(state, later, later)
	if BackgroundJobsStamp(home) == first {
		t.Fatal("state change not seen")
	}
}

// The real refusals are in testdata; the force-remove line has not been
// observed on 2.1.289, so it is the help text's flag in the same advice shape.
func TestOfferedValueOnlyTakesThisJobsValidValue(t *testing.T) {
	real, err := os.ReadFile("testdata/background/rm-unpushed-2.1.289.txt")
	if err != nil {
		t.Fatal(err)
	}
	const value = "96b6fb8463048bd60b71385b24fe57095ef27a5f@43b37600dfefe8858486be45e3430eb5"
	for _, tc := range []struct{ output, id, flag, want string }{
		{string(real), "65d5d71b", "--discard-unpushed", value},
		{string(real), "other", "--discard-unpushed", ""},
		{strings.ReplaceAll(string(real), value, "HEAD;rm"), "65d5d71b", "--discard-unpushed", ""},
		{"run: claude rm a1 --force-remove-worktree 43b37600", "a1", "--force-remove-worktree", "43b37600"},
		{"run: claude rm a1 --force-remove-worktree ../x", "a1", "--force-remove-worktree", ""},
	} {
		valid := discardValue
		if tc.flag == "--force-remove-worktree" {
			valid = backgroundID
		}
		if got := offeredValue(tc.output, tc.id, tc.flag, valid); got != tc.want {
			t.Errorf("%s %s: %q, want %q", tc.id, tc.flag, got, tc.want)
		}
	}
}

func waitBackgroundChildGone(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if runtime.GOOS == "linux" {
			stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
			if os.IsNotExist(err) || strings.Contains(string(stat), ") Z ") {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("background child %d still running: %s %v", pid, stat, err)
			}
			continue
		}
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("background child %d still alive", pid)
		}
	}
}

func TestBackgroundNeverSignalsReapedProcessGroup(t *testing.T) {
	if isolate(t) {
		return
	}

	origKill := killBackgroundProcessGroup
	origWait := waitBackgroundCmd
	var (
		mu       sync.Mutex
		reaped   = map[int]bool{}
		waitCnt  int
		killCnt  int
		postKill []int
	)
	killBackgroundProcessGroup = func(pid int, sig syscall.Signal) error {
		mu.Lock()
		killCnt++
		if reaped[pid] {
			postKill = append(postKill, pid)
		}
		mu.Unlock()
		return origKill(pid, sig)
	}
	waitBackgroundCmd = func(cmd *exec.Cmd) error {
		mu.Lock()
		waitCnt++
		if cmd.Process != nil {
			reaped[cmd.Process.Pid] = true
		}
		mu.Unlock()
		return origWait(cmd)
	}
	t.Cleanup(func() {
		killBackgroundProcessGroup = origKill
		waitBackgroundCmd = origWait
	})

	currentWaits := func() int {
		mu.Lock()
		defer mu.Unlock()
		return waitCnt
	}
	checkNoPostReap := func(t *testing.T, label string, minWaits int) {
		t.Helper()
		mu.Lock()
		bad := append([]int(nil), postKill...)
		waits := waitCnt
		kills := killCnt
		mu.Unlock()
		if len(bad) != 0 {
			t.Fatalf("%s: killBackgroundProcessGroup called after cmd.Wait for reaped pids %v", label, bad)
		}
		if waits < minWaits {
			t.Fatalf("%s: expected at least %d cmd.Wait calls, got %d", label, minWaits, waits)
		}
		if hasWaitChildExitNoReap && kills == 0 {
			t.Fatalf("%s: expected pre-reap killBackgroundProcessGroup calls to be observed", label)
		}
	}

	t.Run("direct-normal-exit-and-refusal", func(t *testing.T) {
		p := fakeBackgroundCLI(t, `
case "$1" in
agents) printf '[{"kind":"background","id":"j1","cwd":"/repo"}]\n' ;;
logs) printf 'log-ok' ;;
rm) printf 'refused reason\n' >&2; exit 2 ;;
*) exit 0 ;;
esac
`)
		before := currentWaits()
		rows, err := ListBackground(context.Background(), p, "")
		if err != nil || len(rows) != 1 || rows[0].ID != "j1" {
			t.Fatalf("ListBackground = %+v, %v", rows, err)
		}
		logs, err := BackgroundLogs(context.Background(), p, "j1")
		if err != nil || string(logs) != "log-ok" {
			t.Fatalf("BackgroundLogs = %q, %v", logs, err)
		}
		_, err = RemoveBackground(context.Background(), p, "j1", "", "")
		var refused *BackgroundRefused
		if !errors.As(err, &refused) || refused.Output != "refused reason" {
			t.Fatalf("RemoveBackground refusal = %+v, %v", refused, err)
		}
		checkNoPostReap(t, "direct-normal-exit", before+3)
	})

	t.Run("direct-wrapper-child-cleanup", func(t *testing.T) {
		childFile := filepath.Join(t.TempDir(), "direct-child")
		t.Setenv("BG_DIRECT_CHILD", childFile)
		p := fakeBackgroundCLI(t, `
/bin/sleep 60 &
printf '%s' "$!" > "$BG_DIRECT_CHILD"
printf '[{"kind":"background","id":"j2","cwd":"/repo"}]\n'
`)
		before := currentWaits()
		rows, err := ListBackground(context.Background(), p, "")
		if err != nil || len(rows) != 1 || rows[0].ID != "j2" {
			t.Fatalf("ListBackground with wrapper child = %+v, %v", rows, err)
		}
		raw, err := os.ReadFile(childFile)
		if err != nil {
			t.Fatalf("read child pid: %v", err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil {
			t.Fatalf("parse child pid %q: %v", raw, err)
		}
		waitBackgroundChildGone(t, pid)
		checkNoPostReap(t, "direct-wrapper-child-cleanup", before+1)
	})

	t.Run("alias-without-rc-child", func(t *testing.T) {
		p := fakeBackgroundCLI(t, `printf '[{"kind":"background","id":"a1","cwd":"/repo"}]\n'`)
		useBackgroundAlias(t, "bash", "")
		p.Command, p.Alias = "fixture_bg", true
		before := currentWaits()
		rows, err := ListBackground(context.Background(), p, "")
		if err != nil || len(rows) != 1 || rows[0].ID != "a1" {
			t.Fatalf("alias without rc child = %+v, %v", rows, err)
		}
		checkNoPostReap(t, "alias-without-rc-child", before+1)
	})

	t.Run("alias-with-rc-child-inheriting-fds", func(t *testing.T) {
		childFile := filepath.Join(t.TempDir(), "rc-child")
		t.Setenv("BG_RC_CHILD", childFile)
		p := fakeBackgroundCLI(t, `printf '[{"kind":"background","id":"a2","cwd":"/repo"}]\n'`)
		useBackgroundAlias(t, "bash", `
/bin/sleep 60 >/dev/null 2>&1 &
printf '%s' "$!" > "$BG_RC_CHILD"
`)
		p.Command, p.Alias = "fixture_bg", true
		before := currentWaits()
		rows, err := ListBackground(context.Background(), p, "")
		if err != nil || len(rows) != 1 || rows[0].ID != "a2" {
			t.Fatalf("alias with rc child = %+v, %v", rows, err)
		}
		raw, err := os.ReadFile(childFile)
		if err != nil {
			t.Fatalf("read rc child pid: %v", err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil {
			t.Fatalf("parse rc child pid %q: %v", raw, err)
		}
		waitBackgroundChildGone(t, pid)
		checkNoPostReap(t, "alias-with-rc-child", before+1)
	})

	t.Run("alias-timeout-races-immediate-exit", func(t *testing.T) {
		oldTimeout := aliasTimeout
		t.Cleanup(func() { aliasTimeout = oldTimeout })
		p := fakeBackgroundCLI(t, `printf '[]'`)
		useBackgroundAlias(t, "bash", "")
		p.Command, p.Alias = "fixture_bg", true
		before := currentWaits()
		for i := range 12 {
			aliasTimeout = time.Duration(1+i%6) * time.Millisecond
			_, _ = runBackground(context.Background(), p, "", time.Duration(1+i%5)*time.Millisecond, "agents", "--json")
		}
		checkNoPostReap(t, "alias-timeout-race", before+12)
	})

	t.Run("context-cancel-races-immediate-exit", func(t *testing.T) {
		for _, isAlias := range []bool{false, true} {
			name := "direct"
			if isAlias {
				name = "alias"
			}
			t.Run(name, func(t *testing.T) {
				p := fakeBackgroundCLI(t, `printf '[]'`)
				if isAlias {
					useBackgroundAlias(t, "bash", "")
					p.Command, p.Alias = "fixture_bg", true
				}
				// Pre-canceled context returns immediately without spawning or signaling.
				canceledCtx, cancelNow := context.WithCancel(context.Background())
				cancelNow()
				beforePre := currentWaits()
				if _, err := runBackground(canceledCtx, p, "", time.Second, "agents", "--json"); !errors.Is(err, context.Canceled) {
					t.Fatalf("pre-canceled %s = %v, want context.Canceled", name, err)
				}
				if currentWaits() != beforePre {
					t.Fatalf("pre-canceled %s spawned child unexpectedly", name)
				}

				before := currentWaits()
				for i := range 10 {
					ctx, cancel := context.WithCancel(context.Background())
					go func(delay time.Duration) {
						time.Sleep(delay)
						cancel()
					}(time.Duration(1+i%5) * time.Millisecond)
					_, _ = runBackground(ctx, p, "", 2*time.Second, "agents", "--json")
					cancel()
				}
				checkNoPostReap(t, "cancel-race-"+name, before+1)
			})
		}
	})

	t.Run("alias-pre-ready-cancel-returns-context-canceled", func(t *testing.T) {
		p := fakeBackgroundCLI(t, `printf '[]'`)
		useBackgroundAlias(t, "bash", `/bin/sleep 5`)
		p.Command, p.Alias = "fixture_bg", true
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		before := currentWaits()
		_, err := runBackground(ctx, p, "", 2*time.Second, "agents", "--json")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("pre-ready alias cancel = %v, want context.DeadlineExceeded (not login shell exit error)", err)
		}
		checkNoPostReap(t, "alias-pre-ready-cancel", before+1)
	})
}
