package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func scopeString(s pathScope) string {
	head := "?"
	if s.Head != nil {
		head = map[bool]string{true: "head", false: "new"}[*s.Head]
	}
	return s.Scope + "/" + head
}

// FT84-01: every changed path gets where it lives (the run's checkout,
// another work tree, none) and whether HEAD has it, through symlinks and
// for names git's pathspec or the line protocol could misread.
func TestScopePaths(t *testing.T) {
	base, _ := filepath.EvalSymlinks(t.TempDir())
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	for name, body := range map[string]string{"src/main.go": "package main\n", "README.md": "# a\n", "w*?[1].md": "w\n", "文档.md": "doc\n"} {
		write(t, filepath.Join(a, name), body)
	}
	git(t, a, "init", "-q")
	git(t, a, "add", "-A")
	git(t, a, "commit", "-qm", "init")
	write(t, filepath.Join(b, "lib/util.go"), "package lib\n")
	git(t, b, "init", "-q")
	git(t, b, "add", "-A")
	git(t, b, "commit", "-qm", "init")
	os.Remove(filepath.Join(a, "README.md")) // deleted in the work tree: HEAD still has it
	write(t, filepath.Join(a, "new.md"), "new\n")
	write(t, filepath.Join(base, "tmp/report.md"), "report\n")
	os.Mkdir(filepath.Join(base, "tmp/.git"), 0755) // stray empty .git, like the dev host's /tmp/.git
	link := filepath.Join(base, "link")
	if err := os.Symlink(a, link); err != nil {
		t.Fatal(err)
	}
	cases := []struct{ path, want string }{
		{filepath.Join(a, "src/main.go"), "checkout/head"},
		{filepath.Join(a, "new.md"), "checkout/new"},
		{filepath.Join(a, "w*?[1].md"), "checkout/head"},
		{filepath.Join(a, "文档.md"), "checkout/head"},
		{filepath.Join(a, "报告.md"), "checkout/new"}, // never written
		{filepath.Join(a, "README.md"), "checkout/head"},
		{filepath.Join(a, "src"), "checkout/new"}, // a tree, not a file
		{filepath.Join(link, "src/main.go"), "checkout/head"},
		{filepath.Join(b, "lib/util.go"), "repo/head"},
		{filepath.Join(base, "tmp/report.md"), "outside/new"},
		{"relative.go", "/?"},
	}
	paths := make([]string, len(cases))
	for i, c := range cases {
		paths[i] = c.path
	}
	check := func(dir string) {
		t.Helper()
		got := scopePaths(context.Background(), dir, paths)
		for i, c := range cases {
			if s := scopeString(got[i]); s != c.want {
				t.Errorf("%s from %s: %s, want %s", c.path, dir, s, c.want)
			}
		}
	}
	check(a)
	check(filepath.Join(link, "src")) // the run's cwd through the symlink, in a subdirectory

	// A commit moves HEAD: the cached "new" answer is dropped.
	git(t, a, "add", "new.md")
	git(t, a, "commit", "-qm", "add new")
	if s := scopeString(scopePaths(context.Background(), a, []string{filepath.Join(a, "new.md")})[0]); s != "checkout/head" {
		t.Fatalf("after commit: %s", s)
	}
}

// git failing leaves HEAD unknown (the page keeps the plain diff) and is not
// cached: the next request asks again.
func TestScopePathsRetriesAfterGitFails(t *testing.T) {
	base, _ := filepath.EvalSymlinks(t.TempDir())
	write(t, filepath.Join(base, "a/x.go"), "package x\n")
	git(t, filepath.Join(base, "a"), "init", "-q")
	git(t, filepath.Join(base, "a"), "add", "-A")
	git(t, filepath.Join(base, "a"), "commit", "-qm", "init")
	paths := []string{filepath.Join(base, "a/x.go"), filepath.Join(base, "a/y.go")}
	path := os.Getenv("PATH")
	t.Setenv("PATH", t.TempDir())
	got := scopePaths(context.Background(), filepath.Join(base, "a"), paths)
	if scopeString(got[0]) != "checkout/?" || scopeString(got[1]) != "checkout/?" {
		t.Fatalf("without git: %s %s", scopeString(got[0]), scopeString(got[1]))
	}
	t.Setenv("PATH", path)
	got = scopePaths(context.Background(), filepath.Join(base, "a"), paths)
	if scopeString(got[0]) != "checkout/head" || scopeString(got[1]) != "checkout/new" {
		t.Fatalf("after git is back: %s %s", scopeString(got[0]), scopeString(got[1]))
	}
}

