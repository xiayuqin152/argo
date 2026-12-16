package review

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

func (e *testEnv) files(t *testing.T, kind string, extra ...string) (filesResponse, int, string) {
	t.Helper()
	var res struct {
		filesResponse
		Error string `json:"error"`
	}
	code := e.do(t, "GET", "/api/review/files?"+q(append([]string{"ws", e.ws.ID, "repo", e.repo, "kind", kind}, extra...)...), nil, &res)
	return res.filesResponse, code, res.Error
}

func statusList(fs []File) []string {
	out := []string{}
	for _, f := range fs {
		out = append(out, f.Status+" "+f.Path)
	}
	sort.Strings(out)
	return out
}

func (e *testEnv) markViewed(t *testing.T, path string) {
	t.Helper()
	if code := e.do(t, "POST", "/api/review/viewed", map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": path, "viewed": true}, nil); code != 200 {
		t.Fatalf("viewed %s: %d", path, code)
	}
}

// RV-01: 「上次审阅之后」 lists only what changed after the last 已看 / 让 Agent
// 改, untracked files included on both sides; a file viewed before the point
// and changed later keeps the content the user saw; the user's index, work
// tree and refs are untouched.
func TestSinceLastReview(t *testing.T) {
	e := newTestEnv(t)
	if _, code, msg := e.files(t, KindSince); code != http.StatusBadRequest || !strings.Contains(msg, "还没有审阅记录") {
		t.Fatalf("no point yet: %d %q", code, msg)
	}
	write(t, filepath.Join(e.repo, "src/app.go"), "package app\n\nfunc A() { /* round 1 */ }\n")
	write(t, filepath.Join(e.repo, "notes.txt"), "untracked before\n")
	e.markViewed(t, "src/app.go") // point 1
	// The Agent works: README changes, a new file appears, notes.txt stays.
	write(t, filepath.Join(e.repo, "README.md"), "hello again\n")
	write(t, filepath.Join(e.repo, "gen/new.go"), "package gen\n")
	idx, _ := os.ReadFile(filepath.Join(e.repo, ".git/index"))
	refs := run(t, e.repo, "for-each-ref")
	res, code, msg := e.files(t, KindSince)
	if code != 200 {
		t.Fatalf("%d %s", code, msg)
	}
	if got, want := statusList(res.Files), []string{"A gen/new.go", "M README.md"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("since files %v, want %v", got, want)
	}
	if res.Compare.Since == nil || res.Compare.Since.Why != SinceViewed || res.Compare.Head != "" {
		t.Fatalf("compare %+v", res.Compare)
	}
	if run(t, e.repo, "show", res.Compare.Base+":src/app.go") != "package app\n\nfunc A() { /* round 1 */ }" {
		t.Fatal("the review point does not hold the viewed content")
	}
	if b, _ := os.ReadFile(filepath.Join(e.repo, ".git/index")); string(b) != string(idx) || run(t, e.repo, "for-each-ref") != refs {
		t.Fatal("review snapshots touched the index or refs")
	}
	if st := run(t, e.repo, "status", "--porcelain"); !strings.Contains(st, "?? gen/") || !strings.Contains(st, "M README.md") {
		t.Fatalf("work tree changed: %s", st)
	}
	// app.go changes after it was viewed; marking another file moves the
	// point, but app.go keeps the content the user saw, so it is listed.
	write(t, filepath.Join(e.repo, "src/app.go"), "package app\n\nfunc A() { /* round 2 */ }\n")
	e.markViewed(t, "README.md") // point 2
	os.Remove(filepath.Join(e.repo, "notes.txt"))
	res, _, _ = e.files(t, KindSince)
	// notes.txt was untracked at the point and is gone now: deleted.
	if got := statusList(res.Files); strings.Join(got, ",") != "D notes.txt,M src/app.go" {
		t.Fatalf("since files %v", got)
	}
	for _, f := range res.Files {
		if f.Path == "src/app.go" && (f.Added != 1 || f.Removed != 1) {
			t.Fatalf("app.go stat %+v", f)
		}
	}
}

