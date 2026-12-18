package mac

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"loom/internal/channel"
)

type rawEventStream struct {
	mu     sync.Mutex
	frames []map[string]any
	ch     chan map[string]any
	done   chan struct{}
}

func watchAllEvents(t *testing.T, e *env) *rawEventStream {
	t.Helper()
	conn, _, err := e.dial("/api/mac/events", http.Header{"Authorization": {"Bearer " + testToken}})
	if err != nil {
		t.Fatal(err)
	}
	s := &rawEventStream{ch: make(chan map[string]any, 256), done: make(chan struct{})}
	t.Cleanup(func() {
		conn.CloseNow()
		<-s.done
	})
	go func() {
		defer close(s.done)
		for {
			_, b, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(b, &m) == nil {
				s.mu.Lock()
				s.frames = append(s.frames, m)
				s.mu.Unlock()
				select {
				case s.ch <- m:
				default:
				}
			}
		}
	}()
	return s
}

func (s *rawEventStream) waitFrame(t *testing.T, match func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case f := <-s.ch:
			if match(f) {
				return f
			}
		case <-deadline:
			t.Fatal("timed out waiting for /api/mac/events frame")
			return nil
		}
	}
}

func (s *rawEventStream) snapshot() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]map[string]any, len(s.frames))
	copy(out, s.frames)
	return out
}

type asyncTestHost struct {
	conn *websocket.Conn
	wmu  sync.Mutex
}

func (h *asyncTestHost) writeJSON(t *testing.T, v any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h.wmu.Lock()
	err := wsjson.Write(ctx, h.conn, v)
	h.wmu.Unlock()
	if err != nil {
		t.Fatalf("host write %v: %v", v, err)
	}
}

func dialAsyncHost(t *testing.T, e *env, handle func(h *asyncTestHost, r request)) *asyncTestHost {
	t.Helper()
	conn, _, err := e.dial("/api/mac/host", http.Header{"Authorization": {"Bearer " + testToken}})
	if err != nil {
		t.Fatal(err)
	}
	ah := &asyncTestHost{conn: conn}
	t.Cleanup(func() { conn.CloseNow() })
	go func() {
		for {
			_, b, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var r request
			if json.Unmarshal(b, &r) != nil || r.Type != "" || handle == nil {
				continue
			}
			go handle(ah, r)
		}
	}()
	waitFor(t, e.hub.Connected)
	return ah
}

