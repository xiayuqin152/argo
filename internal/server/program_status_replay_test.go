package server

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/ptyd"
)

type fakeStreamFrame struct {
	event *ptyd.Event
	data  []byte
}

// Drive the production stream reader synchronously, inspecting the last
// published snapshot before readSignals detaches the watch.
func readSignalFrames(info ptyd.Info, frames ...fakeStreamFrame) *Server {
	w := &signalWatch{ready: make(chan struct{})}
	w.follow(func(buf []byte) ([]byte, *ptyd.Event, error) {
		if len(frames) == 0 {
			return nil, nil, io.EOF
		}
		fr := frames[0]
		frames = frames[1:]
		return append(buf[:0], fr.data...), fr.event, nil
	}, func() ptyd.Info { return info })
	s := &Server{PTY: &ptyd.Client{}, signalWatch: map[string]*signalWatch{info.ID: w}}
	s.agents = newAgentHub(s)
	return s
}

func TestSignalWatchReplayReplacement(t *testing.T) {
	base := time.Now().Add(-time.Minute)
	info := ptyd.Info{ID: "term", Alive: true, OutputAt: base, NotifyAt: base.Add(-time.Second), InputAt: base}
	const old = capWorking + "\x1b]7501;state=blocked:id=old\x07" + capProgress
	const job = "\x1b]7501;state=working:id=new\x07"
	snap := func(n int) fakeStreamFrame {
		end := int64(n)
		return fakeStreamFrame{event: &ptyd.Event{Type: "snapshot", End: &end}}
	}
	for _, n := range []int{0, len(old), len(old) + 10} {
		s := readSignalFrames(info, snap(n), fakeStreamFrame{data: []byte(old)},
			fakeStreamFrame{event: &ptyd.Event{Type: "gap"}}, snap(len(job+capNotify)),
			fakeStreamFrame{data: []byte(job + capNotify)})
		got := s.terminalSignals(info.ID, "", false)
		if !got.ok || got.status.State != "" || got.hasSecondaryBlock || !got.secondaryWorkAt.Equal(base) || !got.notifyAt.Equal(info.NotifyAt) {
			t.Errorf("replacement after %d bytes of history inherited old signals or redated history: %+v", n, got)
		}
	}
	s := readSignalFrames(info, snap(0), fakeStreamFrame{data: []byte(capDone)},
		snap(len(capWorking)), fakeStreamFrame{data: []byte(capWorking + capNotify)})
	got := s.terminalSignals(info.ID, "", false)
	if !got.status.At.Equal(base) || !got.notifyAt.After(base) || !s.agents.permissionAnsweredAt(info.ID, time.Time{}, false).IsZero() {
		t.Fatalf("expected historical working and live notification after gap: %+v", got)
	}
}

func TestSignalWatchResumeAndLegacySnapshot(t *testing.T) {
	info := ptyd.Info{ID: "term", OutputAt: time.Now().Add(-time.Minute)}
	legacy := readSignalFrames(info, fakeStreamFrame{event: &ptyd.Event{Type: "snapshot", Offset: 100}})
	if !legacy.terminalSignals(info.ID, "", false).ok {
		t.Fatal("snapshot without End waited for replay data")
	}
	const job = "\x1b]7501;state=blocked:id=job\x07"
	end, resumedEnd := int64(len(job)), int64(len(job+capWorking))
	for _, boundary := range []*int64{nil, &end, &resumedEnd} {
		s := readSignalFrames(info,
			fakeStreamFrame{event: &ptyd.Event{Type: "snapshot", End: &end}},
			fakeStreamFrame{data: []byte(job)},
			fakeStreamFrame{event: &ptyd.Event{Type: "snapshot", Offset: end, End: boundary, Resume: true}},
			fakeStreamFrame{data: []byte(capWorking)})
		got := s.terminalSignals(info.ID, "", false)
		if got.status.State != "working" || !got.secondaryBlockAt.Equal(info.OutputAt) {
			t.Fatalf("resume lost a primary or secondary report: %+v", got)
		}
		answered := s.agents.permissionAnsweredAt(info.ID, time.Time{}, false)
		if boundary != nil && *boundary > end {
			if !answered.IsZero() || !got.status.At.Equal(info.OutputAt) {
				t.Fatalf("resumed history answered a permission: %+v", got)
			}
		} else if !answered.After(info.OutputAt) {
			t.Fatalf("resume swallowed a live report: %+v", got)
		}
	}
}

