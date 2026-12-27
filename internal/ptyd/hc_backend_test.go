package ptyd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"loom/internal/herdrcore"
)

func newHCPipeBackend(t *testing.T, dial func(context.Context, string) (net.Conn, error)) (*hcBackend, herdrcore.ClientOptions) {
	t.Helper()
	b := newHCBackend("inst")
	b.sockPath, b.resolved = filepath.Join(shortTemp(t), "hc.sock"), true
	opts := herdrcore.ClientOptions{Socket: b.sockPath, Owned: &b.owned, DialFunc: dial}
	fc, err := herdrcore.NewFramedClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	b.fc = fc
	return b, opts
}

func newHCReadoptServer(t *testing.T, dial func(context.Context, string) (net.Conn, error)) (*Server, string) {
	t.Helper()
	b, opts := newHCPipeBackend(t, dial)
	probe, err := herdrcore.NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	b.probeClient = probe
	s := &Server{backend: b, terms: make(map[string]*terminal), loginArgv: []string{"/bin/sh", "-l"}}
	b.BindServer(s)
	t.Cleanup(s.CloseDetach)
	return s, filepath.Join(filepath.Dir(b.sockPath), SocketName)
}

func seedHCManifest(t *testing.T, socket string, entries ...ManifestEntry) RestorePaths {
	t.Helper()
	paths := PathsFor(socket)
	if err := writeAtomic(paths.Manifest, manifestFile{Version: 1, Terminals: entries}); err != nil {
		t.Fatal(err)
	}
	return paths
}

func checkHCManifestIDs(t *testing.T, paths RestorePaths, want string) {
	t.Helper()
	live, err := readManifest(paths.Manifest)
	if got := ids(live.Terminals); err != nil || got != want {
		t.Errorf("live manifest = %q, want %q (err=%v)", got, want, err)
	}
}

func TestHCReadoptMissingSocketOffersRestore(t *testing.T) {
	t.Parallel()
	s, socket := newHCReadoptServer(t, func(context.Context, string) (net.Conn, error) {
		return nil, syscall.ENOENT
	})
	paths := seedHCManifest(t, socket, ManifestEntry{ID: "gone"})
	if n, err := s.backend.ClaimOrReadopt(s, socket, paths); n != 1 || err != nil {
		t.Fatalf("missing core offered %d terminals, err=%v", n, err)
	}
	if pending, err := Restorable(paths); err != nil || ids(pending) != "gone" {
		t.Fatalf("restore list = %q, err=%v", ids(pending), err)
	}
	if _, err := os.Stat(paths.Manifest); !os.IsNotExist(err) {
		t.Fatalf("claimed manifest still present: %v", err)
	}
}

func TestHCReadoptUnconfirmedKeepsManifest(t *testing.T) {
	t.Parallel()
	s, socket := newHCReadoptServer(t, func(context.Context, string) (net.Conn, error) {
		return nil, syscall.ENOTDIR
	})
	paths := seedHCManifest(t, socket, ManifestEntry{ID: "a"}, ManifestEntry{ID: "b"})
	if err := writeAtomic(paths.Restore, manifestFile{Version: 1, Terminals: []ManifestEntry{{ID: "old"}}}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.backend.ClaimOrReadopt(s, socket, paths); n != 0 || !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("unconfirmed probe offered %d terminals, err=%v", n, err)
	}
	// Listen continues serving new terminals after a failed claim. Its next
	// flush (including a detach shutdown) must not erase the unresolved ones.
	s.startPersist(socket)
	s.mu.Lock()
	s.terms["new"] = &terminal{meta: Info{ID: "new", Alive: true}}
	s.mu.Unlock()
	s.CloseDetach()
	checkHCManifestIDs(t, paths, "a,b,new")
	if pending, err := Restorable(paths); err != nil || ids(pending) != "old" {
		t.Errorf("restore list after failed probe = %q, err=%v", ids(pending), err)
	}
}

func TestHCReadoptRetriesDisconnectedList(t *testing.T) {
	t.Parallel()
	pid := os.Getpid()
	live := herdrcore.Terminal{
		Address: "t1", PID: &pid, State: "live",
		Labels: map[string]string{"argo.owned": "1", "argo.instance": "inst", "argo.id": "keep"},
	}
	calls := 0
	peer := hcRPCScript{
		"terminal.list": func(raw json.RawMessage) any {
			var params herdrcore.ListParams
			if err := json.Unmarshal(raw, &params); err != nil || !params.All ||
				params.Labels["argo.owned"] != "1" || params.Labels["argo.instance"] != "inst" {
				t.Errorf("terminal.list = %s, err=%v", raw, err)
			}
			calls++
			if calls <= 3 {
				return nil // Drop both first-start probes, then the next startup's first probe.
			}
			return herdrcore.ListResult{Terminals: []herdrcore.Terminal{live}}
		},
		"terminal.attach": func(raw json.RawMessage) any {
			var p herdrcore.AttachParams
			if err := json.Unmarshal(raw, &p); err != nil || !p.Resumed || p.Observe || p.History != hcAttachHistoryLines {
				t.Errorf("owned readoption: %s, err=%v", raw, err)
			}
			return herdrcore.AttachResult{Terminal: live, Channel: 11}
		},
		"terminal.get": hcReply(live),
		"doc.get":      hcReply(herdrcore.DocGetResult{}),
	}.peer(t)
	s, socket := newHCReadoptServer(t, peer.dial(t))
	paths := seedHCManifest(t, socket, ManifestEntry{ID: "keep", WS: "ws"}, ManifestEntry{ID: "gone"})
	if n, err := s.backend.ClaimOrReadopt(s, socket, paths); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("disconnected core offered %d terminals, err=%v", n, err)
	}
	s.startPersist(socket)
	term, err := s.lookup("keep")
	if err != nil || calls != 4 {
		t.Fatalf("readoption after %d probes: %v", calls, err)
	}
	if info := term.info(); !info.Alive || info.PID != pid || info.HCAddr != live.Address || info.WS != "ws" {
		t.Fatalf("readopted terminal = %+v", info)
	}
	checkHCManifestIDs(t, paths, "keep")
	if pending, err := Restorable(paths); err != nil || ids(pending) != "gone" {
		t.Fatalf("restore list = %q, err=%v", ids(pending), err)
	}
}

