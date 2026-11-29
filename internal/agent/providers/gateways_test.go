package providers

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"loom/internal/agent/model"
)

// BG236-01: the gateway hosts come from what is configured — *_BASE_URL in
// the Agents' environments, Claude's settings.json env, Codex's base_url —
// once each, with or without a scheme; nothing else.
func TestGatewayHosts(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := t.TempDir()
	claude, codex := filepath.Join(dir, "claude"), filepath.Join(dir, "codex")
	os.MkdirAll(claude, 0700)
	os.MkdirAll(codex, 0700)
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	t.Setenv("CODEX_HOME", codex)
	process := []string{"ANTHROPIC_BASE_URL=https://gw.corp.test:8443/v1", "PATH=/bin", "OPENAI_BASE_URL=", "HTTPS_PROXY=http://p:1"}
	shell := []string{"anthropic_base_url=gw.corp.test", "OPENAI_BASE_URL=bare-gw.test:8080", "GOOGLE_GEMINI_BASE_URL=http://192.0.2.5:3000/api"}
	if got := GatewayHosts(nil, process, shell); !slices.Equal(got, []string{"gw.corp.test", "bare-gw.test", "192.0.2.5"}) {
		t.Fatalf("env only: %q", got)
	}
	os.WriteFile(filepath.Join(claude, "settings.json"), []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://claude-gw.test","ANTHROPIC_AUTH_TOKEN":"x","N":1}}`), 0600)
	os.WriteFile(filepath.Join(codex, "config.toml"), []byte("model = \"m\"\n[model_providers.corp]\nbase_url = \"https://codex-gw.test/v1\"\n# base_url = \"https://commented.test\"\n"), 0600)
	if got := GatewayHosts(nil); !slices.Equal(got, []string{"claude-gw.test", "codex-gw.test"}) {
		t.Fatalf("config files: %q", got)
	}
}

// BG294-01: each profile adds the gateways of what it really starts — a
// wrapper script's exports and NAME=value prefixes (through a symlink, with
// script variables) and the settings in its own NativeHome; nothing the
// script would have to run to know.
func TestGatewayHostsOfProfiles(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(dir, "none-claude"))
	t.Setenv("CODEX_HOME", filepath.Join(dir, "none-codex"))
	script := func(name, body string) string {
		p := filepath.Join(dir, "scripts", name)
		os.MkdirAll(filepath.Dir(p), 0700)
		os.WriteFile(p, []byte(body), 0700)
		return p
	}
	// mycc lives elsewhere and is reached through a symlink, as in ~/.local/bin.
	kiro := script("mycc", "#!/bin/bash\nexport ANTHROPIC_BASE_URL=https://kiro-gw.test/v1\nexec claude \"$@\"\n")
	link := filepath.Join(dir, "bin", "mycc")
	os.MkdirAll(filepath.Dir(link), 0700)
	os.Symlink(kiro, link)
	claudeHome := filepath.Join(dir, "dscc-home")
	os.MkdirAll(claudeHome, 0700)
	os.WriteFile(filepath.Join(claudeHome, "settings.json"), []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://home-gw.test"}}`), 0600)
	codexHome := filepath.Join(dir, "cx-home")
	os.MkdirAll(codexHome, 0700)
	os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte("[model_providers.c]\nbase_url = \"http://codex-home-gw.test:9000/v1\"\n"), 0600)
	for _, tc := range []struct {
		name string
		p    model.Profile
		want []string
	}{
		{"wrapper export via symlink", model.Profile{Engine: "claude", Command: "mycc", Path: link}, []string{"kiro-gw.test"}},
		{"env prefix", model.Profile{Engine: "claude", Command: "dscc", Path: script("dscc", "#!/bin/sh\nANTHROPIC_BASE_URL=http://dscc-gw.test:8080 exec claude \"$@\"\n")}, []string{"dscc-gw.test"}},
		{"script variable", model.Profile{Engine: "codex", Command: "cxw", Path: script("cxw", "#!/usr/bin/env bash\nGW=https://var-gw.test\nexport OPENAI_BASE_URL=\"$GW/v1\"\nexec codex \"$@\"\n")}, []string{"var-gw.test"}},
		{"command substitution", model.Profile{Engine: "claude", Command: "sub", Path: script("sub", "#!/bin/sh\nexport ANTHROPIC_BASE_URL=$(cat ~/.gw)\nexec claude \"$@\"\n")}, nil},
		{"node launcher", model.Profile{Engine: "claude", Command: "nd", Path: script("nd", "#!/usr/bin/env node\nANTHROPIC_BASE_URL='https://node-gw.test' // a JS global, not the environment\n")}, nil},
		{"claude NativeHome", model.Profile{Engine: "claude", Command: "dscc2", NativeHome: claudeHome}, []string{"home-gw.test"}},
		{"codex NativeHome", model.Profile{Engine: "codex", Command: "cx", NativeHome: codexHome}, []string{"codex-home-gw.test"}},
		{"alias", model.Profile{Engine: "claude", Command: "myalias", Alias: true}, nil},
	} {
		if got := GatewayHosts([]model.Profile{tc.p}); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
