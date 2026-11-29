package providers

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"loom/internal/agent/model"
)

// markQuota finishes a failed lead's quota evidence after its records and
// status line are merged (cli_gaps 缺口 4). Claude reports an exhausted
// subscription as a rate_limit StopFailure or an api_error, the same kind as a
// gateway 429, so it is told apart here: a status-line window at 100% or
// more, or an error text naming a limit and its reset. A gateway 429/503 has
// neither and stays 「上游出错」. Codex already sets Quota from its own error
// code; both engines get the reset time here: the exhausted window's
// resets_at, else the time the Claude message names.
func markQuota(a *model.Agent, engine string) {
	if a.Status != model.Failed {
		return
	}
	exhausted := exhaustedReset(a.Usage.Limits)
	text := lastError(a)
	if engine == "claude" && !a.Quota {
		a.Quota = !exhausted.IsZero() || exhaustedLimit(a.Usage.Limits) || claudeQuotaText(text)
	}
	if !a.Quota {
		return
	}
	a.Upstream = true
	// A time the API error itself named (classifyAPIError: a gateway's
	// 「available again at 05:03 UTC」) stays unless one of these says more.
	switch {
	case !exhausted.IsZero():
		a.QuotaResetsAt = exhausted
	case engine == "claude":
		if t := claudeResetTime(text, a.StatusAt); !t.IsZero() {
			a.QuotaResetsAt = t
		}
	}
}

// exhaustedLimit reports a window at 100% or more (with or without a known
// reset).
func exhaustedLimit(limits []model.Limit) bool {
	for _, l := range limits {
		if l.Percent >= 100 {
			return true
		}
	}
	return false
}

// exhaustedReset is the latest reset among windows at 100% or more: the run
// can continue only when every exhausted window has reset.
func exhaustedReset(limits []model.Limit) time.Time {
	var out time.Time
	for _, l := range limits {
		if l.Percent >= 100 && l.ResetsAt.After(out) {
			out = l.ResetsAt
		}
	}
	return out
}

// lastError is the text of the failure entry recorded with the lead's
// current status.
func lastError(a *model.Agent) string {
	for i := len(a.Entries) - 1; i >= 0; i-- {
		e := a.Entries[i]
		if e.Role == "error" && !e.Time.Before(a.StatusAt) {
			return e.Text
		}
	}
	return ""
}

// claudeQuotaText matches Claude Code's subscription messages: 「5-hour limit
// reached ∙ resets 3pm」, 「Claude usage limit reached. Your limit will reset
// at 3pm (Asia/Shanghai).」, the older 「Claude AI usage limit reached|<unix>」.
// The StopFailure kind 「rate_limit」 and a 「connection reset」 are not it:
// the word limit and 「resets」/「will reset」 must both appear.
func claudeQuotaText(text string) bool {
	t := strings.ToLower(text)
	return claudeEpoch.MatchString(t) || claudeLimitWord.MatchString(t) && claudeResetWord.MatchString(t)
}

var (
	claudeLimitWord = regexp.MustCompile(`\blimits?\b`)
	claudeResetWord = regexp.MustCompile(`\bresets\b|\bwill reset\b`)
	claudeEpoch     = regexp.MustCompile(`limit reached\|(\d{10})`)
	// resets 3pm · resets at 3:30 pm · reset at 3pm (Asia/Shanghai) ·
	// resets Nov 6, 10am · resets Nov 6 at 10am (UTC)
	claudeReset = regexp.MustCompile(`(?i)resets?\s+(?:at\s+)?(?:([a-z]{3})[a-z]*\s+(\d{1,2}),?\s+(?:at\s+)?)?(\d{1,2})(?::(\d{2}))?\s*(am|pm)(?:\s*\(([^)]+)\))?`)
)

// claudeResetTime reads the reset time a Claude message names, relative to
// the failure time; zero when it names none. Without a time zone the
// machine's local zone is used (Claude Code prints local time).
func claudeResetTime(text string, at time.Time) time.Time {
	if m := claudeEpoch.FindStringSubmatch(strings.ToLower(text)); m != nil {
		n, _ := strconv.ParseInt(m[1], 10, 64)
		return time.Unix(n, 0).UTC()
	}
	m := claudeReset.FindStringSubmatch(text)
	if m == nil || at.IsZero() {
		return time.Time{}
	}
	loc := time.Local
	if m[6] != "" {
		l, err := time.LoadLocation(strings.TrimSpace(m[6]))
		if err != nil {
			return time.Time{}
		}
		loc = l
	}
	hour, _ := strconv.Atoi(m[3])
	minute, _ := strconv.Atoi(m[4])
	if hour < 1 || hour > 12 || minute > 59 {
		return time.Time{}
	}
	hour %= 12
	if strings.EqualFold(m[5], "pm") {
		hour += 12
	}
	ref := at.In(loc)
	year, month, day := ref.Date()
	dated := m[1] != ""
	if dated {
		mon, err := time.Parse("Jan", strings.ToUpper(m[1][:1])+strings.ToLower(m[1][1:]))
		if err != nil {
			return time.Time{}
		}
		month = mon.Month()
		day, _ = strconv.Atoi(m[2])
	}
	t := time.Date(year, month, day, hour, minute, 0, 0, loc)
	// The message names the next such time after the failure.
	if !t.After(ref) {
		if dated {
			t = t.AddDate(1, 0, 0)
		} else {
			t = t.AddDate(0, 0, 1)
		}
	}
	return t.UTC()
}