func TestHCReadoptFailedAttachKeepsEntry(t *testing.T) {
	t.Parallel()
	for _, cause := range []string{"attach refused", "address reused", "PID changed", "finished on attach", "duplicate HC ID"} {
		t.Run(cause, func(t *testing.T) {
			pid := os.Getpid()
			live := herdrcore.Terminal{Address: "t1", PID: &pid, State: "live", Labels: buildHCLabels("inst", sessionStartSpec{ID: "a"})}
			s, socket := newHCReadoptServer(t, hcPipe(t, func(method string, _ json.RawMessage) any {
				switch method {
				case "terminal.list":
					if cause == "duplicate HC ID" {
						second := live
						second.Address = "t2"
						return herdrcore.ListResult{Terminals: []herdrcore.Terminal{live, second}}
					}
					return herdrcore.ListResult{Terminals: []herdrcore.Terminal{live}}
				case "terminal.attach":
					reused := live
					switch cause {
					case "duplicate HC ID":
						t.Error("attached despite ambiguous HC ID")
					case "attach refused":
						return &herdrcore.Error{Kind: "denied", Message: "not allowed"}
					case "address reused":
						reused.Labels = nil
					case "PID changed":
						other := pid + 1
						reused.PID = &other
					case "finished on attach":
						reused.State, reused.PID = "finished", nil
					}
					return herdrcore.AttachResult{Channel: 1, Terminal: reused}
				case "doc.get":
					return herdrcore.DocGetResult{}
				}
				t.Errorf("unexpected HC RPC %q", method)
				return nil
			}))
			paths := seedHCManifest(t, socket, ManifestEntry{ID: "a"})
			if n, err := s.backend.ClaimOrReadopt(s, socket, paths); n != 0 || err == nil {
				t.Errorf("failed attach offered %d entries, err=%v", n, err)
			}
			if _, err := s.lookup("a"); err == nil {
				t.Error("attached to a different terminal")
			}
			checkHCManifestIDs(t, paths, "a")
			if pending, err := Restorable(paths); err != nil || len(pending) != 0 {
				t.Errorf("unexpected restore entries: %q, %v", ids(pending), err)
			}
		})
	}
}

func TestHCReadoptContinuesPastUnconfirmedEntries(t *testing.T) {
	t.Parallel()
	live := liveTestHC()
	live.Labels = buildHCLabels("inst", sessionStartSpec{ID: "ready"})
	pending := herdrcore.Terminal{Address: "t2", State: "live", Labels: buildHCLabels("inst", sessionStartSpec{ID: "pending"})}
	peer := hcRPCScript{
		"terminal.list":   hcReply(herdrcore.ListResult{Terminals: []herdrcore.Terminal{pending, live}}),
		"terminal.attach": hcReply(herdrcore.AttachResult{Channel: 1, Terminal: live}),
		"terminal.get":    hcReply(live),
	}.peer(t)
	s, socket := newHCReadoptServer(t, peer.dial(t))
	paths := seedHCManifest(t, socket, ManifestEntry{ID: "pending"}, ManifestEntry{ID: "ready"})
	s.startPersist(socket)
	term, err := s.lookup("ready")
	if err != nil || term.info().HCAddr != live.Address {
		t.Fatalf("healthy terminal skipped after incomplete PID: %v", err)
	}
	s.CloseDetach()
	checkHCManifestIDs(t, paths, "pending,ready")
}

func TestHCReadoptNullListKeepsManifest(t *testing.T) {
	t.Parallel()
	peer := hcRPCScript{"terminal.list": hcReply(json.RawMessage("null"))}.peer(t)
	s, socket := newHCReadoptServer(t, peer.dial(t))
	paths := seedHCManifest(t, socket, ManifestEntry{ID: "saved"})
	if n, err := s.backend.ClaimOrReadopt(s, socket, paths); err == nil || n != 0 {
		t.Errorf("null list offered %d entries, err=%v", n, err)
	}
	checkHCManifestIDs(t, paths, "saved")
}

func TestHCSharedSweepKeepsForeignTabs(t *testing.T) {
	t.Parallel()
	doc := json.RawMessage(`{"spaces":[{"id":"s","tabs":[
		{"id":"a","name":"Persona","root":{"type":"block","content":{"terminal":"t1"}}},
		{"id":"b","name":"Other","root":{"type":"block","content":{"terminal":"t2"}}},
		{"id":"c","name":"Owned","root":{"type":"block","content":{"terminal":"t3"}}},
		{"id":"d","name":"Gone","root":{"type":"block","content":{"terminal":"t4"}}},
		{"id":"e","name":"Remote","root":{"type":"block","content":{"terminal":"mac/t1"}}}
	]}]}`)
	var titles map[string]string
	s, socket := newHCReadoptServer(t, hcPipe(t, func(method string, raw json.RawMessage) any {
		switch method {
		case "doc.get":
			return herdrcore.DocGetResult{Value: doc, Version: 11}
		case "terminal.list":
			return herdrcore.ListResult{Terminals: []herdrcore.Terminal{
				{Address: "t1", State: "finished"},
				{Address: "t2", State: "finished", Labels: buildHCLabels("other", sessionStartSpec{ID: "b"})},
				{Address: "t3", State: "finished", Labels: buildHCLabels("inst", sessionStartSpec{ID: "c"})},
			}}
		case "doc.set":
			var update herdrcore.DocGetResult
			if err := json.Unmarshal(raw, &update); err != nil || update.Version != 11 {
				t.Errorf("layout update: %s, err=%v", raw, err)
			}
			titles = herdrcore.ExtractHerdrAppTabTitles(update.Value)
			return herdrcore.DocSetResult{Version: 12}
		}
		t.Errorf("unexpected RPC %q", method)
		return nil
	}))
	if _, err := s.backend.ClaimOrReadopt(s, socket, PathsFor(socket)); err != nil {
		t.Fatal(err)
	}
	if len(titles) != 3 || titles["t1"] != "Persona" || titles["t2"] != "Other" || titles["mac/t1"] != "Remote" {
		t.Fatalf("startup sweep kept tabs %v", titles)
	}
}