func newWiredChannelManager(t *testing.T, e *env) *channel.Manager {
	t.Helper()
	m, err := channel.New(channel.Options{
		Dir:       filepath.Join(t.TempDir(), "channels"),
		Mac:       e.hub,
		Connected: e.hub.Connected,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	e.hub.opts.Channels = m.List
	e.hub.opts.ChannelStats = m.UpdateStats
	e.hub.opts.HostChanged = m.HostChanged
	e.hub.opts.RevokeChannels = m.Revoke
	return m
}

func TestRevokeChannelsDuringInFlightChannelRPCsDoesNotDeadlock(t *testing.T) {
	t.Run("phone_revoke_during_non_device_open", func(t *testing.T) {
		e := newEnv(t)
		m := newWiredChannelManager(t, e)

		revokeEntered := make(chan bool, 4)
		revokeDone := make(chan bool, 4)
		e.hub.opts.RevokeChannels = func(phoneOnly bool) {
			revokeEntered <- phoneOnly
			m.Revoke(phoneOnly)
			revokeDone <- phoneOnly
		}

		openReceived := make(chan struct{})
		releaseOpen := make(chan struct{})
		var releaseOnce sync.Once
		unblockOpen := func() { releaseOnce.Do(func() { close(releaseOpen) }) }
		defer unblockOpen()

		ah := dialAsyncHost(t, e, func(h *asyncTestHost, r request) {
			switch r.Op {
			case "channel.open":
				close(openReceived)
				<-releaseOpen
				h.writeJSON(t, map[string]any{"id": r.ID, "result": map[string]any{}, "effect": "L0"})
			case "apps":
				h.writeJSON(t, map[string]any{"id": r.ID, "result": map[string]any{"apps": []string{"Finder"}}, "effect": "L0"})
			default:
				h.writeJSON(t, map[string]any{"id": r.ID, "result": map[string]any{}, "effect": "L0"})
			}
		})

		openErr := make(chan error, 1)
		go func() {
			_, err := m.Open(context.Background(), channel.Spec{Name: "web", Kind: channel.ToMac, Port: 3000})
			openErr <- err
		}()

		select {
		case <-openReceived:
		case <-time.After(5 * time.Second):
			t.Fatal("channel.open never reached host")
		}

		// Send phone-only revocation plus channel-stats while Manager.Open holds opMu.
		ah.writeJSON(t, map[string]any{"type": "channels-revoked", "scope": "phone"})
		ah.writeJSON(t, map[string]any{
			"type":     "channel-stats",
			"channels": []channel.Stats{{Name: "web", State: "opening", Conns: 0}},
		})

		select {
		case phoneOnly := <-revokeEntered:
			if !phoneOnly {
				t.Fatal("expected phoneOnly=true revoke")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("RevokeChannels callback never started")
		}

		// While m.Revoke(true) is blocked on m.opMu, serveHost's read loop must
		// remain responsive for concurrent Mac RPC replies and WebSocket PONGs.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, err := e.hub.Do(ctx, Caller{}, "apps", nil); err != nil {
			t.Fatalf("concurrent apps RPC blocked while Revoke waited on opMu: %v", err)
		}
		e.hub.mu.Lock()
		hs := e.hub.host
		e.hub.mu.Unlock()
		if err := hs.conn.Ping(ctx); err != nil {
			t.Fatalf("host WebSocket Ping failed while Revoke waited on opMu: %v", err)
		}

		// Unblock channel.open reply; Open must complete cleanly and unblock Revoke.
		unblockOpen()
		select {
		case err := <-openErr:
			if err != nil {
				t.Fatalf("Manager.Open failed: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Manager.Open deadlocked against RevokeChannels")
		}
		select {
		case phoneOnly := <-revokeDone:
			if !phoneOnly {
				t.Fatal("expected phoneOnly=true revoke completion")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("RevokeChannels did not finish after Open released opMu")
		}

		list := m.List()
		if len(list) != 1 || list[0].Name != "web" {
			t.Fatalf("non-device channel lost after phone-only revoke: %+v", list)
		}
	})

	t.Run("full_revoke_during_channel_close", func(t *testing.T) {
		e := newEnv(t)
		m := newWiredChannelManager(t, e)

		revokeEntered := make(chan bool, 4)
		revokeDone := make(chan bool, 4)
		e.hub.opts.RevokeChannels = func(phoneOnly bool) {
			revokeEntered <- phoneOnly
			m.Revoke(phoneOnly)
			revokeDone <- phoneOnly
		}

		closeReceived := make(chan struct{})
		releaseClose := make(chan struct{})
		var releaseOnce sync.Once
		unblockClose := func() { releaseOnce.Do(func() { close(releaseClose) }) }
		defer unblockClose()

		ah := dialAsyncHost(t, e, func(h *asyncTestHost, r request) {
			if r.Op == "channel.close" {
				close(closeReceived)
				<-releaseClose
			}
			h.writeJSON(t, map[string]any{"id": r.ID, "result": map[string]any{}, "effect": "L0"})
		})

		openTestToMacChannel(t, e, m, "web", 3001)

		closeErr := make(chan error, 1)
		go func() {
			closeErr <- m.Close(context.Background(), "web")
		}()

		select {
		case <-closeReceived:
		case <-time.After(5 * time.Second):
			t.Fatal("channel.close never reached host")
		}

		ah.writeJSON(t, map[string]any{"type": "status", "state": map[string]any{"enabled": false}})
		select {
		case phoneOnly := <-revokeEntered:
			if phoneOnly {
				t.Fatal("status enabled:false must trigger full revoke")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("RevokeChannels callback never started during Close")
		}

		unblockClose()
		select {
		case err := <-closeErr:
			if err != nil {
				t.Fatalf("Manager.Close failed: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Manager.Close deadlocked against RevokeChannels")
		}
		select {
		case <-revokeDone:
		case <-time.After(5 * time.Second):
			t.Fatal("RevokeChannels did not finish after Close released opMu")
		}
	})

	t.Run("revoke_during_channel_update_close_and_rollback", func(t *testing.T) {
		e := newEnv(t)
		m := newWiredChannelManager(t, e)

		revokeEntered := make(chan bool, 4)
		revokeDone := make(chan bool, 4)
		e.hub.opts.RevokeChannels = func(phoneOnly bool) {
			revokeEntered <- phoneOnly
			m.Revoke(phoneOnly)
			revokeDone <- phoneOnly
		}

		closeReceived := make(chan struct{})
		releaseClose := make(chan struct{})
		rollbackReceived := make(chan struct{})
		releaseRollback := make(chan struct{})
		var closeOnce, rollbackOnce sync.Once
		unblockClose := func() { closeOnce.Do(func() { close(releaseClose) }) }
		unblockRollback := func() { rollbackOnce.Do(func() { close(releaseRollback) }) }
		defer unblockClose()
		defer unblockRollback()

		var openCount atomic.Int32
		ah := dialAsyncHost(t, e, func(h *asyncTestHost, r request) {
			switch r.Op {
			case "channel.close":
				if r.Args["name"] == "web" && openCount.Load() == 1 {
					close(closeReceived)
					<-releaseClose
				}
				h.writeJSON(t, map[string]any{"id": r.ID, "result": map[string]any{}, "effect": "L0"})
			case "channel.open":
				n := openCount.Add(1)
				switch n {
				case 1:
					h.writeJSON(t, map[string]any{"id": r.ID, "result": map[string]any{}, "effect": "L0"})
				case 2:
					// Deny the edited port so Update enters rollback openLocked.
					h.writeJSON(t, map[string]any{"id": r.ID, "error": "拒绝新端口", "code": "denied"})
				case 3:
					close(rollbackReceived)
					<-releaseRollback
					h.writeJSON(t, map[string]any{"id": r.ID, "result": map[string]any{}, "effect": "L0"})
				default:
					h.writeJSON(t, map[string]any{"id": r.ID, "result": map[string]any{}, "effect": "L0"})
				}
			default:
				h.writeJSON(t, map[string]any{"id": r.ID, "result": map[string]any{}, "effect": "L0"})
			}
		})

		openTestToMacChannel(t, e, m, "web", 3002)

		updateErr := make(chan error, 1)
		go func() {
			_, err := m.Update(context.Background(), "web", channel.Spec{Name: "web", Kind: channel.ToMac, Port: 3003})
			updateErr <- err
		}()

		// Phase 1: phone revoke during Update's initial channel.close under opMu.
		select {
		case <-closeReceived:
		case <-time.After(5 * time.Second):
			t.Fatal("Update channel.close never reached host")
		}
		ah.writeJSON(t, map[string]any{"type": "channels-revoked", "scope": "phone"})
		select {
		case <-revokeEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("first RevokeChannels never started during Update close")
		}
		unblockClose()

		// Phase 2: phone revoke during Update's rollback openLocked under opMu.
		select {
		case <-rollbackReceived:
		case <-time.After(5 * time.Second):
			t.Fatal("Update rollback channel.open never reached host")
		}
		ah.writeJSON(t, map[string]any{"type": "channels-revoked", "scope": "phone"})
		unblockRollback()

		select {
		case err := <-updateErr:
			if err == nil {
				t.Fatal("expected Update to fail after host denied edited port")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Manager.Update deadlocked against RevokeChannels")
		}
		select {
		case <-revokeDone:
		case <-time.After(5 * time.Second):
			t.Fatal("RevokeChannels did not complete after Update released opMu")
		}

		list := m.List()
		if len(list) != 1 || list[0].Port != 3002 {
			t.Fatalf("Update rollback did not restore original channel: %+v", list)
		}
	})
}

func TestActiveHostRevokeBeforeCleanDisconnectStillRuns(t *testing.T) {
	e := newEnv(t)
	chDir := filepath.Join(t.TempDir(), "channels")
	m, err := channel.New(channel.Options{
		Dir:       chDir,
		Mac:       e.hub,
		Connected: e.hub.Connected,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)

	statsEntered := make(chan struct{})
	releaseStats := make(chan struct{})
	var gateOnce, releaseOnce sync.Once
	unblockStats := func() { releaseOnce.Do(func() { close(releaseStats) }) }
	defer unblockStats()

	var mu sync.Mutex
	var order []string
	e.hub.opts.Channels = m.List
	e.hub.opts.ChannelStats = func(stats []channel.Stats) {
		gateOnce.Do(func() {
			close(statsEntered)
			<-releaseStats
		})
		m.UpdateStats(stats)
	}
	e.hub.opts.RevokeChannels = func(phoneOnly bool) {
		mu.Lock()
		order = append(order, "revoke")
		mu.Unlock()
		m.Revoke(phoneOnly)
	}
	e.hub.opts.HostChanged = func(connected bool) {
		mu.Lock()
		if connected {
			order = append(order, "connected")
		} else {
			order = append(order, "disconnected")
		}
		mu.Unlock()
		m.HostChanged(connected)
	}

	replyOK := func(r request) map[string]any { return map[string]any{"result": map[string]any{}, "effect": "L0"} }
	hs1 := e.host(replyOK)
	openTestToMacChannel(t, e, m, "web", 3010)

	// Park the callback worker inside ChannelStats so the upcoming revoke stays
	// queued until after hs1 disconnects cleanly (h.host == nil, h.lastHost == hs1).
	sendChannelStats(t, hs1.conn, channel.Stats{Name: "web", State: "ready", Conns: 1})
	select {
	case <-statsEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("ChannelStats callback never started")
	}

	events := watchAllEvents(t, e)
	events.waitFrame(t, func(f map[string]any) bool { return f["type"] == "host" })

	if err := wsjson.Write(context.Background(), hs1.conn, map[string]any{"type": "channels-revoked", "scope": "all"}); err != nil {
		t.Fatal(err)
	}
	events.waitFrame(t, func(f map[string]any) bool { return f["type"] == "channels-revoked" })

	// Disconnect hs1 immediately while revoke is still queued behind ChannelStats.
	hs1.conn.CloseNow()
	waitFor(t, func() bool { return !e.hub.Connected() })

	// Release the worker; revoke from the active non-replaced host must still run
	// before HostChanged(false) and clear both live channels and channels.json.
	unblockStats()
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(order) == 3
	})

	mu.Lock()
	gotOrder := append([]string(nil), order...)
	mu.Unlock()
	if gotOrder[0] != "connected" || gotOrder[1] != "revoke" || gotOrder[2] != "disconnected" {
		t.Fatalf("callback order = %v, want [connected revoke disconnected]", gotOrder)
	}
	if list := m.List(); len(list) != 0 {
		t.Fatalf("revoked channel survived clean disconnect: %+v", list)
	}
	data, err := os.ReadFile(filepath.Join(chDir, "channels.json"))
	if err != nil {
		t.Fatalf("read channels.json: %v", err)
	}
	var saved []channel.Spec
	if err := json.Unmarshal(data, &saved); err != nil || len(saved) != 0 {
		t.Fatalf("channels.json retained revoked channel: %s (%v)", data, err)
	}
}

func TestReplacedHostStaleRevokeAndEventsRejected(t *testing.T) {
	t.Run("queued_revoke_dropped_after_replacement_and_after_new_host_disconnects", func(t *testing.T) {
		e := newEnv(t)
		chDir := filepath.Join(t.TempDir(), "channels")
		m, err := channel.New(channel.Options{
			Dir:       chDir,
			Mac:       e.hub,
			Connected: e.hub.Connected,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Shutdown)

		statsEntered := make(chan struct{})
		releaseStats := make(chan struct{})
		var gateOnce, releaseOnce sync.Once
		unblockStats := func() { releaseOnce.Do(func() { close(releaseStats) }) }
		defer unblockStats()

		var revokeCalls atomic.Int32
		e.hub.opts.Channels = m.List
		e.hub.opts.ChannelStats = func(stats []channel.Stats) {
			gateOnce.Do(func() {
				close(statsEntered)
				<-releaseStats
			})
			m.UpdateStats(stats)
		}
		e.hub.opts.HostChanged = m.HostChanged
		e.hub.opts.RevokeChannels = func(phoneOnly bool) {
			revokeCalls.Add(1)
			m.Revoke(phoneOnly)
		}

		replyOK := func(r request) map[string]any { return map[string]any{"result": map[string]any{}, "effect": "L0"} }
		hs1 := e.host(replyOK)
		openTestToMacChannel(t, e, m, "web", 3020)

		e.hub.mu.Lock()
		oldHost := e.hub.host
		e.hub.mu.Unlock()

		// Park the callback worker inside hs1's ChannelStats.
		sendChannelStats(t, hs1.conn, channel.Stats{Name: "web", State: "ready", Conns: 1})
		select {
		case <-statsEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("hs1 ChannelStats never started")
		}

		events := watchAllEvents(t, e)
		events.waitFrame(t, func(f map[string]any) bool { return f["type"] == "host" })

		// Queue hs1's channels-revoked behind the parked worker.
		if err := wsjson.Write(context.Background(), hs1.conn, map[string]any{"type": "channels-revoked", "scope": "all"}); err != nil {
			t.Fatal(err)
		}
		events.waitFrame(t, func(f map[string]any) bool { return f["type"] == "channels-revoked" })

		// Replace hs1 with hs2 before hs1's queued revoke executes.
		hs2Ready := make(chan *fakeHost, 1)
		go func() { hs2Ready <- e.host(replyOK) }()
		events.waitFrame(t, func(f map[string]any) bool {
			return f["type"] == "host" && f["connected"] == true
		})

		// Release worker: hs1's queued revoke must be dropped because hs2 owns the hub.
		unblockStats()
		hs2 := <-hs2Ready
		sendChannelStats(t, hs2.conn, channel.Stats{Name: "web", State: "ready", Conns: 2})
		waitFor(t, func() bool {
			list := m.List()
			return len(list) == 1 && list[0].State == "ready" && list[0].Conns == 2
		})

		if got := revokeCalls.Load(); got != 0 {
			t.Fatalf("replaced hs1 triggered RevokeChannels %d times, want 0", got)
		}

		// Even after hs2 later disconnects (h.host == nil), hs1 is NOT lastHost
		// and must not be able to wipe hs2's persisted channels.
		hs2.conn.CloseNow()
		waitFor(t, func() bool {
			list := m.List()
			return !e.hub.Connected() && len(list) == 1 && list[0].State == "disconnected"
		})
		e.hub.notifyRevokeChannels(oldHost, false)
		e.hub.enqueueCallback(hostCallback{kind: cbRevokeChannels, hs: oldHost, phoneOnly: false})
		e.hub.waitCallbacks()

		if got := revokeCalls.Load(); got != 0 {
			t.Fatalf("stale hs1 revoked after hs2 disconnect (%d calls), want 0", got)
		}
		if list := m.List(); len(list) != 1 || list[0].Name != "web" {
			t.Fatalf("hs2 channel wiped by stale hs1 revoke: %+v", list)
		}
		data, err := os.ReadFile(filepath.Join(chDir, "channels.json"))
		if err != nil {
			t.Fatalf("read channels.json: %v", err)
		}
		var saved []channel.Spec
		if err := json.Unmarshal(data, &saved); err != nil || len(saved) != 1 || saved[0].Name != "web" {
			t.Fatalf("channels.json corrupted by stale hs1 revoke: %s (%v)", data, err)
		}
	})

	t.Run("stale_status_revoke_and_activity_frames_never_broadcast_after_replacement", func(t *testing.T) {
		e := newEnv(t)
		m := newWiredChannelManager(t, e)
		var revokeCalls atomic.Int32
		e.hub.opts.RevokeChannels = func(phoneOnly bool) {
			revokeCalls.Add(1)
			m.Revoke(phoneOnly)
		}

		events := watchAllEvents(t, e)
		events.waitFrame(t, func(f map[string]any) bool { return f["type"] == "host" && f["connected"] == false })

		replyOK := func(r request) map[string]any { return map[string]any{"result": map[string]any{}, "effect": "L0"} }
		hs1 := e.host(replyOK)
		events.waitFrame(t, func(f map[string]any) bool { return f["type"] == "host" && f["connected"] == true })
		openTestToMacChannel(t, e, m, "web", 3021)

		e.hub.mu.Lock()
		oldHost := e.hub.host
		e.hub.mu.Unlock()

		hs2 := e.host(replyOK)
		defer hs2.conn.CloseNow()
		hs1.conn.CloseNow()
		events.waitFrame(t, func(f map[string]any) bool { return f["type"] == "host" && f["connected"] == true })

		// hs2 publishes live enabled:true status.
		if err := wsjson.Write(context.Background(), hs2.conn, map[string]any{
			"type":  "status",
			"state": map[string]any{"enabled": true},
		}); err != nil {
			t.Fatal(err)
		}
		events.waitFrame(t, func(f map[string]any) bool { return f["type"] == "status" })

		// Simulate hs1's read goroutine waking up late with stale status/revoke/activity frames.
		staleFrames := []struct {
			typ string
			raw []byte
		}{
			{"status", []byte(`{"type":"status","state":{"enabled":false}}`)},
			{"channels-revoked", []byte(`{"type":"channels-revoked","scope":"all"}`)},
			{"macActivity", []byte(`{"type":"macActivity","op":"apps","target":"stale-hs1"}`)},
		}
		for _, sf := range staleFrames {
			e.hub.receive(oldHost, hostMessage{Type: sf.typ}, sf.raw)
		}
		e.hub.waitCallbacks()

		// Send a sentinel frame from hs2 so we know all prior page frames were delivered.
		if err := wsjson.Write(context.Background(), hs2.conn, map[string]any{
			"type":   "macActivity",
			"op":     "status",
			"target": "sentinel-hs2",
		}); err != nil {
			t.Fatal(err)
		}
		events.waitFrame(t, func(f map[string]any) bool {
			return f["type"] == "macActivity" && f["target"] == "sentinel-hs2"
		})

		if got := revokeCalls.Load(); got != 0 {
			t.Fatalf("stale hs1 frames invoked RevokeChannels %d times, want 0", got)
		}
		if list := m.List(); len(list) != 1 || list[0].Name != "web" {
			t.Fatalf("hs2 channel wiped by stale hs1 frames: %+v", list)
		}

		frames := events.snapshot()
		for _, f := range frames {
			switch f["type"] {
			case "channels-revoked":
				t.Fatalf("stale channels-revoked leaked to /api/mac/events: %+v", frames)
			case "macActivity":
				if f["target"] == "stale-hs1" {
					t.Fatalf("stale macActivity leaked to /api/mac/events: %+v", frames)
				}
			case "status":
				state, _ := f["state"].(map[string]any)
				if enabled, ok := state["enabled"].(bool); ok && !enabled {
					t.Fatalf("stale status(enabled:false) leaked to /api/mac/events: %+v", frames)
				}
			}
		}
	})
}

func TestCallbackQueueCoalescingAndCloseDrain(t *testing.T) {
	t.Run("coalesces_flood_and_preserves_full_revoke", func(t *testing.T) {
		e := newEnv(t)

		gateEntered := make(chan struct{})
		releaseGate := make(chan struct{})
		var gateOnce, releaseOnce sync.Once
		unblockGate := func() { releaseOnce.Do(func() { close(releaseGate) }) }
		defer unblockGate()

		var mu sync.Mutex
		var gotStats []int
		var gotRevokes []bool

		e.hub.opts.ChannelStats = func(stats []channel.Stats) {
			gateOnce.Do(func() {
				close(gateEntered)
				<-releaseGate
			})
			mu.Lock()
			if len(stats) > 0 {
				gotStats = append(gotStats, stats[0].Conns)
			}
			mu.Unlock()
		}
		e.hub.opts.RevokeChannels = func(phoneOnly bool) {
			mu.Lock()
			gotRevokes = append(gotRevokes, phoneOnly)
			mu.Unlock()
		}

		ah := dialAsyncHost(t, e, func(h *asyncTestHost, r request) {
			h.writeJSON(t, map[string]any{"id": r.ID, "result": map[string]any{"apps": []string{"Finder"}}, "effect": "L0"})
		})

		// First stats frame parks the callback worker.
		ah.writeJSON(t, map[string]any{
			"type":     "channel-stats",
			"channels": []channel.Stats{{Name: "web", State: "ready", Conns: 1}},
		})
		select {
		case <-gateEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("initial ChannelStats never started")
		}

		// Flood alternating stats and revokes (phone -> all -> phone) while worker is stalled.
		for i := 2; i <= 100; i++ {
			ah.writeJSON(t, map[string]any{
				"type":     "channel-stats",
				"channels": []channel.Stats{{Name: "web", State: "ready", Conns: i}},
			})
			scope := "phone"
			if i == 50 {
				scope = "all"
			}
			ah.writeJSON(t, map[string]any{"type": "channels-revoked", "scope": scope})
		}

		// Barrier RPC proves serveHost read all 200 frames without blocking.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, err := e.hub.Do(ctx, Caller{}, "apps", nil); err != nil {
			t.Fatalf("RPC blocked during event flood: %v", err)
		}

		e.hub.cbMu.Lock()
		qLen := len(e.hub.cbQueue)
		e.hub.cbMu.Unlock()
		if qLen > 2 {
			t.Fatalf("callback queue grew unbounded under flood: len=%d, want <= 2", qLen)
		}

		unblockGate()
		waitFor(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(gotStats) >= 2 && gotStats[len(gotStats)-1] == 100 && len(gotRevokes) == 1
		})

		mu.Lock()
		revokes := append([]bool(nil), gotRevokes...)
		lastConns := gotStats[len(gotStats)-1]
		mu.Unlock()
		if len(revokes) != 1 || revokes[0] {
			t.Fatalf("coalesced revokes = %v, want [false] (full revoke must not downgrade to phoneOnly)", revokes)
		}
		if lastConns != 100 {
			t.Fatalf("last ChannelStats conns = %d, want 100", lastConns)
		}
	})

	t.Run("hub_close_drains_worker_drops_queued_and_is_idempotent", func(t *testing.T) {
		e := newEnv(t)

		inCallback := make(chan struct{})
		releaseCallback := make(chan struct{})
		var gateOnce, releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(releaseCallback) }) }
		defer unblock()

		var revokeCount atomic.Int32
		e.hub.opts.ChannelStats = func(stats []channel.Stats) {
			gateOnce.Do(func() {
				close(inCallback)
				<-releaseCallback
			})
		}
		e.hub.opts.HostChanged = func(connected bool) {}
		e.hub.opts.RevokeChannels = func(phoneOnly bool) {
			revokeCount.Add(1)
		}

		fh := e.host(func(r request) map[string]any { return map[string]any{"result": map[string]any{}} })
		e.hub.mu.Lock()
		hs := e.hub.host
		e.hub.mu.Unlock()

		// Park the callback worker inside ChannelStats.
		sendChannelStats(t, fh.conn, channel.Stats{Name: "web", State: "ready", Conns: 1})
		select {
		case <-inCallback:
		case <-time.After(5 * time.Second):
			t.Fatal("ChannelStats did not start")
		}

		// Queue a revoke and a sync barrier behind the in-flight callback.
		e.hub.notifyRevokeChannels(hs, false)
		disconnectDone := make(chan struct{})
		go func() {
			defer close(disconnectDone)
			e.hub.notifyHostDisconnected()
		}()
		waitFor(t, func() bool {
			e.hub.cbMu.Lock()
			defer e.hub.cbMu.Unlock()
			return len(e.hub.cbQueue) == 2
		})

		// Close must unblock queued sync waiters immediately, wait for the active
		// callback to finish, drop queued RevokeChannels, and exit cleanly.
		closeDone := make(chan struct{})
		go func() {
			defer close(closeDone)
			e.hub.Close()
		}()
		select {
		case <-disconnectDone:
		case <-time.After(5 * time.Second):
			t.Fatal("Hub.Close did not unblock queued notifyHostDisconnected")
		}
		select {
		case <-closeDone:
			t.Fatal("Hub.Close returned before in-flight callback finished")
		case <-time.After(20 * time.Millisecond):
		}

		unblock()
		select {
		case <-closeDone:
		case <-time.After(5 * time.Second):
			t.Fatal("Hub.Close hung waiting for callback worker")
		}
		if got := revokeCount.Load(); got != 0 {
			t.Fatalf("queued RevokeChannels fired after Hub.Close (%d times), want 0", got)
		}
		e.hub.cbMu.Lock()
		running := e.hub.cbRunning
		qLen := len(e.hub.cbQueue)
		e.hub.cbMu.Unlock()
		if running || qLen != 0 {
			t.Fatalf("callback worker leaked after Close: running=%v qLen=%d", running, qLen)
		}
		// Second Close must be a safe no-op.
		e.hub.Close()
	})
}

func TestRevokeHostReplacementConcurrentStress(t *testing.T) {
	e := newEnv(t)
	m := newWiredChannelManager(t, e)

	var activeCallbacks atomic.Int32
	var overlap atomic.Bool
	enter := func() {
		if activeCallbacks.Add(1) > 1 {
			overlap.Store(true)
		}
	}
	leave := func() { activeCallbacks.Add(-1) }

	e.hub.opts.HostChanged = func(connected bool) {
		enter()
		defer leave()
		_ = e.hub.Connected()
		m.HostChanged(connected)
	}
	e.hub.opts.ChannelStats = func(stats []channel.Stats) {
		enter()
		defer leave()
		_ = e.hub.Connected()
		m.UpdateStats(stats)
	}
	e.hub.opts.RevokeChannels = func(phoneOnly bool) {
		enter()
		defer leave()
		_ = e.hub.Connected()
		m.Revoke(phoneOnly)
	}

	events := watchAllEvents(t, e)
	events.waitFrame(t, func(f map[string]any) bool { return f["type"] == "host" })

	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			header := http.Header{"Authorization": {"Bearer " + testToken}}
			conn, _, err := e.dial("/api/mac/host", header)
			if err != nil {
				return
			}
			var wmu sync.Mutex
			write := func(v any) {
				wmu.Lock()
				defer wmu.Unlock()
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_ = wsjson.Write(ctx, conn, v)
			}
			go func() {
				for {
					_, b, err := conn.Read(context.Background())
					if err != nil {
						return
					}
					var r request
					if json.Unmarshal(b, &r) == nil && r.Type == "" {
						write(map[string]any{"id": r.ID, "result": map[string]any{}, "effect": "L0"})
					}
				}
			}()
			write(map[string]any{"type": "status", "state": map[string]any{"enabled": idx%2 == 0}})
			write(map[string]any{"type": "channels-revoked", "scope": "phone"})
			write(map[string]any{
				"type":     "channel-stats",
				"channels": []channel.Stats{{Name: "stress", State: "ready", Conns: idx}},
			})
			time.Sleep(5 * time.Millisecond)
			_ = conn.Close(websocket.StatusNormalClosure, "")
		}(i)
	}
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 4 {
				ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				_, _ = m.Open(ctx, channel.Spec{Name: "stress", Kind: channel.ToMac, Port: 3030})
				_ = m.Close(ctx, "stress")
				cancel()
			}
		}()
	}
	wg.Wait()

	if overlap.Load() {
		t.Fatal("HostChanged, ChannelStats, and RevokeChannels overlapped on callback worker")
	}

	// Settle on a final live host and confirm channel state and /api/mac/events stay clean.
	replyOK := func(r request) map[string]any { return map[string]any{"result": map[string]any{}, "effect": "L0"} }
	finalHost := e.host(replyOK)
	openTestToMacChannel(t, e, m, "final", 3031)
	if err := wsjson.Write(context.Background(), finalHost.conn, map[string]any{
		"type":  "status",
		"state": map[string]any{"enabled": true},
	}); err != nil {
		t.Fatal(err)
	}
	sendChannelStats(t, finalHost.conn, channel.Stats{Name: "final", State: "ready", Conns: 5})
	waitFor(t, func() bool {
		list := m.List()
		for _, c := range list {
			if c.Name == "final" && c.State == "ready" && c.Conns == 5 {
				return true
			}
		}
		return false
	})
	waitFor(t, func() bool {
		frames := events.snapshot()
		for i := len(frames) - 1; i >= 0; i-- {
			if frames[i]["type"] == "status" {
				state, _ := frames[i]["state"].(map[string]any)
				enabled, _ := state["enabled"].(bool)
				return enabled
			}
		}
		return false
	})
}

