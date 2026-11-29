package digest

import (
	"strings"
	"testing"
	"time"
)

func TestParseWindowDefaultsToToday(t *testing.T) {
	now := at(t, "2026-11-02T20:00:00+08:00")
	w, err := ParseWindow("", "", loc(t), now)
	if err != nil {
		t.Fatal(err)
	}
	if !w.From.Equal(at(t, "2026-11-02T00:00:00+08:00")) || !w.To.Equal(now) {
		t.Fatalf("window = %v – %v", w.From, w.To)
	}
}

func TestParseWindowDateOnlyIncludesWholeDay(t *testing.T) {
	w, err := ParseWindow("2026-11-01", "2026-11-01", loc(t), at(t, "2026-11-02T20:00:00+08:00"))
	if err != nil {
		t.Fatal(err)
	}
	if !w.From.Equal(at(t, "2026-11-01T00:00:00+08:00")) || !w.To.Equal(at(t, "2026-11-02T00:00:00+08:00")) {
		t.Fatalf("window = %v – %v", w.From, w.To)
	}
}

func TestParseWindowCrossesMidnight(t *testing.T) {
	w, err := ParseWindow("2026-11-02T23:00:00+08:00", "2026-11-03T01:00:00+08:00", loc(t), at(t, "2026-11-03T02:00:00+08:00"))
	if err != nil {
		t.Fatal(err)
	}
	if w.To.Sub(w.From) != 2*time.Hour {
		t.Fatalf("duration = %v", w.To.Sub(w.From))
	}
}

func TestParseWindowRejectsBadRanges(t *testing.T) {
	now := at(t, "2026-11-02T20:00:00+08:00")
	for _, tc := range []struct{ from, to, want string }{
		{"2026-11-02", "2026-11-01", "开始时间必须早于结束时间"},
		{"2026-01-01", "2026-11-02", "最多回顾"},
		{"not-a-date", "", "需要 RFC3339 或 YYYY-MM-DD"},
		{"", "2026-13-01", "需要 RFC3339 或 YYYY-MM-DD"},
	} {
		_, err := ParseWindow(tc.from, tc.to, loc(t), now)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("ParseWindow(%q,%q) err = %v, want %q", tc.from, tc.to, err, tc.want)
		}
	}
}

func TestWindowHelpers(t *testing.T) {
	now := at(t, "2026-11-02T20:00:00+08:00")
	if w := Yesterday(now, loc(t)); !w.From.Equal(at(t, "2026-11-01T00:00:00+08:00")) || !w.To.Equal(at(t, "2026-11-02T00:00:00+08:00")) {
		t.Fatalf("yesterday = %v – %v", w.From, w.To)
	}
	if w := Days(now, loc(t), 7); !w.From.Equal(at(t, "2026-10-27T00:00:00+08:00")) || !w.To.Equal(now) {
		t.Fatalf("days = %v – %v", w.From, w.To)
	}
}

func TestWindowsUseTheGivenLocationInUTC(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 11, 3, 1, 2, 3, 0, time.UTC)
	y := Yesterday(now, loc)
	if !y.From.Equal(time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)) || !y.To.Equal(time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("yesterday in UTC = %v – %v", y.From, y.To)
	}
	d := Days(now, loc, 2)
	if !d.From.Equal(time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)) || !d.To.Equal(now) {
		t.Fatalf("days in UTC = %v – %v", d.From, d.To)
	}
	w, err := ParseWindow("2026-11-02", "2026-11-02", loc, now)
	if err != nil || !w.From.Equal(time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)) || !w.To.Equal(time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("date-only in UTC = %v – %v, %v", w.From, w.To, err)
	}
}
