package providers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
)

func TestCheckForkHome(t *testing.T) {
	if isolate(t) {
		return
	}
	a, b := t.TempDir(), t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(a, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", a)
	src := model.Manifest{NativeHome: a, Profile: model.Profile{Name: "CC", Engine: "claude", Command: "claude"}}
	for _, tc := range []struct {
		name    string
		target  model.Profile
		wantErr string
	}{
		{"same profile", src.Profile, ""},
		{"wrapper in the same home", model.Profile{Name: "W", Engine: "claude", Command: "/bin/wcc", NativeHome: a}, ""},
		{"wrapper in another home", model.Profile{Name: "W", Engine: "claude", Command: "/bin/wcc", NativeHome: b}, "不同"},
		{"wrapper declaring the source home through a symlink alias", model.Profile{Name: "W", Engine: "claude", Command: "/bin/wcc", NativeHome: alias}, ""},
		{"wrapper without a declared home uses the engine default", model.Profile{Name: "W", Engine: "claude", Command: "/bin/wcc"}, ""},
	} {
		err := CheckForkHome(src, tc.target)
		if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	unknown := src
	unknown.Profile = model.Profile{Name: "W", Engine: "other", Command: "/bin/other"}
	if err := CheckForkHome(unknown, unknown.Profile); err == nil || !strings.Contains(err.Error(), "引擎「other」无法确定默认会话目录") {
		t.Fatalf("same-profile native fork with no engine default: %v", err)
	}
	codex := model.Manifest{NativeHome: a, Profile: model.Profile{Name: "Codex", Engine: "codex", NativeHome: a}}
	target := codex.Profile
	target.NativeHome = b
	if err := CheckForkHome(codex, target); err == nil {
		t.Error("same profile name accepted a different Codex home")
	}
	target.NativeHome = alias
	if err := CheckForkHome(codex, target); err != nil {
		t.Errorf("same Codex home through an alias: %v", err)
	}
	changed := []string{"CLAUDE_CONFIG_DIR=" + b}
	if err := CheckForkHome(src, src.Profile, changed); err != nil {
		t.Fatalf("standard CLI can still use the recorded home: %v", err)
	}
	for _, p := range []model.Profile{
		{Name: "CC", Engine: "claude", Command: "wrapper"},
		{Name: "CC", Engine: "claude", Command: "claude", Alias: true},
	} {
		src.Profile = p
		if err := CheckForkHome(src, p, changed); err == nil {
			t.Errorf("same-name unpinned fork crossed homes: %+v", p)
		}
		if err := CheckSwitchProfile(src, p); err != nil {
			t.Errorf("unchanged home rejected: %v", err)
		}
	}
}

func TestCodexNativeForkUsesArchivedTranscriptHome(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "archived_sessions", "rollout-saved.jsonl")
	writeLines(t, path, codexMeta("saved", "", ""))
	source := model.Manifest{Profile: model.Profile{Engine: "codex", Command: "codex"}, Transcript: path}
	fork, err := ForkManifest(source)
	if err != nil || fork.NativeHome != home || fork.ForkSourceID != "saved" {
		t.Fatalf("archived fork: source=%q home=%q, err=%v", fork.ForkSourceID, fork.NativeHome, err)
	}
	for _, alias := range []bool{false, true} {
		fork.Profile = model.Profile{Engine: "codex", Command: "wrapper", Alias: alias}
		if got := AgentHomeEnvironment([]string{"CODEX_HOME=/other"}, fork); len(got) != 1 || got[0] != "CODEX_HOME="+home {
			t.Errorf("Codex fork through wrapper (alias=%v) lost the source home: %v", alias, got)
		}
	}
}

// The history library's resume/fork uses the same comparison on a session's
// recorded home (not a manifest): a declared home wins, an undeclared wrapper
// uses the engine default, and a known target accepts an unknown source home
// because there is no mismatch to prove.
func TestCheckNativeHome(t *testing.T) {
	if isolate(t) {
		return
	}
	home, other := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(home, alias); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		home    string
		target  model.Profile
		wantErr string
	}{
		{"declared same home", home, model.Profile{Name: "W", Engine: "claude", Command: "/bin/wcc", NativeHome: home}, ""},
		{"declared home through a symlink alias", home, model.Profile{Name: "W", Engine: "claude", Command: "/bin/wcc", NativeHome: alias}, ""},
		{"declared another home", home, model.Profile{Name: "W", Engine: "claude", Command: "/bin/wcc", NativeHome: other}, "会话目录"},
		{"wrapper without a declared home uses the engine default", home, model.Profile{Name: "W", Engine: "claude", Command: "/bin/wcc"}, ""},
		{"no recorded session home accepts the engine default", "", model.Profile{Name: "W", Engine: "claude", Command: "/bin/wcc"}, ""},
		{"no recorded session home", "", model.Profile{Name: "W", Engine: "claude", Command: "/bin/wcc", NativeHome: other}, ""},
	} {
		err := CheckNativeHome(tc.home, tc.target)
		if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	// The standard CLI follows CLAUDE_CONFIG_DIR/default: with the variable
	// set elsewhere, the session home differs and must be refused.
	t.Setenv("CLAUDE_CONFIG_DIR", other)
	if err := CheckNativeHome(home, model.Profile{Name: "claude", Engine: "claude", Command: "claude"}); err == nil {
		t.Fatal("a standard CLI reading another config dir was accepted")
	}
}
