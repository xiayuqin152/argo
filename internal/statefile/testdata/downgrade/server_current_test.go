package server

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func TestCurrentReleaseWriteback(t *testing.T) {
	root := os.Getenv("ARGO_DOWNGRADE_ROOT")
	if root == "" {
		t.Fatal("run scripts/test-statefile-downgrade.sh --only server --previous-ref 3e2e7181b")
	}
	// Each test binary has its own private TestMain defaults. The three
	// storage phases share only this explicit fixture's manifest directory.
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "server-state"))
	origin := terminalAgentIdentity{Engine: "codex", PID: 42, Start: "kernel-incarnation", Started: time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC), Session: "native-conversation"}
	destination := deliveryDestination{Kind: "tmux", WS: "private-workspace", Host: "tmux:private:0.0", Socket: filepath.Join(root, "private.sock"), Pane: "%1", Native: "1:42"}
	wakesPath, approvalsPath := filepath.Join(root, "terminal-wakes.json"), filepath.Join(root, "agent-approvals.json")
	const run = "downgrade-bound-queue"
	queuePath, _ := sessionQueuePath(run)
	paths := []string{wakesPath, approvalsPath, queuePath}
	h := &terminalWakes{path: wakesPath}
	a := &agentApprovals{path: approvalsPath}
	if os.Getenv("ARGO_DOWNGRADE_PHASE") == "write" {
		h.items = []terminalWake{{ID: "wake-1", Terminal: "terminal-1", Origin: origin, Destination: destination, Text: "deferred user text", Source: terminalContinueSource, Status: "pending", Retry: terminalRetry{ErrorAt: origin.Started, AutoRound: 2, AutoLimit: 3, Kind: "rate-limit"}, NotBefore: time.Now().Add(time.Hour)}}
		h.items = append(h.items, terminalWake{ID: "condition-1", Terminal: "terminal-1", Origin: origin, Source: conditionSource, Status: "observing", Text: "check after exit", Condition: wakeCondition{Terminal: "target-1", Workspace: "ws-1", Kind: "exit", Deadline: time.Now().Add(time.Hour)}})
		h.items = append(h.items, terminalWake{ID: "condition-text", Terminal: "terminal-1", Origin: origin, Source: conditionSource, Status: "observing", Text: "check new output", Condition: wakeCondition{Terminal: "target-1", Workspace: "ws-1", Kind: "text", Pattern: `partition\nregistered`, Since: 42, Offset: 100, Context: "partition\n", PendingEnd: 110, PendingAt: origin.Started, Deadline: time.Now().Add(time.Hour)}})
		for i := range h.items {
			if h.items[i].Source == conditionSource {
				h.items[i].Condition.Content = conditionContent(h.items[i])
			}
		}
		a.items = []*agentApproval{{ID: "approval-1", Terminal: "terminal-1", Origin: origin, Status: approvalPending, Body: json.RawMessage(`{"text":"approval body"}`)},
			{ID: "legacy-1", Terminal: "terminal-1", Status: approvalRejected, FeedbackError: "legacy origin unavailable"}}
		if err := h.save(h.items, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := a.saveLocked(); err != nil {
			t.Fatal(err)
		}
		if err := store.Create(model.Manifest{ID: run, RootSessionID: "original-native", Profile: model.Profile{Engine: "claude"}}); err != nil {
			t.Fatal(err)
		}
		managed := terminalAgentIdentity{Run: run, Engine: "claude", Session: "original-native"}
		q := &runQueue{doc: queueDoc{Items: []queueItem{{ID: "user", Text: "ordinary user message"}, {ID: "feedback", Text: "guarded feedback", Source: "approval", Target: &managed}}}}
		if err := q.save(run); err != nil {
			t.Fatal(err)
		}
		for _, path := range paths {
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path+".original", b, 0600); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	for _, path := range paths {
		original, err := os.ReadFile(path + ".original")
		if err != nil {
			t.Fatal(err)
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(original, after) {
			t.Fatalf("previous release changed %s: %v", path, err)
		}
	}
	q := &runQueue{}
	if err := q.load(run); err != nil {
		t.Fatal(err)
	}
	if len(q.doc.Items) != 3 || q.doc.Items[1].ID != "feedback" || q.doc.Items[1].Target == nil || q.doc.Items[1].Target.Session != "original-native" || q.doc.Items[2].Text != "previous release user edit" {
		t.Fatalf("downgrade lost binding/order or ordinary edits: %+v", q.doc.Items)
	}
	h.reload()
	if h.loadErr == nil && len(h.items) == 3 && h.items[0].Destination != destination {
		t.Fatalf("hosted native source did not survive downgrade: %+v", h.items[0].Destination)
	}
	if h.loadErr != nil || len(h.items) != 3 || h.items[0].Origin != origin || h.items[0].Text != "deferred user text" || h.items[0].Status != "pending" || h.items[0].Source != terminalContinueSource || h.items[0].Retry.AutoRound != 2 || h.items[0].Retry.AutoLimit != 3 || h.items[0].Retry.Kind != "rate-limit" || !h.items[0].Retry.ErrorAt.Equal(origin.Started) {
		t.Fatalf("wake identity did not survive downgrade: %+v %v", h.items, h.loadErr)
	}
	if h.items[1].Status != "observing" || h.items[1].Condition.Terminal != "target-1" || h.items[1].Condition.Kind != "exit" {
		t.Fatalf("condition lost in downgrade: %+v", h.items)
	}
	if it := h.items[2]; it.Status != "observing" || it.Condition.Pattern != `partition\nregistered` || it.Condition.Since != 42 || it.Condition.Offset != 100 || it.Condition.Context != "partition\n" || it.Condition.PendingEnd != 110 || !it.Condition.PendingAt.Equal(origin.Started) || it.Condition.Content != conditionContent(it) {
		t.Fatalf("text progress lost in downgrade: %+v", it)
	}
	if err := a.reloadLocked(); err != nil {
		t.Fatal(err)
	}
	if len(a.items) != 2 || a.items[0].Origin != origin || a.items[0].Status != approvalPending || a.items[1].FeedbackError != "legacy origin unavailable" {
		t.Fatalf("approval origin/audit did not survive downgrade: %+v", a.items)
	}
	if err := h.save(h.items, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := a.saveLocked(); err != nil {
		t.Fatal(err)
	}
}