func TestSignalWatchReplayNotificationTime(t *testing.T) {
	old := time.Now().Add(-time.Minute)
	info := ptyd.Info{ID: "term", NotifyAt: old, InputAt: old.Add(time.Second)}
	for _, tc := range []struct {
		buffered int
		frames   []string
		want     time.Time
	}{
		{len(capProgress + capNotify), []string{capProgress + capNotify}, old},
		{len(capNotify + capProgress), []string{capNotify + capProgress}, time.Time{}},
		{4, []string{capNotify}, old},
		{len("history"), []string{"history" + capProgress}, time.Time{}},
		// The daemon may have dated the OSC before we read its terminator.
		{4, []string{capNotify[:4], capNotify[4:]}, old},
		{len(capProgress) - 1, []string{capProgress[:len(capProgress)-1], "\x07"}, time.Time{}},
	} {
		end := int64(tc.buffered)
		frames := []fakeStreamFrame{{event: &ptyd.Event{Type: "snapshot", End: &end}}}
		for _, data := range tc.frames {
			frames = append(frames, fakeStreamFrame{data: []byte(data)})
		}
		s := readSignalFrames(info, frames...)
		got := s.terminalSignals(info.ID, "", false)
		if !got.ok || !got.notifyAt.Equal(tc.want) {
			t.Errorf("frames %q, end %d: notifyAt=%v, want %v", tc.frames, end, got.notifyAt, tc.want)
		}
	}
}

func TestSignalWatchCancelledBeforeAttach(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s := &Server{ctx: ctx, PTY: &ptyd.Client{Socket: filepath.Join(t.TempDir(), "absent.sock"), Spawn: func() error {
		t.Error("cancelled signal reader tried to start ptyd")
		return ptyd.ErrUnavailable
	}}}
	seen := s.terminalSignals("term", "", true)
	s.bg.Wait()
	if seen.ok || len(s.signalWatch) != 0 {
		t.Fatalf("cancelled reader reported signals or leaked a watch: %+v, %d watches", seen, len(s.signalWatch))
	}
}

func TestSignalWatchExitTailAcrossReaders(t *testing.T) {
	s, info, _ := orderedCardFixture(t)
	e := s.agents.runs["r"]
	e.manifest.Profile.Engine = "other"
	e.snap = model.Snapshot{Revision: "finished", ProcessExited: true}
	info.Agent = []byte(`{"run":"r","engine":"other"}`)
	info.OutputAt = time.Now()
	end := int64(100 + len(capWorking))
	final := end + int64(len(capDone+capIdle))
	frames := []fakeStreamFrame{
		{event: &ptyd.Event{Type: "snapshot", Offset: 100, Prefix: 1, End: &end, OutputEndSupported: true}},
		{data: []byte(" " + capWorking)},
		{event: &ptyd.Event{Type: "exit"}},
		{data: []byte(capDone[:3])}, {data: []byte(capDone[3:])},
		{data: []byte(capIdle)}, // an idle redraw keeps the same completion
	}
	complete := &ptyd.Event{Type: "output-end", End: &final}
	for _, marker := range []*ptyd.Event{nil, {Type: "output-error"}, {Type: "output-end"}, {Type: "output-end", End: &end}, complete} {
		w := &signalWatch{ready: make(chan struct{})}
		s.signalWatch = map[string]*signalWatch{info.ID: w}
		i := 0
		w.follow(func([]byte) ([]byte, *ptyd.Event, error) {
			if i == len(frames) {
				if got := s.terminalSignals(info.ID, "", false); got.status.State != "working" {
					t.Fatalf("published an unconfirmed tail: %+v", got)
				}
				if marker == nil {
					return nil, nil, io.EOF
				}
				return nil, marker, nil
			}
			fr := frames[i]
			i++
			return fr.data, fr.event, nil
		}, func() ptyd.Info { return info })
		s.dropSignals(info.ID, w)
		if marker != complete && (w.signals.ok || s.completedSignals(info.ID).ok) {
			t.Fatalf("incomplete output survived detach: %+v", marker)
		}
	}
	// The runtime exited while a detail reader held an earlier List.
	if v, _, err := s.agents.teamWithInfo("r", info.ID, &info, 1, false); err != nil || v.State != "done" || v.StateStartedAt.IsZero() {
		t.Fatalf("detail missed the completion: %v, %v", v.View, err)
	}
	info.Alive = false
	var ev agentEvent
	_, _, err := s.agents.teamWithEvent(t.Context(), "r", info.ID, &info, 1, false, &ev)
	if err != nil || ev.State != "done" || ev.at.IsZero() || ev.notification().DoneOffset != end+1 || len(s.signalWatch) != 0 {
		t.Fatalf("event after detail: %+v, %v", ev, err)
	}
}

