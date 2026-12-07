package schedule

import (
	"testing"
	"time"
)

func TestParseCronValid(t *testing.T) {
	for _, expr := range []string{
		"* * * * *",
		"*/5 * * * *",
		"0 9 * * 1-5",
		"30 8 1,15 * *",
		"0 0 * * 7",
		"5/10 * * * *",
		"0 0 * * 0",
		"59 23 31 12 *",
		"0 0 1 * 1",
	} {
		if _, err := ParseCron(expr); err != nil {
			t.Fatalf("ParseCron(%q): %v", expr, err)
		}
	}
}

func TestParseCronInvalid(t *testing.T) {
	for _, expr := range []string{
		"", "* * * *", "* * * * * *", "60 * * * *", "* 24 * * *",
		"* * 0 * *", "* * 32 * *", "* * * 0 *", "* * * 13 *", "* * * * 8",
		"*/0 * * * *", "1-5/0 * * * *", "abc * * * *", "10-5 * * * *",
		"* * ? * *", "* * * * 1#2", "1,,2 * * * *", "* * * * */2/3",
	} {
		if _, err := ParseCron(expr); err == nil {
			t.Fatalf("ParseCron(%q) accepted", expr)
		}
	}
}

func TestCronNextUsesCallerLocation(t *testing.T) {
	loc := time.FixedZone("UTC+8", 8*3600)
	c, err := ParseCron("0 9 * * *")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 2, 8, 30, 0, 0, loc)
	next, ok := c.Next(at)
	if !ok || !next.Equal(time.Date(2026, 11, 2, 9, 0, 0, 0, loc)) || next.Location() != loc {
		t.Fatalf("next = %v %v", next, ok)
	}
}

func TestCronDayOfMonthOrWeekday(t *testing.T) {
	// Vixie cron: when both day fields are restricted, either one matches.
	c, err := ParseCron("0 0 1 * 1")
	if err != nil {
		t.Fatal(err)
	}
	// 2026-11-02 is a Monday, not the first; it must still match.
	at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	next, ok := c.Next(at)
	if !ok || !next.Equal(time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("next = %v %v", next, ok)
	}
}

func TestCronLatestCountsMissedSlots(t *testing.T) {
	c, err := ParseCron("*/5 * * * *")
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	last, prior, missed, ok := c.Latest(base, base.Add(12*time.Minute))
	if !ok || !last.Equal(base.Add(10*time.Minute)) || !prior.Equal(base.Add(5*time.Minute)) || missed != 1 {
		t.Fatalf("last=%v prior=%v missed=%d ok=%v", last, prior, missed, ok)
	}
	last, _, missed, ok = c.Latest(base, base.Add(5*time.Minute))
	if !ok || !last.Equal(base.Add(5*time.Minute)) || missed != 0 {
		t.Fatalf("single: last=%v missed=%d ok=%v", last, missed, ok)
	}
	if _, _, _, ok := c.Latest(base.Add(10*time.Minute), base); ok {
		t.Fatal("clock rollback produced a due slot")
	}
}

func oracleCronNext(c Cron, t time.Time) (time.Time, bool) {
	start := t.Truncate(time.Minute).Add(time.Minute)
	limit := start.AddDate(cronHorizon, 0, 0)
	for cur := start; !cur.After(limit); cur = cur.Add(time.Minute) {
		if c.match(cur.Minute(), cur.Hour(), cur.Day(), int(cur.Month()), int(cur.Weekday())) {
			return cur, true
		}
	}
	return time.Time{}, false
}

func mustLoadLocation(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Skipf("timezone %q unavailable: %v", name, err)
	}
	return loc
}

