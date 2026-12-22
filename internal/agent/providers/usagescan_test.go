package providers

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUsageScannerCancellationAndParseWarning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	writeLines(t, path, kiroLine("m", 1, 10, 20, 0, 0))
	appendRaw(t, path, "{\"type\":\"assistant\",\"usage\":broken}\n")
	s := NewUsageScanner("claude", path, 0, "", "")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.ReadContext(ctx); !errors.Is(err, context.Canceled) || s.Complete() || s.Offset() != 0 {
		t.Fatalf("cancelled: err=%v complete=%v offset=%d", err, s.Complete(), s.Offset())
	}
	if got, err := s.Read(); err == nil || !s.Complete() || len(got) != 1 || got[0].Input != 10 {
		t.Fatalf("parse warning: %+v, err=%v complete=%v", got, err, s.Complete())
	}
}

func TestUsageScannerClaudeDedupAndIncremental(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "s.jsonl")
	record := object{
		"type": "assistant", "timestamp": "2026-11-02T10:00:00+08:00", "cwd": "/work/a", "uuid": "u1",
		"message": object{"id": "msg-1", "model": "claude-sonnet-4-5-20250929", "usage": object{
			"input_tokens": 1000, "output_tokens": 500,
			"cache_read_input_tokens": 3000, "cache_creation_input_tokens": 2000,
		}},
	}
	writeLines(t, path, record, record, object{"type": "user", "message": object{"role": "user", "content": "hi"}})
	scanner := NewUsageScanner("claude", path, 0, "", "")
	got, err := scanner.Read()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Input != 1000 || got[0].CacheRead != 3000 || got[0].CacheWrite != 2000 || got[0].Key != "msg-1" {
		t.Fatalf("events: %+v", got)
	}
	if scanner.Offset() == 0 {
		t.Fatal("offset did not advance")
	}

	next := object{"type": "assistant", "timestamp": "2026-11-02T11:00:00+08:00", "cwd": "/work/a",
		"message": object{"id": "msg-2", "model": "claude-sonnet-4-5-20250929", "usage": object{"input_tokens": 7, "output_tokens": 1}}}
	appendRaw(t, path, encoded(t, next))
	scanner2 := NewUsageScanner("claude", path, scanner.Offset(), scanner.Model(), scanner.CWD())
	got, err = scanner2.Read()
	if err != nil || len(got) != 1 || got[0].Input != 7 {
		t.Fatalf("incremental: %+v %v", got, err)
	}
}

func TestUsageScannerCodexCachedAndModelState(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeLines(t, path,
		native("session_meta", object{"id": "s", "cwd": "/work/b"}, 0),
		native("turn_context", object{"cwd": "/work/b", "model": "gpt-5-codex"}, 0),
	)
	scanner := NewUsageScanner("codex", path, 0, "", "")
	if _, err := scanner.Read(); err != nil {
		t.Fatal(err)
	}
	appendRaw(t, path, encoded(t, native("event_msg", object{"type": "token_count", "info": object{"last_token_usage": object{
		"input_tokens": 2000, "cached_input_tokens": 500, "output_tokens": 300, "total_tokens": 2300,
	}}}, 1)))
	scanner2 := NewUsageScanner("codex", path, scanner.Offset(), scanner.Model(), scanner.CWD())
	got, err := scanner2.Read()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Input != 1500 || got[0].CacheRead != 500 || got[0].Output != 300 || got[0].Model != "gpt-5-codex" || got[0].CWD != "/work/b" {
		t.Fatalf("codex event: %+v", got)
	}
}