func TestHCSharedDiscoveryPreservesOwnedID(t *testing.T) {
	t.Parallel()
	live := liveTestHC()
	peer := hcRPCScript{
		"terminal.list":   hcReply(herdrcore.ListResult{Terminals: []herdrcore.Terminal{live}}),
		"terminal.attach": hcReply(herdrcore.AttachResult{Channel: 1, Terminal: live}),
	}.peer(t)
	s, _ := newHCReadoptServer(t, peer.dial(t))
	owned := &terminal{meta: Info{ID: "hc-t1", Alive: true, HCAddr: "t2"}}
	s.terms[owned.meta.ID] = owned
	s.backend.SyncExternal(s, owned.meta.ID)
	if got, err := s.lookup(owned.meta.ID); err != nil || got != owned || owned.closing.Load() {
		t.Fatalf("external discovery displaced a non-external terminal, err=%v", err)
	}
}

const personaTab = `{"spaces":[{"id":"s","name":"Project","tabs":[
	{"id":"a","name":"From Persona","root":{"content":{"terminal":"t1"}}}
]}]}`

func TestHCSharedPersonaDiscovery(t *testing.T) {
	t.Parallel()
	live := liveTestHC()
	live.Cwd, live.Title = t.TempDir(), "shell"
	live.Foreground = &herdrcore.Foreground{PID: *live.PID, Cwd: t.TempDir()}
	live.Labels = map[string]string{"herdr.space": "s", "herdr.tab": "a"}
	var attaches atomic.Uint32
	peer := hcRPCScript{
		"doc.get": hcReply(herdrcore.DocGetResult{Version: 1, Value: json.RawMessage(personaTab)}),
		"terminal.list": hcReply(herdrcore.ListResult{Terminals: []herdrcore.Terminal{
			live, {Address: "t2", State: "finished", PID: live.PID},
			{Address: "remote/t1", State: "live", PID: live.PID},
			{Address: "t3", State: "live", PID: live.PID, Labels: buildHCLabels("other", sessionStartSpec{ID: "owned"})},
		}}),
		"terminal.get": hcReply(live),
		"terminal.attach": func(raw json.RawMessage) any {
			var p herdrcore.AttachParams
			if err := json.Unmarshal(raw, &p); err != nil || p.Terminal != live.Address || !p.Resumed || !p.Observe || p.History != 0 || !p.ResizeNotifications {
				t.Errorf("expected passive discovery: %s, err=%v", raw, err)
			}
			return herdrcore.AttachResult{Channel: attaches.Add(1), Terminal: live}
		},
	}.peer(t)
	s, _ := newHCReadoptServer(t, peer.dial(t))
	b := s.backend.(*hcBackend)
	b.applyHerdrAppDocTitles(t.Context(), b.fc, true)
	// Looking up a different address must not suppress the first full list.
	b.SyncExternal(s, "hc-t2")
	b.SyncExternal(s, "")
	if attaches.Load() != 1 {
		t.Errorf("targeted lookup hid live terminal from full list: attaches=%d", attaches.Load())
	}
	term, err := s.lookup("hc-t1")
	if err != nil {
		t.Fatal(err)
	}
	term.cwd.proc = func(int) string { return live.Foreground.Cwd }
	list := s.request(Request{Op: "list"})
	if !list.OK || len(list.Terminals) != 1 || attaches.Load() != 1 {
		t.Fatalf("relist: %+v, attaches=%d", list, attaches.Load())
	}
	got := list.Terminals[0]
	if !got.External || got.WS != "" || got.CWD != live.Cwd || got.CwdNow != live.Foreground.Cwd {
		t.Errorf("external directory: start=%q now=%q, want %q and %q", got.CWD, got.CwdNow, live.Cwd, live.Foreground.Cwd)
	}
	if !got.Pinned || got.Title != "From Persona" {
		t.Errorf("initial Persona title = %q pinned=%t", got.Title, got.Pinned)
	}
	if err := term.inputAuto([]byte("reply")); err == nil {
		t.Error("an automatic reply took over the passive viewer")
	}
	if attaches.Load() != 1 {
		t.Error("automatic reply opened an interactive channel")
	}
}

