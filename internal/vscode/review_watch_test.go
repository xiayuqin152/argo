package vscode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"loom/internal/watch"
)

// readType reads messages until one of type kind arrives within d; nil when
// none did.
func (e *fakeExt) readType(kind string, d time.Duration) map[string]any {
	e.t.Helper()
	deadline := time.Now().Add(d)
	for {
		e.conn.SetReadDeadline(deadline)
		var m map[string]any
		if err := e.dec.Decode(&m); err != nil {
			e.dec = json.NewDecoder(e.conn) // a timeout leaves the decoder unusable
			return nil
		}
		if typ, _ := m["type"].(string); typ == kind {
			return m
		}
	}
}

// WF-06: a window's review view subscribes its repositories through the
// process's watch hub; changes arrive as {type:"reviewChanged", repo}. Repos
// outside the window's roots are refused, [] and a disconnect end the
// subscription so the hub stops watching.
func TestBridgeReviewWatchPushesChanges(t *testing.T) {
	f := newBridgeFixture(t)
	hub := watch.NewHub()
	t.Cleanup(func() { hub.Close() })
	f.ts.m.opts.Watch = hub.SubscribeFiles
	ext := dialExt(t, f.l, f.scopeAB, f.a, f.b, f.other)
	barrier := func(e *fakeExt) {
		t.Helper()
		e.send(map[string]any{"id": 1, "type": "symbols", "q": "x"})
		if e.readType("", 5*time.Second) == nil {
			t.Fatal("no reply")
		}
	}
	// A repository outside the window's roots (w2's) is left out; the
	// others are watched.
	unbound := dialExt(t, f.l, "", f.other+"-not-bound")
	unbound.send(map[string]any{"type": "reviewWatch", "repos": []string{f.a}})
	barrier(unbound)
	if n := hub.Watched(); n != 0 {
		t.Fatalf("an unbound window watched %d directories", n)
	}
	outside := t.TempDir()
	ext.send(map[string]any{"type": "reviewWatch", "repos": []string{f.a, outside, "relative"}})
	barrier(ext)
	waitFor(t, "watch in place", 5*time.Second, func() bool { return hub.Watched() > 0 })
	if st := hub.Status(outside); st.Watched != 0 {
		t.Fatalf("a repository outside the roots is watched: %+v", st)
	}
	time.Sleep(50 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(f.a, "agent.txt"), []byte("by bash"), 0600); err != nil {
		t.Fatal(err)
	}
	m := ext.readType("reviewChanged", 5*time.Second)
	if m == nil || m["repo"] != f.a {
		t.Fatalf("no reviewChanged for %s: %v", f.a, m)
	}
	ext.send(map[string]any{"type": "reviewWatch", "repos": []string{}})
	barrier(ext)
	waitFor(t, "unwatched after []", 5*time.Second, func() bool { return hub.Watched() == 0 })
	os.WriteFile(filepath.Join(f.a, "agent.txt"), []byte("again"), 0600)
	if m := ext.readType("reviewChanged", 300*time.Millisecond); m != nil {
		t.Fatalf("event after []: %v", m)
	}
	ext.send(map[string]any{"type": "reviewWatch", "repos": []string{f.b}})
	barrier(ext)
	waitFor(t, "watch b", 5*time.Second, func() bool { return hub.Watched() > 0 })
	ext.conn.Close()
	waitFor(t, "unwatched after disconnect", 5*time.Second, func() bool { return hub.Watched() == 0 })
}

