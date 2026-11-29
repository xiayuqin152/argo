package providers

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/paths"
)

func taskEnvValue(env []string, key string) (string, bool) {
	for _, entry := range env {
		if name, value, ok := strings.Cut(entry, "="); ok && name == key {
			return value, true
		}
	}
	return "", false
}

// An undeclared wrapper keeps control of its own default. The task still
// records EffectiveHome for session identity checks, but does not inject that
// value into the wrapper's environment.
func TestTaskUndeclaredWrapperKeepsOwnHomeDefault(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	profile := model.Profile{Name: "Home CC", Engine: "claude", Command: "fake-home-cc"}
	config := `{"profiles":[{"name":"Home CC","engine":"claude","command":"fake-home-cc"}]}`
	if err := os.WriteFile(filepath.Join(dir, "config", "loom", "config.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, found := taskEnvValue(TaskProfileEnvironment(nil, profile), "CLAUDE_CONFIG_DIR"); found {
		t.Fatal("the precheck injected an undeclared wrapper home")
	}
	rec := filepath.Join(dir, "rec")
	fakeCLI(t, filepath.Join(dir, "claude"), rec, jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	envFile := filepath.Join(dir, "wrapper-env.txt")
	taskTestScript(t, filepath.Join(dir, "fake-home-cc"),
		`export CLAUDE_CONFIG_DIR="${CLAUDE_CONFIG_DIR:-$HOME/.homecc}"
printf '%s' "$CLAUDE_CONFIG_DIR" > `+envFile+`
exec claude "$@"`)
	done := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: profile.Name, Autonomy: AutonomyFull, Workdir: dir, Prompt: "research"}, testRunner(t, dir)))
	b, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.TrimSpace(string(b)), filepath.Join(dir, ".homecc"); got != want {
		t.Fatalf("wrapper home = %q, want its own default %q", got, want)
	}
	if want := paths.Canonical(filepath.Join(dir, ".claude")); done.NativeHome != want || done.HomeSource != "native-default" {
		t.Fatalf("identity home = %q/%q, want EffectiveHome %q/native-default", done.NativeHome, done.HomeSource, want)
	}
}

func TestTaskRecordedHomeEnvironment(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		key := "CLAUDE_CONFIG_DIR"
		if engine == "codex" {
			key = "CODEX_HOME"
		}
		t.Run(engine, func(t *testing.T) {
			undeclared := TaskMeta{CLI: "fake-" + engine, Engine: engine, NativeHome: "/engine/default", HomeSource: "native-default", Autonomy: AutonomyReadonly, Workdir: t.TempDir()}
			for _, source := range []string{"native-default", "environment." + key} {
				undeclared.HomeSource = source
				got := taskRecordedHomeEnvironment([]string{"PATH=/bin"}, undeclared)
				if _, found := taskEnvValue(got, key); found {
					t.Fatalf("undeclared wrapper (%s) received %s: %v", source, key, got)
				}
				cmd, err := checkProcess(undeclared, "true")
				if err != nil {
					t.Fatal(err)
				}
				if _, found := taskEnvValue(cmd.Env, key); found {
					t.Fatalf("checkProcess injected an undeclared wrapper home (%s)", source)
				}
			}
			caller := []string{key + "=/caller"}
			if got := taskRecordedHomeEnvironment(caller, undeclared); !slices.Equal(got, caller) {
				t.Fatalf("caller environment changed: %v", got)
			}

			declared := undeclared
			declared.NativeHome, declared.HomeSource = "/declared/home", "profile.native_home"
			for name, env := range map[string][]string{
				"runner": taskRecordedHomeEnvironment(nil, declared),
				"check": func() []string {
					cmd, err := checkProcess(declared, "true")
					if err != nil {
						t.Fatal(err)
					}
					return cmd.Env
				}(),
			} {
				if got, _ := taskEnvValue(env, key); got != declared.NativeHome {
					t.Fatalf("%s declared home = %q, want %q", name, got, declared.NativeHome)
				}
			}

			standard := undeclared
			standard.CLI = engine
			standard.NativeHome = "/standard/home"
			if got, _ := taskEnvValue(taskRecordedHomeEnvironment(nil, standard), key); got != standard.NativeHome {
				t.Fatalf("standard command home = %q, want %q", got, standard.NativeHome)
			}
		})
	}
}
