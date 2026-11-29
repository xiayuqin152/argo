package schedule

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/statefile/statefiletest"
)

func (f *fixture) saveTries() int {
	f.svc.mu.Lock()
	defer f.svc.mu.Unlock()
	return f.svc.saveTries
}

// BG178-01: a state file opened read-only (written by a newer build, or an
// upgrade that could not be backed up) runs no loop: no recount, no save
// attempt, no round, across a due slot; the list says why.
func TestReadOnlyStateRunsNoLoop(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, path string) []byte{
		"newer build": func(t *testing.T, path string) []byte {
			// The sample as this build writes it, stamped one version newer.
			cur, err := upgradeNotify(statefiletest.A2(t, "state/scheduled_tasks.json"))
			if err != nil {
				t.Fatal(err)
			}
			b := statefiletest.WithVersion(t, cur, stateVersion+1)
			statefiletest.Write(t, path, b)
			return b
		},
		"backup failed": func(t *testing.T, path string) []byte {
			if os.Geteuid() == 0 {
				t.Skip("root ignores the directory mode")
			}
			b := statefiletest.Install(t, "state/scheduled_tasks.json", path)
			dir := filepath.Dir(path)
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(dir, 0o700) })
			return b
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "scheduled_tasks.json")
			original := setup(t, path)
			f := newFixture(t, func(o *Options) { o.StateFile = path; o.TickInterval = time.Millisecond })
			snap := f.svc.Snapshot()
			if !strings.Contains(snap.ReadOnly, "只读") || !snap.Items[0].Enabled || snap.Items[0].NextRun != nil {
				t.Fatalf("snapshot readOnly = %q, first item %+v", snap.ReadOnly, snap.Items[0])
			}
			// The enabled sample item (cursor 10:30, every minute) is 5 slots
			// behind: a running loop would record them at once.
			f.clk.Set(f.clk.Now().Add(5 * time.Minute))
			f.svc.Start()
			time.Sleep(50 * time.Millisecond)
			f.svc.Tick(f.clk.Now().Add(time.Minute))
			if n := f.saveTries(); n != 0 || f.agent.count() != 0 {
				t.Fatalf("read-only: %d save attempts, %d rounds", n, f.agent.count())
			}
			if !bytes.Equal(statefiletest.Read(t, path), original) {
				t.Fatal("read-only file changed")
			}
		})
	}
}

// The settings page reads the reason from the list response.
func TestSnapshotRouteCarriesReadOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scheduled_tasks.json")
	statefiletest.Write(t, path, statefiletest.WithVersion(t, statefiletest.A2(t, "state/scheduled_tasks.json"), stateVersion+1))
	f := newFixture(t, func(o *Options) { o.StateFile = path })
	mux := http.NewServeMux()
	f.svc.Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/scheduled/tasks", nil))
	var snap struct {
		ReadOnly string `json:"readOnly"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil || !strings.Contains(snap.ReadOnly, "更新版本") {
		t.Fatalf("GET /api/scheduled/tasks readOnly = %q (%v)", snap.ReadOnly, err)
	}
}
