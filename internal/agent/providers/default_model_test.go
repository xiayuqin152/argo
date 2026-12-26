package providers

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func writeDefaultModelTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestResolveDefaultModelClaude(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	claudeHome := filepath.Join(home, ".claude")
	cwd := filepath.Join(base, "project")
	if err := os.MkdirAll(claudeHome, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")

	t.Run("profile args model wins", func(t *testing.T) {
		writeDefaultModelTestFile(t, filepath.Join(claudeHome, "settings.json"), `{"model":"from-user-settings"}`)
		p := model.Profile{Name: "Claude", Engine: "claude", Command: "claude", NativeHome: claudeHome, Args: []string{"--model", "explicit-model"}}
		got := ResolveDefaultModel(p, cwd)
		if got.Model != "explicit-model" || got.Source != DefaultModelSourceProfile {
			t.Fatalf("profile model = %+v, want explicit-model/profile", got)
		}
	})

	t.Run("profile args settings file", func(t *testing.T) {
		settings := filepath.Join(base, "profile-settings.json")
		writeDefaultModelTestFile(t, settings, `{"model":"profile-settings-model"}`)
		p := model.Profile{Name: "Claude", Engine: "claude", Command: "claude", NativeHome: claudeHome, Args: []string{"--settings", settings}}
		got := ResolveDefaultModel(p, cwd)
		if got.Model != "profile-settings-model" || got.Source != DefaultModelSourceSettings {
			t.Fatalf("profile --settings model = %+v, want profile-settings-model/settings", got)
		}
	})

	waitSettings := filepath.Join(claudeHome, "settings.json")
	writeDefaultModelTestFile(t, waitSettings, `{"model":"from-user-settings"}`)

	t.Run("wrapper --model never executed", func(t *testing.T) {
		marker := filepath.Join(base, "wrapper-ran")
		wrapper := filepath.Join(base, "bin", "claude-wrap-flag")
		writeDefaultModelTestFile(t, wrapper, "#!/bin/sh\ntouch \""+marker+"\"\nexec claude --model wrapper-flag-model \"$@\"\n")
		p := model.Profile{Name: "Claude", Engine: "claude", Command: "claude-wrap-flag", Path: wrapper, NativeHome: claudeHome}
		got := ResolveDefaultModel(p, cwd)
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("wrapper script was executed during default model resolution")
		}
		if got.Model != "wrapper-flag-model" || got.Source != DefaultModelSourceWrapper {
			t.Fatalf("wrapper --model = %+v, want wrapper-flag-model/wrapper", got)
		}
	})

	t.Run("wrapper settings template and env fallback", func(t *testing.T) {
		template := filepath.Join(claudeHome, "bin", "wrapper-template.json")
		writeDefaultModelTestFile(t, template, `{"model":"wrapper-template-model"}`)
		wrapper := filepath.Join(base, "bin", "claude-wrap-template")
		writeDefaultModelTestFile(t, wrapper, `#!/bin/sh
TEMPLATE="$HOME/.claude/bin/wrapper-template.json"
RUNTIME="$(mktemp /tmp/claude-default-model.XXXXXX.json)"
cp "$TEMPLATE" "$RUNTIME"
exec claude --settings "$RUNTIME" "$@"
`)
		p := model.Profile{Name: "Claude", Engine: "claude", Command: "claude-wrap-template", Path: wrapper, NativeHome: claudeHome}
		got := ResolveDefaultModel(p, cwd)
		if got.Model != "wrapper-template-model" || got.Source != DefaultModelSourceWrapper {
			t.Fatalf("wrapper template model = %+v, want wrapper-template-model/wrapper", got)
		}
		writeDefaultModelTestFile(t, template, `{"env":{"ANTHROPIC_MODEL":"wrapper-template-env"}}`)
		got = ResolveDefaultModel(p, cwd)
		if got.Model != "wrapper-template-env" || got.Source != DefaultModelSourceWrapper {
			t.Fatalf("wrapper template env model = %+v, want wrapper-template-env/wrapper", got)
		}
	})

	t.Run("wrapper env model", func(t *testing.T) {
		wrapper := filepath.Join(base, "bin", "claude-wrap-env")
		writeDefaultModelTestFile(t, wrapper, "#!/bin/sh\nexport ANTHROPIC_MODEL=\"wrapper-env-model\"\nexec claude \"$@\"\n")
		p := model.Profile{Name: "Claude", Engine: "claude", Command: "claude-wrap-env", Path: wrapper, NativeHome: claudeHome}
		got := ResolveDefaultModel(p, cwd)
		if got.Model != "wrapper-env-model" || got.Source != DefaultModelSourceWrapper {
			t.Fatalf("wrapper env model = %+v, want wrapper-env-model/wrapper", got)
		}
	})

	t.Run("project settings beat user settings", func(t *testing.T) {
		projectDir := filepath.Join(base, "project-with-settings")
		writeDefaultModelTestFile(t, filepath.Join(projectDir, ".claude", "settings.json"), `{"model":"project-model"}`)
		p := model.Profile{Name: "Claude", Engine: "claude", Command: "claude", NativeHome: claudeHome}
		got := ResolveDefaultModel(p, projectDir)
		if got.Model != "project-model" || got.Source != DefaultModelSourceProjectSettings {
			t.Fatalf("project settings model = %+v, want project-model/project_settings", got)
		}
		writeDefaultModelTestFile(t, filepath.Join(projectDir, ".claude", "settings.local.json"), `{"env":{"ANTHROPIC_MODEL":"project-local-env"}}`)
		got = ResolveDefaultModel(p, projectDir)
		if got.Model != "project-local-env" || got.Source != DefaultModelSourceProjectSettings {
			t.Fatalf("project local env model = %+v, want project-local-env/project_settings", got)
		}
	})

	t.Run("user settings top-level and env", func(t *testing.T) {
		p := model.Profile{Name: "Claude", Engine: "claude", Command: "claude", NativeHome: claudeHome}
		got := ResolveDefaultModel(p, base)
		if got.Model != "from-user-settings" || got.Source != DefaultModelSourceSettings {
			t.Fatalf("user settings model = %+v, want from-user-settings/settings", got)
		}
		writeDefaultModelTestFile(t, waitSettings, `{"env":{"ANTHROPIC_MODEL":"user-env-model"}}`)
		got = ResolveDefaultModel(p, base)
		if got.Model != "user-env-model" || got.Source != DefaultModelSourceSettings {
			t.Fatalf("user env model = %+v, want user-env-model/settings", got)
		}
	})

	t.Run("unsafe settings model falls back to env then empty", func(t *testing.T) {
		isolatedHome := filepath.Join(base, "isolated-claude")
		writeDefaultModelTestFile(t, filepath.Join(isolatedHome, "settings.json"), `{"model":"/tmp/not-a-model","env":{"ANTHROPIC_MODEL":"valid-env-model","ANTHROPIC_API_KEY":"sk-secret-never-leak"}}`)
		p := model.Profile{Name: "Claude", Engine: "claude", Command: "claude", NativeHome: isolatedHome}
		got := ResolveDefaultModel(p, base)
		if got.Model != "valid-env-model" || got.Source != DefaultModelSourceSettings {
			t.Fatalf("unsafe model fallback = %+v, want valid-env-model/settings", got)
		}
		writeDefaultModelTestFile(t, filepath.Join(isolatedHome, "settings.json"), `{"model":"sk-secret-never-leak"}`)
		got = ResolveDefaultModel(p, base)
		if got.Model != "" || got.Source != "" {
			t.Fatalf("secret-looking model leaked: %+v", got)
		}
	})

	t.Run("mtime and size cache invalidates on file change", func(t *testing.T) {
		cacheHome := filepath.Join(base, "cache-claude")
		settings := filepath.Join(cacheHome, "settings.json")
		writeDefaultModelTestFile(t, settings, `{"model":"cached-a"}`)
		p := model.Profile{Name: "Claude", Engine: "claude", Command: "claude", NativeHome: cacheHome}
		if got := ResolveDefaultModel(p, base); got.Model != "cached-a" {
			t.Fatalf("initial cached model = %+v, want cached-a", got)
		}
		writeDefaultModelTestFile(t, settings, `{"model":"cached-b"}`)
		later := time.Now().Add(2 * time.Second)
		if err := os.Chtimes(settings, later, later); err != nil {
			t.Fatal(err)
		}
		if got := ResolveDefaultModel(p, base); got.Model != "cached-b" {
			t.Fatalf("updated cached model = %+v, want cached-b", got)
		}
	})
}

