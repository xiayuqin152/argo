package tpsmeter

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

// Fixed token-stream fixtures: hand-written transcript lines with fixed times
// and counters, read through the real RateScanner into the Meter.

var t0 = time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)

func at(sec float64) time.Time { return t0.Add(time.Duration(sec * float64(time.Second))) }

func ts(sec float64) string { return at(sec).Format(time.RFC3339Nano) }

type line map[string]any

func user(sec float64) line {
	return line{"type": "user", "timestamp": ts(sec), "cwd": "/work/a",
		"message": line{"role": "user", "content": []any{line{"type": "tool_result", "content": strings.Repeat("x", 64)}}}}
}

func assistant(sec float64, id, model string, output, cacheRead int64) line {
	return line{"type": "assistant", "timestamp": ts(sec), "cwd": "/work/a", "requestId": "req-" + id,
		"message": line{"id": id, "model": model, "usage": line{
			"input_tokens": 10, "output_tokens": output, "cache_read_input_tokens": cacheRead, "cache_creation_input_tokens": 7}}}
}

func stop(sec float64) line {
	return line{"type": "system", "subtype": "turn_duration", "timestamp": ts(sec), "durationMs": 1}
}

func codex(sec float64, typ string, payload line) line {
	return line{"timestamp": ts(sec), "type": typ, "payload": payload}
}

func write(t *testing.T, path string, lines ...line) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, l := range lines {
		b, err := json.Marshal(l)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
	}
}

// feed reads path from offset 0 into m as of now.
func feed(t *testing.T, m *Meter, engine, path string, now time.Time) {
	t.Helper()
	events, err := providers.NewRateScanner(engine, path, 0).Read()
	if err != nil {
		t.Fatal(err)
	}
	m.Apply(path, engine, engine, events, now)
}

func transcript(t *testing.T, name string, lines ...line) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	write(t, path, lines...)
	return path
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func wantRate(t *testing.T, m *Meter, now time.Time, rate, estimated float64, inFlight int) {
	t.Helper()
	got := m.Rate(now)
	if !near(got.Rate, rate) || !near(got.Estimated, estimated) || got.InFlight != inFlight {
		t.Fatalf("Rate(%v) = %+v, want rate %v estimated %v inFlight %d", now.Sub(t0), got, rate, estimated, inFlight)
	}
}

// F1: one call dispatched at 0 and completed at 10 with 1000 output tokens
// and 50000 cache reads is 100 t/s over the window ending at 10. Input and
// cache never count.
func TestSingleCallOutputOnly(t *testing.T) {
	m := NewMeter()
	feed(t, m, "claude", transcript(t, "a.jsonl", user(0), assistant(10, "m1", "claude-opus-5-5", 1000, 50000)), at(10))
	wantRate(t, m, at(10), 100, 0, 0)
}

// F2: concurrent calls add up: A 1000 over [0,10], B 500 over [5,10].
func TestConcurrentCallsAdd(t *testing.T) {
	m := NewMeter()
	feed(t, m, "claude", transcript(t, "a.jsonl", user(0), assistant(10, "a", "claude-opus-5-5", 1000, 0)), at(10))
	feed(t, m, "claude", transcript(t, "b.jsonl", user(5), assistant(10, "b", "claude-opus-5-5", 500, 0)), at(10))
	wantRate(t, m, at(10), 150, 0, 0)
	// Spread evenly: at 5 only half of A's interval has passed.
	wantRate(t, m, at(5), 50, 0, 0)
}

// F3: kiro writes one reply as several lines with one message.id whose
// output grows (0, 0, 600). The call is the maximum, 600, over dispatch →
// last line, [0,12]: 50 t/s at 12. Neither "first line wins" (0) nor "delta
// since the previous line" (600 over [11.5,12], a 600 t/s spike) passes.
func TestKiroSplitLinesTakeMaximum(t *testing.T) {
	m := NewMeter()
	feed(t, m, "claude", transcript(t, "k.jsonl", user(0),
		assistant(11, "k1", "kiro/claude-opus-5-5", 0, 0),
		assistant(11.5, "k1", "kiro/claude-opus-5-5", 0, 0),
		assistant(12, "k1", "kiro/claude-opus-5-5", 600, 0)), at(12))
	r := m.requests[requestKey{"claude", "k1", 0}]
	if r == nil || r.Output != 600 || !r.Start.Equal(at(0)) || !r.End.Equal(at(12)) || r.StartEstimated {
		t.Fatalf("request = %+v", r)
	}
	wantRate(t, m, at(12), 50, 0, 0)
	if h := m.History(at(0), at(12), time.Second, DimNone, nil); !near(h.Total[11], 50) || !near(h.Total[0], 50) {
		t.Fatalf("history total %v", h.Total)
	}
}

// While the first kiro lines (output 0) are the newest, the call is still
// being generated: it is in flight (estimated), not a finished 0.
func TestKiroZeroLinesAreInFlight(t *testing.T) {
	m := NewMeter()
	feed(t, m, "claude", transcript(t, "speed.jsonl", user(-200), assistant(-100, "s", "kiro/claude-opus-5-5", 2000, 0)), at(0))
	pending := assistant(5, "k1", "kiro/claude-opus-5-5", 0, 0)
	path := transcript(t, "k.jsonl", user(0), pending)
	feed(t, m, "claude", path, at(10))
	wantRate(t, m, at(10), 0, 20, 1)
	feed(t, m, "claude", transcript(t, "fork.jsonl", user(0), pending), at(10))
	wantRate(t, m, at(10), 0, 20, 1)
	m.Drop(path)
	wantRate(t, m, at(10), 0, 20, 1)
}

