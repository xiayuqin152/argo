package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/browser"
	"loom/internal/phone"
	"loom/internal/uimcp"
)

// FT68-02: every managed launch records which Argo tools it registered and
// where its permission level came from, for Claude and Codex alike.
func TestLaunchKitRecordsToolsAndPermissionSource(t *testing.T) {
	if isolate(t) {
		return
	}
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	l, err := browser.DefaultLayout()
	if err != nil {
		t.Fatal(err)
	}
	if err := l.SaveSettings(browser.Settings{AgentTools: true}); err != nil {
		t.Fatal(err)
	}
	pl, err := phone.DefaultLayout()
	if err != nil {
		t.Fatal(err)
	}
	if err := pl.SaveSettings(phone.Settings{AgentTools: false}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, engine string
		args         []string
		source, why  string
		level        string // a level picked in the ＋ menu (FT8-03)
	}{
		{"claude default", "claude", nil, model.PermissionArgo, "", ""},
		{"claude own mode", "claude", []string{"--model", "m", "--permission-mode", "default"}, model.PermissionProfileLow, "--permission-mode default", ""},
		{"claude inline settings", "claude", []string{"--settings", `{"permissions":{"defaultMode":"plan"},"env":{"TOKEN":"secret"}}`}, model.PermissionProfileLow, "--settings（内联 JSON）", ""},
		{"codex default", "codex", nil, model.PermissionArgo, "", ""},
		{"codex own bypass", "codex", []string{"--dangerously-bypass-approvals-and-sandbox"}, model.PermissionProfileFull, "--dangerously-bypass-approvals-and-sandbox", ""},
		{"codex sandbox config", "codex", []string{"-c", "sandbox_mode=read-only"}, model.PermissionProfileLow, "-c sandbox_mode=read-only", ""},
		{"codex sandbox flag", "codex", []string{"--sandbox", "read-only"}, model.PermissionProfileLow, "--sandbox read-only", ""},
		{"claude picked level", "claude", nil, model.PermissionPicked, "", AutonomyReadonly},
		{"codex picked level", "codex", nil, model.PermissionPicked, "", AutonomyWorkspace},
	} {
		t.Run(c.name, func(t *testing.T) {
			// A native CLI binary: a picked level checks for a wrapper's bypass.
			bin := filepath.Join(t.TempDir(), c.engine)
			if err := os.WriteFile(bin, []byte("\x7fELF"), 0o755); err != nil {
				t.Fatal(err)
			}
			m := model.Manifest{ID: store.NewID(), CWD: t.TempDir(), LaunchID: store.UUID(), RootSessionID: store.UUID(), Autonomy: c.level, Profile: model.Profile{Engine: c.engine, Command: c.engine, Path: bin, Args: c.args}}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			if _, err := LaunchArgs(m, "/opt/argo/argo"); err != nil {
				t.Fatal(err)
			}
			k, ok, err := store.ReadKit(m)
			if err != nil || !ok {
				t.Fatalf("kit: ok=%v err=%v", ok, err)
			}
			want := []model.KitTool{{Name: "argo_browser", Registered: true}, {Name: "argo_phone", Registered: false}, {Name: "argo_ui", Registered: true}}
			if !slices.Equal(k.Tools, want) {
				t.Fatalf("tools %+v, want %+v", k.Tools, want)
			}
			if k.Permission.Source != c.source || k.Permission.Args != c.why || k.Permission.Level != c.level {
				t.Fatalf("permission %+v, want %s %q %q", k.Permission, c.source, c.why, c.level)
			}
		})
	}
}

