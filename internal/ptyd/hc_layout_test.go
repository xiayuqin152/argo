package ptyd

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"testing"

	"loom/internal/herdrcore"
)

func bindLayoutTerminal(t *testing.T, s *Server, addr string, external bool) *terminal {
	t.Helper()
	b := s.backend.(*hcBackend)
	id := addr
	if external {
		id = externalTermIDPrefix + addr
	}
	ctx, cancel := context.WithCancel(t.Context())
	term := newTestTerminal(nil, Info{ID: id, HCAddr: addr, External: external, Alive: true}, 64)
	term.sess = &hcSession{ctx: ctx, cancel: cancel, fc: b.fc, backend: b, addr: addr,
		external: external, instanceID: b.instanceID, terminalID: id, createdMs: 1}
	s.terms[id] = term
	return term
}

func TestHCLayoutTwoClients(t *testing.T) {
	doc := herdrcore.DocGetResult{Version: 1, Value: json.RawMessage(`{"spaces":[{"id":"s","name":"WS","tabs":[
		{"id":"x","name":"First","root":{"children":[
			{"content":{"terminal":"a"}},{"content":{"terminal":"b"}},{"content":{"terminal":"guest"}},
			{"content":{"terminal":"foreign"}},{"content":{"terminal":"mac/a"}}]}},
		{"id":"y","name":"Before","root":{"content":{"terminal":"c"}}}
	]}]}`)}
	writes := map[string]string{}
	var beforeLabel func()
	channel := uint32(1)
	peer := &hcPipeServer{peers: make(chan net.Conn, 3)}
	peer.reply = func(method string, raw json.RawMessage) any {
		var p struct {
			Terminal string
			Labels   map[string]string
			Version  uint64
			Value    json.RawMessage
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Error(err)
		}
		switch method {
		case "events.subscribe":
			return herdrcore.SubscribeResult{Channel: &channel}
		case "doc.get":
			return doc
		case "doc.set":
			if p.Version != doc.Version {
				return &herdrcore.Error{Kind: "conflict"}
			}
			doc.Version++
			doc.Value = p.Value
			return herdrcore.DocSetResult{Version: doc.Version}
		case "terminal.get":
			ht := herdrcore.Terminal{Address: p.Terminal, State: "live", CreatedMs: 1}
			switch p.Terminal {
			case "b", "c":
				ht.Labels = buildHCLabels("inst", sessionStartSpec{ID: p.Terminal})
			case "foreign":
				ht.Labels = buildHCLabels("other", sessionStartSpec{ID: "f"})
			}
			return ht
		case "terminal.label":
			if f := beforeLabel; f != nil {
				beforeLabel = nil
				f()
			}
			writes[p.Terminal] = p.Labels[herdrcore.LabelWhere]
			return herdrcore.Terminal{Address: p.Terminal}
		}
		t.Errorf("unexpected RPC %q", method)
		return nil
	}
	first, _ := newHCReadoptServer(t, peer.dial(t))
	second, _ := newHCReadoptServer(t, peer.dial(t))
	b1, b2 := first.backend.(*hcBackend), second.backend.(*hcBackend)
	b2.setInstanceID("other")
	a := bindLayoutTerminal(t, first, "a", true)
	c := bindLayoutTerminal(t, first, "c", false)
	other := bindLayoutTerminal(t, second, "a", true)
	events := make(chan Event, 8)
	first.subs = map[chan Event]net.Conn{events: nil}
	expect := func(id, title, source string) {
		t.Helper()
		if ev := awaitHC(t, events, title); ev.ID != id || ev.Title != title || ev.Source != source {
			t.Fatalf("unexpected event %+v, want %s %q from %q", ev, id, title, source)
		}
	}
	b1.startDocWatchLocked(b1.fc)
	conn := peer.nextPeer(t)
	expect(a.meta.ID, "First", herdrcore.HerdrAppDocName)
	b2.applyHerdrAppDocTitles(t.Context(), b2.fc, true)
	peer.nextPeer(t)
	if !other.pinned || other.meta.Title != "First" {
		t.Fatalf("second client's first title = %q", other.meta.Title)
	}
	// Client two edits a different tab. Client one commits before receiving
	// the notification, so a single snapshot includes both changes.
	if _, err := b2.fc.DocSet(t.Context(), herdrcore.HerdrAppDocName, json.RawMessage(
		bytes.Replace(doc.Value, []byte("Before"), []byte("Peer"), 1)), 1); err != nil {
		t.Fatal(err)
	}
	if r := first.request(Request{Op: "rename", ID: a.meta.ID, Title: "Local"}); !r.OK {
		t.Fatal(r.Error)
	}
	expect(a.meta.ID, "Local", "")
	if len(writes) != 2 || writes["a"] != "WS / Local" || writes["b"] != "WS / Local" {
		t.Errorf("split labels = %v", writes)
	}
	b2.applyHerdrAppDocTitles(t.Context(), b2.fc, false)
	if other.meta.Title != "Local" || doc.Version != 3 {
		t.Fatalf("second client's title = %q, version = %d", other.meta.Title, doc.Version)
	}
	sendTestHC(t, conn, channel, herdrcore.FrameData, `{"method":"event","params":{"type":"doc","data":{"name":"herdr-app","version":3}}}`+"\n")
	expect(c.meta.ID, "Peer", herdrcore.HerdrAppDocName)

	// The second connection commits and observes a newer rename of the
	// same terminal while the first client's label write is still in flight.
	beforeLabel = func() {
		if r := second.request(Request{Op: "rename", ID: other.meta.ID, Title: "Newer"}); !r.OK {
			t.Error(r.Error)
		}
		b1.applyHerdrAppDocTitles(t.Context(), b2.fc, false)
		// A later read to repair the workspace labels must not mask Newer.
		if _, err := b2.fc.DocSet(t.Context(), herdrcore.HerdrAppDocName, json.RawMessage(
			bytes.Replace(doc.Value, []byte("WS"), []byte("Project"), 1)), doc.Version); err != nil {
			t.Error(err)
		}
	}
	if r := first.request(Request{Op: "rename", ID: a.meta.ID, Title: "Pending"}); !r.OK {
		t.Fatal(r.Error)
	}
	if a.meta.Title != "Newer" || doc.Version != 6 || writes["a"] != "Project / Newer" || writes["b"] != "Project / Newer" {
		t.Fatalf("overlap: title=%q version=%d labels=%v", a.meta.Title, doc.Version, writes)
	}
	expect(a.meta.ID, "Pending", "")
	expect(a.meta.ID, "Newer", herdrcore.HerdrAppDocName)

	// A new core can reuse the version of our first local write.
	doc.Version = 3
	doc.Value = bytes.Replace(doc.Value, []byte("Newer"), []byte("Restored"), 1)
	_ = conn.Close()
	peer.nextPeer(t)
	expect(a.meta.ID, "Restored", herdrcore.HerdrAppDocName)
	if !a.pinned || a.meta.Title != "Restored" || doc.Version != 3 {
		t.Fatalf("reconnect: title=%q pinned=%v version=%d", a.meta.Title, a.pinned, doc.Version)
	}
}