// F4: one call is counted once — across transcripts (a fork copied it),
// across Codex's token_usage_record and the token_count repeating it, and
// with reasoning tokens already inside output_tokens.
func TestDuplicatesCountOnce(t *testing.T) {
	m := NewMeter()
	feed(t, m, "claude", transcript(t, "a.jsonl", user(0), assistant(10, "same", "claude-opus-5-5", 1000, 0)), at(10))
	feed(t, m, "claude", transcript(t, "fork.jsonl", user(0), assistant(10, "same", "claude-opus-5-5", 1000, 0)), at(10))
	wantRate(t, m, at(10), 100, 0, 0)

	m = NewMeter()
	usage := func(out, reasoning, total int64) (line, line) {
		return line{"input_tokens": 5000, "cached_input_tokens": 4000, "output_tokens": out, "reasoning_output_tokens": reasoning, "total_tokens": 5000 + out},
			line{"total_tokens": total}
	}
	u1, th1 := usage(300, 200, 5300)
	u2, th2 := usage(200, 0, 10500)
	path := transcript(t, "rollout.jsonl",
		codex(0, "turn_context", line{"model": "gpt-6.1", "cwd": "/work/b", "turn_id": "t1"}),
		codex(0, "event_msg", line{"type": "task_started", "turn_id": "t1"}),
		codex(6, "token_usage_record", line{"response_id": "r1", "turn_id": "t1", "usage": u1, "thread_token_usage": th1}),
		codex(6, "token_usage_record", line{"response_id": "r1", "turn_id": "t1", "usage": u1, "thread_token_usage": th1}),
		codex(7, "response_item", line{"type": "function_call_output", "call_id": "c", "output": "ok"}),
		codex(7, "event_msg", line{"type": "token_count", "info": line{"last_token_usage": u1, "total_token_usage": th1}}),
		// Old Codex order: token_count before its record.
		codex(9.999, "event_msg", line{"type": "token_count", "info": line{"last_token_usage": u2, "total_token_usage": th2}}),
		codex(10, "token_usage_record", line{"response_id": "r2", "turn_id": "t1", "usage": u2, "thread_token_usage": th2}),
		codex(11, "event_msg", line{"type": "task_complete", "turn_id": "t1"}),
		// The next turn repeats the last token_count before its first call.
		codex(300, "event_msg", line{"type": "task_started", "turn_id": "t2"}),
		codex(301, "event_msg", line{"type": "token_count", "info": line{"last_token_usage": u2, "total_token_usage": th2}}),
	)
	feed(t, m, "codex", path, at(301))
	r1 := m.requests[requestKey{"codex", "r1", 0}]
	r2 := m.requests[requestKey{"codex", "r2", 0}]
	if m.Len() != 2 || r1 == nil || r2 == nil || r1.Output != 300 || r2.Output != 200 || !r2.End.Equal(at(10)) {
		t.Fatalf("requests: %d %+v %+v", m.Len(), r1, r2)
	}
	// r1: 300 over [0,6], r2: 200 over [7,10].
	wantRate(t, m, at(10), 50, 0, 0)
}

func TestCodexForkWithLateResponseID(t *testing.T) {
	m := NewMeter()
	total := line{"total_tokens": 800}
	record := codex(10, "token_usage_record", line{"response_id": "shared", "turn_id": "t",
		"thread_token_usage": total, "usage": line{"input_tokens": 500, "cached_input_tokens": 400,
			"cache_write_input_tokens": 30, "output_tokens": 300, "total_tokens": 800}})
	start := codex(0, "event_msg", line{"type": "task_started", "turn_id": "t"})
	first := transcript(t, "first.jsonl", start, record)
	feed(t, m, "codex", first, at(11))
	// The fork sees a total-only snapshot first. The following response id
	// must remove that temporary identity even though another file owns it.
	snapshot := codex(9, "event_msg", line{"type": "token_count", "turn_id": "t",
		"info": line{"last_token_usage": total, "total_token_usage": total}})
	fork := transcript(t, "fork.jsonl", start, snapshot, record, snapshot,
		codex(11, "event_msg", line{"type": "task_complete", "turn_id": "t", "time_to_first_token_ms": 2000}))
	feed(t, m, "codex", fork, at(11))
	key := requestKey{scope: "codex", id: "shared"}
	if m.Len() != 1 || m.requests[key] == nil || m.requests[key].TTFTKnown {
		t.Fatalf("owner changed or duplicate counted: %+v", m.requests)
	}
	m.Drop(first)
	r := m.requests[key]
	if m.Len() != 1 || r == nil || r.Source != fork || r.Input != 70 || r.Output != 300 ||
		r.CacheRead != 400 || r.CacheWrite != 30 || !r.TTFTKnown || !r.Start.Equal(at(2)) {
		t.Fatalf("surviving Codex call: %+v", r)
	}
	m.Prune(at(11).Add(Retention))
	if m.Len() != 0 || len(m.sources[fork].totals) != 0 {
		t.Fatalf("expired call retained: %+v, totals=%v", m.requests, m.sources[fork].totals)
	}
}

// Old Codex rollouts have only token_count; the cumulative total keeps a
// repeated snapshot from counting again.
func TestCodexTokenCountOnly(t *testing.T) {
	m := NewMeter()
	u := line{"input_tokens": 100, "output_tokens": 400, "total_tokens": 500}
	tot := line{"total_tokens": 500}
	feed(t, m, "codex", transcript(t, "old.jsonl",
		codex(0, "event_msg", line{"type": "user_message", "message": "hi"}),
		codex(4, "event_msg", line{"type": "token_count", "info": line{"last_token_usage": u, "total_token_usage": tot}}),
		codex(4.5, "event_msg", line{"type": "token_count", "info": line{"last_token_usage": u, "total_token_usage": tot}}),
	), at(10))
	wantRate(t, m, at(10), 40, 0, 0)
}

// F5: 10 s after the last completion, with the turn ended, the rate is
// exactly 0 — no decay tail, no stale call waiting. The user line after the
// reply (an interrupt notice, a hook's feedback) waits for nothing once the
// turn has ended.
func TestIdleIsExactlyZero(t *testing.T) {
	m := NewMeter()
	feed(t, m, "claude", transcript(t, "a.jsonl", user(0), assistant(10, "a", "claude-opus-5-5", 1000, 0), user(10.1), stop(10.2)), at(20))
	if got := m.Rate(at(20)); got.Rate != 0 || got.Estimated != 0 || got.InFlight != 0 {
		t.Fatalf("idle: %+v", got)
	}
	if got := m.Rate(at(19.9)); got.Rate <= 0 {
		t.Fatalf("just before idle: %+v", got)
	}
}

