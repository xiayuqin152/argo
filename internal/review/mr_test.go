package review

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

// fakeMR is an in-memory MRBackend: refs are "g/r!<n>", the head is set by
// the test, every call is logged.
type fakeMR struct {
	mu           sync.Mutex
	on           bool
	head         string
	sourceBranch string
	targetBranch string
	calls        []string
	drafts       []MRDraft // the account's drafts on the MR
	posted       []MRPosted
	pubErr       error
	onDraft      func()
	onPublish    func()
	seq          int
}

func (f *fakeMR) log(s string)  { f.mu.Lock(); f.calls = append(f.calls, s); f.mu.Unlock() }
func (f *fakeMR) last() string  { f.mu.Lock(); defer f.mu.Unlock(); return f.calls[len(f.calls)-1] }
func (f *fakeMR) Enabled() bool { return f.on }
func (f *fakeMR) ParseMR(s string) (MRRef, error) {
	repo, n, ok := strings.Cut(s, "!")
	num, err := strconv.Atoi(n)
	if !ok || err != nil || num < 1 {
		return MRRef{}, invalid("bad MR")
	}
	return MRRef{Repo: repo, Number: num, URL: "mr:" + s}, nil
}
func (f *fakeMR) Get(ctx context.Context, r MRRef) (json.RawMessage, MRInfo, error) {
	f.log("get")
	src := f.sourceBranch
	if src == "" {
		src = "feature"
	}
	dst := f.targetBranch
	if dst == "" {
		dst = "main"
	}
	return json.RawMessage(`{}`), MRInfo{Title: "T", SourceBranch: src, TargetBranch: dst, HeadCommit: f.head}, nil
}
func (f *fakeMR) Files(ctx context.Context, r MRRef) (json.RawMessage, error) {
	f.log("files")
	return json.RawMessage(`[]`), nil
}
func (f *fakeMR) Comments(ctx context.Context, r MRRef) (json.RawMessage, error) {
	f.log("comments")
	return json.RawMessage(`[]`), nil
}
func (f *fakeMR) Draft(ctx context.Context, r MRRef, body string, pos Position) (string, error) {
	if err := pos.Check(); err != nil {
		return "", err
	}
	f.log(fmt.Sprintf("draft %s %s:%d-%d %s %s..%s", body, pos.Path, pos.StartLine, pos.EndLine, pos.Side, short(pos.OldCommit), short(pos.NewCommit)))
	f.mu.Lock()
	f.seq++
	id := fmt.Sprintf("d%d", f.seq)
	f.drafts = append(f.drafts, MRDraft{ID: id, Body: body})
	hook := f.onDraft
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return id, nil
}
func (f *fakeMR) List(ctx context.Context, r MRRef) (MRListing, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return MRListing{
		Drafts: append([]MRDraft(nil), f.drafts...),
		Posted: append([]MRPosted(nil), f.posted...),
	}, nil
}
func (f *fakeMR) SentBody(body string) string { return strings.TrimSpace(body) }
func (f *fakeMR) DeleteDraft(ctx context.Context, r MRRef, id string) error {
	f.log("delete " + id)
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, d := range f.drafts {
		if d.ID == id {
			f.drafts = append(f.drafts[:i], f.drafts[i+1:]...)
			break
		}
	}
	return nil
}
func (f *fakeMR) Publish(ctx context.Context, r MRRef, body string) error {
	f.log("publish")
	f.mu.Lock()
	err := f.pubErr
	hook := f.onPublish
	if err == nil {
		f.drafts = nil
	}
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return err
}
func (f *fakeMR) Reply(ctx context.Context, r MRRef, thread, body string) (json.RawMessage, error) {
	f.log("reply " + thread)
	return json.RawMessage(`{}`), nil
}
func (f *fakeMR) Resolve(ctx context.Context, r MRRef, thread string, resolve bool) (json.RawMessage, error) {
	f.log(fmt.Sprintf("resolve %s %v", thread, resolve))
	return json.RawMessage(`{}`), nil
}
func (f *fakeMR) FileReview(ctx context.Context, r MRRef) (json.RawMessage, error) {
	f.log("file-review")
	return json.RawMessage(`{}`), nil
}
func (f *fakeMR) SetFileReview(ctx context.Context, r MRRef, files []string, viewed bool) (json.RawMessage, error) {
	f.log(fmt.Sprintf("set-file-review %v %v", files, viewed))
	return json.RawMessage(`{}`), nil
}

// Without an enabled backend every MR route is 404 and nothing is called.
func TestMRWithoutBackend(t *testing.T) {
	e := newTestEnv(t)
	routes := []struct{ method, path string }{
		{"GET", "/api/review/mr/get?mr=g/r!1"}, {"GET", "/api/review/mr/files?mr=g/r!1"},
		{"POST", "/api/review/mr/open"}, {"POST", "/api/review/mr/submit"},
		{"POST", "/api/review/mr/reply"}, {"POST", "/api/review/mr/resolve"}, {"POST", "/api/review/mr/file-review"},
	}
	body := map[string]any{"ws": e.ws.ID, "mr": "g/r!1", "thread": "t1", "body": "x", "files": []string{"a"}}
	check := func(label string) {
		for _, r := range routes {
			if code := e.do(t, r.method, r.path, body, nil); code != http.StatusNotFound {
				t.Errorf("%s %s %s: %d", label, r.method, r.path, code)
			}
		}
	}
	check("no backend")
	f := &fakeMR{}
	e.svc.MR = f
	check("switched off")
	if code := e.do(t, "POST", "/api/review/notes", map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": "src/app.go", "startLine": 1, "endLine": 1, "body": "x", "mr": "g/r!1"}, nil); code != http.StatusNotFound {
		t.Errorf("note on an MR while off: %d", code)
	}
	if len(f.calls) != 0 {
		t.Fatalf("backend called while off: %v", f.calls)
	}
	// Local notes and compare views work without it.
	if code := e.do(t, "POST", "/api/review/notes", map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": "src/app.go", "startLine": 1, "endLine": 1, "body": "x"}, nil); code != http.StatusCreated {
		t.Fatalf("local note: %d", code)
	}
	startControl(t, e.svc)
	err := control.Call(context.Background(), MethodOpen, OpenParams{CWD: e.repo, MR: "g/r!1"}, nil)
	if err == nil || !strings.Contains(err.Error(), "未启用") {
		t.Fatalf("control open MR while off: %v", err)
	}
}