func TestHCLayoutMatchingTitleRejectsOlderSnapshot(t *testing.T) {
	older := herdrcore.DocGetResult{Version: 2, Value: json.RawMessage(personaTab)}
	observer, _ := newHCPipeBackend(t, hcRPCScript{"doc.get": hcReply(older)}.peer(t).dial(t))
	t.Cleanup(observer.CloseDetach)
	ht := herdrcore.Terminal{Address: "t1", State: "live", CreatedMs: 1}
	var b *hcBackend
	s, _ := newHCReadoptServer(t, hcRPCScript{
		"doc.get": func(json.RawMessage) any {
			// The older snapshot arrives before we learn that the title
			// already matches at v3. There is no doc.set reply.
			b.applyHerdrAppDocTitles(t.Context(), observer.fc, false)
			return herdrcore.DocGetResult{Version: 3, Value: bytes.Replace(older.Value, []byte("From Persona"), []byte("Local"), 1)}
		},
		"terminal.get": hcReply(ht), "terminal.label": hcReply(ht),
	}.peer(t).dial(t))
	b = s.backend.(*hcBackend)
	a := bindLayoutTerminal(t, s, "t1", true)
	if r := s.request(Request{Op: "rename", ID: a.meta.ID, Title: "Local"}); !r.OK || a.meta.Title != "Local" {
		t.Fatalf("matching rename: title=%q error=%s", a.meta.Title, r.Error)
	}
}

