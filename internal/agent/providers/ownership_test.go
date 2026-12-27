package providers

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func TestClaudeCompactionLogicalParentOwnershipAndOpenToolCall(t *testing.T) {
	t.Parallel()

	t.Run("open tool call bridges compact_boundary via logicalParentUuid", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "tool-compact.jsonl")
		u1 := claudePrompt(at(1), "Run checks")
		u1["uuid"] = "u1"
		a1 := claudeToolUse(at(2), "call-1")
		a1["uuid"], a1["parentUuid"] = "a1", "u1"
		cb1 := claudeRec("system", at(3), nil, object{
			"uuid":              "cb1",
			"subtype":           "compact_boundary",
			"parentUuid":        nil,
			"logicalParentUuid": "a1",
			"compactMetadata":   object{"trigger": "auto"},
		})
		cs1 := claudeRec("user", at(4), object{"role": "user", "content": "Compacted summary"}, object{
			"uuid":             "cs1",
			"parentUuid":       "cb1",
			"isCompactSummary": true,
		})
		r1 := claudeRec("user", at(5), object{
			"role": "user",
			"content": []any{
				object{"type": "tool_result", "tool_use_id": "call-1", "content": "all green"},
			},
		}, object{"uuid": "r1", "parentUuid": "cs1"})
		a2 := claudeAssistant(at(6), "end_turn", object{"type": "text", "text": "Checks passed"})
		a2["uuid"], a2["parentUuid"] = "a2", "r1"

		writeLines(t, path, u1, a1, cb1, cs1, r1, a2)

		f := newClaudeFile(path)
		var agent model.Agent
		if err := f.parse(&agent, nil, nil, time.Time{}); err != nil {
			t.Fatal(err)
		}
		if len(f.calls) != 0 {
			t.Fatalf("open tool call not settled across compact_boundary: %+v", f.calls)
		}
		if agent.Status != model.Done || !agent.StatusAt.Equal(when(at(6))) {
			t.Fatalf("status=%s at %v, want Done at %s", agent.Status, agent.StatusAt, at(6))
		}
		if len(agent.UserTurns) != 1 {
			t.Fatalf("userTurns=%+v, want 1", agent.UserTurns)
		}
		owner := agent.UserTurns[0].Owner
		if len(agent.Steps) != 1 || agent.Steps[0].Call == nil || agent.Steps[0].Call.ID != "call-1" || !agent.Steps[0].Ended {
			t.Fatalf("tool step did not settle across compact_boundary: %+v", agent.Steps)
		}
		note, ok := model.LastTurnNote(&agent)
		if !ok || note.Text != "Checks passed" {
			t.Fatalf("last turn note=%+v ok=%v, want %q", note, ok, "Checks passed")
		}
		if agent.Entries[len(agent.Entries)-1].Owner != owner {
			t.Fatalf("post-compaction reply owner=%p, want %p", agent.Entries[len(agent.Entries)-1].Owner, owner)
		}

		// SessionReader (transcript export / RecordLink) must also match call-1 across compact_boundary.
		sr := NewSessionReader("claude")
		for _, rec := range []object{u1, a1, cb1, cs1} {
			if rec["type"] == "system" {
				raw, err := json.Marshal(rec)
				if err != nil {
					t.Fatal(err)
				}
				sr.RecordLink(raw)
				continue
			}
			sr.Record(rec)
		}
		_, _, results, _ := sr.Record(r1)
		if len(results) != 1 || results[0].Call == nil || results[0].Call.ID != "call-1" {
			t.Fatalf("SessionReader failed to match tool_result across compact_boundary: %+v", results)
		}
	})

	t.Run("persona relay does not hijack owner turn across compact_boundary", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "relay-compact.jsonl")
		u1 := claudePrompt(at(1), "Finish the migration")
		u1["uuid"] = "u1"
		a1 := claudeToolUse(at(2), "call-owner")
		a1["uuid"], a1["parentUuid"] = "a1", "u1"
		relay := decodeObj(t, personaMidTurnNativeJSON(t, "relay-1", "src-1", at(3), "/w", "sess-1", "prompt", relayPreface, "FYI status"))
		relayAck := claudeAssistant(at(4), "end_turn", object{"type": "text", "text": "Noted"})
		relayAck["uuid"], relayAck["parentUuid"] = "ack-1", "relay-1"
		cb1 := claudeRec("system", at(5), nil, object{
			"uuid":              "cb1",
			"subtype":           "compact_boundary",
			"parentUuid":        nil,
			"logicalParentUuid": "a1",
			"compactMetadata":   object{"trigger": "auto"},
		})
		cs1 := claudeRec("user", at(6), object{"role": "user", "content": "Compacted"}, object{
			"uuid":             "cs1",
			"parentUuid":       "cb1",
			"isCompactSummary": true,
		})
		a2 := claudeAssistant(at(7), "end_turn", object{"type": "text", "text": "Migration complete"})
		a2["uuid"], a2["parentUuid"] = "a2", "cs1"

		writeLines(t, path, u1, a1, relay, relayAck, cb1, cs1, a2)

		f := newClaudeFile(path)
		var agent model.Agent
		if err := f.parse(&agent, nil, nil, time.Time{}); err != nil {
			t.Fatal(err)
		}
		if f.inRelay {
			t.Fatalf("f.inRelay remained true after owner branch compacted via logicalParentUuid")
		}
		if agent.Status != model.Done || !agent.StatusAt.Equal(when(at(7))) {
			t.Fatalf("post-compaction owner reply suppressed: status=%s at %v, want Done at %s", agent.Status, agent.StatusAt, at(7))
		}
		note, ok := model.LastTurnNote(&agent)
		if !ok || note.Text != "Migration complete" {
			t.Fatalf("post-compaction owner text suppressed: note=%+v ok=%v", note, ok)
		}
	})

	t.Run("earlier branch compaction remains bound to earlier turn", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "earlier-compact.jsonl")
		u1 := claudePrompt(at(1), "First question")
		u1["uuid"] = "u1"
		a1 := claudeAssistant(at(2), "tool_use", object{"type": "text", "text": "Checking"})
		a1["uuid"], a1["parentUuid"] = "a1", "u1"
		u2 := claudePrompt(at(3), "Second question")
		u2["uuid"], u2["parentUuid"] = "u2", "a1"
		cb1 := claudeRec("system", at(4), nil, object{
			"uuid":              "cb1",
			"subtype":           "compact_boundary",
			"parentUuid":        nil,
			"logicalParentUuid": "a1",
			"compactMetadata":   object{"trigger": "auto"},
		})
		cs1 := claudeRec("user", at(5), object{"role": "user", "content": "Old branch summary"}, object{
			"uuid":             "cs1",
			"parentUuid":       "cb1",
			"isCompactSummary": true,
		})
		late := claudeAssistant(at(6), "end_turn", object{"type": "text", "text": "Late answer for first"})
		late["uuid"], late["parentUuid"] = "a-late", "cs1"

		writeLines(t, path, u1, a1, u2, cb1, cs1, late)

		f := newClaudeFile(path)
		var agent model.Agent
		if err := f.parse(&agent, nil, nil, time.Time{}); err != nil {
			t.Fatal(err)
		}
		if agent.Status != model.Active || !agent.StatusAt.Equal(when(at(3))) {
			t.Fatalf("late compacted branch hijacked newer turn: status=%s at %v", agent.Status, agent.StatusAt)
		}
		if agent.EarlierRevision == 0 {
			t.Fatalf("expected EarlierRevision to record late compacted branch reply")
		}
		if len(agent.UserTurns) != 2 {
			t.Fatalf("userTurns=%+v, want 2", agent.UserTurns)
		}
		var lateEntry *model.Entry
		for i := range agent.Entries {
			if agent.Entries[i].Text == "Late answer for first" {
				lateEntry = &agent.Entries[i]
				break
			}
		}
		if lateEntry == nil || lateEntry.Owner != agent.UserTurns[0].Owner {
			t.Fatalf("late entry=%+v, want owner=%p (turn 0)", lateEntry, agent.UserTurns[0].Owner)
		}
	})

	t.Run("unpersisted logicalParentUuid falls back to current owner instead of detaching", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "preserved-segment.jsonl")
		u1 := claudePrompt(at(1), "Continue after preserved segment")
		u1["uuid"] = "u1"
		cb1 := claudeRec("system", at(2), nil, object{
			"uuid":              "cb1",
			"subtype":           "compact_boundary",
			"parentUuid":        nil,
			"logicalParentUuid": "unpersisted-preserved-segment-id",
			"compactMetadata":   object{"trigger": "auto"},
		})
		cs1 := claudeRec("user", at(3), object{"role": "user", "content": "Summary"}, object{
			"uuid":             "cs1",
			"parentUuid":       "cb1",
			"isCompactSummary": true,
		})
		a2 := claudeAssistant(at(4), "end_turn", object{"type": "text", "text": "Still attached"})
		a2["uuid"], a2["parentUuid"] = "a2", "cs1"

		writeLines(t, path, u1, cb1, cs1, a2)

		f := newClaudeFile(path)
		var agent model.Agent
		if err := f.parse(&agent, nil, nil, time.Time{}); err != nil {
			t.Fatal(err)
		}
		if agent.Status != model.Done || !agent.StatusAt.Equal(when(at(4))) {
			t.Fatalf("unpersisted logicalParentUuid detached post-compaction turn: status=%s at %v", agent.Status, agent.StatusAt)
		}
		note, ok := model.LastTurnNote(&agent)
		if !ok || note.Text != "Still attached" {
			t.Fatalf("note=%+v ok=%v, want %q", note, ok, "Still attached")
		}
		if agent.Entries[len(agent.Entries)-1].Owner != agent.UserTurns[0].Owner {
			t.Fatalf("reply owner=%p, want %p", agent.Entries[len(agent.Entries)-1].Owner, agent.UserTurns[0].Owner)
		}
	})

	t.Run("keepRecord retains non-conversation bridge carrying logicalParentUuid", func(t *testing.T) {
		t.Parallel()
		f := newClaudeFile(filepath.Join(t.TempDir(), "bridge.jsonl"))
		f.owners.current = &model.PromptRef{ID: "p1"}
		if !f.keepRecord([]byte(`{"type":"progress","uuid":"p1","logicalParentUuid":"a1"}` + "\n")) {
			t.Fatal("keepRecord dropped progress bridge with logicalParentUuid")
		}
		if f.keepRecord([]byte(`{"type":"progress","uuid":"p1"}` + "\n")) {
			t.Fatal("keepRecord unexpectedly kept progress row without any parent link")
		}
	})
}
