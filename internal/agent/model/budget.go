package model

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Budget is a run's soft guardrail: wall-clock minutes, cumulative tokens or
// the estimated cost of those tokens. It never stops, restarts or switches
// anything; crossing a threshold only produces one notice. The run manifest
// owns it, so loomd restarts keep both the thresholds and what was already
// announced.
type Budget struct {
	// Minutes counts from Since. Zero turns the time threshold off.
	Minutes int `json:"minutes,omitempty"`
	// Tokens is the fresh token figure (input + output + cache write, without
	// cache reads, the usage panel's US-03 caliber). Zero turns it off.
	Tokens int64 `json:"tokens,omitempty"`
	// Cost is in the price table's currency (USD when the table does not name
	// one). Zero turns it off; an unpriced model never estimates a cost.
	Cost float64 `json:"cost,omitempty"`
	// Since is when the budget started counting time. It is set when a budget
	// is first saved and kept while the user edits its thresholds; clearing
	// the budget forgets it.
	Since time.Time `json:"since,omitzero"`
	// Notified records, per threshold kind, the limit value already
	// announced. A crossing is new only when the current limit differs, so
	// one threshold notifies once and raising it allows another notice.
	Notified map[string]float64 `json:"notified,omitempty"`
	// Notice is the latest crossing announced, for the card and the Mac
	// notification; a budget edit clears it.
	Notice *BudgetNotice `json:"notice,omitempty"`
}

// Threshold kinds, also the keys of Budget.Notified.
const (
	BudgetMinutes = "minutes"
	BudgetTokens  = "tokens"
	BudgetCost    = "cost"
)

// BudgetNotice is one announced threshold crossing.
type BudgetNotice struct {
	Kind     string    `json:"kind"`
	At       time.Time `json:"at"`
	Value    float64   `json:"value"`
	Limit    float64   `json:"limit"`
	Currency string    `json:"currency,omitempty"`
}

// BudgetCrossing is one threshold currently exceeded.
type BudgetCrossing struct {
	Kind  string
	Limit float64
	Value float64
}

// Empty reports that no threshold is set.
func (b *Budget) Empty() bool {
	return b == nil || (b.Minutes <= 0 && b.Tokens <= 0 && b.Cost <= 0)
}

// ElapsedSeconds is the time the budget has been counting, capped at zero
// before Since.
func (b *Budget) ElapsedSeconds(now time.Time) int {
	if b == nil || b.Since.IsZero() {
		return 0
	}
	seconds := int(now.Sub(b.Since) / time.Second)
	if seconds < 0 {
		return 0
	}
	return seconds
}

// Crossing describes an exceeded threshold with its measured value.
type BudgetMeasurement struct {
	ElapsedSeconds int
	// TokensKnown is false when the CLI reported no live cumulative usage;
	// unknown is never treated as zero (which would hide a crossing).
	Tokens      int64
	TokensKnown bool
	// CostKnown is false without a price for the run's model.
	Cost      float64
	CostKnown bool
}

// Crossed lists the thresholds the measurement is at or above, in the fixed
// order minutes, tokens, cost. It does not consider what was announced.
func (b *Budget) Crossed(m BudgetMeasurement) []BudgetCrossing {
	if b == nil {
		return nil
	}
	var out []BudgetCrossing
	if b.Minutes > 0 && m.ElapsedSeconds >= b.Minutes*60 {
		out = append(out, BudgetCrossing{Kind: BudgetMinutes, Limit: float64(b.Minutes * 60), Value: float64(m.ElapsedSeconds)})
	}
	if b.Tokens > 0 && m.TokensKnown && m.Tokens >= b.Tokens {
		out = append(out, BudgetCrossing{Kind: BudgetTokens, Limit: float64(b.Tokens), Value: float64(m.Tokens)})
	}
	if b.Cost > 0 && m.CostKnown && m.Cost >= b.Cost {
		out = append(out, BudgetCrossing{Kind: BudgetCost, Limit: b.Cost, Value: m.Cost})
	}
	return out
}

// Unannounced filters crossed to the thresholds not announced yet at their
// current limit. Raising a threshold makes it unannounced again; keeping it
// unchanged keeps it announced.
func (b *Budget) Unannounced(crossed []BudgetCrossing) []BudgetCrossing {
	if b == nil {
		return nil
	}
	out := make([]BudgetCrossing, 0, len(crossed))
	for _, c := range crossed {
		if limit, ok := b.Notified[c.Kind]; ok && limit == c.Limit {
			continue
		}
		out = append(out, c)
	}
	return out
}

// Announce records every crossing as notified at at and keeps the last one as
// the latest notice. It is called once per evaluation, after the caller
// persisted the notice.
func (b *Budget) Announce(crossed []BudgetCrossing, at time.Time, currency string) {
	if b == nil || len(crossed) == 0 {
		return
	}
	if b.Notified == nil {
		b.Notified = map[string]float64{}
	}
	for _, c := range crossed {
		b.Notified[c.Kind] = c.Limit
	}
	last := crossed[len(crossed)-1]
	b.Notice = &BudgetNotice{Kind: last.Kind, At: at, Value: last.Value, Limit: last.Limit}
	if last.Kind == BudgetCost {
		b.Notice.Currency = currency
	}
}