// F6: a running call is estimated at its model's duration-weighted speed
// (Σ 6000 ÷ Σ 100 s = 60 t/s). The estimate is reported apart from the
// completed rate and the completed curve (FT162-01: the bar reads completed
// output only, the curve draws the estimate dashed). Once the record arrives
// (500 over [0,8]) the same instant is recomputed and the estimate is gone.
func TestInFlightEstimateThenRewrite(t *testing.T) {
	m := NewMeter()
	feed(t, m, "claude", transcript(t, "speed.jsonl",
		user(-300), assistant(-250, "s1", "claude-opus-5-5", 2000, 0),
		user(-250), assistant(-200, "s2", "claude-opus-5-5", 4000, 0)), at(0))
	path := transcript(t, "live.jsonl", user(0))
	feed(t, m, "claude", path, at(10))
	wantRate(t, m, at(10), 0, 60, 1)
	h := m.History(at(0), at(10), time.Second, DimNone, nil)
	if h.EstimatedFrom == nil || !h.EstimatedFrom.Equal(at(0)) || h.Total[9] != 0 || !near(h.Estimated[9], 60) {
		t.Fatalf("estimated history: %+v", h)
	}

	write(t, path, assistant(8, "live", "claude-opus-5-5", 500, 0))
	m.Drop(path) // re-read the whole file, as after a reset
	feed(t, m, "claude", path, at(10))
	wantRate(t, m, at(10), 50, 0, 0)
	if h := m.History(at(0), at(10), time.Second, DimNone, nil); h.EstimatedFrom != nil || h.Estimated != nil || !near(h.Total[0], 62.5) || h.Total[9] != 0 {
		t.Fatalf("rewritten history: %+v", h)
	}
}

// FT162-01: an unfinished call is estimated only up to its model's P90
// duration of the last 10 minutes (30 s without samples). Past that it is
// counted as stalled, not drawn at the normal speed: an upstream that hangs
// makes the curve drop. Past stallMax it is dropped (an interrupted session).
func TestHungCallStopsEstimating(t *testing.T) {
	var lines []line
	start := -500.0
	for i := 1; i <= 10; i++ { // durations 10…100 s at 60 t/s: P90 = 90 s
		d := float64(10 * i)
		lines = append(lines, user(start), assistant(start+d, fmt.Sprintf("s%d", i), "claude-opus-5-5", int64(60*d), 0))
		start += d
	}
	for _, tc := range []struct {
		name              string
		history           []line
		at                float64
		estimated         float64
		inFlight, stalled int
		stalledAfter      float64
	}{
		{"within P90", lines, 90, 60, 1, 0, 0},
		{"past P90", lines, 91, 0, 0, 1, 90},
		{"no samples, within 30 s", nil, 30, 0, 1, 0, 0},
		{"no samples, past 30 s", nil, 31, 0, 0, 1, 30},
		{"past stallMax", lines, 601, 0, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewMeter()
			if tc.history != nil {
				feed(t, m, "claude", transcript(t, "speed.jsonl", tc.history...), at(tc.at))
			}
			feed(t, m, "claude", transcript(t, "live.jsonl", user(0)), at(0))
			got := m.Rate(at(tc.at))
			if got.Rate != 0 || !near(got.Estimated, tc.estimated) || got.InFlight != tc.inFlight || got.Stalled != tc.stalled || got.StalledAfter != tc.stalledAfter {
				t.Fatalf("Rate = %+v", got)
			}
			h := m.History(at(tc.at-20), at(tc.at), time.Second, DimNone, nil)
			// The last bucket starts at now, so the one before holds the estimate.
			if last := h.Estimated; tc.inFlight == 0 && last != nil || tc.inFlight > 0 && (last == nil || !near(last[len(last)-2], tc.estimated)) {
				t.Fatalf("estimated curve: %v", last)
			}
		})
	}
}

// FT162-02: per Agent lines name the managed Agent (a duplicate name gets a
// short run id) and carry its run; sessions Argo did not start are named by
// CLI and the cwd's last two elements, so two checkouts called main stay
// apart.
func TestAgentLinesUseAgentNames(t *testing.T) {
	m := NewMeter()
	call := func(file, cwd, id string, out int64) string {
		u, a := user(0), assistant(10, id, "claude-opus-5-5", out, 0)
		u["cwd"], a["cwd"] = cwd, cwd
		path := transcript(t, file, u, a)
		m.Apply(path, "claude", "Claude Code", mustRead(t, path), at(10))
		return path
	}
	lead := call("lead.jsonl", "/work/ws", "a", 5000)
	worker := call("worker.jsonl", "/work/ws", "b", 4000)
	call("ext1.jsonl", "/work/ws/repos/loom/main", "c", 3000)
	call("ext2.jsonl", "/work/ws/repos/argo/main", "d", 2000)
	agents := func(path string) (string, string, bool) {
		switch path {
		case lead:
			return "Lead", "run-lead-1234", true
		case worker:
			return "Lead", "run-work-5678", true
		}
		return "", "", false
	}
	h := m.History(at(0), at(10), 10*time.Second, DimAgent, agents)
	var got []string
	for _, l := range h.Lines {
		got = append(got, l.Key+"|"+l.Run)
	}
	want := []string{"Lead (1234)|run-lead-1234", "Lead (5678)|run-work-5678", "Claude Code · loom/main|", "Claude Code · argo/main|"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("lines %v, want %v", got, want)
	}
}

