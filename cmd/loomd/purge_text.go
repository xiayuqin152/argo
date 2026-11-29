package main

import (
	"context"

	"loom/internal/control"
	"loom/internal/statefile"
)

// textRewrittenMethod tells serve that an extension purge in another process
// rewrote message text serve may hold in memory (BG123-01): serve lets the
// owners of those files take them back.
const textRewrittenMethod = "state.text-rewritten"

func handleTextRewritten(c *control.Server) {
	c.Handle(textRewrittenMethod, func(context.Context, control.Request) (any, error) {
		statefile.TextRewritten()
		return map[string]bool{"ok": true}, nil
	})
}
