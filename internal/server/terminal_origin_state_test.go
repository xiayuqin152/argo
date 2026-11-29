package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/statefile"
)

func TestDeferredOriginStateUpgrade(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour})
	root, _ := e.repos()
	term, log := wakeTerminal(t, e, e.workspace(root), root, "codex")
	recent := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	wakes := `{"version":1,"items":[
		{"id":"pending-wake","terminal":"` + term.ID + `","text":"legacy wake","source":"wake","status":"pending"},
		{"id":"pending-feedback","terminal":"` + term.ID + `","text":"legacy feedback","source":"approval","status":"pending"},
		{"id":"delivered","terminal":"` + term.ID + `","text":"past message","source":"wake","status":"delivered","finishedAt":"` + recent + `"},
		{"id":"cancelled","terminal":"` + term.ID + `","text":"cancelled message","source":"wake","status":"cancelled"}]}`
	approvals := `{"version":1,"items":[
		{"id":"pending-approval","terminal":"` + term.ID + `","status":"pending","summary":"legacy request","body":{"text":"keep body"}},
		{"id":"approved","terminal":"` + term.ID + `","status":"approved"},
		{"id":"executed","terminal":"` + term.ID + `","status":"executed","result":{"text":"keep result"}},
		{"id":"managed","run":"original-run","status":"pending"}]}`
	for _, tc := range []struct{ path, data string }{{e.s.wakes.path, wakes}, {e.s.approvals.path, approvals}} {
		if err := os.WriteFile(tc.path, []byte(tc.data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	e.s.wakes.reload()
	e.s.approvals.reload()
	if e.s.wakes.loadErr != nil || e.s.approvals.loadErr != nil {
		t.Fatalf("migration load: %v / %v", e.s.wakes.loadErr, e.s.approvals.loadErr)
	}
	v := e.s.wakes.list(term.ID)
	if len(v) != 4 || v[0].Status != "discarded" || v[1].Status != "discarded" || v[0].Reason == "" || v[1].Reason == "" || v[2].Status != "delivered" || v[3].Status != "cancelled" {
		t.Fatalf("legacy wake migration: %+v", v)
	}
	if v[0].Text != "legacy wake" || v[1].Text != "legacy feedback" || v[2].FinishedAt.Format(time.RFC3339) != recent || e.s.wakes.summary(term.ID) != nil {
		t.Fatalf("migration changed audit: %+v", v)
	}
	for _, id := range []string{"pending-approval", "approved", "executed", "managed"} {
		item, err := e.s.approvals.get(id)
		if err != nil {
			t.Fatal(err)
		}
		if item.FeedbackError == "" {
			t.Fatalf("legacy feedback disposition: %+v", item)
		}
		if approvalView(item).FeedbackError != item.FeedbackError {
			t.Fatal("migration reason absent from approval audit view")
		}
		e.s.approvalFeedback(item)
	}
	decided, err := e.s.approvals.decide("pending-approval", false)
	var body map[string]string
	if err != nil || decided.Status != approvalRejected || decided.FeedbackError == "" || json.Unmarshal(decided.Body, &body) != nil || body["text"] != "keep body" {
		t.Fatalf("legacy approval action/audit: %+v %v", decided, err)
	}
	item, _ := e.s.approvals.get("executed")
	var result map[string]string
	if json.Unmarshal(item.Result, &result) != nil || result["text"] != "keep result" {
		t.Fatalf("lost execution result: %+v", item)
	}
	e.s.wakes.deliverDue(time.Now())
	if len(e.s.wakes.list(term.ID)) != 4 {
		t.Fatal("legacy approval recaptured the current CLI")
	}
	assertWakeAbsent(t, log, "legacy")
	for _, tc := range []struct{ path, original string }{{e.s.wakes.path, wakes}, {e.s.approvals.path, approvals}} {
		backups, err := filepath.Glob(fmt.Sprintf("%s.pre-v%d-*", tc.path, map[string]int{e.s.wakes.path: 3, e.s.approvals.path: 2}[tc.path]))
		if err != nil || len(backups) != 1 {
			t.Fatalf("migration backup: %v %v", backups, err)
		}
		backup, err := os.ReadFile(backups[0])
		if err != nil || string(backup) != tc.original {
			t.Fatalf("backup lost original v1 bytes: %v", err)
		}
		b, err := os.ReadFile(tc.path)
		var doc struct{ Version int }
		if err != nil || json.Unmarshal(b, &doc) != nil || doc.Version != map[string]int{e.s.wakes.path: 3, e.s.approvals.path: 2}[tc.path] {
			t.Fatalf("upgraded version: %s %v", b, err)
		}
	}
	e.s.wakes.reload()
	e.s.approvals.reload()
	if item, _ := e.s.approvals.get("pending-approval"); item.FeedbackError == "" || e.s.wakes.list(term.ID)[0].Status != "discarded" {
		t.Fatal("restart lost legacy discard decisions")
	}
}

func TestDeferredOriginNewerStateReadOnly(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour})
	for _, tc := range []struct {
		kind *statefile.Kind
		path string
		load func() error
		save func() error
	}{
		{terminalWakesState, e.s.wakes.path, func() error { e.s.wakes.reload(); return e.s.wakes.loadErr }, func() error { return e.s.wakes.save(nil, time.Now()) }},
		{approvalState, e.s.approvals.path, func() error { e.s.approvals.reload(); return e.s.approvals.loadErr }, e.s.approvals.saveLocked},
	} {
		t.Run(tc.kind.Name, func(t *testing.T) {
			original := []byte(fmt.Sprintf(`{"version":%d,"items":[],"future":"retain bytes"}`, tc.kind.Current+1))
			if err := os.WriteFile(tc.path, original, 0600); err != nil {
				t.Fatal(err)
			}
			var ro *statefile.ReadOnlyError
			if err := tc.load(); !errors.As(err, &ro) {
				t.Fatalf("newer load must be read-only: %v", err)
			}
			if err := tc.save(); !errors.As(err, &ro) {
				t.Fatalf("newer save must be refused: %v", err)
			}
			after, err := os.ReadFile(tc.path)
			if err != nil || !bytes.Equal(original, after) {
				t.Fatalf("newer document changed: %s %v", after, err)
			}
		})
	}
}
