package main

import (
	"bytes"
	"context"
	"io"
	"os"

	"loom/internal/agent/providers"
	"loom/internal/review"
)

// hookCommand is `loomd hook`: Claude's native hook for a Loom run. The
// event is recorded first; a PreToolUse of a file edit then snapshots the
// file's repository before the edit runs (FT174-01, review.RecordEditBase).
func hookCommand(in io.Reader) error {
	b, err := io.ReadAll(io.LimitReader(in, 16<<20+1))
	if err != nil {
		return err
	}
	if err := providers.ReceiveHook(bytes.NewReader(b)); err != nil {
		return err
	}
	if run := os.Getenv("LOOM_RUN_ID"); run != "" {
		review.RecordEditBase(context.Background(), run, b)
	}
	return nil
}
