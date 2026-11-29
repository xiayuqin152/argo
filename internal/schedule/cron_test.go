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
