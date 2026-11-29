package schedule

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"loom/internal/statefile"
	"loom/internal/statefile/statefiletest"
)

func TestA2ScheduledTasksReadBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scheduled_tasks.json")
	raw := statefiletest.Install(t, "state/scheduled_tasks.json", path)
	var want savedState
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, func(o *Options) { o.StateFile = path })
	got := f.svc.Snapshot().Items
	if len(got) != len(want.Items) || len(got) != 2 {
		t.Fatalf("items %+v", got)
	}
	for i, it := range got {
		w := want.Items[i]
		if it.ID != w.ID || it.Name != w.Name || it.Cron != w.Cron || it.Enabled != w.Enabled || it.Prompt != w.Prompt || it.Invalid {
			t.Fatalf("item %d: %+v, want %+v", i, it.Item, w)
		}
	}
	// D68 1→2: the file is upgraded once after a byte-for-byte copy; only
	// the version and the explicit notify level change.
	var after savedState
	if err := json.Unmarshal(statefiletest.Read(t, path), &after); err != nil || after.Version != 2 {
		t.Fatalf("upgraded file: %+v %v", after, err)
	}
	for i, it := range after.Items {
		if it.Notify != NotifyAlways {
			t.Fatalf("item %d notify = %q", i, it.Notify)
		}
		it.Notify = ""
		if a, b := mustJSON(t, it), mustJSON(t, want.Items[i]); a != b {
			t.Fatalf("item %d changed beyond notify:\n%s\n%s", i, a, b)
		}
	}
	if pre := statefiletest.Siblings(t, path, ".pre-v2-"); len(pre) != 1 || !bytes.Equal(statefiletest.Read(t, pre[0]), raw) {
		t.Fatalf("pre-upgrade copies = %v", pre)
	}
	f.create(agentItem("升级后新建"))
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestNewerScheduledStateIsReadOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "scheduled_tasks.json")
	newer := statefiletest.WithVersion(t, statefiletest.A2(t, "state/scheduled_tasks.json"), 3)
	statefiletest.Write(t, path, newer)
	f := newFixture(t, func(o *Options) { o.StateFile = path })
	if len(f.svc.Snapshot().Items) != 2 {
		t.Fatal("newer file not shown")
	}
	var ro *statefile.ReadOnlyError
	if _, err := f.svc.Create(agentItem("x")); !errors.As(err, &ro) {
		t.Fatalf("create over newer: %v", err)
	}
	if !bytes.Equal(statefiletest.Read(t, path), newer) {
		t.Fatal("newer file changed")
	}
}
