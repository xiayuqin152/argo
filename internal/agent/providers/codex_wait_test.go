package providers

import (
	"os"
	"path/filepath"
	"testing"

	"loom/internal/agent/model"
)

// FT94-02: Codex's code-mode `wait {cell_id}` waits for its own script (the
// exec call whose output said "Script running with cell ID N"), not for a
// sub-Agent; `wait_agent {timeout_ms}` does. The output line keeps the key
// order of a real Codex 0.163 rollout (timestamp, ordinal, type first), so
// the reader's skip of undecoded tool output is exercised.
func TestCodexWaitSaysWhatItWaitsFor(t *testing.T) {
	t.Parallel()
	running := `{"timestamp":"2026-01-01T00:00:02Z","ordinal":2,"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"c-build","output":"Script running with cell ID 93\nWall time 1.9 seconds\nOutput:\n"}}` + "\n"
	build := encoded(t, native("response_item", object{"type": "custom_tool_call", "call_id": "c-build", "name": "exec", "input": `const r = await tools.exec_command({cmd:"make build"})`}, 1))
	wait := func(name string, in object) string { return encoded(t, call("w1", name, in, 3)) }
	for _, tc := range []struct {
		name, body, want string
	}{
		{"its own script", build + running + wait("wait", object{"cell_id": "93", "yield_time_ms": 1000, "max_tokens": 5000}), "等命令：" + codexExecActivity(`tools.exec_command({cmd:"make build"})`)},
		{"a cell this rollout never started", wait("wait", object{"cell_id": "7", "yield_time_ms": 1000}), "等命令输出"},
		{"a sub-Agent", wait("wait_agent", object{"timeout_ms": 30000}), "等待子 Agent"},
		{"wait without a cell", wait("wait", object{"timeout_ms": 30000}), "等待子 Agent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "root.jsonl")
			if err := os.WriteFile(path, []byte(encoded(t, codexMeta("root", "", ""))+tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			c := newCodexCollector(model.Agent{ID: "root", Status: model.Unknown})
			if err := c.parse(path, "root"); err != nil {
				t.Fatal(err)
			}
			if got := c.agents["root"].Activity; got != tc.want {
				t.Fatalf("activity %q, want %q", got, tc.want)
			}
		})
	}
}