func TestMRFlowThroughBackend(t *testing.T) {
	e := newTestEnv(t)
	f := &fakeMR{on: true}
	e.svc.MR = f
	run(t, e.repo, "remote", "add", "origin", "git@git.example.com:g/r.git")
	run(t, e.repo, "checkout", "-q", "-b", "feature")
	write(t, filepath.Join(e.repo, "src/app.go"), "package app\n\nfunc A() {}\nfunc B() {}\n")
	run(t, e.repo, "commit", "-q", "-am", "b")
	f.head = run(t, e.repo, "rev-parse", "HEAD")
	run(t, e.repo, "update-ref", "refs/remotes/origin/main", "main")

	var opened MROpened
	if code := e.do(t, "POST", "/api/review/mr/open", map[string]any{"ws": e.ws.ID, "mr": "g/r!9"}, &opened); code != 200 {
		t.Fatal(code)
	}
	if opened.Repo != e.repo || opened.Remote != "origin" || opened.NeedFetch || opened.Spec == nil || opened.Spec.Head != f.head || opened.Info.Title != "T" {
		t.Fatalf("%+v", opened)
	}
	var n Note
	e.do(t, "POST", "/api/review/notes", map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": "src/app.go", "ref": f.head, "startLine": 4, "endLine": 4, "body": "这行?", "mr": "g/r!9", "mrHead": f.head}, &n)
	if n.MR == nil || n.MR.URL != "mr:g/r!9" {
		t.Fatalf("note MR link: %+v", n.MR)
	}
	// The MR moved on: refused with 409 after only a get.
	head := f.head
	f.head = strings.Repeat("a", 40)
	before := len(f.calls)
	if code := e.do(t, "POST", "/api/review/mr/submit", map[string]any{"ws": e.ws.ID, "mr": "g/r!9", "head": head, "notes": []string{n.ID}}, nil); code != http.StatusConflict {
		t.Fatalf("moved MR: %d", code)
	}
	if len(f.calls) != before+1 || f.last() != "get" {
		t.Fatalf("only get may run: %v", f.calls[before:])
	}
	f.head = head
	if code := e.do(t, "POST", "/api/review/mr/submit", map[string]any{"ws": e.ws.ID, "mr": "g/r!9", "head": head, "notes": []string{n.ID}}, nil); code != 200 {
		t.Fatal(code)
	}
	if c := f.calls; !strings.HasPrefix(c[len(c)-3], "draft 这行? src/app.go:4-4 new ") || c[len(c)-2] != "get" || c[len(c)-1] != "publish" {
		t.Fatalf("%v", c[len(c)-4:])
	}
	if code := e.do(t, "POST", "/api/review/mr/resolve", map[string]any{"mr": "g/r!9", "thread": "t1", "resolved": true}, nil); code != 200 || f.last() != "resolve t1 true" {
		t.Fatalf("resolve: %d %s", code, f.last())
	}
	if code := e.do(t, "GET", "/api/review/mr/get?mr=bad", nil, nil); code != 400 {
		t.Fatalf("bad ref: %d", code)
	}

	// An Agent's review comment on the MR is a local draft.
	startControl(t, e.svc)
	t.Setenv("LOOM_RUN_ID", "run-mr")
	store.Create(model.Manifest{Version: 1, ID: "run-mr", Created: time.Now(), CWD: e.repo, WorkspaceID: e.ws.ID})
	calls := len(f.calls)
	var c Note
	if err := control.Call(context.Background(), MethodComment, CommentParams{CWD: e.repo, Repo: e.repo, MR: "g/r!9", Path: "src/app.go", StartLine: 3, Body: "改名"}, &c); err != nil {
		t.Fatal(err)
	}
	if c.MR == nil || c.MR.Published || c.MR.Head != head {
		t.Fatalf("%+v", c.MR)
	}
	for _, call := range f.calls[calls:] {
		if call != "get" {
			t.Fatalf("agent comment wrote to the MR: %v", f.calls[calls:])
		}
	}
}

func TestRemoteMatch(t *testing.T) {
	r := MRRef{Repo: "ad/acme"}
	for _, u := range []string{"git@git.example.com:ad/acme.git", "https://git.example.com/ad/acme", "ssh://git@other.example.com:29418/ad/acme.git", "https://u:p@git.example.com/AD/acme.git/"} {
		if !matchesMR(u, r) {
			t.Errorf("%s should match", u)
		}
	}
	for _, u := range []string{"git@git.example.com:ad/acme2.git", "git@git.example.com:x/ad/acme.git", "/local/ad/acme"} {
		if matchesMR(u, r) {
			t.Errorf("%s should not match", u)
		}
	}
	if h, p := RemoteRepo("ssh://git@Git.Example.com:29418/ad/acme.git"); h != "git.example.com" || p != "ad/acme" {
		t.Errorf("RemoteRepo: %q %q", h, p)
	}
	if h, _ := RemoteRepo("/local/ad/acme"); h != "" {
		t.Errorf("local path: %q", h)
	}
}

// startControl serves the review methods on the test's control socket.
func startControl(t *testing.T, s *Service) {
	t.Helper()
	c := control.NewServer()
	s.RegisterControl(c)
	path, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
}

// V-REV-05: no Loom client listening → exit status 3.
func TestControlOpenNeedsClient(t *testing.T) {
	e := newTestEnv(t)
	startControl(t, e.svc)
	ctx := context.Background()
	err := control.Call(ctx, MethodOpen, OpenParams{CWD: filepath.Join(e.repo, "src")}, nil)
	if control.ExitCode(err) != control.CodeDisconnected || !strings.Contains(err.Error(), "未连接") {
		t.Fatalf("%v", err)
	}
	if err := control.Call(ctx, MethodOpen, OpenParams{CWD: e.repo, Base: "-x"}, nil); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("bad ref: %v", err)
	}
	if err := control.Call(ctx, MethodOpen, OpenParams{CWD: filepath.Join(e.base, "home")}, nil); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("outside workspaces: %v", err)
	}

	// A page listening on the event stream gets the open request.
	resp, err := http.Get(e.srv.URL + "/api/review/events?ws=" + e.ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Scan() // ": ok"
	var res OpenResult
	if err := control.Call(ctx, MethodOpen, OpenParams{CWD: e.repo, Base: "main", Title: "审"}, &res); err != nil {
		t.Fatal(err)
	}
	var ev Event
	for sc.Scan() {
		if line, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
			json.Unmarshal([]byte(line), &ev)
			break
		}
	}
	if ev.Type != "open" || ev.Repo != e.repo || ev.Spec.Kind != KindBranch || ev.Title != "审" || res.WS != e.ws.ID {
		t.Fatalf("%+v %+v", ev, res)
	}
}
func TestControlReplyListComment(t *testing.T) {
	e := newTestEnv(t)
	startControl(t, e.svc)
	ctx := context.Background()
	t.Setenv("LOOM_RUN_ID", "run-1")
	store.Create(model.Manifest{Version: 1, ID: "run-1", Created: time.Now(), CWD: e.repo, Profile: model.Profile{Name: "dscc", Command: "dscc"}, WorkspaceID: e.ws.ID})

	n, err := e.svc.createNote(ctx, e.ws, e.repo, NewNote{Path: "src/app.go", StartLine: 1, EndLine: 1, Body: "?"}, AuthorUser, "")
	if err != nil {
		t.Fatal(err)
	}
	var replied []string // WF-08
	e.svc.OnAgentReply = func(run string, n Note) { replied = append(replied, run+" "+n.ID+" "+n.Path) }
	var got Note
	if err := control.Call(ctx, MethodReply, ReplyParams{ID: n.ID, Body: "答"}, &got); err != nil {
		t.Fatal(err)
	}
	last := got.Messages[len(got.Messages)-1]
	if last.Author != "agent:run-1" || last.CLIName != "dscc" || got.Status != StatusAnswered {
		t.Fatalf("%+v", got)
	}
	if len(replied) != 1 || replied[0] != "run-1 "+n.ID+" src/app.go" {
		t.Fatalf("OnAgentReply: %v", replied)
	}
	if err := control.Call(ctx, MethodReply, ReplyParams{ID: "0123456789abcdef-00000000", Body: "x"}, nil); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("unknown id: %v", err)
	}
	if err := control.Call(ctx, MethodReply, ReplyParams{ID: "../../x", Body: "x"}, nil); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("bad id: %v", err)
	}

	var c Note
	if err := control.Call(ctx, MethodComment, CommentParams{CWD: filepath.Join(e.repo, "src"), Path: "app.go", StartLine: 3, EndLine: 3, Body: "建议改名"}, &c); err != nil {
		t.Fatal(err)
	}
	if c.Path != "src/app.go" || c.From != "dscc (agent:run-1)" || c.Anchor.Selected != "func A() {}" || c.MR != nil {
		t.Fatalf("%+v", c)
	}
	if err := control.Call(ctx, MethodComment, CommentParams{CWD: e.repo, Path: "../outside", StartLine: 1, Body: "x"}, nil); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("outside: %v", err)
	}
	var list []Note
	if err := control.Call(ctx, MethodList, ListParams{CWD: e.repo, Open: true}, &list); err != nil || len(list) != 2 {
		t.Fatalf("%v %+v", err, list)
	}
}

func TestAgentCompare(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	commit := func(date, file string) string {
		write(t, filepath.Join(e.repo, file), date+"\n")
		run(t, e.repo, "add", "-A")
		cmd := []string{"-c", "user.name=t", "commit", "-q", "-m", file, "--date", date}
		t.Setenv("GIT_COMMITTER_DATE", date)
		run(t, e.repo, cmd...)
		return run(t, e.repo, "rev-parse", "HEAD")
	}
	before := commit("2026-01-01T00:00:00Z", "a.txt")
	commit("2026-06-01T00:00:00Z", "b.txt")
	start, _ := time.Parse(time.RFC3339, "2026-03-01T00:00:00Z")
	store.Create(model.Manifest{Version: 1, ID: "run-a", Created: start, CWD: e.repo})
	c, err := Resolve(ctx, e.repo, Spec{Kind: KindAgent, Run: "run-a"})
	if err != nil || c.Base != before || c.Inferred != "start" || !c.Uncommitted {
		t.Fatalf("%v %+v", err, c)
	}
	store.Create(model.Manifest{Version: 1, ID: "run-b", Created: time.Unix(1000, 0), CWD: e.repo})
	if c, _ = Resolve(ctx, e.repo, Spec{Kind: KindAgent, Run: "run-b"}); c.Inferred != "head" {
		t.Fatalf("%+v", c)
	}
	if _, err := Resolve(ctx, e.repo, Spec{Kind: KindAgent, Run: "../x"}); err == nil {
		t.Fatal("bad run accepted")
	}
	snap := model.Snapshot{Agents: []model.Agent{{Changes: []model.Change{{Path: filepath.Join(e.repo, "b.txt")}, {Path: "/elsewhere/x"}, {Path: filepath.Join(e.repo, "b.txt")}}}}}
	if p, _ := agentPaths(e.repo, "", snap); len(p) != 1 || p[0] != "b.txt" {
		t.Fatalf("%v", p)
	}
	c.Paths = []string{"b.txt"}
	write(t, filepath.Join(e.repo, "b.txt"), "x\n")
	write(t, filepath.Join(e.repo, "README.md"), "other\n")
	files, _, err := Files(ctx, c)
	if err != nil || len(files) != 1 || files[0].Path != "b.txt" {
		t.Fatalf("%v %+v", err, files)
	}
}