func TestResolveDefaultModelCodex(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	codexHome := filepath.Join(home, ".codex")
	cwd := filepath.Join(base, "project")
	if err := os.MkdirAll(codexHome, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", "")
	config := filepath.Join(codexHome, "config.toml")
	writeDefaultModelTestFile(t, config, `
# comment model = "ignored"
model = "gpt-top-level" # inline comment

[model_providers.custom]
model = "ignored-provider"

[profiles.fast]
model = 'gpt-fast-profile'

[profiles."deep.work"]
model = "gpt-deep-profile"

[profiles.fast.mcp_servers]
model = "ignored-nested"
`)

	t.Run("profile args models", func(t *testing.T) {
		for _, args := range [][]string{
			{"-m", "explicit-codex"},
			{"--model=explicit-codex"},
			{"-c", `model="explicit-codex"`},
		} {
			p := model.Profile{Name: "Codex", Engine: "codex", Command: "codex", NativeHome: codexHome, Args: args}
			got := ResolveDefaultModel(p, cwd)
			if got.Model != "explicit-codex" || got.Source != DefaultModelSourceProfile {
				t.Fatalf("args %q = %+v, want explicit-codex/profile", args, got)
			}
		}
	})

	t.Run("named profiles and top-level", func(t *testing.T) {
		cases := []struct {
			args   []string
			model  string
			source string
		}{
			{[]string{"-p", "fast"}, "gpt-fast-profile", DefaultModelSourceCodexProfile},
			{[]string{"--profile=deep.work"}, "gpt-deep-profile", DefaultModelSourceCodexProfile},
			{[]string{"--profile", "missing"}, "gpt-top-level", DefaultModelSourceCodexConfig},
			{nil, "gpt-top-level", DefaultModelSourceCodexConfig},
		}
		for _, tc := range cases {
			p := model.Profile{Name: "Codex", Engine: "codex", Command: "codex", NativeHome: codexHome, Args: tc.args}
			got := ResolveDefaultModel(p, cwd)
			if got.Model != tc.model || got.Source != tc.source {
				t.Fatalf("args %q = %+v, want %s/%s", tc.args, got, tc.model, tc.source)
			}
		}
	})

	t.Run("project config beats home config", func(t *testing.T) {
		projectDir := filepath.Join(base, "project-codex")
		writeDefaultModelTestFile(t, filepath.Join(projectDir, ".codex", "config.toml"), "model = \"project-codex-model\"\n")
		p := model.Profile{Name: "Codex", Engine: "codex", Command: "codex", NativeHome: codexHome}
		got := ResolveDefaultModel(p, projectDir)
		if got.Model != "project-codex-model" || got.Source != DefaultModelSourceCodexConfig {
			t.Fatalf("project codex config = %+v, want project-codex-model/codex_config", got)
		}
	})

	t.Run("wrapper flag and env", func(t *testing.T) {
		wrapper := filepath.Join(base, "bin", "codex-wrap")
		writeDefaultModelTestFile(t, wrapper, "#!/bin/sh\nexec codex -c model=\"wrapper-codex-model\" \"$@\"\n")
		p := model.Profile{Name: "Codex", Engine: "codex", Command: "codex-wrap", Path: wrapper, NativeHome: codexHome}
		got := ResolveDefaultModel(p, cwd)
		if got.Model != "wrapper-codex-model" || got.Source != DefaultModelSourceWrapper {
			t.Fatalf("codex wrapper flag = %+v, want wrapper-codex-model/wrapper", got)
		}
		envWrapper := filepath.Join(base, "bin", "codex-wrap-env")
		writeDefaultModelTestFile(t, envWrapper, "#!/bin/sh\nexport CODEX_MODEL=\"wrapper-codex-env\"\nexec codex \"$@\"\n")
		envHome := filepath.Join(base, "empty-codex-home")
		p = model.Profile{Name: "Codex", Engine: "codex", Command: "codex-wrap-env", Path: envWrapper, NativeHome: envHome}
		got = ResolveDefaultModel(p, base)
		if got.Model != "wrapper-codex-env" || got.Source != DefaultModelSourceWrapper {
			t.Fatalf("codex wrapper env = %+v, want wrapper-codex-env/wrapper", got)
		}
	})

	t.Run("config cache invalidates on file change", func(t *testing.T) {
		cacheHome := filepath.Join(base, "cache-codex")
		cachedConfig := filepath.Join(cacheHome, "config.toml")
		writeDefaultModelTestFile(t, cachedConfig, "model = \"codex-cached-a\"\n")
		p := model.Profile{Name: "Codex", Engine: "codex", Command: "codex", NativeHome: cacheHome}
		if got := ResolveDefaultModel(p, base); got.Model != "codex-cached-a" {
			t.Fatalf("initial codex cached model = %+v", got)
		}
		writeDefaultModelTestFile(t, cachedConfig, "model = \"codex-cached-b\"\n")
		later := time.Now().Add(2 * time.Second)
		if err := os.Chtimes(cachedConfig, later, later); err != nil {
			t.Fatal(err)
		}
		if got := ResolveDefaultModel(p, base); got.Model != "codex-cached-b" {
			t.Fatalf("updated codex cached model = %+v", got)
		}
	})

	t.Run("top-level profile and -c profile config", func(t *testing.T) {
		profileBase := t.TempDir()
		profileHome := filepath.Join(profileBase, "codex")
		writeDefaultModelTestFile(t, filepath.Join(profileHome, "config.toml"), `
profile = "fast"
model = "gpt-top"

[profiles.fast]
model = "gpt-fast-by-config"

[profiles.deep]
model = "gpt-deep-by-flag"
`)
		cases := []struct {
			args   []string
			model  string
			source string
		}{
			{nil, "gpt-fast-by-config", DefaultModelSourceCodexProfile},
			{[]string{"-p", "fast"}, "gpt-fast-by-config", DefaultModelSourceCodexProfile},
			{[]string{"-c", "profile=deep"}, "gpt-deep-by-flag", DefaultModelSourceCodexProfile},
			{[]string{"--config=profile=deep"}, "gpt-deep-by-flag", DefaultModelSourceCodexProfile},
			{[]string{"-cprofile=deep"}, "gpt-deep-by-flag", DefaultModelSourceCodexProfile},
			{[]string{"-p", "missing"}, "gpt-top", DefaultModelSourceCodexConfig},
			{[]string{"-c", "profile=missing"}, "gpt-top", DefaultModelSourceCodexConfig},
		}
		for _, tc := range cases {
			p := model.Profile{Name: "Codex", Engine: "codex", Command: "codex", NativeHome: profileHome, Args: tc.args}
			got := ResolveDefaultModel(p, filepath.Join(profileBase, "work"))
			if got.Model != tc.model || got.Source != tc.source {
				t.Fatalf("args %q = %+v, want %s/%s", tc.args, got, tc.model, tc.source)
			}
		}
	})
}

func TestResolveDefaultModelWrapperSecurity(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	cwd := filepath.Join(base, "project")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")

	t.Run("symlink settings and wrapper rejected", func(t *testing.T) {
		realSettings := filepath.Join(base, "real-settings.json")
		writeDefaultModelTestFile(t, realSettings, `{"model":"symlink-target-model"}`)
		linkHome := filepath.Join(base, "symlink-home")
		if err := os.MkdirAll(linkHome, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realSettings, filepath.Join(linkHome, "settings.json")); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		p := model.Profile{Name: "Claude", Engine: "claude", Command: "claude", NativeHome: linkHome}
		if got := ResolveDefaultModel(p, cwd); got.Model != "" {
			t.Fatalf("symlink settings was followed: %+v", got)
		}
		realWrapper := filepath.Join(base, "real-claude-wrap")
		writeDefaultModelTestFile(t, realWrapper, "#!/bin/sh\nexec claude --model wrapper-target-model \"$@\"\n")
		linkWrapper := filepath.Join(base, "link-claude-wrap")
		if err := os.Symlink(realWrapper, linkWrapper); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		p = model.Profile{Name: "Claude", Engine: "claude", Command: "link-claude-wrap", Path: linkWrapper, NativeHome: filepath.Join(base, "empty-home")}
		if got := ResolveDefaultModel(p, cwd); got.Model != "" {
			t.Fatalf("symlink wrapper was followed: %+v", got)
		}
	})

	t.Run("subagent and haiku envs are not main default", func(t *testing.T) {
		wrapper := filepath.Join(base, "bin", "claude-subagent-env")
		writeDefaultModelTestFile(t, wrapper, "#!/bin/sh\nexport CLAUDE_CODE_SUBAGENT_MODEL=\"subagent-model\"\nexport ANTHROPIC_DEFAULT_HAIKU_MODEL=\"haiku-model\"\nexec claude \"$@\"\n")
		p := model.Profile{Name: "Claude", Engine: "claude", Command: "claude-subagent-env", Path: wrapper, NativeHome: filepath.Join(base, "env-home")}
		if got := ResolveDefaultModel(p, cwd); got.Model != "" {
			t.Fatalf("subagent/haiku env misdetected as default: %+v", got)
		}
		mainWrapper := filepath.Join(base, "bin", "claude-main-env")
		writeDefaultModelTestFile(t, mainWrapper, "#!/bin/sh\nexport ANTHROPIC_MODEL=\"main-session-model\"\nexec claude \"$@\"\n")
		p.Path = mainWrapper
		p.Command = "claude-main-env"
		got := ResolveDefaultModel(p, cwd)
		if got.Model != "main-session-model" || got.Source != DefaultModelSourceWrapper {
			t.Fatalf("ANTHROPIC_MODEL not recognized: %+v", got)
		}
	})

	t.Run("MAIN_SETTINGS backup variable excluded from templates", func(t *testing.T) {
		writeDefaultModelTestFile(t, filepath.Join(home, "main-settings.json"), `{"model":"main-settings-should-not-load"}`)
		wrapper := filepath.Join(base, "bin", "claude-backup-wrap")
		writeDefaultModelTestFile(t, wrapper, `#!/bin/sh
MAIN_SETTINGS="$HOME/main-settings.json"
RUNTIME="$(mktemp /tmp/claude-main-settings.XXXXXX.json)"
cp "$MAIN_SETTINGS" "$RUNTIME"
exec claude --settings "$RUNTIME" "$@"
`)
		p := model.Profile{Name: "Claude", Engine: "claude", Command: "claude-backup-wrap", Path: wrapper, NativeHome: filepath.Join(base, "backup-home")}
		if got := ResolveDefaultModel(p, cwd); got.Model != "" || got.Source != "" {
			t.Fatalf("MAIN_SETTINGS backup variable used as settings template: %+v", got)
		}
	})

	t.Run("unsafe explicit profile model rejected", func(t *testing.T) {
		for _, bad := range []string{"/tmp/not-a-model", "https://gateway.example/model", "sk-secret-model-token", "C:/Users/secret/model"} {
			p := model.Profile{Name: "Claude", Engine: "claude", Command: "claude", NativeHome: filepath.Join(base, "unsafe-home"), Args: []string{"--model", bad}}
			if got := ResolveDefaultModel(p, cwd); got.Model != "" || got.Source != "" {
				t.Fatalf("unsafe profile model %q leaked: %+v", bad, got)
			}
		}
	})

	t.Run("cache is bounded", func(t *testing.T) {
		var cache defaultModelCache[int]
		for i := 0; i < maxDefaultModelCacheEntries*2; i++ {
			cache.put(fmt.Sprintf("/tmp/default-model-cache/%d", i), defaultModelFileStamp{}, i)
		}
		cache.mu.Lock()
		n := len(cache.entries)
		cache.mu.Unlock()
		if n == 0 || n > maxDefaultModelCacheEntries {
			t.Fatalf("cache entries = %d, want bounded <= %d", n, maxDefaultModelCacheEntries)
		}
	})
}