func TestUsageScannerCodexCallIdentity(t *testing.T) {
	a := object{"input_tokens": 10, "output_tokens": 2, "cached_input_tokens": 4, "cache_write_input_tokens": 2}
	b := object{"input_tokens": 7, "output_tokens": 1, "cached_input_tokens": 3, "cache_write_input_tokens": 1}
	numbered := func(n int, last, sum object) object {
		r := codexCount(last, sum)
		r["ordinal"] = n
		return r
	}
	five, seven := numbered(5, a, nil), numbered(7, b, nil)
	aTotal, bTotal := numbered(5, a, a), numbered(7, b, object{"input_tokens": 17, "output_tokens": 3})
	advance := numbered(5, a, object{"total_tokens": 32})
	first, second, third := codexCount(a, a), codexCount(b, object{"total_tokens": 20}), codexCount(b, object{"total_tokens": 28})
	for _, tc := range []struct {
		name    string
		records []object
		want    [5]int64 // requests, net input, output, read, write
	}{
		{"ordinal replay", []object{five, seven, five}, [5]int64{2, 7, 3, 7, 3}},
		{"delayed totals", []object{five, seven, aTotal, bTotal}, [5]int64{2, 7, 3, 7, 3}},
		{"reversed totals", []object{five, seven, bTotal, aTotal, bTotal}, [5]int64{2, 7, 3, 7, 3}},
		{"different amounts", []object{five, seven, numbered(5, b, nil)}, [5]int64{3, 10, 4, 10, 4}},
		{"replay after ordinal reuse", []object{aTotal, bTotal, numbered(5, b, object{"total_tokens": 28}), five}, [5]int64{3, 10, 4, 10, 4}},
		{"measured advance", []object{aTotal, bTotal, advance}, [5]int64{3, 11, 5, 11, 5}},
		{"advance after last only", []object{five, seven, advance}, [5]int64{3, 11, 5, 11, 5}},
		{"ambiguous split", []object{aTotal, bTotal, advance, numbered(5, object{"cached_input_tokens": 0}, nil)}, [5]int64{3, 11, 5, 11, 5}},
		{"ambiguous echo", []object{aTotal, bTotal, advance, numbered(9, b, object{"total_tokens": 40}), five}, [5]int64{4, 14, 6, 14, 6}},
		{"split without total", []object{numbered(5, object{"cached_input_tokens": 4}, nil), numbered(5, object{"input_tokens": 10, "output_tokens": 2}, nil)}, [5]int64{1, 6, 2, 4, 0}},
		{"same amounts distinct ordinals", []object{numbered(5, a, nil), numbered(7, a, nil), numbered(5, a, nil)}, [5]int64{2, 8, 4, 8, 4}},
		{"same amounts distinct totals", []object{codexCount(a, a), codexCount(a, object{"total_tokens": 24})}, [5]int64{2, 8, 4, 8, 4}},
		{"anonymous replay", []object{first, second, third, first, second, third}, [5]int64{3, 10, 4, 10, 4}},
		{"no identity", []object{codexCount(a, nil), codexCount(a, nil)}, [5]int64{2, 8, 4, 8, 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rollout.jsonl")
			mustWrite(t, path, "")
			read := func(s *UsageScanner, got *[5]int64) {
				t.Helper()
				rows, err := s.Read()
				if err != nil {
					t.Fatal(err)
				}
				for _, r := range rows {
					if !r.Delta {
						got[0]++
					}
					got[1] += r.Input
					got[2] += r.Output
					got[3] += r.CacheRead
					got[4] += r.CacheWrite
				}
			}
			var warm, cold [5]int64
			s := NewUsageScanner("codex", path, 0, "A", "")
			for _, r := range tc.records {
				appendRaw(t, path, encoded(t, r))
				read(s, &warm)
			}
			read(NewUsageScanner("codex", path, 0, "A", ""), &cold)
			if warm != tc.want || cold != tc.want {
				t.Fatalf("warm=%v cold=%v want=%v", warm, cold, tc.want)
			}
		})
	}
}