// Edit replaces the thresholds with the checked ones. Since starts when the
// first budget is saved and is kept by later edits; any changed threshold
// forgets its announcement and the latest notice, so it can notify again.
func (b *Budget) Edit(next Budget, now time.Time) {
	prev := Budget{}
	if b != nil {
		prev = *b
	}
	// Announcements survive an edit of another threshold only.
	next.Notified = nil
	keep := func(kind string, same bool, limit float64) {
		if !same {
			return
		}
		if old, ok := prev.Notified[kind]; !ok || old != limit {
			return
		}
		if next.Notified == nil {
			next.Notified = map[string]float64{}
		}
		next.Notified[kind] = limit
	}
	keep(BudgetMinutes, prev.Minutes > 0 && prev.Minutes == next.Minutes, float64(prev.Minutes*60))
	keep(BudgetTokens, prev.Tokens > 0 && prev.Tokens == next.Tokens, float64(prev.Tokens))
	keep(BudgetCost, prev.Cost > 0 && prev.Cost == next.Cost, prev.Cost)
	// The notice names the previous threshold; showing it under the new one
	// would claim a crossing the user just raised away.
	next.Notice = nil
	if prev.Notice != nil {
		switch prev.Notice.Kind {
		case BudgetMinutes:
			if prev.Minutes > 0 && prev.Minutes == next.Minutes {
				next.Notice = prev.Notice
			}
		case BudgetTokens:
			if prev.Tokens > 0 && prev.Tokens == next.Tokens {
				next.Notice = prev.Notice
			}
		case BudgetCost:
			if prev.Cost > 0 && prev.Cost == next.Cost {
				next.Notice = prev.Notice
			}
		}
	}
	if prev.Empty() || prev.Since.IsZero() {
		next.Since = now
	} else {
		next.Since = prev.Since
	}
	*b = next
	if b.Empty() {
		b.Notified, b.Notice, b.Since = nil, nil, time.Time{}
	}
}

// ValidBudget bounds one save so a typo cannot create an absurd timer.
func ValidBudget(b Budget) error {
	if b.Minutes < 0 || b.Tokens < 0 || b.Cost < 0 {
		return fmt.Errorf("预算不能是负数")
	}
	if b.Minutes > 525600 {
		return fmt.Errorf("时间预算最多 525600 分钟（一年）")
	}
	if b.Tokens > 1e15 {
		return fmt.Errorf("Token 预算太大了")
	}
	if b.Cost > 1e9 {
		return fmt.Errorf("费用预算太大了")
	}
	return nil
}

// BudgetText is the human sentence of a notice: what crossed and by how much.
func (n BudgetNotice) BudgetText() string {
	switch n.Kind {
	case BudgetMinutes:
		return fmt.Sprintf("已运行 %s，超过 %s预算", BudgetDuration(int(n.Value)), BudgetDuration(int(n.Limit)))
	case BudgetTokens:
		return fmt.Sprintf("已用 %s Token，超过 %s Token 预算", BudgetCount(int64(n.Value)), BudgetCount(int64(n.Limit)))
	case BudgetCost:
		return fmt.Sprintf("估算花费 %s，超过 %s 预算", BudgetMoney(n.Value, n.Currency), BudgetMoney(n.Limit, n.Currency))
	}
	return ""
}

// BudgetDuration renders minutes/seconds like the page's elapsed text.
func BudgetDuration(seconds int) string {
	if seconds < 60 {
		return strconv.Itoa(seconds) + " 秒"
	}
	minutes := seconds / 60
	if minutes < 60 {
		return strconv.Itoa(minutes) + " 分钟"
	}
	hours, rest := minutes/60, minutes%60
	if rest == 0 {
		return strconv.Itoa(hours) + " 小时"
	}
	return fmt.Sprintf("%d 小时 %d 分", hours, rest)
}

// BudgetCount renders a token count in 万/亿, like the usage panel.
func BudgetCount(n int64) string {
	if n < 10000 {
		return strconv.FormatInt(n, 10)
	}
	if n < 100000000 {
		return trimBudgetZero(fmt.Sprintf("%.1f", float64(n)/1e4)) + "万"
	}
	return trimBudgetZero(fmt.Sprintf("%.1f", float64(n)/1e8)) + "亿"
}

func trimBudgetZero(s string) string { return strings.TrimSuffix(s, ".0") }

// BudgetMoney renders a configured amount with the table's currency. USD is
// the only symbol applied; other currencies are written as their name.
func BudgetMoney(value float64, currency string) string {
	digits := 2
	switch abs := value; {
	case abs >= 1:
		digits = 2
	case abs >= 0.01:
		digits = 3
	case abs >= 0.0001:
		digits = 4
	case abs > 0:
		// A tiny threshold must not read as $0.0000 (a false zero).
		digits = 6
	default:
		digits = 2
	}
	amount := strconv.FormatFloat(value, 'f', digits, 64)
	if currency == "" || currency == "USD" {
		return "$" + amount
	}
	return currency + " " + amount
}