// FT77-01: the instruction files Claude Code put into the context, in either
// key order Claude Code writes, the last read of each path, without text.
func TestClaudeRulesKeepLastReadPerPath(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	odd := filepath.Join(dir, "a[1]*?", "CLAUDE.md") // glob characters are plain path text
	at := func(s int) string { return time.Date(2026, 11, 6, 1, 0, s, 0, time.UTC).Format(time.RFC3339Nano) }
	// Type first, and the attachment's own type first, as Claude Code writes
	// some records: the prefix filter decides on these two without decoding.
	q := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	typeFirst := `{"type":"attachment","attachment":{"type":"nested_memory","path":` + q(odd) + `,"content":{"path":` + q(odd) +
		`,"type":"Project","content":"规则","contentDiffersFromDisk":false},"displayPath":"a[1]*?/CLAUDE.md"},"timestamp":"` + at(3) + `"}`
	path := filepath.Join(dir, "s.jsonl")
	writeLines(t, path,
		object{"type": "user", "timestamp": at(1), "message": object{"role": "user", "content": "hi"}},
		object{"attachment": object{"type": "instructions", "files": []object{
			{"path": "/home/u/.claude/CLAUDE.md", "type": "User", "content": "全局"},
			{"path": "/w/CLAUDE.md", "type": "Project", "content": "old"},
		}}, "type": "attachment", "timestamp": at(2)},
		json.RawMessage(typeFirst),
		object{"attachment": object{"type": "instructions", "changed": true, "reason": "compaction", "files": []object{
			{"path": "/w/CLAUDE.md", "type": "Project", "content": "newer text"},
		}}, "type": "attachment", "timestamp": at(4)},
	)
	m := model.Manifest{ID: store.NewID(), CWD: dir, RootSessionID: "sid", Transcript: path, Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	got := Load(m).Rules
	want := []model.RuleFile{
		{Path: "/home/u/.claude/CLAUDE.md", Kind: "User", Bytes: len("全局"), Read: time.Date(2026, 11, 6, 1, 0, 2, 0, time.UTC)},
		{Path: "/w/CLAUDE.md", Kind: "Project", Bytes: len("newer text"), Read: time.Date(2026, 11, 6, 1, 0, 4, 0, time.UTC)},
		{Path: odd, Kind: "Project", Bytes: len("规则"), Read: time.Date(2026, 11, 6, 1, 0, 3, 0, time.UTC)},
	}
	if len(got) != len(want) {
		t.Fatalf("rules %+v", got)
	}
	for i := range want {
		if got[i].Path != want[i].Path || got[i].Kind != want[i].Kind || got[i].Bytes != want[i].Bytes || !got[i].Read.Equal(want[i].Read) {
			t.Fatalf("rule %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// BG140-02: a whole-file Read of a rule file (Claude's toolUseResult.file:
// startLine 1, numLines = totalLines) is a reread; a partial read, a failed
// Read and a Read of another file are not.
func TestClaudeRuleRereadByReadTool(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	at := func(s int) string { return time.Date(2026, 11, 6, 1, 0, s, 0, time.UTC).Format(time.RFC3339Nano) }
	rule := "/w/CLAUDE.md"
	read := func(id, path string, s, start, num, total int) []any {
		return []any{
			object{"type": "assistant", "timestamp": at(s), "message": object{"role": "assistant", "content": []object{{"type": "tool_use", "id": id, "name": "Read", "input": object{"file_path": path}}}}},
			object{"type": "user", "timestamp": at(s + 1), "message": object{"role": "user", "content": []object{{"type": "tool_result", "tool_use_id": id, "content": "1\tx"}}},
				"toolUseResult": object{"type": "text", "file": object{"filePath": path, "content": "新的规则内容", "numLines": num, "startLine": start, "totalLines": total}}},
		}
	}
	lines := []any{object{"attachment": object{"type": "instructions", "files": []object{{"path": rule, "type": "Project", "content": "old"}}}, "type": "attachment", "timestamp": at(2)}}
	lines = append(lines, read("r1", "/w/other.md", 10, 1, 3, 3)...)  // another file
	lines = append(lines, read("r2", rule, 20, 1, 3, 3)...)           // whole file: reread at 21
	lines = append(lines, read("r3", rule, 30, 2, 1, 3)...)           // partial: not a reread
	lines = append(lines, object{"type": "user", "timestamp": at(41), // failed Read: no toolUseResult.file
		"message": object{"role": "user", "content": []object{{"type": "tool_result", "tool_use_id": "r4", "is_error": true, "content": "File does not exist."}}}, "toolUseResult": "Error: File does not exist."})
	path := filepath.Join(dir, "s.jsonl")
	writeLines(t, path, lines...)
	m := model.Manifest{ID: store.NewID(), CWD: dir, RootSessionID: "sid", Transcript: path, Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	got := Load(m).Rules
	if len(got) != 1 || got[0].Path != rule || !got[0].Read.Equal(time.Date(2026, 11, 6, 1, 0, 21, 0, time.UTC)) || got[0].Bytes != len("新的规则内容") {
		t.Fatalf("rules %+v", got)
	}
}

// Codex: the AGENTS.md block of its first user message, kept for a fork too.
func TestCodexRulesFromTheAgentsMessage(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout.jsonl")
	body := "# AGENTS.md instructions for /w/sub\n\n<INSTRUCTIONS>\n全局规则\n\n--- project-doc ---\n\n项目规则\n</INSTRUCTIONS>"
	writeLines(t, path, codexMeta("root", "", ""),
		native("response_item", object{"type": "message", "role": "user", "content": []object{{"type": "input_text", "text": body}, {"type": "input_text", "text": "<environment_context/>"}}}, 1),
		native("response_item", object{"type": "message", "role": "user", "content": []object{{"type": "input_text", "text": "# AGENTS.md is mentioned, not a block"}}}, 2))
	m := model.Manifest{ID: store.NewID(), CWD: "/w/sub", RootSessionID: "root", Transcript: path, Profile: model.Profile{Engine: "codex"}, ForkSourceID: "src", Created: time.Date(2026, 1, 1, 0, 0, 5, 0, time.UTC)}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	r := Load(m).CodexRules
	if r == nil || r.Dir != "/w/sub" || r.Bytes != len("全局规则\n\n--- project-doc ---\n\n项目规则") || !r.Read.Equal(time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)) {
		t.Fatalf("codex rules %+v", r)
	}
}

// Codex's lookup: the home file, then root (nearest .git) down to the
// directory; an override wins, empty files are skipped, a symlinked
// directory is followed.
func TestCodexRuleFilesFollowCodexLookup(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	home, repo := filepath.Join(base, "codex"), filepath.Join(base, "outer", "repo")
	sub := filepath.Join(repo, "pkg", "[x]")
	write := func(p, s string) {
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(home, "AGENTS.md"), "g")
	write(filepath.Join(base, "outer", "AGENTS.md"), "above the root: not read")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(repo, "AGENTS.md"), "root")
	write(filepath.Join(repo, "AGENTS.override.md"), "override")
	write(filepath.Join(repo, "pkg", "AGENTS.md"), "")
	write(filepath.Join(sub, "AGENTS.md"), "leaf")
	link := filepath.Join(base, "link")
	if err := os.Symlink(sub, link); err != nil {
		t.Fatal(err)
	}
	want := []RuleCandidate{{filepath.Join(home, "AGENTS.md"), "User"}, {filepath.Join(repo, "AGENTS.override.md"), "Project"}, {filepath.Join(sub, "AGENTS.md"), "Project"}}
	got := CodexRuleFiles(home, sub)
	if len(got) != len(want) {
		t.Fatalf("files %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("file %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	// Through a symlink: the real directory's chain, root found above it.
	if got := CodexRuleFiles("", link); len(got) != 2 || got[0] != want[1] || got[1] != want[2] {
		t.Fatalf("via symlink %+v", got)
	}
}

// FT169-01: `loomd ui mcp` is registered per session like the browser and
// phone servers (Claude --mcp-config, Codex -c mcp_servers.argo_ui), with
// the same caller environment, and not at all with its switch off.
func TestLaunchArgsRegisterUITools(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	launch := func(engine string) string {
		m := model.Manifest{ID: store.NewID(), CWD: "/example", LaunchID: store.UUID(), RootSessionID: store.UUID(), Profile: model.Profile{Engine: engine, Command: engine}}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		args, err := LaunchArgs(m, "/opt/argo/argo")
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(args, "\n")
	}
	codex := `mcp_servers.argo_ui={command="/opt/argo/argo",args=["ui","mcp"],env_vars=["LOOM_RUN_ID","LOOM_TERMINAL_ID","XDG_STATE_HOME"],tool_timeout_sec=720}`
	if got := launch("codex"); !strings.Contains(got, "-c\n"+codex) {
		t.Fatalf("Codex argv lacks the ui server:\n%s", got)
	}
	if got := launch("claude"); !strings.Contains(got, `"argo_ui":{"args":["ui","mcp"],"command":"/opt/argo/argo","env":{"LOOM_RUN_ID":`) {
		t.Fatalf("Claude --mcp-config lacks the ui server:\n%s", got)
	}
	if err := uimcp.SaveAgentTools(false); err != nil {
		t.Fatal(err)
	}
	for _, engine := range []string{"claude", "codex"} {
		if got := launch(engine); strings.Contains(got, "argo_ui") {
			t.Fatalf("%s: ui server registered with the switch off", engine)
		}
	}
}

// FT77-03: a project whose rules are only in CLAUDE.md: Codex's own lookup
// (the same project chain as CodexRuleFiles) finds no AGENTS file there.
func TestClaudeOnlyRules(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	write := func(p, s string) {
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	repo := func(name string) string {
		r := filepath.Join(base, name)
		write(filepath.Join(r, ".git"), "gitdir: /elsewhere\n") // a worktree's .git is a file
		return r
	}
	only := repo("only[*]")
	write(filepath.Join(only, "CLAUDE.md"), "规则")
	write(filepath.Join(only, "sub", ".claude", "CLAUDE.md"), "子目录规则")
	write(filepath.Join(base, "CLAUDE.md"), "above the root: neither CLI's project rules here")
	both := repo("both")
	write(filepath.Join(both, "CLAUDE.md"), "规则")
	write(filepath.Join(both, "pkg", "AGENTS.md"), "codex 规则")
	override := repo("override")
	write(filepath.Join(override, "CLAUDE.md"), "规则")
	write(filepath.Join(override, "AGENTS.override.md"), "codex 规则")
	empty := repo("empty")
	write(filepath.Join(empty, "CLAUDE.md"), "")
	link := filepath.Join(base, "link")
	if err := os.Symlink(filepath.Join(only, "sub"), link); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		dir  string
		want []string
	}{
		{only, []string{filepath.Join(only, "CLAUDE.md")}},
		{link, []string{filepath.Join(only, "CLAUDE.md"), filepath.Join(only, "sub", ".claude", "CLAUDE.md")}},
		{filepath.Join(both, "pkg"), nil},
		{both, []string{filepath.Join(both, "CLAUDE.md")}}, // Codex started at the root does not read pkg/AGENTS.md
		{override, nil},
		{empty, nil},
	} {
		if got := ClaudeOnlyRules(c.dir); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.dir, got, c.want)
		}
	}
}

// task start's note for a Codex task: only Codex, only rules it misses, and
// not the files --with already attached.
func TestCodexRulesNote(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	for _, p := range []string{".git/HEAD", "CLAUDE.md"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, p)), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, p), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	rule := filepath.Join(repo, "CLAUDE.md")
	codex := TaskMeta{Engine: "codex", Workdir: repo}
	if got := CodexRulesNote(codex); got != "提示：这个仓库的规则只写在 CLAUDE.md，Codex 不会读；可以用 --with "+rule+" 附上" {
		t.Fatalf("note %q", got)
	}
	attached := codex
	attached.With = []TaskWithFile{{Path: rule}}
	for _, m := range []TaskMeta{{Engine: "claude", Workdir: repo}, attached} {
		if got := CodexRulesNote(m); got != "" {
			t.Fatalf("%+v: note %q", m, got)
		}
	}
}