func TestSignalWatchExitRedraw(t *testing.T) {
	info := ptyd.Info{ID: "term", OutputAt: time.Now().Add(-time.Minute)}
	for _, redraw := range []string{capIdle, capDone} {
		end, final := int64(len(capDone)), int64(len(capDone+redraw))
		s := readSignalFrames(info,
			fakeStreamFrame{event: &ptyd.Event{Type: "snapshot", End: &end, OutputEndSupported: true}},
			fakeStreamFrame{data: []byte(capDone)},
			fakeStreamFrame{event: &ptyd.Event{Type: "exit"}},
			fakeStreamFrame{data: []byte(redraw)},
			fakeStreamFrame{event: &ptyd.Event{Type: "output-end", End: &final}})
		if st := s.completedSignals(info.ID).status; st.DoneOffset != 1 || !st.At.Equal(info.OutputAt) {
			t.Fatalf("exit redraw %q redated a completion from before reset: %+v", redraw, st)
		}
	}
}

// fakeSignalPTYD speaks the subset of the ptyd protocol readSignals needs:
// hello, an attach whose replay already contains the CLI's question while the
// attach Info still predates it (the load-induced ordering: the reader
// attaches only after the question was printed), and a current get.
type fakeSignalPTYD struct {
	ln          net.Listener
	pid         int
	attachInfo  ptyd.Info // stale snapshot returned together with attach
	currentInfo ptyd.Info // current values returned by get at replay finish
	replay      []byte
	end         int64

	gets      chan struct{}
	snapshots chan struct{}
	live      chan fakeStreamFrame
	conns     map[net.Conn]bool
	mu        sync.Mutex
	stall     string
	blocked   chan struct{}
	closed    bool
	wg        sync.WaitGroup
}

func newFakeSignalPTYD(t *testing.T, attachInfo, currentInfo ptyd.Info, replay []byte) *fakeSignalPTYD {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "ptyd.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSignalPTYD{
		ln:          ln,
		attachInfo:  attachInfo,
		currentInfo: currentInfo,
		replay:      replay,
		end:         int64(len(replay)),
		gets:        make(chan struct{}, 8),
		snapshots:   make(chan struct{}, 8),
		live:        make(chan fakeStreamFrame, 16),
		conns:       map[net.Conn]bool{},
	}
	f.wg.Add(1)
	go f.serve()
	t.Cleanup(func() {
		f.mu.Lock()
		f.closed = true
		for conn := range f.conns {
			conn.Close()
		}
		f.mu.Unlock()
		ln.Close()
		f.wg.Wait()
	})
	return f
}

// Withhold one reply, then keep reading until the client closes the connection.
func (f *fakeSignalPTYD) stallNext(op string) <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stall, f.blocked = op, make(chan struct{})
	return f.blocked
}

func (f *fakeSignalPTYD) serve() {
	defer f.wg.Done()
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.mu.Lock()
		if f.closed {
			f.mu.Unlock()
			conn.Close()
			return
		}
		f.conns[conn] = true
		f.wg.Add(1)
		f.mu.Unlock()
		go f.handle(conn)
	}
}

