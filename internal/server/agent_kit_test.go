package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

// GET /api/agents/{run}?kit=1 (FT68-02, FT77-01): the launch's tools and
// permission source, and each rule file the session read, marked when the
// disk changed after the read. Without ?kit=1 the view is unchanged.
func TestAgentKitView(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	read := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	project, user, memory := filepath.Join(a, "CLAUDE.md"), filepath.Join(e.home, ".claude", "CLAUDE.md"), filepath.Join(e.home, "mem", "MEMORY.md")
	for _, f := range []struct {
		path string
		mod  time.Time
	}{{project, read.Add(time.Minute)}, {user, read.Add(-time.Minute)}, {memory, read.Add(time.Minute)}} {
		write(t, f.path, "x")
		if err := os.Chtimes(f.path, f.mod, f.mod); err != nil {
			t.Fatal(err)
		}
	}
	gone := filepath.Join(a, "sub", "CLAUDE.md")
	files := []map[string]any{{"path": user, "type": "User", "content": "全局规则"}, {"path": project, "type": "Project", "content": "rules"},
		{"path": memory, "type": "AutoMem", "content": "m"}, {"path": gone, "type": "Project", "content": "z"}}
	rec, _ := json.Marshal(map[string]any{"type": "attachment", "timestamp": read, "attachment": map[string]any{"type": "instructions", "files": files}})
	write(t, filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(a), m.RootSessionID+".jsonl"), string(rec)+"\n")
	if err := store.NoteToolConnected(m.ID, m.LaunchID, "argo_browser", read); err != nil {
		t.Fatal(err)
	}
	var v struct {
		Kit *kitView `json:"kit"`
	}
	deadline := time.Now().Add(10 * time.Second)
	for (v.Kit == nil || len(v.Kit.Rules) < 4) && time.Now().Before(deadline) {
		e.api(http.MethodGet, "/api/agents/"+m.ID+"?kit=1", nil, &v)
		time.Sleep(20 * time.Millisecond)
	}
	k := v.Kit
	if k == nil || k.Error != "" || k.Permission == nil || k.Permission.Source != model.PermissionArgo {
		t.Fatalf("kit %+v", k)
	}
	if len(k.Tools) != 3 || k.Tools[0].Name != "argo_browser" || k.Tools[0].State != "connected" || k.Tools[1].State != "registered" || k.Tools[2].Name != "argo_ui" {
		t.Fatalf("tools %+v", k.Tools)
	}
	want := map[string][2]bool{user: {false, false}, project: {true, false}, memory: {false, false}, gone: {false, true}} // changed, missing
	if len(k.Rules) != 4 {
		t.Fatalf("rules %+v", k.Rules)
	}
	for _, r := range k.Rules {
		if w := want[r.Path]; r.Changed != w[0] || r.Missing != w[1] || !r.Read.Equal(read) {
			t.Fatalf("rule %+v, want changed=%v missing=%v", r, w[0], w[1])
		}
	}
	if k.Rules[0].Bytes != len("全局规则") {
		t.Fatalf("bytes %d", k.Rules[0].Bytes)
	}
	w := e.do(http.MethodGet, "/api/agents/"+m.ID, nil, bearer)
	if strings.Contains(w.Body.String(), `"kit"`) {
		t.Fatal("the plain team view carries the kit")
	}
}

