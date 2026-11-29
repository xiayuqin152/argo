package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

// Full member details expose recorded identity only; summary keeps its old shape.
func TestTaskCardIdentityProjectionAndSummaryOmission(t *testing.T) {
	s, run := metadataReuseServer(t, 3)
	metadataReuseWrite(t, "t0001", func(meta *providers.TaskMeta) {
		meta.SessionID = "native-session-1"
		meta.Profile = "custom-profile-id"
		meta.Engine = "codex"
		meta.CLI = "cli-alias"
		meta.Model = "gpt-explicit"
		meta.NativeHome = "/sensitive/home"
	})
	metadataReuseWrite(t, "t0002", func(meta *providers.TaskMeta) {
		meta.SessionID, meta.Profile, meta.Engine = "", "", ""
	})
	if _, err := s.agents.team(run, ""); err != nil {
		t.Fatal(err)
	}
	e, err := s.agents.entry(run)
	if err != nil {
		t.Fatal(err)
	}
	detail, ok := buildMember(e.manifest, e.snap, "task:t0001")
	if !ok || detail.Task == nil {
		t.Fatal("full task member missing")
	}
	card := detail.Task
	if card.ID != "t0001" || card.SessionID != "native-session-1" || card.Profile != "custom-profile-id" || card.Engine != "codex" {
		t.Fatalf("recorded identity changed: %+v", card)
	}
	if card.CLI != "cli-alias" || card.Model != "gpt-explicit" {
		t.Fatalf("existing CLI/model was inferred from profile: %+v", card)
	}
	data, err := json.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"native_home", "home_source", "argv", "env", "NativeHome"} {
		if _, exists := fields[key]; exists {
			t.Fatalf("sensitive profile/config field %q exposed: %s", key, data)
		}
	}
	if strings.Contains(string(data), "/sensitive/home") {
		t.Fatalf("NativeHome value leaked: %s", data)
	}
	empty, ok := buildMember(e.manifest, e.snap, "task:t0002")
	if !ok {
		t.Fatal("member without recorded identity missing")
	}
	emptyData, err := json.Marshal(empty.Task)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"sessionID", "profile", "engine"} {
		var value map[string]json.RawMessage
		if err := json.Unmarshal(emptyData, &value); err != nil {
			t.Fatal(err)
		}
		if _, exists := value[key]; exists {
			t.Fatalf("empty %s was not omitted: %s", key, emptyData)
		}
	}
	summary := summarizeMembers(summarize(buildTeam(e.manifest, "", e.snap, time.Now(), "")))
	for _, member := range summary.Members {
		if member.Task == nil {
			continue
		}
		data, err := json.Marshal(member.Task)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"sessionID", "profile", "engine"} {
			if _, exists := fields[key]; exists {
				t.Fatalf("summary regained %s: %s", key, data)
			}
		}
	}
}