func TestHCSharedPersonaReconnectRenameAndExit(t *testing.T) {
	t.Parallel()
	live := liveTestHC()
	var finished, reused atomic.Bool
	var opens, sets, labels atomic.Uint32
	var unavailable atomic.Int32
	exhausted := make(chan struct{}, 1)
	attached := make(chan uint32, 4)
	input := make(chan string, 2)
	peer := hcRPCScript{
		"terminal.list": func(json.RawMessage) any {
			if finished.Load() {
				return herdrcore.ListResult{Terminals: []herdrcore.Terminal{}}
			}
			return herdrcore.ListResult{Terminals: []herdrcore.Terminal{live}}
		},
		"terminal.get": func(json.RawMessage) any {
			if unavailable.Load() > 0 {
				if unavailable.Add(-1) == 0 {
					exhausted <- struct{}{}
				}
				return &herdrcore.Error{Kind: "unavailable", Message: "restarting"}
			}
			got := live
			if reused.Load() {
				got.CreatedMs++
			} else if finished.Load() {
				sig := 15
				got.State, got.PID, got.Signal = "finished", nil, &sig
			}
			return got
		},
		"terminal.attach": func(raw json.RawMessage) any {
			ch := opens.Add(1)
			var p herdrcore.AttachParams
			if err := json.Unmarshal(raw, &p); err != nil || !p.Resumed || p.Observe != (ch != 3) || p.History != 0 || (p.Display != nil) != (ch == 3) {
				t.Errorf("attach %d: %s, err=%v", ch, raw, err)
			}
			attached <- ch
			return herdrcore.AttachResult{Channel: ch, Terminal: live}
		},
		"doc.get": hcReply(herdrcore.DocGetResult{Version: 1, Value: json.RawMessage(personaTab)}),
		"doc.set": func(raw json.RawMessage) any {
			var p herdrcore.DocGetResult
			if err := json.Unmarshal(raw, &p); err != nil || p.Version != 1 || herdrcore.ExtractHerdrAppTabTitles(p.Value)["t1"] != "Mine" {
				t.Errorf("unexpected rename: %s", raw)
			}
			sets.Add(1)
			return herdrcore.DocSetResult{Version: 2}
		},
		"terminal.label": func(raw json.RawMessage) any {
			var p struct{ Labels map[string]string }
			if err := json.Unmarshal(raw, &p); err != nil || len(p.Labels) != 1 || p.Labels["where"] != "Project / Mine" {
				t.Errorf("unexpected labels: %s", raw)
			}
			labels.Add(1)
			return live
		},
	}.peer(t)
	peer.peers = make(chan net.Conn, 4)
	peer.frame = func(ch uint32, kind byte, data []byte) {
		if kind == herdrcore.FrameData {
			if ch != 3 {
				t.Errorf("input on observer %d", ch)
			}
			input <- string(data)
		}
	}
	s, _ := newHCReadoptServer(t, peer.dial(t))
	b := s.backend.(*hcBackend)
	if _, err := b.fc.Connect(t.Context()); err != nil {
		t.Fatal(err)
	}
	term, err := s.lookup("hc-t1")
	if err != nil {
		t.Fatal(err)
	}
	awaitHC(t, attached, "discovery")
	b.applyHerdrAppDocTitles(t.Context(), b.fc, true)
	if info := term.info(); !info.Pinned || info.Title != "From Persona" {
		t.Errorf("late document seed: title=%q pinned=%t", info.Title, info.Pinned)
	}
	if resp := s.request(Request{Op: "rename", ID: "hc-t1", Title: "Mine"}); !resp.OK {
		t.Fatal(resp.Error)
	}
	if err := term.sess.(*hcSession).setDisplay(decodeDisplay(t, displayColors)); err != nil {
		t.Fatal(err)
	}
	unavailable.Store(2)
	_ = peer.nextPeer(t).Close()
	next := peer.nextPeer(t)
	awaitHC(t, exhausted, "second unavailable reply")
	b.SyncExternal(s, "hc-t1")
	awaitHC(t, attached, "passive reconnect after relist")
	if err := term.input([]byte("key")); err != nil {
		t.Fatal(err)
	}
	if got := awaitHC(t, input, "interactive input"); got != "key" {
		t.Fatalf("input = %q", got)
	}
	awaitHC(t, attached, "interactive channel")
	// The next automatic reconnect must go back to observation.
	_ = next.Close()
	next = peer.nextPeer(t)
	awaitHC(t, attached, "passive reconnect after input")
	sendTestHC(t, next, 4, herdrcore.FrameData, "\x1b]0;auto\x07tail")
	// Persona closes the terminal while the core is unavailable. The next
	// live-only list omits it, but terminal.get still has its exit status.
	unavailable.Store(2)
	sendTestHC(t, next, 4, herdrcore.FrameClose, `{}`)
	awaitHC(t, exhausted, "outage during close")
	finished.Store(true)
	b.SyncExternal(s, "")
	awaitHC(t, term.exited, "Persona close")
	if info := term.info(); info.Alive || info.ExitCode == nil || *info.ExitCode != 143 || !info.Pinned || info.Title != "Mine" {
		t.Fatalf("after close: %+v", info)
	}
	if got := string(term.replay.Bytes()); !strings.HasSuffix(got, "tail") {
		t.Errorf("last output = %q", got)
	}
	reused.Store(true)
	b.SyncExternal(s, "hc-t1")
	term.sess.OnRename("stale")
	if opens.Load() != 4 || sets.Load() != 1 || labels.Load() != 1 {
		t.Errorf("attaches=%d doc.set=%d terminal.label=%d", opens.Load(), sets.Load(), labels.Load())
	}
}

func TestHCSharedExternalReplacementAndDetach(t *testing.T) {
	t.Parallel()
	ht := liveTestHC()
	name := "shared"
	ht.Name = &name
	ht.Labels = map[string]string{"owner": "persona"}
	var attempts uint32
	s, _ := newHCReadoptServer(t, hcPipe(t, func(method string, _ json.RawMessage) any {
		switch method {
		case "terminal.list":
			return herdrcore.ListResult{Terminals: []herdrcore.Terminal{ht}}
		case "terminal.attach":
			attempts++
			if attempts == 2 {
				return &herdrcore.Error{Kind: "denied", Message: "no attach"}
			}
			return herdrcore.AttachResult{Channel: attempts, Terminal: ht}
		}
		t.Errorf("automatic external cleanup RPC %s", method)
		return nil
	}))
	const id = "hc-t1"
	discover := func() *terminal {
		t.Helper()
		s.backend.SyncExternal(s, id)
		term, err := s.lookup(id)
		if err != nil || !term.meta.External || !term.sess.(*hcSession).external {
			t.Fatalf("external adoption: %v", err)
		}
		return term
	}
	events := make(chan Event, 8)
	s.subs = map[chan Event]net.Conn{events: nil}
	first := discover()
	ht.Turn++
	if discover() != first || attempts != 1 {
		t.Fatal("next turn replaced the live terminal")
	}
	first.mu.Lock()
	first.meta.Title, first.pinned = "Pinned", true
	first.mu.Unlock()
	ht.CreatedMs++
	ht.Turn = 0
	if discover() != first || attempts != 2 || first.closing.Load() {
		t.Fatal("failed replacement discarded the previous attachment")
	}
	replacement := discover()
	if replacement == first || !first.closing.Load() || attempts != 3 {
		t.Fatal("new terminal at the same address did not replace the stale attachment")
	}
	replacement.mu.Lock()
	if replacement.pinned {
		t.Error("address reuse inherited the previous user's title")
	}
	replacement.meta.Title, replacement.pinned, replacement.outputError = "Mine", true, "read-failed"
	replacement.mu.Unlock()
	recovered := discover()
	recovered.mu.Lock()
	pinned, title := recovered.pinned, recovered.meta.Title
	recovered.mu.Unlock()
	if recovered == replacement || !pinned || title != "Mine" {
		t.Fatal("retry of the same terminal lost its pinned title")
	}
	if entries, ok := s.liveEntries(); !ok || len(entries) != 0 {
		t.Fatalf("external entries persisted: %v", entries)
	}
	s.CloseDetach()
	for _, term := range []*terminal{first, replacement, recovered} {
		waitOutputEndReader(t, term)
		awaitHC(t, term.exited, "detached waiter")
		if ev := awaitHC(t, events, "registration"); ev.Type != "created" || ev.ID != id {
			t.Fatalf("unexpected notification: %+v", ev)
		}
	}
	if !recovered.closing.Load() || len(events) != 0 {
		t.Fatal("detach left a live session or a late notification")
	}
}

