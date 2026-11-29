package providers

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"loom/internal/agent/model"
)

// FT149-03: Claude Code 2.1.251+ tells a resume's SessionStart hook how long
// the session sat idle and what re-caching its context costs. The payloads in
// testdata are real (2.1.289, cache_cost-evidence/ss_probe.py).
func TestResumeSessionStartRecordsRecache(t *testing.T) {
	if isolate(t) {
		return
	}
	b, err := os.ReadFile("testdata/claude-sessionstart-resume.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var real []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var p map[string]any
		if err := json.Unmarshal([]byte(line), &p); err != nil {
			t.Fatal(err)
		}
		p["session_id"] = "root"
		real = append(real, p)
	}
	old := map[string]any{"hook_event_name": "SessionStart", "session_id": "root", "source": "resume"}
	odd := map[string]any{"hook_event_name": "SessionStart", "session_id": "root", "source": "resume",
		"seconds_since_last_response": "7205", "context_tokens": -1, "prompt_cache_likely_expired": "yes", "estimated_cache_write_usd": 0.5}
	for _, c := range []struct {
		name    string
		payload map[string]any
		want    string // idle tokens expired usd; "" = nothing recorded
	}{
		{"expired", real[0], "7205 480240 true 1.8009"},
		{"warm", real[1], "2 480240 false 1.8009"},
		{"old CLI without the fields", old, ""},
		{"wrong types are left out", odd, "- 0 - 0.5"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := hookRun(t, "recache-run")
			hook(t, c.payload)
			if got := recacheText(team(m).Agents[0].Usage.Recache); got != c.want {
				t.Fatalf("recache = %q, want %q", got, c.want)
			}
		})
	}
	t.Run("a later start clears it", func(t *testing.T) {
		m := hookRun(t, "recache-clear")
		hook(t, real[0])
		hook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": "root", "source": "clear"})
		if r := team(m).Agents[0].Usage.Recache; r != nil {
			t.Fatalf("recache after /clear = %+v", r)
		}
	})
}

func recacheText(r *model.Recache) string {
	if r == nil {
		return ""
	}
	idle, expired, usd := "-", "-", "-"
	if r.Idle != nil {
		idle = strconv.Itoa(*r.Idle)
	}
	if r.Expired != nil {
		expired = strconv.FormatBool(*r.Expired)
	}
	if r.USD != nil {
		usd = strconv.FormatFloat(*r.USD, 'f', -1, 64)
	}
	return fmt.Sprintf("%s %d %s %s", idle, r.Tokens, expired, usd)
}
