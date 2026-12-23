package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/events"
	"loom/internal/events/eventstest"
	"loom/internal/ptyd"
	"loom/internal/workspace"
	"loom/internal/worktrees"
)

func TestChatFeedFollowsOnlySubscribedNativeRecords(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	terminal := func() (chatTarget, string) {
		term, m := notificationAgent(t, e, ws, root)
		path := providers.ClaudeTranscriptPath(providers.NativeHome(m), root, m.RootSessionID)
		write(t, path, `{"type":"user","message":{"content":"first"}}`+"\n")
		return chatTarget{ID: term.ID, WS: ws, Session: m.RootSessionID}, path
	}
	first, one := terminal()
	second, two := terminal()
	otherWS, _ := terminal()
	otherWS.WS = "another-workspace"
	otherSession, _ := terminal()
	otherSession.Session = second.Session

	c := e.window(t)
	c.Subscribe("chat", "", map[string]any{"terminals": []any{map[string]string{"path": one}}})
	if f := c.NextError("chat", time.Second); f.Code != events.CodeInvalid {
		t.Fatalf("invalid chat target: %+v", f)
	}
	expect := func(sub uint64, id string) {
		t.Helper()
		f := c.Next(3 * time.Second)
		var ids []string
		if f.Sub != sub || f.Src != "chat" || json.Unmarshal(f.Data, &ids) != nil || len(ids) != 1 || ids[0] != id {
			t.Fatalf("want only terminal %s, got %+v %s", id, f, f.Data)
		}
	}
	// size=0 simulates the client reading just before an append. Same folder
	// and even the same terminal name are insufficient without the binding.
	sub := c.Subscribe("chat", "", map[string]any{"terminals": []chatTarget{first, otherWS, otherSession}})
	expect(sub, first.ID)
	write(t, two, "unsubscribed")
	write(t, one+".new", "replacement")
	if err := os.Rename(one+".new", one); err != nil {
		t.Fatal(err)
	}
	expect(sub, first.ID)

	first.Size = int64(len("replacement"))
	sub = c.Subscribe("chat", "", map[string]any{"terminals": []chatTarget{first, second}})
	expect(sub, second.ID)
	if err := os.Remove(two); err != nil {
		t.Fatal(err)
	}
	expect(sub, second.ID)
	// Subscribe before the first write to a session file. The size
	// difference on the other target tells us registration is complete.
	first.Size = 0
	sub = c.Subscribe("chat", "", map[string]any{"terminals": []chatTarget{first, second}})
	expect(sub, first.ID)
	write(t, two, "recreated")
	expect(sub, second.ID)

	// The CLI can replace the project directory, not just a single file.
	// The existing subscription is invalidated and recovers automatically
	// once the directory returns, without requiring a re-subscribe.
	sub = c.Subscribe("chat", "", map[string]any{"terminals": []chatTarget{first}})
	expect(sub, first.ID)
	dir := filepath.Dir(one)
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	expect(sub, first.ID)
	write(t, one, "first write in new directory")
	expect(sub, first.ID)
	write(t, one, "next append")
	expect(sub, first.ID)
	c.Unsubscribe("chat")
	c.Subscribe("chat", "", nil)
	if f := c.NextError("chat", time.Second); f.Code != events.CodeInvalid {
		t.Fatalf("empty subscription: %+v", f)
	}
	if filepath.Dir(one) != filepath.Dir(two) {
		t.Fatal("test requires a shared native log directory")
	}
}

type chatFeedFixture struct {
	t      *testing.T
	base   string
	home   string
	s      *Server
	srv    *httptest.Server
	host   string
	mu     sync.Mutex
	terms  []ptyd.Info
	nextID int
}