// A's snapshot is ready but its mark is not saved yet. The next review
// point must keep the version of A the user saw, even when B starts now.
func TestConcurrentReviewPoints(t *testing.T) {
	const a, b = "README.md", "src/app.go"
	for _, next := range []string{"first", "remark", "fix"} {
		t.Run(next, func(t *testing.T) {
			e := newRootEnv(t)
			mark := func(repo, path string) int {
				return e.do(t, "POST", "/api/review/viewed", map[string]any{
					"ws": e.ws.ID, "repo": repo, "path": path, "viewed": true,
				}, nil)
			}
			if next != "first" {
				if mark(e.pack, a) != 200 {
					t.Fatal("initial mark failed")
				}
				write(t, filepath.Join(e.pack, a), "reviewed edit\n")
			}
			if next == "remark" {
				if mark(e.pack, b) != 200 {
					t.Fatal("initial mark of B failed")
				}
				write(t, filepath.Join(e.pack, b), "second edit\n")
			}
			reviewB := func() int { return mark(e.pack, b) }
			want, why := "", SinceViewed
			if next == "fix" {
				var note Note
				if code := e.do(t, "POST", "/api/review/notes", map[string]any{
					"ws": e.ws.ID, "repo": e.pack, "path": b, "startLine": 1, "endLine": 1, "body": "fix",
				}, &note); code != 201 {
					t.Fatal(code)
				}
				why = SinceFix
				req := SendRequest{WS: e.ws.ID, IDs: []string{note.ID}, Mode: SendFix, RequestID: "fix"}
				reviewB = func() int { return e.do(t, "POST", "/api/review/notes/send", req, nil) }
			}
			viewed := run(t, e.pack, "hash-object", "--", a)
			blobB := run(t, e.pack, "hash-object", "--", b)
			ready, resume := make(chan struct{}), make(chan struct{})
			original := snapshotCommit
			defer func() { snapshotCommit = original }()
			snapshotCommit = func(ctx context.Context, repo string, marks map[string]string) (string, error) {
				id, err := original(ctx, repo, marks)
				if repo == e.pack && marks[b] != blobB {
					close(ready)
					select {
					case <-resume:
					case <-time.After(5 * time.Second):
						t.Error("GET or another repository blocked on A's snapshot")
					}
				}
				return id, err
			}
			first, second := make(chan int, 1), make(chan int, 1)
			go func() { first <- mark(e.pack, a) }()
			select {
			case <-ready:
			case code := <-first:
				t.Fatalf("A returned %d without taking a snapshot", code)
			}
			if next == "first" {
				write(t, filepath.Join(e.pack, a), "unseen edit\n")
				want = "M " + a
			}
			go func() { second <- reviewB() }()
			// Readers and writes in another repository can finish during A's scan.
			query := q("ws", e.ws.ID, "repo", e.pack)
			read := e.do(t, "GET", "/api/review/viewed?"+query, nil, nil)
			other := mark(e.style, b)
			close(resume)
			if x, y := <-first, <-second; x != 200 || y != 200 || read != 200 || other != 200 {
				t.Fatalf("A=%d B=%d GET=%d other=%d", x, y, read, other)
			}
			if next == "fix" {
				if code := e.do(t, "POST", "/api/review/notes/send/confirm", map[string]string{"ws": e.ws.ID, "requestId": "fix"}, nil); code != 200 {
					t.Fatal(code)
				}
			}
			var res filesResponse
			if code := e.do(t, "GET", "/api/review/files?"+query+"&kind=since", nil, &res); code != 200 || res.Compare.Since == nil || res.Compare.Since.Why != why {
				t.Fatalf("since: %d %+v", code, res.Compare.Since)
			}
			base := run(t, e.pack, "rev-parse", res.Compare.Base+":"+a)
			if got := strings.Join(statusList(res.Files), ","); got != want || base != viewed {
				t.Errorf("%s since=[%s] want=[%s] base=%.8s viewed=%.8s", next, got, want, base, viewed)
			}
		})
	}
}