func mustRead(t *testing.T, path string) []providers.RateEvent {
	t.Helper()
	ev, err := providers.NewRateScanner("claude", path, 0).Read()
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

// F7: a call whose dispatch point is more than 600 s back has no known start:
// its duration is output ÷ the model's measured speed — never a constant.
func TestMissingStartUsesModelSpeed(t *testing.T) {
	m := NewMeter()
	feed(t, m, "claude", transcript(t, "speed.jsonl", user(-100), assistant(-80, "s", "claude-haiku-5-5", 2500, 0)), at(0))
	feed(t, m, "claude", transcript(t, "resumed.jsonl", user(-700), assistant(0, "r", "claude-haiku-5-5", 1250, 0)), at(0))
	r := m.requests[requestKey{"claude", "r", 0}]
	if r == nil || !r.StartEstimated || !r.Start.Equal(at(-10)) {
		t.Fatalf("estimated start: %+v", r)
	}
	// A call with no dispatch point at all, and no speed for any model yet,
	// is a point at its completion.
	m = NewMeter()
	feed(t, m, "claude", transcript(t, "bare.jsonl", assistant(5, "b", "claude-haiku-5-5", 700, 0)), at(5))
	if r := m.requests[requestKey{"claude", "b", 0}]; r == nil || !r.StartEstimated || !r.Start.Equal(r.End) {
		t.Fatalf("no speed: %+v", r)
	}
	wantRate(t, m, at(5), 70, 0, 0)
}

// F8: a time later than now by more than 5 s is clamped to now; a record
// without a time is dropped, not placed at the read time.
func TestFutureAndMissingTimestamps(t *testing.T) {
	m := NewMeter()
	noTime := assistant(0, "nt", "claude-opus-5-5", 999, 0)
	delete(noTime, "timestamp")
	feed(t, m, "claude", transcript(t, "a.jsonl", user(0), noTime, assistant(3600, "f", "claude-opus-5-5", 1000, 0)), at(10))
	if m.requests[requestKey{"claude", "nt", 0}] != nil {
		t.Fatal("record without a time was counted")
	}
	if r := m.requests[requestKey{"claude", "f", 0}]; r == nil || !r.End.Equal(at(10)) {
		t.Fatalf("future record: %+v", r)
	}
	wantRate(t, m, at(10), 100, 0, 0)
}

// F9: generation speed is weighted by duration: 100 tokens in 1 s and 1000
// in 100 s are 1100/101 t/s, not the mean of 100 and 10.
func TestSpeedIsDurationWeighted(t *testing.T) {
	m := NewMeter()
	feed(t, m, "claude", transcript(t, "a.jsonl",
		user(0), assistant(1, "a", "claude-sonnet-5-5", 100, 0),
		user(10), assistant(110, "b", "claude-sonnet-5-5", 1000, 0)), at(120))
	h := m.History(at(0), at(120), 10*time.Second, DimModel, nil)
	if len(h.Speeds) != 1 || h.Speeds[0].Rate != round1(1100.0/101) || h.Speeds[0].Requests != 2 || !h.Speeds[0].IncludesTTFT {
		t.Fatalf("speeds: %+v", h.Speeds)
	}
	if got := m.speed("claude-sonnet-5-5", at(120)); !near(got, 1100.0/101) {
		t.Fatalf("speed = %v", got)
	}
}

// Codex's task_complete reports the turn's time to first token; it moves the
// turn's first call's start, and only that call's.
func TestCodexTTFTMovesFirstCallStart(t *testing.T) {
	m := NewMeter()
	u := func(out, total int64) line { return line{"output_tokens": out, "total_tokens": total} }
	feed(t, m, "codex", transcript(t, "r.jsonl",
		codex(0, "turn_context", line{"model": "gpt-6.1", "turn_id": "t1"}),
		codex(0, "event_msg", line{"type": "task_started", "turn_id": "t1"}),
		codex(10, "token_usage_record", line{"response_id": "a", "turn_id": "t1", "usage": u(800, 1000), "thread_token_usage": u(800, 1000)}),
		codex(12, "response_item", line{"type": "custom_tool_call_output", "output": "x"}),
		codex(20, "token_usage_record", line{"response_id": "b", "turn_id": "t1", "usage": u(400, 2000), "thread_token_usage": u(400, 2000)}),
		codex(21, "event_msg", line{"type": "task_complete", "turn_id": "t1", "time_to_first_token_ms": 2000}),
	), at(30))
	a := m.requests[requestKey{"codex", "a", 0}]
	b := m.requests[requestKey{"codex", "b", 0}]
	if a == nil || b == nil || !a.Start.Equal(at(2)) || !a.TTFTKnown || !b.Start.Equal(at(12)) || b.TTFTKnown {
		t.Fatalf("a %+v b %+v", a, b)
	}
}

// The history's buckets integrate to the calls' output, and lines split it.
func TestHistoryIntegratesToOutput(t *testing.T) {
	m := NewMeter()
	feed(t, m, "claude", transcript(t, "a.jsonl", user(0), assistant(25, "a", "claude-opus-5-5", 1000, 0)), at(60))
	feed(t, m, "codex", transcript(t, "r.jsonl",
		codex(0, "turn_context", line{"model": "gpt-6.1"}),
		codex(3, "event_msg", line{"type": "user_message"}),
		codex(13, "token_usage_record", line{"response_id": "x", "usage": line{"output_tokens": 300}}),
	), at(60))
	h := m.History(at(0), at(60), 10*time.Second, DimCLI, nil)
	var sum float64
	for _, v := range h.Total {
		sum += v * h.Step
	}
	if !near(sum, 1300) || len(h.Lines) != 2 || h.Lines[0].Key != "claude" || h.Stats.Output != 1300 || h.Stats.Requests != 2 {
		t.Fatalf("history: sum %v %+v", sum, h)
	}
	// Peak 10 s window: [3,13] holds 400 of the Claude call and Codex's 300.
	if h.Stats.Peak != 70 || h.Stats.BusyAverage != round1(1300.0/25) {
		t.Fatalf("stats: %+v", h.Stats)
	}
}

// U162 usage series: every call adds its whole native counters to the bucket
// its completion falls in, while Total still spreads output over the call's
// duration for the rate. Codex's two record kinds count one call once, and
// its task_complete time to first token is kept; Claude has none.
func TestHistoryUsageCounters(t *testing.T) {
	m := NewMeter()
	feed(t, m, "claude", transcript(t, "a.jsonl", user(0), assistant(10, "a", "claude-opus-5-5", 1000, 50000)), at(20))
	u := func(out, total int64) line {
		return line{"input_tokens": 5000, "cached_input_tokens": 4000, "cache_write_input_tokens": 30, "output_tokens": out, "total_tokens": total}
	}
	feed(t, m, "codex", transcript(t, "r.jsonl",
		codex(0, "turn_context", line{"model": "gpt-6.1", "turn_id": "t1"}),
		codex(0, "event_msg", line{"type": "task_started", "turn_id": "t1"}),
		codex(15, "token_usage_record", line{"response_id": "x", "turn_id": "t1", "usage": u(300, 5300), "thread_token_usage": line{"total_tokens": 5300}}),
		codex(15, "event_msg", line{"type": "token_count", "info": line{"last_token_usage": u(300, 5300), "total_token_usage": line{"total_tokens": 5300}}}),
		codex(16, "event_msg", line{"type": "task_complete", "turn_id": "t1", "time_to_first_token_ms": 2000}),
	), at(20))
	h := m.History(at(0), at(20), 10*time.Second, DimNone, nil)
	if h.Usage == nil || len(h.Usage.Input) != 3 {
		t.Fatalf("usage: %+v", h.Usage)
	}
	// Claude completes at 10 (bucket 1), Codex at 15 (bucket 1 too).
	if h.Usage.Input[1] != 980 || h.Usage.Output[1] != 1300 || h.Usage.CacheRead[1] != 54000 || h.Usage.CacheWrite[1] != 37 || h.Usage.Requests[1] != 2 {
		t.Fatalf("bucket 1: %+v", h.Usage)
	}
	// Only one of the two calls carries a native first-token time.
	if h.Usage.TTFT[1] != 2000 || h.Usage.TTFTRequests[1] != 1 || h.Usage.TTFTRequests[0] != 0 {
		t.Fatalf("ttft: %+v", h.Usage)
	}
	// The output rate is untouched and still spreads over each call's
	// duration: Claude 1000 over [0,10] is bucket 0's 100 t/s; Codex 300
	// over [2,15] adds 18.5 to bucket 0 and 11.5 to bucket 1.
	if !near(h.Total[0], 118.5) || !near(h.Total[1], 11.5) {
		t.Fatalf("total: %v", h.Total)
	}
}

// The usage series counts a call outside the range not at all, and the last
// bucket holds a completion exactly at now.
func TestHistoryUsageRangeEdges(t *testing.T) {
	m := NewMeter()
	feed(t, m, "claude", transcript(t, "a.jsonl",
		user(-10), assistant(-1, "old", "claude-opus-5-5", 100, 0),
		user(0), assistant(60, "now", "claude-opus-5-5", 200, 10)), at(60))
	h := m.History(at(0), at(60), time.Minute, DimNone, nil)
	if len(h.Usage.Output) != 2 || h.Usage.Output[0] != 0 || h.Usage.Output[1] != 200 || h.Usage.Requests[1] != 1 {
		t.Fatalf("usage: %+v", h.Usage)
	}
}

func TestPruneDropsOldCalls(t *testing.T) {
	m := NewMeter()
	feed(t, m, "claude", transcript(t, "a.jsonl", user(0), assistant(10, "a", "claude-opus-5-5", 1000, 0)), at(10))
	m.Prune(at(10).Add(Retention))
	if m.Len() != 1 {
		t.Fatal("pruned too early")
	}
	m.Prune(at(11).Add(Retention))
	if m.Len() != 0 {
		t.Fatal("not pruned")
	}
}

func TestPrunePromotesOnlySurvivingCopies(t *testing.T) {
	m := NewMeter()
	first := transcript(t, "a.jsonl", user(0), assistant(10, "shared", "A", 100, 0))
	removed := transcript(t, "b.jsonl", user(0), assistant(12, "shared", "A", 120, 0))
	last := transcript(t, "c.jsonl", user(0), assistant(13, "shared", "A", 130, 0))
	for _, path := range []string{first, removed, last} {
		feed(t, m, "claude", path, at(13))
	}
	m.Drop(removed)
	m.Prune(at(11).Add(Retention))
	if r := m.requests[requestKey{"claude", "shared", 0}]; m.Len() != 1 || r == nil || r.Source != last || r.Output != 130 {
		t.Fatalf("survivor after owner's expiry: %+v", r)
	}
	m.Drop(last)
	if m.Len() != 0 {
		t.Fatalf("removed copy reappeared: %+v", m.requests)
	}
}

// FT21-01: per transcript, the latest call's model and the measured speed;
// calls outside the window are left out.
func TestSourcesPerTranscript(t *testing.T) {
	m := NewMeter()
	a := transcript(t, "a.jsonl",
		user(0), assistant(10, "old", "model-old", 900, 0), // ends before the window
		user(100), assistant(110, "a1", "model-a", 1000, 0),
		user(120), assistant(140, "a2", "model-b", 1000, 0))
	b := transcript(t, "b.jsonl", user(130), assistant(135, "b1", "model-c", 250, 0))
	feed(t, m, "claude", a, at(140))
	feed(t, m, "claude", b, at(140))
	got := m.Sources(at(50), at(140))
	want := map[string]SourceStat{
		a: {Source: a, Model: "model-b", ModelAt: at(140), Output: 2000, Seconds: 30, Requests: 2},
		b: {Source: b, Model: "model-c", ModelAt: at(135), Output: 250, Seconds: 5, Requests: 1},
	}
	if len(got) != len(want) {
		t.Fatalf("sources = %+v", got)
	}
	for _, s := range got {
		w := want[s.Source]
		if s.Model != w.Model || !s.ModelAt.Equal(w.ModelAt) || s.Output != w.Output || !near(s.Seconds, w.Seconds) || s.Requests != w.Requests {
			t.Fatalf("%s = %+v, want %+v", filepath.Base(s.Source), s, w)
		}
	}
}

func TestSpeedZeroAllocAndParityWithModels(t *testing.T) {
	m := NewMeter()
	feed(t, m, "claude", transcript(t, "a.jsonl",
		user(0), assistant(2, "a1", "model-a", 200, 0),
		user(10), assistant(20, "a2", "model-a", 500, 0),
		user(30), assistant(35, "b1", "model-b", 1000, 0),
	), at(40))
	// Estimated request must be excluded from both speed and models.
	m.add(&Request{
		key: requestKey{scope: "claude", id: "est"}, Source: "est", Model: "model-a",
		Start: at(20), End: at(30), UsageCounters: providers.UsageCounters{Output: 9999}, StartEstimated: true,
	})

	now := at(40)
	stats := m.models(now)
	for _, model := range []string{"model-a", "model-b", "unknown-model", ""} {
		got := m.speed(model, now)
		want := stats.speed(model)
		if !near(got, want) {
			t.Fatalf("speed(%q) = %v, want %v", model, got, want)
		}
	}
	if allocs := testing.AllocsPerRun(100, func() {
		if m.speed("model-a", now) <= 0 {
			t.Fatal("speed <= 0")
		}
	}); allocs != 0 {
		t.Fatalf("m.speed allocs = %v, want 0", allocs)
	}
}

func TestPruneClearsStaleOpenAndRunningSkipsModels(t *testing.T) {
	m := NewMeter()
	feed(t, m, "claude", transcript(t, "hist.jsonl",
		user(0), assistant(10, "h1", "claude-opus-5-5", 1000, 0)), at(10))

	now := at(1000)
	m.sources["stale"] = &source{
		cli:  "claude",
		open: &pending{start: now.Add(-stallMax - time.Second), model: "claude-opus-5-5"},
	}
	m.sources["boundary"] = &source{
		cli:  "claude",
		open: &pending{start: now.Add(-stallMax), model: "claude-opus-5-5"},
	}
	m.sources["future"] = &source{
		cli:  "claude",
		open: &pending{start: now.Add(2 * time.Second), model: "claude-opus-5-5"},
	}

	// Only stale + future open entries: running(now) must skip models(now) (zero allocs).
	delete(m.sources, "boundary")
	if allocs := testing.AllocsPerRun(50, func() {
		running, stats := m.running(now)
		if len(running) != 0 || stats.byModel != nil {
			t.Fatalf("running with only stale/future open = %+v, %+v", running, stats)
		}
	}); allocs != 0 {
		t.Fatalf("running(now) with only stale open allocated %v times, want 0", allocs)
	}

	// Restore boundary entry and verify Prune clears only > stallMax.
	m.sources["boundary"] = &source{
		cli:  "claude",
		open: &pending{start: now.Add(-stallMax), model: "claude-opus-5-5"},
	}
	m.Prune(now)
	if m.sources["stale"].open != nil {
		t.Fatal("Prune did not clear open call older than stallMax")
	}
	if m.sources["boundary"].open == nil {
		t.Fatal("Prune cleared open call at exact stallMax")
	}
	if m.sources["future"].open == nil {
		t.Fatal("Prune cleared future-started open call")
	}
}

func TestSpreadEdgeCases(t *testing.T) {
	step := 10 * time.Second
	start := at(100)
	refSpread := func(n int, a, b time.Time, output float64) []float64 {
		out := make([]float64, n)
		if output == 0 || n == 0 {
			return out
		}
		if !b.After(a) {
			if i := int(b.Sub(start) / step); !b.Before(start) && i < n {
				out[i] += output
			}
			return out
		}
		dur := b.Sub(a).Seconds()
		for i := 0; i < n; i++ {
			lo := start.Add(time.Duration(i) * step)
			if v := output * overlap(a, b, lo, lo.Add(step)) / dur; v > 0 {
				out[i] += v
			}
		}
		return out
	}

	cases := []struct {
		name   string
		n      int
		a, b   time.Time
		output float64
	}{
		{"empty_buckets", 0, at(100), at(110), 100},
		{"zero_output", 5, at(100), at(150), 0},
		{"before_start_gt_step", 5, at(70), at(85), 100},
		{"before_start_within_step", 5, at(92), at(99), 100},
		{"after_end", 5, at(150), at(170), 100},
		{"single_bucket_first_eq_last", 5, at(112), at(118), 60},
		{"adjacent_buckets_first_plus_1_eq_last", 5, at(115), at(125), 100},
		{"interior_buckets", 5, at(105), at(145), 400},
		{"spanning_both_edges", 5, at(80), at(180), 1000},
		{"exact_bucket_boundary", 5, at(110), at(120), 100},
		{"zero_duration_point", 5, at(120), at(120), 50},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := refSpread(tc.n, tc.a, tc.b, tc.output)
			gotTotal := make([]float64, tc.n)
			gotLine := make([]float64, tc.n)
			spread(gotTotal, gotLine, start, step, tc.a, tc.b, tc.output)
			gotNoLine := make([]float64, tc.n)
			spread(gotNoLine, nil, start, step, tc.a, tc.b, tc.output)
			for i := 0; i < tc.n; i++ {
				if !near(gotTotal[i], want[i]) || !near(gotLine[i], want[i]) || !near(gotNoLine[i], want[i]) {
					t.Fatalf("bucket %d: total=%v line=%v noLine=%v, want=%v", i, gotTotal[i], gotLine[i], gotNoLine[i], want[i])
				}
			}
		})
	}
}

