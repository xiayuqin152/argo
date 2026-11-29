package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"reflect"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

func TestAgentListMemberSummaryModels(t *testing.T) {
	const sol = "gpt-6.1-sol"
	cases := []struct {
		id, cli, observed, configured string
	}{
		{id: "native-observed", cli: "codex", observed: "provider-observed-model"},
		{id: "native-unknown", cli: "codex"},
		{id: "task:configured-sol", cli: "codex", configured: sol},
		{id: "task:observed-only", cli: "kimicc", observed: "ark/kimi-k3.1-pro"},
		{id: "task:both", cli: "codex", observed: "provider-observed-model", configured: sol},
		{id: "task:kimi-unknown", cli: "kimicc"},
	}
	snap := model.Snapshot{Revision: "model-summary", Agents: []model.Agent{{ID: "lead", Status: model.Complete}}}
	for _, tc := range cases {
		snap.Agents = append(snap.Agents, model.Agent{ID: tc.id, ParentID: "lead", Kind: tc.cli,
			Status: model.Complete, Usage: model.Usage{Model: tc.observed}})
	}
	run := store.NewID()
	e := agentListSummaryFixture(t, teamView{Run: run, WS: "model-ws"}, snap)
	for _, tc := range cases {
		if id, ok := bytes.CutPrefix([]byte(tc.id), []byte("task:")); ok {
			protocolTaskFixture(t, providers.TaskMeta{ID: string(id), TaskID: string(id), ProtocolVersion: 1,
				Status: providers.TaskDone, CLI: tc.cli, Model: tc.configured, Engine: "codex",
				Autonomy: providers.AutonomyReadonly, Created: time.Now()}, "")
		}
	}
	// Use production taskCards/buildTeam, so the configured model originates
	// in TaskMeta and the observed model follows the existing Usage pipeline.
	entry := e.s.agents.runs[run]
	entry.mu.Lock()
	entry.view = buildTeam(entry.manifest, entry.view.Terminal, snap, time.Now(), "")
	entry.mu.Unlock()
	read := func(path string) ([]byte, map[string]map[string]any) {
		t.Helper()
		w := e.do(http.MethodGet, path, nil, bearer)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		var cards []struct {
			Members []map[string]any `json:"members"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &cards); err != nil {
			t.Fatal(err)
		}
		if len(cards) != 1 || len(cards[0].Members) != len(cases) {
			t.Fatalf("missing card or members: %+v", cards)
		}
		members := make(map[string]map[string]any)
		for _, m := range cards[0].Members {
			members[m["id"].(string)] = m
		}
		return append([]byte(nil), w.Body.Bytes()...), members
	}
	fullBody, full := read("/api/agents?ws=model-ws")
	_, summary := read("/api/agents?ws=model-ws&members=summary")
	var examples []map[string]any
	for _, tc := range cases {
		m, f := summary[tc.id], full[tc.id]
		if got, present := m["model"]; present != (tc.observed != "") || present && got != tc.observed {
			t.Errorf("%s: member.model=%v present=%t, want observed %q", tc.id, got, present, tc.observed)
		}
		if _, exists := m["usage"]; exists {
			t.Errorf("%s: summary reintroduced full usage", tc.id)
		}
		if _, exists := f["model"]; exists {
			t.Errorf("%s: default API gained a member.model field", tc.id)
		}
		if got := f["usage"].(map[string]any)["model"]; tc.observed != "" && got != tc.observed || tc.observed == "" && got != nil {
			t.Errorf("%s: default usage.model changed: %v", tc.id, got)
		}
		example := map[string]any{"id": m["id"]}
		if value, exists := m["model"]; exists {
			example["model"] = value
		}
		if task, exists := m["task"].(map[string]any); exists {
			got, present := task["model"]
			if present != (tc.configured != "") || present && got != tc.configured {
				t.Errorf("%s: task.model=%v present=%t, want configured %q", tc.id, got, present, tc.configured)
			}
			if !reflect.DeepEqual(task["model"], f["task"].(map[string]any)["model"]) {
				t.Errorf("%s: summary and full task.model disagree", tc.id)
			}
			example["task"] = map[string]any{"cli": task["cli"]}
			if present {
				example["task"].(map[string]any)["model"] = got
			}
		}
		examples = append(examples, example)
	}
	after, _ := read("/api/agents?ws=model-ws")
	if !bytes.Equal(fullBody, after) {
		t.Fatal("summary model projection mutated the default full response")
	}
	fields, err := json.Marshal(examples)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("actual summary model fields: %s", fields)
}
