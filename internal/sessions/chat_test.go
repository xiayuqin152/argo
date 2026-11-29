package sessions

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestChatPagesIncrementalCompleteLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	var data []byte
	for i := 0; i < 650; i++ {
		raw, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"content": fmt.Sprintf("问题 %d", i)}})
		data = append(append(data, raw...), '\n')
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	p, err := ReadChatPage(ctx, "claude", path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if p.Start == 0 || len(p.Records) > 300 || p.End != int64(len(data)) {
		t.Fatalf("unbounded page: %+v", p)
	}
	count := 0
	seen := map[string]bool{}
	for {
		for _, r := range p.Records {
			for _, it := range r.Chat {
				if seen[it.ID] {
					t.Fatal("duplicate fallback identity", it.ID)
				}
				seen[it.ID] = true
				count++
			}
		}
		if p.Start == 0 {
			break
		}
		p, err = ReadChatPage(ctx, "claude", path, p.Start)
		if err != nil {
			t.Fatal(err)
		}
	}
	if count != 650 {
		t.Fatal("lost records", count)
	}
	end := int64(len(data))
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	partial := `{"type":"assistant","uuid":"new","message":{"content":"新回答"}}`
	f.WriteString(partial)
	f.Close()
	p, err = ReadChatPageAfter(ctx, "claude", path, end)
	if err != nil {
		t.Fatal(err)
	}
	if p.End != end || len(p.Records) != 0 {
		t.Fatal("partial JSONL consumed", p)
	}
	f, _ = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	f.WriteString("\n")
	f.Close()
	p, err = ReadChatPageAfter(ctx, "claude", path, end)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Records) != 1 || p.Records[0].Chat[0].Text != "新回答" || p.Records[0].Chat[0].Offset != end {
		t.Fatalf("incremental row: %+v", p)
	}
}
