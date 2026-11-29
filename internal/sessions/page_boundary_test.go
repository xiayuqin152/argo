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