func TestHostReplacementDuringRevokeAndUpdateRollbackDoesNotDeadlock(t *testing.T) {
	e := newEnv(t)
	m := newWiredChannelManager(t, e)

	revokeEntered := make(chan struct{}, 1)
	revokeDone := make(chan struct{}, 1)
	e.hub.opts.RevokeChannels = func(phoneOnly bool) {
		select {
		case revokeEntered <- struct{}{}:
		default:
		}
		m.Revoke(phoneOnly)
		select {
		case revokeDone <- struct{}{}:
		default:
		}
	}

	openEditedOnHS1 := make(chan struct{})
	releaseHS1 := make(chan struct{})
	var openOnce, releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(releaseHS1) })

	hs1 := dialAsyncHost(t, e, func(h *asyncTestHost, r request) {
		if r.Op == "channel.open" {
			if port, _ := r.Args["port"].(float64); int(port) == 3041 {
				openOnce.Do(func() { close(openEditedOnHS1) })
				<-releaseHS1
				return
			}
		}
		h.writeJSON(t, map[string]any{"id": r.ID, "result": map[string]any{}, "effect": "L0"})
	})

	openTestToMacChannel(t, e, m, "web", 3040)

	updateErr := make(chan error, 1)
	go func() {
		_, err := m.Update(context.Background(), "web", channel.Spec{Name: "web", Kind: channel.ToMac, Port: 3041})
		updateErr <- err
	}()

	select {
	case <-openEditedOnHS1:
	case <-time.After(5 * time.Second):
		t.Fatal("edited channel.open never reached hs1")
	}

	// Queue phone-only revoke on hs1; callback worker enters m.Revoke(true) and
	// blocks waiting for m.Update to release m.opMu.
	hs1.writeJSON(t, map[string]any{"type": "channels-revoked", "scope": "phone"})
	select {
	case <-revokeEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("RevokeChannels never started")
	}

	// Connect replacement host hs2 while m.Revoke(true) holds the callback worker
	// and m.Update holds m.opMu. hs2 must enter its read loop immediately so
	// m.Update's fail() close and rollback channel.open(3040) on hs2 succeed
	// without circularly waiting on notifyHostConnected -> cbQueue -> m.opMu.
	var hs2Ops []string
	var hs2Mu sync.Mutex
	hs2 := e.host(func(r request) map[string]any {
		hs2Mu.Lock()
		hs2Ops = append(hs2Ops, r.Op)
		hs2Mu.Unlock()
		return map[string]any{"result": map[string]any{}, "effect": "L0"}
	})
	defer hs2.conn.CloseNow()

	select {
	case err := <-updateErr:
		if err == nil {
			t.Fatal("expected Update across replaced hs1 to return replacement error after rolling back on hs2")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Manager.Update rollback deadlocked during host replacement while RevokeChannels waited on opMu")
	}

	select {
	case <-revokeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("RevokeChannels did not finish after Manager.Update released opMu")
	}

	e.hub.waitCallbacks()

	// Queued cbHostConnected(hs2) must NOT demote the channel that already
	// rolled back to "ready" directly on hs2 back to "restoring".
	list := m.List()
	if len(list) != 1 || list[0].Name != "web" || list[0].Port != 3040 || list[0].State != "ready" {
		t.Fatalf("rolled-back channel state after hs2 HostChanged(true) = %+v, want ready on port 3040", list)
	}
	hs2Mu.Lock()
	gotOps := append([]string(nil), hs2Ops...)
	hs2Mu.Unlock()
	if len(gotOps) < 2 {
		t.Fatalf("expected hs2 to serve fail-close and rollback-open RPCs, got %v", gotOps)
	}
}

