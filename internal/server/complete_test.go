package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

// FT121-01: an Agent at a workspace root that is no git repository but holds
// repos/<repo>/main completes the root's own files and every main checkout's
// git files — not the worktrees, which repeat them. A typed directory is
// listed on its own; a list the cap cut says so in its last entry.
func TestCompleteAtAWorkspaceRoot(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := t.TempDir()
	write(t, filepath.Join(root, "MEMORY.md"), "x")
	write(t, filepath.Join(root, "memory", "daily.md"), "x")
	for _, repo := range []string{"alpha", "beta"} {
		main := filepath.Join(root, "repos", repo, "main")
		write(t, filepath.Join(main, repo+".go"), "x")
		write(t, filepath.Join(main, "web", "js", repo+"-terminals.js"), "x")
		write(t, filepath.Join(main, "build", "out.bin"), "x")
		write(t, filepath.Join(main, ".gitignore"), "build/\n")
		git(t, main, "init", "-q")
		git(t, main, "add", ".")
		git(t, main, "commit", "-qm", "init")
	}
	git(t, filepath.Join(root, "repos", "alpha", "main"), "worktree", "add", "-q", filepath.Join(root, "repos", "alpha", "worktrees", "w1"))
	ws := e.workspace(root)
	paths := func(q string) []string {
		t.Helper()
		var got []completion
		e.api(http.MethodGet, "/api/complete?ws="+ws+"&cwd="+url.QueryEscape(root)+"&q="+url.QueryEscape(q)+"&limit=200", nil, &got)
		var out []string
		for _, c := range got {
			if c.Note != "" {
				out = append(out, "note:"+c.Note)
				continue
			}
			out = append(out, c.Path)
		}
		return out
	}
	for _, tc := range []struct {
		q    string
		want []string
	}{
		{"terminals", []string{"repos/beta/main/web/js/beta-terminals.js", "repos/alpha/main/web/js/alpha-terminals.js"}},
		{"alpha.go", []string{"repos/alpha/main/alpha.go", "repos/alpha/main/.gitignore"}}, // not worktrees/w1
		{"daily", []string{"memory/daily.md"}},
		{"out.bin", nil}, // ignored in its checkout
		{"repos/", []string{"repos/beta", "repos/alpha"}},
		{"repos/beta/main/web/", []string{"repos/beta/main/web/js", "repos/beta/main/web/js/beta-terminals.js"}},
	} {
		if got := paths(tc.q); !slices.Equal(got, tc.want) {
			t.Errorf("q %q: %q, want %q", tc.q, got, tc.want)
		}
	}
	// The cap split over the root and two checkouts: one file each.
	old := completeMaxFiles
	t.Cleanup(func() { completeMaxFiles = old })
	completeMaxFiles = 3
	got := paths("")
	if len(got) == 0 || got[len(got)-1] != "note:"+completePartial {
		t.Fatalf("a cut list: %q", got)
	}
	if n := len(slices.DeleteFunc(slices.Clone(got), func(p string) bool { return filepath.Ext(p) == "" })); n != 3 {
		t.Fatalf("files in a list cut at 3: %d %q", n, got)
	}
}

// FT118-01: the page completes slash commands from loomd's table, the one
// queue delivery uses (FT118-02).
func TestSlashCommandsEndpoint(t *testing.T) {
	e := newEnv(t)
	var got map[string][]providers.SlashCommand
	e.api(http.MethodGet, "/api/slash-commands", nil, &got)
	if len(got["claude"]) == 0 || len(got["codex"]) == 0 || !slices.EqualFunc(got["codex"], providers.SlashCommands("codex"), func(a, b providers.SlashCommand) bool { return a.Name == b.Name }) {
		t.Fatalf("slash commands: %+v", got)
	}
	if w := e.do(http.MethodGet, "/api/slash-commands", nil); w.Code != http.StatusUnauthorized && w.Code != http.StatusForbidden {
		t.Fatalf("without the token: %d", w.Code)
	}
}

