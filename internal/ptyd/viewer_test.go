package ptyd

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/peercred"
	"loom/internal/procid"
)

// Reuse the existing in-process wire fixture. No ptyd, PTY or CLI starts.
func TestViewerClientCapabilityAndNoFallback(t *testing.T) {
	for _, mode := range []string{"old", "strict-refusal", "new", "headless"} {
		t.Run(mode, func(t *testing.T) {
			var requests atomic.Int32
			operations := make(chan string, 4)
			c := observationWire(t, func(conn net.Conn) {
				var req Request
				if readJSON(conn, &req) != nil || req.Op != "hello" {
					return
				}
				if WriteJSON(conn, Response{OK: true, Version: Version, PID: 1, AwaitViewer: mode != "old"}) != nil {
					return
				}
				if readJSON(conn, &req) != nil {
					return
				}
				requests.Add(1)
				operations <- req.Op
				if mode == "strict-refusal" {
					WriteJSON(conn, Response{Error: fmt.Sprintf("unknown op %q", req.Op)})
					return
				}
				WriteJSON(conn, Response{OK: true, Terminal: &Info{ID: "fresh"}})
			})
			spawns := 0
			c.Spawn = func() error { spawns++; return errors.New("must not replace daemon") }
			_, err := c.Create(CreateSpec{AwaitViewer: mode != "headless"})
			if mode == "old" || mode == "strict-refusal" {
				if !errors.Is(err, ErrViewerUnsupported) {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if spawns != 0 {
				t.Fatal("capability refusal replaced daemon")
			}
			want := int32(1)
			if mode == "old" {
				want = 0
			}
			if requests.Load() != want {
				t.Fatalf("operations=%d want %d", requests.Load(), want)
			}
			if want > 0 {
				op := <-operations
				expected := "create-await-viewer"
				if mode == "headless" {
					expected = "create"
				}
				if op != expected {
					t.Fatal(op)
				}
			}
		})
	}
}

func viewerFixture(t *testing.T) (*Server, *terminal, Request, peercred.Process) {
	t.Helper()
	peer := peercred.Process{PID: os.Getpid(), Start: procid.Start(os.Getpid())}
	if peer.Start == "" {
		t.Fatal("process identity unavailable")
	}
	x := &terminal{meta: Info{ID: "term", PID: peer.PID, Agent: []byte(`{"run":"run","launch":"launch","engine":"codex"}`), Alive: true, Created: time.Now().Add(-time.Second), AwaitingViewer: true, ViewerDeadline: time.Now().Add(time.Second)}, viewer: &viewerLaunch{run: "run", launch: "launch", start: peer.Start}, clients: map[*client]struct{}{}, replay: newRing(ReplaySize)}
	x.cond = sync.NewCond(&x.mu)
	s := &Server{terms: map[string]*terminal{"term": x}}
	return s, x, Request{ID: "term", Run: "run", Launch: "launch"}, peer
}

func waitViewerResult(t *testing.T, s *Server, req Request, peer peercred.Process) Response {
	t.Helper()
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	done := make(chan Response, 1)
	go func() { done <- s.awaitViewer(a, req, peer) }()
	select {
	case r := <-done:
		return r
	case <-time.After(2 * time.Second):
		t.Fatal("waiter did not end")
		return Response{}
	}
}

func TestViewerProofIsCurrentAndReleasedOnce(t *testing.T) {
	s, x, req, peer := viewerFixture(t)
	c := &client{flow: true}
	x.clients[c] = struct{}{}
	var snap Event
	x.viewerSnapshotLocked(c, &snap)
	if snap.Viewer != nil {
		t.Fatal("proof issued before wrapper actually waits")
	}
	x.readyViewer(c, &ViewerReady{Run: "run", Launch: "launch", Connection: "early"})
	if c.viewerReady {
		t.Fatal("early readiness cached")
	}
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	done := make(chan Response, 1)
	go func() { done <- s.awaitViewer(a, req, peer) }()
	limit := time.Now().Add(time.Second)
	timer := time.AfterFunc(time.Second, func() { x.mu.Lock(); x.cond.Broadcast(); x.mu.Unlock() })
	defer timer.Stop()
	x.mu.Lock()
	for !x.viewer.waiting && time.Now().Before(limit) {
		x.cond.Wait()
	}
	if !x.viewer.waiting || len(c.events) == 0 {
		x.mu.Unlock()
		t.Fatal("wrapper did not request a fresh proof")
	}
	fresh := c.events[len(c.events)-1].ev
	x.mu.Unlock()
	if fresh.Type != "viewer-request" || fresh.Viewer == nil {
		t.Fatal(fresh)
	}
	for _, proof := range []*ViewerReady{nil, {Run: "old", Launch: "launch", Connection: fresh.Viewer.Connection}, {Run: "run", Launch: "old", Connection: fresh.Viewer.Connection}, {Run: "run", Launch: "launch", Connection: "old-connection"}} {
		x.readyViewer(c, proof)
		if c.viewerReady {
			t.Fatal("invalid proof released startup")
		}
	}
	x.mu.Lock()
	x.viewerSnapshotLocked(c, &snap)
	x.mu.Unlock()
	x.readyViewer(c, fresh.Viewer)
	if c.viewerReady {
		t.Fatal("previous snapshot accepted")
	}
	x.readyViewer(c, snap.Viewer)
	select {
	case r := <-done:
		if !r.OK {
			t.Fatal(r.Error)
		}
	case <-time.After(time.Second):
		t.Fatal("valid current viewer not released")
	}
	if r := waitViewerResult(t, s, req, peer); r.OK {
		t.Fatal("duplicate wrapper wait released again")
	}
	req.At = time.Now().UTC()
	if r := s.viewerStarted(req, peer); !r.OK {
		t.Fatal(r.Error)
	}
	at := x.meta.CLIStartedAt
	if at.IsZero() || x.meta.AwaitingViewer {
		t.Fatal("actual start was not recorded")
	}
	if r := s.viewerStarted(req, peer); !r.OK || !x.meta.CLIStartedAt.Equal(at) {
		t.Fatal("duplicate start changed budget")
	}
	x.meta.Agent = nil
	if r := s.viewerStarted(req, peer); r.OK {
		t.Fatal("old launch remained authoritative after shell handoff")
	}
}

func TestViewerNoReadyTimeoutClosedAndStaleWrapper(t *testing.T) {
	for _, mode := range []string{"timeout", "closed", "stale-start", "wrong-launch", "replaced-launch", "detached-ready", "internal-reader"} {
		t.Run(mode, func(t *testing.T) {
			s, x, req, peer := viewerFixture(t)
			x.meta.ViewerDeadline = time.Now().Add(20 * time.Millisecond)
			c := &client{flow: true}
			x.clients[c] = struct{}{}
			var snap Event
			x.viewerSnapshotLocked(c, &snap)
			switch mode {
			case "closed":
				x.cancelViewer()
			case "stale-start":
				peer.Start = "old"
			case "wrong-launch":
				req.Launch = "old"
			case "replaced-launch":
				x.meta.Agent = []byte(`{"run":"run","launch":"replacement"}`)
			case "detached-ready":
				x.readyViewer(c, snap.Viewer)
				c.gone = true
				delete(x.clients, c)
			case "internal-reader":
				c.flow = false
				x.readyViewer(c, snap.Viewer)
			}
			if r := waitViewerResult(t, s, req, peer); r.OK {
				t.Fatal("unavailable viewer released CLI")
			}
			if x.viewer.released {
				t.Fatal("failure consumed startup")
			}
		})
	}
}

func TestViewerStreamCloseWakesWaiter(t *testing.T) {
	s, x, req, peer := viewerFixture(t)
	x.meta.ViewerDeadline = time.Now().Add(time.Minute)
	a, b := net.Pipe()
	defer a.Close()
	done := make(chan Response, 1)
	go func() { done <- s.awaitViewer(a, req, peer) }()
	b.Close()
	select {
	case r := <-done:
		if r.OK || x.viewer.released {
			t.Fatal("closed RPC started CLI")
		}
	case <-time.After(time.Second):
		t.Fatal("closed RPC not reclaimed")
	}
}

func TestViewerSpecLeavesHeadlessAndRefusesForeignCommands(t *testing.T) {
	if g, e := viewerSpec(CreateSpec{Command: []string{"codex"}}); g != nil || e != nil {
		t.Fatal("headless path changed")
	}
	valid := CreateSpec{AwaitViewer: true, Command: []string{"/bin/argo", "_agent", "run", "--await-viewer", "--", "codex"}, Agent: []byte(`{"run":"run","launch":"launch","engine":"codex"}`)}
	if g, e := viewerSpec(valid); e != nil || g.run != "run" {
		t.Fatal(g, e)
	}
	valid.Command = []string{"codex"}
	if _, e := viewerSpec(valid); e == nil {
		t.Fatal("unowned command accepted")
	}
	if !strings.Contains(ErrViewerUnsupported.Error(), "未启动 Codex") {
		t.Fatal("old peer message implies success")
	}
}

func TestViewerStartBoundary(t *testing.T) {
	for _, launch := range []string{"current-launch", "launch;\x1b\\\x07"} {
		marker := ViewerStartBoundary(launch)
		if marker == ViewerStartBoundary("previous-launch") || strings.Contains(marker, "\x07") {
			t.Fatal("boundary is not launch-specific or escaped")
		}
		v := newVT()
		for _, b := range []byte(marker) {
			v.Feed([]byte{b})
		}
		if v.state != vtGround || v.hasTitle || v.hasNotify || v.hasBell || len(v.marks) != 0 || v.modes != defaultModes {
			t.Fatal("startup marker changed visible/status terminal state", v)
		}
	}
}

func TestViewerBoundarySurvivesReplayRetention(t *testing.T) {
	_, x, _, _ := viewerFixture(t)
	x.vt = newVT()
	x.viewer.released = true
	marker := ViewerStartBoundary("launch")
	feed := func(data string) {
		x.replay.Write([]byte(data))
		x.viewerOutputLocked([]byte(data))
		x.vt.Feed([]byte(data))
	}
	feed("prelaunch " + ViewerStartBoundary("previous-launch"))
	if x.viewer.nativeOffset != nil {
		t.Fatal("old launch established native boundary")
	}
	feed(marker[:len(marker)-1])
	feed(marker[len(marker)-1:] + "native output")
	boundary := *x.viewer.nativeOffset
	if boundary != int64(len("prelaunch ")+len(ViewerStartBoundary("previous-launch"))+len(marker)) {
		t.Fatal("split marker captured the wrong byte boundary", boundary)
	}
	// A large startup moves the retained replay beyond the original marker.
	feed(strings.Repeat("x", ReplaySize+checkpointEvery))
	if x.replay.Start() <= boundary {
		t.Fatal("fixture did not evict the marker")
	}
	snap, prefix := x.snapshotLocked(&client{})
	if snap.Offset < boundary || snap.Prefix != len(prefix) || !strings.HasSuffix(string(prefix), marker) || strings.Contains(string(x.replay.Bytes()), marker) {
		t.Fatal("late snapshot lost its native boundary or changed stream offsets", snap)
	}
	if *x.viewer.nativeOffset != boundary {
		t.Fatal("later output moved the startup boundary")
	}
}
