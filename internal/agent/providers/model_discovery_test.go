package providers

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDiscoverLocalModelsClaude(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	cwd := t.TempDir()

	// Home settings.json + settings.local.json (include secret keys that MUST NOT leak)
	if err := os.WriteFile(filepath.Join(home, "settings.json"), []byte(`{
		"model": "claude-sonnet-5-5",
		"availableModels": ["claude-opus-5-5", {"id": "claude-haiku-5-5"}, "<synthetic>", "/tmp/not-a-model"],
		"env": {
			"ANTHROPIC_MODEL": "claude-sonnet-5-5",
			"ANTHROPIC_DEFAULT_OPUS_MODEL": "claude-opus-5-5",
			"ANTHROPIC_DEFAULT_SONNET_MODEL": "vendor/sonnet-custom",
			"ANTHROPIC_DEFAULT_HAIKU_MODEL": "claude-haiku-5-5",
			"CLAUDE_CODE_SUBAGENT_MODEL": "claude-subagent-1",
			"ANTHROPIC_API_KEY": "sk-ant-secret-key-must-not-leak",
			"ANTHROPIC_AUTH_TOKEN": "tok-secret-must-not-leak",
			"AWS_SECRET_ACCESS_KEY": "aws-secret-must-not-leak",
			"ANTHROPIC_BASE_URL": "https://gateway.internal.example/v1"
		}
	}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "settings.local.json"), []byte(`{
		"model": "claude-local-override"
	}`), 0600); err != nil {
		t.Fatal(err)
	}

	// Project .claude/settings.json + settings.local.json
	projClaude := filepath.Join(cwd, ".claude")
	if err := os.MkdirAll(projClaude, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projClaude, "settings.json"), []byte(`{
		"model": "claude-project-model",
		"availableModels": ["claude-opus-5-5", "claude-project-extra"]
	}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projClaude, "settings.local.json"), []byte(`{
		"env": {
			"ANTHROPIC_MODEL": "claude-project-local",
			"SECRET_TOKEN": "should-never-appear"
		}
	}`), 0600); err != nil {
		t.Fatal(err)
	}

	// Shell wrapper script (must NOT be executed!)
	marker := filepath.Join(t.TempDir(), "should-not-exist")
	wrapper := filepath.Join(t.TempDir(), "claude-wrap")
	script := `#!/bin/sh
touch "` + marker + `"
MODEL="claude-wrapper-var"
export ANTHROPIC_API_KEY="sk-wrapper-secret-never-leak"
export ANTHROPIC_MODEL="$MODEL"
if [ "$1" = "fast" ]; then
  export ANTHROPIC_MODEL="claude-wrapper-branch"
fi
echo --model fake-echo-model
exec claude --model "$MODEL" --model "$UNEXPANDED_VAR" "$@"
`
	if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}

	got := DiscoverLocalModels(ModelDiscoveryOptions{
		Engine:         "claude",
		NativeHome:     home,
		CWD:            cwd,
		ExecutablePath: wrapper,
		ProfileArgs:    []string{"--model", "claude-profile-arg"},
		ProfileModels:  []string{"claude-profile-declared", "kiro/*"},
		FallbackModels: []string{"claude-fallback-1"},
		Observed:       "claude-opus-5-5",
		Selection:      "claude-sonnet-5-5",
		Tiers: []ModelTier{
			{ID: "t1", CLI: "Claude Code", Model: "claude-opus-5-5"},
			{ID: "t2", CLI: "Claude Code", Model: "claude-tier-only"},
			{ID: "t3", CLI: "Claude Code", Model: ""},
		},
	})

	if _, err := os.Stat(marker); err == nil {
		t.Fatal("wrapper script was executed during static model discovery")
	}

	byID := map[string][]string{}
	var order []string
	for _, m := range got {
		byID[m.ID] = m.Sources
		order = append(order, m.ID)
		// Never leak filesystem paths or secrets anywhere in ID or Sources.
		if strings.Contains(m.ID, home) || strings.Contains(m.ID, cwd) || strings.Contains(m.ID, "secret") || strings.Contains(m.ID, "gateway") {
			t.Fatalf("leaked sensitive value in candidate ID: %+v", m)
		}
		for _, src := range m.Sources {
			if strings.Contains(src, "/") || strings.Contains(src, home) || strings.Contains(src, cwd) {
				t.Fatalf("leaked path in source tag: %+v", m)
			}
		}
	}

	// Priority order: observed first, launch second, profile args/models/fallbacks, tiers, settings, project_settings, wrapper.
	if len(order) < 2 || order[0] != "claude-opus-5-5" || order[1] != "claude-sonnet-5-5" {
		t.Fatalf("unexpected priority order: %v", order)
	}
	for _, wantSrc := range []string{"observed", "tier", "settings", "project_settings"} {
		if !slices.Contains(byID["claude-opus-5-5"], wantSrc) {
			t.Fatalf("claude-opus-5-5 missing merged source %q: %v", wantSrc, byID["claude-opus-5-5"])
		}
	}
	for _, want := range []struct {
		id, src string
	}{
		{"claude-profile-arg", "profile"},
		{"claude-profile-declared", "profile"},
		{"claude-fallback-1", "profile"},
		{"claude-tier-only", "tier"},
		{"claude-haiku-5-5", "settings"},
		{"vendor/sonnet-custom", "settings"},
		{"claude-subagent-1", "settings"},
		{"claude-local-override", "settings"},
		{"claude-project-model", "project_settings"},
		{"claude-project-extra", "project_settings"},
		{"claude-project-local", "project_settings"},
		{"claude-wrapper-var", "wrapper"},
		{"claude-wrapper-branch", "wrapper"},
	} {
		if !slices.Contains(byID[want.id], want.src) {
			t.Fatalf("missing candidate %q with source %q; got %+v", want.id, want.src, byID)
		}
	}
	for _, forbidden := range []string{
		"kiro/*", "<synthetic>", "/tmp/not-a-model", "fake-echo-model", "$UNEXPANDED_VAR",
		"sk-ant-secret-key-must-not-leak", "tok-secret-must-not-leak", "aws-secret-must-not-leak",
		"should-never-appear", "sk-wrapper-secret-never-leak",
	} {
		if _, exists := byID[forbidden]; exists {
			t.Fatalf("forbidden candidate %q appeared in %+v", forbidden, byID)
		}
	}
}

