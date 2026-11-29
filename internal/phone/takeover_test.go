package phone

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/channel"
	"loom/internal/control"
)

// fakeClock is the takeover clock; the tests move it instead of waiting.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func takeoverService(t *testing.T) (*Service, *fakeADB, *fakeClock, *httptest.Server) {
	t.Helper()
	adb := newFakeADB(t)
	s := newPhoneService(t, adb)
	clock := &fakeClock{t: time.Date(2026, 11, 5, 23, 0, 0, 0, time.UTC)}
	s.now = clock.now
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return s, adb, clock, srv
}

func postJSON(t *testing.T, url, body string) (int, map[string]any) {
	t.Helper()
	res, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func agentTap(s *Service, serial string) error {
	x, y := 10, 20
	_, err := s.agentDo(context.Background(), Request{Op: "tap", Serial: serial, X: &x, Y: &y})
	return err
}

func TestTakeoverPausesAgentInputButNotReads(t *testing.T) {
	s, adb, _, srv := takeoverService(t)
	if err := agentTap(s, ""); err != nil {
		t.Fatalf("no takeover yet: %v", err)
	}
	// The user's first input on the picture takes the phone over.
	if code, _ := postJSON(t, srv.URL+"/api/phone/action", `{"op":"tap","x":1,"y":2}`); code != http.StatusOK {
		t.Fatalf("pane tap %d", code)
	}
	before := adb.requestCount("shell,v2,raw:input")
	for _, p := range []Request{
		{Op: "tap", X: ptr(1), Y: ptr(1)},
		{Op: "swipe", X1: ptr(1), Y1: ptr(1), X2: ptr(2), Y2: ptr(2)},
		{Op: "text", Text: "hi"},
		{Op: "key", Key: "HOME"},
		{Op: "shell", Command: "id"},
	} {
		_, err := s.agentDo(context.Background(), p)
		if err == nil || !strings.Contains(err.Error(), "用户正在手动操作这台手机") {
			t.Fatalf("%s while taken over: %v", p.Op, err)
		}
		if control.ExitCode(err) != control.CodeFailed {
			t.Fatalf("%s exit code %d", p.Op, control.ExitCode(err))
		}
	}
	if n := adb.requestCount("shell,v2,raw:input"); n != before {
		t.Fatalf("a refused Agent input reached the phone: %d → %d", before, n)
	}
	// Reads keep answering, so the Agent can see what the user did.
	if _, err := s.agentDo(context.Background(), Request{Op: "devices"}); err != nil {
		t.Fatalf("devices while taken over: %v", err)
	}
	// 「交还」 gives it back at once.
	if code, out := postJSON(t, srv.URL+"/api/phone/takeover", `{"serial":"","action":"release"}`); code != http.StatusOK || out["active"] != false {
		t.Fatalf("release %d %v", code, out)
	}
	if err := agentTap(s, ""); err != nil {
		t.Fatalf("after release: %v", err)
	}
}

func ptr(v int) *int { return &v }

func TestTakeoverRefusalReportsProgressAndDevicesAndNotifiesOnce(t *testing.T) {
	s, _, clock, srv := takeoverService(t)
	devices := func() TakeoverStatus {
		v, err := s.agentDo(context.Background(), Request{Op: "devices"})
		if err != nil {
			t.Fatal(err)
		}
		list := v.(map[string]any)["devices"].([]androidDeviceView)
		if len(list) != 1 {
			t.Fatalf("devices: %+v", list)
		}
		return list[0].Takeover
	}
	if got := devices(); got != (TakeoverStatus{}) {
		t.Fatalf("free device takeover: %+v", got)
	}
	postJSON(t, srv.URL+"/api/phone/takeover", `{"serial":"R58M123","action":"take"}`)
	clock.add(42*time.Second + 200*time.Millisecond)
	wakes := 0
	s.OnWaitingChange = func() { wakes++ }
	caller := control.Caller{Run: "run-1"}
	refusal := func() takeoverRefusal {
		err := s.agentMayUse("R58M123", caller)
		if err == nil {
			t.Fatal("taken phone accepted an Agent input")
		}
		var ce *control.Error
		if !errors.As(err, &ce) || len(ce.Details) == 0 {
			t.Fatalf("structured refusal: %+v", err)
		}
		var out takeoverRefusal
		if err := json.Unmarshal(ce.Details, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	first := refusal()
	if !first.Active || first.Source != takeoverSourceButton || first.IdleSec != 42 || first.HandbackInSec != 258 || first.Handback != takeoverHandback {
		t.Fatalf("first refusal: %+v", first)
	}
	message := s.agentMayUse("R58M123", caller).Error()
	for _, want := range []string{"手机窗格「接管」按钮", "42 秒", "258 秒", "不要让用户重启或重新连接", "手机窗格点「交还」"} {
		if !strings.Contains(message, want) {
			t.Errorf("refusal text missing %q: %s", want, message)
		}
	}
	if wakes != 1 {
		t.Fatalf("repeated refusals woke attention %d times", wakes)
	}
	waits := s.AgentWaits("run-1")
	if len(waits) != 1 || waits[0].ID == "" || !strings.Contains(waits[0].Message, "258 秒") {
		t.Fatalf("attention waits: %+v", waits)
	}
	firstID := waits[0].ID
	if got := devices(); !got.Active || got.IdleSec != 42 || got.HandbackInSec != 258 {
		t.Fatalf("active device takeover: %+v", got)
	}

	clock.add(61 * time.Second)
	second := refusal()
	if second.IdleSec != 103 || second.HandbackInSec != 197 {
		t.Fatalf("advanced refusal: %+v", second)
	}
	waits = s.AgentWaits("run-1")
	if len(waits) != 1 || waits[0].ID != firstID || !strings.Contains(waits[0].Message, "197 秒") {
		t.Fatalf("advanced attention wait: %+v", waits)
	}
	if wakes != 1 {
		t.Fatalf("countdown progress repeated the notification: %d", wakes)
	}
	if got := devices(); got.IdleSec != 103 || got.HandbackInSec != 197 {
		t.Fatalf("advanced device takeover: %+v", got)
	}

	postJSON(t, srv.URL+"/api/phone/takeover", `{"serial":"R58M123","action":"release"}`)
	if err := agentTap(s, "R58M123"); err != nil {
		t.Fatalf("input immediately after hand-back: %v", err)
	}
	if len(s.AgentWaits("run-1")) != 0 || wakes != 2 {
		t.Fatalf("hand-back did not clear the wait once: waits=%+v wakes=%d", s.AgentWaits("run-1"), wakes)
	}
}

func TestTakeoverRefusalNamesPaneInputSource(t *testing.T) {
	s, _, _, srv := takeoverService(t)
	postJSON(t, srv.URL+"/api/phone/action", `{"op":"key","key":"BACK"}`)
	err := s.agentMayUse("R58M123", control.Caller{})
	var ce *control.Error
	if !errors.As(err, &ce) {
		t.Fatalf("pane input refusal: %v", err)
	}
	var details takeoverRefusal
	if err := json.Unmarshal(ce.Details, &details); err != nil {
		t.Fatal(err)
	}
	if details.Source != takeoverSourceInput || !strings.Contains(err.Error(), "手机窗格输入") {
		t.Fatalf("pane input source: %+v, %v", details, err)
	}
}

func TestTakeoverIsPerDevice(t *testing.T) {
	s, _, _, srv := takeoverService(t)
	postJSON(t, srv.URL+"/api/phone/takeover", `{"serial":"R58M123","action":"take"}`)
	if err := s.agentMayUse("OTHER1", control.Caller{}); err != nil {
		t.Fatalf("another phone is not taken over: %v", err)
	}
	if err := s.agentMayUse("R58M123", control.Caller{}); err == nil {
		t.Fatal("the taken phone was not refused")
	}
	if err := s.agentMayUse("", control.Caller{}); err == nil {
		t.Fatal("a serial-less call means the default phone, which may be the taken one")
	}
	if code, _ := postJSON(t, srv.URL+"/api/phone/takeover", `{"serial":"bad serial;","action":"take"}`); code != http.StatusBadRequest {
		t.Fatalf("bad serial %d", code)
	}
	if code, _ := postJSON(t, srv.URL+"/api/phone/takeover", `{"action":"steal"}`); code != http.StatusBadRequest {
		t.Fatalf("bad action %d", code)
	}
	// An invalid pane input takes nothing.
	postJSON(t, srv.URL+"/api/phone/action", `{"op":"tap","serial":"OTHER1"}`)
	if err := s.agentMayUse("OTHER1", control.Caller{}); err != nil {
		t.Fatalf("an invalid tap took the phone over: %v", err)
	}
}

func TestTakeoverPublishesAggregateControlTransitions(t *testing.T) {
	s, _, clock, srv := takeoverService(t)
	var changes []bool
	s.Control = func(_ string, active bool) { changes = append(changes, active) }
	postJSON(t, srv.URL+"/api/phone/takeover", `{"serial":"R58M123","action":"take"}`)
	postJSON(t, srv.URL+"/api/phone/takeover", `{"serial":"R58M123","action":"take"}`)
	postJSON(t, srv.URL+"/api/phone/takeover", `{"serial":"OTHER1","action":"take"}`)
	postJSON(t, srv.URL+"/api/phone/takeover", `{"serial":"R58M123","action":"release"}`)
	if len(changes) != 1 || !changes[0] {
		t.Fatalf("only the first controlled phone starts the aggregate hold: %v", changes)
	}
	postJSON(t, srv.URL+"/api/phone/takeover", `{"serial":"OTHER1","action":"release"}`)
	if len(changes) != 2 || changes[1] {
		t.Fatalf("the last release ends the aggregate hold: %v", changes)
	}
	// User input takes the phone over too, and the five-minute hand-back is a
	// real release rather than a cached true state.
	postJSON(t, srv.URL+"/api/phone/action", `{"op":"key","key":"BACK"}`)
	clock.add(5 * time.Minute)
	if err := agentTap(s, ""); err != nil {
		t.Fatalf("agent hand-back: %v", err)
	}
	want := []bool{true, false, true, false}
	if len(changes) != len(want) {
		t.Fatalf("control changes %v, want %v", changes, want)
	}
	for i := range want {
		if changes[i] != want[i] {
			t.Fatalf("control changes %v, want %v", changes, want)
		}
	}
}

func TestTakeoverHardLimitReleasesWithoutAnyClientOrAgentEvent(t *testing.T) {
	s, _, clock, _ := takeoverService(t)
	var waits []time.Duration
	var fire func()
	s.afterHard = func(d time.Duration, f func()) *time.Timer {
		waits, fire = append(waits, d), f
		return time.NewTimer(time.Hour)
	}
	var changes []bool
	s.Control = func(_ string, active bool) { changes = append(changes, active) }
	s.userInput("")
	clock.add(29 * time.Minute)
	fire()
	if !taken(s, "") {
		t.Fatal("released before the 30-minute hard limit")
	}
	// Real input refreshes the hard deadline even without away/back.
	s.userInput("")
	clock.add(29 * time.Minute)
	fire()
	if !taken(s, "") {
		t.Fatal("input did not refresh the hard limit")
	}
	clock.add(time.Minute)
	fire()
	if taken(s, "") {
		t.Fatal("no away, device or Agent event: the hard limit did not release")
	}
	fire() // a stale/repeated callback is harmless
	if len(waits) != 2 || waits[0] != takeoverHardIdle || waits[1] != takeoverHardIdle {
		t.Fatalf("hard timer waits %v", waits)
	}
	if len(changes) != 2 || !changes[0] || changes[1] {
		t.Fatalf("control transitions %v", changes)
	}
}

func TestDisablePhoneChannelReleasesTakeoverImmediately(t *testing.T) {
	s, _, _, srv := takeoverService(t)
	var changes []bool
	s.Control = func(_ string, active bool) { changes = append(changes, active) }
	postJSON(t, srv.URL+"/api/phone/takeover", `{"action":"take"}`)
	if code, out := postJSON(t, srv.URL+"/api/phone/disable", `{}`); code != http.StatusOK || out["ok"] != true {
		t.Fatalf("disable %d %v", code, out)
	}
	if taken(s, "") {
		t.Fatal("closing the phone channel kept the takeover")
	}
	if len(changes) != 2 || !changes[0] || changes[1] {
		t.Fatalf("control transitions %v", changes)
	}
}

func TestTakeoverControlTracksPageOwnersIndependently(t *testing.T) {
	s, _, _, srv := takeoverService(t)
	type change struct {
		owner  string
		active bool
	}
	var changes []change
	s.Control = func(owner string, active bool) { changes = append(changes, change{owner, active}) }
	s.userInputOwner("R58M123", "page-a")
	s.userInputOwner("OTHER1", "page-b")
	postJSON(t, srv.URL+"/api/phone/takeover", `{"serial":"R58M123","action":"release"}`)
	if len(changes) != 3 || changes[0] != (change{"page-a", true}) || changes[1] != (change{"page-b", true}) || changes[2] != (change{"page-a", false}) {
		t.Fatalf("independent owner transitions %v", changes)
	}
	if !taken(s, "OTHER1") {
		t.Fatal("A's release dropped B's phone")
	}
	postJSON(t, srv.URL+"/api/phone/takeover", `{"serial":"OTHER1","action":"release"}`)
	if len(changes) != 4 || changes[3] != (change{"page-b", false}) {
		t.Fatalf("B did not release independently: %v", changes)
	}
}

// UD-04 rule, part 2: the Agent asks while the user has not touched the phone
// for 5 minutes, even with the pane focused: the Agent gets it back.
func TestTakeoverGoesBackToAnAgentAfterFiveIdleMinutes(t *testing.T) {
	s, _, clock, srv := takeoverService(t)
	postJSON(t, srv.URL+"/api/phone/takeover", `{"action":"take"}`)
	clock.add(4*time.Minute + 59*time.Second)
	if err := agentTap(s, ""); err == nil {
		t.Fatal("handed back before 5 idle minutes")
	}
	if _, out := postJSON(t, srv.URL+"/api/phone/takeover", `{"action":"back"}`); out["agentWaiting"] != true {
		t.Fatalf("the refused Agent is not shown as waiting: %v", out)
	}
	// Input restarts the 5 minutes.
	postJSON(t, srv.URL+"/api/phone/action", `{"op":"key","key":"BACK"}`)
	clock.add(4 * time.Minute)
	if err := agentTap(s, ""); err == nil {
		t.Fatal("handed back 4 minutes after the user's last input")
	}
	clock.add(time.Minute)
	if err := agentTap(s, ""); err != nil {
		t.Fatalf("5 idle minutes: %v", err)
	}
	s.takeMu.Lock()
	n := len(s.takes)
	s.takeMu.Unlock()
	if n != 0 {
		t.Fatal("the takeover was not dropped with the hand-back")
	}
}

// UD-04 rule, part 1: the user left the pane and did not touch the phone for
// 5 minutes: it goes back without the Agent asking.
func TestTakeoverGoesBackFiveMinutesAfterTheUserLeft(t *testing.T) {
	s, _, clock, _ := takeoverService(t)
	s.userInput("")
	clock.add(3 * time.Minute)
	s.away("", true)
	clock.add(4 * time.Minute) // 7 min since input, 4 since leaving
	s.expireTakeover("")
	if !taken(s, "") {
		t.Fatal("handed back 4 minutes after leaving")
	}
	clock.add(time.Minute)
	s.expireTakeover("")
	if taken(s, "") {
		t.Fatal("not handed back 5 minutes after leaving")
	}
	// Coming back cancels the countdown.
	s.userInput("")
	s.away("", true)
	clock.add(2 * time.Minute)
	s.away("", false)
	clock.add(10 * time.Minute)
	s.expireTakeover("")
	if !taken(s, "") {
		t.Fatal("a focused pane's takeover was handed back by the away timer")
	}
}

func taken(s *Service, serial string) bool {
	s.takeMu.Lock()
	defer s.takeMu.Unlock()
	return s.takes[serial] != nil
}

// The away timer is armed for the rest of the 5 minutes since the later of
// the last input and leaving, and its firing hands the phone back.
func TestTakeoverAwayTimerFires(t *testing.T) {
	s, _, clock, _ := takeoverService(t)
	var waits []time.Duration
	var fire func()
	s.after = func(d time.Duration, f func()) *time.Timer {
		waits, fire = append(waits, d), f
		return time.NewTimer(time.Hour)
	}
	s.userInput("")
	clock.add(2 * time.Minute)
	s.away("", true)
	clock.add(time.Minute)
	s.away("", true) // a second report does not restart the count
	if len(waits) != 2 || waits[0] != 5*time.Minute || waits[1] != 4*time.Minute {
		t.Fatalf("timer waits %v", waits)
	}
	clock.add(4 * time.Minute)
	fire()
	if taken(s, "") {
		t.Fatal("the away timer did not hand the phone back")
	}
}

// FT157-02: a takeover is kept in the state directory (D68), so a serve
// restart does not hand the phone back to an Agent; a restored one counts as
// left (no pane has the focus yet) and goes back 5 minutes later. A failed
// write keeps the takeover in effect and the next write repairs the file.
func TestTakeoverSurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	clock := &fakeClock{t: time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)}
	var waits []time.Duration
	serve := func() *Service {
		s := &Service{StateDir: dir, now: clock.now}
		s.after = func(d time.Duration, f func()) *time.Timer { waits = append(waits, d); return time.NewTimer(time.Hour) }
		return s
	}
	release := func(s *Service, serial string) {
		s.takeMu.Lock()
		s.loadTakesLocked()
		s.releaseLocked(serial)
		s.takeMu.Unlock()
	}
	serve().userInput("R1")
	b := serve()
	if err := b.agentMayUse("R1", control.Caller{}); err == nil || !strings.Contains(err.Error(), "用户正在手动操作这台手机") {
		t.Fatalf("after a restart: %v", err)
	}
	if err := b.agentMayUse("R2", control.Caller{}); err != nil {
		t.Fatalf("another phone: %v", err)
	}
	if len(waits) != 1 || waits[0] != takeoverIdle {
		t.Fatalf("a restored takeover is not armed to go back: %v", waits)
	}
	release(b, "R1")
	if err := serve().agentMayUse("R1", control.Caller{}); err != nil {
		t.Fatalf("released before the restart: %v", err)
	}

	// The write fails: the takeover still holds in this serve; the release
	// writes the file again and leaves nothing behind.
	path := filepath.Join(dir, "phone", "takeovers.json")
	os.Remove(path)
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	d := serve()
	d.userInput("R2")
	if d.agentMayUse("R2", control.Caller{}) == nil {
		t.Fatal("a failed write dropped the takeover")
	}
	os.Remove(path)
	release(d, "R2")
	if b, err := os.ReadFile(path); err != nil || strings.Contains(string(b), "R2") {
		t.Fatalf("after the retry: %s %v", b, err)
	}
	if err := serve().agentMayUse("R2", control.Caller{}); err != nil {
		t.Fatalf("a takeover came back: %v", err)
	}

	// Entries that are not serials are skipped.
	if err := os.WriteFile(path, []byte(`{"version":1,"takeovers":[{"serial":"bad serial;"},{"serial":"R9"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	f := serve()
	f.takeMu.Lock()
	f.loadTakesLocked()
	n := len(f.takes)
	f.takeMu.Unlock()
	if n != 1 || f.agentMayUse("R9", control.Caller{}) == nil {
		t.Fatalf("restored %d, R9 refused: %v", n, f.agentMayUse("R9", control.Caller{}) != nil)
	}
}

// BG486-01: an Agent input that passed the takeover check and then waited for
// the channel (a Mac authorization card can hold it for two minutes) is
// checked again once the channel is ready: the user who took the phone over
// meanwhile is not hit by the Agent's stale tap. Without a takeover the same
// queued tap lands, so the fake channel really delivers it.
func TestTakeoverRecheckedAfterChannelWait(t *testing.T) {
	for _, tc := range []struct {
		name string
		take bool
	}{{"taken", true}, {"free", false}} {
		t.Run(tc.name, func(t *testing.T) {
			adb := newFakeADB(t)
			mac := &fakeChannelMac{entered: make(chan struct{}), release: make(chan struct{})}
			m, err := channel.New(channel.Options{Dir: t.TempDir(), Reverse: phoneReverse{adb.addr()}, Mac: mac})
			if err != nil {
				t.Fatal(err)
			}
			if err := m.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(m.Shutdown)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := m.Open(ctx, adbSpec()); err != nil {
				t.Fatal(err)
			}
			// The Mac reconnects: the next call reopens the channel and its
			// card holds that call until the test releases it.
			mac.mu.Lock()
			mac.block = true
			mac.mu.Unlock()
			m.HostChanged(true)
			s := &Service{Channels: m, now: (&fakeClock{t: time.Date(2026, 11, 6, 20, 0, 0, 0, time.UTC)}).now}

			done := make(chan error, 1)
			go func() { done <- agentTap(s, "") }()
			select {
			case <-mac.entered:
			case err := <-done:
				t.Fatalf("the tap did not wait for the channel: %v", err)
			}
			if tc.take {
				s.userInput("")
			}
			close(mac.release)
			err = <-done
			n := adb.requestCount("shell,v2,raw:input tap 10 20")
			if tc.take {
				if err == nil || !strings.Contains(err.Error(), "用户正在手动操作这台手机") || n != 0 {
					t.Fatalf("queued Agent tap after the takeover: err=%v, taps on the phone=%d", err, n)
				}
				return
			}
			if err != nil || n != 1 {
				t.Fatalf("queued Agent tap without a takeover: err=%v, taps on the phone=%d", err, n)
			}
		})
	}
}