func newChatFeedFixture(t *testing.T) *chatFeedFixture {
	t.Helper()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	for _, d := range []string{home, filepath.Join(base, "state"), filepath.Join(base, "config"), filepath.Join(base, "cache")} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("SHELL", "/bin/false")

	f := &chatFeedFixture{t: t, base: base, home: home}
	socket := filepath.Join(base, "p.sock")
	startFakeChatPTYD(t, socket, f.listTerms)
	ws := workspace.OpenAt(filepath.Join(base, "config", "loom", "workspaces.json"))
	web := fstest.MapFS{
		"index.html":        {Data: []byte(testPage)},
		"favicon.svg":       {Data: []byte("<svg/>")},
		"js/app.js":         {Data: []byte("console.log(1)")},
		"css/app.css":       {Data: []byte("body{}")},
		"vendor/xterm/x.js": {Data: []byte("x")},
		"vendor/font.woff2": {Data: []byte("w")},
		"docs/misc.md":      {Data: []byte("# misc")},
	}
	s, err := newServer(Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour}, testToken, ws, &ptyd.Client{Socket: socket}, web, "/bin/false")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	s.RG = func() string { return "" }
	s.worktreeOccupants = func(context.Context, []string, []int) (map[string][]worktrees.Occupant, error) { return nil, nil }
	f.s = s
	f.srv = httptest.NewServer(s.Handler())
	t.Cleanup(f.srv.Close)
	f.host = strings.TrimPrefix(f.srv.URL, "http://")
	return f
}

func startFakeChatPTYD(t *testing.T, socket string, list func() []ptyd.Info) {
	t.Helper()
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var closed atomic.Bool
	t.Cleanup(func() {
		closed.Store(true)
		_ = ln.Close()
		wg.Wait()
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				for !closed.Load() {
					kind, payload, err := ptyd.ReadFrame(c)
					if err != nil || kind != ptyd.FrameJSON {
						return
					}
					var req ptyd.Request
					if json.Unmarshal(payload, &req) != nil {
						return
					}
					switch req.Op {
					case "hello":
						if ptyd.WriteJSON(c, ptyd.Response{OK: true, Version: ptyd.Version, PID: os.Getpid()}) != nil {
							return
						}
					case "list":
						if ptyd.WriteJSON(c, ptyd.Response{OK: true, PID: os.Getpid(), Terminals: list()}) != nil {
							return
						}
					case "get":
						var found *ptyd.Info
						for _, info := range list() {
							if info.ID == req.ID {
								cp := info
								found = &cp
								break
							}
						}
						if found == nil {
							_ = ptyd.WriteJSON(c, ptyd.Response{OK: false, Error: "not found"})
						} else {
							_ = ptyd.WriteJSON(c, ptyd.Response{OK: true, PID: os.Getpid(), Terminal: found})
						}
					default:
						_ = ptyd.WriteJSON(c, ptyd.Response{OK: false, Error: "unsupported"})
					}
				}
			}(conn)
		}
	}()
}

func (f *chatFeedFixture) listTerms() []ptyd.Info {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.terms)
}

func (f *chatFeedFixture) window() *eventstest.Client {
	f.t.Helper()
	return eventstest.Dial(f.t, f.host, eventstest.Header(f.host, testToken), &http.Client{Transport: &http.Transport{Proxy: nil}})
}

func (f *chatFeedFixture) addAgent(ws, cwd, nativeHome string, alive bool) (chatTarget, string, string) {
	f.t.Helper()
	f.mu.Lock()
	f.nextID++
	n := f.nextID
	f.mu.Unlock()

	runID := fmt.Sprintf("run-%03d", n)
	launchID := fmt.Sprintf("launch-%03d", n)
	termID := fmt.Sprintf("term-%03d", n)
	sessID := fmt.Sprintf("11111111-1111-4111-8111-%012d", n)
	m := model.Manifest{
		ID:            runID,
		LaunchID:      launchID,
		WorkspaceID:   ws,
		CWD:           cwd,
		Profile:       model.Profile{Name: "Fake CC", Engine: "claude", Command: "fakecc", NativeHome: nativeHome},
		RootSessionID: sessID,
		NativeHome:    nativeHome,
		Created:       time.Now().UTC(),
	}
	if err := store.Create(m); err != nil {
		f.t.Fatal(err)
	}
	rawAgent, err := json.Marshal(agentMeta{Run: runID, Launch: launchID, Profile: "Fake CC", Engine: "claude"})
	if err != nil {
		f.t.Fatal(err)
	}
	f.mu.Lock()
	f.terms = append(f.terms, ptyd.Info{
		ID:    termID,
		WS:    ws,
		CWD:   cwd,
		Alive: alive,
		Agent: rawAgent,
	})
	f.mu.Unlock()
	path := providers.ClaudeTranscriptPath(nativeHome, cwd, sessID)
	return chatTarget{ID: termID, WS: ws, Session: sessID}, path, runID
}

