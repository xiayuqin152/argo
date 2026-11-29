package server

import (
	"strings"
	"testing"

	"loom/internal/agent/model"
)

func TestLeadErrorForHealCard(t *testing.T) {
	t.Parallel()
	a := model.Agent{
		Upstream: true,
		Entries: []model.Entry{
			{Role: "error", Text: "old failure"},
			{Role: "assistant", Text: "still working"},
			{Role: "error", Text: "API Error: 429 Too Many Requests"},
		},
	}
	text, upstream := leadError(a)
	if !upstream || !strings.Contains(text, "429") || strings.Contains(text, "old") {
		t.Fatalf("lead error: %q %v", text, upstream)
	}
	if text, _ := leadError(model.Agent{}); text != "" {
		t.Fatalf("no error entry: %q", text)
	}
}