func TestCronNextMatchesMinuteOracleAcrossDSTAndEdgeCases(t *testing.T) {
	ny := mustLoadLocation(t, "America/New_York")
	havana := mustLoadLocation(t, "America/Havana")
	santiago := mustLoadLocation(t, "America/Santiago")
	lordHowe := mustLoadLocation(t, "Australia/Lord_Howe")
	kolkata := mustLoadLocation(t, "Asia/Kolkata")
	fixedHalf := time.FixedZone("UTC+5:30", 5*3600+30*60)

	type probe struct {
		name  string
		expr  string
		start time.Time
	}
	probes := []probe{
		// Spring-forward (America/New_York: 2026-03-08 02:00 EST -> 03:00 EDT)
		{"ny-spring-0200", "0 2 * * *", time.Date(2026, 3, 8, 1, 0, 0, 0, ny)},
		{"ny-spring-0230", "30 2 * * *", time.Date(2026, 3, 8, 1, 59, 0, 0, ny)},
		{"ny-spring-0230-sec", "30 2 * * *", time.Date(2026, 3, 8, 1, 59, 30, 0, ny)},
		{"ny-spring-123", "15 1,2,3 * * *", time.Date(2026, 3, 8, 1, 15, 0, 0, ny)},
		{"ny-spring-step15", "*/15 * * * *", time.Date(2026, 3, 8, 1, 45, 0, 0, ny)},
		{"ny-spring-0300", "0 3 * * *", time.Date(2026, 3, 8, 1, 59, 0, 0, ny)},

		// Fall-back repeated hour (America/New_York: 2026-11-01 02:00 EDT -> 01:00 EST)
		{"ny-fall-before", "30 1 * * *", time.Date(2026, 11, 1, 0, 30, 0, 0, ny)},
		{"ny-fall-first-130", "30 1 * * *", time.Date(2026, 11, 1, 0, 30, 0, 0, ny).Add(time.Hour)},
		{"ny-fall-first-131", "30 1 * * *", time.Date(2026, 11, 1, 0, 30, 0, 0, ny).Add(time.Hour + time.Minute)},
		{"ny-fall-first-159", "0 1 * * *", time.Date(2026, 11, 1, 0, 30, 0, 0, ny).Add(time.Hour + 29*time.Minute)},
		{"ny-fall-second-100", "30 1 * * *", time.Date(2026, 11, 1, 0, 30, 0, 0, ny).Add(90 * time.Minute)},
		{"ny-fall-second-130", "30 1 * * *", time.Date(2026, 11, 1, 0, 30, 0, 0, ny).Add(120 * time.Minute)},
		{"ny-fall-step20", "*/20 * * * *", time.Date(2026, 11, 1, 0, 40, 0, 0, ny).Add(time.Hour)},

		// Midnight DST transitions (America/Havana, America/Santiago)
		{"havana-spring-0000", "0 0 * * *", time.Date(2026, 3, 7, 23, 30, 0, 0, havana)},
		{"havana-spring-0030", "30 0 * * *", time.Date(2026, 3, 7, 23, 59, 0, 0, havana)},
		{"havana-fall-0030", "30 0 * * *", time.Date(2026, 11, 1, 0, 30, 0, 0, havana)},
		{"santiago-fall-2330", "30 23 * * *", time.Date(2026, 4, 4, 23, 30, 0, 0, santiago)},
		{"santiago-spring-0030", "30 0 * * *", time.Date(2026, 9, 5, 23, 59, 0, 0, santiago)},

		// 30-minute DST shift (Australia/Lord_Howe: +10:30 <-> +11:00)
		{"lordhowe-spring-0215", "15 2 * * *", time.Date(2026, 10, 4, 1, 0, 0, 0, lordHowe)},
		{"lordhowe-spring-0230", "30 2 * * *", time.Date(2026, 10, 4, 1, 59, 0, 0, lordHowe)},
		{"lordhowe-fall-0145", "45 1 * * *", time.Date(2026, 4, 5, 1, 45, 0, 0, lordHowe)},
		{"lordhowe-fall-0130", "30 1 * * *", time.Date(2026, 4, 5, 1, 46, 0, 0, lordHowe)},

		// 30-minute fixed offset zones
		{"kolkata-daily", "45 23 * * *", time.Date(2026, 6, 1, 23, 45, 0, 0, kolkata)},
		{"fixed30-monthly", "30 0 1 * *", time.Date(2026, 6, 30, 23, 30, 0, 0, fixedHalf)},

		// Vixie DOM || DOW OR semantics (including impossible DOM + valid DOW!)
		{"vixie-or-dom-dow", "0 9 15 * 1", time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)},
		{"vixie-or-feb31-mon", "0 9 31 2 1", time.Date(2026, 1, 31, 9, 0, 0, 0, time.UTC)},
		{"vixie-month-wrap", "59 23 31 12 *", time.Date(2026, 12, 31, 23, 59, 0, 0, ny)},
	}

	for _, p := range probes {
		t.Run(p.name, func(t *testing.T) {
			c, err := ParseCron(p.expr)
			if err != nil {
				t.Fatalf("ParseCron(%q): %v", p.expr, err)
			}
			got, gotOK := c.Next(p.start)
			want, wantOK := oracleCronNext(c, p.start)
			if gotOK != wantOK || !got.Equal(want) || (gotOK && got.Location() != want.Location()) {
				t.Fatalf("Cron(%q).Next(%v) = (%v, %v), oracle = (%v, %v)", p.expr, p.start, got, gotOK, want, wantOK)
			}
		})
	}
}