func TestHCSharedFiltersOwnershipBeforeClaimAndCleanup(t *testing.T) {
	t.Parallel()
	pid := os.Getpid()
	owned := buildHCLabels("inst", sessionStartSpec{ID: "saved"})
	other := buildHCLabels("other", sessionStartSpec{ID: "saved"})
	list := []herdrcore.Terminal{
		{Address: "owned", State: "live", PID: &pid, Labels: owned},
		{Address: "finished", State: "finished", Labels: buildHCLabels("inst", sessionStartSpec{ID: "closed"})},
		{Address: "external", State: "finished", Labels: map[string]string{"owner": "persona"}},
		{Address: "other", State: "live", PID: &pid, Labels: other},
		{Address: "other-closed", State: "finished", Labels: other},
		{Address: "machine/t1", State: "finished", Labels: owned},
		{Address: "machine/t2", State: "live", PID: &pid, Labels: owned},
		{Address: "reused", State: "finished", Labels: buildHCLabels("inst", sessionStartSpec{ID: "old"})},
	}
	var calls []string
	dial := hcPipe(t, func(method string, raw json.RawMessage) any {
		var params struct{ Terminal string }
		if err := json.Unmarshal(raw, &params); err != nil {
			t.Error(err)
		}
		switch method {
		case "terminal.list":
			// A shared endpoint can also list remote terminals. Enforce the
			// ownership labels locally before any destructive operation.
			return herdrcore.ListResult{Terminals: list}
		case "terminal.get":
			if params.Terminal == "reused" {
				return herdrcore.Terminal{Address: "reused", State: "finished", Labels: other}
			}
			for _, item := range list {
				if item.Address == params.Terminal {
					return item
				}
			}
		case "terminal.attach", "terminal.kill", "terminal.rm":
			calls = append(calls, method+" "+params.Terminal)
			if method == "terminal.attach" {
				return herdrcore.AttachResult{Channel: 1, Terminal: list[0]}
			}
			return struct{}{}
		case "doc.get":
			return herdrcore.DocGetResult{}
		}
		t.Errorf("unexpected HC RPC %q", method)
		return nil
	})
	s, socket := newHCReadoptServer(t, dial)
	p := seedHCManifest(t, socket, ManifestEntry{ID: "saved"})
	if n, err := s.backend.ClaimOrReadopt(s, socket, p); n != 0 || err != nil {
		t.Fatalf("offered %d, err=%v", n, err)
	}
	want := []string{"terminal.rm finished", "terminal.attach owned"}
	if !slices.Equal(calls, want) {
		t.Errorf("startup RPCs = %v, want %v", calls, want)
	}
	calls = nil
	b := newHCBackend("inst")
	b.sockPath, b.resolved = filepath.Join(shortTemp(t), "hc.sock"), true
	b.close(func(opts herdrcore.ClientOptions) (*herdrcore.Client, error) {
		opts.DialFunc = dial
		return herdrcore.NewClient(opts)
	})
	want = []string{"terminal.kill owned", "terminal.rm owned", "terminal.rm finished"}
	if !slices.Equal(calls, want) {
		t.Errorf("shutdown RPCs = %v, want %v", calls, want)
	}
}