func TestHostEpochLinearizesStaleCallbacksAndLateOpen(t *testing.T) {
	t.Run("stale_disconnect_paused_before_manager_lock_preserves_new_host_ready", func(t *testing.T) {
		e := newEnv(t)
		m := newWiredChannelManager(t, e)

		inDisconnect := make(chan struct{})
		releaseDisconnect := make(chan struct{})
		var gateOnce, relOnce sync.Once
		defer relOnce.Do(func() { close(releaseDisconnect) })

		e.hub.opts.HostChanged = func(connected bool) {
			if !connected {
				gateOnce.Do(func() {
					close(inDisconnect)
					<-releaseDisconnect
				})
			}
			m.HostChanged(connected)
		}

		replyOK := func(r request) map[string]any { return map[string]any{"result": map[string]any{}, "effect": "L0"} }
		hs1 := e.host(replyOK)
		hs1.conn.CloseNow()
		select {
		case <-inDisconnect:
		case <-time.After(5 * time.Second):
			t.Fatal("hs1 disconnect callback never entered")
		}

		// Connect hs2 and open "web" directly on hs2 BEFORE hs1's paused
		// HostChanged(false) acquires m.mu.
		hs2 := e.host(replyOK)
		defer hs2.conn.CloseNow()
		openTestToMacChannel(t, e, m, "web", 3050)

		relOnce.Do(func() { close(releaseDisconnect) })
		e.hub.waitCallbacks()

		list := m.List()
		if len(list) != 1 || list[0].State != "ready" {
			t.Fatalf("stale HostChanged(false) + queued HostChanged(true) demoted hs2-confirmed channel: %+v", list)
		}
	})

	t.Run("stale_stats_paused_before_manager_lock_ignored_for_new_host", func(t *testing.T) {
		e := newEnv(t)
		m := newWiredChannelManager(t, e)

		inStats := make(chan struct{})
		releaseStats := make(chan struct{})
		var gateOnce, relOnce sync.Once
		defer relOnce.Do(func() { close(releaseStats) })

		e.hub.opts.ChannelStats = func(stats []channel.Stats) {
			gateOnce.Do(func() {
				close(inStats)
				<-releaseStats
			})
			m.UpdateStats(stats)
		}

		replyOK := func(r request) map[string]any { return map[string]any{"result": map[string]any{}, "effect": "L0"} }
		hs1 := e.host(replyOK)
		openTestToMacChannel(t, e, m, "web", 3051)
		sendChannelStats(t, hs1.conn, channel.Stats{Name: "web", State: "error", LastError: "stale-hs1-err"})
		select {
		case <-inStats:
		case <-time.After(5 * time.Second):
			t.Fatal("hs1 ChannelStats never entered")
		}

		// Replace hs1 with hs2 and reopen/open a second channel on hs2 while hs1's
		// UpdateStats is still paused before m.mu.
		hs2 := e.host(replyOK)
		defer hs2.conn.CloseNow()
		hs1.conn.CloseNow()
		openTestToMacChannel(t, e, m, "fresh", 3052)

		relOnce.Do(func() { close(releaseStats) })
		e.hub.waitCallbacks()

		list := m.List()
		byName := map[string]channel.Info{}
		for _, c := range list {
			byName[c.Name] = c
		}
		if byName["fresh"].State != "ready" || byName["fresh"].LastError != "" {
			t.Fatalf("fresh channel opened on hs2 corrupted by stale hs1 stats: %+v", byName["fresh"])
		}
		if byName["web"].State != "restoring" || byName["web"].LastError != "" {
			t.Fatalf("pre-existing channel corrupted by stale hs1 stats: %+v", byName["web"])
		}
	})

	t.Run("open_reply_from_old_host_after_replacement_lands_in_restoring", func(t *testing.T) {
		e := newEnv(t)
		inCall := make(chan struct{})
		releaseCall := make(chan struct{})
		var gateOnce, relOnce sync.Once
		defer relOnce.Do(func() { close(releaseCall) })

		wrapped := &gatedEpochMac{
			Hub:   e.hub,
			after: func() { gateOnce.Do(func() { close(inCall); <-releaseCall }) },
		}
		m, err := channel.New(channel.Options{
			Dir:       filepath.Join(t.TempDir(), "channels"),
			Mac:       wrapped,
			Connected: e.hub.Connected,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Shutdown)
		e.hub.opts.Channels = m.List
		e.hub.opts.ChannelStats = m.UpdateStats
		e.hub.opts.HostChanged = m.HostChanged
		e.hub.opts.RevokeChannels = m.Revoke

		replyOK := func(r request) map[string]any { return map[string]any{"result": map[string]any{}, "effect": "L0"} }
		hs1 := e.host(replyOK)

		openDone := make(chan channel.Info, 1)
		go func() {
			info, err := m.Open(context.Background(), channel.Spec{Name: "web", Kind: channel.ToMac, Port: 3053})
			if err != nil {
				t.Errorf("Open failed: %v", err)
			}
			openDone <- info
		}()

		select {
		case <-inCall:
		case <-time.After(5 * time.Second):
			t.Fatal("Open never finished RequestEpoch on hs1")
		}

		// Replace hs1 with hs2 and let cbHostConnected(hs2) finish while Open is
		// still paused between RequestEpoch(hs1) and m.mu.Lock().
		hs2 := e.host(replyOK)
		defer hs2.conn.CloseNow()
		hs1.conn.CloseNow()
		e.hub.waitCallbacks()

		relOnce.Do(func() { close(releaseCall) })
		info := <-openDone
		if info.State != "restoring" {
			t.Fatalf("channel confirmed only on replaced hs1 reported State=%q, want restoring", info.State)
		}
	})

	t.Run("open_reply_from_old_host_preserves_new_host_stats_already_applied", func(t *testing.T) {
		e := newEnv(t)
		inCall := make(chan struct{})
		releaseCall := make(chan struct{})
		var gateOnce, relOnce sync.Once
		defer relOnce.Do(func() { close(releaseCall) })

		wrapped := &gatedEpochMac{
			Hub:   e.hub,
			after: func() { gateOnce.Do(func() { close(inCall); <-releaseCall }) },
		}
		m, err := channel.New(channel.Options{
			Dir:       filepath.Join(t.TempDir(), "channels"),
			Mac:       wrapped,
			Connected: e.hub.Connected,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Shutdown)
		e.hub.opts.Channels = m.List
		e.hub.opts.ChannelStats = m.UpdateStats
		e.hub.opts.HostChanged = m.HostChanged
		e.hub.opts.RevokeChannels = m.Revoke

		replyOK := func(r request) map[string]any { return map[string]any{"result": map[string]any{}, "effect": "L0"} }
		hs1 := e.host(replyOK)

		openDone := make(chan channel.Info, 1)
		go func() {
			info, err := m.Open(context.Background(), channel.Spec{Name: "web", Kind: channel.ToMac, Port: 3054})
			if err != nil {
				t.Errorf("Open failed: %v", err)
			}
			openDone <- info
		}()

		select {
		case <-inCall:
		case <-time.After(5 * time.Second):
			t.Fatal("Open never finished RequestEpoch on hs1")
		}

		// Replace hs1 with hs2 AND deliver hs2's ready stats (Conns: 4) before
		// Open resumes into m.mu. setOpenedStateLocked must preserve hs2's state.
		hs2 := e.host(replyOK)
		defer hs2.conn.CloseNow()
		hs1.conn.CloseNow()
		sendChannelStats(t, hs2.conn, channel.Stats{Name: "web", State: "ready", Conns: 4})
		e.hub.waitCallbacks()

		relOnce.Do(func() { close(releaseCall) })
		info := <-openDone
		if info.State != "ready" || info.Conns != 4 {
			t.Fatalf("late hs1 open completion regressed hs2 stats: %+v, want State=ready Conns=4", info)
		}
	})

	t.Run("same_epoch_reopen_from_error_and_mac_opening_stats_transitions", func(t *testing.T) {
		e := newEnv(t)
		m := newWiredChannelManager(t, e)
		replyOK := func(r request) map[string]any { return map[string]any{"result": map[string]any{}, "effect": "L0"} }
		hs1 := e.host(replyOK)

		openTestToMacChannel(t, e, m, "web", 3055)
		sendChannelStats(t, hs1.conn, channel.Stats{Name: "web", State: "error", LastError: "transient"})
		waitFor(t, func() bool {
			list := m.List()
			return len(list) == 1 && list[0].State == "error"
		})

		// Reopening on the same host epoch must transition back from "error" to "ready".
		info, err := m.Open(context.Background(), channel.Spec{Name: "web", Kind: channel.ToMac, Port: 3055})
		if err != nil || info.State != "ready" {
			t.Fatalf("same-epoch reopen from error = (%+v, %v), want State=ready", info, err)
		}

		// Mac-reported State="opening" on an already-open channel must still transition
		// to "disconnected" on disconnect and "restoring" on reconnect.
		sendChannelStats(t, hs1.conn, channel.Stats{Name: "web", State: "opening"})
		waitFor(t, func() bool {
			list := m.List()
			return len(list) == 1 && list[0].State == "opening"
		})
		hs1.conn.CloseNow()
		waitFor(t, func() bool {
			list := m.List()
			return !e.hub.Connected() && len(list) == 1 && list[0].State == "disconnected"
		})
		hs2 := e.host(replyOK)
		defer hs2.conn.CloseNow()
		waitFor(t, func() bool {
			list := m.List()
			return len(list) == 1 && list[0].State == "restoring"
		})
	})
}

type gatedEpochMac struct {
	*Hub
	after func()
}

func (g *gatedEpochMac) RequestEpoch(ctx context.Context, op string, args any) (json.RawMessage, uint64, error) {
	res, ep, err := g.Hub.RequestEpoch(ctx, op, args)
	if err == nil && op == "channel.open" && g.after != nil {
		g.after()
	}
	return res, ep, err
}