// RV-14: only a note written on this MR, on the version the MR diff shows
// (head for the new side, the merge base for the old side), is published.
// Every other note is refused before any write, with the reason; a batch
// with one such note writes nothing.
func TestMRPublishOnlyNotesOnTheMRVersion(t *testing.T) {
	e := newTestEnv(t)
	f := &fakeMR{on: true}
	e.svc.MR = f
	run(t, e.repo, "remote", "add", "origin", "git@git.example.com:g/r.git")
	run(t, e.repo, "update-ref", "refs/remotes/origin/main", "main")
	base := run(t, e.repo, "rev-parse", "main")
	run(t, e.repo, "checkout", "-q", "-b", "feature")
	write(t, filepath.Join(e.repo, "src/app.go"), "package app\n\nfunc A() {}\nfunc B() {}\n")
	run(t, e.repo, "commit", "-q", "-am", "b")
	oldHead := run(t, e.repo, "rev-parse", "HEAD")
	write(t, filepath.Join(e.repo, "src/app.go"), "package app\n\n// x\nfunc A() {}\nfunc B() {}\n")
	run(t, e.repo, "commit", "-q", "-am", "c")
	f.head = run(t, e.repo, "rev-parse", "HEAD")

	note := func(body string, extra map[string]any) string {
		t.Helper()
		in := map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": "src/app.go", "startLine": 4, "endLine": 4, "body": body}
		for k, v := range extra {
			in[k] = v
		}
		var n Note
		if code := e.do(t, "POST", "/api/review/notes", in, &n); code != http.StatusCreated {
			t.Fatalf("note %s: %d", body, code)
		}
		return n.ID
	}
	onHead := note("头上", map[string]any{"ref": f.head, "mr": "g/r!9", "mrHead": f.head})
	onBase := note("旧侧", map[string]any{"ref": base, "side": "old", "startLine": 1, "endLine": 1, "mr": "g/r!9", "mrHead": f.head})
	refused := map[string]string{
		"worktree":  note("这是啥？", map[string]any{"mr": "g/r!9", "mrHead": f.head}),
		"no MR":     note("私人提问", map[string]any{"ref": f.head}),
		"other MR":  note("别的 MR", map[string]any{"ref": f.head, "mr": "g/r!8", "mrHead": f.head}),
		"old head":  note("旧 head", map[string]any{"ref": oldHead, "mr": "g/r!9", "mrHead": oldHead}),
		"head, old": note("错侧", map[string]any{"ref": f.head, "side": "old", "startLine": 1, "endLine": 1, "mr": "g/r!9", "mrHead": f.head}),
	}
	writes := func() []string {
		f.mu.Lock()
		defer f.mu.Unlock()
		var out []string
		for _, c := range f.calls {
			if c != "get" {
				out = append(out, c)
			}
		}
		return out
	}
	for label, id := range refused {
		var res struct {
			Error string `json:"error"`
		}
		if code := e.do(t, "POST", "/api/review/mr/submit", map[string]any{"ws": e.ws.ID, "mr": "g/r!9", "head": f.head, "notes": []string{id}}, &res); code != http.StatusBadRequest {
			t.Errorf("%s: publish one %d", label, code)
		}
		if !strings.Contains(res.Error, "src/app.go") || !strings.Contains(res.Error, "不能发布") {
			t.Errorf("%s: reason %q", label, res.Error)
		}
		if code := e.do(t, "POST", "/api/review/mr/submit", map[string]any{"ws": e.ws.ID, "mr": "g/r!9", "head": f.head, "notes": []string{onHead, id}}, nil); code != http.StatusBadRequest {
			t.Errorf("%s: submit %d", label, code)
		}
	}
	if w := writes(); len(w) != 0 {
		t.Fatalf("refused notes reached the MR: %v", w)
	}
	if code := e.do(t, "POST", "/api/review/mr/submit", map[string]any{"ws": e.ws.ID, "mr": "g/r!9", "head": f.head, "notes": []string{onHead, onBase}}, nil); code != 200 {
		t.Fatalf("submit on the MR versions: %d", code)
	}
	pin := short(base) + ".." + short(f.head)
	if w := writes(); len(w) != 3 || w[0] != "draft 头上 src/app.go:4-4 new "+pin || w[1] != "draft 旧侧 src/app.go:1-1 old "+pin || w[2] != "publish" {
		t.Fatalf("writes: %v", w)
	}
}

func TestWithIdentityFastPathAndEdgeCases(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		identity string
		want     map[string]any
		exact    string
	}{
		{
			name:     "empty object",
			in:       `{}`,
			identity: "alice",
			exact:    `{"identity":"alice"}`,
		},
		{
			name:     "empty object with whitespace",
			in:       " { \n\t } ",
			identity: "alice",
			exact:    `{"identity":"alice"}`,
		},
		{
			name:     "normal object fast splice",
			in:       `{"id":1,"title":"hi"}`,
			identity: "alice",
			exact:    `{"id":1,"title":"hi","identity":"alice"}`,
		},
		{
			name:     "nested identity does not trigger false positive",
			in:       `{"nested":{"identity":"inner"},"arr":[{"identity":"x"}],"text":"\"identity\":1"}`,
			identity: "alice",
			exact:    `{"nested":{"identity":"inner"},"arr":[{"identity":"x"}],"text":"\"identity\":1","identity":"alice"}`,
		},
		{
			name:     "top-level identity replaced via fallback",
			in:       `{"a":1,"identity":"spoofed"}`,
			identity: "alice",
			want:     map[string]any{"a": float64(1), "identity": "alice"},
		},
		{
			name:     "unicode-escaped depth-1 identity replaced via fallback",
			in:       `{"a":1,"` + `\` + `u0069dentity":"spoofed"}`,
			identity: "alice",
			want:     map[string]any{"a": float64(1), "identity": "alice"},
		},
		{
			name:     "special chars escaped in identity",
			in:       `{"ok":true}`,
			identity: `a"b<c>`,
			want:     map[string]any{"ok": true, "identity": `a"b<c>`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := withIdentity(json.RawMessage(tc.in), tc.identity)
			if !json.Valid(got) {
				t.Fatalf("invalid JSON output: %s", got)
			}
			if tc.exact != "" && string(got) != tc.exact {
				t.Fatalf("got %s, want %s", got, tc.exact)
			}
			if tc.want != nil {
				var decoded map[string]any
				if err := json.Unmarshal(got, &decoded); err != nil {
					t.Fatalf("unmarshal failed: %v (%s)", err, got)
				}
				if len(decoded) != len(tc.want) {
					t.Fatalf("got %v, want %v", decoded, tc.want)
				}
				for k, v := range tc.want {
					if decoded[k] != v {
						t.Fatalf("key %q = %#v, want %#v (raw=%s)", k, decoded[k], v, got)
					}
				}
			}
		})
	}

	// Non-object and invalid payloads are returned unchanged.
	for _, unchanged := range []string{`[]`, `null`, `"str"`, `{bad`, ``} {
		got := withIdentity(json.RawMessage(unchanged), "alice")
		if string(got) != unchanged {
			t.Fatalf("withIdentity(%q) = %q, want unchanged", unchanged, got)
		}
	}

	// Verify hasTopLevelJSONKey is zero-alloc.
	sample := []byte(`{"nested":{"identity":"inner"},"arr":[1,2,3],"title":"ok"}`)
	allocs := testing.AllocsPerRun(100, func() {
		if hasTopLevelJSONKey(sample, "identity") {
			t.Fatal("unexpected match")
		}
	})
	if allocs != 0 {
		t.Fatalf("hasTopLevelJSONKey allocated %.1f times, want 0", allocs)
	}
}

