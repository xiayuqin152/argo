package sessions

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

type boundedCancelSequenceContext struct {
	context.Context
	remaining int
}

func (c *boundedCancelSequenceContext) Err() error {
	if c.remaining == 0 {
		return context.Canceled
	}
	c.remaining--
	return nil
}

func TestBoundedChatOpenHonorsCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "partial.jsonl")
	writeFile(t, path, strings.Repeat("x", 4*pageChunk))
	ctx := &boundedCancelSequenceContext{Context: context.Background(), remaining: 3}
	if _, err := ReadBoundedChatPage(ctx, "claude", path, "", "before", boundedIdentity()); !errors.Is(err, context.Canceled) {
		t.Fatalf("partial-tail scan ignored cancellation: %v", err)
	}
}
