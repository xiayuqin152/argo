package model

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestCodexContextPresenceAndValidation(t *testing.T) {
	type request struct {
		Context CodexContextUpdate `json:"codexContext,omitzero"`
	}
	for _, raw := range []string{`{}`, `{"codexContext":null}`, `{"codexContext":{"windowTokens":123}}`, `{"codexContext":{"autoCompactTokens":90}}`, `{"codexContext":{"windowTokens":9007199254740991,"autoCompactTokens":1}}`} {
		t.Run(raw, func(t *testing.T) {
			var req request
			if err := json.Unmarshal([]byte(raw), &req); err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(req)
			if err != nil || string(encoded) != raw {
				t.Fatalf("pending round trip: %s %v", encoded, err)
			}
			var recovered request
			if err := json.Unmarshal(encoded, &recovered); err != nil || !reflect.DeepEqual(req, recovered) {
				t.Fatalf("presence lost: %+v %v", recovered, err)
			}
		})
	}
	for _, raw := range []string{`0`, `-1`, `1.1`, `1e3`, `"123"`, `true`, `9007199254740992`, `9223372036854775808`} {
		for _, key := range []string{"windowTokens", "autoCompactTokens"} {
			var req request
			if err := json.Unmarshal([]byte(`{"codexContext":{"`+key+`":`+raw+`}}`), &req); err == nil {
				t.Errorf("accepted %s=%s", key, raw)
			}
		}
	}
	for _, raw := range []string{`[]`, `true`, `123`, `"123"`, `{"typo":123}`} {
		var req request
		if err := json.Unmarshal([]byte(`{"codexContext":`+raw+`}`), &req); err == nil {
			t.Errorf("accepted context %s", raw)
		}
	}
	for _, raw := range []string{`null`, `{}`, `{"windowTokens":null}`} {
		var update CodexContextUpdate
		if err := json.Unmarshal([]byte(raw), &update); err != nil || !update.Present || update.Value != nil {
			t.Errorf("clear %s: %+v %v", raw, update, err)
		}
	}
}

func TestCodexContextScopeAndClear(t *testing.T) {
	n := int64(123)
	value := &CodexContext{WindowTokens: &n}
	for _, engine := range []string{"codex", "claude", "other"} {
		for _, leader := range []bool{false, true} {
			m := Manifest{Profile: Profile{Engine: engine}, Leader: leader, CodexContext: value}
			if err := (CodexContextUpdate{}).Apply(&m); err != nil || m.CodexContext != value {
				t.Fatal("omission changed existing metadata", err)
			}
			for _, explicit := range []*CodexContext{nil, value} {
				err := (CodexContextUpdate{Present: true, Value: explicit}).Apply(&m)
				if engine == "codex" && leader {
					if err != nil || m.CodexContext != explicit {
						t.Fatalf("Codex LD update: %+v %v", m, err)
					}
				} else if err == nil {
					t.Errorf("accepted explicit option: engine=%s leader=%v", engine, leader)
				}
			}
		}
	}
}
