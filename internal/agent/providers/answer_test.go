package providers

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeJSONL(t *testing.T, records []any, tail string) string {
	t.Helper()
	var b strings.Builder
	for _, r := range records {
		line, _ := json.Marshal(r)
		b.Write(line)
		b.WriteByte('\n')
	}
	b.WriteString(tail)
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// FT2-02: the full native text, whatever chunk boundary cuts a record or a
// multi-byte character, never a record that only mentions the id, never a
// record still being written, past a record too large to buffer.
func TestAnswerTexts(t *testing.T) {
	long := "## 结论\n\n" + strings.Repeat("限流根因在 `rate.go:42`，", 1300) // > 12000 runes
	claude := writeJSONL(t, []any{
		map[string]any{"type": "user", "uuid": "u1", "message": map[string]any{"role": "user", "content": "查一下"}},
		map[string]any{"type": "assistant", "uuid": "a1", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": long}}}},
		map[string]any{"type": "user", "uuid": "t1", "parentUuid": "a1", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "content": "a1 a2"}}}},
		map[string]any{"type": "user", "uuid": "big", "toolUseResult": strings.Repeat("x", 100<<10)},
		map[string]any{"type": "assistant", "uuid": "a2", "message": map[string]any{"content": "尾"}},
	}, `{"type":"assistant","uuid":"a3","message":{"content":"写到一半`)
	codex := writeJSONL(t, []any{
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "assistant", "id": "m1", "content": []any{map[string]any{"type": "output_text", "text": long}}}},
		map[string]any{"type": "event_msg", "payload": map[string]any{"type": "item_completed", "item": map[string]any{"type": "AgentMessage", "id": "m2", "content": []any{map[string]any{"type": "Text", "text": "第二段"}}}}},
	}, "")
	cases := []struct {
		engine, path string
		ids          []string
		want         map[string]string
	}{
		{"claude", claude, []string{"a1", "a2", "a3", "u1"}, map[string]string{"a1": long, "a2": "尾"}},
		{"codex", codex, []string{"m1", "m2"}, map[string]string{"m1": long, "m2": "第二段"}},
	}
	defer func(c, m int) { answerChunk, answerMaxRecord = c, m }(answerChunk, answerMaxRecord)
	for _, size := range []struct{ chunk, max int }{{7, 32 << 20}, {1000, 32 << 20}, {256 << 10, 32 << 20}, {500, 60 << 10}} {
		answerChunk, answerMaxRecord = size.chunk, size.max
		for _, c := range cases {
			got, err := AnswerTexts(context.Background(), c.engine, c.path, c.ids)
			if err != nil {
				t.Fatal(err)
			}

			if len(got) != len(c.want) {
				t.Fatalf("%s chunk %d max %d: ids %v, want %v", c.engine, size.chunk, size.max, keys(got), keys(c.want))
			}
			for id, text := range c.want {
				if got[id] != text {
					t.Fatalf("%s chunk %d max %d: %s = %.40q…, want %.40q…", c.engine, size.chunk, size.max, id, got[id], text)
				}
			}
		}
	}
}

func keys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
