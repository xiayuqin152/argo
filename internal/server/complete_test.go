package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/paths"
	"loom/internal/sessions"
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

func TestCompleteSessionRefWorkspaceSources(t *testing.T) {
	if isolate(t) {
		return
	}
	s, home := newVaultBodyCacheServer(t)
	home = paths.Canonical(home)
	realDir := func() string { return paths.Canonical(t.TempDir()) }
	alpha, beta, empty := realDir(), realDir(), realDir()
	alias := filepath.Join(realDir(), "alpha-link")
	if err := os.Symlink(alpha, alias); err != nil {
		t.Fatal(err)
	}
	workspaceID := func(name, root string) string {
		t.Helper()
		_, ws, err := s.WS.CreateProject(name, root)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(ws.Paths(), []string{root}) {
			t.Fatalf("workspace roots: got %v, want [%s]", ws.Paths(), root)
		}
		return ws.ID
	}
	wsAlpha, wsBeta, wsEmpty := workspaceID("Alpha", alias), workspaceID("Beta", beta), workspaceID("Empty", empty)

	const unique = "shared-id"
	const ambiguous = "multiple-id"
	otherAlphaHome, betaHome := realDir(), realDir()
	s.sessions.AddHome("claude", filepath.Join(otherAlphaHome, ".claude"))
	s.sessions.AddHome("claude", filepath.Join(betaHome, ".claude"))
	alphaPath := writeClaudeSession(t, home, alpha, unique, "alpha prompt", "alpha")
	betaPath := writeClaudeSession(t, betaHome, beta, unique, "beta prompt", "beta")
	alphaFirst := writeClaudeSession(t, home, alpha, ambiguous, "alpha first prompt", "alpha-first")
	alphaSecond := writeClaudeSession(t, otherAlphaHome, alpha, ambiguous, "alpha second prompt", "alpha-second")
	betaOther := writeClaudeSession(t, betaHome, beta, ambiguous, "beta other prompt", "beta-other")

	mux := http.NewServeMux()
	s.registerQueue(mux)
	get := func(target string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		return w
	}
	list := func(ws string, want map[string]string) map[string]string {
		t.Helper()
		w := get("/api/complete/sessions?ws=" + ws)
		var rows []sessionCompletion
		if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil || w.Code != http.StatusOK || len(rows) != len(want) {
			t.Fatalf("completion: status %d, body %s, decode %v", w.Code, w.Body, err)
		}
		sources := make(map[string]string, len(want))
		for _, row := range rows {
			if row.ID != want[row.Title] || row.Source == "" || sources[row.Title] != "" {
				t.Fatalf("unexpected completion row: %+v", row)
			}
			sources[row.Title] = row.Source
		}
		return sources
	}
	alphaSources := list(wsAlpha, map[string]string{"alpha": unique, "alpha-first": ambiguous, "alpha-second": ambiguous})
	betaSources := list(wsBeta, map[string]string{"beta": unique, "beta-other": ambiguous})
	ref := func(ws, id, source string) *httptest.ResponseRecorder {
		q := url.Values{"ws": {ws}, "engine": {"claude"}, "id": {id}}
		if source != "" {
			q.Set("source", source)
		}
		return get("/api/complete/session-ref?" + q.Encode())
	}
	for _, tc := range []struct {
		name, ws, id, source, title, path string
	}{
		{"alpha implicit through alias", wsAlpha, unique, "", "alpha", alphaPath},
		{"beta implicit", wsBeta, unique, "", "beta", betaPath},
		{"alpha explicit through alias", wsAlpha, ambiguous, alphaSources["alpha-second"], "alpha-second", alphaSecond},
		{"beta explicit", wsBeta, ambiguous, betaSources["beta-other"], "beta-other", betaOther},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := ref(tc.ws, tc.id, tc.source)
			var got struct{ Title, Text string }
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK || got.Title != tc.title || !strings.Contains(got.Text, "· 记录 "+tc.path+" ·") {
				t.Fatalf("reference: status %d, body %s, decode %v", w.Code, w.Body, err)
			}
		})
	}
	t.Run("ambiguity contains only allowed sources", func(t *testing.T) {
		w := ref(wsAlpha, ambiguous, "")
		var got struct {
			Code    string                  `json:"code"`
			Sources []sessions.SourceChoice `json:"sources"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusConflict || got.Code != "session_ambiguous" || len(got.Sources) != 2 {
			t.Fatalf("scoped ambiguity: status %d, body %s, decode %v", w.Code, w.Body, err)
		}
		want := map[string]struct{ path, home string }{
			alphaSources["alpha-first"]:  {alphaFirst, filepath.Join(home, ".claude")},
			alphaSources["alpha-second"]: {alphaSecond, filepath.Join(otherAlphaHome, ".claude")},
		}
		for _, c := range got.Sources {
			expected := want[c.Source]
			if c.ID != ambiguous || c.Engine != "claude" || c.Transcript != expected.path || c.Home != expected.home {
				t.Fatalf("unexpected ambiguity candidate: %+v", c)
			}
			delete(want, c.Source)
		}
		if strings.Contains(w.Body.String(), betaHome) || strings.Contains(w.Body.String(), betaSources["beta-other"]) {
			t.Fatalf("foreign source in ambiguity response: %s", w.Body)
		}
	})
	for _, tc := range []struct {
		name, ws, id, source, code string
		status                     int
	}{
		{"foreign explicit", wsAlpha, unique, betaSources["beta"], "", http.StatusNotFound},
		{"no candidates in workspace", wsEmpty, ambiguous, "", "", http.StatusNotFound},
		{"stale explicit", wsAlpha, unique, "stale-source", "session_source_changed", http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := ref(tc.ws, tc.id, tc.source)
			var got struct{ Code string }
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != tc.status || tc.code != "" && got.Code != tc.code || strings.Contains(w.Body.String(), `"sources"`) || strings.Contains(w.Body.String(), betaHome) {
				t.Fatalf("refusal: status %d, body %s", w.Code, w.Body)
			}
		})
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

func TestCompleteGitFilesStreamingBoundaryAndSkipWorktree(t *testing.T) {
	repo := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt", "c.txt", "z_skip.txt"} {
		write(t, filepath.Join(repo, name), "x")
	}
	git(t, repo, "init", "-q")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "init")
	git(t, repo, "update-index", "--skip-worktree", "z_skip.txt")

	// Exactly 3 kept entries + 1 'S' entry with max=3 => NOT partial.
	files, partial, inGit, err := gitFiles(context.Background(), repo, 3)
	if err != nil || !inGit || partial || len(files) != 3 {
		t.Fatalf("exact max with skip-worktree: files=%q partial=%v inGit=%v err=%v", files, partial, inGit, err)
	}
	if slices.Contains(files, "z_skip.txt") {
		t.Fatalf("skip-worktree entry leaked: %q", files)
	}

	// max=2 with 3 kept entries => partial == true and len == 2.
	files, partial, inGit, err = gitFiles(context.Background(), repo, 2)
	if err != nil || !inGit || !partial || len(files) != 2 {
		t.Fatalf("max+1 boundary: files=%q partial=%v inGit=%v err=%v", files, partial, inGit, err)
	}

	// Already-cancelled parent ctx must return ctx.Err(), never partial==true.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, partial, _, err = gitFiles(canceled, repo, 1)
	if !errors.Is(err, context.Canceled) || partial {
		t.Fatalf("canceled ctx: partial=%v err=%v", partial, err)
	}
}

func TestCompleteMaybeInGitWorkTreeAndCorruptGit(t *testing.T) {
	// Non-git directory.
	plain := t.TempDir()
	write(t, filepath.Join(plain, "f.txt"), "x")
	if maybeInGitWorkTree(plain) {
		t.Fatalf("plain dir detected as git worktree")
	}
	files, partial, inGit, err := gitFiles(context.Background(), plain, 10)
	if err != nil || inGit || partial || len(files) != 0 {
		t.Fatalf("plain dir gitFiles: files=%v partial=%v inGit=%v err=%v", files, partial, inGit, err)
	}

	// Stray empty .git dir (e.g. /tmp/.git).
	stray := t.TempDir()
	if err := os.Mkdir(filepath.Join(stray, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if maybeInGitWorkTree(stray) {
		t.Fatalf("stray empty .git dir detected as git worktree")
	}

	// Symlink to a real git worktree.
	repo := t.TempDir()
	write(t, filepath.Join(repo, "ok.go"), "x")
	git(t, repo, "init", "-q")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "init")
	linkParent := t.TempDir()
	link := filepath.Join(linkParent, "repo-link")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}
	if !maybeInGitWorkTree(link) {
		t.Fatalf("symlink to git worktree not detected")
	}
	files, _, inGit, err = gitFiles(context.Background(), link, 10)
	if err != nil || !inGit || !slices.Equal(files, []string{"ok.go"}) {
		t.Fatalf("symlink gitFiles: files=%q inGit=%v err=%v", files, inGit, err)
	}

	// Corrupt .git file must return true from maybeInGitWorkTree so git reports the error.
	corrupt := t.TempDir()
	write(t, filepath.Join(corrupt, ".git"), "not a gitdir pointer\n")
	if !maybeInGitWorkTree(corrupt) {
		t.Fatalf("corrupt .git file should delegate to git")
	}
	if _, _, _, err := gitFiles(context.Background(), corrupt, 10); err == nil {
		t.Fatalf("corrupt .git file unexpectedly succeeded")
	}

	// GIT_DIR override forces maybeInGitWorkTree to return true.
	t.Setenv("GIT_DIR", filepath.Join(repo, ".git"))
	if !maybeInGitWorkTree(plain) {
		t.Fatalf("GIT_DIR override should return true")
	}
}

func TestCompleteCacheHitAndInvalidation(t *testing.T) {
	var cache completeListCache
	var calls atomic.Int32
	listFn := func(ctx context.Context, cwd string, shallow bool, maxFiles int) ([]string, bool, error) {
		calls.Add(1)
		return listCompletionsWithMax(ctx, cwd, shallow, maxFiles)
	}

	repo := t.TempDir()
	write(t, filepath.Join(repo, "a.go"), "x")
	git(t, repo, "init", "-q")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "init")

	// First call populates cache; second hits cache without listing again.
	f1, _, err := cache.listWith(context.Background(), repo, false, listFn)
	if err != nil || !slices.Contains(f1, "a.go") {
		t.Fatalf("first list: %v %v", f1, err)
	}
	f2, _, err := cache.listWith(context.Background(), repo, false, listFn)
	if err != nil || calls.Load() != 1 || !slices.Equal(f1, f2) {
		t.Fatalf("expected cache hit: calls=%d err=%v", calls.Load(), err)
	}

	// Still hits after 5s (well past the old 2s TTL) while stamps match, then misses past 30s TTL.
	cache.mu.Lock()
	for k, ent := range cache.entries {
		ent.at = time.Now().Add(-5 * time.Second)
		cache.entries[k] = ent
	}
	cache.mu.Unlock()
	if _, _, err := cache.listWith(context.Background(), repo, false, listFn); err != nil || calls.Load() != 1 {
		t.Fatalf("expected cache hit at 5s under 30s TTL: calls=%d err=%v", calls.Load(), err)
	}
	cache.mu.Lock()
	for k, ent := range cache.entries {
		ent.at = time.Now().Add(-completeCacheTTL - time.Second)
		cache.entries[k] = ent
	}
	cache.mu.Unlock()
	if _, _, err := cache.listWith(context.Background(), repo, false, listFn); err != nil || calls.Load() != 2 {
		t.Fatalf("expected cache miss past 30s TTL: calls=%d err=%v", calls.Load(), err)
	}

	// Creating a new file in cwd invalidates via cwd directory stamp.
	write(t, filepath.Join(repo, "b.go"), "x")
	f3, _, err := cache.listWith(context.Background(), repo, false, listFn)
	if err != nil || calls.Load() != 3 || !slices.Contains(f3, "b.go") {
		t.Fatalf("cwd mutation should invalidate: calls=%d files=%q err=%v", calls.Load(), f3, err)
	}

	// Staging updates .git/index and invalidates.
	git(t, repo, "add", "b.go")
	if _, _, err := cache.listWith(context.Background(), repo, false, listFn); err != nil || calls.Load() != 4 {
		t.Fatalf(".git/index mutation should invalidate: calls=%d err=%v", calls.Load(), err)
	}

	// chmod on cwd updates mode/ctime and invalidates.
	if err := os.Chmod(repo, 0750); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(repo, 0700) })
	if _, _, err := cache.listWith(context.Background(), repo, false, listFn); err != nil || calls.Load() != 5 {
		t.Fatalf("chmod should invalidate: calls=%d err=%v", calls.Load(), err)
	}

	// completeMaxFiles mutation changes cache key and invalidates.
	oldMax := completeMaxFiles
	t.Cleanup(func() { completeMaxFiles = oldMax })
	completeMaxFiles = 1
	_, partial, err := cache.listWith(context.Background(), repo, false, listFn)
	if err != nil || !partial || calls.Load() != 6 {
		t.Fatalf("completeMaxFiles change should miss cache: calls=%d partial=%v err=%v", calls.Load(), partial, err)
	}
	completeMaxFiles = oldMax

	// Symlink retarget invalidates immediately via gitx.RealPath(cwd) in key.
	other := t.TempDir()
	write(t, filepath.Join(other, "other.go"), "x")
	linkDir := t.TempDir()
	link := filepath.Join(linkDir, "cur")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cache.listWith(context.Background(), link, false, listFn); err != nil {
		t.Fatal(err)
	}
	beforeRetarget := calls.Load()
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	got, _, err := cache.listWith(context.Background(), link, false, listFn)
	if err != nil || calls.Load() != beforeRetarget+1 || !slices.Contains(got, "other.go") {
		t.Fatalf("symlink retarget should miss cache: calls=%d got=%q err=%v", calls.Load(), got, err)
	}

	// GIT_DIR set bypasses cache completely.
	t.Setenv("GIT_DIR", filepath.Join(repo, ".git"))
	beforeGitDir := calls.Load()
	if _, _, err := cache.listWith(context.Background(), repo, false, listFn); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cache.listWith(context.Background(), repo, false, listFn); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != beforeGitDir+2 {
		t.Fatalf("GIT_DIR should bypass cache: got %d calls, want %d", calls.Load(), beforeGitDir+2)
	}
}

func TestCompleteCacheSingleflightWaiterCancel(t *testing.T) {
	var cache completeListCache
	dir := t.TempDir()

	// Case 1: two waiters coalesce; cancelling waiter 1 does NOT abort waiter 2.
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	fn := func(ctx context.Context, cwd string, shallow bool, maxFiles int) ([]string, bool, error) {
		calls.Add(1)
		close(started)
		select {
		case <-release:
			return []string{"ok.go"}, false, nil
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	err1Ch := make(chan error, 1)
	go func() {
		_, _, err := cache.listWith(ctx1, dir, false, fn)
		err1Ch <- err
	}()
	<-started

	res2Ch := make(chan []string, 1)
	err2Ch := make(chan error, 1)
	go func() {
		files, _, err := cache.listWith(context.Background(), dir, false, fn)
		res2Ch <- files
		err2Ch <- err
	}()
	// Wait until waiter 2 has joined the inflight call.
	deadline := time.Now().Add(2 * time.Second)
	for {
		cache.mu.Lock()
		n := 0
		for _, c := range cache.inflight {
			n = c.waiters
		}
		cache.mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("waiter 2 never joined singleflight")
		}
		time.Sleep(time.Millisecond)
	}

	cancel1()
	if err := <-err1Ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("waiter 1 err = %v, want context.Canceled", err)
	}
	close(release)
	if err := <-err2Ch; err != nil {
		t.Fatalf("waiter 2 aborted by waiter 1 cancel: %v", err)
	}
	if files := <-res2Ch; !slices.Equal(files, []string{"ok.go"}) {
		t.Fatalf("waiter 2 files = %q", files)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 coalesced call, got %d", calls.Load())
	}

	// Case 2: sole waiter cancels -> workCtx is cancelled immediately and result is not cached.
	dir2 := t.TempDir()
	started2 := make(chan struct{})
	workCanceled := make(chan struct{})
	fn2 := func(ctx context.Context, cwd string, shallow bool, maxFiles int) ([]string, bool, error) {
		close(started2)
		<-ctx.Done()
		close(workCanceled)
		return nil, false, ctx.Err()
	}
	ctxSole, cancelSole := context.WithCancel(context.Background())
	soleDone := make(chan error, 1)
	go func() {
		_, _, err := cache.listWith(ctxSole, dir2, false, fn2)
		soleDone <- err
	}()
	<-started2
	cancelSole()
	select {
	case <-workCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("workCtx was not cancelled when last waiter left")
	}
	if err := <-soleDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("sole waiter err = %v", err)
	}
	cache.mu.Lock()
	for k := range cache.entries {
		if k.realCWD == dir2 {
			t.Fatalf("cancelled work was cached for %s", dir2)
		}
	}
	cache.mu.Unlock()
}

func TestCompleteMultiRepoDeterministicMerge(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "ROOT.md"), "x")
	names := []string{"r1", "r2", "r3", "r4", "r5", "r6"}
	for _, name := range names {
		main := filepath.Join(root, "repos", name, "main")
		write(t, filepath.Join(main, "pkg", name+".go"), "x")
		git(t, main, "init", "-q")
		git(t, main, "add", ".")
		git(t, main, "commit", "-qm", "init")
	}
	files, partial, err := listCompletionsWithMax(context.Background(), root, false, 1000)
	if err != nil || partial {
		t.Fatalf("multi-repo list: partial=%v err=%v", partial, err)
	}
	// Verify repo files appear in deterministic r1..r6 order (before ancestor dirs).
	var repoOrder []string
	for _, f := range files {
		if strings.HasPrefix(f, "repos/") && strings.HasSuffix(f, ".go") {
			repoOrder = append(repoOrder, f)
		}
	}
	want := []string{
		"repos/r1/main/pkg/r1.go",
		"repos/r2/main/pkg/r2.go",
		"repos/r3/main/pkg/r3.go",
		"repos/r4/main/pkg/r4.go",
		"repos/r5/main/pkg/r5.go",
		"repos/r6/main/pkg/r6.go",
	}
	if !slices.Equal(repoOrder, want) {
		t.Fatalf("repo merge order = %q, want %q", repoOrder, want)
	}
	for _, dir := range []string{"repos/", "repos/r1/", "repos/r1/main/", "repos/r1/main/pkg/"} {
		if !slices.Contains(files, dir) {
			t.Fatalf("missing ancestor dir %q in %q", dir, files)
		}
	}
}

func refRankCompletions(files []string, q string, limit int) []completion {
	if limit <= 0 {
		return []completion{}
	}
	q = strings.ToLower(strings.TrimPrefix(q, "@"))
	type scored struct {
		path  string
		score int
	}
	var out []scored
	for _, f := range files {
		lower := strings.ToLower(f)
		base := strings.ToLower(filepath.Base(strings.TrimSuffix(f, "/")))
		score := 0
		switch {
		case q == "":
			score = 1
		case strings.HasPrefix(base, q):
			score = 4
		case strings.Contains(base, q):
			score = 3
		case strings.Contains(lower, q):
			score = 2
		case subsequence(lower, q):
			score = 1
		}
		if score > 0 {
			out = append(out, scored{f, score})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score > out[j].score
		}
		if len(out[i].path) != len(out[j].path) {
			return len(out[i].path) < len(out[j].path)
		}
		return out[i].path < out[j].path
	})
	if len(out) > limit {
		out = out[:limit]
	}
	res := make([]completion, len(out))
	for i, x := range out {
		res[i] = completion{Path: strings.TrimSuffix(x.path, "/"), Dir: strings.HasSuffix(x.path, "/")}
	}
	return res
}

func TestRankCompletionsParity(t *testing.T) {
	// Verify completionBase matches filepath.Base(TrimSuffix(f, "/")) on edge inputs.
	for _, f := range []string{"", "/", "//", "///", "a//", "a/", "a", "a/b/", "a/b//", "dir/file.go"} {
		want := filepath.Base(strings.TrimSuffix(f, "/"))
		if got := completionBase(f); got != want {
			t.Errorf("completionBase(%q) = %q, want %q", f, got, want)
		}
	}

	files := []string{
		"", "/", "//", "a//",
		"README.md", "readme/", "dir/README.md", "dir/sub/my_readme.txt",
		"src/Main.go", "src/main_test.go", "src/domain/item.go", "src/a/b/c/m_a_i_n.go",
		"İndex.go", "Kelvin.go", "中文/测试文件.go", "dir/İtem/file.go", "dir/Key/sub.go",
		"foo", "foo/", "bar/foo", "bar/foo/",
	}
	queries := []string{"", "@", "main", "@MAIN", "read", "i", "k", "测试", "item", "foo", ".", "/", "zzz-no-match"}
	limits := []int{-1, 0, 1, 2, 5, 20, 100}
	for _, q := range queries {
		for _, limit := range limits {
			got := rankCompletions(files, q, limit)
			want := refRankCompletions(files, q, limit)
			if got == nil {
				t.Fatalf("rankCompletions(%q, %d) returned nil, want non-nil", q, limit)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("q=%q limit=%d:\ngot:  %+v\nwant: %+v", q, limit, got, want)
			}
		}
	}
}

func TestRankCompletionsLargeHeapPruning(t *testing.T) {
	files := make([]string, 0, 6000)
	for i := range 2000 {
		files = append(files,
			fmt.Sprintf("pkg/mod%04d/other_file_%04d.go", i, i),
			fmt.Sprintf("pkg/mod%04d/sub/mid_target_%04d.go", i, i),
			fmt.Sprintf("pkg/mod%04d/target_%04d.go", i, i),
		)
	}
	for _, tc := range []struct {
		q     string
		limit int
	}{
		{"", 20},
		{"target", 20},
		{"target", 5},
		{"mod001", 15},
		{"pt00", 10},
		{"nonexistent", 20},
	} {
		got := rankCompletions(files, tc.q, tc.limit)
		want := refRankCompletions(files, tc.q, tc.limit)
		if !slices.Equal(got, want) {
			t.Fatalf("large parity q=%q limit=%d:\ngot:  %+v\nwant: %+v", tc.q, tc.limit, got, want)
		}
	}
}

func TestCompleteSessionsWarmSkipsRescanAndEndMetadata(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "warm-complete")
	ws := e.workspace(root)
	sid := "5f0c6a7e-1771-4000-8000-000000000001"
	writeClaudeSession(t, e.home, root, sid, "warm completion prompt", "warm title")
	// Attach a run with corrupt end_note.json: if @ completion read end metadata
	// (!includeEnd), readSessionRuns would fail with a CorruptError.
	m := model.Manifest{
		Version: 2, ID: "20261203-100000-aaaaaaaa", WorkspaceID: ws, CWD: root, LaunchID: "L1",
		RootSessionID: sid, Created: time.Now().UTC(),
		Profile: model.Profile{Name: "Claude Code", Engine: "claude"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: "L1", PID: 1}); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteFile(m.ID, "end_note.json", []byte("{broken")); err != nil {
		t.Fatal(err)
	}

	// Cold call to completeSessionRef performs at most ONE scanGated (never two).
	var ref map[string]string
	e.api(http.MethodGet, "/api/complete/session-ref?ws="+ws+"&engine=claude&id="+sid, nil, &ref)
	if ref["title"] != "warm title" || !strings.Contains(ref["text"], "参考会话：warm title") {
		t.Fatalf("cold session-ref: %+v", ref)
	}
	genAfterCold := e.s.sessions.SnapshotGeneration()
	if genAfterCold == 0 {
		t.Fatal("expected cold completeSessionRef to warm the index")
	}

	// Warm calls to completeSessionList and completeSessionRef must reuse the
	// published snapshot without triggering another synchronous scanGated.
	var list []sessionCompletion
	e.api(http.MethodGet, "/api/complete/sessions?ws="+ws, nil, &list)
	if len(list) != 1 || list[0].ID != sid {
		t.Fatalf("warm complete/sessions: %+v", list)
	}
	e.api(http.MethodGet, "/api/complete/session-ref?ws="+ws+"&engine=claude&id="+sid, nil, &ref)
	if ref["title"] != "warm title" {
		t.Fatalf("warm session-ref: %+v", ref)
	}
	if got := e.s.sessions.SnapshotGeneration(); got != genAfterCold {
		t.Fatalf("warm @ completion bumped snapshot generation from %d to %d", genAfterCold, got)
	}
}