func (f *fakeSignalPTYD) handle(conn net.Conn) {
	defer f.wg.Done()
	defer conn.Close()
	defer func() { f.mu.Lock(); delete(f.conns, conn); f.mu.Unlock() }()
	if _, _, err := ptyd.ReadFrame(conn); err != nil { // hello request
		return
	}
	pid := f.pid
	if pid == 0 {
		pid = 4242
	}
	if ptyd.WriteJSON(conn, ptyd.Response{OK: true, Version: ptyd.Version, PID: pid}) != nil {
		return
	}
	for {
		_, b, err := ptyd.ReadFrame(conn)
		if err != nil {
			return
		}
		var req ptyd.Request
		if json.Unmarshal(b, &req) != nil {
			return
		}
		f.mu.Lock()
		if f.stall == req.Op {
			f.stall = ""
			close(f.blocked)
			f.mu.Unlock()
			continue
		}
		f.mu.Unlock()
		switch req.Op {
		case "list":
			if ptyd.WriteJSON(conn, ptyd.Response{OK: true, Terminals: []ptyd.Info{f.currentInfo}}) != nil {
				return
			}
		case "screen":
			if ptyd.WriteJSON(conn, ptyd.Response{OK: true, Screen: &ptyd.Screen{Lines: []string{"fresh"}}}) != nil {
				return
			}
		case "attach":
			if ptyd.WriteJSON(conn, ptyd.Response{OK: true, Terminal: &f.attachInfo}) != nil {
				return
			}
			f.mu.Lock()
			end := f.end
			f.mu.Unlock()
			from := int64(0)
			if req.Since != nil && *req.Since >= 0 && *req.Since <= end {
				from = *req.Since
			}
			snap := ptyd.Event{Type: "snapshot", Offset: from, End: &end}
			if ptyd.WriteJSON(conn, snap) != nil {
				return
			}
			select {
			case f.snapshots <- struct{}{}:
			default:
			}
			if ptyd.WriteFrame(conn, ptyd.FrameData, f.replay[from:]) != nil {
				return
			}
			// Keep the stream open like a live terminal and forward any test-injected frames.
			done := make(chan struct{})
			go func() {
				defer close(done)
				for {
					if _, _, err := ptyd.ReadFrame(conn); err != nil {
						return
					}
				}
			}()
			for {
				select {
				case <-done:
					return
				case fr := <-f.live:
					if fr.event != nil {
						if ptyd.WriteJSON(conn, *fr.event) != nil {
							return
						}
					} else if ptyd.WriteFrame(conn, ptyd.FrameData, fr.data) != nil {
						return
					}
				}
			}
		case "get":
			f.gets <- struct{}{}
			info := f.currentInfo
			if ptyd.WriteJSON(conn, ptyd.Response{OK: true, Terminal: &info}) != nil {
				return
			}
		}
	}
}

