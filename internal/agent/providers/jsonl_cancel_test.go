package providers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestJSONLCooperativeCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cancel.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"one"}
{"type":"two"}
`), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := jsonlFile{path: path, ctx: ctx}
	visited := 0
	err := f.read(nil, func(object) { visited++; cancel() })
	if !errors.Is(err, context.Canceled) || visited != 1 {
		t.Fatalf("parser did not stop between records: visited=%d err=%v", visited, err)
	}
	f.ctx = context.Background()
	if err := f.read(nil, func(object) { visited++ }); err != nil || visited != 2 {
		t.Fatalf("resume lost complete offset: visited=%d err=%v", visited, err)
	}
}
