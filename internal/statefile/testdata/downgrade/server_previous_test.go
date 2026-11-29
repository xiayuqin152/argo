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

func TestPreviousReleaseWriteback(t *testing.T) {
	root := os.Getenv("ARGO_DOWNGRADE_ROOT")
	if root == "" || os.Getenv("ARGO_DOWNGRADE_PREVIOUS_RELEASE") != "1.0.14" || terminalWakesState.Current != 1 || approvalState.Current != 1 {
		t.Fatal("run against Argo 1.0.14 using scripts/test-statefile-downgrade.sh --only server --previous-ref 3e2e7181b")
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "server-state"))
	wakesPath, approvalsPath := filepath.Join(root, "terminal-wakes.json"), filepath.Join(root, "agent-approvals.json")
	h := &terminalWakes{path: wakesPath}
	h.reload()
	var ro *statefile.ReadOnlyError
	if !errors.As(h.loadErr, &ro) || !errors.As(h.save(), &ro) {
		t.Fatalf("released wake store must refuse v2: %v", h.loadErr)
	}
	h.deliverDue(time.Now()) // read-only store cannot send even with no server
	a := &agentApprovals{path: approvalsPath, now: time.Now}
	if err := a.reloadLocked(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.decide("approval-1", false); !errors.As(err, &ro) {
		t.Fatalf("released approval store must refuse v2 decision: %v", err)
	}
	const run = "downgrade-bound-queue"
	dir, err := store.Dir(run)
	if err != nil {
		t.Fatal(err)
	}
	q := &runQueue{}
	if err := store.Read(run, queueFileName, &q.doc); err != nil {
		t.Fatal(err)
	}
	if len(q.doc.Items) != 1 || q.doc.Items[0].ID != "user" {
		t.Fatalf("released queue read constrained feedback: %+v", q.doc.Items)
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
			t.Fatalf("released writer changed newer %s: %v", path, err)
		}
	}
	t.Log("Argo 1.0.14 refused wake delivery/write and approval decision; v2 documents and constrained queue unchanged; ordinary user queue remains writable")
}
