package worktrees

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

// BG3-03: while a worktree's initialisation (npm ci …) still runs it is not
// safe to delete: single, forced and batch removals all refuse, and the row
// says why. Once the run ends the worktree is deletable again. BG132-01: an
// unreadable initialisation state is treated the same way, with its reason.
func TestRemoveRefusesAWorktreeThatIsStillInitialising(t *testing.T) {
	for _, tc := range []struct {
		name, unknown, reason string
		want                  error
	}{
		{"running", "", "正在初始化", ErrInitializing},
		{"state unreadable", "工作树初始化状态未知：读取 x 失败", "初始化状态未知", ErrSetupUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			wt := f.add("initialising")
			busy := map[string]bool{wt: true}
			f.setupBusy = func(p string) (bool, error) {
				if p != wt {
					t.Errorf("SetupBusy asked about %s", p)
				}
				if busy[p] && tc.unknown != "" {
					return true, errors.New(tc.unknown)
				}
				return busy[p], nil
			}
			e := entryOf(t, f.listed(t), wt)
			if e.Safe || !e.Initializing || !strings.Contains(e.Unremovable, tc.reason) {
				t.Fatalf("entry: safe %v initializing %v unremovable %q", e.Safe, e.Initializing, e.Unremovable)
			}
			svc := f.service()
			for _, force := range []bool{false, true} {
				_, err := svc.Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: wt, Force: force, Fingerprint: e.Fingerprint})
				if !errors.Is(err, tc.want) || (tc.unknown != "" && !strings.Contains(err.Error(), tc.unknown)) {
					t.Fatalf("remove force=%v: %v", force, err)
				}
			}
			res, err := svc.RemoveSafe(context.Background(), f.project.ID, f.withHeads(BatchOptions{Paths: []string{wt}}))
			if err != nil || len(res.Removed) != 0 {
				t.Fatalf("batch removed it: %+v %v", res, err)
			}
			if _, err := os.Stat(wt); err != nil {
				t.Fatal("the worktree is gone")
			}
			busy[wt] = false
			if e := entryOf(t, f.listed(t), wt); !e.Safe {
				t.Fatalf("after the run ended / the state is readable: %+v", e)
			}
		})
	}
}
