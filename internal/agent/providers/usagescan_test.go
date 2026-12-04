package providers

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