func TestDiscoverLocalModelsCodex(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	cwd := t.TempDir()

	homeTOML := `
# comment: model = "commented-out"
model = "gpt-6-astra" # inline comment
approval_policy = "never"

[model_providers.custom]
model = "ignored-provider-section"
base_url = "https://codex.internal.example/v1"
api_key = "sk-codex-secret"

[profiles.fast]
model = 'gpt-6.1-terra'

[profiles."deep.work"]
model = "gpt-6.1-sol"

[profiles.fast.mcp_servers]
model = "ignored-nested-subtable"

[[rules]]
model = "ignored-array-table"
`
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(homeTOML), 0600); err != nil {
		t.Fatal(err)
	}

	projCodex := filepath.Join(cwd, ".codex")
	if err := os.MkdirAll(projCodex, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projCodex, "config.toml"), []byte(`model = "gpt-6-project"`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	wrapper := filepath.Join(t.TempDir(), "codex-wrap")
	if err := os.WriteFile(wrapper, []byte(`#!/usr/bin/env bash
curl -m 5 https://example.com >/dev/null
python3 -m json.tool </dev/null
git commit -m fix >/dev/null
export CODEX_MODEL="gpt-6-luna"
exec codex -c model="gpt-6-flag" "$@"
`), 0700); err != nil {
		t.Fatal(err)
	}

	got := DiscoverLocalModels(ModelDiscoveryOptions{
		Engine:         "codex",
		NativeHome:     home,
		CWD:            cwd,
		ExecutablePath: wrapper,
		ProfileArgs:    []string{"-m", "gpt-6-astra"},
		Observed:       "gpt-6.1-sol",
	})

	byID := map[string][]string{}
	for _, m := range got {
		byID[m.ID] = m.Sources
	}
	for _, want := range []struct{ id, src string }{
		{"gpt-6.1-sol", "observed"},
		{"gpt-6.1-sol", "codex_config"},
		{"gpt-6-astra", "profile"},
		{"gpt-6-astra", "codex_config"},
		{"gpt-6.1-terra", "codex_config"},
		{"gpt-6-project", "codex_config"},
		{"gpt-6-luna", "wrapper"},
		{"gpt-6-flag", "wrapper"},
	} {
		if !slices.Contains(byID[want.id], want.src) {
			t.Fatalf("missing codex candidate %q (%q); got %+v", want.id, want.src, byID)
		}
	}
	for _, forbidden := range []string{
		"commented-out", "ignored-provider-section", "ignored-nested-subtable",
		"ignored-array-table", "sk-codex-secret", "https://codex.internal.example/v1",
		"5", "json.tool", "fix", "https://example.com",
	} {
		if _, exists := byID[forbidden]; exists {
			t.Fatalf("forbidden codex candidate %q leaked: %+v", forbidden, byID)
		}
	}
}

