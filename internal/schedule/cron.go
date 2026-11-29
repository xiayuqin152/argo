package schedule

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Cron is a parsed five-field cron expression:
//
//	minute hour day-of-month month day-of-week
//
// It follows the local time zone of the machine running Argo. Day-of-week 0
// and 7 both mean Sunday. Lists, ranges and steps are supported. A restricted
// day-of-month and day-of-week match either field (Vixie cron), a "*" in
// either field leaves that field unrestricted.
type Cron struct {
	expr             string
	minute, hour     uint64
	dom, month, dow  uint64
	domStar, dowStar bool
}

const cronHorizon = 5 // years; a 29 February schedules within this window

var errCronShape = errors.New("cron 需要 5 段：分 时 日 月 周")

// ParseCron validates and parses one five-field expression.
func ParseCron(expr string) (Cron, error) {
	fields := strings.Fields(strings.TrimSpace(expr))
	if len(fields) != 5 {
		return Cron{}, errCronShape
	}
	c := Cron{expr: strings.Join(fields, " ")}
	var err error
	if c.minute, err = parseField(fields[0], 0, 59, "分"); err != nil {
		return Cron{}, err
	}
	if c.hour, err = parseField(fields[1], 0, 23, "时"); err != nil {
		return Cron{}, err
	}
	if c.dom, c.domStar, err = parseDayField(fields[2], 1, 31, "日"); err != nil {
		return Cron{}, err
	}
	if c.month, err = parseField(fields[3], 1, 12, "月"); err != nil {
		return Cron{}, err
	}
	raw, err := parseField(fields[4], 0, 7, "周")
	if err != nil {
		return Cron{}, err
	}
	if strings.TrimSpace(fields[4]) == "*" {
		c.dowStar = true
	}
	// 7 is Sunday as well as 0.
	if raw&(1<<7) != 0 {
		raw = raw&^(1<<7) | 1
	}
	c.dow = raw
	return c, nil
}

func parseDayField(field string, min, max int, label string) (uint64, bool, error) {
	bits, err := parseField(field, min, max, label)
	return bits, strings.TrimSpace(field) == "*", err
}

func parseField(field string, min, max int, label string) (uint64, error) {
	var bits uint64
	for _, part := range strings.Split(field, ",") {
		if part == "" {
			return 0, fmt.Errorf("%s 段有空项", label)
		}
		step := 1
		rangePart := part
		if i := strings.IndexByte(part, '/'); i >= 0 {
			rangePart = part[:i]
			n, err := strconv.Atoi(part[i+1:])
			if err != nil || n <= 0 {
				return 0, fmt.Errorf("%s 段的步长无效：%s", label, part)
			}
			step = n
		}
		lo, hi := min, max
		switch {
		case rangePart == "*":
			// full range
		case strings.Contains(rangePart, "-"):
			a, b, ok := strings.Cut(rangePart, "-")
			if !ok {
				return 0, fmt.Errorf("%s 段范围无效：%s", label, part)
			}
			var err error
			if lo, err = strconv.Atoi(a); err != nil {
				return 0, fmt.Errorf("%s 段的数值无效：%s", label, part)
			}
			if hi, err = strconv.Atoi(b); err != nil {
				return 0, fmt.Errorf("%s 段的数值无效：%s", label, part)
			}
			if lo > hi {
				return 0, fmt.Errorf("%s 段范围起点大于终点：%s", label, part)
			}
		default:
			n, err := strconv.Atoi(rangePart)
			if err != nil {
				return 0, fmt.Errorf("%s 段的数值无效：%s", label, part)
			}
			lo, hi = n, n
			// "a/n" means every n starting at a, as in Vixie cron.
			if strings.Contains(part, "/") {
				hi = max
			}
		}
		if lo < min || hi > max {
			return 0, fmt.Errorf("%s 段超出范围 %d–%d：%s", label, min, max, part)
		}
		for v := lo; v <= hi; v += step {
			bits |= 1 << uint(v)
		}
	}
	return bits, nil
}

func (c Cron) match(min, hour, dom, month, dow int) bool {
	if c.minute&(1<<uint(min)) == 0 || c.hour&(1<<uint(hour)) == 0 || c.month&(1<<uint(month)) == 0 {
		return false
	}
	dayOK := c.dom&(1<<uint(dom)) != 0
	weekOK := c.dow&(1<<uint(dow)) != 0
	switch {
	case c.domStar && c.dowStar:
		return true
	case c.domStar:
		return weekOK
	case c.dowStar:
		return dayOK
	default:
		return dayOK || weekOK
	}
}

// Next returns the first scheduled minute strictly after t. It uses t's own
// location, so a local-time caller gets local wall-clock schedules. ok is
// false when no match exists within the five-year search window.
func (c Cron) Next(t time.Time) (time.Time, bool) {
	start := t.Truncate(time.Minute).Add(time.Minute)
	limit := start.AddDate(cronHorizon, 0, 0)
	for cur := start; !cur.After(limit); cur = cur.Add(time.Minute) {
		if c.match(cur.Minute(), cur.Hour(), cur.Day(), int(cur.Month()), int(cur.Weekday())) {
			return cur, true
		}
	}
	return time.Time{}, false
}

// Latest returns the newest scheduled minute not after now, the minute just
// before it when several slots were skipped, the number of earlier matches,
// and whether any exists. Callers execute the newest slot so a long pause
// cannot replay a burst of rounds; the earlier slots are recorded as missed.
func (c Cron) Latest(cursor, now time.Time) (last, prior time.Time, missed int, ok bool) {
	if cursor.IsZero() {
		return time.Time{}, time.Time{}, 0, false
	}
	slot, found := c.Next(cursor)
	for found && !slot.After(now) {
		if ok {
			prior = last
			missed++
		}
		last, ok = slot, true
		slot, found = c.Next(slot)
	}
	return last, prior, missed, ok
}