// RV-01: 让 Agent 改 is a review point too.
func TestFixSendIsAReviewPoint(t *testing.T) {
	e := newTestEnv(t)
	var n Note
	e.do(t, "POST", "/api/review/notes", map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": "src/app.go", "startLine": 3, "endLine": 3, "body": "改一下"}, &n)
	write(t, filepath.Join(e.repo, "README.md"), "before fix\n")
	if code := e.do(t, "POST", "/api/review/notes/send", map[string]any{"ws": e.ws.ID, "ids": []string{n.ID}, "mode": "fix", "requestId": "fix-send", "to": map[string]any{"run": "run-x", "terminal": "t1", "name": "Claude"}}, nil); code != 200 {
		t.Fatalf("send %d", code)
	}
	if code := e.do(t, "POST", "/api/review/notes/send/confirm", map[string]any{"ws": e.ws.ID, "requestId": "fix-send"}, nil); code != 200 {
		t.Fatalf("confirm %d", code)
	}
	write(t, filepath.Join(e.repo, "src/app.go"), "package app\n\nfunc A() { /* fixed */ }\n")
	res, code, msg := e.files(t, KindSince)
	if code != 200 || res.Compare.Since == nil || res.Compare.Since.Why != SinceFix {
		t.Fatalf("%d %s %+v", code, msg, res.Compare)
	}
	if got := statusList(res.Files); strings.Join(got, ",") != "M src/app.go" {
		t.Fatalf("since a fix send: %v", got)
	}
	// RV-04: the thread remembers its target; a user follow-up keeps it.
	got, _ := e.svc.Notes.Get(n.ID)
	if got.SentTo == nil || got.SentTo.Run != "run-x" || got.SentTo.Terminal != "t1" || got.SentTo.Name != "Claude" {
		t.Fatalf("sentTo %+v", got.SentTo)
	}
	got, _ = e.svc.Notes.Reply(n.ID, AuthorUser, "", "还有这里")
	if got.SentToAgent || got.SentTo == nil || got.SentTo.Run != "run-x" {
		t.Fatalf("after a follow-up %+v", got)
	}
	var bad struct{ Error string }
	if code := e.do(t, "POST", "/api/review/notes/send", map[string]any{"ws": e.ws.ID, "ids": []string{n.ID}, "requestId": "bad-target", "to": map[string]any{"run": "../x"}}, &bad); code != http.StatusBadRequest {
		t.Fatalf("bad target accepted: %d", code)
	}
}

// RV-04: a read-only answer task is recorded by its CLI.
func TestSendNewRecordsTheCLI(t *testing.T) {
	e := newTestEnv(t)
	e.svc.StartTask = func(cli, name, workdir, prompt, exe string) (providers.TaskMeta, error) {
		return providers.TaskMeta{}, nil
	}
	var n Note
	e.do(t, "POST", "/api/review/notes", map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": "src/app.go", "startLine": 3, "endLine": 3, "body": "这是啥"}, &n)
	if code := e.do(t, "POST", "/api/review/notes/send", map[string]any{"ws": e.ws.ID, "ids": []string{n.ID}, "target": "new", "cli": "codex"}, nil); code != 200 {
		t.Fatalf("send %d", code)
	}
	got, _ := e.svc.Notes.Get(n.ID)
	if got.SentTo == nil || got.SentTo.CLI != "codex" || got.SentTo.Run != "" {
		t.Fatalf("sentTo %+v", got.SentTo)
	}
}

// RV-08: an outdated thread is re-attached to lines of the current code.
func TestReanchorOutdatedNote(t *testing.T) {
	e := newTestEnv(t)
	var n Note
	e.do(t, "POST", "/api/review/notes", map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": "src/app.go", "startLine": 3, "endLine": 3, "body": "这里"}, &n)
	write(t, filepath.Join(e.repo, "src/app.go"), "package app\n\n// moved\nfunc B() {}\n")
	var list []Note
	e.do(t, "GET", "/api/review/notes?"+q("ws", e.ws.ID, "repo", e.repo), nil, &list)
	if len(list) != 1 || !list[0].Outdated || list[0].Anchor.Selected != "func A() {}" {
		t.Fatalf("not outdated: %+v", list)
	}
	var got Note
	if code := e.do(t, "PUT", "/api/review/notes/"+n.ID, map[string]any{"ws": e.ws.ID, "reanchor": map[string]any{"startLine": 4, "endLine": 4}}, &got); code != 200 {
		t.Fatalf("reanchor %d", code)
	}
	if got.Outdated || got.StartLine != 4 || got.Anchor.Selected != "func B() {}" {
		t.Fatalf("reanchored %+v", got)
	}
	e.do(t, "GET", "/api/review/notes?"+q("ws", e.ws.ID, "repo", e.repo), nil, &list)
	if list[0].Outdated || list[0].StartLine != 4 {
		t.Fatalf("relocate undid the re-anchor: %+v", list[0])
	}
	if code := e.do(t, "PUT", "/api/review/notes/"+n.ID, map[string]any{"ws": e.ws.ID, "reanchor": map[string]any{"startLine": 9, "endLine": 9}}, nil); code != http.StatusBadRequest {
		t.Fatalf("out of range: %d", code)
	}
}

// RV-07: an Agent's changes are measured from the working tree it started
// from: what the user had changed before is not the Agent's, a file the
// user saved in Loom's VS Code after the start is marked.
func TestAgentCompareFromStartSnapshot(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	write(t, filepath.Join(e.repo, "README.md"), "user change before the Agent\n")
	write(t, filepath.Join(e.repo, "draft.txt"), "user untracked\n")
	start := time.Now().Add(-time.Second)
	store.Create(model.Manifest{Version: 1, ID: "run-s", Created: start, CWD: e.repo})
	RecordAgentStart(ctx, "run-s", filepath.Join(e.repo, "src"))
	var b AgentBase
	if err := store.Read("run-s", agentBaseFile, &b); err != nil || b.Repo != e.repo || b.Commit == "" {
		t.Fatalf("start snapshot %+v %v", b, err)
	}
	first := b.Commit
	app := filepath.Join(e.repo, "src/app.go")
	fakeSnapshots(t, map[string]model.Snapshot{"run-s": {Agents: []model.Agent{{
		Changes: []model.Change{{Path: app}, {Path: filepath.Join(e.repo, "README.md")}},
	}}}})
	write(t, app, "package app\n\nfunc A() { /* agent */ }\n")
	write(t, filepath.Join(e.repo, "README.md"), "user change before the Agent\nand the Agent's line\n")
	EditorSaved(app)
	readme := filepath.Join(e.repo, "README.md")
	EditorSaved(readme)
	saves.Lock()
	saves.at[readme] = start.Add(-time.Minute) // saved by the user before the Agent started
	saves.Unlock()
	RecordAgentStart(ctx, "run-s", e.repo) // a relaunch keeps the first snapshot
	if store.Read("run-s", agentBaseFile, &b); b.Commit != first {
		t.Fatal("a relaunch replaced the start snapshot")
	}
	c, err := e.svc.resolve(ctx, e.repo, Spec{Kind: KindAgent, Run: "run-s"})
	if err != nil || c.Inferred != "snapshot" || c.Base != first || !c.snapshotBase {
		t.Fatalf("%v %+v", err, c)
	}
	files, _, err := Files(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if got := statusList(files); strings.Join(got, ",") != "M README.md,M src/app.go" {
		t.Fatalf("files %v", got)
	}
	for _, f := range files {
		switch f.Path {
		case "README.md":
			if f.Added != 1 || f.Removed != 0 || f.SavedAt != nil {
				t.Fatalf("README counts the user's earlier change: %+v", f)
			}
		case "src/app.go":
			// FT50-02: with the time of the user's last save.
			if f.SavedAt == nil || f.SavedAt.Before(start) || time.Since(*f.SavedAt) > time.Minute {
				t.Fatalf("app.go not marked as saved by the user: %+v", f)
			}
		}
	}
	// A run without a start snapshot keeps the old base and says so.
	store.Create(model.Manifest{Version: 1, ID: "run-old", Created: start, CWD: e.repo})
	if c, _ := e.svc.resolve(ctx, e.repo, Spec{Kind: KindAgent, Run: "run-old"}); c.Inferred == "snapshot" || c.snapshotBase {
		t.Fatalf("old run %+v", c)
	}
}

// looseObjects counts the repository's loose objects.
func looseObjects(t *testing.T, repo string) int {
	t.Helper()
	n := 0
	filepath.WalkDir(filepath.Join(repo, ".git", "objects"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && len(filepath.Base(filepath.Dir(p))) == 2 {
			n++
		}
		return nil
	})
	return n
}

// BG1-12: listing 「上次审阅之后」 or an Agent's changes while an Agent keeps
// writing writes no git object: snapshots are taken only at a review point
// and at an Agent's start, never per file-list request.
func TestFileListsWriteNoObjects(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	write(t, filepath.Join(e.repo, "draft.txt"), "untracked at the point\n")
	e.markViewed(t, "README.md")
	store.Create(model.Manifest{Version: 1, ID: "run-o", Created: time.Now().Add(-time.Second), CWD: e.repo})
	RecordAgentStart(ctx, "run-o", e.repo)
	fakeSnapshots(t, map[string]model.Snapshot{"run-o": {Agents: []model.Agent{{Status: model.Active,
		UserTurns: []model.Entry{{Time: time.Now().Add(-time.Minute)}},
		Changes:   []model.Change{{Path: filepath.Join(e.repo, "src/app.go")}}}}}})
	before := looseObjects(t, e.repo)
	for i := range 5 {
		write(t, filepath.Join(e.repo, "src/app.go"), "package app\n\nfunc A() { /* "+strings.Repeat("x", i+1)+" */ }\n")
		write(t, filepath.Join(e.repo, "gen", "out.go"), "package gen // "+strings.Repeat("y", i+1)+"\n")
		res, code, msg := e.files(t, KindSince)
		if code != 200 || strings.Join(statusList(res.Files), ",") != "A gen/out.go,M src/app.go" {
			t.Fatalf("since %d %s %v", code, msg, statusList(res.Files))
		}
		if res, code, msg = e.files(t, KindAgent, "run", "run-o"); code != 200 || strings.Join(statusList(res.Files), ",") != "A gen/out.go,M src/app.go" {
			t.Fatalf("agent %d %s %v", code, msg, statusList(res.Files))
		}
	}
	if after := looseObjects(t, e.repo); after != before {
		t.Fatalf("file-list requests wrote %d git objects", after-before)
	}
}
