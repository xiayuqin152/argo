package model

import (
	"testing"
	"time"
)

func TestBudgetCrossedReportsEveryThresholdAndUnknownIsNotZero(t *testing.T) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	b := &Budget{Minutes: 30, Tokens: 5000, Cost: 1.5, Since: now.Add(-31 * time.Minute)}
	crossed := b.Crossed(BudgetMeasurement{ElapsedSeconds: 31 * 60, Tokens: 6000, TokensKnown: true, Cost: 2, CostKnown: true})
	if len(crossed) != 3 {
		t.Fatalf("crossed = %+v", crossed)
	}
	if crossed[0].Kind != BudgetMinutes || crossed[0].Value != 31*60 || crossed[0].Limit != 30*60 {
		t.Fatalf("minutes crossing = %+v", crossed[0])
	}
	if crossed[1].Kind != BudgetTokens || crossed[2].Kind != BudgetCost {
		t.Fatalf("order = %+v", crossed)
	}
	// Unknown token/cost data never counts as zero (which would hide a
	// crossing), and never as a made-up crossing either.
	unknown := b.Crossed(BudgetMeasurement{ElapsedSeconds: 0})
	if len(unknown) != 0 {
		t.Fatalf("unknown usage crossed = %+v", unknown)
	}
	// A threshold exactly at the measured value is crossed (>=).
	if got := (&Budget{Tokens: 6000}).Crossed(BudgetMeasurement{Tokens: 6000, TokensKnown: true}); len(got) != 1 {
		t.Fatalf("equal token crossing = %+v", got)
	}
}

func TestBudgetAnnouncesOncePerLimitAndAgainAfterRaising(t *testing.T) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	b := &Budget{Minutes: 30, Since: now.Add(-40 * time.Minute)}
	measure := BudgetMeasurement{ElapsedSeconds: 40 * 60}
	first := b.Unannounced(b.Crossed(measure))
	if len(first) != 1 {
		t.Fatalf("first = %+v", first)
	}
	b.Announce(first, now, "")
	if n := b.Notice; n == nil || n.Kind != BudgetMinutes || n.Limit != 30*60 || n.Value != 40*60 {
		t.Fatalf("notice = %+v", n)
	}
	if again := b.Unannounced(b.Crossed(measure)); len(again) != 0 {
		t.Fatalf("same limit announced twice: %+v", again)
	}
	// Raising the threshold above the measured value makes the old crossing
	// historical; the next crossing at the new limit is announced again.
	b.Edit(Budget{Minutes: 60, Tokens: 0}, now)
	if got := b.Unannounced(b.Crossed(BudgetMeasurement{ElapsedSeconds: 40 * 60})); len(got) != 0 {
		t.Fatalf("raised threshold still over: %+v", got)
	}
	later := b.Unannounced(b.Crossed(BudgetMeasurement{ElapsedSeconds: 61 * 60}))
	if len(later) != 1 || later[0].Limit != 60*60 {
		t.Fatalf("raised threshold crossing = %+v", later)
	}
}

func TestBudgetEditKeepsSinceAndUnchangedAnnouncements(t *testing.T) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	b := &Budget{}
	b.Edit(Budget{Minutes: 30, Tokens: 1000}, now)
	if !b.Since.Equal(now) {
		t.Fatalf("since = %v", b.Since)
	}
	measure := BudgetMeasurement{ElapsedSeconds: 31 * 60, Tokens: 2000, TokensKnown: true}
	b.Announce(b.Unannounced(b.Crossed(measure)), now.Add(time.Minute), "")
	// Editing the token threshold keeps the minutes announcement (same limit)
	// but forgets the token one (a different limit) and drops the notice that
	// named the old token limit.
	b.Edit(Budget{Minutes: 30, Tokens: 5000}, now.Add(2*time.Minute))
	if !b.Since.Equal(now) {
		t.Fatalf("since moved on edit: %v", b.Since)
	}
	if b.Notified[BudgetMinutes] != 30*60 {
		t.Fatalf("minutes announcement lost: %+v", b.Notified)
	}
	if _, ok := b.Notified[BudgetTokens]; ok {
		t.Fatalf("token announcement should be forgotten: %+v", b.Notified)
	}
	if b.Notice != nil {
		t.Fatalf("notice named the old token limit: %+v", b.Notice)
	}
	// Clearing wipes every bit of state; setting again starts a new clock.
	b.Edit(Budget{}, now.Add(3*time.Minute))
	if !b.Empty() || !b.Since.IsZero() || b.Notified != nil || b.Notice != nil {
		t.Fatalf("cleared budget = %+v", b)
	}
	b.Edit(Budget{Minutes: 10}, now.Add(4*time.Minute))
	if !b.Since.Equal(now.Add(4 * time.Minute)) {
		t.Fatalf("new budget since = %v", b.Since)
	}
}

