package server

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/providers"
)

func TestModelTiersEndpoints(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	mine := []providers.ModelTier{{ID: "engineering", CLI: "Codex", Model: "gpt-6.1-sol", Rank: 2, Quota: "unlimited", Speed: "medium", Strengths: "coding", Weaknesses: "needs scope", Suitable: "implementation"}}
	var saved, preview, reset modelTiersView
	e.api(http.MethodPut, "/api/model-tiers", map[string]any{"tiers": mine}, &saved)
	if !saved.Custom || len(saved.Tiers) != 1 || saved.Tiers[0].Model != mine[0].Model {
		t.Fatalf("save: %+v", saved)
	}
	path, _ := providers.ModelTiersPath()
	before, _ := os.ReadFile(path)
	e.api(http.MethodGet, "/api/model-tiers?default=1", nil, &preview)
	if after, _ := os.ReadFile(path); preview.Custom || !bytes.Equal(after, before) {
		t.Fatal("default preview changed saved table")
	}
	bad := append(mine, mine[0])
	if w := e.do(http.MethodPut, "/api/model-tiers", map[string]any{"tiers": bad}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("duplicate IDs accepted: %d %s", w.Code, w.Body.String())
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(after, before) {
		t.Fatal("failed save overwrote current table")
	}
	e.api(http.MethodDelete, "/api/model-tiers", nil, &reset)
	kept, err := os.ReadFile(reset.Backup)
	if reset.Custom || err != nil || !bytes.Equal(kept, before) {
		t.Fatalf("reset backup: %+v %v", reset, err)
	}
	e.api(http.MethodPut, "/api/model-tiers", map[string]any{"tiers": mine}, &saved)
	var prompt providers.LeadPromptInfo
	e.api(http.MethodGet, "/api/agents/lead-prompt", nil, &prompt)
	if bytes.Contains([]byte(prompt.Text), []byte("{{model_tiers}}")) || !bytes.Contains([]byte(prompt.Text), []byte(`--tier 'engineering'`)) {
		t.Fatal("lead prompt did not expand saved model tiers")
	}
}

// A broken config.json must surface as a catalog error on the saved-table
// path; it must not look like every saved CLI was removed, and a failed save
// must not replace the table.
func TestModelTiersCatalogError(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	mine := []providers.ModelTier{{ID: "engineering", CLI: "Codex", Model: "gpt-6.1-sol", Rank: 2, Quota: "unknown", Speed: "medium"}}
	var saved modelTiersView
	e.api(http.MethodPut, "/api/model-tiers", map[string]any{"tiers": mine}, &saved)
	path, _ := providers.ModelTiersPath()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	config, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if w := e.do(http.MethodGet, "/api/model-tiers", nil, bearer); w.Code == http.StatusOK {
		t.Fatalf("broken config returned a table: %d %s", w.Code, w.Body.String())
	}
	if w := e.do(http.MethodGet, "/api/model-tiers?default=1", nil, bearer); w.Code == http.StatusOK {
		t.Fatalf("broken config returned default tiers: %d %s", w.Code, w.Body.String())
	}
	if w := e.do(http.MethodPut, "/api/model-tiers", map[string]any{"tiers": mine}, bearer); w.Code == http.StatusOK {
		t.Fatalf("broken config accepted a save: %d %s", w.Code, w.Body.String())
	}
	if w := e.do(http.MethodDelete, "/api/model-tiers", nil, bearer); w.Code == http.StatusOK {
		t.Fatalf("broken config accepted a reset: %d %s", w.Code, w.Body.String())
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("failed catalog read changed the table: %v %s", err, after)
	}
	var prompt providers.LeadPromptInfo
	e.api(http.MethodGet, "/api/agents/lead-prompt", nil, &prompt)
	if !strings.Contains(prompt.Text, "模型档位表读取失败") || strings.Contains(prompt.Text, "CLI 不可用") {
		t.Fatalf("lead prompt hid the catalog error: %s", prompt.Text)
	}
}

// A tier on a non-Claude/Codex engine is rejected by dispatch; the settings
// response and the lead prompt must both say so instead of listing it as
// available (or as a missing CLI).
func TestModelTiersEngineProblem(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	config, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		t.Fatal(err)
	}
	profiles := `{"profiles":[{"name":"Other","command":"fake-other","engine":"other","alias":true}]}`
	if err := os.WriteFile(config, []byte(profiles), 0600); err != nil {
		t.Fatal(err)
	}
	mine := []providers.ModelTier{{ID: "other", CLI: "Other", Rank: 0, Quota: "unknown", Speed: "unknown"}}
	var saved modelTiersView
	e.api(http.MethodPut, "/api/model-tiers", map[string]any{"tiers": mine}, &saved)
	if len(saved.Tiers) != 1 || saved.Tiers[0].Engine != "other" || !saved.Tiers[0].Available || saved.Tiers[0].Problem != "后台任务只支持 Claude 系与 Codex 系 profile" {
		t.Fatalf("settings response: %+v", saved)
	}
	var prompt providers.LeadPromptInfo
	e.api(http.MethodGet, "/api/agents/lead-prompt", nil, &prompt)
	if !strings.Contains(prompt.Text, "后台任务只支持 Claude 系与 Codex 系 profile") {
		t.Fatalf("lead prompt did not mark the unsupported engine: %s", prompt.Text)
	}
	if strings.Contains(prompt.Text, "CLI 不可用") || strings.Contains(prompt.Text, "CLI 配置不存在或已移除") {
		t.Fatalf("unsupported engine was confused with a missing CLI: %s", prompt.Text)
	}
}

// The settings response and the lead prompt keep a profile that exists but
// cannot run ("CLI 未安装") distinct from a CLI that is not configured at all.
func TestModelTiersMissingVsNotInstalled(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	config, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		t.Fatal(err)
	}
	profiles := `{"profiles":[{"name":"Missing","command":"missing-cli","engine":"claude"}]}`
	if err := os.WriteFile(config, []byte(profiles), 0600); err != nil {
		t.Fatal(err)
	}
	mine := []providers.ModelTier{
		{ID: "missing", CLI: "Missing", Rank: 0, Quota: "unknown", Speed: "unknown"},
		{ID: "absent", CLI: "Absent", Rank: 0, Quota: "unknown", Speed: "unknown"},
	}
	var saved modelTiersView
	e.api(http.MethodPut, "/api/model-tiers", map[string]any{"tiers": mine}, &saved)
	if len(saved.Tiers) != 2 || saved.Tiers[0].Problem != "CLI 未安装" || saved.Tiers[1].Problem != "CLI 配置不存在或已移除" {
		t.Fatalf("settings response: %+v", saved)
	}
	var prompt providers.LeadPromptInfo
	e.api(http.MethodGet, "/api/agents/lead-prompt", nil, &prompt)
	if !strings.Contains(prompt.Text, "CLI 未安装") || !strings.Contains(prompt.Text, "CLI 配置不存在或已移除") {
		t.Fatalf("lead prompt lost the missing/not-installed distinction: %s", prompt.Text)
	}
}
