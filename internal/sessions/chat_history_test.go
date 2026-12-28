package sessions

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func historyClaudeTurn(uuid, text string, at time.Time) map[string]any {
	return map[string]any{
		"type": "user", "uuid": uuid, "timestamp": at.UTC().Format(time.RFC3339Nano),
		"message": map[string]any{"role": "user", "content": text},
	}
}

func TestReadChatUserTurnsPageWalksOlderRecordsBounded(t *testing.T) {
	base := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "s.jsonl")
	records := []any{
		historyClaudeTurn("u1", "first", base),
		map[string]any{"type": "user", "uuid": "meta", "isMeta": true, "timestamp": base.Add(time.Second).Format(time.RFC3339Nano),
			"message": map[string]any{"role": "user", "content": "meta"}},
		historyClaudeTurn("u2", "second", base.Add(2*time.Second)),
		map[string]any{"type": "assistant", "uuid": "a1", "timestamp": base.Add(3 * time.Second).Format(time.RFC3339Nano),
			"message": map[string]any{"role": "assistant", "content": "reply"}},
		historyClaudeTurn("u3", "third", base.Add(4*time.Second)),
	}
	writeFile(t, path, claudeJSONL(t, records...))

	page, err := ReadChatUserTurnsPage(context.Background(), "claude", path, 0, 2, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if page.Complete || page.Before <= 0 || page.Damaged {
		t.Fatalf("page must stop before the start with more older records: %+v", page)
	}
	if got := chatTurnTexts(page.Turns); strings.Join(got, ",") != "second,third" {
		t.Fatalf("first page = %v, want second,third", got)
	}
	offset := page.Turns[0].Offset
	page2, err := ReadChatUserTurnsPage(context.Background(), "claude", path, offset, 2, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if !page2.Complete || page2.Before != 0 {
		t.Fatalf("second page should reach the start: %+v", page2)
	}
	if got := chatTurnTexts(page2.Turns); strings.Join(got, ",") != "first" {
		t.Fatalf("second page = %v, want first", got)
	}
	if len(page.Turns) > 0 {
		line, _, err := ReadRecordAt(context.Background(), path, page.Turns[0].Offset, maxChatImageRecord)
		if err != nil || !strings.Contains(string(line), `"u2"`) {
			t.Fatalf("offset %d does not point at u2: %s %v", page.Turns[0].Offset, line, err)
		}
	}
	// A cursor inside a record must be rejected.
	if _, err := ReadChatUserTurnsPage(context.Background(), "claude", path, page.Turns[0].Offset+3, 2, 1<<20); !errors.Is(err, ErrBadCursor) {
		t.Fatalf("mid-record before must return ErrBadCursor, got %v", err)
	}
}

func TestReadChatUserTurnsPageDedupesNativeIDsAndReportsDamage(t *testing.T) {
	base := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "s.jsonl")
	body := claudeJSONL(t,
		historyClaudeTurn("same", "repeat my prompt", base),
		historyClaudeTurn("u2", "different prompt", base.Add(time.Second)),
		historyClaudeTurn("same", "repeat my prompt", base.Add(2*time.Second)),
	)
	body += "{\"type\":\"user\",\"uuid\":\"broken\"\n"
	writeFile(t, path, body)
	page, err := ReadChatUserTurnsPage(context.Background(), "claude", path, 0, 10, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if !page.Damaged {
		t.Fatal("a broken user record must set Damaged")
	}
	if len(page.Turns) != 2 {
		t.Fatalf("turns = %+v, want 2 deduplicated prompts", page.Turns)
	}
	if page.Turns[0].Text != "repeat my prompt" || page.Turns[1].Text != "different prompt" {
		t.Fatalf("unexpected turns: %+v", page.Turns)
	}
}

func TestReadChatUserTurnsPageFilteredNoProgressIsBounded(t *testing.T) {
	base := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "s.jsonl")
	// A single large assistant record (not a user prompt) with a small budget
	// cannot make progress; the page reports that before stays unchanged.
	big := strings.Repeat("x", 64<<10)
	body := claudeJSONL(t, map[string]any{"type": "assistant", "uuid": "a1", "timestamp": base.Format(time.RFC3339Nano),
		"message": map[string]any{"role": "assistant", "content": big}})
	writeFile(t, path, body)
	page, err := ReadChatUserTurnsPage(context.Background(), "claude", path, 0, 10, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if page.Complete || len(page.Turns) != 0 || page.Scanned > 2048 {
		t.Fatalf("tiny budget page = %+v (body %d bytes)", page, len(body))
	}
	// Cancellation reaches the bounded reader.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ReadChatUserTurnsPage(ctx, "claude", path, 0, 10, 1<<20); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled read err = %v", err)
	}
	_ = os.ErrNotExist
}

func chatTurnTexts(turns []ChatUserTurn) []string {
	out := make([]string, len(turns))
	for i, t := range turns {
		out[i] = t.Text
	}
	return out
}