func TestDiscoverLocalModelsBoundsAndUnsupported(t *testing.T) {
	t.Parallel()
	if got := DiscoverLocalModels(ModelDiscoveryOptions{Engine: "gemini", Observed: "gemini-2.5"}); len(got) != 0 {
		t.Fatalf("unsupported engine must return empty slice, got %+v", got)
	}

	// Oversized settings file (> 256 KiB) and binary executable (no #!) are safely ignored.
	home := t.TempDir()
	huge := `{"model":"too-big","pad":"` + strings.Repeat("a", maxModelDiscoveryBytes+1024) + `"}`
	if err := os.WriteFile(filepath.Join(home, "settings.json"), []byte(huge), 0600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "claude-bin")
	if err := os.WriteFile(bin, []byte("\x7fELF\x00--model binary-fake"), 0700); err != nil {
		t.Fatal(err)
	}
	if got := DiscoverLocalModels(ModelDiscoveryOptions{Engine: "claude", NativeHome: home, ExecutablePath: bin}); len(got) != 0 {
		t.Fatalf("oversized/binary inputs must produce no candidates, got %+v", got)
	}
}

func TestExtractSettingsPathsFromArgs(t *testing.T) {
	t.Parallel()
	home := "/home/tester"
	cwd := "/work/project"

	got := ExtractSettingsPathsFromArgs([]string{
		"claude",
		"--settings", "/run/user/1000/a.json",
		"--settings=/run/user/1000/b.json",
		"--settings", "~/custom/c.json",
		"--settings=~/custom/d.json",
		"--settings", "./rel/e.json",
		"--settings=../shared/f.json",
		"--settings", `"/run/user/1000/my dir/g.json"`,
		`--settings='/run/user/1000/my dir/h.json'`,
		`--settings="~/my dir/i.json"`,
		`--settings='./rel dir/j.json'`,
		"--settings", `"/run/user/1000/with \"quote\".json"`,
		"--settings", "/run/user/1000/it's.json",
		"--settings", "/run/user/1000/a.json", // duplicate
		"--settings", `{"model":"inline/ignored"}`,
		`--settings='{"model":"single-quoted-inline/ignored"}'`,
		`--settings="{\"model\":\"double-quoted-inline/ignored\"}"`,
		"--settings", `"/tmp/unterminated.json`,
		"--settings", `"/tmp/a.json" "/tmp/b.json"`,
		`--settings=''`,
		"--settings", "--model", "claude-sonnet-5-5",
		"--settings", "$HOME/unexpanded.json",
		"--settings", "https://example.com/remote.json",
		"--settings", "file:///run/user/1000/fileurl.json",
		"--settings", "~other/user.json",
		"--",
		"--settings", "/after/dashdash.json",
	}, cwd, home)

	want := []string{
		"/run/user/1000/a.json",
		"/run/user/1000/b.json",
		"/home/tester/custom/c.json",
		"/home/tester/custom/d.json",
		"/work/project/rel/e.json",
		"/work/shared/f.json",
		"/run/user/1000/my dir/g.json",
		"/run/user/1000/my dir/h.json",
		"/home/tester/my dir/i.json",
		"/work/project/rel dir/j.json",
		`/run/user/1000/with "quote".json`,
		"/run/user/1000/it's.json",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ExtractSettingsPathsFromArgs = %q, want %q", got, want)
	}

	// Relative path without absolute cwd is ignored rather than resolved against process cwd.
	if rel := ExtractSettingsPathsFromArgs([]string{"--settings", "local.json"}, "", home); len(rel) != 0 {
		t.Fatalf("relative path without cwd must be ignored, got %q", rel)
	}
}

