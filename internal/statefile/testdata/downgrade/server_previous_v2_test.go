package server

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/store"
	"loom/internal/statefile"
)

// Argo 1.0.15 shipped v2 origins and constrained queues. Only the new v3
// condition store must refuse writes; its unchanged v2 siblings remain writable.
func TestPreviousReleaseWriteback(t *testing.T) {
	root := os.Getenv("ARGO_DOWNGRADE_ROOT")
	if root == "" || os.Getenv("ARGO_DOWNGRADE_PREVIOUS_RELEASE") != "1.0.15" || terminalWakesState.Current != 2 || approvalState.Current != 2 {
		t.Fatal("run against released Argo 1.0.15 using scripts/test-statefile-downgrade.sh --only server --previous-release 1.0.15")
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "server-state"))
	wakesPath, approvalsPath := filepath.Join(root, "terminal-wakes.json"), filepath.Join(root, "agent-approvals.json")
	h := &terminalWakes{path: wakesPath}
	h.reload()
	var ro *statefile.ReadOnlyError
	if !errors.As(h.loadErr, &ro) || !errors.As(h.save(h.items, time.Now()), &ro) {
		t.Fatalf("released v2 wake store must refuse v3: %v", h.loadErr)
	}
	h.deliverDue(time.Now()) // A read-only store must never reach a server input.

	a := &agentApprovals{path: approvalsPath, now: time.Now}
	if err := a.reloadLocked(); err != nil {
		t.Fatal(err)
	}
	if len(a.items) != 2 || a.items[0].Origin.Session != "native-conversation" || a.items[0].Status != approvalPending || a.items[1].FeedbackError != "legacy origin unavailable" {
		t.Fatalf("released v2 approval store lost origin/audit: %+v", a.items)
	}
	if err := a.saveLocked(); err != nil {
		t.Fatal(err)
	}

	const run = "downgrade-bound-queue"
	dir, err := store.Dir(run)
	if err != nil {
		t.Fatal(err)
	}
	q := &runQueue{}
	if err := q.load(run); err != nil {
		t.Fatal(err)
	}
	if len(q.doc.Items) != 2 || q.doc.Items[0].ID != "user" || q.doc.Items[1].ID != "feedback" || q.doc.Items[1].Target == nil || q.doc.Items[1].Target.Session != "original-native" {
		t.Fatalf("released constrained queue lost binding/order: %+v", q.doc.Items)
	}
	q.doc.Items = append(q.doc.Items, queueItem{ID: "previous-edit", Text: "previous release user edit"})
	if err := q.save(run); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{wakesPath, approvalsPath, filepath.Join(dir, "queue-session.json")} {
		original, err := os.ReadFile(path + ".original")
		if err != nil {
			t.Fatal(err)
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(original, after) {
			t.Fatalf("released writer changed guarded %s: %v", path, err)
		}
	}
	t.Log("Argo 1.0.15 refused v3 wake delivery/write; v2 approvals and constrained queue preserved identity/order while ordinary user queue remained writable")
}
