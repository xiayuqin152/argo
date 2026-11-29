package schedule

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/statefile"
	"loom/internal/statefile/statefiletest"
)

// D68 step 1→2 writes the level an item saved before FT55-02 behaved by;
// explicit levels and members this build does not know stay as they are.
func TestUpgradeStep1Writes(t *testing.T) {
	in := []byte(`{"version":1,"items":[{"id":"old"},{"id":"empty","notify":""},{"id":"feat","notify":"off","future":1}],"later":{"x":1}}`)
	orig := bytes.Clone(in)
	out, err := stateKind.Steps[0].Up(in)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Items []map[string]any `json:"items"`
		Later map[string]any   `json:"later"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got.Items[0]["notify"] != NotifyAlways || got.Items[1]["notify"] != NotifyAlways || got.Items[2]["notify"] != NotifyOff ||
		got.Items[2]["future"] != 1.0 || got.Later["x"] != 1.0 {
		t.Fatalf("1→2 = %s", out)
	}
	if !bytes.Equal(in, orig) {
		t.Fatal("the step changed its input")
	}
}

// A rollback to a build that reads version 1 (no declaration: Legacy) puts
// the original back from the framework's .pre-v2 copy; a build that reads
// version 2 keeps the upgraded file.
func TestRollbackPutsBackVersion1(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "scheduled_tasks.json")
	original := statefiletest.Install(t, "state/scheduled_tasks.json", path)
	newFixture(t, func(o *Options) { o.StateFile = path }).svc.Close()
	upgraded := statefiletest.Read(t, path)
	d := statefile.Dirs{State: dir, Config: filepath.Join(dir, "config")}
	if put, failed, err := statefile.PutBack(d, map[string]statefile.Range{stateKind.Name: {Min: 1, Current: 2}}); err != nil || len(put)+len(failed) != 0 {
		t.Fatalf("a version 2 reader got %v %v %v", put, failed, err)
	}
	if put, failed, err := statefile.PutBack(d, nil); err != nil || len(put) != 1 || len(failed) != 0 {
		t.Fatalf("rollback: put %v failed %v err %v", put, failed, err)
	}
	if got := statefiletest.Read(t, path); !bytes.Equal(got, original) || bytes.Equal(got, upgraded) {
		t.Fatalf("rolled back file = %s", got)
	}
}

// Without the pre-upgrade copy nothing is rewritten: loomd runs on the
// upgraded document read-only, no round or edit lands, and the next start
// upgrades once the copy can be made.
func TestUpgradeWithoutBackupIsReadOnlyUntilRestart(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the directory mode")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "scheduled_tasks.json")
	original := statefiletest.Install(t, "state/scheduled_tasks.json", path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	f := newFixture(t, func(o *Options) { o.StateFile = path })
	if items := f.svc.Snapshot().Items; len(items) != 2 || items[0].Notify != NotifyAlways {
		t.Fatalf("read-only items = %+v", items)
	}
	var ro *statefile.ReadOnlyError
	if _, err := f.svc.Create(agentItem("周报")); !errors.As(err, &ro) {
		t.Fatalf("create on an unsaved upgrade = %v", err)
	}
	f.svc.Tick(time.Date(2026, 11, 2, 10, 31, 0, 0, time.UTC)) // the enabled item's next slot
	if f.agent.count() != 0 || !bytes.Equal(statefiletest.Read(t, path), original) {
		t.Fatalf("a round ran or the file changed: starts %d", f.agent.count())
	}
	f.svc.Close()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	g := newFixture(t, func(o *Options) { o.StateFile = path })
	if _, err := g.svc.Create(agentItem("周报")); err != nil {
		t.Fatalf("after restart: %v", err)
	}
	if pre := statefiletest.Siblings(t, path, ".pre-v2-"); len(pre) != 1 || !bytes.Equal(statefiletest.Read(t, pre[0]), original) {
		t.Fatalf("pre-upgrade copies = %v", pre)
	}
}
