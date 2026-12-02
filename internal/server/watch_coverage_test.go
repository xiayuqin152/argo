package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"path/filepath"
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
		return status[0].State == index.StateReady && status[0].Truncated && status[0].Watched == 3 && status[0].Error != ""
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
