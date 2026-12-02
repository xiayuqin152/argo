package providers

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// FT150-01: only a Claude-engine CLI gets --fallback-model, in the
// interactive launch and the headless task run alike.
func TestFallbackModelArgs(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cases := []struct {
		name    string
		profile model.Profile
		want    []string
	}{
		{"empty", model.Profile{Engine: "claude", Command: "claude"}, nil},
		{"single", model.Profile{Engine: "claude", Command: "claude", FallbackModels: []string{"sonnet"}}, []string{"--fallback-model", "sonnet"}},
		{"multiple", model.Profile{Engine: "claude", Command: "dscc", FallbackModels: []string{"a/sonnet", "haiku"}}, []string{"--fallback-model", "a/sonnet,haiku"}},
		{"codex", model.Profile{Engine: "codex", Command: "codex", FallbackModels: []string{"gpt"}}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := model.Manifest{ID: "fb-" + c.name, CWD: "/example", RootSessionID: "uuid", Profile: c.profile}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			launch, err := LaunchArgs(m, "/example/argo")
			if err != nil {
				t.Fatal(err)
			}
			task, err := taskArgs(c.profile, TaskMeta{Autonomy: AutonomyFull, SessionID: "uuid", Workdir: "/example"}, "/example/out.md")
			if err != nil {
				t.Fatal(err)
			}
			for kind, args := range map[string][]string{"launch": launch, "task": task} {
				i := slices.Index(args, "--fallback-model")
				var got []string
				if i >= 0 {
					got = args[i : i+2]
				}
				if !slices.Equal(got, c.want) || slices.Index(args[i+1:], "--fallback-model") >= 0 {
					t.Fatalf("%s args=%q want %q", kind, args, c.want)
				}
			}
		})
	}
}

func TestSetFallbackModels(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIFixture(t)
	f.standardSet()
	DetectCLIsNow()
	path, err := ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	fallbackOf := func(command string) []string {
		t.Helper()
		list, err := Catalog()
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range list {
			if p.Command == command {
				return p.FallbackModels
			}
		}
		t.Fatalf("no %s in %+v", command, list)
		return nil
	}
	// Refusals write nothing: a bad name, a CLI without the flag, an unknown command.
	for _, c := range []struct {
		command string
		models  []string
	}{{"claude", []string{"-p"}}, {"claude", []string{"a b"}}, {"claude", []string{"a,b"}}, {"codex", []string{"gpt"}}, {"opencode", []string{"x"}}, {"nope", []string{"x"}}} {
		if err := SetFallbackModels(c.command, c.models); err == nil {
			t.Fatalf("%s %q accepted", c.command, c.models)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a refused edit wrote config.json: %v", err)
	}
	// The retry after a refusal succeeds; names are trimmed, empty ones dropped.
	if err := SetFallbackModels("claude", []string{" sonnet ", "", "haiku"}); err != nil {
		t.Fatal(err)
	}
	if got := fallbackOf("claude"); !slices.Equal(got, []string{"sonnet", "haiku"}) {
		t.Fatalf("fallback = %q", got)
	}
	// A wrapper (engine detected as claude) takes them too.
	if err := SetFallbackModels("mycc", []string{"sonnet"}); err != nil {
		t.Fatal(err)
	}
	// hide → show keeps the entry that still carries fallback models.
	if err := EditProfile("hide", "claude", ProfileEdit{}); err != nil {
		t.Fatal(err)
	}
	if err := EditProfile("show", "claude", ProfileEdit{}); err != nil {
		t.Fatal(err)
	}
	if got := fallbackOf("claude"); !slices.Equal(got, []string{"sonnet", "haiku"}) {
		t.Fatalf("show dropped the fallback: %q", got)
	}
	// Clearing removes the field and the entry it alone kept.
	if err := SetFallbackModels("claude", nil); err != nil {
		t.Fatal(err)
	}
	if got := fallbackOf("claude"); got != nil {
		t.Fatalf("clear left %q", got)
	}
	profiles, err := configuredProfiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(profiles) != 1 || profiles[0].Command != "mycc" {
		t.Fatalf("config after clear = %+v", profiles)
	}
}

// Real Claude Code 2.1.289 records (local mock gateway, 529 overloaded on the
// primary): two retries, the model_fallback record, the fallback's answer.
func TestClaudeModelFallbackRecord(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile("testdata/claude-fallback.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	parse := func() model.Agent {
		s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
		root := s.Agents[0]
		if err := parseClaude(path, &root, &s, map[string]string{}); err != nil {
			t.Fatal(err)
		}
		return root
	}
	a := parse()
	if a.Fallback.From != "primary-opus" || a.Fallback.To != "backup-a" || a.Fallback.Trigger != "overloaded" || a.Fallback.At.IsZero() {
		t.Fatalf("fallback = %+v", a.Fallback)
	}
	if a.Status == model.Failed {
		t.Fatal("retries the fallback recovered from marked the agent failed")
	}
	// The next turn: the CLI tries the primary first and it answers.
	next := `{"type":"user","message":{"role":"user","content":"again"},"uuid":"u2","timestamp":"2026-11-06T01:12:00.000Z"}
{"type":"assistant","message":{"role":"assistant","model":"primary-opus","content":[{"type":"text","text":"ok"}]},"uuid":"a2","timestamp":"2026-11-06T01:12:01.000Z"}
`
	if err := os.WriteFile(path, append(b, next...), 0600); err != nil {
		t.Fatal(err)
	}
	if a := parse(); a.Fallback != (model.ModelFallback{}) {
		t.Fatalf("primary answered but fallback = %+v", a.Fallback)
	}
}

func TestClaudeModelFallbackRecoversFailedStatusWithoutBumpingActive(t *testing.T) {
	t.Parallel()
	// After an API error marked the lead Failed, model_fallback brings it back
	// to Active while generating on the fallback model.
	a, _ := claudeStateOf(t,
		claudePrompt("2026-11-06T01:10:00Z", "run"),
		claudeRec("assistant", "2026-11-06T01:10:01Z", object{"role": "assistant", "content": []any{object{"type": "text", "text": "API Error: 529 overloaded"}}}, object{"isApiErrorMessage": true, "error": "overloaded"}),
		claudeRec("system", "2026-11-06T01:10:02Z", nil, object{"subtype": "model_fallback", "originalModel": "primary-opus", "fallbackModel": "backup-sonnet", "trigger": "overloaded"}),
	)
	if a.Status != model.Active || a.Fallback.To != "backup-sonnet" {
		t.Fatalf("after fallback recovery: status=%s fallback=%+v, want active", a.Status, a.Fallback)
	}
	// When already Active, model_fallback must not bump StatusAt.
	a2, _ := claudeStateOf(t,
		claudePrompt("2026-11-06T01:10:00Z", "run"),
		claudeRec("system", "2026-11-06T01:10:05Z", nil, object{"subtype": "model_fallback", "originalModel": "primary-opus", "fallbackModel": "backup-sonnet", "trigger": "overloaded"}),
	)
	if a2.Status != model.Active || a2.StatusAt.Format("15:04:05") != "01:10:00" {
		t.Fatalf("model_fallback bumped Active StatusAt: status=%s at=%v", a2.Status, a2.StatusAt)
	}
}
