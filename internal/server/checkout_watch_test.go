package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// claudeRec is one native Claude record at t.
func claudeRec(t time.Time, typ string, content any) string {
	b, _ := json.Marshal(map[string]any{"type": typ, "uuid": typ + t.Format("150405.000000000"), "timestamp": t.UTC().Format(time.RFC3339Nano),
		"message": map[string]any{"role": typ, "content": content}})
	return string(b)
}

func toolUse(t time.Time, id, name string, input map[string]any) string {
	return claudeRec(t, "assistant", []any{map[string]any{"type": "tool_use", "id": id, "name": name, "input": input}})
}

func toolResult(t time.Time, id string) string {
	return claudeRec(t, "user", []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": "ok"}})
}

func gitAt(t *testing.T, dir string, at time.Time, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	cmd.Dir = dir
	date := at.Format(time.RFC3339)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// FT33-03/FT33-04: in one checkout, A's commit that took B's edited file
// (not the one B had committed itself before) tells both (after a failed first read of the commit, with nothing left
// pending); A's branch switch and stash tell B but not A; a reset nobody was
// working at is 「执行者未知」 for everyone; a commit nobody can be named for
// says nothing.
func TestCheckoutNotices(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	repo := filepath.Join(e.home, "repo")
	link := filepath.Join(e.home, "link")
	if err := os.MkdirAll(repo, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	shared := "h [1]*.go"
	gitAt(t, repo, ago(time.Hour), "init", "-q", "-b", "main")
	for _, f := range []string{shared, "mine.go"} {
		if err := os.WriteFile(filepath.Join(repo, f), []byte("package h\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	gitAt(t, repo, ago(time.Hour), "add", "-A")
	gitAt(t, repo, ago(time.Hour), "commit", "-qm", "init")
	// B edited done.go and committed it itself five minutes ago.
	if err := os.WriteFile(filepath.Join(repo, "done.go"), []byte("package h // B\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitAt(t, repo, ago(5*time.Minute), "add", "-A")
	gitAt(t, repo, ago(5*time.Minute), "commit", "-qm", "B's done.go")
	var ws wsView
	e.createProject("shared", []string{repo}, &ws)
	run := func(title, cwd string, records ...string) model.Manifest {
		transcript := filepath.Join(t.TempDir(), "s.jsonl")
		writeNativeTranscript(t, transcript, records...)
		m := model.Manifest{Version: 1, ID: store.NewID(), Created: ago(30 * time.Minute), CWD: cwd, WorkspaceID: ws.ID, Title: title,
			RootSessionID: "sess-" + title, Transcript: transcript, Profile: model.Profile{Engine: "claude", Command: "claude", Name: "CC"}}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	// A works now: a git command still running. B edited the shared file ten
	// minutes ago (relative to its symlinked cwd) and is idle since.
	a := run("A", repo, claudeRec(ago(time.Minute), "user", "提交"),
		toolUse(ago(30*time.Second), "a1", "Bash", map[string]any{"command": "git add -A && git commit -m x"}))
	b := run("B", link, claudeRec(ago(11*time.Minute), "user", "改 handler"),
		toolUse(ago(10*time.Minute), "b1", "Edit", map[string]any{"file_path": shared, "old_string": "a", "new_string": "b"}), toolResult(ago(10*time.Minute), "b1"),
		toolUse(ago(8*time.Minute), "b2", "Write", map[string]any{"file_path": "done.go", "content": "package h // B"}), toolResult(ago(8*time.Minute), "b2"),
		claudeRec(ago(10*time.Minute), "assistant", []any{map[string]any{"type": "text", "text": "改好了"}}))
	keep := map[string]bool{a.ID: true, b.ID: true}
	h := e.s.agents
	watch := func() {
		for run := range keep {
			if _, err := h.team(run, ""); err != nil {
				t.Fatal(err)
			}
		}
		h.watchCheckouts(keep)
	}
	notices := func(m model.Manifest) []checkoutNotice {
		v, err := h.team(m.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		return v.Checkout
	}
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			watch()
			if ok() {
				return
			}
		}
		t.Fatalf("%s: A %+v, B %+v", what, notices(a), notices(b))
	}
	watch() // the reflog's current end: older history is never reported

	real := commitFiles
	calls := 0
	commitFiles = func(ctx context.Context, top, sha string) ([]string, error) {
		calls++
		if top != resolvePath(repo) || len(sha) != 40 {
			t.Errorf("commitFiles(%q, %q)", top, sha)
		}
		if calls == 1 {
			return nil, errors.New("injected: git diff-tree timed out")
		}
		return real(ctx, top, sha)
	}
	t.Cleanup(func() { commitFiles = real })
	if err := os.WriteFile(filepath.Join(repo, shared), []byte("package h // B, half done\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"mine.go", "done.go"} { // A also changes B's committed done.go
		if err := os.WriteFile(filepath.Join(repo, f), []byte("package h // A\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	gitAt(t, repo, now, "add", "-A")
	gitAt(t, repo, now, "commit", "-qm", "A's work")
	sha := gitAt(t, repo, now, "rev-parse", "HEAD")
	waitFor("commit notices", func() bool { return len(notices(a)) == 1 && len(notices(b)) == 1 })
	na, nb := notices(a)[0], notices(b)[0]
	if na.Kind != "commit" || !na.Self || na.Owner.Run != b.ID || na.Commit != sha || strings.Join(na.Files, ",") != shared {
		t.Errorf("A's notice %+v", na)
	}
	if nb.Kind != "commit" || nb.Self || nb.By.Run != a.ID || nb.By.Title != "A" || strings.Join(nb.Files, ",") != shared {
		t.Errorf("B's notice %+v", nb)
	}
	h.checkout.mu.Lock()
	pending := len(h.checkout.pending)
	h.checkout.mu.Unlock()
	if calls != 2 || pending != 0 {
		t.Errorf("commitFiles called %d times, %d left pending", calls, pending)
	}

	gitAt(t, repo, now, "switch", "-q", "-c", "feat/x")
	if err := os.WriteFile(filepath.Join(repo, "mine.go"), []byte("package h // more\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitAt(t, repo, now, "stash", "-q")
	waitFor("branch and stash notices", func() bool { return len(notices(b)) == 3 })
	kinds := func(list []checkoutNotice) string {
		var out []string
		for _, n := range list {
			out = append(out, n.Kind)
		}
		return strings.Join(out, ",")
	}
	if got := notices(b); kinds(got) != "commit,branch,stash" || got[1].From != "main" || got[1].To != "feat/x" || got[1].By.Run != a.ID || got[2].By.Run != a.ID {
		t.Errorf("B's notices %+v", got)
	}
	if kinds(notices(a)) != "commit" {
		t.Errorf("A is told about its own switch: %+v", notices(a))
	}

	// A's turn ended long ago: nobody can be named for what happens now.
	writeNativeTranscript(t, a.Transcript, claudeRec(ago(20*time.Minute), "user", "提交"),
		claudeRec(ago(19*time.Minute), "assistant", []any{map[string]any{"type": "text", "text": "好了"}}))
	h.mu.Lock()
	delete(h.runs, a.ID) // read the rewritten transcript from its start
	h.mu.Unlock()
	gitAt(t, repo, now, "reset", "-q", "--hard", "HEAD~1")
	if err := os.WriteFile(filepath.Join(repo, "mine.go"), []byte("package h // user\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitAt(t, repo, now, "commit", "-qam", "user's")
	waitFor("reset notices", func() bool { return len(notices(a)) == 2 && len(notices(b)) == 4 })
	time.Sleep(100 * time.Millisecond)
	watch()
	for _, m := range []model.Manifest{a, b} {
		list := notices(m)
		last := list[len(list)-1]
		if last.Kind != "reset" || last.By != nil || last.To != "HEAD~1" || len(list) != map[string]int{"A": 2, "B": 4}[m.Title] {
			t.Errorf("%s: %+v", m.Title, list)
		}
	}
}

func TestParseReflogKeepsCompleteLines(t *testing.T) {
	got := parseReflog([]byte("0000 1111 T <t@t> 1700000000 +0800\tcheckout: moving from main to feat\nbad line\n2222 3333 A B <a@b> 1700000001 -0100\tcommit: x\ty\n"))
	if len(got) != 2 || got[0].msg != "checkout: moving from main to feat" || got[1].at.Unix() != 1700000001 || got[1].msg != "commit: x\ty" || got[1].new != "3333" {
		t.Fatalf("%+v", got)
	}
}

// Who moved HEAD: the one Agent working then; among several, the one whose
// recent steps were git commands; otherwise nobody.
func TestCheckoutExecutor(t *testing.T) {
	now := time.Now()
	working := func(id string, steps ...string) checkoutRun {
		a := model.Agent{ID: id, Status: model.Active, UserTurns: []model.Entry{{Time: now.Add(-time.Minute)}}}
		for _, s := range steps {
			a.Steps = append(a.Steps, model.Entry{Time: now.Add(-20 * time.Second), Role: "step", Text: s})
		}
		return checkoutRun{m: model.Manifest{ID: "run-" + id, Created: now.Add(-time.Hour)}, snap: model.Snapshot{Agents: []model.Agent{a}}}
	}
	idle := checkoutRun{m: model.Manifest{ID: "run-idle", Created: now.Add(-time.Hour)},
		snap: model.Snapshot{Agents: []model.Agent{{Status: model.Done, UserTurns: []model.Entry{{Time: now.Add(-time.Hour)}}, Seen: now.Add(-time.Hour)}}}}
	for _, tc := range []struct {
		name string
		runs []checkoutRun
		want string
	}{
		{"one working", []checkoutRun{working("a", "跑测试"), idle}, "run-a"},
		{"git steps decide", []checkoutRun{working("a", "改 x.go"), working("b", "切分支 master")}, "run-b"},
		{"both ran git", []checkoutRun{working("a", "git add"), working("b", "暂存改动")}, ""},
		{"nobody working", []checkoutRun{idle}, ""},
	} {
		got := ""
		if r := executor(tc.runs, now); r != nil {
			got = r.m.ID
		}
		if got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The executor is named only once the reflog line has settled: the Agent's
// record of the git command may be read after git finished. Here both Agents
// work; A's step lands after the commit and still names A.
func TestCheckoutNoticeWaitsForTheTranscript(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	repo := filepath.Join(e.home, "repo")
	if err := os.MkdirAll(repo, 0755); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	gitAt(t, repo, now.Add(-time.Hour), "init", "-q", "-b", "main")
	gitAt(t, repo, now.Add(-time.Hour), "commit", "-q", "--allow-empty", "-m", "init")
	var ws wsView
	e.createProject("lag", []string{repo}, &ws)
	mk := func(title string, records ...string) model.Manifest {
		transcript := filepath.Join(t.TempDir(), "s.jsonl")
		writeNativeTranscript(t, transcript, records...)
		m := model.Manifest{Version: 1, ID: store.NewID(), Created: now.Add(-30 * time.Minute), CWD: repo, WorkspaceID: ws.ID, Title: title,
			RootSessionID: "sess-" + title, Transcript: transcript, Profile: model.Profile{Engine: "claude", Command: "claude", Name: "CC"}}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	turn := claudeRec(now.Add(-time.Minute), "user", "干活")
	a := mk("A", turn, toolUse(now.Add(-50*time.Second), "a0", "Read", map[string]any{"file_path": "x.go"}))
	b := mk("B", turn, toolUse(now.Add(-40*time.Second), "b1", "Edit", map[string]any{"file_path": filepath.Join(repo, "b.go"), "old_string": "a", "new_string": "b"}),
		toolResult(now.Add(-40*time.Second), "b1"), toolUse(now.Add(-30*time.Second), "b2", "Read", map[string]any{"file_path": "y.go"}))
	keep := map[string]bool{a.ID: true, b.ID: true}
	h := e.s.agents
	watch := func() {
		for run := range keep {
			if _, err := h.team(run, ""); err != nil {
				t.Fatal(err)
			}
		}
		h.watchCheckouts(keep)
	}
	watch()
	if err := os.WriteFile(filepath.Join(repo, "b.go"), []byte("package b\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitAt(t, repo, time.Now(), "add", "-A")
	gitAt(t, repo, time.Now(), "commit", "-qm", "A")
	watch() // the line is read now, while A's transcript does not show the git command yet
	f, err := os.OpenFile(a.Transcript, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(toolUse(now.Add(-2*time.Second), "a1", "Bash", map[string]any{"command": "git add -A && git commit -m A"}) + "\n")
	f.Close()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		watch()
		if v, _ := h.team(b.ID, ""); len(v.Checkout) == 1 {
			if n := v.Checkout[0]; n.By == nil || n.By.Run != a.ID || strings.Join(n.Files, ",") != "b.go" {
				t.Fatalf("%+v", n)
			}
			return
		}
	}
	t.Fatal("no commit notice for B")
}

// sharedCheckout is a git repository with a project, and a way to start
// Claude runs in it and run the hub's checkout watch.
type sharedCheckout struct {
	e    *env
	repo string
	ws   string
	keep map[string]bool
}

func newSharedCheckout(t *testing.T, repo string) *sharedCheckout {
	e := newEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	if repo == "" {
		repo = filepath.Join(e.home, "repo")
		if err := os.MkdirAll(repo, 0755); err != nil {
			t.Fatal(err)
		}
		gitAt(t, repo, time.Now().Add(-time.Hour), "init", "-q", "-b", "main")
		gitAt(t, repo, time.Now().Add(-time.Hour), "commit", "-q", "--allow-empty", "-m", "init")
	}
	var ws wsView
	e.createProject("shared", []string{repo}, &ws)
	return &sharedCheckout{e: e, repo: repo, ws: ws.ID, keep: map[string]bool{}}
}

func (c *sharedCheckout) run(t *testing.T, title string, records ...string) model.Manifest {
	transcript := filepath.Join(t.TempDir(), "s.jsonl")
	writeNativeTranscript(t, transcript, records...)
	m := model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now().Add(-30 * time.Minute), CWD: c.repo, WorkspaceID: c.ws, Title: title,
		RootSessionID: "sess-" + title, Transcript: transcript, Profile: model.Profile{Engine: "claude", Command: "claude", Name: "CC"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	c.keep[m.ID] = true
	return m
}

func (c *sharedCheckout) watch(t *testing.T) {
	for run := range c.keep {
		if _, err := c.e.s.agents.team(run, ""); err != nil {
			t.Fatal(err)
		}
	}
	c.e.s.agents.watchCheckouts(c.keep)
}

// waitNotice watches until m has a notice of kind.
func (c *sharedCheckout) waitNotice(t *testing.T, m model.Manifest, kind string) checkoutNotice {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		c.watch(t)
		for _, n := range c.e.s.agents.checkout.list(m.ID) {
			if n.Kind == kind {
				return n
			}
		}
	}
	t.Fatalf("no %s notice for %s: %+v", kind, m.Title, c.e.s.agents.checkout.list(m.ID))
	return checkoutNotice{}
}

// deepRepo is a repository with n commits (fast-import), the newest an hour
// old, touching 50 files in turn.
func deepRepo(t *testing.T, dir string, n int) {
	t.Helper()
	gitAt(t, dir, time.Now(), "init", "-q", "-b", "main")
	var b strings.Builder
	base := time.Now().Add(-time.Hour).Unix() - int64(n)
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "commit refs/heads/main\nmark :%d\ncommitter t <t@t> %d +0000\ndata 2\nc\n", i, base+int64(i))
		if i > 1 {
			fmt.Fprintf(&b, "from :%d\n", i-1)
		}
		fmt.Fprintf(&b, "M 644 inline f%02d.txt\ndata %d\n%d\n\n", i%50, len(strconv.Itoa(i))+1, i)
	}
	cmd := exec.Command("git", "fast-import", "--quiet")
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(b.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fast-import: %v %s", err, out)
	}
	gitAt(t, dir, time.Now(), "checkout", "-q", "-f", "main")
}

// slowGitLog puts a git first on PATH that takes 150 ms for every `git log`,
// what one history walk costs in a large repository (0.13 s measured on a
// 9000-commit checkout with a real tree; the synthetic one here is faster).
func slowGitLog(t *testing.T) {
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	script := "#!/bin/sh\ncase \" $* \" in *\" log \"*) sleep 0.15;; esac\nexec " + real + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// BG67-01: in a 9000-commit repository where each history walk is slow,
// A's commit of 20 files B created and of z/late.txt, which B had committed
// itself after editing it, is checked in one query: the 20 are reported and
// late.txt is not. (One `git log -1` per file shared a 2 s budget; the
// lookups after it ran out read as "no earlier commit".)
func TestCommitNoticeInADeepRepository(t *testing.T) {
	if isolate(t) {
		return
	}
	slowGitLog(t)
	dir := filepath.Join(t.TempDir(), "deep")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	deepRepo(t, dir, 9000)
	c := newSharedCheckout(t, dir)
	now := time.Now()
	var bRecs []string
	var want []string
	for i := 0; i < 20; i++ {
		f := fmt.Sprintf("new/b%02d.go", i)
		want = append(want, f)
		id := fmt.Sprintf("b%d", i)
		bRecs = append(bRecs, toolUse(now.Add(-10*time.Minute), id, "Write", map[string]any{"file_path": filepath.Join(dir, f), "content": "package b"}), toolResult(now.Add(-10*time.Minute), id))
		if err := os.MkdirAll(filepath.Join(dir, "new"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, f), []byte("package b\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	late := filepath.Join(dir, "z", "late.txt")
	bRecs = append(bRecs, toolUse(now.Add(-10*time.Minute), "bz", "Write", map[string]any{"file_path": late, "content": "B"}), toolResult(now.Add(-10*time.Minute), "bz"))
	if err := os.MkdirAll(filepath.Dir(late), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(late, []byte("B\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitAt(t, dir, now.Add(-5*time.Minute), "add", late)
	gitAt(t, dir, now.Add(-5*time.Minute), "commit", "-qm", "B's late.txt")
	if err := os.WriteFile(late, []byte("A\n"), 0644); err != nil { // A changes it again
		t.Fatal(err)
	}
	a := c.run(t, "A", claudeRec(now.Add(-time.Minute), "user", "提交"), toolUse(now.Add(-30*time.Second), "a1", "Bash", map[string]any{"command": "git add -A && git commit -m x"}))
	b := c.run(t, "B", append([]string{claudeRec(now.Add(-11*time.Minute), "user", "写")}, append(bRecs, claudeRec(now.Add(-10*time.Minute), "assistant", []any{map[string]any{"type": "text", "text": "好"}}))...)...)
	c.watch(t)
	gitAt(t, dir, time.Now(), "add", "-A")
	gitAt(t, dir, time.Now(), "commit", "-qm", "A")
	n := c.waitNotice(t, b, "commit")
	if strings.Join(n.Files, ",") != strings.Join(want, ",") || len(n.Unchecked) != 0 || n.By.Run != a.ID {
		t.Fatalf("B's notice: %d files %v, unchecked %v", len(n.Files), n.Files, n.Unchecked)
	}
}

// BG67-01: when the check of earlier commits fails, B's files are reported
// as unchecked and the failure is logged; nothing is dropped.
func TestCommitNoticeWhenTheCheckTimesOut(t *testing.T) {
	if isolate(t) {
		return
	}
	c := newSharedCheckout(t, "")
	var logged strings.Builder
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	real := committedSince
	committedSince = func(ctx context.Context, top, sha string, since time.Time, files []string) (map[string]time.Time, error) {
		if top != resolvePath(c.repo) || strings.Join(files, ",") != "a [1].go,b.go" || since.IsZero() {
			t.Errorf("committedSince(%q, %v, %v)", top, since, files)
		}
		return nil, fmt.Errorf("%w（git log killed）", context.DeadlineExceeded)
	}
	t.Cleanup(func() { committedSince = real })
	now := time.Now()
	var recs []string
	for i, f := range []string{"a [1].go", "b.go"} {
		id := fmt.Sprint("b", i)
		recs = append(recs, toolUse(now.Add(-10*time.Minute), id, "Write", map[string]any{"file_path": filepath.Join(c.repo, f), "content": "x"}), toolResult(now.Add(-10*time.Minute), id))
		if err := os.WriteFile(filepath.Join(c.repo, f), []byte("x\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	c.run(t, "A", claudeRec(now.Add(-time.Minute), "user", "提交"), toolUse(now.Add(-30*time.Second), "a1", "Bash", map[string]any{"command": "git commit -am x"}))
	b := c.run(t, "B", append(append([]string{claudeRec(now.Add(-11*time.Minute), "user", "写")}, recs...), claudeRec(now.Add(-10*time.Minute), "assistant", []any{map[string]any{"type": "text", "text": "好"}}))...)
	c.watch(t)
	gitAt(t, c.repo, time.Now(), "add", "-A")
	gitAt(t, c.repo, time.Now(), "commit", "-qm", "A")
	n := c.waitNotice(t, b, "commit")
	if len(n.Files) != 0 || strings.Join(n.Unchecked, ",") != "a [1].go,b.go" {
		t.Fatalf("B's notice: files %v unchecked %v", n.Files, n.Unchecked)
	}
	if !strings.Contains(logged.String(), "earlier commits of 2 files not checked") {
		t.Fatalf("not logged: %q", logged.String())
	}
}

// BG67-02: A's `git checkout -- 'a [1].go'` (no reflog line) puts that
// edited file of B back to HEAD: B and A are told, leaving out b.go (still
// changed), B's untracked new.go, gone.go (B's record, not in HEAD, not on
// disk) and c.go, which B had committed itself. A's `git merge` of another
// branch tells B the code changed.
func TestDiscardAndUpdateNotices(t *testing.T) {
	if isolate(t) {
		return
	}
	c := newSharedCheckout(t, "")
	now := time.Now()
	write := func(f, text string) {
		if err := os.WriteFile(filepath.Join(c.repo, f), []byte(text), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"a [1].go", "b.go", "c.go"} {
		write(f, "package x\n")
	}
	gitAt(t, c.repo, now.Add(-time.Hour), "add", "-A")
	gitAt(t, c.repo, now.Add(-time.Hour), "commit", "-qm", "base")
	var recs []string
	for i, f := range []string{"a [1].go", "b.go", "new.go", "c.go"} {
		id := fmt.Sprint("b", i)
		recs = append(recs, toolUse(now.Add(-10*time.Minute), id, "Write", map[string]any{"file_path": filepath.Join(c.repo, f), "content": "B"}), toolResult(now.Add(-10*time.Minute), id))
		write(f, "package x // B\n")
	}
	gitAt(t, c.repo, now.Add(-5*time.Minute), "commit", "-qm", "B's c.go", "--", "c.go")
	recs = append(recs, toolUse(now.Add(-10*time.Minute), "bg", "Write", map[string]any{"file_path": filepath.Join(c.repo, "gone.go"), "content": "B"}), toolResult(now.Add(-10*time.Minute), "bg"))
	a := c.run(t, "A", claudeRec(now.Add(-time.Minute), "user", "清理"))
	b := c.run(t, "B", append(append([]string{claudeRec(now.Add(-11*time.Minute), "user", "写")}, recs...), claudeRec(now.Add(-10*time.Minute), "assistant", []any{map[string]any{"type": "text", "text": "好"}}))...)
	c.watch(t)
	appendRec := func(rec string) {
		f, err := os.OpenFile(a.Transcript, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteString(rec + "\n")
		f.Close()
	}
	appendRec(toolUse(time.Now(), "a1", "Bash", map[string]any{"command": "git checkout -- 'a [1].go'"}))
	c.watch(t)
	gitAt(t, c.repo, time.Now(), "checkout", "--", "a [1].go")
	n := c.waitNotice(t, b, "discard")
	if n.By == nil || n.By.Run != a.ID || strings.Join(n.Files, ",") != "a [1].go" {
		t.Fatalf("B's discard notice %+v", n)
	}
	if m := c.waitNotice(t, a, "discard"); !m.Self || m.Owner.Run != b.ID || strings.Join(m.Files, ",") != "a [1].go" {
		t.Fatalf("A's discard notice %+v", m)
	}

	gitAt(t, c.repo, time.Now(), "checkout", "--", "b.go") // a clean tree to switch branches in
	gitAt(t, c.repo, time.Now(), "switch", "-q", "-c", "feat")
	write("d.go", "package x\n")
	gitAt(t, c.repo, time.Now(), "add", "d.go")
	gitAt(t, c.repo, time.Now(), "commit", "-qm", "feat")
	gitAt(t, c.repo, time.Now(), "switch", "-q", "main")
	appendRec(toolUse(time.Now(), "a2", "Bash", map[string]any{"command": "git merge feat"}))
	c.watch(t)
	gitAt(t, c.repo, time.Now(), "merge", "-q", "feat")
	if u := c.waitNotice(t, b, "update"); u.Op != "merge" || u.By == nil || u.By.Run != a.ID {
		t.Fatalf("B's update notice %+v", u)
	}
	for _, n := range c.e.s.agents.checkout.list(a.ID) {
		if n.Kind == "update" {
			t.Fatalf("A is told about its own merge: %+v", n)
		}
	}
}

// BG67-02: reflog lines that bring other commits in; a rebase counts once,
// at its finish.
func TestUpdateOp(t *testing.T) {
	for msg, want := range map[string]string{
		"pull: Fast-forward": "pull", "pull --rebase (start): checkout origin/main": "", "pull --rebase (finish): returning to refs/heads/main": "pull",
		"rebase (pick): x": "", "rebase -i (finish): returning to refs/heads/x": "rebase", "merge feat: Fast-forward": "merge",
		"cherry-pick: fix": "cherry-pick", "commit: merge things": "", "checkout: moving from a to b": "",
	} {
		if got := updateOp(msg); got != want {
			t.Errorf("updateOp(%q) = %q, want %q", msg, got, want)
		}
	}
}

// A run's discard steps from before the watch first saw it are history.
func TestNewDiscardsSkipsHistory(t *testing.T) {
	var w checkoutWatch
	now := time.Now()
	step := func(d time.Duration, text string) model.Entry {
		return model.Entry{Time: now.Add(d), Role: "step", Text: text}
	}
	agents := []model.Agent{{Steps: []model.Entry{step(-time.Hour, "撤销改动 ."), step(-time.Minute, "跑测试")}}}
	if got := w.newDiscards("r", agents); len(got) != 0 {
		t.Fatalf("history reported: %v", got)
	}
	agents[0].Steps = append(agents[0].Steps, step(0, "撤销改动 a.go"), step(time.Second, "改 b.go"))
	if got := w.newDiscards("r", agents); len(got) != 1 || got[0].Text != "撤销改动 a.go" {
		t.Fatalf("new steps: %v", got)
	}
	if got := w.newDiscards("r", agents); len(got) != 0 {
		t.Fatalf("reported twice: %v", got)
	}
}

func TestCheckoutWatchNewDiscardsRevGate(t *testing.T) {
	var w checkoutWatch
	now := time.Now()
	step := func(d time.Duration, text string) model.Entry {
		return model.Entry{Time: now.Add(d), Role: "step", Text: text}
	}
	agents := []model.Agent{{Steps: []model.Entry{step(-time.Hour, "撤销改动 ."), step(-time.Minute, "跑测试")}}}
	if got := w.newDiscardsRev("r", "rev1", agents); len(got) != 0 {
		t.Fatalf("history reported: %v", got)
	}
	// Append a discard step, but keep the same revision: stepRev gate must skip scanning.
	agents[0].Steps = append(agents[0].Steps, step(0, "撤销改动 a.go"))
	if got := w.newDiscardsRev("r", "rev1", agents); len(got) != 0 {
		t.Fatalf("unchanged revision should skip scan, got: %v", got)
	}
	// Revision change re-scans and reports the new discard step.
	if got := w.newDiscardsRev("r", "rev2", agents); len(got) != 1 || got[0].Text != "撤销改动 a.go" {
		t.Fatalf("revision change scan = %v, want 1 discard step", got)
	}
	// Empty revision always scans and clears cached stepRev.
	agents[0].Steps = append(agents[0].Steps, step(time.Second, "撤销改动 b.go"))
	if got := w.newDiscardsRev("r", "", agents); len(got) != 1 || got[0].Text != "撤销改动 b.go" {
		t.Fatalf("empty revision scan = %v, want 1 discard step", got)
	}
	w.mu.Lock()
	_, hasRev := w.stepRev["r"]
	w.mu.Unlock()
	if hasRev {
		t.Fatal("empty revision must clear w.stepRev[run]")
	}
	// Since stepRev was cleared, passing "rev2" again re-scans and sees a new step.
	agents[0].Steps = append(agents[0].Steps, step(2*time.Second, "撤销改动 c.go"))
	if got := w.newDiscardsRev("r", "rev2", agents); len(got) != 1 || got[0].Text != "撤销改动 c.go" {
		t.Fatalf("post-empty rev2 scan = %v, want 1 discard step", got)
	}
	// forget prunes stepRev.
	w.forget(map[string]bool{})
	w.mu.Lock()
	remaining := len(w.stepRev)
	w.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("forget left %d stepRev entries", remaining)
	}
}

func TestDiscardStateConcurrentAndErrorPrecedence(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	gitAt(t, dir, now.Add(-time.Hour), "init", "-q", "-b", "main")
	for _, f := range []string{"clean.go", "dirty.go", "committed.go"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("base\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	gitAt(t, dir, now.Add(-time.Hour), "add", "-A")
	gitAt(t, dir, now.Add(-time.Hour), "commit", "-qm", "base")
	if err := os.WriteFile(filepath.Join(dir, "committed.go"), []byte("newer\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitAt(t, dir, now.Add(-5*time.Minute), "commit", "-qm", "touch committed", "--", "committed.go")
	if err := os.WriteFile(filepath.Join(dir, "dirty.go"), []byte("modified\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "untracked.go"), []byte("new\n"), 0644); err != nil {
		t.Fatal(err)
	}

	dirty, tracked, committed, err := discardState(context.Background(), dir, now.Add(-10*time.Minute), []string{"clean.go", "dirty.go", "committed.go", "untracked.go"})
	if err != nil {
		t.Fatalf("discardState: %v", err)
	}
	if dirty["clean.go"] || !dirty["dirty.go"] || !dirty["untracked.go"] || dirty["committed.go"] {
		t.Fatalf("dirty = %+v", dirty)
	}
	if !tracked["clean.go"] || !tracked["dirty.go"] || !tracked["committed.go"] || tracked["untracked.go"] {
		t.Fatalf("tracked = %+v", tracked)
	}
	if committed["committed.go"].IsZero() || !committed["clean.go"].IsZero() {
		t.Fatalf("committed = %+v", committed)
	}

	// Error precedence: root-cause error from committedSince must not be masked by sibling cancellation.
	real := committedSince
	rootErr := errors.New("root cause git log failure")
	committedSince = func(ctx context.Context, top, sha string, since time.Time, files []string) (map[string]time.Time, error) {
		return nil, rootErr
	}
	t.Cleanup(func() { committedSince = real })
	_, _, _, err = discardState(context.Background(), dir, now.Add(-10*time.Minute), []string{"clean.go"})
	if !errors.Is(err, rootErr) {
		t.Fatalf("discardState error = %v, want %v", err, rootErr)
	}
}
