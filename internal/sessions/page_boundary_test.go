package sessions

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadForwardCompleteRecords(t *testing.T) {
	for _, trailing := range []string{"complete", "missing-LF", "removed"} {
		t.Run(trailing, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "page.jsonl")
			prefix := "{\"type\":\"user\",\"uuid\":\"PREFIX\",\"message\":{\"role\":\"user\",\"content\":\"PREFIX\"}}\n"
			tail := "{\"type\":\"user\",\"uuid\":\"UNFINISHED\",\"message\":{\"role\":\"user\",\"content\":\"UNFINISHED\"}}\n"
			writeFile(t, path, prefix+tail)
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			p := Page{Size: int64(len(prefix) + len(tail)), scanLimit: pageScanBytes}
			wantEnd, wantTexts := p.Size, []string{"PREFIX", "UNFINISHED"}
			if trailing != "complete" {
				size := int64(len(prefix))
				if trailing == "missing-LF" {
					size = p.Size - 1
				}
				if err := os.Truncate(path, size); err != nil {
					t.Fatal(err)
				}
				wantEnd, wantTexts = int64(len(prefix)), []string{"PREFIX"}
			}
			if err := readForward(context.Background(), f, "claude", &p, 40); err != nil {
				t.Fatal(err)
			}
			if p.Start != 0 || p.End != wantEnd || p.Size != wantEnd || p.Skipped != 0 || strings.Join(pageTexts(p), "|") != strings.Join(wantTexts, "|") {
				t.Fatalf("complete-record window: start=%d end=%d size=%d skipped=%d texts=%q, want end/size=%d texts=%q", p.Start, p.End, p.Size, p.Skipped, pageTexts(p), wantEnd, wantTexts)
			}
			next, err := ReadPageAfter(context.Background(), "claude", path, p.End, 40)
			if err != nil || next.Start != p.End || next.End != p.End || len(next.Records) != 0 {
				t.Fatalf("returned end is not resumable: %+v %v", next, err)
			}
		})
	}
}

func TestReadBackwardShortRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "page.jsonl")
	prefix := claudeJSONL(t, claudeRecord("user", "prefix", "2026-11-17T00:00:00Z"))
	tail := claudeJSONL(t, claudeRecord("user", "tail", "2026-11-17T00:00:01Z"))
	writeFile(t, path, prefix+tail)
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	size := int64(len(prefix) + len(tail))
	p := Page{Start: size, End: size, Size: size, scanLimit: pageScanBytes}
	// The file shrinks after the page captured its window, before ReadAt.
	if err := os.Truncate(path, int64(len(prefix))); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, size-1)
	read, readErr := f.ReadAt(buf, 0)
	if read != len(prefix) || !errors.Is(readErr, io.EOF) {
		t.Fatalf("fixture must cause a real short ReadAt: n=%d/%d err=%v", read, len(buf), readErr)
	}
	t.Logf("actual short ReadAt: n=%d requested=%d error=%v", read, len(buf), readErr)
	if err := readBackward(context.Background(), f, "claude", &p, 40); !errors.Is(err, io.EOF) {
		t.Fatalf("short ReadAt must report EOF, got %v with window [%d,%d)", err, p.Start, p.End)
	}
}

func TestReadRecordLength(t *testing.T) {
	for _, length := range []int{0, 15, 16, 17, 63, 64, 129} {
		for _, complete := range []bool{false, true} {
			t.Run(fmt.Sprintf("bytes-%d/LF-%v", length, complete), func(t *testing.T) {
				text := strings.Repeat("x", length)
				want := int64(length)
				if complete {
					text += "\nnext\n"
					want++
				}
				r := bufio.NewReaderSize(strings.NewReader(text), 16)
				n, err := readRecordLength(r)
				if n != want || (complete && err != nil) || (!complete && !errors.Is(err, io.EOF)) {
					t.Fatalf("record length=%d error=%v, want length=%d complete=%v", n, err, want, complete)
				}
				if complete {
					n, err = readRecordLength(r)
					if n != 5 || err != nil {
						t.Fatalf("next record consumed by previous fragments: n=%d error=%v", n, err)
					}
				}
			})
		}
	}
}

