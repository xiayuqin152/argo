package digest

import (
	"errors"
	"os"
	"strings"
	"testing"

	"loom/internal/health"
)

// FT16-01: an undelivered scheduled review warns; the retry resends that
// round's window (not the day of the click) and its success is persisted.
func TestFailedReviewWarnsAndRetryResendsThatRound(t *testing.T) {
	now := at(t, "2026-11-02T18:00:00+08:00")
	send := &fakeSender{results: []DeliveryState{{Target: "t1", Name: "群", OK: false, Status: 500, Error: "boom"}}}
	var windows []Window
	build := func(w Window, ws string, b map[string]string) (Report, error) { windows = append(windows, w); return contentBuilder(w, ws, b) }
	svc := newTestService(t, &now, build, send)
	changed := 0
	svc.opts.HealthChanged = func() { svc.HealthWarnings(); changed++ } // like the board
	enable(t, svc, now)
	svc.Tick(at(t, "2026-11-02T19:00:00+08:00"))
	w := svc.HealthWarnings()
	if len(w) != 1 || w[0].Key != "daily" || w[0].Settings != "notify" || w[0].Retry == "" || !strings.Contains(w[0].Message, "群：boom") {
		t.Fatalf("warning = %+v", w)
	}
	if changed == 0 {
		t.Fatal("the failed round did not report a health change")
	}

	now = at(t, "2026-11-03T09:00:00+08:00")
	if err := svc.RetryHealth("daily"); err == nil || len(svc.HealthWarnings()) != 1 {
		t.Fatalf("retry while still failing: %v %+v", err, svc.HealthWarnings())
	}
	send.results = nil
	windows = nil
	if err := svc.RetryHealth("daily"); err != nil {
		t.Fatal(err)
	}
	if len(windows) != 1 || !windows[0].From.Equal(at(t, "2026-11-02T00:00:00+08:00")) || !windows[0].To.Equal(at(t, "2026-11-02T19:00:00+08:00")) {
		t.Fatalf("retry window = %+v", windows)
	}
	if w := svc.HealthWarnings(); len(w) != 0 {
		t.Fatalf("still warned: %+v", w)
	}
	if b, err := os.ReadFile(svc.opts.StateFile); err != nil || !strings.Contains(string(b), `"lastOk": true`) && !strings.Contains(string(b), `"lastOk":true`) {
		t.Fatalf("success not persisted: %s %v", b, err)
	}
}

// Turning the review off ends the warning, and a retry clicked after that
// sends nothing. An empty day that the user chose to skip settles the round.
func TestReviewWarningEndsWithSwitchOrEmptyDay(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after func(*testing.T, *Service)
		err   error
	}{
		{"switched off", func(t *testing.T, svc *Service) {
			if _, err := svc.Save(Config{Enabled: false, Time: "19:00", Targets: []string{"t1"}}); err != nil {
				t.Fatal(err)
			}
		}, health.ErrResolved},
		{"empty day", func(_ *testing.T, svc *Service) { svc.opts.Build = emptyBuilder }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := at(t, "2026-11-02T18:00:00+08:00")
			send := &fakeSender{results: []DeliveryState{{Target: "t1", OK: false, Error: "boom"}}}
			svc := newTestService(t, &now, contentBuilder, send)
			svc.opts.HealthChanged = func() { svc.HealthWarnings() } // like the board
			enable(t, svc, now)
			svc.Tick(at(t, "2026-11-02T19:00:00+08:00"))
			if len(svc.HealthWarnings()) != 1 {
				t.Fatal("fixture round did not warn")
			}
			tc.after(t, svc)
			sent := send.count()
			if err := svc.RetryHealth("daily"); !errors.Is(err, tc.err) {
				t.Fatalf("retry = %v, want %v", err, tc.err)
			}
			if send.count() != sent || len(svc.HealthWarnings()) != 0 {
				t.Fatalf("sends %d, warnings %+v", send.count()-sent, svc.HealthWarnings())
			}
		})
	}
}

func TestRetryHealthMidnightRoundUsesPreviousDayWindow(t *testing.T) {
	now := at(t, "2026-11-02T23:30:00+08:00")
	send := &fakeSender{results: []DeliveryState{{Target: "t1", Name: "群", OK: false, Status: 500, Error: "boom"}}}
	var windows []Window
	build := func(w Window, ws string, _ map[string]string) (Report, error) {
		windows = append(windows, w)
		return Build(Input{
			Window: w,
			Agents: []Agent{{
				ID:      "a1",
				Title:   "昨日完成",
				Kind:    KindAgent,
				State:   StateDone,
				Started: at(t, "2026-11-02T10:00:00+08:00"),
				Ended:   at(t, "2026-11-02T11:00:00+08:00"),
			}},
		}, w.To), nil
	}
	svc := newTestService(t, &now, build, send)
	if _, err := svc.Save(Config{Enabled: true, Time: "00:00", Targets: []string{"t1"}, OnlyWhenContent: true}); err != nil {
		t.Fatal(err)
	}
	svc.Tick(at(t, "2026-11-03T00:00:00+08:00"))
	if len(svc.HealthWarnings()) != 1 {
		t.Fatalf("warnings = %+v, want 1", svc.HealthWarnings())
	}

	send.results = nil
	windows = nil
	now = at(t, "2026-11-03T09:00:00+08:00")
	if err := svc.RetryHealth("daily"); err != nil {
		t.Fatalf("RetryHealth: %v", err)
	}
	if send.count() != 2 {
		t.Fatalf("send count = %d, want 2 (retry must not skip as empty)", send.count())
	}
	wantFrom := at(t, "2026-11-02T00:00:00+08:00")
	wantTo := at(t, "2026-11-03T00:00:00+08:00")
	if len(windows) != 1 || !windows[0].From.Equal(wantFrom) || !windows[0].To.Equal(wantTo) {
		t.Fatalf("retry window = %+v, want [%v, %v)", windows, wantFrom, wantTo)
	}
	if windows[0].MultiDay() {
		t.Fatalf("retry midnight window must stay single-day: %+v", windows[0])
	}
	if w := svc.HealthWarnings(); len(w) != 0 {
		t.Fatalf("still warned after retry: %+v", w)
	}
}
