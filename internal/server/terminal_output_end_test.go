package server

import (
	"encoding/json"
	"testing"

	"loom/internal/ptyd"
)

// Pure bridge data: a new bridge must not claim capabilities for an old ptyd.
func TestPageEventOutputEndCapability(t *testing.T) {
	for _, supported := range []bool{false, true} {
		end := int64(7)
		ev := ptyd.Event{Type: "snapshot", OutputEndSupported: supported, End: &end}
		m := pageEvent(&ev).(map[string]any)
		if m["outputEndSupported"] != supported {
			t.Fatalf("capability changed at bridge: %+v", m)
		}
	}
	for _, end := range []int64{0, 7} {
		b, err := json.Marshal(pageEvent(&ptyd.Event{Type: "output-end", End: &end}))
		if err != nil {
			t.Fatal(err)
		}
		var m struct {
			Type string `json:"type"`
			End  *int64 `json:"end"`
		}
		if err := json.Unmarshal(b, &m); err != nil || m.Type != "output-end" || m.End == nil || *m.End != end {
			t.Fatalf("final marker, including zero offset: %s, %v", b, err)
		}
	}
}

func TestPageEventOutputFailure(t *testing.T) {
	for _, reason := range []string{"aborted", "read-failed", "history-unavailable"} {
		b, err := json.Marshal(pageEvent(&ptyd.Event{Type: "output-error", Reason: reason}))
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil || len(m) != 2 || m["type"] != "output-error" || m["reason"] != reason {
			t.Fatalf("failure result must survive bridge without synthetic snapshot/end: %s, %v", b, err)
		}
	}
}