func (f *chatFeedFixture) addRawTerminal(info ptyd.Info) {
	f.mu.Lock()
	f.terms = append(f.terms, info)
	f.mu.Unlock()
}

func expectChatIDs(t *testing.T, c *eventstest.Client, sub uint64, want ...string) {
	t.Helper()
	fr := c.Next(3 * time.Second)
	var ids []string
	if fr.Sub != sub || fr.Src != "chat" || json.Unmarshal(fr.Data, &ids) != nil {
		t.Fatalf("unexpected frame: %+v data=%s", fr, fr.Data)
	}
	slices.Sort(ids)
	wantSorted := slices.Clone(want)
	slices.Sort(wantSorted)
	if !slices.Equal(ids, wantSorted) {
		t.Fatalf("chat IDs = %q, want %q", ids, wantSorted)
	}
}

func expectNoChatFrame(t *testing.T, c *eventstest.Client, wait time.Duration) {
	t.Helper()
	if fr, err := c.TryNext(wait); err == nil {
		t.Fatalf("unexpected frame: %+v data=%s", fr, fr.Data)
	}
}

func TestChatFeedFirstCreationAtomicRenameAndParentRecovery(t *testing.T) {
	f := newChatFeedFixture(t)
	repo := filepath.Join(f.base, "repo-fresh")
	if err := os.MkdirAll(repo, 0755); err != nil {
		t.Fatal(err)
	}
	// None of fresh-home, .claude, projects, or the encoded cwd directory exist yet.
	freshHome := filepath.Join(f.base, "fresh-home", ".claude")
	target, path, _ := f.addAgent("ws-fresh", repo, freshHome, true)
	dir := filepath.Dir(path)
	if _, err := os.Stat(filepath.Join(f.base, "fresh-home")); !os.IsNotExist(err) {
		t.Fatalf("expected missing parent chain before subscribe, got err=%v", err)
	}

	c := f.window()
	sub := c.Subscribe("chat", "", map[string]any{"terminals": []chatTarget{target}})
	eventually(t, "ancestor watch installed for missing parent chain", func() bool {
		return f.s.watches.Watched() == 1
	})

	// Unrelated writes under the watched ancestor must not wake the feed.
	write(t, filepath.Join(f.base, "noise.txt"), "noise")
	write(t, filepath.Join(f.base, "other-home", "x.jsonl"), "noise")
	expectNoChatFrame(t, c, 120*time.Millisecond)

	// 1. First creation: create the full missing parent chain and write the transcript.
	write(t, path, `{"type":"user","message":{"content":"hello"}}`+"\n")
	expectChatIDs(t, c, sub, target.ID)

	// Subsequent append works directly on the stepped-down parent directory watch.
	write(t, path, `{"type":"user","message":{"content":"hello"}}`+"\n"+`{"type":"assistant","message":{"content":"world"}}`+"\n")
	expectChatIDs(t, c, sub, target.ID)

	// 2. Atomic rename replacement (same dir with identical length, then cross-dir).
	sameLen := strings.Repeat("a", len(`{"type":"user","message":{"content":"hello"}}`+"\n"+`{"type":"assistant","message":{"content":"world"}}`+"\n"))
	tmpSame := filepath.Join(dir, ".tmp-replace")
	write(t, tmpSame, sameLen)
	if err := os.Rename(tmpSame, path); err != nil {
		t.Fatal(err)
	}
	expectChatIDs(t, c, sub, target.ID)

	tmpOther := filepath.Join(f.base, "staging", "incoming.jsonl")
	write(t, tmpOther, `{"type":"user","message":{"content":"from-other-dir"}}`+"\n")
	if err := os.Rename(tmpOther, path); err != nil {
		t.Fatal(err)
	}
	expectChatIDs(t, c, sub, target.ID)

	// 3. Entire parent directory moved away, then recreated after a delay — NO re-subscribe.
	oldDir := dir + ".old"
	if err := os.Rename(dir, oldDir); err != nil {
		t.Fatal(err)
	}
	expectChatIDs(t, c, sub, target.ID)
	time.Sleep(80 * time.Millisecond)

	// Writes to the moved-away old directory must not trigger notifications.
	write(t, filepath.Join(oldDir, filepath.Base(path)), "stale\n")
	expectNoChatFrame(t, c, 100*time.Millisecond)

	write(t, path, `{"type":"user","message":{"content":"back-after-move"}}`+"\n")
	expectChatIDs(t, c, sub, target.ID)
	write(t, path, `{"type":"user","message":{"content":"append-after-move"}}`+"\n")
	expectChatIDs(t, c, sub, target.ID)

	// 4. Atomic parent directory swap (rename away + rename staged dir in) — NO re-subscribe.
	stageDir := filepath.Join(f.base, "stage-parent")
	write(t, filepath.Join(stageDir, filepath.Base(path)), `{"type":"user","message":{"content":"swapped-dir"}}`+"\n")
	if err := os.Rename(dir, dir+".old2"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(stageDir, dir); err != nil {
		t.Fatal(err)
	}
	expectChatIDs(t, c, sub, target.ID)
	// Drain any coalesced follow-up from the directory swap before testing live append.
	_, _ = c.TryNext(100 * time.Millisecond)
	write(t, path, `{"type":"user","message":{"content":"append-after-swap"}}`+"\n")
	expectChatIDs(t, c, sub, target.ID)

	// 5. Complete parent removal via RemoveAll, then recreate — NO re-subscribe.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	expectChatIDs(t, c, sub, target.ID)
	_, _ = c.TryNext(100 * time.Millisecond)
	write(t, path, `{"type":"user","message":{"content":"after-removeall"}}`+"\n")
	expectChatIDs(t, c, sub, target.ID)

	c.Unsubscribe("chat")
	eventually(t, "watches released after unsubscribe", func() bool {
		return f.s.watches.Watched() == 0
	})
}

func TestChatFeedConcurrentPanesDedupAndNoLeak(t *testing.T) {
	f := newChatFeedFixture(t)
	nativeHome := filepath.Join(f.home, ".claude")

	// Build 24 terminals across 10 unique transcript directories:
	// - 8 sharing repo0 (dir 0)
	// - 8 sharing repo1 (dir 1)
	// - 8 across repo2..repo9 (dirs 2..9)
	const totalPanes = 24
	targets := make([]chatTarget, totalPanes)
	paths := make([]string, totalPanes)
	initLine := `{"type":"user","message":{"content":"init"}}` + "\n"
	for i := range totalPanes {
		ws := "ws-a"
		repoIdx := 0
		switch {
		case i < 8:
			ws, repoIdx = "ws-a", 0
		case i < 16:
			ws, repoIdx = "ws-b", 1
		default:
			ws, repoIdx = "ws-c", i-14
		}
		repo := filepath.Join(f.base, fmt.Sprintf("repo-%d", repoIdx))
		if err := os.MkdirAll(repo, 0755); err != nil {
			t.Fatal(err)
		}
		tgt, p, _ := f.addAgent(ws, repo, nativeHome, true)
		write(t, p, initLine)
		tgt.Size = int64(len(initLine))
		targets[i] = tgt
		paths[i] = p
	}

	// Part 1: Single connection with 8 split panes, then 24 split panes.
	c := f.window()
	sub8 := c.Subscribe("chat", "", map[string]any{"terminals": targets[:8]})
	eventually(t, "8 panes in shared dir deduplicate to 1 watch", func() bool {
		return f.s.watches.Watched() == 1
	})
	for _, idx := range []int{1, 4, 7} {
		write(t, paths[idx], initLine+"delta\n")
	}
	seen := map[string]bool{}
	deadline := time.Now().Add(3 * time.Second)
	for len(seen) < 3 {
		fr, err := c.TryNext(time.Until(deadline))
		if err != nil {
			t.Fatalf("8-pane read: %v (seen=%v)", err, seen)
		}
		if fr.Sub != sub8 || fr.Src != "chat" {
			t.Fatalf("unexpected frame: %+v", fr)
		}
		var ids []string
		if err := json.Unmarshal(fr.Data, &ids); err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			seen[id] = true
		}
	}
	for _, idx := range []int{1, 4, 7} {
		if !seen[targets[idx].ID] {
			t.Fatalf("missing terminal %s in 8-pane batch: %v", targets[idx].ID, seen)
		}
	}
	if len(seen) != 3 {
		t.Fatalf("unmodified pane leaked into 8-pane notification: %v", seen)
	}

	// Upgrade the same connection to all 24 split panes across 10 directories.
	for i := range totalPanes {
		st, err := os.Stat(paths[i])
		if err != nil {
			t.Fatal(err)
		}
		targets[i].Size = st.Size()
	}
	sub24 := c.Subscribe("chat", "", map[string]any{"terminals": targets})
	eventually(t, "24 panes across 10 unique dirs hold exactly 10 watches", func() bool {
		return f.s.watches.Watched() == 10
	})
	var writeWG sync.WaitGroup
	for i := range totalPanes {
		writeWG.Add(1)
		go func(idx int) {
			defer writeWG.Done()
			write(t, paths[idx], fmt.Sprintf("%sconcurrent-24-%d\n", initLine, idx))
		}(i)
	}
	writeWG.Wait()
	seen24 := map[string]bool{}
	want24 := map[string]bool{}
	for _, tgt := range targets {
		want24[tgt.ID] = true
	}
	deadline = time.Now().Add(4 * time.Second)
	for len(seen24) < totalPanes {
		fr, err := c.TryNext(time.Until(deadline))
		if err != nil {
			t.Fatalf("24-pane read: %v (got %d/%d)", err, len(seen24), totalPanes)
		}
		if fr.Sub != sub24 || fr.Src != "chat" {
			continue
		}
		var ids []string
		if err := json.Unmarshal(fr.Data, &ids); err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			if !want24[id] {
				t.Fatalf("unexpected terminal ID %q", id)
			}
			seen24[id] = true
		}
	}
	c.Unsubscribe("chat")
	eventually(t, "24-pane watches released", func() bool {
		return f.s.watches.Watched() == 0
	})

	// Part 2: Multiple clients subscribing to the same paths deduplicate to 1 watch.
	const numClients = 6
	clients := make([]*eventstest.Client, numClients)
	subs := make([]uint64, numClients)
	sharedTargets := slices.Clone(targets[:8])
	for i := range sharedTargets {
		st, err := os.Stat(paths[i])
		if err != nil {
			t.Fatal(err)
		}
		sharedTargets[i].Size = st.Size()
	}
	// Force catch-up on sharedTargets[0] so each client proves registration completed.
	sharedTargets[0].Size = 0
	for i := range numClients {
		clients[i] = f.window()
		subs[i] = clients[i].Subscribe("chat", "", map[string]any{"terminals": sharedTargets})
		expectChatIDs(t, clients[i], subs[i], sharedTargets[0].ID)
	}
	if got := f.s.watches.Watched(); got != 1 {
		t.Fatalf("6 clients x 8 shared-dir panes watched = %d, want 1", got)
	}
	write(t, paths[3], initLine+"broadcast-all-clients\n")
	for i := range numClients {
		expectChatIDs(t, clients[i], subs[i], sharedTargets[3].ID)
	}
	for i := range numClients - 1 {
		clients[i].Unsubscribe("chat")
	}
	// Wait briefly to confirm the remaining subscriber keeps the watch alive.
	time.Sleep(50 * time.Millisecond)
	if got := f.s.watches.Watched(); got != 1 {
		t.Fatalf("remaining client lost deduplicated watch: watched=%d", got)
	}
	write(t, paths[5], initLine+"last-client-still-alive\n")
	expectChatIDs(t, clients[numClients-1], subs[numClients-1], sharedTargets[5].ID)
	for i := range numClients {
		clients[i].Unsubscribe("chat")
		clients[i].Conn.CloseNow()
	}
	c.Conn.CloseNow()
	eventually(t, "multi-client watches released", func() bool {
		return f.s.watches.Watched() == 0
	})

	// Part 3: Rapid repeated subscribe/replace/unsubscribe under concurrent writes — no leaks.
	beforeG := runtime.NumGoroutine()
	var stopWriters atomic.Bool
	var writerWG, subWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for step := 0; !stopWriters.Load(); step++ {
			idx := step % totalPanes
			if step%4 == 0 {
				tmp := paths[idx] + ".tmp"
				if os.WriteFile(tmp, []byte(fmt.Sprintf("swap-%d\n", step)), 0644) == nil {
					_ = os.Rename(tmp, paths[idx])
				}
			} else {
				_ = os.WriteFile(paths[idx], []byte(fmt.Sprintf("write-%d\n", step)), 0644)
			}
			time.Sleep(time.Millisecond)
		}
	}()

	const churnClients = 6
	const churnRounds = 30
	for cid := range churnClients {
		subWG.Add(1)
		go func(id int) {
			defer subWG.Done()
			cli := f.window()
			defer cli.Conn.CloseNow()
			for r := range churnRounds {
				start := (id*3 + r) % (totalPanes - 4)
				end := min(start+4+r%5, totalPanes)
				batch := targets[start:end]
				cli.Subscribe("chat", "", map[string]any{"terminals": batch})
				if r%3 == 0 {
					cli.Unsubscribe("chat")
				}
				time.Sleep(time.Duration(r%3) * time.Millisecond)
			}
			cli.Unsubscribe("chat")
		}(cid)
	}
	subWG.Wait()
	stopWriters.Store(true)
	writerWG.Wait()

	eventually(t, "no leaked watches after rapid subscribe/unsubscribe churn", func() bool {
		return f.s.watches.Watched() == 0
	})
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "no goroutine leak after server close", func() bool {
		return runtime.NumGoroutine() <= beforeG+4
	})
}