// Both detail entry points answer scopes, and the team view lists the run's
// commit: GET /api/agents/{run} and /members/{id} of a Codex run that changed
// a file in its checkout and wrote a report outside it.
func TestAgentDetailScopesAndCommits(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	report := filepath.Join(e.home, "notes", "report.md")
	write(t, report, "# report\n")
	turn := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	at := func(d time.Duration) string { return turn.Add(d).Format(time.RFC3339) }
	line := func(v any) string { b, _ := json.Marshal(v); return string(b) + "\n" }
	body := line(map[string]any{"timestamp": at(0), "type": "response_item", "payload": map[string]any{"type": "message", "role": "user", "id": "u1", "content": []any{map[string]any{"type": "input_text", "text": "修一下"}}}}) +
		line(map[string]any{"timestamp": at(10 * time.Second), "type": "event_msg", "payload": map[string]any{"type": "item_completed", "item": map[string]any{"type": "FileChange", "status": "completed",
			"changes": map[string]any{filepath.Join(a, "src/main.go"): map[string]any{"type": "update", "unified_diff": "@@\n-a\n+b\n"}, report: map[string]any{"type": "add", "content": "# report\n"}}}}})
	m, _, _ := codexAgentTerminal(t, e, ws, a, "01c08f44-4c96-7df0-9d4a-e4d99c22aeaa", body)
	cmd := exec.Command("git", "-c", "user.email=t@example.com", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "agent fix")
	cmd.Dir = a
	cmd.Env = append(os.Environ(), "GIT_COMMITTER_DATE="+at(20*time.Second))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}

	var team struct {
		ID      string `json:"id"`
		Changes []struct {
			Path  string `json:"path"`
			Scope string `json:"scope"`
			Head  *bool  `json:"head"`
		} `json:"changes"`
		Commits *struct {
			Repo  string `json:"repo"`
			Items []struct {
				Subject string `json:"subject"`
				Action  string `json:"action"`
			} `json:"items"`
			Earlier bool   `json:"earlier"`
			Error   string `json:"error"`
		} `json:"commits"`
	}
	e.api(http.MethodGet, "/api/agents/"+m.ID, nil, &team)
	scopes := map[string]string{}
	for _, c := range team.Changes {
		scopes[c.Path] = scopeString(pathScope{c.Scope, c.Head})
	}
	if scopes[filepath.Join(a, "src/main.go")] != "checkout/head" || scopes[report] != "outside/new" {
		t.Fatalf("team changes: %v", scopes)
	}
	// repos()' own first commit was made just now, inside the open turn too.
	if team.Commits == nil || team.Commits.Error != "" || len(team.Commits.Items) != 2 || team.Commits.Items[0].Subject != "agent fix" || team.Commits.Items[0].Action != "commit" || team.Commits.Items[1].Action != "initial" {
		t.Fatalf("team commits: %+v", team.Commits)
	}
	// BG135-02: 201 later reflog entries in the same turn push those commits
	// past the read window; the view says earlier ones are missing.
	head := git(t, a, "rev-parse", "HEAD")
	lines := strings.Repeat(fmt.Sprintf("%s %s t <t@example.com> %d +0000\tcheckout: moving from master to master\n", head, head, turn.Add(30*time.Second).Unix()), 201)
	f, err := os.OpenFile(filepath.Join(a, ".git/logs/HEAD"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(lines)
	f.Close()
	team.Commits = nil
	e.api(http.MethodGet, "/api/agents/"+m.ID, nil, &team)
	if team.Commits == nil || len(team.Commits.Items) != 0 || !team.Commits.Earlier {
		t.Fatalf("after 201 more entries: %+v", team.Commits)
	}
	var member struct {
		Changes []struct {
			Path  string `json:"path"`
			Scope string `json:"scope"`
			Head  *bool  `json:"head"`
		} `json:"changes"`
	}
	e.api(http.MethodGet, "/api/agents/"+m.ID+"/members/"+team.ID, nil, &member)
	var got []string
	for _, c := range member.Changes {
		got = append(got, filepath.Base(c.Path)+"="+scopeString(pathScope{c.Scope, c.Head}))
	}
	if s := strings.Join(got, ","); !strings.Contains(s, "main.go=checkout/head") || !strings.Contains(s, "report.md=outside/new") {
		t.Fatalf("member changes: %s", s)
	}
}
