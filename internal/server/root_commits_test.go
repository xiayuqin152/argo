package server

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// FT175-01: an Agent at a workspace root that is no repository commits in
// repos/<n>/main by path. Its commit ids are links (POST /api/git/objects
// with its run checks the repositories it worked in) and 「本趟提交」 lists
// them per repository. Without a run, a folder outside git still answers
// nothing.
func TestWorkspaceRootAgentCommits(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := filepath.Join(e.home, "ws")
	pack, style := filepath.Join(root, "repos/pack/main"), filepath.Join(root, "repos/style/main")
	old := time.Now().Add(-2 * time.Hour).Format(time.RFC3339)
	gitAt := func(dir, when string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.email=t@example.com", "-c", "user.name=t"}, args...)...)
		cmd.Dir, cmd.Env = dir, append(os.Environ(), "GIT_COMMITTER_DATE="+when, "GIT_AUTHOR_DATE="+when)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return string(out)
	}
	idle, other := filepath.Join(root, "repos/idle/main"), filepath.Join(root, "repos/other/main")
	for _, r := range []string{pack, style, idle, other} {
		write(t, filepath.Join(r, "a.go"), "package a // "+r+"\n") // distinct init commits
		gitAt(r, old, "init", "-q")
		gitAt(r, old, "add", "-A")
		gitAt(r, old, "commit", "-q", "-m", "init")
	}
	ws := e.workspace(root)
	turn := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	at := func(d time.Duration) string { return turn.Add(d).Format(time.RFC3339) }
	line := func(v any) string { b, _ := json.Marshal(v); return string(b) + "\n" }
	body := line(map[string]any{"timestamp": at(0), "type": "response_item", "payload": map[string]any{"type": "message", "role": "user", "id": "u1", "content": []any{map[string]any{"type": "input_text", "text": "改 IDL 并提交"}}}}) +
		line(map[string]any{"timestamp": at(10 * time.Second), "type": "event_msg", "payload": map[string]any{"type": "item_completed", "item": map[string]any{"type": "FileChange", "status": "completed",
			"changes": map[string]any{
				filepath.Join(pack, "a.go"): map[string]any{"type": "update", "unified_diff": "@@\n-a\n+b\n"},
				filepath.Join(idle, "a.go"): map[string]any{"type": "update", "unified_diff": "@@\n-a\n+c\n"}, // edited, never committed
			}}}})
	m, _, _ := codexAgentTerminal(t, e, ws, root, "01c08f44-4c96-7df0-9d4a-e4d99c22aebb", body)
	write(t, filepath.Join(pack, "a.go"), "package a // b\n")
	gitAt(pack, at(20*time.Second), "commit", "-q", "-am", "idl fix")
	gitAt(style, at(25*time.Second), "commit", "-q", "--allow-empty", "-m", "cron fix") // a commit it made by command only
	// A second clone of pack (its own object store, pack's commits in it) where
	// it also committed: a token found in pack is not answered again from it.
	clone := filepath.Join(root, "repos/packclone/main")
	gitAt(root, old, "clone", "-q", pack, clone)
	gitAt(clone, at(30*time.Second), "commit", "-q", "--allow-empty", "-m", "clone fix")
	packSHA, styleSHA := git(t, pack, "rev-parse", "HEAD"), git(t, style, "rev-parse", "HEAD")
	otherSHA := git(t, other, "rev-parse", "HEAD")

	type view struct {
		Top     string      `json:"top"`
		Commits []gitCommit `json:"commits"`
	}
	var v view
	e.api(http.MethodPost, "/api/git/objects", map[string]any{"ws": ws, "dir": root, "run": m.ID, "tokens": []string{packSHA[:9], styleSHA[:9], otherSHA[:9], "0123456789"}}, &v)
	found := map[string]string{}
	for _, c := range v.Commits {
		found[c.Title] = c.Repo
	}
	realPack, _ := filepath.EvalSymlinks(pack)
	realStyle, _ := filepath.EvalSymlinks(style)
	if v.Top != "" || len(v.Commits) != 2 || found["idl fix"] != realPack || found["cron fix"] != realStyle {
		t.Fatalf("root Agent's commits: %+v (other/main is not one of its repositories)", v)
	}
	v = view{}
	e.api(http.MethodPost, "/api/git/objects", map[string]any{"ws": ws, "dir": root, "tokens": []string{packSHA[:9]}}, &v)
	if len(v.Commits) != 0 {
		t.Fatalf("without a run: %+v", v)
	}

	var team struct {
		Commits *struct {
			Groups []struct {
				Repo  string `json:"repo"`
				Name  string `json:"name"`
				Items []struct {
					Subject string `json:"subject"`
				} `json:"items"`
			} `json:"groups"`
		} `json:"commits"`
	}
	e.api(http.MethodGet, "/api/agents/"+m.ID, nil, &team)
	if team.Commits == nil || len(team.Commits.Groups) != 3 { // pack, packclone, style; idle has none
		t.Fatalf("team commits: %+v", team.Commits)
	}
	got := map[string]string{}
	for _, g := range team.Commits.Groups {
		if len(g.Items) != 1 {
			t.Fatalf("group %+v", g)
		}
		got[g.Name] = g.Items[0].Subject
	}
	if got["pack/main"] != "idl fix" || got["style/main"] != "cron fix" || got["packclone/main"] != "clone fix" {
		t.Fatalf("groups %v", got)
	}
}