// Codex: the files of its AGENTS.md block are found again by its lookup and
// checked the same way; a kit record of an earlier launch says nothing, and a
// tool switched on after the launch is said to reach new Agents only.
func TestBuildKitCodexAndLaunchRecords(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	home, repo := t.TempDir(), t.TempDir()
	read := time.Now().Add(-time.Hour).UTC()
	write(t, filepath.Join(home, "AGENTS.md"), "global")
	write(t, filepath.Join(repo, "AGENTS.md"), "project rules")
	if err := os.Chtimes(filepath.Join(home, "AGENTS.md"), read.Add(-time.Minute), read.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	m := model.Manifest{ID: "codex-kit", LaunchID: "L2", NativeHome: home, Profile: model.Profile{Engine: "codex"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteKit(m.ID, model.Kit{LaunchID: "L1", Tools: []model.KitTool{{Name: "argo_browser", Registered: true}}}); err != nil {
		t.Fatal(err)
	}
	v := buildKit(m, nil, &model.CodexRules{Dir: repo, Bytes: 99, Read: read})
	if v.Tools != nil || v.Permission != nil || v.Error != "" {
		t.Fatalf("earlier launch's record shown: %+v", v)
	}
	if len(v.Rules) != 2 || v.Rules[0].Kind != "User" || v.Rules[0].Changed || v.Rules[0].Bytes != len("global") ||
		v.Rules[1].Kind != "Project" || !v.Rules[1].Changed || v.Rules[1].Bytes != 0 {
		t.Fatalf("codex rules %+v", v.Rules)
	}
	// Phone and browser default on now; this launch had the phone off.
	if err := store.WriteKit(m.ID, model.Kit{LaunchID: "L2", Tools: []model.KitTool{{Name: "argo_browser", Registered: true}, {Name: "argo_phone"}}}); err != nil {
		t.Fatal(err)
	}
	v = buildKit(m, nil, nil)
	if len(v.Tools) != 2 || v.Tools[0].State != "registered" || v.Tools[1].State != "off" || !v.Tools[1].SettingOn || v.Tools[0].SettingOn {
		t.Fatalf("tools %+v", v.Tools)
	}
}

// BG140-01: a rule file outside the workspace (user CLAUDE.md, memory index,
// Codex home) is shown read-only by GET /api/agents/{run}/rules/file. Only a
// path in the run's own rule list is served, only a regular file, at most
// 1 MiB.
func TestAgentRuleFilePreview(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	user, big, dir := filepath.Join(e.home, ".claude", "CLAUDE.md"), filepath.Join(e.home, "mem", "MEMORY.md"), filepath.Join(e.home, "rules-dir")
	write(t, user, "# 全局规则\n")
	write(t, big, strings.Repeat("规", 400_000)) // 1.2 MB of three-byte runes
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	files := []map[string]any{{"path": user, "type": "User", "content": "x"}, {"path": big, "type": "AutoMem", "content": "x"}, {"path": dir, "type": "Project", "content": "x"}}
	rec, _ := json.Marshal(map[string]any{"type": "attachment", "timestamp": time.Now().UTC(), "attachment": map[string]any{"type": "instructions", "files": files}})
	write(t, filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(a), m.RootSessionID+".jsonl"), string(rec)+"\n")
	get := func(path string) (int, ruleFileView) {
		w := e.do(http.MethodGet, "/api/agents/"+m.ID+"/rules/file?path="+url.QueryEscape(path), nil, bearer)
		var v ruleFileView
		json.Unmarshal(w.Body.Bytes(), &v)
		return w.Code, v
	}
	var code int
	var v ruleFileView
	deadline := time.Now().Add(10 * time.Second)
	for code, v = get(user); code != http.StatusOK && time.Now().Before(deadline); code, v = get(user) {
		time.Sleep(20 * time.Millisecond)
	}
	if code != http.StatusOK || v.Text != "# 全局规则\n" || v.Truncated {
		t.Fatalf("user rule: %d %+v", code, v)
	}
	if code, v = get(big); code != http.StatusOK || !v.Truncated || len(v.Text) > ruleFileMax || !utf8.ValidString(v.Text) || v.Size != 1_200_000 {
		t.Fatalf("big rule: %d truncated=%v len=%d size=%d", code, v.Truncated, len(v.Text), v.Size)
	}
	other := filepath.Join(e.home, "secret.txt")
	write(t, other, "not a rule")
	for _, p := range []string{other, dir, user + "/../.claude/CLAUDE.md"} {
		if code, _ := get(p); code != http.StatusForbidden {
			t.Fatalf("%s: %d, want 403", p, code)
		}
	}
}

// FT77-03: GET /api/agents/codex-rules?ws=&dir= for the ＋ menu: the
// CLAUDE.md files a Codex started in that workspace root would not read.
// Only a root of that workspace is answered.
func TestCodexRulesEndpoint(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	ws := e.workspace(a, b)
	write(t, filepath.Join(a, "CLAUDE.md"), "规则")
	write(t, filepath.Join(b, "CLAUDE.md"), "规则")
	write(t, filepath.Join(b, "AGENTS.md"), "codex 规则")
	get := func(dir string) (int, []string) {
		w := e.do(http.MethodGet, "/api/agents/codex-rules?ws="+url.QueryEscape(ws)+"&dir="+url.QueryEscape(dir), nil, bearer)
		var v struct {
			Files []string `json:"files"`
		}
		json.Unmarshal(w.Body.Bytes(), &v)
		return w.Code, v.Files
	}
	if code, files := get(a); code != http.StatusOK || len(files) != 1 || files[0] != filepath.Join(a, "CLAUDE.md") {
		t.Fatalf("claude-only root: %d %v", code, files)
	}
	if code, files := get(b); code != http.StatusOK || len(files) != 0 {
		t.Fatalf("root with AGENTS.md: %d %v", code, files)
	}
	if code, _ := get(filepath.Dir(a)); code != http.StatusForbidden {
		t.Fatalf("not a root of the workspace: %d", code)
	}
}