func TestWriteRawJSONEdgeCases(t *testing.T) {
	rec := httptest.NewRecorder()
	writeRawJSON(rec, http.StatusOK, json.RawMessage("  {\"a\":1}\n "))
	if rec.Code != http.StatusOK || rec.Body.String() != "{\"a\":1}\n" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("valid object: code=%d ct=%q body=%q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}

	recEmpty := httptest.NewRecorder()
	writeRawJSON(recEmpty, http.StatusOK, nil)
	if recEmpty.Code != http.StatusOK || recEmpty.Body.String() != "null\n" {
		t.Fatalf("nil raw: code=%d body=%q", recEmpty.Code, recEmpty.Body.String())
	}

	recBlank := httptest.NewRecorder()
	writeRawJSON(recBlank, http.StatusOK, json.RawMessage("  \t\n "))
	if recBlank.Code != http.StatusOK || recBlank.Body.String() != "null\n" {
		t.Fatalf("blank raw: code=%d body=%q", recBlank.Code, recBlank.Body.String())
	}
}

func TestSubmitInvalidWSBeforeDuplicateNoteID(t *testing.T) {
	e := newTestEnv(t)
	e.svc.MR = &fakeMR{on: true}
	var res struct {
		Error string `json:"error"`
	}
	code := e.do(t, "POST", "/api/review/mr/submit", map[string]any{
		"ws":    "nonexistent-ws",
		"mr":    "g/r!9",
		"head":  strings.Repeat("a", 40),
		"notes": []string{"dup-id", "dup-id"},
	}, &res)
	if code != http.StatusNotFound {
		t.Fatalf("invalid WS with duplicate note IDs: code=%d err=%q; want 404 (not 400 duplicate)", code, res.Error)
	}
}

func TestMRSubmitValidatesPreconditionsBeforeSettlingDrafts(t *testing.T) {
	e := newTestEnv(t)
	f := &fakeMR{on: true}
	e.svc.MR = f
	run(t, e.repo, "remote", "add", "origin", "git@git.example.com:g/r.git")
	run(t, e.repo, "update-ref", "refs/remotes/origin/main", "main")
	run(t, e.repo, "checkout", "-q", "-b", "feature")
	write(t, filepath.Join(e.repo, "src/app.go"), "package app\n\nfunc A() {}\nfunc B() {}\n")
	run(t, e.repo, "commit", "-q", "-am", "feat")
	f.head = run(t, e.repo, "rev-parse", "HEAD")

	mkNote := func(body, mr string, line int) Note {
		t.Helper()
		var n Note
		if code := e.do(t, "POST", "/api/review/notes", map[string]any{
			"ws": e.ws.ID, "repo": e.repo, "path": "src/app.go", "ref": f.head,
			"startLine": line, "endLine": line, "body": body, "mr": mr, "mrHead": f.head,
		}, &n); code != http.StatusCreated {
			t.Fatalf("create note %s: %d", body, code)
		}
		return n
	}

	// (a) Cross-MR note with unsettled DraftID submitted against MR #2 must not clear DraftID or mark Published.
	nMR1 := mkNote("from mr1", "g/r!1", 3)
	if _, err := e.svc.Notes.SetMR(nMR1.ID, func(m *MRLink) { m.Draft, m.DraftID = true, "d-mr1" }); err != nil {
		t.Fatal(err)
	}
	// Even when MR #2 has a matching draft ID or a matching posted comment:
	f.drafts = []MRDraft{{ID: "d-mr1", Body: "unrelated"}}
	f.posted = []MRPosted{{Body: "from mr1", Inline: Inline{Path: "src/app.go", Side: SideNew, StartLine: 3, EndLine: 3}}}
	callsBefore := len(f.calls)
	if code := e.do(t, "POST", "/api/review/mr/submit", map[string]any{
		"ws": e.ws.ID, "mr": "g/r!2", "head": f.head, "notes": []string{nMR1.ID},
	}, nil); code != http.StatusBadRequest {
		t.Fatalf("cross-MR submit = %d, want 400", code)
	}
	gotMR1, err := e.svc.Notes.Get(nMR1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotMR1.MR == nil || !gotMR1.MR.Draft || gotMR1.MR.DraftID != "d-mr1" || gotMR1.MR.Published || gotMR1.MR.URL != "mr:g/r!1" {
		t.Fatalf("cross-MR submit mutated note state: %+v", gotMR1.MR)
	}
	for _, call := range f.calls[callsBefore:] {
		if call != "get" {
			t.Fatalf("cross-MR submit performed remote write: %v", f.calls[callsBefore:])
		}
	}

	// (b) Same-MR note with unsettled DraftID + foreign draft on MR -> 409 with zero DeleteDraft / SetMR writes.
	nMine := mkNote("mine", "g/r!9", 3)
	if _, err := e.svc.Notes.SetMR(nMine.ID, func(m *MRLink) { m.Draft, m.DraftID = true, "d-mine" }); err != nil {
		t.Fatal(err)
	}
	f.drafts = []MRDraft{{ID: "d-mine", Body: "mine"}, {ID: "d-web", Body: "web"}}
	f.posted = nil
	callsBefore = len(f.calls)
	if code := e.do(t, "POST", "/api/review/mr/submit", map[string]any{
		"ws": e.ws.ID, "mr": "g/r!9", "head": f.head, "notes": []string{nMine.ID},
	}, nil); code != http.StatusConflict {
		t.Fatalf("foreign draft submit = %d, want 409", code)
	}
	gotMine, _ := e.svc.Notes.Get(nMine.ID)
	if !gotMine.MR.Draft || gotMine.MR.DraftID != "d-mine" {
		t.Fatalf("foreign draft submit cleared local DraftID: %+v", gotMine.MR)
	}
	if len(f.drafts) != 2 {
		t.Fatalf("foreign draft submit deleted remote draft: %+v", f.drafts)
	}
	for _, call := range f.calls[callsBefore:] {
		if call != "get" {
			t.Fatalf("foreign draft submit wrote remotely: %v", f.calls[callsBefore:])
		}
	}

	// (c) Same-MR note #1 with unsettled DraftID paired with invalid note #2 -> 400 with zero writes.
	nOther := mkNote("other mr", "g/r!8", 4)
	f.drafts = []MRDraft{{ID: "d-mine", Body: "mine"}}
	callsBefore = len(f.calls)
	if code := e.do(t, "POST", "/api/review/mr/submit", map[string]any{
		"ws": e.ws.ID, "mr": "g/r!9", "head": f.head, "notes": []string{nMine.ID, nOther.ID},
	}, nil); code != http.StatusBadRequest {
		t.Fatalf("mixed valid+invalid batch = %d, want 400", code)
	}
	gotMine, _ = e.svc.Notes.Get(nMine.ID)
	if !gotMine.MR.Draft || gotMine.MR.DraftID != "d-mine" || len(f.drafts) != 1 {
		t.Fatalf("invalid batch mutated draft state: note=%+v remote=%+v", gotMine.MR, f.drafts)
	}
	for _, call := range f.calls[callsBefore:] {
		if call != "get" {
			t.Fatalf("invalid batch wrote remotely: %v", f.calls[callsBefore:])
		}
	}

	// (d) Valid settlement where note #1 was already posted and note #2 is drafted keeps batchPos aligned.
	nSecond := mkNote("second", "g/r!9", 4)
	f.drafts = nil
	f.posted = []MRPosted{{Body: "mine", Inline: Inline{Path: "src/app.go", Side: SideNew, StartLine: 3, EndLine: 3}}}
	var subRes submitResult
	if code := e.do(t, "POST", "/api/review/mr/submit", map[string]any{
		"ws": e.ws.ID, "mr": "g/r!9", "head": f.head, "notes": []string{nMine.ID, nSecond.ID},
	}, &subRes); code != http.StatusOK {
		t.Fatalf("partial already-posted submit = %d", code)
	}
	if len(subRes.Already) != 1 || subRes.Already[0] != nMine.ID || len(subRes.Published) != 1 || subRes.Published[0] != nSecond.ID {
		t.Fatalf("unexpected submitResult: %+v", subRes)
	}

	// (e) SetMR persistence failure during keep rolls back remote draft before Publish.
	nKeepErr := mkNote("keep err", "g/r!9", 3)
	f.drafts = nil
	f.posted = nil
	f.onDraft = func() { _ = e.svc.Notes.Delete(nKeepErr.ID) }
	if code := e.do(t, "POST", "/api/review/mr/submit", map[string]any{
		"ws": e.ws.ID, "mr": "g/r!9", "head": f.head, "notes": []string{nKeepErr.ID},
	}, nil); code == http.StatusOK {
		t.Fatalf("expected error when SetMR fails in keep, got 200")
	}
	f.onDraft = nil
	if len(f.drafts) != 0 {
		t.Fatalf("rollback did not remove remote draft after keep SetMR error: %+v", f.drafts)
	}

	// (f) SetMR persistence failure after Publish returns explicit error instead of 200.
	nPubErr := mkNote("pub save err", "g/r!9", 3)
	f.onPublish = func() { _ = e.svc.Notes.Delete(nPubErr.ID) }
	if code := e.do(t, "POST", "/api/review/mr/submit", map[string]any{
		"ws": e.ws.ID, "mr": "g/r!9", "head": f.head, "notes": []string{nPubErr.ID},
	}, nil); code == http.StatusOK {
		t.Fatalf("expected error when SetMR fails after Publish, got 200")
	}

	// (g) SetMR persistence failure inside afterPublishError (case posted) must not return 200.
	nAfterErr := mkNote("after pub err", "g/r!9", 4)
	f.pubErr = errors.New("network timeout")
	f.onPublish = func() {
		f.mu.Lock()
		f.drafts = nil
		f.posted = []MRPosted{{Body: "after pub err", Inline: Inline{Path: "src/app.go", Side: SideNew, StartLine: 4, EndLine: 4}}}
		f.mu.Unlock()
		_ = e.svc.Notes.Delete(nAfterErr.ID)
	}
	if code := e.do(t, "POST", "/api/review/mr/submit", map[string]any{
		"ws": e.ws.ID, "mr": "g/r!9", "head": f.head, "notes": []string{nAfterErr.ID},
	}, nil); code == http.StatusOK {
		t.Fatalf("expected error when SetMR fails in afterPublishError, got 200")
	}
	f.pubErr = nil
	f.onPublish = nil
}

func TestControlReplyWorkspaceIsolationAndNotifyWS(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()

	// Create a second isolated workspace wsB with its own repository repoB.
	repoB := newRepo(t, filepath.Join(e.base, "home/repos/other/main"))
	rootB, err := workspace.MakeRoot(repoB)
	if err != nil {
		t.Fatal(err)
	}
	wsB, err := workspacetest.Create(e.svc.WS, "wsB", []workspace.Root{rootB})
	if err != nil {
		t.Fatal(err)
	}
	startControl(t, e.svc)

	store.Create(model.Manifest{Version: 1, ID: "run-wsA", Created: time.Now(), CWD: e.repo, WorkspaceID: e.ws.ID})
	store.Create(model.Manifest{Version: 1, ID: "run-wsB", Created: time.Now(), CWD: repoB, WorkspaceID: wsB.ID})

	// Create and resolve a note in wsB.
	nB, err := e.svc.createNote(ctx, wsB, repoB, NewNote{Path: "src/app.go", StartLine: 1, EndLine: 1, Body: "secret in wsB"}, AuthorUser, "")
	if err != nil {
		t.Fatal(err)
	}
	resolved := true
	if _, err := e.svc.Notes.Update(nB.ID, Patch{Resolved: &resolved}); err != nil {
		t.Fatal(err)
	}

	chA, cancelA := e.svc.hub.subscribe(e.ws.ID)
	defer cancelA()
	chB, cancelB := e.svc.hub.subscribe(wsB.ID)
	defer cancelB()

	// Agent in wsA must be refused from replying to wsB's note and must not mutate it or emit SSE.
	t.Setenv("LOOM_RUN_ID", "run-wsA")
	var leaked Note
	err = control.Call(ctx, MethodReply, ReplyParams{ID: nB.ID, Body: "cross-ws"}, &leaked)
	if err == nil || control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("cross-workspace reply err = %v (code %d), want CodeFailed containing 不存在", err, control.ExitCode(err))
	}
	if leaked.ID != "" || len(leaked.Messages) != 0 {
		t.Fatalf("cross-workspace reply leaked note: %+v", leaked)
	}
	stored, err := e.svc.Notes.Get(nB.ID)
	if err != nil || len(stored.Messages) != 1 || stored.Status != StatusResolved || stored.Unread {
		t.Fatalf("cross-workspace reply mutated note: %+v %v", stored, err)
	}
	select {
	case ev := <-chA:
		t.Fatalf("unexpected wsA SSE event: %+v", ev)
	case ev := <-chB:
		t.Fatalf("unexpected wsB SSE event: %+v", ev)
	default:
	}

	// Missing run manifest must fail closed.
	t.Setenv("LOOM_RUN_ID", "run-missing")
	if err := control.Call(ctx, MethodReply, ReplyParams{ID: nB.ID, Body: "missing"}, nil); err == nil {
		t.Fatal("missing run manifest reply succeeded, want fail-closed error")
	}

	// Agent in wsB succeeds and notifies ONLY wsB with non-empty ev.WS.
	t.Setenv("LOOM_RUN_ID", "run-wsB")
	var okReply Note
	if err := control.Call(ctx, MethodReply, ReplyParams{ID: nB.ID, Body: "legit"}, &okReply); err != nil {
		t.Fatalf("same-workspace reply failed: %v", err)
	}
	select {
	case ev := <-chB:
		if ev.Type != "notes" || ev.WS != wsB.ID || ev.ID != nB.ID || ev.Change != "replied" {
			t.Fatalf("unexpected wsB SSE event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("missing wsB SSE event")
	}
	select {
	case ev := <-chA:
		t.Fatalf("wsB reply leaked SSE event to wsA: %+v", ev)
	default:
	}

	// Unbound caller resolves wsB and notifies only wsB (not wsA).
	t.Setenv("LOOM_RUN_ID", "")
	if err := control.Call(ctx, MethodReply, ReplyParams{ID: nB.ID, Body: "unbound"}, nil); err != nil {
		t.Fatalf("unbound reply failed: %v", err)
	}
	select {
	case ev := <-chB:
		if ev.WS != wsB.ID {
			t.Fatalf("unbound reply SSE WS = %q, want %q", ev.WS, wsB.ID)
		}
	case <-time.After(time.Second):
		t.Fatal("missing wsB SSE event for unbound reply")
	}
	select {
	case ev := <-chA:
		t.Fatalf("unbound reply leaked SSE event to wsA: %+v", ev)
	default:
	}
}

func TestControlOpenMRBoundWorkspaceDoesNotFallbackToFirstWorkspace(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	f := &fakeMR{on: true}
	e.svc.MR = f

	// First workspace (e.ws) has a repo with remote g/r so fallback to list[0] would match it.
	run(t, e.repo, "remote", "add", "origin", "git@git.example.com:g/r.git")
	f.head = run(t, e.repo, "rev-parse", "HEAD")

	// Second workspace (wsB) has a non-git WorkspaceKit root (so findWorkspace(run, wsBRoot) fails repoIn).
	wsBRoot := filepath.Join(e.base, "home/ws-b-non-git")
	if err := os.MkdirAll(wsBRoot, 0755); err != nil {
		t.Fatal(err)
	}
	rootB, err := workspace.MakeRoot(wsBRoot)
	if err != nil {
		t.Fatal(err)
	}
	wsB, err := workspacetest.Create(e.svc.WS, "wsB", []workspace.Root{rootB})
	if err != nil {
		t.Fatal(err)
	}

	var opened []Event
	e.svc.Open = func(_ context.Context, _ control.Request, ev Event) error {
		opened = append(opened, ev)
		return nil
	}
	startControl(t, e.svc)

	store.Create(model.Manifest{Version: 1, ID: "run-wsB-open", Created: time.Now(), CWD: wsBRoot, WorkspaceID: wsB.ID})
	t.Setenv("LOOM_RUN_ID", "run-wsB-open")

	var res OpenResult
	if err := control.Call(ctx, MethodOpen, OpenParams{CWD: wsBRoot, MR: "g/r!9"}, &res); err != nil {
		t.Fatalf("review.open --mr from bound non-git root failed: %v", err)
	}
	if res.WS != wsB.ID || res.Repo != "" {
		t.Fatalf("review.open --mr result = %+v, want WS=%s Repo=\"\" (must not fall back to list[0]=%s)", res, wsB.ID, e.ws.ID)
	}
	if len(opened) != 1 || opened[0].WS != wsB.ID || opened[0].Repo != "" {
		t.Fatalf("review.open --mr emitted event %+v, want WS=%s", opened, wsB.ID)
	}

	// Passing a foreign workspace's repo via --repo must be refused.
	if err := control.Call(ctx, MethodOpen, OpenParams{CWD: wsBRoot, Repo: e.repo, MR: "g/r!9"}, nil); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("foreign --repo err = %v (code %d), want CodeUsage", err, control.ExitCode(err))
	}

	// Missing run manifest must fail closed rather than falling back to list[0].
	t.Setenv("LOOM_RUN_ID", "run-does-not-exist")
	if err := control.Call(ctx, MethodOpen, OpenParams{CWD: wsBRoot, MR: "g/r!9"}, nil); err == nil {
		t.Fatal("missing run manifest open --mr succeeded, want fail-closed error")
	}
	if len(opened) != 1 {
		t.Fatalf("refused open calls emitted unexpected events: %+v", opened)
	}
}

func TestOpenMRSelectsSourceBranchWorktreeDespiteSameNamedTag(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	f := &fakeMR{on: true}
	e.svc.MR = f

	// Put main checkout in a directory named "main" (score 1) and add a worktree
	// checked out on "feature" with a same-named tag "feature" (must still score 2).
	mainCheckout := newRepo(t, filepath.Join(e.base, "home/ws-mr/main"))
	run(t, mainCheckout, "remote", "add", "origin", "git@git.example.com:g/r.git")
	run(t, mainCheckout, "update-ref", "refs/remotes/origin/main", "main")
	wt := filepath.Join(e.base, "home/ws-mr/wt-feature")
	run(t, mainCheckout, "worktree", "add", "-q", "-b", "feature", wt)
	write(t, filepath.Join(wt, "src/app.go"), "package app\n\nfunc A() {}\nfunc B() {}\n")
	run(t, wt, "commit", "-q", "-am", "feature change")
	run(t, wt, "tag", "feature")
	f.head = run(t, wt, "rev-parse", "HEAD")

	rMain, err := workspace.MakeRoot(mainCheckout)
	if err != nil {
		t.Fatal(err)
	}
	rWT, err := workspace.MakeRoot(wt)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := workspacetest.Create(e.svc.WS, "mr-tag", []workspace.Root{rMain, rWT})
	if err != nil {
		t.Fatal(err)
	}
	opened, err := e.svc.openMR(ctx, ws, MRRef{Repo: "g/r", Number: 12, URL: "mr:g/r!12"}, "", false)
	if err != nil {
		t.Fatalf("openMR: %v", err)
	}
	if opened.Repo != wt {
		t.Fatalf("openMR selected %q, want feature worktree %q (main=%q)", opened.Repo, wt, mainCheckout)
	}
}

// Regression for review-compare-explicit-base-and-mr-tag-shadow:
// when MRInfo.BaseCommit is empty, openMR and checkNoteOnMRCached must qualify
// the fallback target branch as refs/remotes/<remote>/<target> so a same-named
// tag or local branch cannot shadow it or suppress NeedFetch.
func TestOpenMRAndSubmitIgnoreTagAndLocalBranchShadowingTarget(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	f := &fakeMR{on: true}
	e.svc.MR = f

	run(t, e.repo, "remote", "add", "origin", "git@git.example.com:g/r.git")
	oldMain := run(t, e.repo, "rev-parse", "HEAD")
	write(t, filepath.Join(e.repo, "README.md"), "new main\n")
	run(t, e.repo, "add", "README.md")
	run(t, e.repo, "commit", "-q", "-m", "advance main")
	newMain := run(t, e.repo, "rev-parse", "HEAD")

	run(t, e.repo, "checkout", "-q", "-b", "feature", newMain)
	write(t, filepath.Join(e.repo, "src/app.go"), "package app\n\nfunc A() {}\nfunc B() {}\n")
	run(t, e.repo, "commit", "-q", "-am", "feature change")
	f.head = run(t, e.repo, "rev-parse", "HEAD")

	// Shadow "origin/main" with both a tag and a local branch at oldMain while
	// refs/remotes/origin/main does NOT exist yet. openMR must report NeedFetch.
	run(t, e.repo, "tag", "origin/main", oldMain)
	run(t, e.repo, "branch", "origin/main", oldMain)
	opened, err := e.svc.openMR(ctx, e.ws, MRRef{Repo: "g/r", Number: 15, URL: "mr:g/r!15"}, e.repo, false)
	if err != nil {
		t.Fatalf("openMR before remote ref exists: %v", err)
	}
	if !opened.NeedFetch || opened.Spec != nil {
		t.Fatalf("openMR suppressed NeedFetch via tag/local shadow: %+v", opened)
	}

	// Now populate refs/remotes/origin/main at newMain while keeping both shadows at oldMain.
	run(t, e.repo, "update-ref", "refs/remotes/origin/main", newMain)
	opened, err = e.svc.openMR(ctx, e.ws, MRRef{Repo: "g/r", Number: 15, URL: "mr:g/r!15"}, e.repo, false)
	if err != nil {
		t.Fatalf("openMR with remote ref: %v", err)
	}
	if opened.NeedFetch || opened.Spec == nil || opened.Spec.Base != "refs/remotes/origin/main" {
		t.Fatalf("openMR = %+v, want NeedFetch=false Spec.Base=refs/remotes/origin/main", opened)
	}
	c, err := Resolve(ctx, e.repo, *opened.Spec)
	if err != nil || c.Base != newMain || c.Head != f.head {
		t.Fatalf("Resolve(MR Spec) = %+v err=%v, want Base=%s Head=%s (shadow=%s)", c, err, newMain, f.head, oldMain)
	}

	// checkNoteOnMR must also resolve the MR base to refs/remotes/origin/main (newMain),
	// not refs/tags/origin/main or refs/heads/origin/main (oldMain).
	pos, err := checkNoteOnMR(ctx, Note{
		Repo: e.repo, Path: "src/app.go", Side: SideOld, StartLine: 1, EndLine: 1,
		Ref: newMain, MR: &MRLink{URL: "mr:g/r!15"},
	}, MRRef{Repo: "g/r", Number: 15, URL: "mr:g/r!15"}, MRInfo{
		SourceBranch: "feature", TargetBranch: "main", HeadCommit: f.head,
	})
	if err != nil {
		t.Fatalf("checkNoteOnMR with shadowed origin/main: %v", err)
	}
	if pos.OldCommit != newMain || pos.NewCommit != f.head {
		t.Fatalf("checkNoteOnMR position = %+v, want OldCommit=%s NewCommit=%s", pos, newMain, f.head)
	}
}

func TestControlCallerWorkspacesIsolation(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	f := &fakeMR{on: true}
	e.svc.MR = f

	// Second workspace sharing e.repo (Shared Project) and third isolated workspace wsB.
	rootA, err := workspace.MakeRoot(e.repo)
	if err != nil {
		t.Fatal(err)
	}
	wsA2, err := workspacetest.Create(e.svc.WS, "wsA-shared", []workspace.Root{rootA})
	if err != nil {
		t.Fatal(err)
	}
	repoB := newRepo(t, filepath.Join(e.base, "home/repos/other/main"))
	rootB, err := workspace.MakeRoot(repoB)
	if err != nil {
		t.Fatal(err)
	}
	wsB, err := workspacetest.Create(e.svc.WS, "wsB", []workspace.Root{rootB})
	if err != nil {
		t.Fatal(err)
	}
	outsideDir := filepath.Join(e.base, "home/outside")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}

	run(t, e.repo, "remote", "add", "origin", "git@git.example.com:g/rA.git")
	run(t, repoB, "remote", "add", "origin", "git@git.example.com:g/rB.git")
	f.head = run(t, repoB, "rev-parse", "HEAD")

	nA, err := e.svc.createNote(ctx, e.ws, e.repo, NewNote{Path: "src/app.go", StartLine: 1, EndLine: 1, Body: "note in wsA"}, AuthorUser, "")
	if err != nil {
		t.Fatal(err)
	}
	nB, err := e.svc.createNote(ctx, wsB, repoB, NewNote{Path: "src/app.go", StartLine: 1, EndLine: 1, Body: "note in wsB"}, AuthorUser, "")
	if err != nil {
		t.Fatal(err)
	}

	var opened []Event
	e.svc.Open = func(_ context.Context, _ control.Request, ev Event) error {
		opened = append(opened, ev)
		return nil
	}

	var (
		scopeIDs   []string
		scopeBound bool
		scopeErr   error
	)
	e.svc.CallerWorkspaces = func(_ context.Context, _ control.Request) ([]string, bool, error) {
		return scopeIDs, scopeBound, scopeErr
	}
	startControl(t, e.svc)
	t.Setenv("LOOM_RUN_ID", "")

	// 1. Bound caller scoped to [wsA, wsA2] (e.g., standalone task in Shared Project):
	//    foreign wsB is rejected across list, open (repo & MR+fetch), and reply.
	scopeIDs, scopeBound, scopeErr = []string{e.ws.ID, wsA2.ID}, true, nil

	var list []Note
	if err := control.Call(ctx, MethodList, ListParams{CWD: e.repo, Repo: repoB}, &list); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("cross-ws review.list err = %v (code %d), want CodeUsage", err, control.ExitCode(err))
	}
	if err := control.Call(ctx, MethodList, ListParams{CWD: e.repo}, &list); err != nil || len(list) != 1 || list[0].ID != nA.ID {
		t.Fatalf("same-ws review.list = (%+v, %v), want [%s]", list, err, nA.ID)
	}

	if err := control.Call(ctx, MethodOpen, OpenParams{CWD: e.repo, Repo: repoB}, nil); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("cross-ws review.open err = %v (code %d), want CodeUsage", err, control.ExitCode(err))
	}
	if err := control.Call(ctx, MethodOpen, OpenParams{CWD: e.repo, Repo: repoB, MR: "g/rB!7", Fetch: true}, nil); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("cross-ws review.open --mr err = %v (code %d), want CodeUsage", err, control.ExitCode(err))
	}
	if len(opened) != 0 {
		t.Fatalf("rejected cross-ws review.open emitted events: %+v", opened)
	}
	var openRes OpenResult
	if err := control.Call(ctx, MethodOpen, OpenParams{CWD: e.repo}, &openRes); err != nil || openRes.WS != e.ws.ID {
		t.Fatalf("same-ws review.open = (%+v, %v), want WS=%s", openRes, err, e.ws.ID)
	}

	chB, cancelB := e.svc.hub.subscribe(wsB.ID)
	defer cancelB()
	if err := control.Call(ctx, MethodReply, ReplyParams{ID: nB.ID, Body: "injected"}, nil); control.ExitCode(err) != control.CodeFailed {
		t.Fatalf("cross-ws review.reply err = %v (code %d), want CodeFailed", err, control.ExitCode(err))
	}
	if stored, err := e.svc.Notes.Get(nB.ID); err != nil || len(stored.Messages) != 1 {
		t.Fatalf("cross-ws review.reply mutated noteB: %+v %v", stored, err)
	}
	select {
	case ev := <-chB:
		t.Fatalf("cross-ws review.reply emitted SSE to wsB: %+v", ev)
	default:
	}
	if err := control.Call(ctx, MethodReply, ReplyParams{ID: nA.ID, Body: "ok-in-wsA"}, nil); err != nil {
		t.Fatalf("same-ws review.reply failed: %v", err)
	}

	// 2. Bound caller scoped to [wsB] opening MR from outsideDir must NOT fall back to list[0] (e.ws).
	scopeIDs, scopeBound, scopeErr = []string{wsB.ID}, true, nil
	openRes = OpenResult{}
	if err := control.Call(ctx, MethodOpen, OpenParams{CWD: outsideDir, MR: "g/rA!9"}, &openRes); err != nil {
		t.Fatalf("bound wsB MR open from outsideDir failed: %v", err)
	}
	if openRes.WS != wsB.ID || openRes.Repo != "" {
		t.Fatalf("bound wsB MR open = %+v, want WS=%s Repo='' (must not fall back to list[0])", openRes, wsB.ID)
	}

	// 3. Fail-closed error from CallerWorkspaces rejects list, open, and reply.
	scopeIDs, scopeBound, scopeErr = nil, true, &control.Error{Msg: "Agent 调用方没有可信的工作区绑定", Code: control.CodeFailed}
	if err := control.Call(ctx, MethodList, ListParams{CWD: e.repo}, nil); control.ExitCode(err) != control.CodeFailed {
		t.Fatalf("unbound agent list = %v, want CodeFailed", err)
	}
	if err := control.Call(ctx, MethodOpen, OpenParams{CWD: e.repo}, nil); control.ExitCode(err) != control.CodeFailed {
		t.Fatalf("unbound agent open = %v, want CodeFailed", err)
	}
	if err := control.Call(ctx, MethodReply, ReplyParams{ID: nA.ID, Body: "nope"}, nil); control.ExitCode(err) != control.CodeFailed {
		t.Fatalf("unbound agent reply = %v, want CodeFailed", err)
	}

	// 4. Plain user caller (bound=false) remains unrestricted across workspaces.
	scopeIDs, scopeBound, scopeErr = nil, false, nil
	list = nil
	if err := control.Call(ctx, MethodList, ListParams{CWD: e.repo, Repo: repoB}, &list); err != nil || len(list) != 1 || list[0].ID != nB.ID {
		t.Fatalf("plain user review.list(repoB) = (%+v, %v), want [%s]", list, err, nB.ID)
	}
	if err := control.Call(ctx, MethodReply, ReplyParams{ID: nB.ID, Body: "user-ok"}, nil); err != nil {
		t.Fatalf("plain user review.reply(noteB) failed: %v", err)
	}

	// 5. Even without CallerWorkspaces wired, req.Agent=true with no run fails closed.
	e.svc.CallerWorkspaces = nil
	if _, err := e.svc.ctlList(ctx, control.Request{Agent: true}, ListParams{CWD: e.repo}); control.ExitCode(err) != control.CodeFailed {
		t.Fatalf("unwired Agent ctlList = %v, want CodeFailed", err)
	}
	if _, err := e.svc.ctlOpen(ctx, control.Request{Agent: true}, OpenParams{CWD: e.repo}); control.ExitCode(err) != control.CodeFailed {
		t.Fatalf("unwired Agent ctlOpen = %v, want CodeFailed", err)
	}
}

