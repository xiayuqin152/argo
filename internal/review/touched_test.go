package review

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func numbered(n int, edit map[int]string) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		line := fmt.Sprintf("line %d", i)
		if s, ok := edit[i]; ok {
			line = s
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}

// FT71-03: after 让 Agent 改, each open thread sent with it says whether the
// lines it was anchored to at the send changed since (snapshot of the send
// vs the working tree, line ranges only): an edit inside the range or right
// next to it, a deletion of the file, a rewrite that loses the anchor count
// as changed; edits elsewhere, lines merely shifted, an ask-only send, a
// resolved thread and an edited comment do not get a mark. The Agent's
// session line counts them per run.
func TestSentNotesTouched(t *testing.T) {
	e := newTestEnv(t)
	abs := func(rel string) string { return filepath.Join(e.repo, rel) }
	write(t, abs("a.go"), numbered(20, nil))
	write(t, abs("b.go"), numbered(5, nil))
	write(t, abs("gone.go"), numbered(5, nil))
	write(t, abs("c.go"), numbered(5, nil))
	write(t, abs("blob.dat"), "a\x00b\nline 2\n") // git diffs it as binary
	run(t, e.repo, "add", "a.go", "b.go", "gone.go", "c.go", "blob.dat")
	run(t, e.repo, "commit", "-qm", "files")
	write(t, abs("new.txt"), numbered(5, nil)) // untracked at the send
	// viewed.go was marked 已看, then edited by the user before the send: the
	// review point keeps the viewed content, the send's snapshot does not.
	write(t, abs("viewed.go"), numbered(5, nil))
	run(t, e.repo, "add", "viewed.go")
	run(t, e.repo, "commit", "-qm", "viewed")
	e.markViewed(t, "viewed.go")
	write(t, abs("viewed.go"), numbered(5, map[int]string{2: "line 2 by the user"}))
	note := func(path string, start, end int) string {
		t.Helper()
		var n Note
		if code := e.do(t, "POST", "/api/review/notes", map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": path, "startLine": start, "endLine": end, "body": "改这里"}, &n); code != http.StatusCreated {
			t.Fatalf("create %s:%d: %d", path, start, code)
		}
		return n.ID
	}
	ids := map[string]string{
		"edited":   note("a.go", 3, 4),
		"before":   note("a.go", 8, 8),   // a line inserted right above it
		"shifted":  note("a.go", 12, 13), // only moved down
		"after":    note("a.go", 15, 15), // a line inserted right below it
		"far":      note("a.go", 19, 19), // edits two lines above, and the line right below
		"moved":    note("c.go", 3, 3),   // lines inserted above it before the send
		"binary":   note("blob.dat", 2, 2),
		"rewrite":  note("b.go", 2, 2),
		"gone":     note("gone.go", 1, 1),
		"new":      note("new.txt", 2, 2),
		"resolved": note("a.go", 3, 3),
		"reworded": note("a.go", 4, 4),
		"viewed":   note("viewed.go", 2, 2),
	}
	// The user inserts lines above c.go:3 and sends without the view having
	// re-read the threads: the send finds the anchor where it is now.
	write(t, abs("c.go"), "top 1\ntop 2\n"+numbered(5, nil))
	ask := note("a.go", 5, 5)
	var fix []string
	for _, id := range ids {
		fix = append(fix, id)
	}
	sendSeq := 0
	send := func(ids []string, mode string) {
		t.Helper()
		sendSeq++
		requestID := fmt.Sprintf("send-%d", sendSeq)
		if code := e.do(t, "POST", "/api/review/notes/send", map[string]any{"ws": e.ws.ID, "ids": ids, "mode": mode, "requestId": requestID, "to": map[string]any{"run": "run-a", "terminal": "t1", "name": "Claude"}}, nil); code != 200 {
			t.Fatalf("send %s: %d", mode, code)
		}
		if code := e.do(t, "POST", "/api/review/notes/send/confirm", map[string]any{"ws": e.ws.ID, "requestId": requestID}, nil); code != 200 {
			t.Fatalf("confirm %s: %d", mode, code)
		}
	}
	send(fix, "fix")
	send([]string{ask}, "ask")
	// Nothing changed yet: every fix thread is untouched.
	touched := func() map[string]string {
		t.Helper()
		var list []Note
		if code := e.do(t, "GET", "/api/review/notes?"+q("ws", e.ws.ID, "repo", e.repo), nil, &list); code != 200 {
			t.Fatalf("list %d", code)
		}
		out := map[string]string{}
		for _, n := range list {
			out[n.ID] = n.Touched
		}
		return out
	}
	for name, id := range ids {
		if got := touched()[id]; got != TouchedNo {
			t.Fatalf("%s before any edit: %q", name, got)
		}
	}
	// The Agent works.
	write(t, abs("a.go"), numbered(20, map[int]string{
		3:  "line 3 fixed",
		7:  "line 7\ninserted above 8",
		10: "line 10\nshift 1\nshift 2",
		15: "line 15\ninserted below 15",
		17: "line 17 changed", // two lines above "far"
		20: "line 20 changed", // right below "far": not its lines
	}))
	write(t, abs("b.go"), "package b\n\n// all new\n")
	write(t, abs("c.go"), "top 1\ntop 2\n"+numbered(5, map[int]string{3: "line 3 fixed"}))
	write(t, abs("blob.dat"), "a\x00b\nline 2 fixed\n")
	run(t, e.repo, "rm", "-q", "gone.go")
	write(t, abs("new.txt"), numbered(5, map[int]string{2: "line 2 fixed"}))
	resolved := true
	if _, err := e.svc.Notes.Update(ids["resolved"], Patch{Resolved: &resolved}); err != nil {
		t.Fatal(err)
	}
	body := "换个说法"
	if _, err := e.svc.Notes.Update(ids["reworded"], Patch{Body: &body}); err != nil {
		t.Fatal(err)
	}
	send([]string{ids["reworded"], ids["edited"]}, "ask") // asking again keeps the fix send's record
	got := touched()
	for name, want := range map[string]string{
		"edited": TouchedYes, "before": TouchedYes, "shifted": TouchedNo, "after": TouchedYes, "far": TouchedNo,
		"rewrite": TouchedYes, "gone": TouchedYes, "moved": TouchedYes, "binary": TouchedYes, "new": TouchedYes, "resolved": "", "reworded": "", "viewed": TouchedNo,
	} {
		if got[ids[name]] != want {
			t.Errorf("%s: touched %q, want %q", name, got[ids[name]], want)
		}
	}
	if got[ask] != "" {
		t.Errorf("an ask-only send got %q", got[ask])
	}

	// The session line of run-a: its open fix threads, by state.
	var sum SentSummary
	if code := e.do(t, "GET", "/api/review/sent?"+q("ws", e.ws.ID, "run", "run-a"), nil, &sum); code != 200 {
		t.Fatalf("sent %d", code)
	}
	if sum.Total != 11 || sum.Changed != 8 || sum.Unchanged != 3 || len(sum.Untouched) != 3 {
		t.Fatalf("summary %+v", sum)
	}
	for _, u := range sum.Untouched {
		if u.Repo != e.repo || (u.ID != ids["shifted"] && u.ID != ids["far"] && u.ID != ids["viewed"]) {
			t.Fatalf("untouched %+v", u)
		}
	}
	if code := e.do(t, "GET", "/api/review/sent?"+q("ws", e.ws.ID, "run", "run-b"), nil, &sum); code != 200 || sum.Total != 0 {
		t.Fatalf("another run: %d %+v", code, sum)
	}
	if code := e.do(t, "GET", "/api/review/sent?"+q("ws", e.ws.ID, "run", "../x"), nil, nil); code != http.StatusBadRequest {
		t.Fatalf("bad run: %d", code)
	}
}

