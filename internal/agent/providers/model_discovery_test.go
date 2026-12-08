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
