package review

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/control"
)

// fakeMR is an in-memory MRBackend: refs are "g/r!<n>", the head is set by
// the test, every call is logged.
type fakeMR struct {
	mu     sync.Mutex
	on     bool
	head   string
	calls  []string
	drafts []MRDraft // the account's drafts on the MR
	seq    int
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
	return json.RawMessage(`{}`), MRInfo{Title: "T", SourceBranch: "feature", TargetBranch: "main", HeadCommit: f.head}, nil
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
	defer f.mu.Unlock()
	f.seq++
	id := fmt.Sprintf("d%d", f.seq)
	f.drafts = append(f.drafts, MRDraft{ID: id, Body: body})
	return id, nil
}
func (f *fakeMR) List(ctx context.Context, r MRRef) (MRListing, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return MRListing{Drafts: append([]MRDraft(nil), f.drafts...)}, nil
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
	f.drafts = nil
	f.mu.Unlock()
	return nil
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