func BenchmarkCodexCorrections(b *testing.B) {
	const n = 50_000
	for _, mode := range []string{"initial", "split", "response"} {
		b.Run(mode, func(b *testing.B) {
			f, err := os.Create(filepath.Join(b.TempDir(), "rollout.jsonl"))
			if err != nil {
				b.Fatal(err)
			}
			w := bufio.NewWriter(f)
			const count = `{"type":"event_msg","ordinal":%d,"payload":{"type":"token_count","info":{"last_token_usage":{%s},"total_token_usage":{"total_tokens":%d}}}}` + "\n"
			for i := 1; i <= n; i++ {
				fmt.Fprintf(w, count, i, `"input_tokens":10,"output_tokens":2`, i*12)
			}
			for i := n; i > 0 && mode != "initial"; i-- {
				if mode == "split" {
					fmt.Fprintf(w, count, i, `"cached_input_tokens":4`, i*12)
				} else {
					fmt.Fprintf(w, `{"type":"token_usage_record","payload":{"response_id":"r%d","usage":{"input_tokens":10,"output_tokens":2,"cached_input_tokens":4},"thread_token_usage":{"total_tokens":%d,"cached_input_tokens":%d}}}`+"\n", i, i*12, i*4)
				}
			}
			if err := errors.Join(w.Flush(), f.Close()); err != nil {
				b.Fatal(err)
			}
			var read int64
			if mode != "initial" {
				read = 4
			}
			b.ReportAllocs()
			for b.Loop() {
				rows, err := NewUsageScanner("codex", f.Name(), 0, "A", "").Read()
				if err != nil || len(rows) != n {
					b.Fatalf("rows=%d err=%v", len(rows), err)
				}
				for i, r := range rows {
					if r.Delta || r.Input != 10-read || r.Output != 2 || r.CacheRead != read || r.CacheWrite != 0 {
						b.Fatalf("row %d: %+v", i, r)
					}
				}
			}
		})
	}
}

func TestUsageScannerCodexResponseIdentity(t *testing.T) {
	raw := object{"input_tokens": 10, "output_tokens": 2}
	full := object{"input_tokens": 10, "output_tokens": 2, "cached_input_tokens": 4}
	response := func(id string, last, sum object) object {
		return native("token_usage_record", object{"response_id": id, "usage": last, "thread_token_usage": sum}, 3)
	}
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	one, two := response("one", full, raw), response("two", full, raw)
	// An impossible split cannot claim the provisional count. A second
	// measured response with its own ID is independent at the same amount.
	writeLines(t, path, native("turn_context", object{"model": "A"}, 0), codexCount(raw, raw),
		response("bad", object{"input_tokens": 10, "output_tokens": 2, "cached_input_tokens": 11}, raw), one, two, one)
	scanner := NewUsageScanner("codex", path, 0, "", "")
	rows, err := scanner.Read()
	if err != nil || len(rows) != 2 || rows[0].ResponseHash != usageHash('r', "one") || rows[0].Input != 6 ||
		rows[1].Delta || rows[1].CacheRead != 4 || rows[1].ResponseHash != usageHash('r', "two") {
		t.Fatalf("charges %+v err=%v", rows, err)
	}
	appendRaw(t, path, encoded(t, response("one", object{"cached_input_tokens": 0}, nil), one))
	if rows, err = scanner.Read(); err != nil || len(rows) != 1 || !rows[0].Delta || rows[0].Input != 4 ||
		rows[0].CacheRead != -4 || rows[0].ResponseHash != usageHash('r', "one") {
		t.Fatalf("correction %+v err=%v", rows, err)
	}
	// The resumed head still owns its ID after the next call advances.
	next := NewUsageScanner("codex", path, scanner.Offset(), scanner.Model(), scanner.CWD())
	next.ResumeCodexTotal(scanner.CodexTotal())
	appendRaw(t, path, encoded(t, codexCount(raw, object{"total_tokens": 24}), response("two", object{"cached_input_tokens": 0}, nil), two))
	if rows, err = next.Read(); err != nil || len(rows) != 2 || rows[0].Delta || !rows[1].Delta || rows[1].CacheRead != -4 ||
		rows[1].ResponseHash != usageHash('r', "two") || len(next.UnpairedCodexIDs()) != 0 {
		t.Fatalf("resumed charges %+v unpaired=%v err=%v", rows, next.UnpairedCodexIDs(), err)
	}
	// A resumed cursor holding "two" at total 12 flags a cache-only
	// correction for the evicted same-total response "one" as unpaired.
	sameTotalPath := filepath.Join(t.TempDir(), "same-total.jsonl")
	writeLines(t, sameTotalPath, native("turn_context", object{"model": "A"}, 0), one, two)
	base := NewUsageScanner("codex", sameTotalPath, 0, "", "")
	if rows, err = base.Read(); err != nil || len(rows) != 2 {
		t.Fatalf("same-total initial %+v err=%v", rows, err)
	}
	resumed := NewUsageScanner("codex", sameTotalPath, base.Offset(), base.Model(), base.CWD())
	resumed.ResumeCodexTotal(base.CodexTotal())
	appendRaw(t, sameTotalPath, encoded(t, response("one", object{"cached_input_tokens": 0}, raw)))
	if rows, err = resumed.Read(); err != nil || len(rows) != 0 || len(resumed.UnpairedCodexIDs()) != 1 ||
		resumed.UnpairedCodexIDs()[0] != usageHash('r', "one") {
		t.Fatalf("same-total unpaired %+v unpaired=%v err=%v", rows, resumed.UnpairedCodexIDs(), err)
	}
}

