package sessions

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestChatNavigationScansEmptyPagesToFirstMatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	var b strings.Builder
	b.WriteString(claudeJSONL(t, claudeRecord("user", "Early needle question", "")))
	for i := range 950 {
		b.WriteString(claudeJSONL(t, claudeRecord("assistant", fmt.Sprintf("later %d", i), "")))
	}
	writeFile(t, path, b.String())
	for _, role := range []string{"", "user"} {
		p, items, err := ReadChatNavigation(context.Background(), "claude", path, 0, false, "NEEDLE", role)
		if err != nil || len(items) != 1 || items[0].Text != "Early needle question" || items[0].Offset != 0 || p.Start != 0 || p.End != int64(b.Len()) {
			t.Fatalf("early match (%s): span=%+v items=%+v err=%v", role, p, items, err)
		}
	}
	p, items, err := ReadChatNavigation(context.Background(), "claude", path, 0, false, "", "user")
	if err != nil || len(items) != 1 || items[0].Role != "user" || p.Start != 0 {
		t.Fatalf("directory: span=%+v items=%+v err=%v", p, items, err)
	}
	_, items, err = ReadChatNavigation(context.Background(), "claude", path, 0, true, "later 949", "assistant")
	if err != nil || len(items) != 1 || items[0].Text != "later 949" {
		t.Fatalf("forward match: items=%+v err=%v", items, err)
	}
}

func TestChatNavigationSmallBudgetProgressAndContinuation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	first := claudeJSONL(t, claudeRecord("user", "needle", ""))
	line := claudeJSONL(t, claudeRecord("assistant", "padding", ""))
	writeFile(t, path, first+strings.Repeat(line, 80))
	budget := int64(len(line) * 9)
	// A small budget must read a useful batch of short records, rather than
	// taking one record and repeatedly reading the same 256 KiB chunk.
	p, err := readPageBudget(context.Background(), "claude", path, 0, PageMessages, true, budget)
	if err != nil || len(p.Records) != 9 || p.End-p.Start != budget {
		t.Fatalf("small-budget batch: records=%d bytes=%d err=%v", len(p.Records), p.End-p.Start, err)
	}
	var at int64
	for i := range 12 {
		span, items, err := readChatNavigation(context.Background(), "claude", path, at, false, "needle", "", budget)
		if err != nil {
			t.Fatal(err)
		}
		if len(items) > 0 {
			if i == 0 || len(items) != 1 || items[0].Offset != 0 || span.Start != 0 {
				t.Fatalf("continued hit: page=%d span=%+v items=%+v", i, span, items)
			}
			return
		}
		if span.Start == 0 || at != 0 && span.End != at || span.End-span.Start < budget || span.End-span.Start > budget+int64(len(line)) {
			t.Fatalf("budget cursor: previous=%d span=%+v", at, span)
		}
		at = span.Start
	}
	t.Fatal("continuation did not reach the early hit")
}

func TestChatNavigationExactBlocksAndPreview(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	blocks := make([]any, 901)
	for i := range blocks {
		blocks[i] = map[string]any{"type": "text", "text": fmt.Sprintf("Block%d %s NEEDLE %s", i, strings.Repeat("前", 80), strings.Repeat("后", 180))}
	}
	writeFile(t, path, claudeJSONL(t, claudeBlocks("assistant", "", blocks...)))
	p, hits, err := ReadChatNavigation(context.Background(), "claude", path, 0, false, "needle", "")
	if err != nil || len(hits) != 901 || p.Start != 0 {
		t.Fatalf("oversized record: hits=%d start=%d err=%v", len(hits), p.Start, err)
	}
	around, err := ReadChatPageAround(context.Background(), "claude", path, hits[400].Offset)
	if err != nil || len(around.Records) != 1 || len(around.Records[0].Chat) != 901 {
		t.Fatalf("around zero: %+v, %v", around, err)
	}
	if hits[400].ID != around.Records[0].Chat[400].ID || !strings.Contains(hits[400].Text, "NEEDLE") || len([]rune(hits[400].Text)) > 162 {
		t.Fatalf("exact identity or preview: %+v", hits[400])
	}
}

func TestChatNavigationCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	writeFile(t, path, claudeJSONL(t, claudeRecord("user", "hello", "")))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := ReadChatNavigation(ctx, "claude", path, 0, false, "hello", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled scan: %v", err)
	}
}

func TestReadPageAroundZeroStartsAtFirstRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	pageTranscript(t, path, 80, "")
	ctx := context.Background()
	p, err := ReadPageAround(ctx, "claude", path, 0)
	if err != nil || p.Start != 0 || p.End >= p.Size || len(pageTexts(p)) == 0 || pageTexts(p)[0] != "问题 0" {
		t.Fatalf("ordinary around zero: texts=%v span=%+v err=%v", pageTexts(p), p, err)
	}
	next, err := ReadPageAfter(ctx, "claude", path, p.End, PageMessages)
	if err != nil || next.Start != p.End || order(pageTexts(next)[0]) != order(pageTexts(p)[len(pageTexts(p))-1])+1 {
		t.Fatalf("ordinary continuation: %v %v", pageTexts(next), err)
	}
}