func TestHistoryShortRangeMatchesRateAndNonNilEmptySlices(t *testing.T) {
	m := NewMeter()
	// Call completed at t=94, which is before since=96 but inside (now-10s, now] = (90, 100].
	feed(t, m, "claude", transcript(t, "a.jsonl",
		user(90), assistant(94, "c1", "claude-opus-5-5", 400, 0)), at(100))

	now := at(100)
	want := m.Rate(now)
	want.Rate, want.Estimated = round1(want.Rate), round1(want.Estimated)
	h := m.history(at(96), now, time.Second, DimNone, nil, true)
	if h.Rate != want {
		t.Fatalf("history Rate = %+v, want %+v", h.Rate, want)
	}
	// No call completed in [96, 100], yet JSON slices must stay non-nil [].
	if h.Lines == nil || len(h.Lines) != 0 {
		t.Fatalf("h.Lines = %#v, want non-nil empty slice", h.Lines)
	}
	if h.Speeds == nil || len(h.Speeds) != 0 {
		t.Fatalf("h.Speeds = %#v, want non-nil empty slice", h.Speeds)
	}
	if h.ByModel == nil || *h.ByModel == nil || len(*h.ByModel) != 0 {
		t.Fatalf("h.ByModel = %#v, want non-nil pointer to non-nil empty slice", h.ByModel)
	}
}

