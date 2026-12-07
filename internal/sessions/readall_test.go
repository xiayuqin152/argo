package sessions

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeExactLengthRecord(t *testing.T, prefix, suffix string, totalLen int) string {
	t.Helper()
	padLen := totalLen - len(prefix) - len(suffix)
	if padLen < 0 {
		t.Fatalf("prefix+suffix (%d) exceeds totalLen (%d)", len(prefix)+len(suffix), totalLen)
	}
	unit := "word "
	pad := strings.Repeat(unit, padLen/len(unit)) + strings.Repeat("a", padLen%len(unit))
	rec := prefix + pad + suffix
	if len(rec) != totalLen {
		t.Fatalf("built record len = %d, want %d", len(rec), totalLen)
	}
	return rec
}

func TestReadAllEmptyFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "empty.jsonl")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	recs, skipped, err := ReadAll(context.Background(), "claude", path)
	if err != nil || skipped != 0 || len(recs) != 0 {
		t.Fatalf("ReadAll empty = recs=%d skipped=%d err=%v", len(recs), skipped, err)
	}
}

func TestReadAllClaudeNormalMultiChunkBoundariesAndOffsets(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "claude.jsonl")

	// Normal wanted line
	l1 := `{"type":"user","timestamp":"2026-11-10T00:00:00Z","uuid":"u1","message":{"role":"user","content":"first prompt"}}` + "\n"
	// Blank line
	lBlank := "\n"
	// Unwanted progress line (normal size)
	lSkipSmall := `{"type":"progress","data":{"step":1}}` + "\n"
	// Malformed wanted-prefix JSON line (silently ignored, does not increment skipped)
	lMalformed := `{"type":"user","timestamp":"2026-11-10T00:00:01Z","message":{broken` + "\n"
	// >256 KiB multi-chunk wanted assistant record (<= maxRecord)
	lMultiChunk := `{"type":"assistant","timestamp":"2026-11-10T00:00:02Z","uuid":"a1","message":{"role":"assistant","content":[{"type":"text","text":"` + strings.Repeat("msg ", 80<<10) + `"}]}}` + "\n"
	// Exact maxRecord (8 MiB including '\n') wanted record -> MUST be decoded, skipped == 0!
	lExactMax := makeExactLengthRecord(
		t,
		`{"type":"assistant","timestamp":"2026-11-10T00:00:03Z","uuid":"a2","message":{"role":"assistant","content":[{"type":"text","text":"`,
		`"}]}}`+"\n",
		maxRecord,
	)
	// Exact maxRecord+1 wanted record -> MUST increment skipped by 1!
	lOverMaxWanted := makeExactLengthRecord(
		t,
		`{"type":"user","timestamp":"2026-11-10T00:00:04Z","uuid":"u_over","message":{"role":"user","content":"`,
		`"}}`+"\n",
		maxRecord+1,
	)
	// Exact maxRecord+1 UNWANTED record -> MUST NOT increment skipped!
	lOverMaxUnwanted := makeExactLengthRecord(
		t,
		`{"type":"progress","payload":"`,
		`"}`+"\n",
		maxRecord+1,
	)
	// Tool call + tool result to verify call state preserved across records + exact offsets
	lToolUse := `{"type":"assistant","timestamp":"2026-11-10T00:00:05Z","uuid":"a3","message":{"role":"assistant","content":[{"type":"tool_use","id":"call1","name":"Bash","input":{"command":"go test ./..."}}]}}` + "\n"
	lToolRes := `{"type":"user","timestamp":"2026-11-10T00:00:06Z","uuid":"r1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call1","content":"ok"}]}}` + "\n"
	// Trailing truncated (no '\n') line at EOF -> ignored by openTranscript / ReadAll without incrementing skipped
	lTruncEOF := `{"type":"user","timestamp":"2026-11-10T00:00:07Z","message":{"role":"user","content":"unterminated`

	var buf bytes.Buffer
	off1 := int64(buf.Len())
	buf.WriteString(l1)
	buf.WriteString(lBlank)
	buf.WriteString(lSkipSmall)
	buf.WriteString(lMalformed)
	offMulti := int64(buf.Len())
	buf.WriteString(lMultiChunk)
	offExact := int64(buf.Len())
	buf.WriteString(lExactMax)
	buf.WriteString(lOverMaxWanted)
	buf.WriteString(lOverMaxUnwanted)
	offToolUse := int64(buf.Len())
	buf.WriteString(lToolUse)
	offToolRes := int64(buf.Len())
	buf.WriteString(lToolRes)
	buf.WriteString(lTruncEOF)

	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	recs, skipped, err := ReadAll(context.Background(), "claude", path)
	if err != nil {
		t.Fatalf("ReadAll err = %v", err)
	}
	if skipped != 1 {
		t.Fatalf("skipped = %d, want 1 (only wanted maxRecord+1 line)", skipped)
	}
	wantOffsets := []int64{off1, offMulti, offExact, offToolUse, offToolRes}
	if len(recs) != len(wantOffsets) {
		t.Fatalf("len(recs) = %d, want %d", len(recs), len(wantOffsets))
	}
	for i, wantOff := range wantOffsets {
		if recs[i].Offset != wantOff {
			t.Errorf("recs[%d].Offset = %d, want %d", i, recs[i].Offset, wantOff)
		}
	}
	if len(recs[0].Entries) != 1 || recs[0].Entries[0].Text != "first prompt" {
		t.Fatalf("recs[0] = %+v", recs[0])
	}
	if len(recs[1].Entries) != 1 || recs[1].Entries[0].Role != "assistant" || !strings.HasPrefix(recs[1].Entries[0].Text, "msg ") {
		t.Fatalf("recs[1] multi-chunk = %+v", recs[1])
	}
	if len(recs[2].Entries) != 1 || recs[2].Entries[0].Role != "assistant" || !strings.HasPrefix(recs[2].Entries[0].Text, "word ") {
		t.Fatalf("recs[2] exact maxRecord = %+v", recs[2])
	}
	if len(recs[3].Steps) != 1 || len(recs[3].Commands) == 0 {
		t.Fatalf("recs[3] tool_use = %+v", recs[3])
	}
	if len(recs[4].Results) != 1 || recs[4].Results[0].Failed {
		t.Fatalf("recs[4] tool_result = %+v", recs[4])
	}
}