func TestCronNextLeapDayImpossibleHorizonAndZero(t *testing.T) {
	ny := mustLoadLocation(t, "America/New_York")

	// Leap day across 4 years + DST boundaries.
	leap, err := ParseCron("0 0 29 2 *")
	if err != nil {
		t.Fatal(err)
	}
	got, ok := leap.Next(time.Date(2024, 2, 29, 0, 0, 0, 0, ny))
	want := time.Date(2028, 2, 29, 0, 0, 0, 0, ny)
	if !ok || !got.Equal(want) || got.Location() != ny {
		t.Fatalf("leap next = (%v, %v), want %v", got, ok, want)
	}
	// Crossing non-leap century year 2100 exceeds the 5-year horizon.
	if got, ok := leap.Next(time.Date(2096, 2, 29, 0, 0, 0, 0, time.UTC)); ok {
		t.Fatalf("2096 -> 2100 leap day should not match within 5y horizon, got %v", got)
	}

	// Impossible calendar dates return false immediately.
	for _, expr := range []string{"0 0 31 2 *", "0 9 31 4,6,9,11 *"} {
		c, err := ParseCron(expr)
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := c.Next(time.Date(2026, 1, 1, 0, 0, 0, 0, ny)); ok {
			t.Fatalf("impossible %q matched %v", expr, got)
		}
	}

	// Exact 5-year horizon boundary around non-leap century year 2100:
	// 2099-02-28 23:58 -> start=2099-02-28 23:59, horizon=2104-02-28 23:59 (1m before 2104-02-29 00:00) -> false.
	// 2099-02-28 23:59 -> start=2099-03-01 00:00, horizon=2104-03-01 00:00 (after 2104-02-29 00:00) -> true.
	if got, ok := leap.Next(time.Date(2099, 2, 28, 23, 58, 0, 0, time.UTC)); ok {
		t.Fatalf("2099-02-28 23:58 exceeded 5y horizon, unexpectedly matched %v", got)
	}
	got2104, ok := leap.Next(time.Date(2099, 2, 28, 23, 59, 0, 0, time.UTC))
	if !ok || !got2104.Equal(time.Date(2104, 2, 29, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("leap within 5y = (%v, %v), want 2104-02-29 00:00 UTC", got2104, ok)
	}

	// Zero Cron{} must return false immediately without hanging or panicking.
	var zero Cron
	if got, ok := zero.Next(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)); ok {
		t.Fatalf("zero Cron matched %v", got)
	}
	if _, _, _, ok := zero.Latest(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)); ok {
		t.Fatal("zero Cron Latest matched")
	}

	// Latest bounds search at now and counts repeated fall-back slots accurately.
	cursor := time.Date(2026, 11, 1, 0, 30, 0, 0, ny) // 00:30 EDT
	now := cursor.Add(3 * time.Hour)                  // 02:30 EST (after both 01:30 EDT and 01:30 EST)
	cFall, err := ParseCron("30 1 * * *")
	if err != nil {
		t.Fatal(err)
	}
	last, prior, missed, ok := cFall.Latest(cursor, now)
	if !ok || missed != 1 || !prior.Equal(cursor.Add(time.Hour)) || !last.Equal(cursor.Add(2*time.Hour)) {
		t.Fatalf("fall-back Latest = (last=%v, prior=%v, missed=%d, ok=%v)", last, prior, missed, ok)
	}
	// Latest with sparse cron where now is before next match must return false promptly.
	if _, _, _, ok := leap.Latest(time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC), time.Date(2024, 3, 1, 0, 5, 0, 0, time.UTC)); ok {
		t.Fatal("sparse Latest matched before next slot")
	}
}