func TestUsageScannerCodexCacheWrite(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	// The same cache-writing call as in TestCodexTokenCountShapes.
	usage := object{
		"input_tokens": 4921, "cached_input_tokens": 0, "cache_write_input_tokens": 4918,
		"output_tokens": 5, "total_tokens": 4926,
	}
	writeLines(t, path,
		native("turn_context", object{"model": "A"}, 0),
		native("event_msg", object{"type": "thread_settings_applied", "thread_settings": object{"model": "B"}}, 1),
		native("event_msg", object{"type": "token_count", "info": object{
			"last_token_usage": usage, "total_token_usage": usage,
		}}, 2))
	got, err := NewUsageScanner("codex", path, 0, "", "").Read()
	if err != nil || len(got) != 1 || got[0].Model != "B" || got[0].Input != 3 || got[0].CacheRead != 0 || got[0].CacheWrite != 4918 || got[0].Output != 5 {
		t.Errorf("cache-writing call: %+v %v", got, err)
	}
	live, err := NewRateScanner("codex", path, 0).Read()
	if err != nil || len(live) != 1 || live[0].Model != "B" || live[0].Input != 3 || live[0].CacheWrite != 4918 || live[0].Output != 5 {
		t.Errorf("live accounting: %+v %v", live, err)
	}
}

func TestUsageScannerReportsTruncation(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "s.jsonl")
	writeLines(t, path, object{"type": "assistant", "message": object{"usage": object{"input_tokens": 1}}})
	scanner := NewUsageScanner("claude", path, 1<<20, "", "")
	_, err := scanner.Read()
	if !errors.Is(err, ErrNativeUsageReset) {
		t.Fatalf("want reset, got %v", err)
	}
}

// codexTokenEvent builds one token_count with both the per-call delta and the
// cumulative snapshot Codex writes. input and cached are the raw counters:
// cached is a subset of input, as Codex reports them.
func codexTokenEvent(second int, input, cached, output, cumInput, cumCached, cumOutput int64) object {
	return native("event_msg", object{
		"type": "token_count",
		"info": object{
			"last_token_usage": object{
				"input_tokens": input, "cached_input_tokens": cached,
				"output_tokens": output, "total_tokens": input + output,
			},
			"total_token_usage": object{
				"input_tokens": cumInput, "cached_input_tokens": cumCached,
				"output_tokens": cumOutput, "total_tokens": cumInput + cumOutput,
			},
		},
	}, second)
}

func TestUsageScannerCodexRepeatedTotalCountsOnce(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeLines(t, path,
		native("session_meta", object{"id": "s", "cwd": "/work/b"}, 0),
		codexTokenEvent(1, 2000, 500, 300, 2000, 500, 300),
		codexTokenEvent(2, 2000, 500, 300, 2000, 500, 300),
		codexTokenEvent(3, 2000, 500, 300, 2000, 500, 300),
	)
	scanner := NewUsageScanner("codex", path, 0, "", "")
	got, err := scanner.Read()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Input != 1500 || got[0].CacheRead != 500 || got[0].Output != 300 {
		t.Fatalf("repeated snapshots must count once: %+v", got)
	}
}