// BG142-01: asking another Agent about a comment the user sent to fix moves
// the thread's follow-up target, not the fix: the session line of the
// Agent that was asked to fix it still counts it, the one only asked does
// not.
func TestSentSummaryFollowsTheFixer(t *testing.T) {
	e := newTestEnv(t)
	var n Note
	if code := e.do(t, "POST", "/api/review/notes", map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": "src/app.go", "startLine": 3, "endLine": 3, "body": "改这里"}, &n); code != http.StatusCreated {
		t.Fatalf("create %d", code)
	}
	for _, s := range []struct{ mode, run string }{{"fix", "run-a"}, {"ask", "run-b"}} {
		if code := e.do(t, "POST", "/api/review/notes/send", map[string]any{"ws": e.ws.ID, "ids": []string{n.ID}, "mode": s.mode, "requestId": "send-" + s.run, "to": map[string]any{"run": s.run}}, nil); code != 200 {
			t.Fatalf("send %s: %d", s.mode, code)
		}
		if code := e.do(t, "POST", "/api/review/notes/send/confirm", map[string]any{"ws": e.ws.ID, "requestId": "send-" + s.run}, nil); code != 200 {
			t.Fatalf("confirm %s: %d", s.mode, code)
		}
	}
	total := func(run string) int {
		t.Helper()
		var sum SentSummary
		if code := e.do(t, "GET", "/api/review/sent?"+q("ws", e.ws.ID, "run", run), nil, &sum); code != 200 {
			t.Fatalf("sent %s: %d", run, code)
		}
		return sum.Total
	}
	if a, b := total("run-a"), total("run-b"); a != 1 || b != 0 {
		t.Fatalf("fixer run-a counts %d, asked run-b counts %d; want 1 and 0", a, b)
	}
	if got, _ := e.svc.Notes.Get(n.ID); got.SentTo == nil || got.SentTo.Run != "run-b" {
		t.Fatalf("follow-up target %+v, want run-b", got.SentTo)
	}
	// A send snapshot git has pruned: still counted, but not compared.
	run(t, e.repo, "prune", "--expire=now")
	var sum SentSummary
	if e.do(t, "GET", "/api/review/sent?"+q("ws", e.ws.ID, "run", "run-a"), nil, &sum); sum.Total != 1 || sum.Changed+sum.Unchanged != 0 {
		t.Fatalf("pruned snapshot: %+v", sum)
	}
}