func TestHCBackendLabelsEnvCrashReadoptionAndHotRestart(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	socket := filepath.Join(dir, "state", SocketName)
	hcSocket := filepath.Join(dir, "state", "hc.sock")
	p := PathsFor(socket)
	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(work, 0700); err != nil {
		t.Fatal(err)
	}

	c1, daemon1 := daemonAt(t, socket,
		"HERDR_PANE_ID=stale-herdr",
		"HC_TERMINAL_ID=stale-hc-term",
		"HC_TERMINAL_SOCKET=/tmp/stale-hc.sock",
	)

	agentMeta := json.RawMessage(`{"run":"run-hc-1","launch":"launch-hc-1","engine":"claude"}`)
	termInfo, err := c1.Create(CreateSpec{
		WS:      "ws-hc",
		CWD:     work,
		Context: "ctx-hc",
		Agent:   agentMeta,
		Command: []string{"/bin/sh"},
	})
	if err != nil {
		t.Fatal(err)
	}

	s1, _, err := c1.Attach(termInfo.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s1.Write([]byte("printf 'HC_ID=%s HC_SOCK=%s HERDR=%s\\n' \"$HC_TERMINAL_ID\" \"$HC_TERMINAL_SOCKET\" \"${HERDR_PANE_ID-unset}\"\n")); err != nil {
		t.Fatal(err)
	}
	out, _ := readUntil(t, s1, "HERDR=unset")
	s1.Close()

	// Verify herdr-core injected fresh HC_TERMINAL_ID & HC_TERMINAL_SOCKET and scrubbed HERDR_*.
	if strings.Contains(out, "stale-hc-term") || strings.Contains(out, "stale-herdr") || !strings.Contains(out, "HC_SOCK="+hcSocket) {
		t.Fatalf("unexpected terminal HC/HERDR env output: %q", out)
	}

	// Verify instance-scoped labels in herdr-core.
	owned := true
	hcClient, err := herdrcore.NewClient(herdrcore.ClientOptions{Socket: hcSocket, Owned: &owned, AutoStart: false})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	listRes, err := hcClient.TerminalList(ctx, herdrcore.ListParams{All: true})
	if err != nil || len(listRes.Terminals) != 1 {
		t.Fatalf("hc TerminalList = %+v, err=%v", listRes, err)
	}
	ht := listRes.Terminals[0]
	wantInst := instanceIDForSocket(socket)
	if ht.Labels["argo.owned"] != "1" || ht.Labels["argo.instance"] != wantInst ||
		ht.Labels["argo.id"] != termInfo.ID || ht.Labels["argo.ws"] != "ws-hc" ||
		ht.Labels["argo.context"] != "ctx-hc" || ht.Labels["argo.run"] != "run-hc-1" ||
		ht.Labels["argo.launch"] != "launch-hc-1" {
		t.Fatalf("unexpected hc terminal labels: %+v (want instance %s)", ht.Labels, wantInst)
	}

	// Wait for manifest persistence before simulating a ptyd crash (SIGKILL ptyd only).
	waitManifest(t, p, "persisted live terminal", func(list []ManifestEntry) bool {
		return len(list) == 1 && list[0].ID == termInfo.ID
	})
	if err := daemon1.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = daemon1.Wait()

	// Start replacement ptyd on the same socket while herdr-core & shell stay alive:
	// the live terminal must be readopted seamlessly, NOT moved to restore!
	c2, daemon2 := daemonAt(t, socket)
	defer func() {
		_ = daemon2.Process.Signal(syscall.SIGTERM)
		_ = daemon2.Wait()
	}()
	list2, err := c2.List()
	if err != nil || len(list2) != 1 || list2[0].ID != termInfo.ID || list2[0].PID != termInfo.PID || !list2[0].Alive {
		t.Fatalf("expected live readopted terminal %s (pid %d), got %+v err=%v", termInfo.ID, termInfo.PID, list2, err)
	}
	if pending, err := Restorable(p); err != nil || len(pending) != 0 {
		t.Fatalf("readopted live terminal must not be offered as dead restore: %+v err=%v", pending, err)
	}

	// Hot-restart herdr-core while attached to c2 and verify stream stays alive without output-end!
	s2, _, err := c2.Attach(termInfo.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	restarted, err := hcClient.HotRestart(ctx, "")
	if err != nil || !restarted {
		t.Fatalf("HotRestart = (%v, %v), want (true, nil)", restarted, err)
	}

	if err := c2.Input(termInfo.ID, []byte("echo AFTER_HOT_RESTART_$((20+22))\n")); err != nil {
		t.Fatalf("Input after hot restart: %v", err)
	}
	_, evs := readUntil(t, s2, "AFTER_HOT_RESTART_42")
	for _, ev := range evs {
		if ev.Type == "exit" || ev.Type == "output-end" || ev.Type == "output-error" {
			t.Fatalf("unexpected stream termination event across hot restart: %+v", ev)
		}
	}
}

func TestSharedHCSocketCloseLeavesForeignTerminalsAndServerRunning(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	hcSock := filepath.Join(dir, "shared-hc.sock")
	t.Cleanup(func() { stopTestHCSocket(hcSock) })

	// Start an isolated hc server pretending to be a shared (!owned) user core.
	ownedStart := true
	bootClient, err := herdrcore.NewClient(herdrcore.ClientOptions{Socket: hcSock, Owned: &ownedStart, AutoStart: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	foreign, err := bootClient.TerminalRun(ctx, herdrcore.RunParams{
		Cwd:      dir,
		Argv:     []string{"/bin/sleep", "60"},
		NoParent: true,
		Labels:   map[string]string{"owner": "persona"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Build a ptyd Server with owned=false pointing at hcSock.
	srv := NewServer()
	hcb := newHCBackend("inst-shared-test")
	hcb.sockPath = hcSock
	hcb.owned = false
	hcb.resolved = true
	srv.backend = hcb

	socket := filepath.Join(dir, "ptyd", SocketName)
	if err := srv.Listen(socket); err != nil {
		t.Fatal(err)
	}
	go srv.Serve()

	cl := &Client{Socket: socket}
	argoTerm, err := cl.Create(CreateSpec{CWD: dir, Command: []string{"/bin/sleep", "60"}})
	if err != nil {
		srv.Close()
		t.Fatal(err)
	}
	_ = argoTerm

	// Close ptyd: argoTerm is killed & removed, while foreign terminal and hc server stay alive!
	srv.Close()

	st, err := bootClient.ServerStatus(ctx)
	if err != nil || st.PID == 0 {
		t.Fatalf("shared herdr-core was stopped by ptyd Close(): st=%+v err=%v", st, err)
	}
	gotForeign, err := bootClient.TerminalGet(ctx, foreign.Address)
	if err != nil || gotForeign.State != "live" {
		t.Fatalf("foreign terminal did not survive ptyd Close(): %+v err=%v", gotForeign, err)
	}
}

func TestHCBackendCloseIdleSocketOwnership(t *testing.T) {
	for _, tt := range []struct {
		name  string
		owned bool
		calls []string
	}{
		{name: "shared HC_SOCKET", calls: []string{"terminal.list"}},
		{name: "isolated ARGO_HC_SOCKET", owned: true, calls: []string{"terminal.list", "terminal.list", "server.stop"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hcSock := filepath.Join(shortTemp(t), "hc.sock")
			t.Setenv("ARGO_HC_SOCKET", "")
			t.Setenv("HC_SOCKET", hcSock)
			if tt.owned {
				t.Setenv("ARGO_HC_SOCKET", hcSock)
			}

			b := newHCBackend("idle-close")
			b.mu.Lock()
			_, _, err := b.resolveSocketLocked()
			b.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}

			var calls []string
			b.close(func(opts herdrcore.ClientOptions) (*herdrcore.Client, error) {
				if opts.Socket != hcSock || opts.Owned == nil || *opts.Owned != tt.owned || opts.AutoStart {
					t.Errorf("cleanup client options = %+v", opts)
				}
				opts.DialFunc = hcPipe(t, func(method string, _ json.RawMessage) any {
					calls = append(calls, method)
					switch method {
					case "terminal.list":
						return herdrcore.ListResult{Terminals: []herdrcore.Terminal{}}
					case "server.stop":
						return herdrcore.StopResult{}
					}
					t.Errorf("unexpected shutdown RPC %q", method)
					return nil
				})
				return herdrcore.NewClient(opts)
			})
			if !slices.Equal(calls, tt.calls) {
				t.Fatalf("idle hc shutdown RPCs = %v, want %v", calls, tt.calls)
			}
		})
	}
}

func TestHCBackendCloseDuringNewAttach(t *testing.T) {
	dir := shortTemp(t)
	t.Setenv("ARGO_HC_SOCKET", filepath.Join(dir, "hc.sock"))
	old, next := newHCBackend("old"), newHCBackend("next")
	if _, _, err := old.resolveSocketLocked(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(next.CloseDetach)

	// The old backend has an empty live list in flight when the new one
	// starts a terminal. Delay the attach reply until the old close finishes.
	listing, attaching, closed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	spec := sessionStartSpec{ID: "new", CWD: dir, Command: []string{"/bin/true"}, Cols: 80, Rows: 24}
	live := herdrcore.Terminal{Address: "t1", State: "live", Labels: buildHCLabels("next", spec)}
	dial := hcPipe(t, func(method string, raw json.RawMessage) any {
		switch method {
		case "terminal.list":
			var params herdrcore.ListParams
			if err := json.Unmarshal(raw, &params); err != nil {
				t.Error(err)
			}
			if !params.All {
				close(listing)
				select {
				case <-attaching:
				case <-t.Context().Done():
					return nil
				}
			}
			return herdrcore.ListResult{}
		case "terminal.run":
			return live
		case "terminal.attach":
			close(attaching)
			<-closed
			return herdrcore.AttachResult{Terminal: live, Channel: 1}
		case "doc.get":
			return &herdrcore.Error{Kind: "denied", Message: "private layout"}
		}
		t.Errorf("unexpected RPC during attach: %s", method)
		return nil
	})
	var err error
	next.fc, err = herdrcore.NewFramedClient(herdrcore.ClientOptions{DialFunc: dial})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(closed)
		old.close(func(opts herdrcore.ClientOptions) (*herdrcore.Client, error) {
			opts.DialFunc = dial
			return herdrcore.NewClient(opts)
		})
	}()
	select {
	case <-listing:
	case <-closed:
		t.Fatal("old backend closed without checking for live terminals")
	case <-time.After(3 * time.Second):
		t.Fatal("old backend did not start its live terminal check")
	}
	sess, err := next.Start(spec)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	awaitHC(t, sess.(*hcSession).placementDone, "terminal placement attempt to finish")
}

func TestUnownedLocalHCTerminalAdoptedSurvivesServerCloseAndKillsOnlyOnExplicitKill(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	hcSock := filepath.Join(dir, "persona-hc.sock")
	t.Cleanup(func() { stopTestHCSocket(hcSock) })

	ownedStart := true
	hcClient, err := herdrcore.NewClient(herdrcore.ClientOptions{Socket: hcSock, Owned: &ownedStart, AutoStart: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Start an unowned terminal (as Persona iOS / Herdr App does without argo.owned="1").
	personaTerm, err := hcClient.TerminalRun(ctx, herdrcore.RunParams{
		Cwd:      dir,
		Argv:     []string{"/bin/sh"},
		NoParent: true,
		Labels:   map[string]string{"herdr.space": "sp-persona", "herdr.tab": "tb-persona"},
	})
	if err != nil {
		t.Fatal(err)
	}

	srv1 := NewServer()
	hcb1 := newHCBackend("inst-adopt-1")
	hcb1.sockPath = hcSock
	hcb1.owned = false
	hcb1.resolved = true
	srv1.backend = hcb1

	sock1 := filepath.Join(dir, "ptyd1", SocketName)
	p1 := PathsFor(sock1)
	if err := srv1.Listen(sock1); err != nil {
		t.Fatal(err)
	}
	go srv1.Serve()

	cl1 := &Client{Socket: sock1}
	list, err := cl1.List()
	if err != nil {
		srv1.Close()
		t.Fatal(err)
	}
	wantID := "hc-" + personaTerm.Address
	if len(list) != 1 || list[0].ID != wantID || !list[0].External || list[0].HCAddr != personaTerm.Address || !list[0].Alive {
		srv1.Close()
		t.Fatalf("expected adopted external terminal %s, got %+v", wantID, list)
	}

	// Verify live stream & bidirectional IO on the adopted external terminal.
	stream, _, err := cl1.Attach(wantID)
	if err != nil {
		srv1.Close()
		t.Fatal(err)
	}
	if err := stream.Write([]byte("echo ADOPTED_OK_$((19+23))\n")); err != nil {
		stream.Close()
		srv1.Close()
		t.Fatal(err)
	}
	readUntil(t, stream, "ADOPTED_OK_42")
	stream.Close()

	// External terminals must not be persisted to ptyd-v1-terminals.json.
	if entries, ok := srv1.liveEntries(); !ok || len(entries) != 0 {
		srv1.Close()
		t.Fatalf("external terminal leaked into liveEntries: %+v (ok=%v)", entries, ok)
	}
	_ = p1

	// Closing ptyd must detach cleanly WITHOUT killing the Persona-started terminal!
	srv1.Close()

	afterClose, err := hcClient.TerminalGet(ctx, personaTerm.Address)
	if err != nil || afterClose.State != "live" {
		t.Fatalf("external terminal did not survive ptyd Server.Close(): %+v err=%v", afterClose, err)
	}

	// A second ptyd re-adopts it, and an EXPLICIT Kill(wantID) ends and removes it.
	srv2 := NewServer()
	hcb2 := newHCBackend("inst-adopt-2")
	hcb2.sockPath = hcSock
	hcb2.owned = false
	hcb2.resolved = true
	srv2.backend = hcb2

	sock2 := filepath.Join(dir, "ptyd2", SocketName)
	if err := srv2.Listen(sock2); err != nil {
		t.Fatal(err)
	}
	go srv2.Serve()
	defer srv2.Close()

	cl2 := &Client{Socket: sock2}
	if err := cl2.Kill(wantID); err != nil {
		t.Fatalf("explicit Kill(%s): %v", wantID, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, gerr := hcClient.TerminalGet(ctx, personaTerm.Address)
		if herdrcore.IsKind(gerr, "not_found") {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("explicit Kill(%s) did not remove terminal %s from herdr-core", wantID, personaTerm.Address)
}

func TestHCBackendCloseDetachBidirectionalRenameAndClosedTabGC(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	socket := filepath.Join(dir, "state", SocketName)
	hcSocket := filepath.Join(dir, "state", "hc.sock")
	p := PathsFor(socket)
	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(work, 0700); err != nil {
		t.Fatal(err)
	}

	c1, daemon1 := daemonAt(t, socket)
	termInfo, err := c1.Create(CreateSpec{
		WS:      "ws-sync",
		WSName:  "Alpha Space",
		CWD:     work,
		Title:   "Initial Tab",
		Command: []string{"/bin/sh"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if termInfo.HCAddr == "" {
		t.Fatalf("expected Info.HCAddr populated on hcSession terminal, got %+v", termInfo)
	}

	owned := true
	hcClient, err := herdrcore.NewClient(herdrcore.ClientOptions{Socket: hcSocket, Owned: &owned, AutoStart: false})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Wait for Null-Doc Init placement into herdr-app.
	deadline := time.Now().Add(5 * time.Second)
	for {
		doc, gerr := hcClient.DocGet(ctx, herdrcore.HerdrAppDocName)
		if gerr == nil && doc != nil {
			titles := herdrcore.ExtractHerdrAppTabTitles(doc.Value)
			if titles[termInfo.HCAddr] == "Initial Tab" {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("herdr-app did not initialize from null doc for %s", termInfo.HCAddr)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// DetachShutdown must flush manifest + stop daemon1 without killing the live terminal!
	if err := c1.DetachShutdown(); err != nil {
		t.Fatalf("DetachShutdown: %v", err)
	}
	_ = daemon1.Wait()

	// Verify manifest was flushed with WSName before daemon1 exited.
	mf, err := readManifest(p.Manifest)
	if err != nil || len(mf.Terminals) != 1 || mf.Terminals[0].WSName != "Alpha Space" {
		t.Fatalf("manifest after DetachShutdown = %+v (err=%v), want WSName='Alpha Space'", mf, err)
	}

	// Start daemon2 on the same socket: must readopt live terminal with HCAddr & WSName preserved!
	c2, daemon2 := daemonAt(t, socket)
	defer func() {
		_ = daemon2.Process.Signal(syscall.SIGTERM)
		_ = daemon2.Wait()
	}()
	list2, err := c2.List()
	if err != nil || len(list2) != 1 || list2[0].ID != termInfo.ID || list2[0].PID != termInfo.PID || list2[0].HCAddr != termInfo.HCAddr {
		t.Fatalf("readopted terminal mismatch: got %+v err=%v", list2, err)
	}

	// Argo -> herdr-app workspace rename sync.
	if err := c2.SyncWorkspaceName("ws-sync", "Beta Space", []string{work}); err != nil {
		t.Fatalf("SyncWorkspaceName: %v", err)
	}
	gotHC, err := hcClient.TerminalGet(ctx, termInfo.HCAddr)
	if err != nil || gotHC.Labels[herdrcore.LabelWhere] != "Beta Space / Initial Tab" {
		t.Fatalf("after SyncWorkspaceName, hc labels = %+v err=%v", gotHC, err)
	}

	// Subscribe to ptyd events before simulating a Persona iOS / Herdr App tab rename.
	subCtx, subCancel := context.WithCancel(ctx)
	defer subCancel()
	evCh, err := c2.Subscribe(subCtx)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	// Wait briefly for hcBackend's doc watcher to attach before mutating herdr-app.
	time.Sleep(150 * time.Millisecond)
	if err := herdrcore.SyncHerdrAppTitle(ctx, hcClient, termInfo.HCAddr, "Beta Space", "From Persona"); err != nil {
		t.Fatalf("external SyncHerdrAppTitle: %v", err)
	}
	docAfterExt, err := hcClient.DocGet(ctx, herdrcore.HerdrAppDocName)
	if err != nil {
		t.Fatal(err)
	}
	verAfterExt := docAfterExt.Version

	// Expect Event{Type:"title", ID:termInfo.ID, Title:"From Persona", Source:"herdr-app"}.
	var gotEv Event
	evDeadline := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-evCh:
			if !ok {
				t.Fatal("ptyd event stream closed unexpectedly")
			}
			if ev.Type == "title" && ev.ID == termInfo.ID && ev.Source == herdrcore.HerdrAppDocName {
				gotEv = ev
			}
		case <-evDeadline:
			t.Fatalf("timed out waiting for herdr-app title event on %s", termInfo.ID)
		}
		if gotEv.Title == "From Persona" {
			break
		}
	}

	// Verify ptyd updated t.meta.Title AND did NOT echo back to DocSet (zero ping-pong)!
	time.Sleep(150 * time.Millisecond)
	gotInfo, err := c2.Get(termInfo.ID)
	if err != nil || gotInfo.Title != "From Persona" || !gotInfo.Pinned {
		t.Fatalf("ptyd Info after herdr-app rename = %+v err=%v", gotInfo, err)
	}
	docCheck, err := hcClient.DocGet(ctx, herdrcore.HerdrAppDocName)
	if err != nil || docCheck.Version != verAfterExt {
		t.Fatalf("herdr-app doc version changed after rename sync (ping-pong!): before=%d after=%d", verAfterExt, docCheck.Version)
	}

	// Explicit kill triggers Closed-Tab GC and removes the tab and space from herdr-app!
	if err := c2.Kill(termInfo.ID); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	gcDeadline := time.Now().Add(5 * time.Second)
	for {
		doc, gerr := hcClient.DocGet(ctx, herdrcore.HerdrAppDocName)
		if gerr == nil && doc != nil {
			titles := herdrcore.ExtractHerdrAppTabTitles(doc.Value)
			if len(titles) == 0 {
				break
			}
		}
		if time.Now().After(gcDeadline) {
			t.Fatalf("Closed-Tab GC did not prune %s from herdr-app", termInfo.HCAddr)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestHCBackendStartupSweepPrunesDeadTabsWithoutManifest(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	hcSock := filepath.Join(dir, "sweep-hc.sock")
	t.Cleanup(func() { stopTestHCSocket(hcSock) })

	ownedStart := true
	hcClient, err := herdrcore.NewClient(herdrcore.ClientOptions{Socket: hcSock, Owned: &ownedStart, AutoStart: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Seed herdr-app with one dead local tab and one remote tab; NO ptyd manifest exists.
	seedDoc := map[string]any{
		"spaces": []any{
			map[string]any{
				"id":     "sp-stale",
				"name":   "Stale",
				"folder": dir,
				"tabs": []any{
					map[string]any{
						"id":   "tb-dead",
						"name": "Dead",
						"root": map[string]any{
							"id":   "tb-dead",
							"type": "row",
							"children": []any{
								map[string]any{"id": "p-dead", "type": "block", "content": map[string]any{"terminal": "t9999"}},
							},
						},
					},
					map[string]any{
						"id":   "tb-remote",
						"name": "Remote",
						"root": map[string]any{
							"id":   "tb-remote",
							"type": "row",
							"children": []any{
								map[string]any{"id": "p-rem", "type": "block", "content": map[string]any{"terminal": "mac/t1"}},
							},
						},
					},
				},
			},
		},
	}
	if _, err := hcClient.DocSet(ctx, herdrcore.HerdrAppDocName, seedDoc, 0); err != nil {
		t.Fatal(err)
	}

	srv := NewServer()
	hcb := newHCBackend("inst-sweep")
	hcb.sockPath = hcSock
	hcb.owned = false
	hcb.resolved = true
	srv.backend = hcb

	sock := filepath.Join(dir, "ptyd-sweep", SocketName)
	if err := srv.Listen(sock); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	doc, err := hcClient.DocGet(ctx, herdrcore.HerdrAppDocName)
	if err != nil {
		t.Fatal(err)
	}
	titles := herdrcore.ExtractHerdrAppTabTitles(doc.Value)
	if _, hasDead := titles["t9999"]; hasDead {
		t.Fatalf("startup sweep did not prune dead tab t9999: %+v", titles)
	}
	if titles["mac/t1"] != "Remote" {
		t.Fatalf("startup sweep unexpectedly pruned remote tab mac/t1: %+v", titles)
	}
}