func TestDiscoverLocalModelsClaudeOverrideAndStrictEnforcement(t *testing.T) {
	t.Parallel()
	userHome := t.TempDir()
	claudeHome := filepath.Join(userHome, ".claude")
	cwd := t.TempDir()
	if err := os.MkdirAll(filepath.Join(claudeHome, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cwd, ".claude"), 0700); err != nil {
		t.Fatal(err)
	}

	// Lower-priority ~/.claude/settings.json and project settings with unrelated models + secrets.
	if err := os.WriteFile(filepath.Join(claudeHome, "settings.json"), []byte(`{
		"model": "claude-opus-home-leak",
		"availableModels": ["claude-opus-home-leak", "claude-sonnet-home-leak", "claude-haiku-home-leak"],
		"env": {
			"ANTHROPIC_MODEL": "claude-env-home-leak",
			"ANTHROPIC_API_KEY": "sk-ant-home-secret-must-not-leak"
		}
	}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, ".claude", "settings.json"), []byte(`{
		"model": "claude-project-leak"
	}`), 0600); err != nil {
		t.Fatal(err)
	}

	restrictedJSON := `{
		"model": "custom/a",
		"availableModels": ["custom/a", "custom/b"],
		"enforceAvailableModels": true,
		"modelPicker": {
			"options": [
				{"model": "custom/a", "label": "Model A"},
				{"model": "custom/b", "label": "Model B"}
			],
			"replaceBuiltInOptions": true
		},
		"env": {
			"ANTHROPIC_DEFAULT_HAIKU_MODEL": "custom/env-subagent-not-in-picker",
			"ANTHROPIC_API_KEY": "sk-override-secret-must-not-leak"
		}
	}`
	runtimeSettings := filepath.Join(t.TempDir(), "runtime-settings.json")
	if err := os.WriteFile(runtimeSettings, []byte(restrictedJSON), 0600); err != nil {
		t.Fatal(err)
	}
	templateSettings := filepath.Join(claudeHome, "bin", "custom-template.json")
	if err := os.WriteFile(templateSettings, []byte(restrictedJSON), 0600); err != nil {
		t.Fatal(err)
	}
	mcpJSON := filepath.Join(claudeHome, "bin", "mcp.json")
	if err := os.WriteFile(mcpJSON, []byte(`{"model":"mcp-should-not-load","availableModels":["mcp-should-not-load"],"enforceAvailableModels":true}`), 0600); err != nil {
		t.Fatal(err)
	}

	tiers := []ModelTier{
		{ID: "t1", CLI: "Claude Code", Model: "claude-opus-tier-leak"},
		{ID: "t2", CLI: "Claude Code", Model: "claude-sonnet-tier-leak"},
	}

	assertStrictlyTwo := func(t *testing.T, res DiscoverLocalModelsResult) {
		t.Helper()
		if !res.Restricted {
			t.Fatalf("expected Restricted=true, got %+v", res)
		}
		if len(res.Models) != 2 {
			t.Fatalf("expected strictly 2 models, got %+v", res.Models)
		}
		byID := map[string]DiscoveredModel{}
		for _, m := range res.Models {
			byID[m.ID] = m
			for _, sensitive := range []string{userHome, cwd, runtimeSettings, "secret"} {
				if strings.Contains(m.ID, sensitive) || strings.Contains(m.Label, sensitive) {
					t.Fatalf("leaked sensitive value %q in %+v", sensitive, m)
				}
				for _, src := range m.Sources {
					if strings.Contains(src, "/") || strings.Contains(src, sensitive) {
						t.Fatalf("leaked sensitive value %q in source %+v", sensitive, m)
					}
				}
			}
		}
		if byID["custom/a"].Label != "Model A" || byID["custom/b"].Label != "Model B" {
			t.Fatalf("labels mismatch: %+v", res.Models)
		}
	}

	t.Run("runtime --settings override", func(t *testing.T) {
		res := DiscoverLocalModelsDetailed(ModelDiscoveryOptions{
			Engine:                "claude",
			NativeHome:            claudeHome,
			HomeDir:               userHome,
			CWD:                   cwd,
			OverrideSettingsPaths: []string{runtimeSettings},
			ProfileModels:         []string{"claude-profile-leak"},
			FallbackModels:        []string{"claude-fallback-leak"},
			Observed:              "custom/a",
			Tiers:                 tiers,
		})
		assertStrictlyTwo(t, res)
		if res.Models[0].ID != "custom/a" || !slices.Contains(res.Models[0].Sources, "observed") || !slices.Contains(res.Models[0].Sources, "settings") {
			t.Fatalf("observed model did not merge override metadata: %+v", res.Models)
		}
	})

	t.Run("wrapper template variable indirection", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "must-not-run")
		wrapper := filepath.Join(t.TempDir(), "custom-wrapper")
		script := `#!/bin/sh
touch "` + marker + `"
TEMPLATE="$HOME/.claude/bin/custom-template.json"
MCP_CONFIG="$HOME/.claude/bin/mcp.json"
RUNTIME_SETTINGS="$(mktemp /tmp/claude-settings.XXXXXX.json)"
cp "$TEMPLATE" "$RUNTIME_SETTINGS"
exec claude --mcp-config "$MCP_CONFIG" --settings "$RUNTIME_SETTINGS" "$@"
`
		if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		res := DiscoverLocalModelsDetailed(ModelDiscoveryOptions{
			Engine:         "claude",
			NativeHome:     claudeHome,
			HomeDir:        userHome,
			CWD:            cwd,
			ExecutablePath: wrapper,
			ProfileModels:  []string{"claude-profile-leak"},
			Tiers:          tiers,
		})
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("wrapper script was executed during static template discovery")
		}
		assertStrictlyTwo(t, res)
	})

	t.Run("wrapper direct --settings=$HOME/... and heredoc fallback", func(t *testing.T) {
		directWrap := filepath.Join(t.TempDir(), "direct-wrap")
		if err := os.WriteFile(directWrap, []byte("#!/bin/sh\nexec claude --settings=\"$HOME/.claude/bin/custom-template.json\" \"$@\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		res := DiscoverLocalModelsDetailed(ModelDiscoveryOptions{
			Engine:         "claude",
			NativeHome:     claudeHome,
			HomeDir:        userHome,
			CWD:            cwd,
			ExecutablePath: directWrap,
			Tiers:          tiers,
		})
		assertStrictlyTwo(t, res)

		heredocWrap := filepath.Join(t.TempDir(), "heredoc-wrap")
		heredocScript := `#!/bin/sh
TEMPLATE="$HOME/.claude/bin/custom-template.json"
MCP_CONFIG="$HOME/.claude/bin/mcp.json"
OUT="$(mktemp /tmp/claude-hd.XXXXXX.json)"
export TEMPLATE OUT
python3 - <<'PY'
import os, shutil
shutil.copy(os.environ["TEMPLATE"], os.environ["OUT"])
PY
exec claude --settings "$OUT" "$@"
`
		if err := os.WriteFile(heredocWrap, []byte(heredocScript), 0700); err != nil {
			t.Fatal(err)
		}
		res2 := DiscoverLocalModelsDetailed(ModelDiscoveryOptions{
			Engine:         "claude",
			NativeHome:     claudeHome,
			HomeDir:        userHome,
			CWD:            cwd,
			ExecutablePath: heredocWrap,
			Tiers:          tiers,
		})
		assertStrictlyTwo(t, res2)
	})

	t.Run("echo --settings is ignored and non-restricted keeps labels", func(t *testing.T) {
		echoWrap := filepath.Join(t.TempDir(), "echo-wrap")
		if err := os.WriteFile(echoWrap, []byte("#!/bin/sh\necho --settings \""+runtimeSettings+"\"\nexec claude \"$@\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		unrestrictedHome := t.TempDir()
		if err := os.WriteFile(filepath.Join(unrestrictedHome, "settings.json"), []byte(`{
			"model": "claude-sonnet-5-5",
			"modelPicker": {
				"options": [
					{"model": "claude-sonnet-5-5", "label": "Sonnet 5.5"},
					{"model": "claude-bad-path", "label": "/Users/alice/.claude/settings.json"},
					{"model": "claude-bad-secret", "label": "api_key=sk-ant-secretvalue12345"},
					{"model": "claude-bad-ctrl", "label": "Bad\nLabel"},
					{"model": "claude-long-label", "label": "`+strings.Repeat("L", 100)+`"}
				],
				"replaceBuiltInOptions": false
			}
		}`), 0600); err != nil {
			t.Fatal(err)
		}
		res := DiscoverLocalModelsDetailed(ModelDiscoveryOptions{
			Engine:         "claude",
			NativeHome:     unrestrictedHome,
			HomeDir:        userHome,
			ExecutablePath: echoWrap,
			Tiers:          tiers,
		})
		if res.Restricted {
			t.Fatalf("echo --settings must not restrict discovery: %+v", res)
		}
		byID := map[string]DiscoveredModel{}
		for _, m := range res.Models {
			byID[m.ID] = m
		}
		if byID["claude-sonnet-5-5"].Label != "Sonnet 5.5" {
			t.Fatalf("missing clean modelPicker label: %+v", byID["claude-sonnet-5-5"])
		}
		if byID["claude-bad-path"].Label != "" || byID["claude-bad-secret"].Label != "" || byID["claude-bad-ctrl"].Label != "" {
			t.Fatalf("unsafe labels must be dropped: path=%q secret=%q ctrl=%q",
				byID["claude-bad-path"].Label, byID["claude-bad-secret"].Label, byID["claude-bad-ctrl"].Label)
		}
		if len([]rune(byID["claude-long-label"].Label)) != maxModelLabelRunes {
			t.Fatalf("long label length = %d, want %d", len([]rune(byID["claude-long-label"].Label)), maxModelLabelRunes)
		}
		if _, ok := byID["claude-opus-tier-leak"]; !ok {
			t.Fatalf("unrestricted discovery should retain tier models: %+v", res.Models)
		}
	})

	t.Run("NativeHome settings.json itself restricts when enforceAvailableModels is true", func(t *testing.T) {
		strictHome := t.TempDir()
		if err := os.WriteFile(filepath.Join(strictHome, "settings.json"), []byte(`{
			"availableModels": [{"id": "home/only-a", "label": "Home Only A"}],
			"enforceAvailableModels": true
		}`), 0600); err != nil {
			t.Fatal(err)
		}
		res := DiscoverLocalModelsDetailed(ModelDiscoveryOptions{
			Engine:        "claude",
			NativeHome:    strictHome,
			ProfileModels: []string{"claude-profile-leak"},
			Tiers:         tiers,
		})
		if !res.Restricted || len(res.Models) != 1 || res.Models[0].ID != "home/only-a" || res.Models[0].Label != "Home Only A" {
			t.Fatalf("NativeHome strict enforcement mismatch: %+v", res)
		}
	})

	t.Run("enforceAvailableModels and replaceBuiltInOptions empty vs non-empty semantics", func(t *testing.T) {
		// 1. enforceAvailableModels=true with empty availableModels and replaceBuiltInOptions=false does not hijack picker options.
		emptyAvail := filepath.Join(t.TempDir(), "empty-avail.json")
		if err := os.WriteFile(emptyAvail, []byte(`{
			"availableModels": [],
			"enforceAvailableModels": true,
			"modelPicker": {
				"options": [{"model": "picker/only", "label": "Picker Only"}],
				"replaceBuiltInOptions": false
			}
		}`), 0600); err != nil {
			t.Fatal(err)
		}
		res := DiscoverLocalModelsDetailed(ModelDiscoveryOptions{
			Engine:                "claude",
			NativeHome:            claudeHome,
			HomeDir:               userHome,
			OverrideSettingsPaths: []string{emptyAvail},
			Tiers:                 tiers,
		})
		if res.Restricted {
			t.Fatalf("empty availableModels with replaceBuiltInOptions=false must not restrict: %+v", res)
		}

		// 2. replaceBuiltInOptions=true with empty picker options and enforceAvailableModels=false does not enforce availableModels.
		emptyPicker := filepath.Join(t.TempDir(), "empty-picker.json")
		if err := os.WriteFile(emptyPicker, []byte(`{
			"availableModels": ["avail/only"],
			"enforceAvailableModels": false,
			"modelPicker": {
				"options": [],
				"replaceBuiltInOptions": true
			}
		}`), 0600); err != nil {
			t.Fatal(err)
		}
		res = DiscoverLocalModelsDetailed(ModelDiscoveryOptions{
			Engine:                "claude",
			NativeHome:            claudeHome,
			HomeDir:               userHome,
			OverrideSettingsPaths: []string{emptyPicker},
			Tiers:                 tiers,
		})
		if res.Restricted {
			t.Fatalf("empty picker options with enforceAvailableModels=false must not restrict: %+v", res)
		}

		// 3. Both true: availableModels enforces allowlist over modelPicker.options.
		bothStrict := filepath.Join(t.TempDir(), "both-strict.json")
		if err := os.WriteFile(bothStrict, []byte(`{
			"availableModels": ["allowed/a"],
			"enforceAvailableModels": true,
			"modelPicker": {
				"options": [
					{"model": "allowed/a", "label": "Allowed A"},
					{"model": "disallowed/b", "label": "Disallowed B"}
				],
				"replaceBuiltInOptions": true
			}
		}`), 0600); err != nil {
			t.Fatal(err)
		}
		res = DiscoverLocalModelsDetailed(ModelDiscoveryOptions{
			Engine:                "claude",
			NativeHome:            claudeHome,
			HomeDir:               userHome,
			OverrideSettingsPaths: []string{bothStrict},
			Tiers:                 tiers,
		})
		if !res.Restricted || len(res.Models) != 1 || res.Models[0].ID != "allowed/a" || res.Models[0].Label != "Allowed A" {
			t.Fatalf("enforceAvailableModels must filter disallowed picker options: %+v", res)
		}

		// 4. Both true with empty availableModels and non-empty picker options restricts to picker options.
		pickerOnly := filepath.Join(t.TempDir(), "picker-only.json")
		if err := os.WriteFile(pickerOnly, []byte(`{
			"availableModels": [],
			"enforceAvailableModels": true,
			"modelPicker": {
				"options": [{"model": "picker/a", "label": "Picker A"}],
				"replaceBuiltInOptions": true
			}
		}`), 0600); err != nil {
			t.Fatal(err)
		}
		res = DiscoverLocalModelsDetailed(ModelDiscoveryOptions{
			Engine:                "claude",
			NativeHome:            claudeHome,
			HomeDir:               userHome,
			OverrideSettingsPaths: []string{pickerOnly},
			Tiers:                 tiers,
		})
		if !res.Restricted || len(res.Models) != 1 || res.Models[0].ID != "picker/a" || res.Models[0].Label != "Picker A" {
			t.Fatalf("replaceBuiltInOptions with empty availableModels should restrict to picker options: %+v", res)
		}
	})

	t.Run("cross-layer settings merging honors highest priority per field", func(t *testing.T) {
		homeStrict := t.TempDir()
		if err := os.WriteFile(filepath.Join(homeStrict, "settings.json"), []byte(`{
			"availableModels": ["home/a", "home/b"],
			"enforceAvailableModels": true
		}`), 0600); err != nil {
			t.Fatal(err)
		}

		// Higher layer overrides availableModels without repeating enforceAvailableModels.
		overrideAvail := filepath.Join(t.TempDir(), "override-avail.json")
		if err := os.WriteFile(overrideAvail, []byte(`{"availableModels": ["override/a"]}`), 0600); err != nil {
			t.Fatal(err)
		}
		res := DiscoverLocalModelsDetailed(ModelDiscoveryOptions{
			Engine:                "claude",
			NativeHome:            homeStrict,
			OverrideSettingsPaths: []string{overrideAvail},
			Tiers:                 tiers,
		})
		if !res.Restricted || len(res.Models) != 1 || res.Models[0].ID != "override/a" {
			t.Fatalf("higher layer availableModels must override lower layer: %+v", res)
		}

		// Higher layer explicitly clears availableModels: [] so lower layer's home/a must not restrict.
		clearAvail := filepath.Join(t.TempDir(), "clear-avail.json")
		if err := os.WriteFile(clearAvail, []byte(`{"availableModels": []}`), 0600); err != nil {
			t.Fatal(err)
		}
		res = DiscoverLocalModelsDetailed(ModelDiscoveryOptions{
			Engine:                "claude",
			NativeHome:            homeStrict,
			OverrideSettingsPaths: []string{clearAvail},
			Tiers:                 tiers,
		})
		if res.Restricted {
			t.Fatalf("explicit empty availableModels override must clear lower restriction: %+v", res)
		}

		// Higher layer enables enforceAvailableModels without repeating lower layer's availableModels.
		homeUnenforced := t.TempDir()
		if err := os.WriteFile(filepath.Join(homeUnenforced, "settings.json"), []byte(`{
			"availableModels": ["home/a", "home/b"]
		}`), 0600); err != nil {
			t.Fatal(err)
		}
		enforceOnly := filepath.Join(t.TempDir(), "enforce-only.json")
		if err := os.WriteFile(enforceOnly, []byte(`{"enforceAvailableModels": true}`), 0600); err != nil {
			t.Fatal(err)
		}
		res = DiscoverLocalModelsDetailed(ModelDiscoveryOptions{
			Engine:                "claude",
			NativeHome:            homeUnenforced,
			OverrideSettingsPaths: []string{enforceOnly},
			Tiers:                 tiers,
		})
		if !res.Restricted || len(res.Models) != 2 || res.Models[0].ID != "home/a" || res.Models[1].ID != "home/b" {
			t.Fatalf("split enforceAvailableModels + availableModels across layers failed: %+v", res)
		}
	})

	t.Run("live override suppresses stale wrapper template and wrapper edge cases", func(t *testing.T) {
		liveUnrestricted := filepath.Join(t.TempDir(), "live-unrestricted.json")
		if err := os.WriteFile(liveUnrestricted, []byte(`{"model": "custom/live"}`), 0600); err != nil {
			t.Fatal(err)
		}
		tplWrap := filepath.Join(t.TempDir(), "tpl-wrap")
		if err := os.WriteFile(tplWrap, []byte(`#!/bin/sh
TEMPLATE="$HOME/.claude/bin/custom-template.json"
RUNTIME="/tmp/nonexistent-argo-r31-runtime.json"
cp "$TEMPLATE" "$RUNTIME"
exec claude --settings "$RUNTIME" "$@"
`), 0700); err != nil {
			t.Fatal(err)
		}
		// When live --settings file IS readable, wrapper's template must not leak enforceAvailableModels underneath it.
		res := DiscoverLocalModelsDetailed(ModelDiscoveryOptions{
			Engine:                "claude",
			NativeHome:            claudeHome,
			HomeDir:               userHome,
			CWD:                   cwd,
			ExecutablePath:        tplWrap,
			OverrideSettingsPaths: []string{liveUnrestricted},
			Tiers:                 tiers,
		})
		if res.Restricted {
			t.Fatalf("readable live --settings must not inherit stale wrapper template restriction: %+v", res)
		}
		// When live --settings file does NOT exist, wrapper falls back to $TEMPLATE cleanly (without treating RUNTIME as a template).
		resFallback := DiscoverLocalModelsDetailed(ModelDiscoveryOptions{
			Engine:         "claude",
			NativeHome:     claudeHome,
			HomeDir:        userHome,
			CWD:            cwd,
			ExecutablePath: tplWrap,
			Tiers:          tiers,
		})
		assertStrictlyTwo(t, resFallback)

		// Variable command resolving to echo is ignored; wrapper last --settings flag wins.
		firstSettings := filepath.Join(t.TempDir(), "first.json")
		secondSettings := filepath.Join(t.TempDir(), "second.json")
		if err := os.WriteFile(firstSettings, []byte(`{"availableModels":["first/only"],"enforceAvailableModels":true}`), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(secondSettings, []byte(`{"availableModels":["second/only"],"enforceAvailableModels":true}`), 0600); err != nil {
			t.Fatal(err)
		}
		multiWrap := filepath.Join(t.TempDir(), "multi-wrap")
		if err := os.WriteFile(multiWrap, []byte("#!/bin/sh\nCMD=echo\n\"$CMD\" --settings \""+firstSettings+"\"\nexec claude --settings \""+firstSettings+"\" --settings \""+secondSettings+"\" \"$@\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		resMulti := DiscoverLocalModelsDetailed(ModelDiscoveryOptions{
			Engine:         "claude",
			NativeHome:     claudeHome,
			HomeDir:        userHome,
			ExecutablePath: multiWrap,
			Tiers:          tiers,
		})
		if !resMulti.Restricted || len(resMulti.Models) != 1 || resMulti.Models[0].ID != "second/only" {
			t.Fatalf("wrapper last --settings flag must win: %+v", resMulti)
		}

		// Expanded echo variable alone must not restrict.
		varEchoWrap := filepath.Join(t.TempDir(), "var-echo-wrap")
		if err := os.WriteFile(varEchoWrap, []byte("#!/bin/sh\nCMD=echo\n\"$CMD\" --settings \""+firstSettings+"\"\nexec claude \"$@\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		resVarEcho := DiscoverLocalModelsDetailed(ModelDiscoveryOptions{
			Engine:         "claude",
			NativeHome:     claudeHome,
			HomeDir:        userHome,
			ExecutablePath: varEchoWrap,
			Tiers:          tiers,
		})
		if resVarEcho.Restricted {
			t.Fatalf("variable-expanded echo --settings must not restrict: %+v", resVarEcho)
		}

		// Embedded path forms in labels and file:// model IDs are rejected while valid labels survive.
		for _, bad := range []string{
			"Model (file=/Users/alice/.claude/settings.json)",
			"Model path:/home/bob/secret.json",
			"Model cfg=~/secret.json",
			"Model C:/Users/alice/config.json",
		} {
			if got := cleanModelLabel(bad); got != "" {
				t.Fatalf("cleanModelLabel(%q) = %q, want empty", bad, got)
			}
		}
		for _, good := range []string{"Claude Opus (1M / fast)", "Model A/B", "Ratio 2:1"} {
			if got := cleanModelLabel(good); got != good {
				t.Fatalf("cleanModelLabel(%q) = %q, want %q", good, got, good)
			}
		}
		if _, ok := validDiscoveredModel("file:///etc/passwd"); ok {
			t.Fatal("validDiscoveredModel accepted file:// URL")
		}
	})
}