func TestChatFeedCrossWorkspaceAndUnboundIsolation(t *testing.T) {
	f := newChatFeedFixture(t)
	nativeHome := filepath.Join(f.home, ".claude")
	repoA := filepath.Join(f.base, "repo-A")
	repoB := filepath.Join(f.base, "repo-B")
	repoUnbound := filepath.Join(f.base, "repo-unbound")
	for _, d := range []string{repoA, repoB, repoUnbound} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}

	initLine := `{"type":"user","message":{"content":"seed"}}` + "\n"
	tA1, pA1, _ := f.addAgent("ws-A", repoA, nativeHome, true)
	tA2, pA2, _ := f.addAgent("ws-A", repoA, nativeHome, true)
	tB1, pB1, _ := f.addAgent("ws-B", repoB, nativeHome, true)
	_, pB2, _ := f.addAgent("ws-B", repoB, nativeHome, true)
	tUnbound, pUnbound, _ := f.addAgent("", repoUnbound, nativeHome, true)
	tDead, pDead, _ := f.addAgent("ws-A", repoA, nativeHome, false)
	tExited, pExited, exitedRun := f.addAgent("ws-A", repoA, nativeHome, true)
	exitedAt := time.Now().UTC()
	if err := store.Write(exitedRun, "runtime.json", model.Runtime{Exited: &exitedAt}); err != nil {
		t.Fatal(err)
	}
	f.addRawTerminal(ptyd.Info{ID: "shell-plain", WS: "ws-A", CWD: repoA, Alive: true})

	for _, p := range []string{pA1, pA2, pB1, pB2, pUnbound, pDead, pExited} {
		write(t, p, initLine)
	}
	seedSize := int64(len(initLine))
	tA1.Size, tB1.Size = seedSize, seedSize

	cA := f.window()
	cB := f.window()

	// Invalid requests must be rejected explicitly.
	for _, bad := range []struct {
		name   string
		ws     string
		params map[string]any
	}{
		{"top-level ws on window feed", "ws-A", map[string]any{"terminals": []chatTarget{tA1}}},
		{"empty terminals", "", map[string]any{"terminals": []chatTarget{}}},
		{"missing id", "", map[string]any{"terminals": []chatTarget{{WS: "ws-A", Session: tA1.Session}}}},
		{"missing ws", "", map[string]any{"terminals": []chatTarget{{ID: tA1.ID, Session: tA1.Session}}}},
		{"missing session", "", map[string]any{"terminals": []chatTarget{{ID: tA1.ID, WS: "ws-A"}}}},
		{"negative size", "", map[string]any{"terminals": []chatTarget{{ID: tA1.ID, WS: "ws-A", Session: tA1.Session, Size: -1}}}},
		{"raw path without binding", "", map[string]any{"terminals": []any{map[string]any{"path": pB1}}}},
	} {
		cA.Subscribe("chat", bad.ws, bad.params)
		if fr := cA.NextError("chat", time.Second); fr.Code != events.CodeInvalid {
			t.Fatalf("%s: got error %+v, want %s", bad.name, fr, events.CodeInvalid)
		}
	}

	// Client A subscribes to its own tA1 plus spoofed cross-workspace,
	// cross-session, unbound, plain-shell, dead, and exited targets.
	subA := cA.Subscribe("chat", "", map[string]any{"terminals": []chatTarget{
		tA1,
		{ID: tB1.ID, WS: "ws-A", Session: tB1.Session, Size: 0},      // cross-workspace spoof
		{ID: tA2.ID, WS: "ws-A", Session: tB1.Session, Size: 0},      // cross-session spoof
		{ID: tUnbound.ID, WS: "ws-A", Session: tUnbound.Session},     // unbound terminal (info.WS=="")
		{ID: "shell-plain", WS: "ws-A", Session: tA1.Session},        // plain shell (no agent)
		{ID: tDead.ID, WS: "ws-A", Session: tDead.Session, Size: 0},  // exited pty
		{ID: tExited.ID, WS: "ws-A", Session: tExited.Session},       // exited runtime.json
		{ID: "no-such-term", WS: "ws-A", Session: tA1.Session},       // unknown terminal
	}})
	subB := cB.Subscribe("chat", "", map[string]any{"terminals": []chatTarget{tB1}})

	// Only dirA (for tA1) and dirB (for tB1) should be watched — repoUnbound must NOT be watched.
	eventually(t, "exactly two isolated workspace directories watched", func() bool {
		return f.s.watches.Watched() == 2
	})

	// Mutate every cross-workspace, unsubscribed, unbound, dead, and rogue file.
	write(t, pB1, initLine+"wsB-update\n")
	write(t, pB2, initLine+"wsB-unsubscribed\n")
	write(t, pA2, initLine+"wsA-unsubscribed-same-dir\n")
	write(t, pUnbound, initLine+"unbound-update\n")
	write(t, pDead, initLine+"dead-update\n")
	write(t, pExited, initLine+"exited-update\n")
	write(t, filepath.Join(filepath.Dir(pA1), "rogue.jsonl"), "rogue\n")

	expectChatIDs(t, cB, subB, tB1.ID)
	expectNoChatFrame(t, cA, 150*time.Millisecond)

	// Now mutate tA1: only Client A receives [tA1.ID], and Client B stays silent.
	write(t, pA1, initLine+"wsA-legit-update\n")
	expectChatIDs(t, cA, subA, tA1.ID)
	expectNoChatFrame(t, cB, 150*time.Millisecond)

	cA.Unsubscribe("chat")
	cB.Unsubscribe("chat")
	eventually(t, "isolation test watches released", func() bool {
		return f.s.watches.Watched() == 0
	})
}

