package gateway

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/statefile"
	"loom/internal/statefile/statefiletest"
)

// awaitDisconnects polls until the log has n entries.
func awaitDisconnects(t *testing.T, g *Gateway, n int) []Disconnect {
	t.Helper()
	end := time.Now().Add(3 * time.Second)
	for {
		list := g.Disconnects().Disconnects
		if len(list) == n || time.Now().After(end) {
			if len(list) != n {
				t.Fatalf("disconnects: %+v, want %d", list, n)
			}
			return list
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// UD-08 over a real control stream: an old Mac app's hello (no
// lastDisconnect) and a malformed record add nothing and keep the hello
// working; a new one's record gets the reason the gateway closed the old
// stream with, a time on this machine's clock, and survives a restart.
func TestMacHelloReportsTheLastDisconnect(t *testing.T) {
	e := newEnv(t, nil)
	c := e.pair()
	hello := func(line []byte) *opened {
		ctl := c.mustOpen(map[string]any{"op": "control"})
		readMsg(t, ctl) // the gateway's hello
		ctl.Write(append(line, '\n'))
		sendMsg(ctl, map[string]any{"type": "ping", "t": 1})
		for msg := readMsg(t, ctl); msg["type"] != "pong"; msg = readMsg(t, ctl) {
		}
		return ctl
	}
	macHello := func(record any) []byte {
		m := map[string]any{"type": "hello", "version": "mac-2.0", "capabilities": []string{}}
		if record != nil {
			m["lastDisconnect"] = record
		}
		b, _ := json.Marshal(m)
		return b
	}
	old := hello(macHello(nil))
	for _, bad := range []any{
		map[string]any{"at": 1, "offlineMs": -5, "reason": "sleep"},
		map[string]any{"at": 0, "offlineMs": 5, "reason": "sleep"},
		"not an object",
	} {
		ctl := hello(macHello(bad))
		if info, ok := e.g.Connected(); !ok || info.Version != "mac-2.0" {
			t.Fatalf("hello with %v not taken: %+v %v", bad, info, ok)
		}
		ctl.conn.Close()
	}
	old.conn.Close()
	for end := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, ok := e.g.Connected(); !ok {
			break
		}
		if time.Now().After(end) {
			t.Fatal("controls did not end")
		}
	}
	if list := e.g.Disconnects().Disconnects; len(list) != 0 {
		t.Fatalf("hello without a valid record logged %+v", list)
	}

	// The Mac's own bytes (DisconnectTrackerTests checks clientHello against
	// them). The last close the gateway saw was client_close.
	fixture, err := os.ReadFile("../../mac/Tests/LoomKitTests/Fixtures/hello-last-disconnect.json")
	if err != nil {
		t.Fatal(err)
	}
	hello(bytes.TrimSpace(fixture))
	got := awaitDisconnects(t, e.g, 1)[0]
	now := e.clock.Now()
	want := Disconnect{Device: c.device, Name: "Test Mac", At: now.Add(-1803 * time.Second).UTC(), Back: now.UTC(), OfflineMs: 1803000,
		SleptMs: 1770000, Reason: "sleep", Cause: "heartbeat_timeout", Detail: "心跳超时：35 秒没有收到远程的消息", Server: "client_close", MacAt: 1762400000000}
	if got != want {
		t.Fatalf("entry\n got %+v\nwant %+v", got, want)
	}

	g2, err := New(Options{Dir: e.dir, API: "127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	if list := g2.Disconnects().Disconnects; len(list) != 1 || list[0] != want {
		t.Fatalf("after restart: %+v", list)
	}
	mux := http.NewServeMux()
	var current *Gateway
	RegisterHTTP(mux, func() *Gateway { return current })
	get := func() map[string]any {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/gateway/disconnects", nil))
		var v map[string]any
		json.Unmarshal(rec.Body.Bytes(), &v)
		return v
	}
	if v := get(); v["enabled"] != false || v["disconnects"] != nil {
		t.Fatalf("local mode: %v", v)
	}
	current = g2
	if v := get(); v["enabled"] != true || len(v["disconnects"].([]any)) != 1 {
		t.Fatalf("with gateway: %v", v)
	}
}

// What the Mac sends is untrusted: names outside the token shape become
// "other", the detail one clipped line, sleep no longer than the outage.
func TestDisconnectRecordIsCleaned(t *testing.T) {
	d := loadDisconnects(t.TempDir(), t.Logf)
	d.add(Device{ID: "d1"}, &macDisconnect{At: 1, OfflineMs: 1000, SleptMs: 5000, Reason: "Sleep!", Cause: "",
		Detail: "a\nb\x1b[31m" + strings.Repeat("长", 300)}, time.Now(), 0)
	e := d.newestFirst()[0]
	if e.Reason != "other" || e.Cause != "" || e.SleptMs != 1000 || !strings.HasPrefix(e.Detail, "a b [31m长") || len([]rune(e.Detail)) != 201 {
		t.Fatalf("cleaned %+v", e)
	}
}

func TestDisconnectDurationLimit(t *testing.T) {
	d := loadDisconnects(t.TempDir(), t.Logf)
	now := time.Now()
	for _, ms := range []int64{maxOffline.Milliseconds(), maxOffline.Milliseconds() + 1, math.MaxInt64} {
		d.add(Device{ID: "d1"}, &macDisconnect{At: 1, OfflineMs: ms}, now, 0)
	}
	if got := d.newestFirst(); len(got) != 1 || got[0].OfflineMs != maxOffline.Milliseconds() {
		t.Fatalf("invalid duration replaced the last disconnect: %+v", got)
	}
}

func TestDisconnectLogKeepsTwentyAndUpdatesARepeatedDrop(t *testing.T) {
	d := loadDisconnects(t.TempDir(), t.Logf)
	dev := Device{ID: "d1", Name: "Mac"}
	now := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	for i := 1; i <= MaxDisconnects+1; i++ {
		d.add(dev, &macDisconnect{At: int64(i), OfflineMs: 1000, Reason: "network"}, now.Add(time.Duration(i)*time.Minute), 0)
	}
	list := d.newestFirst()
	if len(list) != MaxDisconnects || list[0].MacAt != MaxDisconnects+1 || list[MaxDisconnects-1].MacAt != 2 {
		t.Fatalf("kept %d, newest %d, oldest %d", len(list), list[0].MacAt, list[len(list)-1].MacAt)
	}
	// The Mac resends a record whose hello was not answered: same drop, longer.
	d.add(dev, &macDisconnect{At: 5, OfflineMs: 90000, Reason: "network"}, now.Add(time.Hour), 0)
	list = d.newestFirst()
	n := 0
	for _, e := range list {
		if e.MacAt == 5 {
			n++
		}
	}
	if n != 1 || list[0].MacAt != 5 || list[0].OfflineMs != 90000 || list[MaxDisconnects-1].MacAt != 2 {
		t.Fatalf("repeat: %d copies, newest %+v, oldest %d", n, list[0], list[MaxDisconnects-1].MacAt)
	}
}

// The Mac noticed first (a probe after a network switch) and reported the
// drop while the gateway still held the old, half-open stream: its later
// timeout fills that entry and is not handed to the next drop.
func TestGatewayCloseAfterTheReportFillsTheEntry(t *testing.T) {
	d := loadDisconnects(t.TempDir(), t.Logf)
	dev := Device{ID: "d1"}
	t0 := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	d.add(dev, &macDisconnect{At: 1, OfflineMs: 4000, Reason: "network", Cause: "probe_timeout"}, t0.Add(64*time.Second), 45*time.Second)
	d.closed("d1", "heartbeat_timeout", t0, time.Time{}, t0.Add(105*time.Second)) // up since t0, dropped at t0+60s
	d.add(dev, &macDisconnect{At: 2, OfflineMs: 2000, Reason: "server_closed"}, t0.Add(time.Hour), 45*time.Second)
	// A close long before the next drop is not its cause.
	d.closed("d1", "client_close", t0.Add(2*time.Hour), time.Time{}, t0.Add(2*time.Hour+time.Second))
	d.add(dev, &macDisconnect{At: 3, OfflineMs: 2000, Reason: "network"}, t0.Add(5*time.Hour), 45*time.Second)
	list := d.newestFirst()
	if list[2].Server != "heartbeat_timeout" || list[1].Server != "" || list[0].Server != "" {
		t.Fatalf("server reasons, newest first: %q %q %q", list[0].Server, list[1].Server, list[2].Server)
	}
}

// A failed write (directory not writable) keeps the entry, leaves no temp
// file, and the next change writes everything.
func TestDisconnectLogRetriesAFailedWrite(t *testing.T) {
	dir := t.TempDir()
	var logs strings.Builder
	d := loadDisconnects(dir, func(f string, a ...any) { logs.WriteString(f) })
	dev := Device{ID: "d1"}
	now := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	d.add(dev, &macDisconnect{At: 1, OfflineMs: 1000, Reason: "sleep"}, now, 0)
	os.Chmod(dir, 0700)
	if !strings.Contains(logs.String(), "saving the disconnect log") {
		t.Fatalf("failure not logged: %q", logs.String())
	}
	if names, _ := filepath.Glob(filepath.Join(dir, "*")); len(names) != 0 {
		t.Fatalf("left behind %v", names)
	}
	d.add(dev, &macDisconnect{At: 2, OfflineMs: 1000, Reason: "network"}, now.Add(time.Minute), 0)
	if list := loadDisconnects(dir, t.Logf).newestFirst(); len(list) != 2 || list[1].MacAt != 1 {
		t.Fatalf("on disk after retry: %+v", list)
	}
}

// BG380-01 (D68): a disconnect log that cannot be read is said so by GET
// /api/gateway/disconnects and in /api/health's warnings, and its bytes are
// never overwritten: bytes that are not the log are set aside and new drops
// start a new file; a file that cannot be read or set aside stays as it is
// and new drops are kept in memory only.
func TestUnreadableDisconnectLogIsShownAndKept(t *testing.T) {
	entry := `{"version":1,"entries":[{"device":"d1","macAt":1,"reason":"sleep","detail":"心跳超时"}]}`
	for _, c := range []struct {
		name     string
		setup    func(t *testing.T, path string) []byte // writes the file, returns the bytes to keep
		notSaved bool
	}{
		// Cut inside the 3 bytes of 时: a write lost halfway.
		{"truncated", func(t *testing.T, p string) []byte {
			b := []byte(entry[:strings.Index(entry, "时")+1])
			os.WriteFile(p, b, 0600)
			return b
		}, false},
		{"wrong shape", func(t *testing.T, p string) []byte {
			b := []byte(`{"version":1,"entries":"d1"}`)
			os.WriteFile(p, b, 0600)
			return b
		}, false},
		// No version field: older than this build reads, so it is left as is.
		{"too old", func(t *testing.T, p string) []byte {
			b := []byte(`{"entries":[]}`)
			os.WriteFile(p, b, 0600)
			return b
		}, true},
		{"no permission", func(t *testing.T, p string) []byte {
			os.WriteFile(p, []byte(entry), 0600)
			os.Chmod(p, 0)
			t.Cleanup(func() { os.Chmod(p, 0600) })
			return []byte(entry)
		}, true},
		// A link is never moved aside: its target stays the user's.
		{"symlink to garbage", func(t *testing.T, p string) []byte {
			target := filepath.Join(t.TempDir(), "elsewhere.json")
			os.WriteFile(target, []byte("garbage"), 0600)
			os.Symlink(target, p)
			return []byte("garbage")
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "gw*?[")
			os.Mkdir(dir, 0700)
			path := filepath.Join(dir, "disconnects.json")
			keep := c.setup(t, path)
			g, err := New(Options{Dir: dir, API: "127.0.0.1:1"})
			if err != nil {
				t.Fatal(err)
			}
			g.drops.add(Device{ID: "d2"}, &macDisconnect{At: 2, OfflineMs: 1000, Reason: "network"}, time.Now(), 0)

			mux := http.NewServeMux()
			RegisterHTTP(mux, func() *Gateway { return g })
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/gateway/disconnects", nil))
			var v struct {
				Disconnects []Disconnect
				Unreadable  string
				NotSaved    bool
			}
			json.Unmarshal(rec.Body.Bytes(), &v)
			if !strings.Contains(v.Unreadable, "Mac 断线记录") || v.NotSaved != c.notSaved || len(v.Disconnects) != 1 {
				t.Fatalf("response %s", rec.Body.Bytes())
			}
			found := false
			for _, w := range statefile.Warnings() {
				found = found || w.Component == disconnectsKind.Name && w.Message == v.Unreadable
			}
			if !found {
				t.Fatalf("not in /api/health warnings: %q", v.Unreadable)
			}

			os.Chmod(path, 0600)
			kept := path
			if !c.notSaved {
				aside := statefiletest.Siblings(t, path, ".invalid-")
				if len(aside) != 1 {
					t.Fatalf("set aside %v", aside)
				}
				kept = aside[0]
				if list := loadDisconnects(dir, t.Logf).newestFirst(); len(list) != 1 || list[0].Device != "d2" {
					t.Fatalf("new file: %+v", list)
				}
			}
			if b, _ := os.ReadFile(kept); !bytes.Equal(b, keep) {
				t.Fatalf("%s overwritten: %q", kept, b)
			}
		})
	}
}

// Same device reconnecting twice quickly leaves two control streams closing
// late: each close belongs to the drop during its own stream's life, not to
// the newer drop just because that one is also unclaimed.
func TestClosedPairsEachStreamWithItsOwnDrop(t *testing.T) {
	d := loadDisconnects(t.TempDir(), t.Logf)
	dev := Device{ID: "d1"}
	t0 := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	d.add(dev, &macDisconnect{At: 1, OfflineMs: 2000, Reason: "network"}, t0.Add(12*time.Second), 45*time.Second) // At t0+10s
	d.add(dev, &macDisconnect{At: 2, OfflineMs: 2000, Reason: "sleep"}, t0.Add(22*time.Second), 45*time.Second)   // At t0+20s
	// Stream A was up since t0 and replaced at t0+12s; stream B since t0+12s, replaced at t0+22s.
	d.closed("d1", "heartbeat_timeout", t0, t0.Add(12*time.Second), t0.Add(55*time.Second))
	d.closed("d1", "read_error", t0.Add(12*time.Second), t0.Add(22*time.Second), t0.Add(65*time.Second))
	list := d.newestFirst()
	if list[0].MacAt != 2 || list[0].Server != "read_error" || list[1].MacAt != 1 || list[1].Server != "heartbeat_timeout" {
		t.Fatalf("paired by stream life: %+v", list)
	}
}

// A late close of an old stream retired before a drop is nobody's cause: it
// must not overwrite the reason of a repeated record nor attach to the next
// drop.
func TestStaleCloseDoesNotPairWithALaterDropOrOverwriteARepeat(t *testing.T) {
	d := loadDisconnects(t.TempDir(), t.Logf)
	dev := Device{ID: "d1"}
	t0 := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	d.add(dev, &macDisconnect{At: 1, OfflineMs: 2000, Reason: "network"}, t0.Add(12*time.Second), 45*time.Second)
	d.closed("d1", "heartbeat_timeout", t0, t0.Add(12*time.Second), t0.Add(55*time.Second))
	// Another old stream, retired before the drop, closes later.
	d.closed("d1", "read_error", t0.Add(-time.Minute), t0.Add(5*time.Second), t0.Add(56*time.Second))
	// The Mac repeats the same drop with a longer offline time.
	d.add(dev, &macDisconnect{At: 1, OfflineMs: 3000, Reason: "network"}, t0.Add(70*time.Second), 45*time.Second)
	// A new drop soon after must not inherit the stale close.
	d.add(dev, &macDisconnect{At: 2, OfflineMs: 2000, Reason: "sleep"}, t0.Add(80*time.Second), 45*time.Second)
	list := d.newestFirst()
	if len(list) != 2 || list[0].MacAt != 2 || list[0].Server != "" ||
		list[1].MacAt != 1 || list[1].Server != "heartbeat_timeout" || list[1].OfflineMs != 3000 {
		t.Fatalf("stale close paired: %+v", list)
	}
}

// A close the gateway saw before the report only claims a drop that did
// not happen after that stream was replaced.
func TestEndedCloseOnlyPairsBeforeRetirement(t *testing.T) {
	d := loadDisconnects(t.TempDir(), t.Logf)
	dev := Device{ID: "d1"}
	t0 := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	d.closed("d1", "heartbeat_timeout", t0, t0.Add(5*time.Second), t0.Add(time.Minute))
	// Drop at t0+30s, after the stream was retired at t0+5s.
	d.add(dev, &macDisconnect{At: 1, OfflineMs: 2000, Reason: "network"}, t0.Add(32*time.Second), 45*time.Second)
	if got := d.newestFirst()[0].Server; got != "" {
		t.Fatalf("close paired after retirement: %q", got)
	}
	// A drop during the stream's life before it was retired pairs.
	d2 := loadDisconnects(t.TempDir(), t.Logf)
	d2.closed("d1", "heartbeat_timeout", t0, t0.Add(5*time.Second), t0.Add(time.Minute))
	d2.add(dev, &macDisconnect{At: 1, OfflineMs: 2000, Reason: "network"}, t0.Add(4*time.Second), 45*time.Second)
	if got := d2.newestFirst()[0].Server; got != "heartbeat_timeout" {
		t.Fatalf("close not paired before retirement: %q", got)
	}
}

func TestLateControlClosePreservesNewerPendingCause(t *testing.T) {
	d := loadDisconnects(t.TempDir(), t.Logf)
	dev := Device{ID: "d"}
	t0 := time.Unix(500, 0)
	d.closed(dev.ID, "read_error", t0.Add(10*time.Second), time.Time{}, t0.Add(20*time.Second))
	d.closed(dev.ID, "heartbeat_timeout", t0, t0.Add(10*time.Second), t0.Add(21*time.Second))
	d.add(dev, &macDisconnect{At: 1, OfflineMs: 2000}, t0.Add(22*time.Second), 45*time.Second)
	if got := d.newestFirst()[0].Server; got != "read_error" {
		t.Fatalf("latest cause = %q", got)
	}
}