// BG142-02: listing threads sent to fix compares only their files: no copy
// of the user's index, no scan of the untracked files, one diff per file.
func TestTouchedMarksReadOnlyTheirFiles(t *testing.T) {
	e := newTestEnv(t)
	for i := 0; i < 30; i++ {
		write(t, filepath.Join(e.repo, fmt.Sprintf("junk/u%02d.txt", i)), "untracked\n")
	}
	write(t, filepath.Join(e.repo, "new.txt"), numbered(5, nil)) // untracked, commented on
	var ids []string
	for _, p := range []string{"src/app.go", "new.txt"} {
		var n Note
		if code := e.do(t, "POST", "/api/review/notes", map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": p, "startLine": 1, "endLine": 1, "body": "改"}, &n); code != http.StatusCreated {
			t.Fatalf("create %s: %d", p, code)
		}
		ids = append(ids, n.ID)
	}
	if code := e.do(t, "POST", "/api/review/notes/send", map[string]any{"ws": e.ws.ID, "ids": ids, "mode": "fix", "requestId": "touched-files", "to": map[string]any{"run": "run-a"}}, nil); code != 200 {
		t.Fatalf("send %d", code)
	}
	if code := e.do(t, "POST", "/api/review/notes/send/confirm", map[string]any{"ws": e.ws.ID, "requestId": "touched-files"}, nil); code != 200 {
		t.Fatalf("confirm %d", code)
	}
	write(t, filepath.Join(e.repo, "new.txt"), numbered(5, map[int]string{1: "fixed"}))
	// Every git loomd runs from here on is logged.
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin, log := t.TempDir(), filepath.Join(t.TempDir(), "git.log")
	write(t, filepath.Join(bin, "git"), "#!/bin/sh\necho \"$*\" >> "+log+"\nexec "+real+" \"$@\"\n")
	os.Chmod(filepath.Join(bin, "git"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var list []Note
	if code := e.do(t, "GET", "/api/review/notes?"+q("ws", e.ws.ID, "repo", e.repo), nil, &list); code != 200 {
		t.Fatalf("list %d", code)
	}
	got := map[string]string{}
	for _, n := range list {
		got[n.Path] = n.Touched
	}
	if got["src/app.go"] != TouchedNo || got["new.txt"] != TouchedYes {
		t.Fatalf("touched %v", got)
	}
	b, _ := os.ReadFile(log)
	diffs := 0
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if strings.Contains(line, "ls-files") || strings.Contains(line, " add ") {
			t.Errorf("listing ran git %s", line)
		}
		if strings.Contains(line, " diff ") {
			diffs++
		}
		if strings.Contains(line, "ls-tree") && !strings.HasSuffix(line, " -- new.txt src/app.go") {
			t.Errorf("the private index is not limited to the commented files: %s", line)
		}
	}
	if diffs != 1 {
		t.Errorf("%d diffs for 2 files (want 1 batched diff):\n%s", diffs, b)
	}
}

func TestBatchedChangedHunksMatchesSingleFileEdgeCases(t *testing.T) {
	e := newTestEnv(t)
	files := []string{
		"plain.go",
		"unchanged.go",
		"dir with space/my b/file.txt",
		`quoted "name".txt`,
		"中文文件.txt",
		"binary.dat",
		"deleted.txt",
		"empty-deleted.txt",
	}
	for _, p := range files {
		abs := filepath.Join(e.repo, filepath.FromSlash(p))
		switch p {
		case "binary.dat":
			write(t, abs, "a\x00b\nline 2\n")
		case "empty-deleted.txt":
			write(t, abs, "")
		default:
			write(t, abs, numbered(6, nil))
		}
	}
	run(t, e.repo, "add", "-A")
	run(t, e.repo, "commit", "-qm", "edge cases")
	base := run(t, e.repo, "rev-parse", "HEAD")

	// Modify a subset: plain edit, space+b/ edit, quoted edit, UTF-8 edit, binary edit, deletions.
	write(t, filepath.Join(e.repo, "plain.go"), numbered(6, map[int]string{2: "edited 2"}))
	write(t, filepath.Join(e.repo, filepath.FromSlash("dir with space/my b/file.txt")), numbered(6, map[int]string{4: "edited 4"}))
	write(t, filepath.Join(e.repo, `quoted "name".txt`), numbered(6, map[int]string{5: "edited 5"}))
	write(t, filepath.Join(e.repo, "中文文件.txt"), numbered(6, map[int]string{1: "已改"}))
	write(t, filepath.Join(e.repo, "binary.dat"), "a\x00b\nchanged\n")
	if err := os.Remove(filepath.Join(e.repo, "deleted.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(e.repo, "empty-deleted.txt")); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	env, done, err := sentIndex(ctx, e.repo, base, files)
	if err != nil {
		t.Fatal(err)
	}
	defer done()

	gotBatch := changedHunksBatch(ctx, e.repo, env, base, files)
	for _, p := range files {
		want, err := changedHunks(ctx, e.repo, env, base, p)
		if err != nil {
			t.Fatalf("single changedHunks(%q): %v", p, err)
		}
		got, ok := gotBatch[p]
		if !ok {
			t.Fatalf("batch missing path %q", p)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("path %q: batch=%+v want=%+v", p, got, want)
		}
	}
}

func TestHttpSentDeduplicatesRepoInAndNotesCacheObservesDiskUpdate(t *testing.T) {
	e := newTestEnv(t)
	write(t, filepath.Join(e.repo, "a.go"), numbered(20, nil))
	run(t, e.repo, "add", "a.go")
	run(t, e.repo, "commit", "-qm", "a.go")

	var ids []string
	for line := 1; line <= 8; line++ {
		var n Note
		if code := e.do(t, "POST", "/api/review/notes", map[string]any{
			"ws": e.ws.ID, "repo": e.repo, "path": "a.go",
			"startLine": line, "endLine": line, "body": fmt.Sprintf("note %d", line),
		}, &n); code != http.StatusCreated {
			t.Fatalf("create note %d: %d", line, code)
		}
		ids = append(ids, n.ID)
	}
	if code := e.do(t, "POST", "/api/review/notes/send", map[string]any{
		"ws": e.ws.ID, "ids": ids, "mode": "fix", "requestId": "dedup-req",
		"to": map[string]any{"run": "run-dedup"},
	}, nil); code != 200 {
		t.Fatalf("send: %d", code)
	}
	if code := e.do(t, "POST", "/api/review/notes/send/confirm", map[string]any{
		"ws": e.ws.ID, "requestId": "dedup-req",
	}, nil); code != 200 {
		t.Fatalf("confirm: %d", code)
	}

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin, logPath := t.TempDir(), filepath.Join(t.TempDir(), "git.log")
	write(t, filepath.Join(bin, "git"), "#!/bin/sh\necho \"$*\" >> "+logPath+"\nexec "+realGit+" \"$@\"\n")
	os.Chmod(filepath.Join(bin, "git"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	var sum SentSummary
	if code := e.do(t, "GET", "/api/review/sent?"+q("ws", e.ws.ID, "run", "run-dedup"), nil, &sum); code != 200 {
		t.Fatalf("sent: %d", code)
	}
	if sum.Total != 8 || sum.Unchanged != 8 {
		t.Fatalf("unexpected sent summary: %+v", sum)
	}
	b, _ := os.ReadFile(logPath)
	toplevels := 0
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if strings.Contains(line, "--show-toplevel") {
			toplevels++
		}
	}
	if toplevels != 1 {
		t.Fatalf("expected 1 toplevel check for 8 notes in 1 repo, got %d:\n%s", toplevels, b)
	}

	// Verify Notes cache serves repeated FixedBy calls and observes external on-disk updates.
	list1, err := e.svc.Notes.FixedBy("run-dedup")
	if err != nil || len(list1) != 8 {
		t.Fatalf("FixedBy #1: len=%d err=%v", len(list1), err)
	}
	key := RepoKey(e.repo)
	e.svc.Notes.mu.Lock()
	_, cached := e.svc.Notes.cache[key]
	e.svc.Notes.mu.Unlock()
	if !cached {
		t.Fatal("expected Notes cache to hold parsed repo notes")
	}
	// External rewrite on disk (different size/content) must be observed immediately.
	notesPath := e.svc.Notes.file(key)
	raw, err := os.ReadFile(notesPath)
	if err != nil {
		t.Fatal(err)
	}
	updatedRaw := strings.Replace(string(raw), `"note 1"`, `"note 1 externally updated"`, 1)
	if err := os.WriteFile(notesPath, []byte(updatedRaw), 0600); err != nil {
		t.Fatal(err)
	}
	list2, err := e.svc.Notes.FixedBy("run-dedup")
	if err != nil {
		t.Fatal(err)
	}
	var sawUpdate bool
	for _, n := range list2 {
		if len(n.Messages) > 0 && n.Messages[0].Body == "note 1 externally updated" {
			sawUpdate = true
		}
	}
	if !sawUpdate {
		t.Fatal("Notes cache did not observe external on-disk update")
	}
}

func TestHttpFilesAgentReusesWorktreeIndexOnce(t *testing.T) {
	e := newTestEnv(t)
	now := time.Now().UTC()
	runID := "run-shared-idx"
	m := model.Manifest{Version: 1, ID: runID, CWD: e.repo, Created: now.Add(-time.Minute)}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	baseCommit, err := snapshotCommit(context.Background(), e.repo, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Write(runID, "review-base.json", agentBases{
		AgentBase: AgentBase{Repo: e.repo, Commit: baseCommit, At: now.Add(-30 * time.Second), Why: BaseStart},
	}); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(e.repo, "agent_file.go"), "package main\n")
	fakeSnapshots(t, map[string]model.Snapshot{
		runID: {Agents: []model.Agent{{
			Status:    model.Active,
			UserTurns: []model.Entry{{Time: now.Add(-20 * time.Second)}},
			Seen:      now,
			Changes:   []model.Change{{Path: filepath.Join(e.repo, "agent_file.go"), At: now}},
		}}},
	})

	orig := worktreeIndexFn
	var calls int
	var createdIdx string
	worktreeIndexFn = func(ctx context.Context, repo string, maxFileSize int64) (string, func(), error) {
		calls++
		idx, done, err := orig(ctx, repo, maxFileSize)
		createdIdx = idx
		return idx, done, err
	}
	t.Cleanup(func() { worktreeIndexFn = orig })

	var resp filesResponse
	if code := e.do(t, "GET", "/api/review/files?"+q("ws", e.ws.ID, "repo", e.repo, "kind", KindAgent, "run", runID), nil, &resp); code != 200 {
		t.Fatalf("httpFiles: %d", code)
	}
	if calls != 1 {
		t.Fatalf("WorktreeIndex called %d times in one httpFiles?kind=agent request, want 1", calls)
	}
	if len(resp.Files) != 1 || resp.Files[0].Path != "agent_file.go" {
		t.Fatalf("unexpected files: %+v", resp.Files)
	}
	if createdIdx != "" {
		if _, err := os.Stat(createdIdx); !os.IsNotExist(err) {
			t.Fatalf("temp worktree index %s was not cleaned up: %v", createdIdx, err)
		}
	}
}

func TestBatchedChangedHunksIgnoresMnemonicAndNoPrefixGitConfig(t *testing.T) {
	cases := []struct {
		name   string
		config [][2]string
	}{
		{name: "mnemonicPrefix", config: [][2]string{{"diff.mnemonicPrefix", "true"}}},
		{name: "noprefix", config: [][2]string{{"diff.noprefix", "true"}}},
		{name: "both", config: [][2]string{{"diff.mnemonicPrefix", "true"}, {"diff.noprefix", "true"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			files := []string{"first.go", "second.go", "untouched.go"}
			for _, f := range files {
				write(t, filepath.Join(e.repo, f), numbered(6, nil))
			}
			run(t, e.repo, "add", "first.go", "second.go", "untouched.go")
			run(t, e.repo, "commit", "-qm", "prefix-test")
			for _, kv := range tc.config {
				run(t, e.repo, "config", kv[0], kv[1])
			}

			ids := map[string]string{}
			var allIDs []string
			for _, f := range files {
				var n Note
				if code := e.do(t, "POST", "/api/review/notes", map[string]any{
					"ws": e.ws.ID, "repo": e.repo, "path": f,
					"startLine": 3, "endLine": 3, "body": "fix " + f,
				}, &n); code != http.StatusCreated {
					t.Fatalf("create note %s: %d", f, code)
				}
				ids[f] = n.ID
				allIDs = append(allIDs, n.ID)
			}
			if code := e.do(t, "POST", "/api/review/notes/send", map[string]any{
				"ws": e.ws.ID, "ids": allIDs, "mode": "fix", "requestId": "prefix-" + tc.name,
				"to": map[string]any{"run": "run-prefix"},
			}, nil); code != 200 {
				t.Fatalf("send: %d", code)
			}
			if code := e.do(t, "POST", "/api/review/notes/send/confirm", map[string]any{
				"ws": e.ws.ID, "requestId": "prefix-" + tc.name,
			}, nil); code != 200 {
				t.Fatalf("confirm: %d", code)
			}

			write(t, filepath.Join(e.repo, "first.go"), numbered(6, map[int]string{3: "line 3 edited"}))
			write(t, filepath.Join(e.repo, "second.go"), numbered(6, map[int]string{3: "line 3 edited"}))

			var list []Note
			if code := e.do(t, "GET", "/api/review/notes?"+q("ws", e.ws.ID, "repo", e.repo), nil, &list); code != 200 {
				t.Fatalf("list: %d", code)
			}
			got := map[string]string{}
			for _, n := range list {
				got[n.Path] = n.Touched
			}
			if got["first.go"] != TouchedYes || got["second.go"] != TouchedYes || got["untouched.go"] != TouchedNo {
				t.Fatalf("touched under %s = %v, want first=changed second=changed untouched=unchanged", tc.name, got)
			}
		})
	}
}

func TestSentIndexDoesNotCorruptSplitIndex(t *testing.T) {
	e := newTestEnv(t)
	write(t, filepath.Join(e.repo, "new.txt"), numbered(5, nil))

	run(t, e.repo, "config", "core.splitIndex", "true")
	run(t, e.repo, "config", "splitIndex.maxPercentChange", "0")
	run(t, e.repo, "config", "splitIndex.sharedIndexExpire", "now")
	run(t, e.repo, "update-index", "--split-index")

	gitDir := filepath.Join(e.repo, ".git")
	readShared := func() map[string][]byte {
		t.Helper()
		entries, err := os.ReadDir(gitDir)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string][]byte{}
		for _, ent := range entries {
			if strings.HasPrefix(ent.Name(), "sharedindex.") {
				b, err := os.ReadFile(filepath.Join(gitDir, ent.Name()))
				if err != nil {
					t.Fatal(err)
				}
				out[ent.Name()] = b
			}
		}
		return out
	}
	sharedBefore := readShared()
	if len(sharedBefore) != 1 {
		t.Fatalf("expected 1 sharedindex.* before test, got %d", len(sharedBefore))
	}
	indexBefore, err := os.ReadFile(filepath.Join(gitDir, "index"))
	if err != nil {
		t.Fatal(err)
	}

	var ids []string
	for _, p := range []string{"src/app.go", "new.txt"} {
		var n Note
		if code := e.do(t, "POST", "/api/review/notes", map[string]any{
			"ws": e.ws.ID, "repo": e.repo, "path": p,
			"startLine": 1, "endLine": 1, "body": "fix " + p,
		}, &n); code != http.StatusCreated {
			t.Fatalf("create note %s: %d", p, code)
		}
		ids = append(ids, n.ID)
	}
	if code := e.do(t, "POST", "/api/review/notes/send", map[string]any{
		"ws": e.ws.ID, "ids": ids, "mode": "fix", "requestId": "split-send",
		"to": map[string]any{"run": "run-split"},
	}, nil); code != 200 {
		t.Fatalf("send: %d", code)
	}
	if code := e.do(t, "POST", "/api/review/notes/send/confirm", map[string]any{
		"ws": e.ws.ID, "requestId": "split-send",
	}, nil); code != 200 {
		t.Fatalf("confirm: %d", code)
	}

	write(t, filepath.Join(e.repo, "new.txt"), numbered(5, map[int]string{1: "fixed"}))

	var list []Note
	if code := e.do(t, "GET", "/api/review/notes?"+q("ws", e.ws.ID, "repo", e.repo), nil, &list); code != 200 {
		t.Fatalf("list: %d", code)
	}
	got := map[string]string{}
	for _, n := range list {
		got[n.Path] = n.Touched
	}
	if got["src/app.go"] != TouchedNo || got["new.txt"] != TouchedYes {
		t.Fatalf("touched = %v, want src/app.go=unchanged new.txt=changed", got)
	}

	var sum SentSummary
	if code := e.do(t, "GET", "/api/review/sent?"+q("ws", e.ws.ID, "run", "run-split"), nil, &sum); code != 200 {
		t.Fatalf("sent: %d", code)
	}
	if sum.Total != 2 || sum.Changed != 1 || sum.Unchanged != 1 {
		t.Fatalf("summary = %+v, want total=2 changed=1 unchanged=1", sum)
	}

	if !maps.EqualFunc(sharedBefore, readShared(), bytes.Equal) {
		t.Fatal("sentIndex/fixPoint mutated .git/sharedindex.*")
	}
	indexAfter, err := os.ReadFile(filepath.Join(gitDir, "index"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(indexBefore, indexAfter) {
		t.Fatal("sentIndex/fixPoint mutated real .git/index")
	}
	if st := run(t, e.repo, "status", "--porcelain=v1"); !strings.Contains(st, "?? new.txt") {
		t.Fatalf("real index broken after sentIndex: status=%q", st)
	}
}