func TestUsageScannerCodexGrowingTotalAccumulates(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeLines(t, path,
		native("session_meta", object{"id": "s", "cwd": "/work/b"}, 0),
		codexTokenEvent(1, 2000, 500, 300, 2000, 500, 300),
		codexTokenEvent(2, 1000, 200, 100, 3000, 700, 400),
	)
	scanner := NewUsageScanner("codex", path, 0, "", "")
	got, err := scanner.Read()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("growing snapshots must both count: %+v", got)
	}
	if got[0].Input != 1500 || got[0].CacheRead != 500 || got[0].Output != 300 {
		t.Fatalf("first event: %+v", got[0])
	}
	if got[1].Input != 800 || got[1].CacheRead != 200 || got[1].Output != 100 {
		t.Fatalf("second event: %+v", got[1])
	}
}

func TestUsageScannerCodexResumesTotalAcrossIncrementalRead(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeLines(t, path,
		native("session_meta", object{"id": "s", "cwd": "/work/b"}, 0),
		codexTokenEvent(1, 2000, 500, 300, 2000, 500, 300),
	)
	first := NewUsageScanner("codex", path, 0, "", "")
	if got, err := first.Read(); err != nil || len(got) != 1 {
		t.Fatalf("first read: %+v %v", got, err)
	}
	total, ok := first.CodexTotal()
	if !ok {
		t.Fatal("first read did not remember the cumulative snapshot")
	}

	// A duplicate appended after the previous read has the same snapshot but
	// arrives with a fresh scanner; the resumed total must still skip it.
	appendRaw(t, path, encoded(t, codexTokenEvent(2, 2000, 500, 300, 2000, 500, 300)))
	second := NewUsageScanner("codex", path, first.Offset(), first.Model(), first.CWD())
	second.ResumeCodexTotal(total, ok)
	if got, err := second.Read(); err != nil || len(got) != 0 {
		t.Fatalf("duplicate after resume: %+v %v", got, err)
	}

	// A real advance still counts.
	appendRaw(t, path, encoded(t, codexTokenEvent(3, 1000, 200, 100, 3000, 700, 400)))
	total, ok = second.CodexTotal()
	third := NewUsageScanner("codex", path, second.Offset(), second.Model(), second.CWD())
	third.ResumeCodexTotal(total, ok)
	got, err := third.Read()
	if err != nil || len(got) != 1 || got[0].Input != 800 || got[0].CacheRead != 200 || got[0].Output != 100 {
		t.Fatalf("advance after resume: %+v %v", got, err)
	}
}

// kiroLine is one line of a reply the kiro gateway splits: every line has the
// same message.id, the early ones carry output 0 and stop_reason null.
func kiroLine(id string, second int, input, output, read, write int64) object {
	return object{
		"type": "assistant", "timestamp": "2026-11-02T10:00:0" + string(rune('0'+second)) + "+08:00", "cwd": "/work/a",
		"message": object{"id": id, "model": "kiro/claude-sonnet-4-5", "usage": object{
			"input_tokens": input, "output_tokens": output,
			"cache_read_input_tokens": read, "cache_creation_input_tokens": write,
		}},
	}
}

func TestUsageScannerClaudeMissingModel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.jsonl")
	first := kiroLine("first", 1, 10, 0, 0, 0)
	split := kiroLine("first", 2, 10, 20, 0, 0)
	second := kiroLine("second", 3, 30, 40, 0, 0)
	delete(obj(split["message"]), "model")
	delete(obj(second["message"]), "model")
	writeLines(t, path, first, split, second)
	history, err := NewUsageScanner("claude", path, 0, "", "").Read()
	if err != nil || len(history) != 3 || history[0].Model == "" || !history[1].Delta ||
		history[1].Model != history[0].Model || history[2].Model != "" {
		t.Errorf("history assigned a previous call's model: %+v, %v", history, err)
	}
	rates, err := NewRateScanner("claude", path, 0).Read()
	if err != nil || len(rates) != 3 || rates[2].Model != "" {
		t.Errorf("rate assigned a previous call's model: %+v, %v", rates, err)
	}
}

