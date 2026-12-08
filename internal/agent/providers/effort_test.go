package providers

import (
	"encoding/json"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func TestClaudeEffortWireAndFallback(t *testing.T) {
	t.Parallel()

	// 1. applyWire path: assistant effort, user local-command-stdout, system local_command
	for _, tc := range []struct {
		name, line, want string
	}{
		{"assistant effort", `{"type":"assistant","uuid":"a1","timestamp":"2026-12-08T01:00:00Z","effort":"high","message":{"role":"assistant","model":"claude-sonnet-5-5","content":[{"type":"text","text":"ok"}]}}`, "high"},
		{"user local-command-stdout", `{"type":"user","uuid":"u1","timestamp":"2026-12-08T01:00:01Z","message":{"role":"user","content":"<local-command-stdout>Set effort level to ` + "`xhigh`" + `</local-command-stdout>"}}`, "xhigh"},
		{"system local_command", `{"type":"system","subtype":"local_command","uuid":"s1","timestamp":"2026-12-08T01:00:02Z","content":"<local-command-stdout>Effort level set to max.</local-command-stdout>"}`, "max"},
	} {
		t.Run("wire/"+tc.name, func(t *testing.T) {
			f := newClaudeFile("")
			var w claudeWireRecord
			if err := json.Unmarshal([]byte(tc.line), &w); err != nil {
				t.Fatal(err)
			}
			var a model.Agent
			if fb, err := f.applyWire(&w, &a, nil, map[string]string{}, time.Time{}); err != nil || fb {
				t.Fatalf("applyWire fb=%v err=%v", fb, err)
			}
			if a.Effort != tc.want {
				t.Fatalf("Effort = %q, want %q", a.Effort, tc.want)
			}
			if cloned := a.Clone(); cloned.Effort != tc.want {
				t.Fatalf("Clone dropped Effort: %q", cloned.Effort)
			}
		})
		t.Run("fallback/"+tc.name, func(t *testing.T) {
			f := newClaudeFile("")
			var o object
			if err := json.Unmarshal([]byte(tc.line), &o); err != nil {
				t.Fatal(err)
			}
			var a model.Agent
			f.applyRecord(o, &a, nil, map[string]string{}, time.Time{})
			if a.Effort != tc.want {
				t.Fatalf("applyRecord Effort = %q, want %q", a.Effort, tc.want)
			}
		})
	}
}

func TestCodexEffortWireAndFallback(t *testing.T) {
	t.Parallel()
	lines := []struct {
		name, line, want string
	}{
		{"turn_context effort", `{"timestamp":"2026-12-08T01:00:00Z","type":"turn_context","payload":{"model":"gpt-6.1-sol","effort":"medium"}}`, "medium"},
		{"turn_context reasoning_effort", `{"timestamp":"2026-12-08T01:00:01Z","type":"turn_context","payload":{"model":"gpt-6.1-sol","reasoning_effort":"high"}}`, "high"},
		{"thread_settings_applied effort", `{"timestamp":"2026-12-08T01:00:02Z","type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model":"gpt-6-astra","reasoning_effort":"xhigh"}}}`, "xhigh"},
		{"thread_settings_applied collab", `{"timestamp":"2026-12-08T01:00:03Z","type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model":"gpt-6-astra","collaboration_mode":{"settings":{"reasoning_effort":"low"}}}}}`, "low"},
	}
	for _, tc := range lines {
		t.Run("wire/"+tc.name, func(t *testing.T) {
			c := newCodexCollector(model.Agent{ID: "root"})
			f := &codexFile{seen: map[string]bool{}}
			if err := c.codexApplyWire(f, "root", []byte(tc.line)); err != nil {
				t.Fatal(err)
			}
			if got := c.agents["root"].Effort; got != tc.want {
				t.Fatalf("codexApplyWire Effort = %q, want %q", got, tc.want)
			}
		})
		t.Run("fallback/"+tc.name, func(t *testing.T) {
			c := newCodexCollector(model.Agent{ID: "root"})
			f := &codexFile{seen: map[string]bool{}}
			var o object
			if err := json.Unmarshal([]byte(tc.line), &o); err != nil {
				t.Fatal(err)
			}
			c.apply(f, "root", o)
			if got := c.agents["root"].Effort; got != tc.want {
				t.Fatalf("apply Effort = %q, want %q", got, tc.want)
			}
		})
	}
}