func TestHistoryFutureSinceAndNonPositiveStep(t *testing.T) {
	m := NewMeter()
	feed(t, m, "claude", transcript(t, "a.jsonl",
		user(50), assistant(59, "c1", "claude-opus-5-5", 900, 0)), at(59))

	now := at(59)
	cases := []struct {
		name string
		from time.Time
		step time.Duration
	}{
		{"future_2s_across_60s_boundary_step1s", now.Add(2 * time.Second), time.Second},
		{"future_2s_across_60s_boundary_step10s", now.Add(2 * time.Second), 10 * time.Second},
		{"future_2s_across_60s_boundary_step60s", now.Add(2 * time.Second), time.Minute},
		{"future_1h_step1s", now.Add(time.Hour), time.Second},
		{"future_1h_step10s", now.Add(time.Hour), 10 * time.Second},
		{"future_1h_step60s", now.Add(time.Hour), time.Minute},
		{"non_positive_step", now.Add(5 * time.Second), 0},
		{"negative_step", now.Add(-5 * time.Second), -time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := m.history(tc.from, now, tc.step, DimModel, nil, true)
			wantStep := tc.step
			if wantStep <= 0 {
				wantStep = time.Second
			}
			wantStart := now.Truncate(wantStep)
			if tc.from.Before(now) {
				wantStart = tc.from.Truncate(wantStep)
			}
			if !h.Start.Equal(wantStart) {
				t.Fatalf("Start = %v, want %v", h.Start, wantStart)
			}
			if tc.from.After(now) {
				if len(h.Total) != 1 || h.Usage == nil || len(h.Usage.Output) != 1 {
					t.Fatalf("future from produced %d buckets, want 1", len(h.Total))
				}
			}
			if h.ByModel == nil {
				t.Fatal("expected non-nil ByModel")
			}
		})
	}
}