func TestPageRecordReadBoundaries(t *testing.T) {
	message := claudeJSONL(t, claudeRecord("user", "message", "2026-11-17T00:00:00Z"))
	long := claudeJSONL(t, claudeRecord("user", strings.Repeat("x", pageHead+64), "2026-11-17T00:00:00Z"))
	for _, tc := range []struct {
		name, data string
		end        int64
		want       bool
		err        error
	}{
		{"message", message, int64(len(message)), true, nil},
		{"blank", "\n", 1, false, nil},
		{"ignored", "{}\n", 3, false, nil},
		{"malformed", "not-json\n", 9, false, nil},
		{"short-head", long[:32], int64(len(long)), false, io.EOF},
		{"short-end", long[:len(long)-1], int64(len(long)), false, io.EOF},
		{"replaced-LF", message[:len(message)-1] + " ", int64(len(message)), false, io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "record.jsonl")
			writeFile(t, path, tc.data)
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			p := Page{Size: tc.end}
			rec, ok, err := pageRecord(f, "claude", 0, tc.end, &p)
			if ok != tc.want || !errors.Is(err, tc.err) || p.Skipped != 0 {
				t.Fatalf("record ok=%v error=%v skipped=%d, want ok=%v error=%v", ok, err, p.Skipped, tc.want, tc.err)
			}
			if ok && (len(rec.Entries) != 1 || rec.Entries[0].Text != "message") {
				t.Fatalf("ordinary message changed: %+v", rec)
			}
		})
	}
}

func TestReadPageBudgetProgress(t *testing.T) {
	path := filepath.Join(t.TempDir(), "page.jsonl")
	first := claudeJSONL(t, claudeRecord("user", "first", "2026-11-17T00:00:00Z"))
	middle := claudeJSONL(t, claudeRecord("user", "middle", "2026-11-17T00:00:01Z"))
	last := claudeJSONL(t, claudeRecord("user", "last", "2026-11-17T00:00:02Z"))
	writeFile(t, path, first+middle+last)
	ctx := context.Background()
	back, err := readPageBudget(ctx, "claude", path, 0, 40, false, 16)
	if err != nil || back.Start != int64(len(first)+len(middle)) || back.End != back.Size || strings.Join(pageTexts(back), "|") != "last" {
		t.Fatalf("backward budget must finish one record: %+v %v", back, err)
	}
	forward, err := readPageAfterBudget(ctx, "claude", path, 0, 40, false, 16)
	if err != nil || forward.End != int64(len(first)) || forward.Start != 0 || strings.Join(pageTexts(forward), "|") != "first" {
		t.Fatalf("forward budget must finish one record: %+v %v", forward, err)
	}
	next, err := readPageAfterBudget(ctx, "claude", path, forward.End, 40, false, 16)
	if err != nil || next.Start != forward.End || next.End != int64(len(first)+len(middle)) || strings.Join(pageTexts(next), "|") != "middle" {
		t.Fatalf("bounded continuation lost progress: %+v %v", next, err)
	}
}

func TestReadChatPageAfterNoOpPollAllocGuard(t *testing.T) {
	path := filepath.Join(t.TempDir(), "poll.jsonl")
	pageTranscript(t, path, 10, "")
	ctx := context.Background()
	initial, err := ReadChatPage(ctx, "claude", path, 0)
	if err != nil {
		t.Fatal(err)
	}
	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			got, err := ReadChatPageAfter(ctx, "claude", path, initial.Size)
			if err != nil {
				b.Fatal(err)
			}
			if got.Start != initial.Size || got.End != initial.Size || len(got.Records) != 0 {
				b.Fatalf("unexpected no-op poll result: %+v", got)
			}
		}
	})
	if bytesPerOp := res.AllocedBytesPerOp(); bytesPerOp >= 4096 {
		t.Fatalf("no-op ReadChatPageAfter allocated %d B/op (%d allocs/op), want < 4096 B/op", bytesPerOp, res.AllocsPerOp())
	}
}

func TestOpenTranscriptEdgeFiles(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
		want int64
	}{
		{"empty", "", 0},
		{"single-LF", "\n", 1},
		{"single-non-LF", "x", 0},
		{"complete", "a\nb\n", 4},
		{"incomplete-short", "a\nb\npartial", 4},
		{"incomplete-over-chunk", "first\n" + strings.Repeat("x", pageChunk+123), 6},
		{"no-LF-over-chunk", strings.Repeat("x", pageChunk+123), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "t.jsonl")
			writeFile(t, path, tc.data)
			f, size, err := openTranscript(path)
			if err != nil {
				t.Fatalf("openTranscript: %v", err)
			}
			f.Close()
			if size != tc.want {
				t.Fatalf("openTranscript(%s) size = %d, want %d", tc.name, size, tc.want)
			}
		})
	}
}