// FT121-02: "@/…" and "@~/…" list that one directory (names only, no
// recursion), absolute paths to insert; dot files only when the typed name
// starts with a dot; a directory that cannot be read says why.
func TestCompleteAbsolutePaths(t *testing.T) {
	if isolate(t) {
		return
	}
	root, dir := t.TempDir(), t.TempDir() // before newEnv: removed after the server
	e := newEnv(t)
	ws := e.workspace(root)
	for _, f := range []string{"report.md", ".hidden", "a*b?[c].txt", "sub/x"} {
		write(t, filepath.Join(dir, f), "x")
	}
	if err := os.Symlink(filepath.Join(dir, "sub"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(dir, "locked")
	write(t, filepath.Join(locked, "secret"), "x")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0700) })
	home, _ := os.UserHomeDir()
	write(t, filepath.Join(home, ".claude", "memory.md"), "x")
	cwd := root
	list := func(q string) []string {
		t.Helper()
		var got []completion
		e.api(http.MethodGet, "/api/complete?ws="+ws+"&cwd="+url.QueryEscape(cwd)+"&q="+url.QueryEscape(q)+"&limit=200", nil, &got)
		var out []string
		for _, c := range got {
			switch {
			case c.Note != "":
				out = append(out, "note:"+c.Note)
			case c.Dir:
				out = append(out, c.Path+"/")
			default:
				out = append(out, c.Path)
			}
		}
		slices.Sort(out)
		return out
	}
	for _, tc := range []struct {
		q    string
		want []string
	}{
		{dir + "/", []string{dir + "/a*b?[c].txt", dir + "/link/", dir + "/locked/", dir + "/report.md", dir + "/sub/"}},
		{dir + "/rep", []string{dir + "/report.md"}},
		{dir + "/a*", []string{dir + "/a*b?[c].txt"}}, // the name, not a pattern
		{dir + "/.h", []string{dir + "/.hidden"}},     // a dot typed: dot files too
		{"~/.cl", []string{filepath.Join(home, ".claude") + "/"}},
		{"~/.claude/me", []string{filepath.Join(home, ".claude", "memory.md")}},
		{dir + "/nope/", []string{"note:目录不存在：" + dir + "/nope/"}},
		{locked + "/", []string{"note:没有权限读取：" + locked + "/"}},
	} {
		if got := list("@" + tc.q); !slices.Equal(got, tc.want) {
			t.Errorf("%q: %q, want %q", tc.q, got, tc.want)
		}
	}
}