func TestUsageScannerClaudeSplitMessageCountsEachMaximum(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "s.jsonl")
	writeLines(t, path,
		kiroLine("msg-k", 0, 10, 0, 1000, 50),
		kiroLine("msg-k", 1, 10, 0, 1000, 50),
		kiroLine("msg-k", 2, 10, 300, 1200, 40),
	)
	scanner := NewUsageScanner("claude", path, 0, "", "")
	got, err := scanner.Read()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Delta || got[0].Output != 0 || got[0].CacheRead != 1000 {
		t.Fatalf("first line: %+v", got)
	}
	// The increase keeps the first line's time so it lands in the same bucket;
	// a counter that went down (cache write 40 < 50) adds nothing.
	d := got[1]
	if !d.Delta || d.Key != "msg-k" || d.Input != 0 || d.Output != 300 || d.CacheRead != 200 || d.CacheWrite != 0 || !d.At.Equal(got[0].At) {
		t.Fatalf("increase: %+v", d)
	}

	// The last line arrives after the read: a resumed scanner still adds it.
	appendRaw(t, path, encoded(t, kiroLine("msg-k", 3, 10, 450, 1200, 50)))
	m, ok := scanner.ClaudeMessage()
	if !ok || m.Output != 300 || m.CacheRead != 1200 {
		t.Fatalf("last message: %+v %v", m, ok)
	}
	next := NewUsageScanner("claude", path, scanner.Offset(), scanner.Model(), scanner.CWD())
	next.ResumeClaudeMessage(m)
	got, err = next.Read()
	if err != nil || len(got) != 1 || !got[0].Delta || got[0].Output != 150 || got[0].CacheRead != 0 {
		t.Fatalf("resumed increase: %+v %v", got, err)
	}
}

func TestUsageScannerClaudeOver256KiBAndLargeUserImages(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "large.jsonl")
	bigText := strings.Repeat("a", 300<<10)
	// Real Claude Code field order: "message" precedes top-level "type", and
	// "usage" / "isApiErrorMessage" sit after >256 KiB of content.
	longAssistant := `{"parentUuid":"p1","isSidechain":false,"message":{"model":"claude-sonnet-4-5-20250929","id":"msg-big","role":"assistant","content":[{"type":"text","text":"` + bigText + `"}],"usage":{"input_tokens":1200,"output_tokens":450,"cache_read_input_tokens":800,"cache_creation_input_tokens":100}},"type":"assistant","timestamp":"2026-11-02T10:00:00Z","cwd":"/work/a","uuid":"u-big"}` + "\n"
	longAPIError := `{"parentUuid":"p2","isSidechain":false,"message":{"model":"claude-sonnet-4-5-20250929","id":"msg-err","role":"assistant","content":[{"type":"text","text":"` + bigText + ` rate_limit_error"}]},"type":"assistant","isApiErrorMessage":true,"error":"rate_limit","timestamp":"2026-11-02T10:01:00Z","cwd":"/work/a","uuid":"u-err"}` + "\n"
	// >8 MiB user image records (both leading "type":"user" and leading "message":{"role":"user",...})
	// must be skipped before assembling long so f.oversized never triggers.
	hugeImage := strings.Repeat("B", maxRecord+(256<<10))
	hugeUserTypeFirst := `{"parentUuid":"p3","isSidechain":false,"type":"user","timestamp":"2026-11-02T10:02:00Z","message":{"role":"user","content":[{"type":"image","source":{"type":"base64","data":"` + hugeImage + `"}}]}}` + "\n"
	hugeUserMessageFirst := `{"parentUuid":"p4","isSidechain":false,"message":{"role":"user","content":[{"type":"image","source":{"type":"base64","data":"` + hugeImage + `"}}]},"type":"user","timestamp":"2026-11-02T10:03:00Z"}` + "\n"
	// >256 KiB assistant record without usage or API error should be dropped on
	// full-line re-check without decoding errors.
	longIrrelevant := `{"parentUuid":"p5","message":{"role":"assistant","content":[{"type":"text","text":"` + bigText + `"}]},"type":"assistant","timestamp":"2026-11-02T10:04:00Z"}` + "\n"
	tailAssistant := `{"parentUuid":"p6","message":{"model":"claude-sonnet-4-5-20250929","id":"msg-tail","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":5}},"type":"assistant","timestamp":"2026-11-02T10:05:00Z","cwd":"/work/a","uuid":"u-tail"}` + "\n"

	if err := os.WriteFile(path, []byte(longAssistant+longAPIError+hugeUserTypeFirst+hugeUserMessageFirst+longIrrelevant+tailAssistant), 0600); err != nil {
		t.Fatal(err)
	}
	scanner := NewUsageScanner("claude", path, 0, "", "")
	got, err := scanner.Read()
	if err != nil {
		t.Fatalf("Read returned unexpected error (oversized or bad): %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("usage count = %d, want 2: %+v", len(got), got)
	}
	if got[0].Key != "msg-big" || got[0].Input != 1200 || got[0].Output != 450 || got[0].CacheRead != 800 || got[0].CacheWrite != 100 {
		t.Fatalf("first (>256 KiB) usage = %+v", got[0])
	}
	if got[1].Key != "msg-tail" || got[1].Input != 10 || got[1].Output != 5 {
		t.Fatalf("tail usage = %+v", got[1])
	}
	up := scanner.UpstreamErrors()
	if len(up) != 1 || up[0].Kind == "" {
		t.Fatalf("upstream errors from >256 KiB API error = %+v, want 1", up)
	}
}

