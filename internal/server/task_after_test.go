package server

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

func TestTaskCardAfterProjection(t *testing.T) {
	if isolate(t) {
		return
	}
	taskMetadataEnv(t)
	after := []string{"t1115-000000-aaaaaaaa", "t1115-000000-bbbbbbbb"}
	target := providers.TaskMeta{
		ID: "after-target", TaskID: "after-family", ProtocolVersion: providers.TaskProtocolVersion,
		Engine: "claude", CLI: "claude", Status: providers.TaskQueued, Created: time.Now(),
		After: after, QueueReason: providers.QueueAfter, QueueMessage: "等待登记前置",
		BlockedReason: "原因文字里的 t1115-000000-not-an-after 不得解析",
	}
	empty := target
	empty.ID, empty.TaskID, empty.After = "after-empty", "empty-family", nil
	protocolTaskFixture(t, target, "")
	protocolTaskFixture(t, empty, "")
	snap := model.Snapshot{Agents: []model.Agent{{ID: "task:after-target"}, {ID: "task:after-empty"}}}
	cards := taskCards(snap)
	card := cards[target.ID]
	if card == nil || !reflect.DeepEqual(card.After, after) {
		t.Fatalf("full taskCard after = %#v, want original order %#v", card, after)
	}
	if card.BlockedReason != target.BlockedReason || card.QueueMessage != target.QueueMessage {
		t.Fatalf("existing queue/dependency reasons changed: %+v", card)
	}
	cached := taskCardsWithMetadata(snap, map[string]providers.TaskMeta{target.ID: target, empty.ID: empty})
	if !reflect.DeepEqual(cached[target.ID].After, after) {
		t.Fatalf("metadata snapshot changed after: %#v", cached[target.ID].After)
	}
	member := memberView{ID: "task:after-target", Name: "target", Task: card}
	fullJSON, err := json.Marshal(member)
	if err != nil {
		t.Fatal(err)
	}
	var full struct {
		Task map[string]any `json:"task"`
	}
	if err := json.Unmarshal(fullJSON, &full); err != nil {
		t.Fatal(err)
	}
	if got, ok := full.Task["after"].([]any); !ok || len(got) != 2 || got[0] != after[0] || got[1] != after[1] {
		t.Fatalf("member JSON after = %#v", full.Task["after"])
	}
	emptyJSON, err := json.Marshal(cards[empty.ID])
	if err != nil {
		t.Fatal(err)
	}
	var emptyFields map[string]any
	if err := json.Unmarshal(emptyJSON, &emptyFields); err != nil {
		t.Fatal(err)
	}
	if _, exists := emptyFields["after"]; exists {
		t.Fatalf("empty after was not omitted: %s", emptyJSON)
	}
	summaryJSON, err := json.Marshal(summarizeMembers(agentCard{Members: []memberView{member}}))
	if err != nil {
		t.Fatal(err)
	}
	var summary struct {
		Members []struct {
			Task map[string]any `json:"task"`
		} `json:"members"`
	}
	if err := json.Unmarshal(summaryJSON, &summary); err != nil {
		t.Fatal(err)
	}
	if len(summary.Members) != 1 {
		t.Fatalf("summary shape changed: %s", summaryJSON)
	}
	if _, exists := summary.Members[0].Task["after"]; exists {
		t.Fatalf("summary gained detail-only after: %s", summaryJSON)
	}
}
