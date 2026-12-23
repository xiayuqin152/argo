package worktreesetup

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSummaryReaderSnapshotAndOrphans(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", base)
	log := filepath.Join(base, "setup.log")
	if err := os.WriteFile(log, []byte("finished"), 0600); err != nil {
		t.Fatal(err)
	}
	a := Checkout{Path: filepath.Join(base, "a"), Worktree: true}
	b := Checkout{Path: filepath.Join(base, "b"), Worktree: true}
	c := Checkout{Path: filepath.Join(base, "c"), Worktree: true}
	if err := withLock(func(f *file) error {
		f.Allocations[a.Path] = Allocation{State: StateSucceeded, Log: log, Port: 20000}
		f.Allocations[b.Path] = Allocation{State: StateRunning}
		f.Allocations[c.Path] = Allocation{State: StatePending}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var listing SummaryReader
	if st := listing.ForCheckout(a); st.PortRange != "20000-20009" || st.LogTail != "" {
		t.Fatalf("summary = %+v", st)
	}
	if st := statusOf(a.Path); st.LogTail != "finished" {
		t.Fatalf("full status = %+v", st)
	}
	// A runner finishes after the listing took its snapshot. Reconciliation
	// must recheck b under the write lock while still repairing orphan c.
	if err := withLock(func(f *file) error {
		f.Allocations[a.Path] = Allocation{State: StateFailed}
		f.Allocations[b.Path] = Allocation{State: StateSucceeded}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if st := listing.ForCheckout(a); st.State != StateSucceeded {
		t.Fatalf("listing changed mid-read: %+v", st)
	}
	if st := listing.ForCheckout(b); st.State != StateSucceeded {
		t.Fatalf("overwrote completed run: %+v", st)
	}
	if st := listing.ForCheckout(c); st.State != StateFailed || st.Error == "" {
		t.Fatalf("unreconciled orphan: %+v", st)
	}
	var next SummaryReader
	if st := next.ForCheckout(a); st.State != StateFailed {
		t.Fatalf("stale next listing: %+v", st)
	}
}
