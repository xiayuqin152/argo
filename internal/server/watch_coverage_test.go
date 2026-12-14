package server

import (
	"context"
	"encoding/json"
	"net/http"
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
)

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

func TestWatchTruncatedInvalidatesGitStatusCacheOnResubscribe(t *testing.T) {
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

	open := func() *feedConn {
		t.Helper()
		return e.feed(t, "watch", id, map[string]any{"roots": []string{a}})
	}
	conn1 := open()
	defer conn1.CloseNow()

	var status []indexStatusView
	eventually(t, "truncation visible and git watch ready", func() bool {
		e.api(http.MethodGet, "/api/index/status"+query, nil, &status)
		return len(status) == 1 && status[0].Truncated && status[0].Error != "" && e.s.watches.Watching(a)
	})

	// Prime /api/git/status cache while clean.
	var gitSt []repoStatus
	e.api(http.MethodGet, "/api/git/status"+query, nil, &gitSt)
	if len(gitSt) != 1 || len(gitSt[0].Files) != 0 {
		t.Fatalf("initial clean status = %+v", gitSt)
	}
	e.s.gitCache.mu.Lock()
	ent := e.s.gitCache.roots[a]
	cachedClean := ent != nil && ent.cached != nil
	e.s.gitCache.mu.Unlock()
	if !cachedClean {
		t.Fatal("expected /api/git/status to cache clean truncated root")
	}

	// Write an unstaged file inside the unwatched src/ subdirectory (no git metadata change).
	unwatched := filepath.Join(a, "src", "unwatched_edit.go")
	write(t, unwatched, "package p\nfunc UnwatchedEdit() {}\n")

	// Close conn1 and re-open watch subscription while root a stays in watch.Hub's recent list
	// (Watching(a) remains true, but Status(a).Truncated is true).
	conn1.Close(websocket.StatusNormalClosure, "")
	if !e.s.watches.Watching(a) {
		t.Fatal("expected root a to stay watched in recent list across resubscribe")
	}
	conn2 := open()
	defer conn2.CloseNow()
	// Wait for the initial {type:"git", root:a} frame sent after watchFeed.Open
	// invalidates s.gitCache for the truncated root.
	readCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, frame, err := conn2.Read(readCtx)
	if err != nil {
		t.Fatalf("read initial git frame on resubscribe: %v", err)
	}
	var ev watch.Event
	if err := json.Unmarshal(frame, &ev); err != nil || ev.Type != "git" || ev.Root != a {
		t.Fatalf("unexpected initial watch frame: %s (%v)", frame, err)
	}

	// watchFeed.Open must have invalidated s.gitCache for truncated root a.
	var after []repoStatus
	e.api(http.MethodGet, "/api/git/status"+query, nil, &after)
	if len(after) != 1 {
		t.Fatalf("status after resubscribe = %+v", after)
	}
	found := false
	for _, f := range after[0].Files {
		if f.Path == unwatched {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("stale git status cache survived resubscribe on truncated root: %+v", after[0].Files)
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
