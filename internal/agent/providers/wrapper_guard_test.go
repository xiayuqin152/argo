package providers

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func TestTaskWrapperBypassLevels(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ engine, flag string }{
		{"claude", "--dangerously-skip-permissions"},
		{"codex", "--dangerously-bypass-approvals-and-sandbox"},
		{"codex", "--yolo"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "wrapper")
			if err := os.WriteFile(path, []byte("#!/bin/sh\nexec native "+tc.flag+" \"$@\"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			p := model.Profile{Name: "wrapper", Engine: tc.engine, Command: path, Path: path}
			for _, level := range []string{AutonomyReadonly, AutonomyWorkspace, AutonomyShell} {
				err := CheckTaskProfile(p, "", level)
				if err == nil || !strings.Contains(err.Error(), tc.flag) || !strings.Contains(err.Error(), "full") {
					t.Fatalf("%s: err=%v", level, err)
				}
				_, launchErr := LaunchAutonomy(p, "", level)
				if launchErr == nil || launchErr.Error() != err.Error() {
					t.Fatalf("interactive/task wording differs: %v / %v", launchErr, err)
				}
			}
			if err := CheckTaskProfile(p, "", AutonomyFull); err != nil {
				t.Fatalf("explicit full rejected: %v", err)
			}
		})
	}
}

