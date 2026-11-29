package providers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/paths"
)

func TestEffectiveHome(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(real, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", base)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")

	for _, p := range []model.Profile{
		{Engine: "claude", Command: "claude"},
		{Engine: "claude", Command: "wrapper"},
	} {
		home, source := EffectiveHome(p)
		if source != HomeSourceDefault || !paths.SameDir(home, filepath.Join(base, ".claude")) {
			t.Fatalf("Claude %s home = %q, source=%q", p.Command, home, source)
		}
	}
	declared := filepath.Join(alias, "missing", "home")
	if home, source := EffectiveHome(model.Profile{Engine: "claude", Command: "wrapper", NativeHome: declared}); source != HomeSourceDeclared || home != paths.Canonical(declared) {
		t.Fatalf("declared alias home = %q, source=%q; want %q/declared", home, source, paths.Canonical(declared))
	}
	t.Setenv("CODEX_HOME", alias)
	for _, command := range []string{"codex", "codex-wrapper"} {
		if home, source := EffectiveHome(model.Profile{Engine: "codex", Command: command}); source != HomeSourceDefault || home != paths.Canonical(real) {
			t.Fatalf("Codex %s home = %q, source=%q; want %q/default", command, home, source, paths.Canonical(real))
		}
	}
	if home, source := EffectiveHome(model.Profile{Engine: "gemini", Command: "gemini"}); source != HomeSourceDefault || !paths.SameDir(home, filepath.Join(base, ".gemini")) {
		t.Fatalf("standard Gemini home = %q, source=%q", home, source)
	}
	if home, source := EffectiveHome(model.Profile{Engine: "other", Command: "other-cli"}); source != HomeSourceUnknown || home != "" {
		t.Fatalf("other engine home = %q, source=%q; want unknown", home, source)
	}
	if home, source := EffectiveHome(model.Profile{Engine: "other", Command: "other-cli", NativeHome: declared}); source != HomeSourceDeclared || home != paths.Canonical(declared) {
		t.Fatalf("declared other engine home = %q, source=%q", home, source)
	}
	if home, source := EffectiveHome(model.Profile{Engine: "claude", Command: "wrapper", NativeHome: "relative/home"}); source != HomeSourceUnknown || home != "" {
		t.Fatalf("relative native_home = %q, source=%q; want unknown", home, source)
	}
}

// Undeclared claude/codex wrappers use the engine default in switching,
// Vault/native fork and live-session ownership. Skill visibility has its
// server-side half of this contract in TestSkillProfileVisibilityEffectiveHome.
func TestDefaultWrapperHomesAcrossProviders(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			home := filepath.Join(base, "."+engine)
			target := model.Profile{Name: "Default wrapper", Engine: engine, Command: "wrapper"}
			source := model.Manifest{ID: "source", CWD: "/w", NativeHome: home, RootSessionID: "sid",
				Profile: model.Profile{Name: "Standard", Engine: engine, Command: engine}}
			owner := source
			owner.Profile = target
			owner.NativeHome = ""
			checks := map[string]func() error{
				"switch CLI":   func() error { return CheckSwitchProfile(source, target) },
				"Vault resume": func() error { return CheckNativeHome(home, target) },
				"native fork":  func() error { return CheckForkHome(source, target) },
				"session ownership": func() error {
					matches, err := MatchesNativeSession(owner, engine, home, "sid")
					if err == nil && !matches {
						t.Fatal("default wrapper did not match its engine home")
					}
					return err
				},
			}
			for name, check := range checks {
				t.Run(name, func(t *testing.T) {
					if err := check(); err != nil {
						t.Fatalf("undeclared %s wrapper was rejected: %v", engine, err)
					}
				})
			}
		})
	}
}

func TestUnknownEngineFailsClosedAcrossProviders(t *testing.T) {
	if isolate(t) {
		return
	}
	home := t.TempDir()
	target := model.Profile{Name: "Other", Engine: "other", Command: "other-cli"}
	source := model.Manifest{ID: "source", CWD: "/w", RootSessionID: "sid",
		Profile: model.Profile{Name: "Other source", Engine: "other", Command: "other-source"}}
	owner := source
	owner.Profile = target
	checks := map[string]func() error{
		"switch CLI":   func() error { return CheckSwitchProfile(source, target) },
		"Vault resume": func() error { return CheckNativeHome(home, target) },
		"native fork":  func() error { return CheckForkHome(source, target) },
		"session ownership": func() error {
			_, err := MatchesNativeSession(owner, "other", home, "sid")
			return err
		},
	}
	for name, check := range checks {
		t.Run(name, func(t *testing.T) {
			err := check()
			if err == nil || !strings.Contains(err.Error(), "引擎「other」无法确定默认会话目录") || !strings.Contains(err.Error(), "native_home") {
				t.Fatalf("unknown engine error = %v", err)
			}
		})
	}
}
