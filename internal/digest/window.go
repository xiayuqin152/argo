package digest

import (
	"errors"
	"fmt"
	"time"
)

// ErrInvalid marks a client mistake in a digest window (HTTP 400).
var ErrInvalid = errors.New("回顾时间范围无效")

// MaxRange is the longest window the API accepts, matching the usage cache's
// 31-day retention.
const MaxRange = 31 * 24 * time.Hour

// ParseWindow parses `from` and `to` (RFC3339 or YYYY-MM-DD in the daemon's
// local timezone). An empty from is the start of to's local day; an empty to is
// now. Both empty is the current local day up to now. A date-only to includes
// that whole day.
func ParseWindow(fromS, toS string, loc *time.Location, now time.Time) (Window, error) {
	if loc == nil {
		loc = time.Local
	}
	now = now.In(loc)
	var from, to time.Time
	var toBase time.Time
	var toDateOnly bool
	var err error
	if fromS != "" {
		from, _, err = parseInstant(fromS, loc)
		if err != nil {
			return Window{}, fmt.Errorf("%w：from %v", ErrInvalid, err)
		}
	}
	if toS != "" {
		to, toDateOnly, err = parseInstant(toS, loc)
		if err != nil {
			return Window{}, fmt.Errorf("%w：to %v", ErrInvalid, err)
		}
		toBase = to
		if toDateOnly {
			to = to.AddDate(0, 0, 1)
		}
	} else {
		to, toBase = now, now
	}
	if fromS == "" {
		from = startOfLocalDay(toBase, loc)
		if !to.After(from) {
			from = startOfLocalDay(now, loc)
			to = now
		}
	}
	if !from.Before(to) {
		return Window{}, fmt.Errorf("%w：开始时间必须早于结束时间", ErrInvalid)
	}
	if to.Sub(from) > MaxRange {
		return Window{}, fmt.Errorf("%w：一次最多回顾 %d 天", ErrInvalid, int(MaxRange/(24*time.Hour)))
	}
	return Window{From: from.In(loc), To: to.In(loc), Loc: loc}, nil
}

func parseInstant(s string, loc *time.Location) (time.Time, bool, error) {
	if t, err := time.ParseInLocation("2006-01-02", s, loc); err == nil {
		return t, true, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.In(loc), false, nil
	}
	return time.Time{}, false, errors.New("需要 RFC3339 或 YYYY-MM-DD")
}

func startOfLocalDay(t time.Time, loc *time.Location) time.Time {
	t = t.In(loc)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
}

// Today is the local day containing now.
func Today(now time.Time, loc *time.Location) Window {
	from := startOfLocalDay(now, loc)
	return Window{From: from, To: now.In(loc), Loc: loc}
}

// Yesterday is the previous local day.
func Yesterday(now time.Time, loc *time.Location) Window {
	today := startOfLocalDay(now, loc)
	return Window{From: today.AddDate(0, 0, -1), To: today, Loc: loc}
}

// Days is the last n local days, including today, up to now.
func Days(now time.Time, loc *time.Location, n int) Window {
	if n < 1 {
		n = 1
	}
	if n > 31 {
		n = 31
	}
	from := startOfLocalDay(now, loc).AddDate(0, 0, -(n - 1))
	return Window{From: from, To: now.In(loc), Loc: loc}
}