func TestCodexLateResponseWithoutTurnID(t *testing.T) {
	m := NewMeter()
	total := line{"total_tokens": 150}
	usage := line{"input_tokens": 100, "output_tokens": 50, "total_tokens": 150}
	path := transcript(t, "rollout.jsonl",
		codex(0, "turn_context", line{"model": "A"}),
		codex(0, "event_msg", line{"type": "task_started", "turn_id": "t"}),
		codex(9, "event_msg", line{"type": "token_count", "turn_id": "t",
			"info": line{"last_token_usage": usage, "total_token_usage": total}}),
		codex(10, "event_msg", line{"type": "thread_settings_applied", "thread_settings": line{"model": "B"}}),
		codex(10, "token_usage_record", line{"response_id": "r", "usage": usage, "thread_token_usage": total}),
		codex(11, "event_msg", line{"type": "task_complete", "turn_id": "t", "time_to_first_token_ms": 2000}))
	feed(t, m, "codex", path, at(11))
	if r := m.requests[requestKey{"codex", "r", 0}]; m.Len() != 1 || r == nil || r.Model != "A" || !r.TTFTKnown || !r.Start.Equal(at(2)) || r.Output != 50 {
		t.Fatalf("lost first-token time during response id assignment: %+v", r)
	}
}

func TestCodexRepeatedSnapshotModel(t *testing.T) {
	usage := line{"input_tokens": 100, "output_tokens": 50, "total_tokens": 150}
	total := line{"total_tokens": 150}
	for _, tc := range []struct{ name, info, want string }{
		{"late_info", "A", "A"},
		{"no_info", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewMeter()
			path := transcript(t, "rollout.jsonl",
				codex(0, "event_msg", line{"type": "task_started", "turn_id": "t"}),
				codex(5, "token_usage_record", line{"response_id": "r", "usage": usage, "thread_token_usage": total}),
				codex(6, "event_msg", line{"type": "token_count", "info": line{"model": tc.info, "last_token_usage": usage, "total_token_usage": total}}),
				codex(7, "event_msg", line{"type": "thread_settings_applied", "thread_settings": line{"model": "B"}}),
				codex(8, "event_msg", line{"type": "task_started", "turn_id": "next"}),
				codex(9, "event_msg", line{"type": "token_count", "info": line{"last_token_usage": usage, "total_token_usage": total}}))
			feed(t, m, "codex", path, at(10))
			if r := m.requests[requestKey{"codex", "r", 0}]; m.Len() != 1 || r == nil || r.Model != tc.want || !r.End.Equal(at(5)) || r.Output != 50 || m.Rate(at(10)).InFlight != 1 {
				t.Fatalf("repeated snapshot, want model %q and original timing: %+v", tc.want, r)
			}
		})
	}
}

func TestCodexSubagentHistoryStart(t *testing.T) {
	count := func(ordinal, output int) line {
		event := codex(5, "event_msg", line{"type": "token_count", "info": line{
			"last_token_usage":  line{"input_tokens": 17 - output, "output_tokens": output},
			"total_token_usage": line{"total_tokens": 17}}})
		event["ordinal"] = ordinal
		return event
	}
	parent := count(2, 7)
	root := transcript(t, "root.jsonl", parent)
	child := transcript(t, "child.jsonl", codex(0, "session_meta", line{
		"id": "child", "model": "B", "cwd": "/child",
		"source":                         line{"subagent": line{"thread_spawn": line{"parent_thread_id": "root"}}},
		"subagent_history_start_ordinal": 10,
	}))
	header, err := os.Stat(child)
	if err != nil {
		t.Fatal(err)
	}
	inherited := codex(1, "turn_context", line{"model": "A", "cwd": "/parent"})
	inherited["ordinal"] = 1
	write(t, child, inherited, parent, codex(5, "token_usage_record", line{"response_id": "inherited", "usage": line{"output_tokens": 9}}),
		count(10, 5))
	// A recent-tail backfill may start at the copied turn_context.
	for _, offset := range []int64{0, header.Size()} {
		m := NewMeter()
		feed(t, m, "codex", root, at(10))
		events, err := providers.NewRateScanner("codex", child, offset).Read()
		if err != nil || len(events) != 1 || events[0].Output != 5 || events[0].Model != "B" || events[0].CWD != "/child" {
			t.Fatalf("child at %d: %+v, err=%v", offset, events, err)
		}
		m.Apply(child, "codex", "codex", events, at(10))
		if h := m.History(at(0), at(10), time.Minute, DimNone, nil); h.Stats.Output != 12 || h.Stats.Requests != 2 {
			t.Fatalf("threads at %d: %+v", offset, h.Stats)
		}
	}
}