// The position of type varies with CLI version and serialized field order.
// Neither the leading search window nor a JSONL reader chunk is a record limit.
func TestUsageScannerLateRecordTypes(t *testing.T) {
	const stamp = `"timestamp":"2026-11-02T10:00:00Z"`
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	pad := strings.Repeat("x", 300<<10)
	session := `{"payload":{"id":"s","model":"A","instructions":"` + pad + `"},` + stamp + `,"type":"session_meta"}`
	picker := `{"type":"event_msg",` + stamp + `,"payload":{"thread_settings":{"model":"B","extra":"` + pad + `"},"type":"thread_settings_applied"}}`
	count := `{"type":"event_msg",` + stamp + `,"payload":{"info":{"last_token_usage":{"input_tokens":7},"total_token_usage":{"total_tokens":7},"extra":"` + pad + `"},"type":"token_count"}}`
	if err := os.WriteFile(path, []byte(session+"\n"+picker+"\n"+count+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	history, err := NewUsageScanner("codex", path, 0, "", "").Read()
	if err != nil || len(history) != 1 || history[0].Input != 7 || history[0].Model != "B" {
		t.Errorf("late Codex history fields: %+v err=%v", history, err)
	}
	rate, err := NewRateScanner("codex", path, 0).Read()
	if err != nil || len(rate) != 1 || rate[0].Input != 7 || rate[0].Model != "B" {
		t.Errorf("late Codex rate fields: %+v err=%v", rate, err)
	}

	path = filepath.Join(t.TempDir(), "claude.jsonl")
	assistant := `{"message":{"role":"assistant","content":[{"type":"text","text":"API Error: 503 no eligible upstream account"}]},"isApiErrorMessage": true, "type": "assistant",` + stamp + `}`
	dispatch := `{"message":{"role":"user"},"type": "user",` + stamp + `}`
	end := `{"type":"system","subtype": "turn_duration",` + stamp + `}`
	progress := `{"type":"progress","message":"user",` + stamp + `}`
	if err := os.WriteFile(path, []byte(dispatch+"\n"+assistant+"\n"+end+"\n"+progress+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s := NewUsageScanner("claude", path, 0, "", "")
	if _, err := s.Read(); err != nil || len(s.UpstreamErrors()) != 1 || s.UpstreamErrors()[0].Kind != UpstreamNoEligible {
		t.Errorf("spaced Claude error: %+v err=%v", s.UpstreamErrors(), err)
	}
	rate, err = NewRateScanner("claude", path, 0).Read()
	if err != nil || len(rate) != 2 || rate[0].Kind != RateDispatch || rate[1].Kind != RateTurnEnd {
		t.Errorf("spaced Claude dispatch and end: %+v err=%v", rate, err)
	}
}
