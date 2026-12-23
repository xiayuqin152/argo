package providers

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func TestCodexContextLaunchArgs(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	home := t.TempDir()
	config := []byte("model_context_window=333\nmodel_auto_compact_token_limit=222\n")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), config, 0600); err != nil {
		t.Fatal(err)
	}
	window, compact := int64(1200), int64(900)
	// Each supported spelling is repeated. An explicit session value must
	// leave one canonical override rather than depend on duplicate ordering.
	profile := []string{"--model", "unchanged", "-c", "model_context_window=10", "--config", "model_context_window = 20", "--config=model_context_window=30", "-cmodel_context_window=40", "-c=model_context_window=50",
		"-c", "model_auto_compact_token_limit=60", "--config=model_auto_compact_token_limit=70", "-cmodel_auto_compact_token_limit=80", "-c=model_auto_compact_token_limit=90",
		"--config", `other="model_context_window=opaque"`, "-c", "model_context_window_extra=99", "--profile=work"}
	untouched := append([]string(nil), profile...)
	for _, tc := range []struct {
		name, engine string
		leader       bool
		context      *model.CodexContext
	}{
		{"two", "codex", true, &model.CodexContext{WindowTokens: &window, AutoCompactTokens: &compact}},
		{"window", "codex", true, &model.CodexContext{WindowTokens: &window}},
		{"compact", "codex", true, &model.CodexContext{AutoCompactTokens: &compact}},
		{"default", "codex", true, nil},
		{"ordinary", "codex", false, &model.CodexContext{WindowTokens: &window}},
		{"claude", "claude", true, &model.CodexContext{WindowTokens: &window}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := model.Manifest{Version: 1, ID: store.NewID(), CWD: t.TempDir(), Leader: tc.leader, NativeHome: home, RootSessionID: "test-session", Resume: true,
				Profile: model.Profile{Engine: tc.engine, Command: tc.engine, Args: profile}, CodexContext: tc.context}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			got, err := LaunchArgs(m, "/example/argo")
			if err != nil {
				t.Fatal(err)
			}
			want := profile
			if tc.engine == "codex" && tc.leader && tc.context != nil {
				want = []string{"--model", "unchanged"}
				if tc.context.WindowTokens == nil {
					want = append(want, profile[2:9]...)
				}
				if tc.context.AutoCompactTokens == nil {
					want = append(want, profile[9:14]...)
				}
				want = append(want, profile[14:]...)
				if tc.context.WindowTokens != nil {
					want = append(want, "-c", "model_context_window=1200")
				}
				if tc.context.AutoCompactTokens != nil {
					want = append(want, "-c", "model_auto_compact_token_limit=900")
				}
			}
			if len(got) < len(want) || !reflect.DeepEqual(got[:len(want)], want) {
				t.Fatalf("argv prefix:\ngot %q\nwant %q", got, want)
			}
			if tc.engine == "codex" && !strings.Contains(strings.Join(got, " "), "resume test-session") {
				t.Fatal("lost native resume", got)
			}
			if !reflect.DeepEqual(m.Profile.Args, untouched) {
				t.Fatal("mutated original profile", m.Profile.Args)
			}
		})
	}
	gotConfig, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil || string(gotConfig) != string(config) {
		t.Fatal("changed user config", err)
	}
}

func TestCodexContextArgsKeepsOpaqueConfigValues(t *testing.T) {
	n := int64(456)
	args := []string{"--config", "-cmodel_context_window=opaque", "-c", "other=1", "--config=model_context_window_extra=2"}
	want := append(append([]string(nil), args...), "-c", "model_context_window=456")
	if got := codexContextArgs(args, &model.CodexContext{WindowTokens: &n}); !reflect.DeepEqual(got, want) {
		t.Fatalf("changed unrelated tokens: %q", got)
	}
}

func TestCodexContextDoesNotReachWorkerArgs(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	n := int64(1200)
	parent := model.Manifest{Version: 1, ID: store.NewID(), CWD: t.TempDir(), Leader: true, Profile: model.Profile{Engine: "codex"}, CodexContext: &model.CodexContext{WindowTokens: &n}}
	if err := store.Create(parent); err != nil {
		t.Fatal(err)
	}
	for _, profileArgs := range [][]string{nil, {"-c", "model_context_window=7", "--model", "kept"}} {
		p := model.Profile{Engine: "codex", Command: "codex", Args: profileArgs}
		args, err := taskArgs(p, TaskMeta{Run: parent.ID, Workdir: parent.CWD, Autonomy: AutonomyFull}, filepath.Join(t.TempDir(), "output"))
		if err != nil {
			t.Fatal(err)
		}
		if len(profileArgs) > 0 && !reflect.DeepEqual(args[:len(profileArgs)], profileArgs) {
			t.Fatal("worker lost profile defaults", args)
		}
		if strings.Contains(strings.Join(args, " "), "model_context_window=1200") || (len(profileArgs) == 0 && strings.Contains(strings.Join(args, " "), "model_context_window")) {
			t.Fatal("worker inherited LD options", args)
		}
	}
}

func TestCodexContextDoesNotReachNativeFork(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	n := int64(1200)
	source := model.Manifest{Version: 1, ID: store.NewID(), CWD: t.TempDir(), WorkspaceID: "workspace", NativeHome: t.TempDir(), Leader: true,
		Profile: model.Profile{Engine: "codex", Command: "codex"}, CodexContext: &model.CodexContext{WindowTokens: &n}}
	if err := store.Create(source); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(source.NativeHome, "sessions", "rollout-source-session.jsonl")
	writeLines(t, path, codexMeta("source-session", "", ""))
	if err := store.Write(source.ID, "binding.json", Binding{SessionID: "source-session", Transcript: path}); err != nil {
		t.Fatal(err)
	}
	fork, err := ForkManifest(source)
	if err != nil || !fork.Leader || fork.CodexContext != nil || fork.ForkSourceID != "source-session" {
		t.Fatalf("native fork metadata: %+v %v", fork, err)
	}
}