func TestReadAllCodexNormalMultiChunkAndSkipped(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "codex.jsonl")

	lMeta := `{"type":"session_meta","timestamp":"2026-11-10T01:00:00Z","payload":{"id":"t1"}}` + "\n"
	lUser := `{"type":"response_item","timestamp":"2026-11-10T01:00:01Z","payload":{"type":"message","id":"m1","role":"user","content":[{"type":"input_text","text":"codex prompt"}]}}` + "\n"
	lBigAssistant := `{"type":"response_item","timestamp":"2026-11-10T01:00:02Z","payload":{"type":"message","id":"m2","role":"assistant","content":[{"type":"output_text","text":"` + strings.Repeat("codex ", 60<<10) + `"}]}}` + "\n"
	lOverWanted := makeExactLengthRecord(
		t,
		`{"type":"response_item","timestamp":"2026-11-10T01:00:03Z","payload":{"type":"message","id":"m3","role":"assistant","content":[{"type":"output_text","text":"`,
		`"}]}}`+"\n",
		maxRecord+1,
	)
	lOverUnwanted := makeExactLengthRecord(
		t,
		`{"type":"turn_context","timestamp":"2026-11-10T01:00:04Z","payload":{"model":"`,
		`"}}`+"\n",
		maxRecord+1,
	)

	var buf bytes.Buffer
	buf.WriteString(lMeta)
	offUser := int64(buf.Len())
	buf.WriteString(lUser)
	offAsst := int64(buf.Len())
	buf.WriteString(lBigAssistant)
	buf.WriteString(lOverWanted)
	buf.WriteString(lOverUnwanted)

	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	recs, skipped, err := ReadAll(context.Background(), "codex", path)
	if err != nil {
		t.Fatalf("ReadAll codex err = %v", err)
	}
	if skipped != 1 {
		t.Fatalf("codex skipped = %d, want 1", skipped)
	}
	if len(recs) != 2 || recs[0].Offset != offUser || recs[1].Offset != offAsst {
		t.Fatalf("codex recs = %+v (want offsets %d, %d)", recs, offUser, offAsst)
	}
	if recs[0].Entries[0].Text != "codex prompt" || !strings.HasPrefix(recs[1].Entries[0].Text, "codex ") {
		t.Fatalf("codex entries unexpected: %+v", recs)
	}
}

type cancelAfterNReadsReader struct {
	r      io.Reader
	reads  int
	cancel context.CancelFunc
	after  int
}

func (c *cancelAfterNReadsReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.reads++
	if c.reads == c.after {
		c.cancel()
	}
	return n, err
}

func TestReadAllContextCanceledInsideErrBufferFullAndTruncatedOversizedEOF(t *testing.T) {
	t.Parallel()

	// 1) Context canceled mid-way through a multi-chunk ErrBufferFull continuation loop
	//    must return context.Canceled without waiting for the whole line to drain.
	giant := `{"type":"user","timestamp":"2026-11-10T02:00:00Z","message":{"role":"user","content":"` + strings.Repeat("x", 2<<20) + `"}}` + "\n"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := &cancelAfterNReadsReader{
		r:      strings.NewReader(giant),
		cancel: cancel,
		after:  2, // cancel after the second 256 KiB fill inside ErrBufferFull loop
	}
	_, _, err := readAllFrom(ctx, "claude", src, int64(len(giant)))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if src.reads >= 8 {
		t.Fatalf("ReadAll did not stop promptly on cancel inside ErrBufferFull: reads=%d", src.reads)
	}

	// 2) Oversized (>maxRecord) wanted line truncated at EOF (no '\n') must break on
	//    io.EOF WITHOUT incrementing skipped.
	first := `{"type":"user","timestamp":"2026-11-10T02:00:00Z","uuid":"u1","message":{"role":"user","content":"ok"}}` + "\n"
	truncOver := `{"type":"user","timestamp":"2026-11-10T02:00:01Z","message":{"role":"user","content":"` + strings.Repeat("y", maxRecord+1024)
	payload := first + truncOver
	recs, skipped, err := readAllFrom(context.Background(), "claude", strings.NewReader(payload), int64(len(payload)))
	if err != nil {
		t.Fatalf("truncated oversized EOF err = %v", err)
	}
	if skipped != 0 {
		t.Fatalf("truncated oversized EOF incremented skipped = %d, want 0", skipped)
	}
	if len(recs) != 1 || recs[0].Offset != 0 {
		t.Fatalf("truncated oversized EOF recs = %+v, want 1 record at offset 0", recs)
	}
}
