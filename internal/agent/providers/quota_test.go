package providers

import (
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/agent/usage"
)

func TestClaudeResetTime(t *testing.T) {
	t.Parallel()
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Skip("no tzdata:", err)
	}
	at := time.Date(2026, 11, 5, 13, 20, 0, 0, shanghai) // the failure, local 13:20
	for _, c := range []struct {
		text string
		want time.Time
	}{
		{"5-hour limit reached ∙ resets 3pm (Asia/Shanghai)", time.Date(2026, 11, 5, 15, 0, 0, 0, shanghai)},
		{"Claude usage limit reached. Your limit will reset at 11:30am (Asia/Shanghai).", time.Date(2026, 11, 6, 11, 30, 0, 0, shanghai)},
		{"Weekly limit reached ∙ resets Nov 9, 10am (Asia/Shanghai)", time.Date(2026, 11, 9, 10, 0, 0, 0, shanghai)},
		{"Opus limit reached ∙ resets Jan 2 at 12am (Asia/Shanghai)", time.Date(2027, 1, 2, 0, 0, 0, 0, shanghai)},
		{"Claude AI usage limit reached|1793952000", time.Unix(1793952000, 0)},
		// Render variants found in claude 2.1.x's binary (read-only strings).
		{"Opus weekly limit · this limit resets 3pm (Asia/Shanghai)", time.Date(2026, 11, 5, 15, 0, 0, 0, shanghai)},
		{"5-hour limit reached · limit resets 4:30pm (Asia/Shanghai)", time.Date(2026, 11, 5, 16, 30, 0, 0, shanghai)},
		{"Paused until your limit resets at 9am (Asia/Shanghai)", time.Date(2026, 11, 6, 9, 0, 0, 0, shanghai)},
		{"Fast limit reached and temporarily disabled · resets in 8m", time.Time{}},
		{"5-hour limit reached ∙ resets 3pm (Mars/Base)", time.Time{}},
		{"limit reached, try later", time.Time{}},
	} {
		if got := claudeResetTime(c.text, at); !got.Equal(c.want) {
			t.Errorf("%q: got %v, want %v", c.text, got.In(shanghai), c.want)
		}
	}
}

func TestMarkQuota(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 5, 5, 20, 0, 0, time.UTC)
	reset := at.Add(2 * time.Hour)
	failed := func(text string, limits ...model.Limit) model.Agent {
		return model.Agent{Status: model.Failed, StatusAt: at, Upstream: true, Usage: model.Usage{Limits: limits},
			Entries: []model.Entry{{Time: at, Role: "error", Text: text}}}
	}
	for _, c := range []struct {
		desc   string
		engine string
		a      model.Agent
		quota  bool
		resets time.Time
	}{
		{"gateway 429 stays upstream", "claude", failed("上游出错 rate_limit 429 Too Many Requests"), false, time.Time{}},
		{"rate_limit kind with a connection reset", "claude", failed("上游出错 rate_limit read tcp: connection reset by peer"), false, time.Time{}},
		{"gateway rate limit text without a reset", "claude", failed("上游出错 rate_limit API Error: rate limit exceeded"), false, time.Time{}},
		{"status line window at 100%", "claude", failed("上游出错 rate_limit", model.Limit{Kind: "five_hour", Percent: 100, ResetsAt: reset}), true, reset},
		{"a window below 100% is not a quota", "claude", failed("上游出错 rate_limit 429", model.Limit{Kind: "five_hour", Percent: 99, ResetsAt: reset}), false, time.Time{}},
		{"limit text names the reset", "claude", failed("上游出错 rate_limit 5-hour limit reached ∙ resets 7am (UTC)"), true, time.Date(2026, 11, 5, 7, 0, 0, 0, time.UTC)},
		{"limit text, unparsable time: quota without a reset", "claude", failed("You've hit your limit · resets soon"), true, time.Time{}},
		{"until your limit resets at", "claude", failed("Paused until your limit resets at 9am (UTC)"), true, time.Date(2026, 11, 5, 9, 0, 0, 0, time.UTC)},
		{"the window's reset wins over the text", "claude", failed("limit reached ∙ resets 9am (UTC)", model.Limit{Kind: "seven_day", Percent: 120, ResetsAt: reset}), true, reset},
		{"codex quota takes the exhausted window's reset", "codex", func() model.Agent {
			a := failed("usage limit", model.Limit{Kind: "five_hour", Percent: 100, ResetsAt: reset}, model.Limit{Kind: "seven_day", Percent: 40, ResetsAt: reset.Add(48 * time.Hour)})
			a.Quota = true
			return a
		}(), true, reset},
		{"codex is not inferred from the text", "codex", failed("limit reached ∙ resets 9am (UTC)"), false, time.Time{}},
	} {
		a := c.a
		markQuota(&a, c.engine)
		if a.Quota != c.quota || !a.QuotaResetsAt.Equal(c.resets) {
			t.Errorf("%s: quota=%v resets=%v, want %v %v", c.desc, a.Quota, a.QuotaResetsAt, c.quota, c.resets)
		}
	}
	working := model.Agent{Status: model.Active, Usage: model.Usage{Limits: []model.Limit{{Percent: 100, ResetsAt: reset}}}}
	if markQuota(&working, "claude"); working.Quota {
		t.Error("a working run is not a quota error")
	}
}

// The loader marks a Claude subscription limit from the StopFailure text and
// the status line, so the card says 「额度用尽」 with its reset (cli_gaps 缺口 4).
func TestLoaderMarksClaudeQuota(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "quota-run")
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
	hook(t, map[string]any{"hook_event_name": "StopFailure", "session_id": "root", "error": "rate_limit", "error_details": "5-hour limit reached ∙ resets 11pm (UTC)"})
	s := Load(m)
	r := state.Of(s, time.Time{}, time.Now())
	if r.State != state.Error || !r.Quota || state.Text(r) != "额度用尽" || r.ResetsAt.IsZero() || r.ResetsAt.UTC().Hour() != 23 {
		t.Fatalf("limit StopFailure → %+v %q", r, state.Text(r))
	}
	// A status line at 100% gives the exact reset, even for a bare 429.
	time.Sleep(2 * time.Millisecond)
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
	hook(t, map[string]any{"hook_event_name": "StopFailure", "session_id": "root", "error": "rate_limit", "error_details": "429"})
	if r = state.Of(Load(m), time.Time{}, time.Now()); r.Quota {
		t.Fatalf("a bare 429 became a quota: %+v", r)
	}
	reset := time.Now().Add(3 * time.Hour).UTC().Truncate(time.Second)
	if err := store.Write(m.ID, usage.StatusFile, usage.Status{Received: time.Now().UTC(), Limits: []usage.Limit{{Kind: "five_hour", Percent: 100, ResetsAt: reset}}}); err != nil {
		t.Fatal(err)
	}
	if r = state.Of(Load(m), time.Time{}, time.Now()); !r.Quota || !r.ResetsAt.Equal(reset) {
		t.Fatalf("status line at 100%% → %+v, want reset %v", r, reset)
	}
}
