package sessions

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// The browser must page blocks locally: these byte cursors intentionally
// surround a complete record even when it projects far more than 300 blocks.
func TestReadChatPageOversizedBlockRecordKeepsEveryBlock(t *testing.T) {
	for _, count := range []int{301, 901} {
		for _, prefix := range []string{"", "{\"type\":\"ai-title\",\"aiTitle\":\"prefix\"}\n"} {
			t.Run(fmt.Sprintf("blocks%d/offset%d", count, len(prefix)), func(t *testing.T) {
				blocks := make([]any, count)
				for i := range blocks {
					blocks[i] = map[string]any{"type": "text", "text": fmt.Sprintf("Block%d", i)}
				}
				line := claudeJSONL(t, claudeBlocks("assistant", "2026-11-13T00:00:00Z", blocks...))
				file := filepath.Join(t.TempDir(), "s.jsonl")
				writeFile(t, file, prefix+line)
				ctx := context.Background()
				back, err := ReadChatPage(ctx, "claude", file, 0)
				if err != nil {
					t.Fatal(err)
				}
				forward, err := ReadChatPageAfter(ctx, "claude", file, int64(len(prefix)))
				if err != nil {
					t.Fatal(err)
				}
				for _, p := range []Page{back, forward} {
					if p.Start != int64(len(prefix)) || p.End != int64(len(prefix)+len(line)) || len(p.Records) != 1 || len(p.Records[0].Chat) != count {
						t.Fatalf("record was split or clipped: start=%d end=%d records=%d", p.Start, p.End, len(p.Records))
					}
					for i, item := range p.Records[0].Chat {
						if item.Text != fmt.Sprintf("Block%d", i) || item.Offset != int64(len(prefix)) {
							t.Fatalf("block %d: %+v", i, item)
						}
					}
				}
				// A byte cursor inside that record remains invalid.
				if _, err := ReadChatPageAfter(ctx, "claude", file, int64(len(prefix)+1)); err != ErrBadCursor {
					t.Fatalf("inside-record cursor: %v", err)
				}
			})
		}
	}
}

func TestReadChatPageRetainsRecordSizeLimit(t *testing.T) {
	file := filepath.Join(t.TempDir(), "s.jsonl")
	huge := claudeJSONL(t, claudeBlocks("assistant", "2026-11-13T00:00:00Z", map[string]any{"type": "text", "text": strings.Repeat("x", maxRecord+1)}))
	writeFile(t, file, huge)
	for _, read := range []func(context.Context, string, string, int64) (Page, error){ReadChatPage, ReadChatPageAfter} {
		p, err := read(context.Background(), "claude", file, 0)
		if err != nil || p.Skipped != 1 || len(p.Records) != 0 || p.End != int64(len(huge)) {
			t.Fatalf("size limit: skipped=%d records=%d end=%d err=%v", p.Skipped, len(p.Records), p.End, err)
		}
	}
}