func initBareRemote(t *testing.T, base string) (bare, seed, c1 string) {
	t.Helper()
	bare = filepath.Join(base, "remote.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, bare, "init", "-q", "--bare", "-b", "main")
	seed = newRepo(t, filepath.Join(base, "seed"))
	c1 = run(t, seed, "rev-parse", "HEAD")
	run(t, seed, "remote", "add", "origin", bare)
	run(t, seed, "push", "-q", "origin", "main")
	run(t, seed, "checkout", "-q", "-b", "feature")
	run(t, seed, "push", "-q", "origin", "feature")
	run(t, seed, "checkout", "-q", "main")
	return bare, seed, c1
}

// Regression for review-fetchmr-unqualified-branch-tag-shadow:
// when the remote has tags with the same name as the MR source and target
// branches, fetchMR must use explicit +refs/heads/<b>:refs/remotes/<remote>/<b>
// refspecs so remote tags cannot shadow branch heads or leave NeedFetch stuck.
func TestFetchMRAndOpenMRIgnoreSameNamedRemoteTags(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	bare, seed, c1 := initBareRemote(t, e.base)

	local := filepath.Join(e.base, "home/repos/fetch-tag/main")
	run(t, e.base, "clone", "-q", bare, local)
	run(t, local, "remote", "set-url", "origin", "git@git.example.com:g/r.git")
	run(t, local, "config", "url."+bare+".insteadOf", "git@git.example.com:g/r.git")

	root, err := workspace.MakeRoot(local)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := workspacetest.Create(e.svc.WS, "ws-fetch-tag", []workspace.Root{root})
	if err != nil {
		t.Fatal(err)
	}

	// Create remote tags refs/tags/main and refs/tags/feature pinned at stale C1,
	// then advance refs/heads/main -> C2 and refs/heads/feature -> C3.
	run(t, seed, "tag", "main", c1)
	run(t, seed, "tag", "feature", c1)
	run(t, seed, "push", "-q", "origin", "refs/tags/main", "refs/tags/feature")

	write(t, filepath.Join(seed, "README.md"), "target v2\n")
	run(t, seed, "commit", "-q", "-am", "advance target main")
	c2 := run(t, seed, "rev-parse", "HEAD")
	run(t, seed, "push", "-q", "origin", "refs/heads/main:refs/heads/main")

	run(t, seed, "checkout", "-q", "-B", "feature", "refs/heads/feature")
	run(t, seed, "merge", "-q", "--ff-only", "refs/heads/main")
	write(t, filepath.Join(seed, "src/app.go"), "package app\n\nfunc A() {}\nfunc NewMR() {}\n")
	run(t, seed, "commit", "-q", "-am", "advance source feature")
	c3 := run(t, seed, "rev-parse", "HEAD")
	run(t, seed, "push", "-q", "origin", "refs/heads/feature:refs/heads/feature")

	f := &fakeMR{on: true, head: c3, sourceBranch: "feature", targetBranch: "main"}
	e.svc.MR = f
	ref := MRRef{Repo: "g/r", Number: 21, URL: "mr:g/r!21"}

	// Before fetch, C3 is absent locally so openMR reports NeedFetch.
	before, err := e.svc.openMR(ctx, ws, ref, local, false)
	if err != nil {
		t.Fatalf("openMR(fetch=false): %v", err)
	}
	if !before.NeedFetch || before.Spec != nil {
		t.Fatalf("openMR(fetch=false) = %+v, want NeedFetch=true Spec=nil", before)
	}

	// With fetch=true, fetchMR must fetch C2/C3 and update refs/remotes/origin/{main,feature}
	// despite the same-named remote tags at C1.
	opened, err := e.svc.openMR(ctx, ws, ref, local, true)
	if err != nil {
		t.Fatalf("openMR(fetch=true): %v", err)
	}
	if !opened.Fetched || opened.NeedFetch || opened.Spec == nil {
		t.Fatalf("openMR(fetch=true) = %+v, want Fetched=true NeedFetch=false Spec!=nil", opened)
	}
	if opened.Spec.Base != "refs/remotes/origin/main" || opened.Spec.Head != c3 {
		t.Fatalf("openMR Spec = %+v, want Base=refs/remotes/origin/main Head=%s", opened.Spec, c3)
	}
	if got := run(t, local, "rev-parse", "refs/remotes/origin/main"); got != c2 {
		t.Fatalf("refs/remotes/origin/main = %s, want %s (stale tag=%s)", got, c2, c1)
	}
	if got := run(t, local, "rev-parse", "refs/remotes/origin/feature"); got != c3 {
		t.Fatalf("refs/remotes/origin/feature = %s, want %s (stale tag=%s)", got, c3, c1)
	}
	if got := run(t, local, "rev-parse", "refs/heads/main"); got != c1 {
		t.Fatalf("local refs/heads/main mutated to %s, want untouched %s", got, c1)
	}
	if tags := run(t, local, "tag", "-l"); tags != "" {
		t.Fatalf("fetchMR unexpectedly imported tags: %q", tags)
	}

	resolved, err := Resolve(ctx, local, *opened.Spec)
	if err != nil || resolved.Base != c2 || resolved.Head != c3 {
		t.Fatalf("Resolve(Spec) = %+v err=%v, want Base=%s Head=%s", resolved, err, c2, c3)
	}

	// checkNoteOnMR must validate old-side notes against C2 (fetched target branch), not C1 (stale tag).
	info := MRInfo{SourceBranch: "feature", TargetBranch: "main", HeadCommit: c3}
	pos, err := checkNoteOnMR(ctx, Note{
		Repo: local, Path: "src/app.go", Side: SideOld, StartLine: 1, EndLine: 1,
		Ref: c2, MR: &MRLink{URL: ref.URL},
	}, ref, info)
	if err != nil || pos.OldCommit != c2 || pos.NewCommit != c3 {
		t.Fatalf("checkNoteOnMR on C2 = (%+v, %v), want Old=%s New=%s", pos, err, c2, c3)
	}
	if _, err := checkNoteOnMR(ctx, Note{
		Repo: local, Path: "src/app.go", Side: SideOld, StartLine: 1, EndLine: 1,
		Ref: c1, MR: &MRLink{URL: ref.URL},
	}, ref, info); err == nil {
		t.Fatalf("checkNoteOnMR unexpectedly accepted note on stale tag commit %s", c1)
	}
}

func TestFetchMRForcePushedSourceBranch(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	bare, seed, c1 := initBareRemote(t, e.base)

	// Push an initial commit C_old onto feature so the local clone already tracks it.
	run(t, seed, "checkout", "-q", "feature")
	write(t, filepath.Join(seed, "src/app.go"), "package app\n\nfunc Old() {}\n")
	run(t, seed, "commit", "-q", "-am", "feature v1")
	cOld := run(t, seed, "rev-parse", "HEAD")
	run(t, seed, "push", "-q", "origin", "feature")

	local := filepath.Join(e.base, "home/repos/fetch-force/main")
	run(t, e.base, "clone", "-q", bare, local)
	run(t, local, "fetch", "-q", "origin", "feature")
	run(t, local, "remote", "set-url", "origin", "git@git.example.com:g/r.git")
	run(t, local, "config", "url."+bare+".insteadOf", "git@git.example.com:g/r.git")
	if got := run(t, local, "rev-parse", "refs/remotes/origin/feature"); got != cOld {
		t.Fatalf("initial refs/remotes/origin/feature = %s, want %s", got, cOld)
	}

	root, err := workspace.MakeRoot(local)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := workspacetest.Create(e.svc.WS, "ws-fetch-force", []workspace.Root{root})
	if err != nil {
		t.Fatal(err)
	}

	// Force-push rewritten non-fast-forward history onto feature (and add a same-named tag at cOld).
	run(t, seed, "tag", "feature", cOld)
	run(t, seed, "push", "-q", "origin", "refs/tags/feature")
	run(t, seed, "reset", "-q", "--hard", c1)
	write(t, filepath.Join(seed, "src/app.go"), "package app\n\nfunc Rewritten() {}\n")
	run(t, seed, "commit", "-q", "-am", "feature rewritten")
	cForce := run(t, seed, "rev-parse", "HEAD")
	run(t, seed, "push", "-q", "--force", "origin", "refs/heads/feature:refs/heads/feature")

	f := &fakeMR{on: true, head: cForce, sourceBranch: "feature", targetBranch: "main"}
	e.svc.MR = f
	ref := MRRef{Repo: "g/r", Number: 22, URL: "mr:g/r!22"}

	opened, err := e.svc.openMR(ctx, ws, ref, local, true)
	if err != nil {
		t.Fatalf("openMR(fetch=true) on force-pushed branch failed: %v", err)
	}
	if !opened.Fetched || opened.NeedFetch || opened.Spec == nil || opened.Spec.Head != cForce {
		t.Fatalf("openMR(fetch=true) = %+v, want Fetched=true NeedFetch=false Head=%s", opened, cForce)
	}
	if got := run(t, local, "rev-parse", "refs/remotes/origin/feature"); got != cForce {
		t.Fatalf("refs/remotes/origin/feature = %s, want force-updated %s", got, cForce)
	}
}

func TestFetchMRSingleBranchCloneAndNonOriginRemote(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	bare, seed, c1 := initBareRemote(t, e.base)

	// Add a third branch "other" so a --single-branch clone tracks only "other",
	// with neither refs/remotes/<remote>/main nor refs/remotes/<remote>/feature.
	run(t, seed, "checkout", "-q", "-b", "other", c1)
	write(t, filepath.Join(seed, "other.txt"), "other\n")
	run(t, seed, "add", "other.txt")
	run(t, seed, "commit", "-q", "-m", "other branch")
	cOther := run(t, seed, "rev-parse", "HEAD")
	run(t, seed, "push", "-q", "origin", "other")

	run(t, seed, "checkout", "-q", "main")
	write(t, filepath.Join(seed, "README.md"), "main v2\n")
	run(t, seed, "commit", "-q", "-am", "main v2")
	cMain := run(t, seed, "rev-parse", "HEAD")
	run(t, seed, "push", "-q", "origin", "main")

	run(t, seed, "checkout", "-q", "feature")
	run(t, seed, "merge", "-q", "--ff-only", "main")
	write(t, filepath.Join(seed, "src/app.go"), "package app\n\nfunc SingleBranch() {}\n")
	run(t, seed, "commit", "-q", "-am", "feature v2")
	cFeat := run(t, seed, "rev-parse", "HEAD")
	run(t, seed, "push", "-q", "origin", "feature")

	local := filepath.Join(e.base, "home/repos/fetch-single/main")
	run(t, e.base, "clone", "-q", "--single-branch", "--branch", "other", bare, local)
	run(t, local, "remote", "rename", "origin", "upstream")
	run(t, local, "remote", "set-url", "upstream", "git@git.example.com:g/r.git")
	run(t, local, "config", "url."+bare+".insteadOf", "git@git.example.com:g/r.git")

	root, err := workspace.MakeRoot(local)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := workspacetest.Create(e.svc.WS, "ws-fetch-single", []workspace.Root{root})
	if err != nil {
		t.Fatal(err)
	}

	f := &fakeMR{on: true, head: cFeat, sourceBranch: "feature", targetBranch: "main"}
	e.svc.MR = f
	ref := MRRef{Repo: "g/r", Number: 23, URL: "mr:g/r!23"}

	opened, err := e.svc.openMR(ctx, ws, ref, local, true)
	if err != nil {
		t.Fatalf("openMR(fetch=true) on --single-branch clone failed: %v", err)
	}
	if !opened.Fetched || opened.NeedFetch || opened.Remote != "upstream" || opened.Spec == nil {
		t.Fatalf("openMR(fetch=true) = %+v, want Fetched=true NeedFetch=false Remote=upstream Spec!=nil", opened)
	}
	if opened.Spec.Base != "refs/remotes/upstream/main" || opened.Spec.Head != cFeat {
		t.Fatalf("openMR Spec = %+v, want Base=refs/remotes/upstream/main Head=%s", opened.Spec, cFeat)
	}
	if got := run(t, local, "rev-parse", "refs/remotes/upstream/main"); got != cMain {
		t.Fatalf("refs/remotes/upstream/main = %s, want %s", got, cMain)
	}
	if got := run(t, local, "rev-parse", "refs/remotes/upstream/feature"); got != cFeat {
		t.Fatalf("refs/remotes/upstream/feature = %s, want %s", got, cFeat)
	}
	if got := run(t, local, "rev-parse", "refs/remotes/upstream/other"); got != cOther {
		t.Fatalf("refs/remotes/upstream/other = %s, want untouched %s", got, cOther)
	}
}

func TestFetchMRDeduplicatesIdenticalBranchesAndRejectsInvalid(t *testing.T) {
	base := isolate(t)
	ctx := context.Background()
	bare, seed, _ := initBareRemote(t, base)

	local := filepath.Join(base, "home/repos/fetch-dedup/main")
	run(t, base, "clone", "-q", bare, local)

	write(t, filepath.Join(seed, "README.md"), "dedup v2\n")
	run(t, seed, "commit", "-q", "-am", "main v2")
	c2 := run(t, seed, "rev-parse", "HEAD")
	run(t, seed, "push", "-q", "origin", "main")

	// Identical source and target branches are deduplicated into a single refspec.
	if err := fetchMR(ctx, local, "origin", MRInfo{SourceBranch: "main", TargetBranch: "main"}); err != nil {
		t.Fatalf("fetchMR with identical source/target failed: %v", err)
	}
	if got := run(t, local, "rev-parse", "refs/remotes/origin/main"); got != c2 {
		t.Fatalf("refs/remotes/origin/main = %s, want %s", got, c2)
	}

	// Empty branches return ErrInvalid.
	if err := fetchMR(ctx, local, "origin", MRInfo{}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "没有分支") {
		t.Fatalf("fetchMR empty branches = %v, want ErrInvalid mentioning 没有分支", err)
	}

	// Invalid branch names (option injection, refspec separator, range) are rejected before git fetch.
	for _, bad := range []string{"-bad", "a:b", "a..b"} {
		if err := fetchMR(ctx, local, "origin", MRInfo{SourceBranch: bad, TargetBranch: "main"}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "不合法") {
			t.Fatalf("fetchMR bad branch %q = %v, want ErrInvalid mentioning 不合法", bad, err)
		}
	}
}
