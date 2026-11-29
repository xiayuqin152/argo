package providers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
)

// A /model change is visible before the next turn and does not reopen the
// completed one; the managed and hand-started readers share that metadata.
func TestCodexModelSettingsAfterLastTurn(t *testing.T) {
	t.Parallel()
	initial := encoded(t, codexMeta("root", "", "")) +
		`{"timestamp":"2026-01-01T00:00:01Z","type":"turn_context","payload":{"cwd":"/w","model":"gpt-6.1-sol"}}` + "\n" +
		`{"timestamp":"2026-01-01T00:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"total_tokens":42},"model_context_window":1000}}}` + "\n" +
		`{"timestamp":"2026-01-01T00:00:03Z","type":"event_msg","payload":{"type":"task_complete"}}` + "\n"
	settings := `{"timestamp":"2026-01-01T00:00:04Z","type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model":"gpt-6-astra","collaboration_mode":{"settings":{"model":"gpt-6-astra"}}}}}` + "\n"
	cp := filepath.Join(t.TempDir(), "root.jsonl")
	if err := os.WriteFile(cp, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}
	c := newCodexCollector(model.Agent{ID: "root", Name: "Lead", Status: model.Unknown})
	if err := c.parse(cp, "root"); err != nil {
		t.Fatal(err)
	}
	if got := c.agents["root"].Usage.Model; got != "gpt-6.1-sol" {
		t.Fatalf("initial codex model = %q", got)
	}
	if u, ok := manualUsage("codex", cp); !ok || u.Model != "gpt-6.1-sol" {
		t.Fatalf("initial manual codex model = %+v %v", u, ok)
	}
	f, err := os.OpenFile(cp, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(settings); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.parse(cp, "root"); err != nil {
		t.Fatal(err)
	}
	lead := c.agents["root"]
	if lead.Usage.Model != "gpt-6-astra" || lead.Status != model.Done || lead.Usage.Context != 42 || lead.Usage.Window != 1000 {
		t.Fatalf("codex current metadata = model %q, status %q, usage %+v", lead.Usage.Model, lead.Status, lead.Usage)
	}
	if u, ok := manualUsage("codex", cp); !ok || u.Model != "gpt-6-astra" || u.Context != 42 || u.Window != 1000 {
		t.Fatalf("manual codex current metadata = %+v %v", u, ok)
	}
}

// Model metadata survives a tail without accounting, including when the last
// accounting record fell outside the bounded wide tail. HasUsage remains false.
func TestCodexModelWithoutAccounting(t *testing.T) {
	t.Parallel()
	const id = "01a191b3-fd10-7ea1-8ee9-e6ed6176714c"
	settings := `{"timestamp":"2026-01-01T00:00:04Z","type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"model":"gpt-6-astra"}}}` + "\n"
	for _, tc := range []struct {
		name          string
		oldAccounting bool
	}{
		{name: "new-session"},
		{name: "accounting-before-wide-tail", oldAccounting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, cwd := t.TempDir(), t.TempDir()
			path := filepath.Join(home, "sessions", "2026", "11", "01", "rollout-"+id+".jsonl")
			records := `{"type":"session_meta","payload":{"id":"` + id + `","cwd":"` + cwd + `"}}` + "\n"
			if tc.oldAccounting {
				records += `{"timestamp":"2026-01-01T00:00:01Z","type":"turn_context","payload":{"model":"gpt-6.1-sol"}}` + "\n" +
					`{"timestamp":"2026-01-01T00:00:02Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"total_tokens":42},"model_context_window":1000}}}` + "\n" +
					`{"timestamp":"2026-01-01T00:00:03Z","type":"event_msg","payload":{"type":"task_complete"}}` + "\n" +
					`{"type":"response_item","payload":{"type":"custom_tool_call_output","output":"` + strings.Repeat("x", int(manualWideTailBytes)+1024) + `"}}` + "\n"
			}
			mustWrite(t, path, records+settings)

			c := newCodexCollector(model.Agent{ID: id, Status: model.Unknown})
			if err := c.parse(path, id); err != nil {
				t.Fatal(err)
			}
			managed := c.agents[id]
			if managed.Usage.Model != "gpt-6-astra" {
				t.Fatalf("managed model = %q", managed.Usage.Model)
			}
			if tc.oldAccounting && (managed.Status != model.Done || managed.Usage.Context != 42 || managed.Usage.Window != 1000) {
				t.Fatalf("managed accounting/state = %+v, status %q", managed.Usage, managed.Status)
			}
			u, hasAccounting := manualUsage("codex", path)
			if u.Model != "gpt-6-astra" || hasAccounting || u.Context != 0 || u.Window != 0 || u.Source != "" || !u.At.IsZero() {
				t.Fatalf("tail metadata = %+v, accounting %v", u, hasAccounting)
			}

			f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			s, ok := DetectManualSession("codex", []ForegroundProcess{{PID: os.Getpid(), Name: "codex", CWD: cwd}})
			if !ok || s.ID != id || s.Binding != "process-fd" {
				t.Fatalf("binding = %+v, %v", s, ok)
			}
			if s.Usage.Model != "gpt-6-astra" || s.HasUsage || s.Usage.Context != 0 || s.Usage.Window != 0 || s.Usage.Source != "" || !s.Usage.At.IsZero() {
				t.Fatalf("bound metadata = %+v, HasUsage %v", s.Usage, s.HasUsage)
			}
		})
	}
}