func TestChatFeedResolvesExternalTerminals(t *testing.T) {
	f := newChatFeedFixture(t)
	repoA := filepath.Join(f.base, "repo-ext-a")
	repoB := filepath.Join(f.base, "repo-ext-b")
	outside := filepath.Join(f.base, "outside-ext")
	for _, d := range []string{repoA, repoB, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	projA, wsA, err := f.s.WS.CreateProject("ext-a", repoA)
	if err != nil {
		t.Fatal(err)
	}
	wsTie, err := f.s.WS.Create("ext-a-tie", projA.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, wsB, err := f.s.WS.CreateProject("ext-b", repoB)
	if err != nil {
		t.Fatal(err)
	}

	sessA := "22222222-2222-4222-8222-000000000001"
	sessOut := "22222222-2222-4222-8222-000000000002"
	nativeHome := filepath.Join(f.home, ".claude")
	pathA := providers.ClaudeTranscriptPath(nativeHome, repoA, sessA)
	pathOut := providers.ClaudeTranscriptPath(nativeHome, outside, sessOut)
	seed := `{"type":"user","message":{"content":"ext-init"}}` + "\n"
	write(t, pathA, seed)
	write(t, pathOut, seed)

	const extInA = "hc-ext-in-a"
	const extOut = "hc-ext-out"
	f.addRawTerminal(ptyd.Info{
		ID:       extInA,
		External: true,
		WS:       "",
		CWD:      repoA,
		CwdNow:   repoA,
		Alive:    true,
		PID:      os.Getpid(),
	})
	f.addRawTerminal(ptyd.Info{
		ID:       extOut,
		External: true,
		WS:       "",
		CWD:      outside,
		CwdNow:   outside,
		Alive:    true,
		PID:      os.Getpid(),
	})

	origFG, origBind, origLive := chatForegroundProcesses, chatBindManualSession, chatLiveUnmanagedIdentity
	t.Cleanup(func() {
		chatForegroundProcesses, chatBindManualSession, chatLiveUnmanagedIdentity = origFG, origBind, origLive
	})
	chatForegroundProcesses = func(pid int) []providers.ForegroundProcess {
		return []providers.ForegroundProcess{{PID: pid, Start: "ext-start", Name: "claude", Argv: []string{"claude"}}}
	}
	chatBindManualSession = func(*Server, context.Context, string, []providers.ForegroundProcess, string) (providers.ManualSession, bool, bool) {
		return providers.ManualSession{}, false, false
	}
	startedAt := time.Now().UTC()
	chatLiveUnmanagedIdentity = func(_ *Server, info ptyd.Info) (string, string, string, terminalAgentIdentity, string) {
		switch info.ID {
		case extInA:
			return "claude", "claude", "Claude Code", terminalAgentIdentity{
				Engine: "claude", PID: info.PID, Start: "ext-start", Started: startedAt, Session: sessA,
			}, pathA
		case extOut:
			return "claude", "claude", "Claude Code", terminalAgentIdentity{
				Engine: "claude", PID: info.PID, Start: "ext-start", Started: startedAt, Session: sessOut,
			}, pathOut
		default:
			return "", "", "", terminalAgentIdentity{}, ""
		}
	}

	// 1. Subscribing with the matching workspace receives catch-up and live updates.
	c := f.window()
	subA := c.Subscribe("chat", "", map[string]any{
		"terminals": []chatTarget{{ID: extInA, WS: wsA.ID, Session: sessA, Size: 0}},
	})
	expectChatIDs(t, c, subA, extInA)
	write(t, pathA, seed+`{"type":"assistant","message":{"content":"ext-live"}}`+"\n")
	expectChatIDs(t, c, subA, extInA)

	// 2. Equal-depth sibling workspace tie-breaking honors preferredWS (t.WS).
	subTie := c.Subscribe("chat", "", map[string]any{
		"terminals": []chatTarget{{ID: extInA, WS: wsTie.ID, Session: sessA, Size: 0}},
	})
	expectChatIDs(t, c, subTie, extInA)
	write(t, pathA, seed+`{"type":"assistant","message":{"content":"ext-tie-live"}}`+"\n")
	expectChatIDs(t, c, subTie, extInA)

	// 3. Non-matching workspace and out-of-workspace external terminals are rejected.
	c.Subscribe("chat", "", map[string]any{
		"terminals": []chatTarget{
			{ID: extInA, WS: wsB.ID, Session: sessA, Size: 0},
			{ID: extOut, WS: wsA.ID, Session: sessOut, Size: 0},
		},
	})
	eventually(t, "rejected external targets release prior watches", func() bool {
		return f.s.watches.Watched() == 0
	})
	expectNoChatFrame(t, c, 120*time.Millisecond)
	write(t, pathA, seed+"wrong-ws-update\n")
	write(t, pathOut, seed+"outside-update\n")
	expectNoChatFrame(t, c, 120*time.Millisecond)

	c.Unsubscribe("chat")
	eventually(t, "external chat feed watches released", func() bool {
		return f.s.watches.Watched() == 0
	})
}