func TestCodexCachePair(t *testing.T) {
	for _, first := range []string{"count", "response"} {
		t.Run(first, func(t *testing.T) {
			total := line{"total_tokens": 17}
			// Each source knows a different subset of the same ten input tokens.
			count := codex(5, "event_msg", line{"type": "token_count", "info": line{
				"last_token_usage":  line{"input_tokens": 10, "output_tokens": 7, "cache_write_input_tokens": 2},
				"total_token_usage": total}})
			response := codex(5, "token_usage_record", line{"response_id": "r", "thread_token_usage": total,
				"usage": line{"input_tokens": 10, "output_tokens": 7, "cached_input_tokens": 5}})
			a, b := count, response
			if first == "response" {
				a, b = b, a
			}
			path := transcript(t, "rollout.jsonl", codex(0, "turn_context", line{"model": "A"}),
				codex(1, "event_msg", line{"type": "task_started", "turn_id": "one"}), a)
			m := NewMeter()
			scan := providers.NewRateScanner("codex", path, 0)
			poll := func() {
				t.Helper()
				events, err := scan.Read()
				if err != nil {
					t.Fatal(err)
				}
				m.Apply(path, "codex", "codex", events, at(10))
			}
			poll()
			write(t, path, codex(6, "turn_context", line{"model": "B"}),
				codex(7, "event_msg", line{"type": "task_started", "turn_id": "two"}), b, a, b,
				codex(5, "token_usage_record", line{"response_id": "r", "usage": line{"input_tokens": 10, "output_tokens": 7}}))
			poll()
			cold := NewMeter()
			feed(t, cold, "codex", path, at(10))
			for _, meter := range []*Meter{m, cold} {
				r := meter.requests[requestKey{"codex", "r", 0}]
				if r == nil || meter.Len() != 1 || r.Model != "A" || r.Input != 3 || r.Output != 7 || r.CacheRead != 5 ||
					r.CacheWrite != 2 || !r.End.Equal(at(5)) || meter.Rate(at(10)).InFlight != 1 {
					t.Fatalf("call=%+v rate=%+v", r, meter.Rate(at(10)))
				}
			}
		})
	}
}

func TestCodexCacheReplayKeepsCall(t *testing.T) {
	total := line{"total_tokens": 17}
	count := func(sec float64, usage line) line {
		return codex(sec, "event_msg", line{"type": "token_count", "info": line{
			"last_token_usage": usage, "total_token_usage": total}})
	}
	path := transcript(t, "rollout.jsonl", codex(0, "turn_context", line{"model": "A", "cwd": "/a"}),
		codex(1, "event_msg", line{"type": "task_started"}), count(5, total),
		codex(6, "turn_context", line{"model": "B", "cwd": "/b"}))
	m := NewMeter()
	scan := providers.NewRateScanner("codex", path, 0)
	check := func(want [4]int64, quality providers.UsageQuality) {
		t.Helper()
		events, err := scan.Read()
		if err != nil {
			t.Fatal(err)
		}
		m.Apply(path, "codex", "codex", events, at(14))
		r := m.sources[path].totals[17]
		if r == nil || m.Len() != 1 || r.Model != "A" || r.CWD != "/a" || !r.Start.Equal(at(1)) || !r.End.Equal(at(5)) ||
			r.Quality != quality || [4]int64{r.Input, r.Output, r.CacheRead, r.CacheWrite} != want {
			t.Fatalf("request=%+v want=%v quality=%d", r, want, quality)
		}
	}
	write(t, path, count(7, line{"total_tokens": 17, "cached_input_tokens": 5, "cache_write_input_tokens": 2}))
	check([4]int64{17}, providers.UsageTotalOnly)
	// Response detail links the same call after another dispatch.
	sparse := line{"input_tokens": 10, "output_tokens": 7}
	write(t, path, codex(8, "event_msg", line{"type": "task_started"}),
		codex(9, "token_usage_record", line{"response_id": "r", "thread_token_usage": total, "usage": sparse}))
	check([4]int64{3, 7, 5, 2}, providers.UsageComponents)
	write(t, path, count(10, line{"cached_input_tokens": 0}), count(11, sparse))
	check([4]int64{8, 7, 0, 2}, providers.UsageComponents)
	write(t, path, codex(12, "token_usage_record", line{"response_id": "r", "usage": line{
		"input_tokens": 10, "output_tokens": 7, "cached_input_tokens": 0, "cache_write_input_tokens": 0}}), count(13, total))
	check([4]int64{10, 7, 0, 0}, providers.UsageComponents)
	if p := m.sources[path].open; p == nil || p.model != "B" || !p.start.Equal(at(8)) {
		t.Fatalf("replay replaced the later dispatch: %+v", p)
	}
}

func TestCodexCacheBeforeInputAndCumulativeCorrection(t *testing.T) {
	count := func(sec float64, last, total line) line {
		return codex(sec, "event_msg", line{"type": "token_count", "info": line{
			"last_token_usage": last, "total_token_usage": total}})
	}
	path := transcript(t, "rollout.jsonl", codex(0, "session_meta", line{"id": "root"}))
	header, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// A backfill starts at a turn. The first measured call accounts for
	// the entire thread balance, so later cache deltas have a known base.
	write(t, path, codex(0, "turn_context", line{"model": "A"}),
		count(1, line{"cached_input_tokens": 4, "cache_write_input_tokens": 3}, line{"total_tokens": 23}))
	m := NewMeter()
	scanner := providers.NewRateScanner("codex", path, header.Size())
	poll := func() History {
		t.Helper()
		events, err := scanner.Read()
		if err != nil {
			t.Fatal(err)
		}
		m.Apply(path, "codex", "codex", events, at(10))
		return m.History(at(0), at(10), time.Minute, DimNone, nil)
	}
	if h := poll(); h.Stats.Requests != 0 || h.Usage.Requests[0] != 0 || len(m.Sources(at(0), at(10))) != 0 {
		t.Errorf("pending split counted as a request: %+v", h.Usage)
	}
	last := line{"input_tokens": 10, "output_tokens": 7}
	write(t, path, codex(2, "turn_context", line{"model": "B"}),
		count(3, line{"input_tokens": 16, "output_tokens": 7}, line{"total_tokens": 23}),
		count(4, last, line{"total_tokens": 40, "cached_input_tokens": 9, "cache_write_input_tokens": 5}))
	check := func(input, read int64) {
		t.Helper()
		h := poll()
		a, b := m.sources[path].totals[23], m.sources[path].totals[40]
		if h.Stats.Requests != 2 || h.Usage.Requests[0] != 2 || a == nil || a.Model != "A" || a.Input != 9 ||
			a.CacheRead != 4 || a.CacheWrite != 3 || b == nil || b.Model != "B" || b.Input != input || b.CacheRead != read || b.CacheWrite != 2 {
			t.Fatalf("usage=%+v A=%+v B=%+v", h.Usage, a, b)
		}
	}
	check(3, 5)
	// The thread retains A's four cache reads. Only B's read is cleared.
	write(t, path, codex(5, "turn_context", line{"model": "C"}), count(6, last, line{"total_tokens": 40, "cached_input_tokens": 4}))
	check(8, 0)
}
