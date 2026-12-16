package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/events"
	"loom/internal/index"
	"loom/internal/watch"
	"loom/internal/workspace"
)

type watchTestSink struct{}

func (watchTestSink) Send([]byte) bool   { return true }
func (watchTestSink) End(string, string) {}

func newWatchTestServer(t testing.TB, include ...string) *Server {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	base := t.TempDir()
	idx, err := index.NewManager(index.Options{CacheDir: filepath.Join(base, "index"), Include: include})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	s := &Server{
		ctx:   ctx,
		WS:    workspace.OpenAt(filepath.Join(base, "workspaces.json")),
		index: idx,
	}
	s.initWatches()
	t.Cleanup(func() {
		cancel()
		s.watches.Close()
		s.linked.close()
		s.bg.Wait()
		idx.Close()
	})
	return s
}

func openWatchTestFeed(t *testing.T, s *Server, ws string) watchSub {
	t.Helper()
	sub, err := (watchFeed{s}).Open(events.Request{WS: ws, Params: json.RawMessage(`{}`)}, watchTestSink{})
	if err != nil {
		t.Fatal(err)
	}
	out := sub.(watchSub)
	t.Cleanup(out.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := out.sub.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	return out
}

func plainWatchProject(t testing.TB, s *Server, files int) (string, workspace.Workspace) {
	t.Helper()
	root := t.TempDir()
	for i := range files {
		dir := filepath.Join(root, fmt.Sprintf("src%02d", i/32))
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("file%03d.go", i)), []byte("package p\nfunc Fixture() {}\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	_, ws, err := s.WS.CreateProject("scan fixture", root)
	if err != nil {
		t.Fatal(err)
	}
	return root, ws
}

func BenchmarkWatchReopen(b *testing.B) {
	const files = 2048
	s := newWatchTestServer(b)
	root, ws := plainWatchProject(b, s, files)
	req := events.Request{WS: ws.ID, Params: []byte("{}")}
	reopen := func() {
		sub, err := (watchFeed{s}).Open(req, watchTestSink{})
		if err != nil {
			b.Fatal(err)
		}
		if err := sub.(watchSub).sub.Ready(b.Context()); err != nil {
			b.Fatal(err)
		}
		sub.Close()
		s.bg.Wait()
		if err := s.index.Wait(b.Context(), root); err != nil {
			b.Fatal(err)
		}
		if st := s.index.Status([]string{root})[0]; st.State != index.StateReady || st.Files != files || st.Symbols != files {
			b.Fatalf("after reopen: %+v", st)
		}
	}
	reopen()
	b.ReportAllocs()
	for b.Loop() {
		reopen()
	}
}

func TestPlainWatchWarmResubscribeScanCount(t *testing.T) {
	s := newWatchTestServer(t)
	const files = 128
	root, ws := plainWatchProject(t, s, files)
	reopenAndWait(t, s, ws.ID, root)
	before := s.index.Status([]string{root})[0]
	if before.State != index.StateReady || before.Files != files || before.Total != files {
		t.Fatalf("initial indexing = %+v, want %d files", before, files)
	}
	for range 4 {
		reopenAndWait(t, s, ws.ID, root)
		if after := s.index.Status([]string{root})[0]; !after.Updated.Equal(before.Updated) {
			t.Fatalf("warm reopen ran another scan: %+v", after)
		}
	}
}

func TestWatchSharesInitialGitScan(t *testing.T) {
	if isolate(t) {
		return
	}
	s := newWatchTestServer(t)
	root := t.TempDir()
	git(t, root, "init", "-q")
	for i := range 128 {
		write(t, filepath.Join(root, fmt.Sprintf("p%d/f%d.go", i/8, i)), "package p\nfunc Original() {}\n")
	}
	_, ws, err := s.WS.CreateProject("shared checkout", root)
	if err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(t.TempDir(), "calls")
	t.Setenv("SCOPE_TEST_CALLS", calls)
	scopeGitWrapper(t, "printf '%s\\n' \"$*\" >> \"$SCOPE_TEST_CALLS\"\nexec \"$SCOPE_TEST_GIT\" \"$@\"\n")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for _, batch := range []string{"initial", "retained"} {
		// Open every window before waiting for activation of the shared root.
		var subs []watchSub
		for range 32 {
			sub, err := (watchFeed{s}).Open(events.Request{WS: ws.ID, Params: []byte("{}")}, watchTestSink{})
			if err != nil {
				t.Fatal(err)
			}
			subs = append(subs, sub.(watchSub))
		}
		for _, sub := range subs {
			if err := sub.sub.Ready(ctx); err != nil {
				t.Fatal(err)
			}
			sub.Close()
		}
		s.bg.Wait()
		if err := s.index.Wait(ctx, root); err != nil {
			t.Fatal(err)
		}
		out, err := os.ReadFile(calls)
		if err != nil {
			t.Fatal(err)
		}
		scans := 0
		for line := range strings.Lines(string(out)) {
			if strings.Contains(line, "ls-files") && !strings.Contains(line, "--ignored") {
				scans++
			}
		}
		if st := s.index.Status([]string{root})[0]; scans != 1 || st.Files != 128 {
			t.Fatalf("after %s batch: %d cumulative index listings, status %+v, git calls:\n%s", batch, scans, st, out)
		}
	}
}

func TestWatchAfterFileOnlySubscriptionCatchesEarlierEdits(t *testing.T) {
	s := newWatchTestServer(t)
	root := t.TempDir()
	file := filepath.Join(root, "main.go")
	write(t, file, "package p\nfunc Before() {}\n")
	_, ws, err := s.WS.CreateProject("file subscription", root)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := s.index.Ensure(root); err != nil {
		t.Fatal(err)
	}
	if err := s.index.Wait(ctx, root); err != nil {
		t.Fatal(err)
	}
	write(t, file, "package p\nfunc DuringGap() {}\n")
	files, err := s.WatchFiles([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	if err := files.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	openWatchTestFeed(t, s, ws.ID)
	eventually(t, "first context caught edits preceding file-only subscription", func() bool {
		_, count, err := s.index.Lookup(t.Context(), "DuringGap", nil, []string{root})
		return err == nil && count == 1
	})
}

func TestPlainWatchIndexesLiveAndRetainedEditsAndCatchesUpAfterEviction(t *testing.T) {
	s := newWatchTestServer(t)
	root := t.TempDir()
	path := filepath.Join(root, "__pycache__", "main.go")
	write(t, path, "package p\nfunc BeforeWatching() {}\n")
	_, ws, err := s.WS.CreateProject("event fixture", root)
	if err != nil {
		t.Fatal(err)
	}
	sub := openWatchTestFeed(t, s, ws.ID)
	expectSymbol := func(name string) {
		t.Helper()
		eventually(t, name, func() bool {
			_, count, err := s.index.Lookup(context.Background(), name, nil, []string{root})
			return err == nil && count == 1
		})
	}
	expectSymbol("BeforeWatching")
	write(t, path, "package p\nfunc WhileOpen() {}\n")
	expectSymbol("WhileOpen")
	sub.Close()
	write(t, path, "package p\nfunc WhileRetained() {}\n")
	expectSymbol("WhileRetained")

	for range 3 {
		other, err := s.watches.SubscribeContext([]string{t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		other.Close()
	}
	if s.watches.Status(root).Watched != 0 {
		t.Fatal("old scope was not evicted")
	}
	write(t, path, "package p\nfunc WhileUnwatched() {}\n")
	openWatchTestFeed(t, s, ws.ID)
	expectSymbol("WhileUnwatched")
	_, count, err := s.index.Lookup(context.Background(), "WhileRetained", nil, []string{root})
	if err != nil || count != 0 {
		t.Fatalf("old symbol after coverage gap: count=%d error=%v", count, err)
	}
}

func TestWatchResubscribeCatchesUpWhileCoverageIsTruncated(t *testing.T) {
	if isolate(t) {
		return
	}
	old := watch.MaxWatches
	watch.MaxWatches = 1
	t.Cleanup(func() { watch.MaxWatches = old })
	s := newWatchTestServer(t)
	root := t.TempDir()
	path := filepath.Join(root, "unwatched", "main.go")
	write(t, path, "package p\nfunc BeforeTruncation() {}\n")
	_, ws, err := s.WS.CreateProject("truncated fixture", root)
	if err != nil {
		t.Fatal(err)
	}
	sub := openWatchTestFeed(t, s, ws.ID)
	if status := s.watches.Status(root); status.Watched != 1 || status.Reason != watch.ReasonQuota {
		t.Fatalf("initial watch coverage: %+v", status)
	}
	eventually(t, "initial index ready", func() bool {
		return s.index.Status([]string{root})[0].State == index.StateReady
	})
	sub.Close()
	write(t, path, "package p\nfunc UnwatchedUpdate() {}\n")
	if status := s.watches.Status(root); status.Watched != 1 || status.Reason != watch.ReasonQuota {
		t.Fatalf("retained watch coverage: %+v", status)
	}
	openWatchTestFeed(t, s, ws.ID)
	eventually(t, "new symbol after resubscribe under quota", func() bool {
		_, count, err := s.index.Lookup(context.Background(), "UnwatchedUpdate", nil, []string{root})
		return err == nil && count == 1
	})
}

func TestWatchIndexesFirstGeneratedFileInExistingDirectory(t *testing.T) {
	s := newWatchTestServer(t, "pkg/gen")
	root := t.TempDir()
	git(t, root, "init", "-q", "--template=")
	write(t, filepath.Join(root, ".gitignore"), "gen/\n")
	for _, dir := range []string{"pkg", "other"} {
		if err := os.MkdirAll(filepath.Join(root, dir, "gen", "api"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_, ws, err := s.WS.CreateProject("generated", root)
	if err != nil {
		t.Fatal(err)
	}
	reopenAndWait(t, s, ws.ID, root)
	first := filepath.Join(root, "pkg", "gen", "api", "first.go")
	write(t, filepath.Join(root, "other", "gen", "api", "skip.go"), "package p\nfunc Skip() {}\n")
	write(t, first, "package p\nfunc Generated() {}\n")
	eventually(t, "first generated file in retained index", func() bool {
		st := s.index.Status([]string{root})[0]
		return st.State == index.StateReady && st.Files == 1 && st.Generated == 1 && st.Symbols == 1
	})
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	eventually(t, "generated file removed, sibling still excluded", func() bool {
		st := s.index.Status([]string{root})[0]
		return st.State == index.StateReady && st.Files == 0 && st.Generated == 0
	})
}

func TestWatchIndexesFilesAfterExcludeChange(t *testing.T) {
	s := newWatchTestServer(t)
	root := t.TempDir()
	git(t, root, "init", "-q", "--template=")
	file := filepath.Join(root, ".venv", "src", "visible.go")
	write(t, file, "package p\nfunc Visible() {}\n")
	_, ws, err := s.WS.CreateProject("exclude", root)
	if err != nil {
		t.Fatal(err)
	}
	reopenAndWait(t, s, ws.ID, root)
	expect := func(name string, want int) {
		t.Helper()
		eventually(t, name, func() bool {
			_, n, err := s.index.Lookup(t.Context(), name, nil, []string{root})
			return err == nil && n == want
		})
	}
	expect("Visible", 1)
	// An empty template starts without info. Both its creation and a
	// later change to exclude must update the retained index and watches.
	rules := filepath.Join(root, ".git", "info", "exclude")
	write(t, rules, ".venv/\n")
	expect("Visible", 0)
	write(t, rules, "")
	expect("Visible", 1)
	write(t, file, "package p\nfunc EditedAgain() {}\n")
	expect("EditedAgain", 1)
}

type watchSnapshotSink struct {
	onSnapshot func()
	worktrees  chan string
	ended      chan string
}

func (s watchSnapshotSink) Send(data []byte) bool {
	var ev struct {
		Type  string
		Scope string
	}
	if err := json.Unmarshal(data, &ev); err != nil {
		return false
	}
	switch ev.Type {
	case "git":
		s.onSnapshot()
	case "worktrees":
		s.worktrees <- ev.Scope
	}
	return true
}

func (s watchSnapshotSink) End(code, _ string) { s.ended <- code }

func TestTruncatedWatchStillIndexesGitChangesAndContextSwitches(t *testing.T) {
	if isolate(t) {
		return
	}
	old := watch.MaxWatches
	watch.MaxWatches = 3 // git dir + branch ref dir + checkout; src is unwatched
	t.Cleanup(func() { watch.MaxWatches = old })
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	query := "?ws=" + id + "&roots=" + url.QueryEscape(a)
	var status []indexStatusView
	e.api(http.MethodGet, "/api/index/status"+query, nil, &status)
	if len(status) != 1 || status[0].Limit != 3 || status[0].Truncated || status[0].Watched != 0 {
		t.Fatalf("idle coverage: %+v", status)
	}
	open := func() *feedConn {
		t.Helper()
		return e.feed(t, "watch", id, map[string]any{"roots": []string{a}})
	}
	conn := open()
	defer conn.CloseNow()
	eventually(t, "truncation visible in status", func() bool {
		e.api(http.MethodGet, "/api/index/status"+query, nil, &status)
		return status[0].State == index.StateReady &&
			status[0].Truncated &&
			status[0].WatchReason == watch.ReasonQuota &&
			status[0].WatchError != "" &&
			status[0].GitError == "" &&
			status[0].Watched == 3 &&
			status[0].Error != ""
	})
	hasSymbol := func(name string) bool {
		hits, err := e.s.Index().Symbols(context.Background(), name, []string{a}, 10)
		return err == nil && len(hits) == 1 && hits[0].Name == name
	}
	path := filepath.Join(a, "src", "unwatched.go")
	for _, name := range []string{"FirstIndexChange", "SecondIndexChange"} {
		write(t, path, "package p\nfunc "+name+"() {}\n")
		git(t, a, "add", "src/unwatched.go")
		eventually(t, name, func() bool { return hasSymbol(name) })
	}
	conn.Close(websocket.StatusNormalClosure, "")
	write(t, path, "package p\nfunc EditedWhileAway() {}\n") // no git event
	conn2 := open()
	defer conn2.CloseNow()
	eventually(t, "context switch re-stats unwatched files", func() bool { return hasSymbol("EditedWhileAway") })
	if hasSymbol("SecondIndexChange") {
		t.Fatal("context switch left stale symbols")
	}
}

// A host that cannot watch files (inotify exhausted, hub unusable) refuses the
// watch subscription with the definitive "unavailable" code, so the page marks
// only the watch feature unavailable. The window socket itself stays up for
// every other feed: it is not a lost loomd connection.
func TestWatchUnavailableRefusesOnlyTheSubscription(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	if err := e.s.watches.Close(); err != nil {
		t.Fatal(err)
	}
	c := e.window(t)
	c.Subscribe("watch", id, map[string]any{"roots": []string{a}})
	if f := c.NextError("watch", 5*time.Second); f.Code != events.CodeUnavailable || f.Error != "文件监听不可用" {
		t.Fatalf("watch on a host that cannot watch: %+v", f)
	}
	c.Subscribe("background", id, nil)
	if f := c.NextData("background", "", 10*time.Second); f.WS != id {
		t.Fatalf("another feed on the same socket: %+v", f)
	}
	if c.Closed() {
		t.Fatal("the window socket closed with the watch refusal")
	}
}

func TestGitStatusStaysFreshWithTruncatedWatch(t *testing.T) {
	if isolate(t) {
		return
	}
	old := watch.MaxWatches
	watch.MaxWatches = 3 // exhaust the quota before installing a watch on src
	t.Cleanup(func() { watch.MaxWatches = old })
	root := t.TempDir()
	git(t, root, "init", "-q")
	if err := os.Mkdir(filepath.Join(root, "src"), 0755); err != nil {
		t.Fatal(err)
	}
	s := newWatchTestServer(t)
	_, ws, err := s.WS.CreateProject("test", root)
	if err != nil {
		t.Fatal(err)
	}
	sub := openWatchTestFeed(t, s, ws.ID)
	if st := s.watches.Status(root); !s.watches.Watching(root) || !st.Truncated {
		t.Fatalf("expected an active Git watch with truncated coverage: %+v", st)
	}
	eventually(t, "initial Git index ready", func() bool {
		return s.index.Status([]string{root})[0].State == index.StateReady
	})

	readStatus := func() repoStatus {
		t.Helper()
		rec := httptest.NewRecorder()
		s.gitStatus(rec, httptest.NewRequest(http.MethodGet, "/api/git/status?ws="+ws.ID, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("git status HTTP %d: %s", rec.Code, rec.Body)
		}
		var status []repoStatus
		if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
			t.Fatal(err)
		}
		if len(status) != 1 || status[0].Error != "" {
			t.Fatalf("git status = %+v", status)
		}
		return status[0]
	}
	if st := readStatus(); len(st.Files) != 0 {
		t.Fatalf("initial git status is dirty: %+v", st.Files)
	}
	before := s.gitCache.stampOf(root)
	unwatched := filepath.Join(root, "src", "unwatched_edit.go")
	write(t, unwatched, "package p\nfunc UnwatchedEdit() {}\n")
	if after := s.gitCache.stampOf(root); !before.known || after != before {
		t.Fatal("expected a known, unchanged git metadata stamp after editing the worktree")
	}
	if st := readStatus(); len(st.Files) != 1 || st.Files[0].Path != unwatched {
		t.Fatalf("git status missed unwatched edit during the active subscription: %+v", st.Files)
	}
	// No working-tree watch covers src. A Git index write must still
	// refresh symbols, and reopening must catch the next unstaged edit.
	git(t, root, "add", "src/unwatched_edit.go")
	hasSymbol := func(name string) bool {
		_, count, err := s.index.Lookup(t.Context(), name, nil, []string{root})
		return err == nil && count == 1
	}
	eventually(t, "Git event reindexed unwatched file", func() bool { return hasSymbol("UnwatchedEdit") })
	if st := readStatus(); len(st.Files) != 1 || !st.Files[0].Staged {
		t.Fatalf("expected staged edit: %+v", st.Files)
	}
	sub.Close()
	next := filepath.Join(root, "src", "renamed.go")
	if err := os.Rename(unwatched, next); err != nil {
		t.Fatal(err)
	}
	write(t, next, "package p\nfunc AfterRename() {}\n")
	openWatchTestFeed(t, s, ws.ID)
	eventually(t, "resubscription caught rename", func() bool {
		return hasSymbol("AfterRename") && !hasSymbol("UnwatchedEdit")
	})
	if st := readStatus(); len(st.Files) != 2 || st.Files[0].Path != next && st.Files[1].Path != next {
		t.Fatalf("status after renaming staged file and resubscribing: %+v", st.Files)
	}
}

func TestEmptyDotGitIndexesAndWatchesWithGitErrorOnly(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)

	// Standalone folder with empty .git directory.
	standalone := filepath.Join(t.TempDir(), "empty-dotgit")
	if err := os.MkdirAll(filepath.Join(standalone, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(standalone, "src", "app.go"), "package p\nfunc EmptyDotGitSymbol() {}\n")

	// Folder with empty .git nested inside a valid parent repo whose .gitignore ignores src/.
	parent := filepath.Join(t.TempDir(), "parent-repo")
	write(t, filepath.Join(parent, ".gitignore"), "src/\n")
	write(t, filepath.Join(parent, "parent.go"), "package p\nfunc ParentOnlySymbol() {}\n")
	git(t, parent, "init", "-q")
	git(t, parent, "add", ".gitignore", "parent.go")
	git(t, parent, "commit", "-qm", "init")

	nested := filepath.Join(parent, "nested-empty")
	if err := os.MkdirAll(filepath.Join(nested, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(nested, "src", "child.go"), "package c\nfunc NestedEmptyDotGitSymbol() {}\n")

	id := e.workspace(standalone, nested)
	conn := e.feed(t, "watch", id, map[string]any{"roots": []string{standalone, nested}})
	defer conn.CloseNow()

	query := "?ws=" + id + "&roots=" + url.QueryEscape(standalone) + "&roots=" + url.QueryEscape(nested)
	var status []indexStatusView
	eventually(t, "empty .git roots indexed and watched with gitError only", func() bool {
		e.api(http.MethodGet, "/api/index/status"+query, nil, &status)
		if len(status) != 2 {
			return false
		}
		for _, st := range status {
			if st.State != index.StateReady || st.Files == 0 || st.Symbols == 0 || st.Watched < 2 || st.GitError == "" {
				return false
			}
			if st.Truncated || st.WatchReason != "" || st.WatchError != "" || st.Error != "" {
				return false
			}
		}
		return true
	})

	hasSymbol := func(root, name string) bool {
		hits, err := e.s.Index().Symbols(context.Background(), name, []string{root}, 10)
		return err == nil && len(hits) == 1 && hits[0].Name == name
	}
	if !hasSymbol(standalone, "EmptyDotGitSymbol") {
		t.Fatal("standalone empty-.git root missing EmptyDotGitSymbol")
	}
	if !hasSymbol(nested, "NestedEmptyDotGitSymbol") || hasSymbol(nested, "ParentOnlySymbol") {
		t.Fatal("nested empty-.git root symbols unexpected")
	}

	// Verify live directory watches deliver file events and watch new subdirectories.
	fsub, err := e.s.WatchFiles([]string{standalone})
	if err != nil {
		t.Fatal(err)
	}
	defer fsub.Close()
	write(t, filepath.Join(standalone, "fresh", "live.go"), "package p\nfunc LiveEmptyDotGitEdit() {}\n")
	waitFileEvent := time.After(5 * time.Second)
	for got := false; !got; {
		select {
		case ev := <-fsub.C:
			if ev.Type == "files" && ev.Root == standalone {
				got = true
			}
		case <-waitFileEvent:
			t.Fatal("timed out waiting for live file watch event on empty-.git root")
		}
	}
	eventually(t, "new subdir watched on empty-.git root", func() bool {
		e.api(http.MethodGet, "/api/index/status"+query, nil, &status)
		return len(status) == 2 && status[0].Watched >= 3 && !status[0].Truncated && status[0].Error == "" && status[0].GitError != ""
	})

	// Context switch refreshes the index for the empty-.git root as a plain folder.
	conn.Close(websocket.StatusNormalClosure, "")
	conn2 := e.feed(t, "watch", id, map[string]any{"roots": []string{standalone, nested}})
	defer conn2.CloseNow()
	eventually(t, "context switch indexes live edit on empty-.git root", func() bool {
		return hasSymbol(standalone, "LiveEmptyDotGitEdit")
	})
}

func TestWatchGapReportedThroughIndexStatus(t *testing.T) {
	if isolate(t) {
		return
	}
	if os.Geteuid() == 0 {
		t.Skip("running as root bypasses chmod 0000")
	}
	e := newEnv(t)
	root := filepath.Join(t.TempDir(), "gap-root")
	write(t, filepath.Join(root, "src", "ok.go"), "package p\nfunc ReadableSymbol() {}\n")
	secret := filepath.Join(root, "secret")
	if err := os.MkdirAll(secret, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(secret, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(secret, 0o755) })

	id := e.workspace(root)
	conn := e.feed(t, "watch", id, map[string]any{"roots": []string{root}})
	defer conn.CloseNow()

	query := "?ws=" + id + "&roots=" + url.QueryEscape(root)
	var status []indexStatusView
	eventually(t, "watch gap visible with reason=gap", func() bool {
		e.api(http.MethodGet, "/api/index/status"+query, nil, &status)
		return len(status) == 1 &&
			status[0].State == index.StateReady &&
			status[0].Truncated &&
			status[0].WatchReason == watch.ReasonGap &&
			status[0].WatchError != "" &&
			status[0].Error == status[0].WatchError &&
			status[0].GitError == ""
	})
}

func TestIndexStatusDoesNotConcatenateErrors(t *testing.T) {
	if isolate(t) {
		return
	}
	old := watch.MaxWatches
	watch.MaxWatches = 1
	t.Cleanup(func() { watch.MaxWatches = old })

	e := newEnv(t)
	root := filepath.Join(t.TempDir(), "corrupt-config-quota")
	write(t, filepath.Join(root, "sub", "a.go"), "package p\nfunc Broken() {}\n")
	git(t, root, "init", "-q")
	write(t, filepath.Join(root, ".git", "config"), "[core\n broken\n")

	id := e.workspace(root)
	conn := e.feed(t, "watch", id, map[string]any{"roots": []string{root}})
	defer conn.CloseNow()

	query := "?ws=" + id + "&roots=" + url.QueryEscape(root)
	var status []indexStatusView
	eventually(t, "index error, watch quota error, and gitError all reported separately", func() bool {
		e.api(http.MethodGet, "/api/index/status"+query, nil, &status)
		if len(status) != 1 {
			return false
		}
		st := status[0]
		return st.State == index.StateError &&
			st.Error != "" &&
			st.Truncated &&
			st.WatchReason == watch.ReasonQuota &&
			st.WatchError != "" &&
			st.GitError != ""
	})
	st := status[0]
	if strings.Contains(st.Error, st.WatchError) {
		t.Fatalf("watchError was concatenated onto index error: Error=%q WatchError=%q", st.Error, st.WatchError)
	}
}
