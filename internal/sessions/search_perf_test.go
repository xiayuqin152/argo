package sessions

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSearchPerformance is the v1.38 acceptance fixture: 2000 transcripts
// (~500 MB) with the keyword in real user/assistant messages. Run with:
//
//	LOOM_SEARCH_PERF=1 go test ./internal/sessions -run TestSearchPerformance -v
//
// It reports the first-snippet time and the total search time. The fixture is
// generated into a temporary directory and removed by t.TempDir.
func TestSearchPerformance(t *testing.T) {
	if os.Getenv("LOOM_SEARCH_PERF") == "" {
		t.Skip("set LOOM_SEARCH_PERF=1 to generate and search 2000 transcripts")
	}
	rg := searchRG(t)
	ix, home, _ := newIndex(t)

	const files = 2000
	const recordsPerFile = 50
	const filler = 5000
	type perfMessage struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	}
	// Field order matters: the index recognizes a record from its first
	// 2 KiB, exactly like the CLIs' own compact records.
	type perfRecord struct {
		Type      string      `json:"type"`
		CWD       string      `json:"cwd"`
		Timestamp string      `json:"timestamp"`
		UUID      string      `json:"uuid"`
		Message   perfMessage `json:"message"`
	}
	record := func(v perfRecord) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	pad := strings.Repeat("lorem ipsum dolor sit amet ", filler/27+1)
	var body strings.Builder
	body.WriteString(record(perfRecord{
		Type: "user", CWD: "/perf", Timestamp: "2026-11-01T10:00:00Z", UUID: "u0",
		Message: perfMessage{Role: "user", Content: "PERF_NEEDLE " + pad},
	}) + "\n")
	body.WriteString(record(perfRecord{
		Type: "assistant", CWD: "/perf", Timestamp: "2026-11-01T10:00:01Z", UUID: "a0",
		Message: perfMessage{Role: "assistant", Content: []any{map[string]any{"type": "text", "text": "PERF_NEEDLE answer " + pad}}},
	}) + "\n")
	tool := record(perfRecord{
		Type: "user", CWD: "/perf", Timestamp: "2026-11-01T10:00:02Z",
		Message: perfMessage{Role: "user", Content: []any{map[string]any{"type": "tool_result", "tool_use_id": "t", "content": pad}}},
	}) + "\n"
	for i := 2; i < recordsPerFile; i++ {
		body.WriteString(tool)
	}
	content := body.String()
	dir := filepath.Join(home, ".claude", "projects", "-perf")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for i := 0; i < files; i++ {
		path := filepath.Join(dir, fmt.Sprintf("5f0c6a7e-0000-4000-8000-%012d.jsonl", i))
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		older := now.Add(-time.Duration(i) * time.Second)
		if err := os.Chtimes(path, older, older); err != nil {
			t.Fatal(err)
		}
	}
	total := int64(len(content)) * files
	warm := time.Now()
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	warmMS := time.Since(warm).Milliseconds()
	list, err := ix.List(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != files {
		t.Fatalf("indexed sessions = %d, want %d", len(list), files)
	}

	start := time.Now()
	res, err := ix.Search(context.Background(), SearchOptions{Query: "PERF_NEEDLE", Limit: 50, RG: rg})
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	if len(res.Sessions) != 50 {
		t.Fatalf("sessions = %d, want 50", len(res.Sessions))
	}
	result := map[string]any{
		"files": files, "bytes": total, "warmScanMs": warmMS,
		"firstSnippetMs": res.FirstMS, "totalMs": elapsed.Milliseconds(), "sessions": len(res.Sessions),
	}
	b, _ := json.Marshal(result)
	fmt.Printf("PERF %s\n", b)
	if out := os.Getenv("LOOM_SEARCH_PERF_OUT"); out != "" {
		if err := os.WriteFile(filepath.Join(out, "perf.json"), append(b, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
}
