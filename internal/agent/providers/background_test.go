package providers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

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
	p := fakeBackgroundCLI(t, `/bin/sleep 60 &
printf '%s' "$!" > "$BG_CHILD"
wait
`)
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