func TestReadPageRecordSizeRangesAndChunkBoundaries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mixed.jsonl")
	small := claudeJSONL(t, claudeRecord("user", "SMALL_MSG", "2026-11-17T00:00:00Z"))
	mediumText := "MEDIUM_" + strings.Repeat("m", 16<<10) // between 4 KiB and 256 KiB
	medium := claudeJSONL(t, claudeRecord("assistant", mediumText, "2026-11-17T00:00:01Z"))
	toolMid := claudeJSONL(t, claudeBlocks("user", "2026-11-17T00:00:02Z", map[string]any{
		"type": "tool_result", "tool_use_id": "t1", "content": strings.Repeat("r", 8<<10),
	}))
	largeText := "LARGE_" + strings.Repeat("L", pageChunk+4096) // > 256 KiB
	large := claudeJSONL(t, claudeRecord("user", largeText, "2026-11-17T00:00:03Z"))
	toolHuge := claudeJSONL(t, claudeBlocks("user", "2026-11-17T00:00:04Z", map[string]any{
		"type": "tool_result", "tool_use_id": "t2", "content": strings.Repeat("z", pageChunk+2048),
	}))
	// Place a record ending exactly on a pageChunk boundary relative to EOF.
	tail := claudeJSONL(t, claudeRecord("assistant", "TAIL_MSG", "2026-11-17T00:00:06Z"))
	padLen := pageChunk - len(tail)
	// Pad an exact-chunk-boundary record before tail.
	boundaryProbe := claudeJSONL(t, claudeRecord("user", "BOUNDARY_", "2026-11-17T00:00:05Z"))
	if padLen > len(boundaryProbe) {
		boundaryProbe = claudeJSONL(t, claudeRecord("user", "BOUNDARY_"+strings.Repeat("b", padLen-len(boundaryProbe)), "2026-11-17T00:00:05Z"))
	}

	content := small + medium + toolMid + large + toolHuge + boundaryProbe + tail
	writeFile(t, path, content)
	ctx := context.Background()

	// Forward full read.
	fwd, err := ReadPageAfter(ctx, "claude", path, 0, 40)
	if err != nil {
		t.Fatalf("ReadPageAfter: %v", err)
	}
	// Backward full read.
	back, err := ReadPage(ctx, "claude", path, 0, 40)
	if err != nil {
		t.Fatalf("ReadPage: %v", err)
	}
	fwdTexts := pageTexts(fwd)
	backTexts := pageTexts(back)
	if len(fwdTexts) != 5 || strings.Join(fwdTexts, "\n") != strings.Join(backTexts, "\n") {
		t.Fatalf("forward/backward mismatch: fwd=%d back=%d", len(fwdTexts), len(backTexts))
	}
	if fwdTexts[0] != "SMALL_MSG" || !strings.HasPrefix(fwdTexts[1], "MEDIUM_") || !strings.HasPrefix(fwdTexts[2], "LARGE_") || !strings.HasPrefix(fwdTexts[3], "BOUNDARY_") || fwdTexts[4] != "TAIL_MSG" {
		t.Fatalf("unexpected decoded messages: %q %q %q %q %q", fwdTexts[0], fwdTexts[1][:min(16, len(fwdTexts[1]))], fwdTexts[2][:min(16, len(fwdTexts[2]))], fwdTexts[3][:min(16, len(fwdTexts[3]))], fwdTexts[4])
	}

	// Chat mode forward & backward parity.
	chatFwd, err := ReadChatPageAfter(ctx, "claude", path, 0)
	if err != nil {
		t.Fatalf("ReadChatPageAfter: %v", err)
	}
	chatBack, err := ReadChatPage(ctx, "claude", path, 0)
	if err != nil {
		t.Fatalf("ReadChatPage: %v", err)
	}
	if len(chatFwd.Records) != len(chatBack.Records) || chatFwd.End != int64(len(content)) || chatBack.Start != 0 {
		t.Fatalf("chat forward/backward mismatch: fwd=%d [%d,%d) back=%d [%d,%d)", len(chatFwd.Records), chatFwd.Start, chatFwd.End, len(chatBack.Records), chatBack.Start, chatBack.End)
	}

	// ReadPageAround at the medium record offset (single openTranscript + checkCursor).
	around, err := ReadPageAround(ctx, "claude", path, int64(len(small)))
	if err != nil {
		t.Fatalf("ReadPageAround: %v", err)
	}
	if strings.Join(pageTexts(around), "\n") != strings.Join(fwdTexts, "\n") || around.Start != 0 || around.End != int64(len(content)) || around.Size != int64(len(content)) {
		t.Fatalf("ReadPageAround mismatch: [%d,%d) size=%d count=%d", around.Start, around.End, around.Size, len(pageTexts(around)))
	}
}