func TestBudgetEditDoesNotFabricateUnnotifiedEntries(t *testing.T) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)

	// 1) Initial save with nil Notified, then editing one threshold or
	// re-saving unchanged thresholds must leave Notified nil so future
	// crossings are still returned by Unannounced.
	b := &Budget{}
	b.Edit(Budget{Minutes: 30, Tokens: 1000, Cost: 2.5}, now)
	if b.Notified != nil {
		t.Fatalf("initial edit fabricated Notified = %+v", b.Notified)
	}

	// Edit only Tokens; Minutes and Cost were never notified.
	b.Edit(Budget{Minutes: 30, Tokens: 2000, Cost: 2.5}, now.Add(time.Minute))
	if b.Notified != nil {
		t.Fatalf("partial edit fabricated Notified = %+v", b.Notified)
	}

	// Re-save identical thresholds before any crossing.
	b.Edit(Budget{Minutes: 30, Tokens: 2000, Cost: 2.5}, now.Add(2*time.Minute))
	if b.Notified != nil {
		t.Fatalf("unchanged re-save fabricated Notified = %+v", b.Notified)
	}

	// Crossing all three thresholds must report all three as Unannounced.
	measure := BudgetMeasurement{
		ElapsedSeconds: 31 * 60,
		Tokens:         2500,
		TokensKnown:    true,
		Cost:           3.0,
		CostKnown:      true,
	}
	got := b.Unannounced(b.Crossed(measure))
	if len(got) != 3 {
		t.Fatalf("unannounced after edits = %+v, want 3", got)
	}

	// 2) Partial Notified: announce only Minutes, then edit Cost. Minutes
	// survives while unchanged Tokens (never notified) must NOT be fabricated.
	b.Announce(got[:1], now.Add(3*time.Minute), "")
	b.Edit(Budget{Minutes: 30, Tokens: 2000, Cost: 5.0}, now.Add(4*time.Minute))
	if len(b.Notified) != 1 || b.Notified[BudgetMinutes] != 30*60 {
		t.Fatalf("partial notified after edit = %+v, want only minutes", b.Notified)
	}
	if _, ok := b.Notified[BudgetTokens]; ok {
		t.Fatalf("unnotified tokens fabricated: %+v", b.Notified)
	}
	unann := b.Unannounced(b.Crossed(BudgetMeasurement{
		ElapsedSeconds: 31 * 60,
		Tokens:         2500,
		TokensKnown:    true,
		Cost:           6.0,
		CostKnown:      true,
	}))
	if len(unann) != 2 || unann[0].Kind != BudgetTokens || unann[1].Kind != BudgetCost {
		t.Fatalf("unannounced = %+v, want tokens and cost", unann)
	}

	// 3) Mismatched prev.Notified values must be dropped rather than kept or overwritten.
	stale := &Budget{
		Minutes: 30,
		Tokens:  2000,
		Cost:    5.0,
		Since:   now,
		Notified: map[string]float64{
			BudgetMinutes: 15 * 60, // does not match 30*60
			BudgetTokens:  2000,    // matches
			BudgetCost:    1.0,     // does not match 5.0
		},
	}
	stale.Edit(Budget{Minutes: 30, Tokens: 2000, Cost: 5.0}, now.Add(5*time.Minute))
	if len(stale.Notified) != 1 || stale.Notified[BudgetTokens] != 2000 {
		t.Fatalf("mismatched prev.Notified = %+v, want only matching tokens", stale.Notified)
	}
	// If all entries mismatch, Notified becomes nil.
	allMismatch := &Budget{
		Minutes:  30,
		Since:    now,
		Notified: map[string]float64{BudgetMinutes: 10 * 60},
	}
	allMismatch.Edit(Budget{Minutes: 30}, now.Add(6*time.Minute))
	if allMismatch.Notified != nil {
		t.Fatalf("all-mismatched Notified = %+v, want nil", allMismatch.Notified)
	}
}

func TestBudgetTextAndValidation(t *testing.T) {
	if err := ValidBudget(Budget{Minutes: -1}); err == nil {
		t.Fatal("negative minutes accepted")
	}
	if err := ValidBudget(Budget{Minutes: 30, Tokens: 5_000_000, Cost: 2.5}); err != nil {
		t.Fatalf("valid budget rejected: %v", err)
	}
	cases := []struct {
		n    BudgetNotice
		want string
	}{
		{BudgetNotice{Kind: BudgetMinutes, Value: 31 * 60, Limit: 30 * 60}, "已运行 31 分钟，超过 30 分钟预算"},
		{BudgetNotice{Kind: BudgetTokens, Value: 5_200_000, Limit: 5_000_000}, "已用 520万 Token，超过 500万 Token 预算"},
		{BudgetNotice{Kind: BudgetCost, Value: 1.234, Limit: 1, Currency: "USD"}, "估算花费 $1.23，超过 $1.00 预算"},
		{BudgetNotice{Kind: BudgetCost, Value: 0.000002, Limit: 0.000001, Currency: "USD"}, "估算花费 $0.000002，超过 $0.000001 预算"},
	}
	for _, c := range cases {
		if got := c.n.BudgetText(); got != c.want {
			t.Errorf("text = %q, want %q", got, c.want)
		}
	}
}