func TestHCLayoutTitleAcrossAgentHandoff(t *testing.T) {
	var term *terminal
	current := json.RawMessage(`{"run":"r","launch":"new"}`)
	s, _ := newHCReadoptServer(t, hcRPCScript{
		"terminal.get": func(json.RawMessage) any {
			term.mu.Lock()
			term.meta.Agent = current // same terminal, new launch during the RPC
			term.mu.Unlock()
			return herdrcore.Terminal{Address: "a", State: "live", CreatedMs: 1,
				Labels: buildHCLabels("inst", sessionStartSpec{ID: "a"})}
		},
	}.peer(t).dial(t))
	term = bindLayoutTerminal(t, s, "a", false)
	term.meta.Agent = json.RawMessage(`{"run":"r","launch":"old"}`)
	events := make(chan Event, 2)
	s.subs = map[chan Event]net.Conn{events: nil}
	b := s.backend.(*hcBackend)
	for _, title := range []string{"before", "after"} {
		b.lastDocTitle = map[string]string{"a": title}
		b.publishDocTitle(hcDocTitle{addr: "a", title: title})
	}
	if ev := awaitHC(t, events, "current launch title"); ev.Title != "after" || !bytes.Equal(ev.Agent, current) {
		t.Fatalf("unexpected title after handoff: %q agent=%s", ev.Title, ev.Agent)
	}
}

func TestHCLayoutPlainShellDocTitleSentinelAndAttachRace(t *testing.T) {
	var term *terminal
	attachDuringRPC := false
	attached := json.RawMessage(`{"run":"r-attach","launch":"l-attach"}`)
	s, _ := newHCReadoptServer(t, hcRPCScript{
		"terminal.get": func(json.RawMessage) any {
			if attachDuringRPC {
				term.mu.Lock()
				term.meta.Agent = attached
				term.mu.Unlock()
			}
			return herdrcore.Terminal{Address: "a", State: "live", CreatedMs: 1,
				Labels: buildHCLabels("inst", sessionStartSpec{ID: "a"})}
		},
	}.peer(t).dial(t))
	term = bindLayoutTerminal(t, s, "a", false)
	events := make(chan Event, 4)
	s.subs = map[chan Event]net.Conn{events: nil}
	b := s.backend.(*hcBackend)

	// 1. Plain-shell doc title must encode an explicit non-agent sentinel "{}"
	// so json:",omitempty" never drops it on the wire.
	b.lastDocTitle = map[string]string{"a": "Shell Name"}
	b.publishDocTitle(hcDocTitle{addr: "a", title: "Shell Name"})
	ev := awaitHC(t, events, "plain-shell doc title")
	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Event
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if string(decoded.Agent) != "{}" {
		t.Fatalf("plain-shell doc title wire agent = %q (raw=%s), want \"{}\"", string(decoded.Agent), string(raw))
	}

	// 2. If AttachAgent races checkLayoutTerminal on a plain shell, the stale
	// plain-shell doc title must be dropped without overwriting term.meta.Title.
	attachDuringRPC = true
	b.lastDocTitle = map[string]string{"a": "Stale Shell"}
	b.publishDocTitle(hcDocTitle{addr: "a", title: "Stale Shell"})
	select {
	case unexpected := <-events:
		t.Fatalf("plain-shell title racing AttachAgent leaked event: %+v", unexpected)
	default:
	}
	if term.meta.Title == "Stale Shell" {
		t.Fatalf("plain-shell title racing AttachAgent overwrote terminal title: %q", term.meta.Title)
	}
}

func TestHCLayoutReusedAddressOnRetry(t *testing.T) {
	for _, op := range []string{"rename", "exit"} {
		t.Run(op, func(t *testing.T) {
			sets := 0
			s, _ := newHCReadoptServer(t, hcRPCScript{
				"doc.get": func(json.RawMessage) any {
					return herdrcore.DocGetResult{Version: uint64(sets + 1), Value: json.RawMessage(personaTab)}
				},
				"terminal.get": func(json.RawMessage) any {
					ht := herdrcore.Terminal{Address: "t1", State: "live", CreatedMs: 1, Labels: buildHCLabels("inst", sessionStartSpec{ID: "t1"})}
					if op == "exit" {
						ht.State = "finished"
						ht.CreatedMs += int64(sets)
					} else if sets > 0 {
						ht.Labels["argo.instance"] = "other"
					}
					return ht
				},
				"doc.set": func(json.RawMessage) any {
					sets++
					return &herdrcore.Error{Kind: "conflict"}
				},
			}.peer(t).dial(t))
			sess := bindLayoutTerminal(t, s, "t1", false).sess.(*hcSession)
			if op == "exit" {
				sess.removeFromHerdrAppLayout()
			} else {
				sess.OnRename("Late")
			}
			if sets != 1 {
				t.Fatalf("doc.set attempts = %d, want 1 before address reuse", sets)
			}
			if title := sess.backend.lastDocTitle[sess.addr]; title == "Late" {
				t.Fatal("failed rename would seed the replacement with a stale title")
			}
		})
	}
}