// RV-05: thread changes reach the windows whose roots hold the repository,
// and only those; the subscription ends with the hub.
func TestBridgePushesReviewNotes(t *testing.T) {
	l := testEnv(t)
	dirs := mkdirs(t, t.TempDir(), "a", "other")
	a, other := dirs[0], dirs[1]
	events := make(chan NoteEvent, 4)
	stopped := make(chan struct{})
	ws := map[string][]Root{"w1": {{Path: a, Name: "a"}}, "w2": {{Path: other, Name: "other"}}}
	ts := newTestServer(t, Options{Roots: rootsOf(ws), NoteEvents: func() (<-chan NoteEvent, func()) {
		return events, func() { close(stopped) }
	}})
	scopeA := openScope(t, ts, "w1", "root:"+a, a)
	scopeO := openScope(t, ts, "w2", "root:"+other, other)
	ext := dialExt(t, l, scopeA, a)
	extO := dialExt(t, l, scopeO, other)
	for _, e := range []*fakeExt{ext, extO} {
		e.send(map[string]any{"id": 1, "type": "symbols", "q": "x"})
		e.readType("", 5*time.Second) // hello processed
	}
	events <- NoteEvent{Repo: filepath.Join(a, "sub"), ID: "k-1", Change: "replied"}
	m := ext.readType("reviewNotes", 5*time.Second)
	if m == nil || m["repo"] != filepath.Join(a, "sub") || m["id"] != "k-1" || m["change"] != "replied" {
		t.Fatalf("reviewNotes %v", m)
	}
	if m := extO.readType("reviewNotes", 300*time.Millisecond); m != nil {
		t.Fatalf("another workspace's window got %v", m)
	}
	// 溢出没有具体仓库：两个窗口都必须全量重读自己的评论。
	events <- NoteEvent{Change: "resync"}
	for _, e := range []*fakeExt{ext, extO} {
		if m := e.readType("reviewNotes", 5*time.Second); m == nil || m["change"] != "resync" {
			t.Fatalf("resync %v", m)
		}
	}
	ts.m.hub.close()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the subscription outlived the hub")
	}
}

// RP-N: pickAgent tells the page the other names of the comment's
// repository, here the workspace root that reaches it through a symlink.
func TestPickAgentCarriesRepoAliases(t *testing.T) {
	l := testEnv(t)
	base, _ := filepath.EvalSymlinks(t.TempDir())
	real := filepath.Join(base, "data", "r")
	os.MkdirAll(real, 0o755)
	link := filepath.Join(base, "r")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	ts := newTestServer(t, Options{Roots: rootsOf(map[string][]Root{"w1": {{Path: link, Name: "r"}}})})
	scope := openScope(t, ts, "w1", "root:"+link, link)
	page := ts.dialBridge("w1")
	readPage(t, page, "windows")
	ext := dialExt(t, l, scope, link)
	readPage(t, page, "windows")
	ext.send(map[string]any{"type": "pickAgent", "requestId": "a1", "purpose": "ask", "repo": real})
	if ev := readPage(t, page, "pickAgent"); ev.Repo != real || !slices.Equal(ev.RepoAliases, []string{link}) {
		t.Fatalf("pickAgent repo %q aliases %v, want %q [%s]", ev.Repo, ev.RepoAliases, real, link)
	}
}

// RP-N: a repository git names by its real path also goes by the names the
// window's roots give it through a symlink.
func TestRepoAliases(t *testing.T) {
	base, _ := filepath.EvalSymlinks(t.TempDir())
	real := filepath.Join(base, "data", "r")
	os.MkdirAll(filepath.Join(real, "sub"), 0o755)
	link := filepath.Join(base, "home-r")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		repo  string
		roots []string
		want  []string
	}{
		{real, []string{link}, []string{link}},
		{filepath.Join(real, "sub"), []string{link}, []string{filepath.Join(link, "sub")}},
		{filepath.Join(link, "sub"), []string{link}, []string{filepath.Join(real, "sub")}},
		{real, []string{real}, nil},
		{real, []string{filepath.Join(base, "elsewhere")}, nil},
	} {
		if got := repoAliases(tc.repo, tc.roots); !slices.Equal(got, tc.want) {
			t.Errorf("repoAliases(%s, %v) = %v, want %v", tc.repo, tc.roots, got, tc.want)
		}
	}
}
