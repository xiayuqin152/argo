package providers

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
)

// webSearchCall and webSearchResult are the real record shapes: Claude Code
// 2.1.289 transcripts (toolUseResult) and its stream-json (tool_use_result).
func webSearchCall(ts, id, query string, more ...any) object {
	return claudeAssistant(ts, "tool_use", append([]any{object{"type": "tool_use", "id": id, "name": "WebSearch", "input": object{"query": query}}}, more...)...)
}

func webSearchResult(ts, id, key string, result any) object {
	o := claudeRec("user", ts, object{"role": "user", "content": []any{object{"type": "tool_result", "tool_use_id": id, "content": "Web search results for query"}}}, nil)
	if result != nil {
		o[key] = result
	}
	return o
}

func searched(n float64) object {
	return object{"query": "q", "results": []any{"I'll search for information on this."}, "durationSeconds": 2.65, "searchCount": n}
}

// FT101-01: a WebSearch result with searchCount 0 ran no search. Its step,
// and the activity line while it is still this call, say so; the agent
// counts known and empty outcomes. Without the field nothing is claimed.
func TestClaudeWebSearchOutcome(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("搜", 200)
	read := object{"type": "tool_use", "id": "r1", "name": "Read", "input": object{"file_path": "/x/a.go"}}
	cases := []struct {
		name        string
		query       string
		key         string
		result      any
		alsoRead    bool // a parallel Read call is the latest activity
		known, empt int
		step        string
		activity    string
	}{
		{name: "ran none", query: "orca", key: "toolUseResult", result: searched(0), known: 1, empt: 1, step: "搜索 orca（没有真正搜索）", activity: "搜索 orca（没有真正搜索）"},
		{name: "ran", query: "orca", key: "toolUseResult", result: searched(1), known: 1, step: "搜索 orca", activity: "搜索 orca"},
		{name: "field missing", query: "orca", key: "toolUseResult", result: object{"query": "orca"}, step: "搜索 orca", activity: "搜索 orca"},
		{name: "error result", query: "orca", key: "toolUseResult", result: "Error: denied", step: "搜索 orca", activity: "搜索 orca"},
		{name: "stream-json key", query: "orca", key: "tool_use_result", result: searched(0), known: 1, empt: 1, step: "搜索 orca（没有真正搜索）", activity: "搜索 orca（没有真正搜索）"},
		{name: "activity moved on", query: "orca", key: "toolUseResult", result: searched(0), alsoRead: true, known: 1, empt: 1, step: "搜索 orca（没有真正搜索）", activity: "读 a.go"},
		{name: "long multibyte query", query: long, key: "toolUseResult", result: searched(0), known: 1, empt: 1, step: model.Clip("搜索 "+long, 160-utf8.RuneCountInString(model.Unsearched)) + model.Unsearched},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var call object
			if c.alsoRead {
				call = webSearchCall("2026-11-01T10:00:00Z", "s1", c.query, read)
			} else {
				call = webSearchCall("2026-11-01T10:00:00Z", "s1", c.query)
			}
			a, _ := claudeStateOf(t, claudePrompt("2026-11-01T09:59:59Z", "look it up"), call, webSearchResult("2026-11-01T10:00:03Z", "s1", c.key, c.result))
			if a.WebSearch.Known != c.known || a.WebSearch.Empty != c.empt {
				t.Fatalf("counts = %+v, want known %d empty %d", a.WebSearch, c.known, c.empt)
			}
			var step string
			for _, s := range a.Steps {
				if strings.HasPrefix(s.Text, "搜索") {
					step = s.Text
				}
			}
			if step != c.step {
				t.Fatalf("step = %q, want %q", step, c.step)
			}
			if c.activity != "" && a.Activity != c.activity {
				t.Fatalf("activity = %q, want %q", a.Activity, c.activity)
			}
			if utf8.RuneCountInString(step) > 160 {
				t.Fatalf("step has %d runes", utf8.RuneCountInString(step))
			}
		})
	}
}

// A task's stream counts every empty search, a subagent's too, onto the task
// record that `task result` and `task wait` print from; its member view
// marks the lead's own step.
func TestTaskCountsEmptySearches(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	meta := TaskMeta{ID: "searchy", CLI: "dscc", Profile: "DSCC Flash", Engine: "claude", Autonomy: AutonomyReadonly, ProtocolVersion: TaskProtocolVersion, Status: TaskRunning, Created: time.Now()}
	dir := writeTaskFixture(t, meta, "research")
	sub := webSearchResult("2026-11-01T10:00:05Z", "s3", "tool_use_result", searched(0))
	sub["parent_tool_use_id"] = "agent-1"
	writeLines(t, filepath.Join(dir, "events.jsonl"),
		webSearchCall("2026-11-01T10:00:00Z", "s1", "orca"),
		webSearchResult("2026-11-01T10:00:01Z", "s1", "tool_use_result", searched(0)),
		webSearchCall("2026-11-01T10:00:02Z", "s2", "xterm"),
		webSearchResult("2026-11-01T10:00:03Z", "s2", "tool_use_result", searched(2)),
		sub,
		webSearchResult("2026-11-01T10:00:06Z", "s4", "tool_use_result", object{"query": "no count"}),
		object{"type": "result", "is_error": false, "result": "done"})
	finishTask(&meta, nil)
	if meta.EmptySearches != 2 {
		t.Fatalf("empty searches = %d, want 2", meta.EmptySearches)
	}
	if err := writeTask(meta); err != nil {
		t.Fatal(err)
	}
	var member taskMember
	if err := member.refresh(meta.ID, "lead"); err != nil {
		t.Fatal(err)
	}
	if member.agent.Profile != "DSCC Flash" {
		t.Fatalf("member profile = %q, want the task's profile", member.agent.Profile) // BG185-02
	}
	if w := member.agent.WebSearch; w.Known != 2 || w.Empty != 1 {
		t.Fatalf("member searches = %+v", w)
	}
	if got := member.agent.Steps[0].Text; got != "搜索 orca"+model.Unsearched {
		t.Fatalf("member step = %q", got)
	}
}