// A reader that attaches after the CLI asked its question must date the
// signals found in the replay from the daemon's current Info, not from the
// stale Info captured at attach. Before the fix the stale zero NotifyAt wiped
// the notification and the stale OutputAt predated the user's input, so a
// waiting CLI was reported as 空闲/done under load.
func TestReadSignalsReplayUsesCurrentInfo(t *testing.T) {
	base := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	attachInfo := ptyd.Info{ID: "term-1", Alive: true, OutputAt: base, InputAt: base}
	currentInfo := ptyd.Info{
		ID:       "term-1",
		Alive:    true,
		OutputAt: base.Add(time.Second),
		InputAt:  base.Add(2 * time.Second),
		NotifyAt: base.Add(time.Second),
	}
	// An OSC 7501 blocked report followed by an OSC 9 notification, both
	// already buffered when the reader attaches.
	replay := []byte("\x1b]7501;state=blocked:app=claude-code\x1b\\\x1b]9;needs you\x07")
	fake := newFakeSignalPTYD(t, attachInfo, currentInfo, replay)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := &Server{
		PTY:         &ptyd.Client{Socket: fake.ln.Addr().String()},
		ctx:         ctx,
		cancel:      cancel,
		signalWatch: map[string]*signalWatch{},
	}

	seen := s.terminalSignals("term-1", "", true)
	if !seen.ok {
		t.Fatal("replay signals never became ready")
	}
	if seen.status.State != "blocked" {
		t.Fatalf("replay status = %q, want blocked", seen.status.State)
	}
	if !seen.status.At.Equal(currentInfo.OutputAt) {
		t.Fatalf("blocked status At = %s, want current OutputAt %s", seen.status.At, currentInfo.OutputAt)
	}
	if !seen.notifyAt.Equal(currentInfo.NotifyAt) {
		t.Fatalf("replay notifyAt = %s, want current NotifyAt %s", seen.notifyAt, currentInfo.NotifyAt)
	}

	// The fresh values come from a get issued when the replay finishes.
	select {
	case <-fake.gets:
	case <-time.After(2 * time.Second):
		t.Fatal("finishReplay did not refresh the terminal info")
	}

	cancel()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.signalMu.Lock()
		_, alive := s.signalWatch["term-1"]
		s.signalMu.Unlock()
		if !alive {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("readSignals goroutine did not stop after context cancel")
}

func TestProgramStatusPostReadyGapClearsSecondary(t *testing.T) {
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	info := ptyd.Info{ID: "term-gap", Alive: true, OutputAt: base}
	// Initial replay has a secondary working job and a secondary blocked job.
	replay := []byte("\x1b]7501;state=working:id=job-work\x1b\\\x1b]7501;state=blocked:id=job-blk\x1b\\")
	fake := newFakeSignalPTYD(t, info, info, replay)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := &Server{
		PTY:         &ptyd.Client{Socket: fake.ln.Addr().String()},
		ctx:         ctx,
		cancel:      cancel,
		signalWatch: map[string]*signalWatch{},
	}

	seen := s.terminalSignals("term-gap", "", true)
	if !seen.ok {
		t.Fatal("replay signals never became ready")
	}
	if at, ok := seen.secondaryWorking(); !ok || !at.Equal(base) {
		t.Fatalf("replay secondaryWorking = (%v, %v), want (%v, true)", at, ok, base)
	}
	if at, ok := seen.secondaryBlocked(); !ok || !at.Equal(base) {
		t.Fatalf("replay secondaryBlocked = (%v, %v), want (%v, true)", at, ok, base)
	}

	waitFor := func(desc string, pred func(termSignals) bool) termSignals {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			cur := s.terminalSignals("term-gap", "", false)
			if pred(cur) {
				return cur
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s; last=%+v", desc, s.terminalSignals("term-gap", "", false))
		return termSignals{}
	}

	// Post-ready Resume=true snapshot preserves existing secondary jobs.
	resumeEnd := int64(len(replay))
	fake.live <- fakeStreamFrame{event: &ptyd.Event{Type: "snapshot", Offset: resumeEnd, End: &resumeEnd, Resume: true}}
	fake.live <- fakeStreamFrame{data: []byte("\x1b]7501;state=done\x1b\\")}
	cur := waitFor("resume primary done", func(sig termSignals) bool { return sig.status.State == "done" })
	if _, ok := cur.secondaryWorking(); !ok {
		t.Fatal("Resume=true snapshot must preserve secondaryWorking")
	}
	if _, ok := cur.secondaryBlocked(); !ok {
		t.Fatal("Resume=true snapshot must preserve secondaryBlocked")
	}

	// Post-ready non-resume snapshot (gap resync) clears stale secondary jobs,
	// and replayed bytes after it repopulate only still-active jobs.
	gapEnd := int64(len(replay) + 100)
	fake.live <- fakeStreamFrame{event: &ptyd.Event{Type: "snapshot", Offset: gapEnd, End: &gapEnd, Resume: false}}
	cur = waitFor("gap clear secondary", func(sig termSignals) bool {
		_, w := sig.secondaryWorking()
		_, b := sig.secondaryBlocked()
		return !w && !b
	})

	// Replayed bytes after the gap repopulate a still-active job.
	fake.live <- fakeStreamFrame{data: []byte("\x1b]7501;state=working:id=job-alive\x1b\\")}
	cur = waitFor("post-gap repopulated job", func(sig termSignals) bool {
		_, w := sig.secondaryWorking()
		return w
	})
	if _, b := cur.secondaryBlocked(); b {
		t.Fatal("stale blocked job should not return after gap resync")
	}

	// Primary state=clear clears remaining secondary jobs.
	fake.live <- fakeStreamFrame{data: []byte("\x1b]7501;state=clear\x1b\\")}
	waitFor("primary clear removes secondary", func(sig termSignals) bool {
		_, w := sig.secondaryWorking()
		return sig.status.State == "" && !w
	})
}

func TestSignalWatchAgentSwitch(t *testing.T) {
	info := ptyd.Info{ID: "term", Alive: true, NotifyAt: time.Now()}
	snap := fakeStreamFrame{event: &ptyd.Event{Type: "snapshot", End: new(int64)}}
	for _, event := range []string{"agent-released", "agent-attached"} {
		boundary := fakeStreamFrame{event: &ptyd.Event{Type: event, ID: info.ID}}
		for _, cut := range []int{len(capWorking), 8} {
			s := readSignalFrames(info, snap, fakeStreamFrame{data: []byte(capWorking[:cut])},
				boundary, fakeStreamFrame{data: []byte(capWorking[cut:])})
			if at := s.agents.permissionAnsweredAt(info.ID, time.Time{}, false); !at.IsZero() {
				t.Errorf("%s after byte %d retained an earlier working report", event, cut)
			}
		}
	}

	// A gap can rewind the replay across the last binding. Old secondary
	// jobs and notifications must not shadow the next CLI's own report.
	const old = capNotify + "\x1b]7501;state=blocked:id=old\x07"
	end := int64(len(old))
	s := readSignalFrames(info, snap, fakeStreamFrame{data: []byte(old)},
		fakeStreamFrame{event: &ptyd.Event{Type: "agent-attached"}},
		fakeStreamFrame{event: &ptyd.Event{Type: "gap"}},
		fakeStreamFrame{event: &ptyd.Event{Type: "snapshot", End: &end}},
		fakeStreamFrame{data: []byte(old + capWorking)})
	got := s.terminalSignals(info.ID, "", false)
	if got.hasSecondaryBlock || !got.notifyAt.IsZero() || got.status.State != "working" || got.status.Replayed {
		t.Errorf("signals after a replay across the handoff: %+v", got)
	}
}

func TestSignalWatchScopesDaemonPIDAcrossRestart(t *testing.T) {
	now := time.Now().UTC()
	info := ptyd.Info{ID: "term-epoch", WS: "ws", Alive: true, OutputAt: now, Agent: []byte(`{"run":"r","engine":"other"}`)}
	fake1 := newFakeSignalPTYD(t, info, info, []byte(capDone))
	fake1.pid = 4242
	fake2 := newFakeSignalPTYD(t, info, info, []byte(capDone))
	fake2.pid = 4243

	observe := func(fake *fakeSignalPTYD) agentEvent {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s, _, _ := orderedCardFixture(t)
		s.ctx, s.cancel = ctx, cancel
		s.PTY = &ptyd.Client{Socket: fake.ln.Addr().String()}
		s.signalWatch = map[string]*signalWatch{}
		s.agents.runs["r"].manifest.Profile.Engine = "other"
		if seen := s.terminalSignals(info.ID, "", true); !seen.ok || seen.status.DoneOffset != 1 {
			t.Fatalf("pid %d replay signals = %+v, want ok with DoneOffset=1", fake.pid, seen)
		}
		var ev agentEvent
		if _, _, err := s.agents.teamWithEvent(ctx, "r", info.ID, &info, 0, false, &ev); err != nil {
			t.Fatalf("pid %d teamWithEvent: %v", fake.pid, err)
		}
		cancel()
		s.bg.Wait()
		return ev
	}

	ev1 := observe(fake1)
	ev1Again := observe(fake1)
	ev2 := observe(fake2)
	if ev1.notification().DoneOffset != 1 || ev2.notification().DoneOffset != 1 {
		t.Fatalf("unexpected offsets: ev1=%+v ev2=%+v", ev1.notification(), ev2.notification())
	}
	if ev1.notification().Terminal != ev1Again.notification().Terminal {
		t.Fatalf("same ptyd produced unstable stream identity: %q vs %q", ev1.notification().Terminal, ev1Again.notification().Terminal)
	}
	if ev1.notification().Terminal == ev2.notification().Terminal {
		t.Fatalf("restarted ptyd reused OSC stream identity %q", ev1.notification().Terminal)
	}
}