// FT177-01: @ sessions are the workspace's newest 20 history sessions plus up
// to 20 worker ones (folded on the page), not the asking run's own; a picked
// one becomes a reference naming its record and its first 20 changed files,
// never the conversation. A session outside the workspace is refused, and a
// record unreadable after the list was shown says so in the block.
func TestCompleteSessions(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "ws")
	ws := e.workspace(root)
	session := func(n int, cwd, entry, prompt string, extra ...string) (string, string) {
		id := fmt.Sprintf("5f0c6a7e-1770-4000-8000-%012d", n)
		stamp := time.Date(2026, 11, 6, 9, n, 0, 0, time.UTC)
		at := stamp.Format(time.RFC3339)
		lines := []string{`{"type":"user","entrypoint":"` + entry + `","sessionId":"` + id + `","cwd":"` + cwd + `","timestamp":"` + at + `","message":{"role":"user","content":"` + prompt + `"}}`}
		path := filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(cwd), id+".jsonl")
		write(t, path, strings.Join(append(lines, extra...), "\n")+"\n")
		// Index ordering also considers the transcript's modification time.
		// Keep it consistent with this fixture's explicit session timestamps.
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		return id, path
	}
	var edits []string
	for i := range 22 {
		file := fmt.Sprintf("/repo/f%02d.go", i)
		if i == 21 {
			file = "/repo/a*b?[c] 新.go" // the latest
		}
		edits = append(edits, fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"e%d","name":"Edit","input":{"file_path":%q,"old_string":"a","new_string":"b"}}]}}`, i, file),
			fmt.Sprintf(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"e%d","is_error":false,"content":"ok"}]}}`, i))
	}
	edited, editedPath := session(30, root, "cli", "定好分支和 PPE 参数", edits...)
	for i := range 22 {
		session(i, root, "cli", fmt.Sprintf("旧会话 %d", i))
	}
	worker, _ := session(40, filepath.Join(root, "web"), "sdk-cli", "你在为 Argo 开发一个功能分支")
	outside, _ := session(41, filepath.Join(e.home, "elsewhere"), "cli", "别的工作区")
	own, _ := session(42, root, "cli", "我自己")
	if err := store.Create(model.Manifest{ID: "own-run", CWD: root, RootSessionID: own, Profile: model.Profile{Name: "claude", Engine: "claude"}}); err != nil {
		t.Fatal(err)
	}

	var list []sessionCompletion
	e.api(http.MethodGet, "/api/complete/sessions?ws="+ws+"&run=own-run", nil, &list)
	var mine, workers []string
	for _, c := range list {
		if c.Worker {
			workers = append(workers, c.ID)
		} else {
			mine = append(mine, c.ID)
		}
	}
	if len(mine) != 20 || mine[0] != edited || slices.Contains(mine, own) || slices.Contains(mine, outside) || !slices.Equal(workers, []string{worker}) {
		t.Fatalf("sessions: mine %d %q, workers %q", len(mine), mine, workers)
	}
	if c := list[slices.IndexFunc(list, func(c sessionCompletion) bool { return c.ID == edited })]; c.CLI != "Claude Code" || c.Engine != "claude" || c.Title == "" {
		t.Fatalf("row: %+v", c)
	}
	e.api(http.MethodGet, "/api/complete/sessions?ws="+ws+"&q="+url.QueryEscape("PPE"), nil, &list)
	if len(list) != 1 || list[0].ID != edited {
		t.Fatalf("q PPE: %+v", list)
	}

	ref := func(id string) (int, map[string]string) {
		w := e.do(http.MethodGet, "/api/complete/session-ref?ws="+ws+"&engine=claude&id="+id, nil, bearer)
		var got map[string]string
		json.Unmarshal(w.Body.Bytes(), &got)
		return w.Code, got
	}
	code, got := ref(edited)
	lines := strings.Split(got["text"], "\n")
	head := "参考会话：" + got["title"] + "（Claude Code · " + time.Date(2026, 11, 6, 9, 30, 0, 0, time.UTC).Local().Format("2006-01-02 15:04") + "）· 记录 " + editedPath + " · 只读，以工作区现状为准"
	if code != http.StatusOK || lines[0] != head || lines[1] != "改过的文件：" || lines[2] != "- /repo/a*b?[c] 新.go" || len(lines) != 23 || lines[22] != "- …另有 2 个" {
		t.Fatalf("reference %d:\n%s", code, got["text"])
	}
	if code, _ := ref(outside); code != http.StatusNotFound {
		t.Fatalf("a session of no workspace: %d", code)
	}
	// Unreadable after the list was shown: the block says so instead of 无.
	if err := os.Chmod(editedPath, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(editedPath, 0600) })
	if code, got := ref(edited); code != http.StatusOK || !strings.Contains(got["text"], "改过的文件：记录读不出") {
		t.Fatalf("an unreadable record: %d %q", code, got["text"])
	}
}

// A session reference names its CLI by profile, else by the engine's page
// label (cliLabel); an unknown engine stays as it is.
func TestSessionCLIFallsBackToTheEngineLabel(t *testing.T) {
	for _, c := range []struct{ profile, engine, want string }{
		{"Fake CC", "claude", "Fake CC"},
		{"", "codex", "Codex"},
		{"", "other", "other"},
	} {
		v := sessionView{Profile: c.profile}
		v.Engine = c.engine
		if got := sessionCLI(v); got != c.want {
			t.Fatalf("sessionCLI(%q, %q) = %q, want %q", c.profile, c.engine, got, c.want)
		}
	}
}