// cli_more 缺口 2/8: the model name comes from the native records when the
// statusLine is missing (a wrapper without the merge): Claude's latest
// assistant message.model (never Claude Code's own "<synthetic>" records) and
// Codex's latest turn_context.model, which a /model inside the CLI changes.
func TestUsageModelFromNativeRecords(t *testing.T) {
	t.Parallel()
	msg := func(second int, name string) object {
		return claudeRec("assistant", at(second), object{"role": "assistant", "model": name, "stop_reason": "end_turn",
			"content": []any{object{"type": "text", "text": "ok"}}, "usage": object{"input_tokens": 10.0, "output_tokens": 2.0}}, nil)
	}
	p := filepath.Join(t.TempDir(), "s.jsonl")
	records := encoded(t, msg(1, "deepseek-v4.1-flash"), msg(2, "kimi-k3"), msg(3, "<synthetic>"))
	if err := os.WriteFile(p, []byte(records), 0600); err != nil {
		t.Fatal(err)
	}
	s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
	if err := parseClaude(p, &s.Agents[0], &s, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if got := s.Agents[0].Usage.Model; got != "kimi-k3" {
		t.Fatalf("claude model = %q", got)
	}
	if u, ok := usageFromRecords("claude", []byte(records)); !ok || u.Model != "kimi-k3" {
		t.Fatalf("manual claude usage = %+v %v", u, ok)
	}

	// Raw lines in Codex's own field order (timestamp, type, payload): the
	// record filter reads the leading type without decoding.
	meta := encoded(t, codexMeta("root", "", ""))
	rollout := meta +
		`{"timestamp":"2026-01-01T00:00:01Z","type":"turn_context","payload":{"cwd":"/w","model":"gpt-6-astra"}}` + "\n" +
		`{"timestamp":"2026-01-01T00:00:02Z","type":"turn_context","payload":{"cwd":"/w","model":"gpt-6.1-sol"}}` + "\n" +
		`{"timestamp":"2026-01-01T00:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"total_tokens":42},"model_context_window":1000}}}` + "\n"
	cp := filepath.Join(t.TempDir(), "root.jsonl")
	if err := os.WriteFile(cp, []byte(rollout), 0600); err != nil {
		t.Fatal(err)
	}
	c := newCodexCollector(model.Agent{ID: "root", Name: "Lead", Status: model.Unknown})
	if err := c.parse(cp, "root"); err != nil {
		t.Fatal(err)
	}
	if got := c.agents["root"].Usage.Model; got != "gpt-6.1-sol" {
		t.Fatalf("codex model = %q", got)
	}
	if u, ok := usageFromRecords("codex", []byte(rollout)); !ok || u.Model != "gpt-6.1-sol" || u.Window != 1000 {
		t.Fatalf("manual codex usage = %+v %v", u, ok)
	}
}