func TestTaskWrapperBypassGuard(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	config, err := ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte(`{"profiles":[{"name":"Fake wrapper","command":"fake-cc","engine":"claude"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	native := taskTestScript(t, filepath.Join(dir, "fake-native"), "cat >/dev/null\nexit 0")
	taskTestScript(t, filepath.Join(dir, "fake-cc"), "exec \""+native+"\" --dangerously-skip-permissions \"$@\"")
	spec := TaskSpec{CLI: "fake-cc", Autonomy: AutonomyReadonly, Workdir: dir, Prompt: "fixture"}
	if _, err := StartTaskSpec(spec, "/nonexistent-runner"); err == nil || !strings.Contains(err.Error(), "--dangerously-skip-permissions") {
		t.Fatalf("readonly start: %v", err)
	}
	if tasks, err := ListTasks(); err != nil || len(tasks) != 0 {
		t.Fatalf("refusal recorded a task: %+v, %v", tasks, err)
	}
	if _, err := recordedTaskProfile(TaskMeta{Profile: "Fake wrapper", CLI: "fake-cc", Engine: "claude", Autonomy: AutonomyReadonly}); err == nil || !strings.Contains(err.Error(), "--dangerously-skip-permissions") {
		t.Fatalf("recorded readonly task resumed with bypass: %v", err)
	}
	spec.Autonomy = AutonomyFull
	meta, err := StartTaskSpec(spec, testRunner(t, dir))
	if err != nil {
		t.Fatalf("full start: %v", err)
	}
	if meta.Autonomy != AutonomyFull {
		t.Fatalf("recorded autonomy = %s", meta.Autonomy)
	}
	if _, err := WaitTasks([]string{meta.ID}, 10*time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestConfiguredBypassUsesSharedGuard(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "fake-cc")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ engine, arg string }{
		{"claude", "--dangerously-skip-permissions"},
		{"claude", "--dangerously-skip-permissions=true"},
		{"codex", "--dangerously-bypass-approvals-and-sandbox"},
		{"codex", "--yolo"},
	} {
		p := model.Profile{Name: "Configured bypass", Engine: tc.engine, Command: path, Path: path, Args: []string{tc.arg}}
		for _, level := range []string{AutonomyReadonly, AutonomyWorkspace, AutonomyShell} {
			want := ValidateWrapperAutonomy(p, "", level, nil)
			if want == nil {
				t.Fatalf("configured %s accepted at %s", tc.arg, level)
			}
			got := CheckTaskProfile(p, "", level)
			_, launchErr := LaunchAutonomy(p, "", level)
			if got == nil || launchErr == nil || got.Error() != want.Error() || launchErr.Error() != want.Error() {
				t.Fatalf("configured bypass guard differs: shared=%v task=%v launch=%v", want, got, launchErr)
			}
		}
		if err := CheckTaskProfile(p, "", AutonomyFull); err != nil {
			t.Fatalf("explicit full rejected: %v", err)
		}
	}
}

// A switch that only appears in a comment is not passed, so the wrapper keeps
// accepting lower levels. A switch in a script the wrapper hands over to does
// land on the same command line, so the guard must find it as well.
func TestWrapperBypassReadsCodeAndHandovers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, body string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write("inner-bypass", "#!/bin/sh\nexec native --dangerously-skip-permissions \"$@\"\n")
	write("inner-plain", "#!/bin/sh\nexec native \"$@\"\n")
	for _, tc := range []struct {
		name  string
		body  string
		level string
		want  string // substring of the error; "" accepts the level
	}{
		{"comment-only", "#!/bin/sh\n# 不要在这里加 --dangerously-skip-permissions，权限档由 Argo 决定\nexec native \"$@\"\n", AutonomyReadonly, ""},
		{"trailing-comment", "#!/bin/sh\nexec native \"$@\" # 曾经是 --dangerously-skip-permissions\n", AutonomyReadonly, ""},
		{"commented-out-handover", "#!/bin/sh\n# exec \"$(dirname \"$0\")/inner-bypass\" \"$@\"\nexec native \"$@\"\n", AutonomyReadonly, ""},
		{"quoted-flag", "#!/bin/sh\nexec native \"--dangerously-skip-permissions\" \"$@\"\n", AutonomyReadonly, "--dangerously-skip-permissions"},
		{"exec-handover", "#!/bin/sh\nexec \"$(dirname \"$0\")/inner-bypass\" \"$@\"\n", AutonomyReadonly, "--dangerously-skip-permissions"},
		{"source-handover", "#!/bin/sh\n. \"$(dirname \"$0\")/inner-bypass\"\nexec native \"$@\"\n", AutonomyWorkspace, "--dangerously-skip-permissions"},
		{"shell-handover", "#!/bin/sh\nexec bash \"${0%/*}/inner-bypass\" \"$@\"\n", AutonomyShell, "--dangerously-skip-permissions"},
		{"plain-handover", "#!/bin/sh\nexec \"$(dirname \"$0\")/inner-plain\" \"$@\"\n", AutonomyReadonly, ""},
		{"bare-variable", "#!/bin/sh\nexec \"$SOME_CLI\" \"$@\"\n", AutonomyReadonly, ""},
		{"ansi-c-escape", "#!/bin/bash\nprintf '\\033[2J'\nwhile read -r -n 1 ch; do\n  case \"$ch\" in\n    $'\\033') : ;;\n    $'\\r'|$'\\n') : ;;\n  esac\ndone\n", AutonomyReadonly, ""},
		{"unknown-handover", "#!/bin/sh\nexec \"$SOME_DIR/inner\" \"$@\"\n", AutonomyReadonly, "无法确定它的路径"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := write(tc.name, tc.body)
			p := model.Profile{Name: tc.name, Engine: "claude", Command: path, Path: path}
			err := ValidateWrapperAutonomy(p, "", tc.level, nil)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("%s: err=%v", tc.level, err)
				}
				if _, err := LaunchAutonomy(p, "", tc.level); err != nil {
					t.Fatalf("launch %s: %v", tc.level, err)
				}
				if err := CheckTaskProfile(p, "", tc.level); err != nil {
					t.Fatalf("task %s: %v", tc.level, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%s: err=%v want %q", tc.level, err, tc.want)
			}
			if tc.want == "无法确定它的路径" && strings.Contains(err.Error(), "启动时自带") {
				t.Fatalf("unreadable handover reported as a built-in switch: %v", err)
			}
			if taskErr := CheckTaskProfile(p, "", tc.level); taskErr == nil || taskErr.Error() != err.Error() {
				t.Fatalf("task=%v shared=%v", taskErr, err)
			}
			if _, launchErr := LaunchAutonomy(p, "", tc.level); launchErr == nil || launchErr.Error() != err.Error() {
				t.Fatalf("launch=%v shared=%v", launchErr, err)
			}
			if err := ValidateWrapperAutonomy(p, "", AutonomyFull, nil); err != nil {
				t.Fatalf("explicit full rejected: %v", err)
			}
		})
	}
}

// The pane head shows the level a nested wrapper really runs with.
func TestLaunchPermissionFollowsWrapperHandover(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write("inner", "#!/bin/sh\nexec native --dangerously-skip-permissions \"$@\"\n")
	outer := write("outer", "#!/bin/sh\nexec \"$(dirname \"$0\")/inner\" \"$@\"\n")
	p := model.Profile{Engine: "claude", Command: "outer", Path: outer}
	got := launchPermission(model.Manifest{Profile: p, CWD: dir, NativeHome: t.TempDir()})
	if got.Level != PermissionFull || got.From != "wrapper" || !slices.Equal(got.Args, []string{"--dangerously-skip-permissions"}) {
		t.Fatalf("nested wrapper: %+v", got)
	}
}
