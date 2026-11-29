package providers

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/statefile"
)

// FT176-01: saving the limits form rewrites only the edited keys of
// "tasks", after a backup of the old bytes; the next admission reads the
// new values.
func TestSetTaskLimits(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	path, _ := ConfigPath()
	os.MkdirAll(filepath.Dir(path), 0700)
	const before = `{"other":{"a":1},"tasks":{"limit":40,"limits":{"mycc":20,"dscc":6},"keepFull":["dscc"],"checks":3}}`
	if err := os.WriteFile(path, []byte(before), 0600); err != nil {
		t.Fatal(err)
	}
	base := LimitsEdit{Limit: 40, Limits: map[string]int{"mycc": 20, "dscc": 6}, MaxCPU: DefaultMaxCPU, MaxMem: DefaultMaxMem}
	next := LimitsEdit{Limit: 40, Limits: map[string]int{" mycc ": 30, "dscc": 4, "gemini": 2}, MaxLoad: 0.75, MaxCPU: 0.8, MaxMem: 0.6}

	// A task queued on the old mycc limit fits once the limit is raised.
	active := make([]TaskMeta, 20)
	for i := range active {
		active[i] = TaskMeta{CLI: "mycc", Engine: "claude"}
	}
	waiting := TaskMeta{CLI: "mycc", Engine: "claude"}
	if l, _ := LoadTaskLimits(); l.Fits(active, waiting) {
		t.Fatal("fixture: mycc 20/20 already fits")
	}

	saved, err := SetTaskLimits(base, next)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"dscc 6 → 4", "新增 gemini 上限 2", "mycc 20 → 30", "负载门槛 关 → 75%", "CPU 派活上限 75% → 80%", "内存派活上限 50% → 60%"}
	if strings.Join(saved.Changes, "；") != strings.Join(want, "；") {
		t.Fatalf("changes: %q", saved.Changes)
	}
	// The backup is a D68 snapshot (BG291-01) holding the old bytes.
	if b, err := snapshotConfig(t, saved.Backup); err != nil || string(b) != before || !strings.HasSuffix(saved.Backup, "-"+ReasonPreLimits) {
		t.Fatalf("backup %s: %s %v", saved.Backup, b, err)
	}
	b, _ := os.ReadFile(path)
	var cfg struct {
		Other map[string]int `json:"other"`
		Tasks struct {
			Limit    int            `json:"limit"`
			Limits   map[string]int `json:"limits"`
			MaxLoad  float64        `json:"maxLoad"`
			MaxCPU   float64        `json:"maxCPU"`
			MaxMem   float64        `json:"maxMem"`
			KeepFull []string       `json:"keepFull"`
			Checks   int            `json:"checks"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil || cfg.Other["a"] != 1 || cfg.Tasks.Limit != 40 || cfg.Tasks.Checks != 3 || strings.Join(cfg.Tasks.KeepFull, ",") != "dscc" ||
		fmt.Sprint(cfg.Tasks.Limits) != "map[dscc:4 gemini:2 mycc:30]" || cfg.Tasks.MaxLoad != 0.75 || cfg.Tasks.MaxCPU != 0.8 || cfg.Tasks.MaxMem != 0.6 {
		t.Fatalf("config after save: %s %v", b, err)
	}
	l, err := LoadTaskLimits()
	if err != nil || !l.Fits(active, waiting) || l.MaxLoad != 0.75 || l.MaxCPU != 0.8 || l.MaxMem != 0.6 {
		t.Fatalf("admission after save: %+v %v", l, err)
	}

	// The same values again: nothing written, no second backup.
	again, err := SetTaskLimits(EditOf(l), EditOf(l))
	if err != nil || len(again.Changes) != 0 || again.Backup != "" {
		t.Fatalf("unchanged save: %+v %v", again, err)
	}
	if after, _ := os.ReadFile(path); string(after) != string(b) {
		t.Fatalf("an unchanged save rewrote config.json")
	}

	// Turning the gate off removes maxLoad.
	off := EditOf(l)
	off.MaxLoad = 0
	if s, err := SetTaskLimits(EditOf(l), off); err != nil || strings.Join(s.Changes, "") != "负载门槛 75% → 关" {
		t.Fatalf("gate off: %+v %v", s, err)
	}
	if b, _ := os.ReadFile(path); strings.Contains(string(b), "maxLoad") {
		t.Fatalf("gate off kept maxLoad: %s", b)
	}
}

// Every refusal leaves config.json and its backups as they were: a form
// opened on other values (changed between opening and saving), a bad value,
// removing a kept-full key, and a backup that cannot be written — after
// which the same save succeeds.
func TestSetTaskLimitsRefusals(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	path, _ := ConfigPath()
	dir := filepath.Dir(path)
	os.MkdirAll(dir, 0700)
	const before = `{"tasks":{"limit":10,"limits":{"mycc":20,"dscc":6},"keepFull":["dscc"]}}`
	if err := os.WriteFile(path, []byte(before), 0600); err != nil {
		t.Fatal(err)
	}
	base := LimitsEdit{Limit: 10, Limits: map[string]int{"mycc": 20, "dscc": 6}, MaxCPU: DefaultMaxCPU, MaxMem: DefaultMaxMem}
	with := func(f func(*LimitsEdit)) LimitsEdit {
		e := LimitsEdit{Limit: 10, Limits: map[string]int{"mycc": 30, "dscc": 6}, MaxCPU: DefaultMaxCPU, MaxMem: DefaultMaxMem}
		f(&e)
		return e
	}
	stale := base
	stale.Limits = map[string]int{"mycc": 25, "dscc": 6} // LD changed mycc after the form opened
	for _, c := range []struct {
		name       string
		base, next LimitsEdit
		changed    bool
	}{
		{"changed since opened", stale, with(func(*LimitsEdit) {}), true},
		{"total 0", base, with(func(e *LimitsEdit) { e.Limit = 0 }), false},
		{"limit 0", base, with(func(e *LimitsEdit) { e.Limits["mycc"] = 0 }), false},
		{"blank key", base, with(func(e *LimitsEdit) { e.Limits[" "] = 1 }), false},
		{"case duplicate", base, with(func(e *LimitsEdit) { e.Limits["MyCC"] = 3 }), false},
		{"negative load", base, with(func(e *LimitsEdit) { e.MaxLoad = -0.1 }), false},
		{"cpu 0", base, with(func(e *LimitsEdit) { e.MaxCPU = 0 }), false},
		{"cpu over 1", base, with(func(e *LimitsEdit) { e.MaxCPU = 1.5 }), false},
		{"mem 0", base, with(func(e *LimitsEdit) { e.MaxMem = 0 }), false},
		{"mem over 1", base, with(func(e *LimitsEdit) { e.MaxMem = 1.01 }), false},
		{"kept-full key removed", base, with(func(e *LimitsEdit) { delete(e.Limits, "dscc") }), false},
	} {
		_, err := SetTaskLimits(c.base, c.next)
		if err == nil || errors.Is(err, ErrLimitsChanged) != c.changed {
			t.Fatalf("%s: %v", c.name, err)
		}
	}
	backups := func() []statefile.Snapshot {
		d, _ := statefile.DefaultDirs()
		list, _ := statefile.Snapshots(d)
		return list
	}
	if b, _ := os.ReadFile(path); string(b) != before || len(backups()) != 0 {
		t.Fatalf("a refusal wrote: %s %v", b, backups())
	}

	// Mid-way failure: the snapshot cannot be written; nothing is saved and
	// no partial snapshot is left. The retry saves.
	d, _ := statefile.DefaultDirs()
	os.MkdirAll(d.BackupRoot(), 0700)
	os.Chmod(d.BackupRoot(), 0500)
	_, err := SetTaskLimits(base, with(func(*LimitsEdit) {}))
	os.Chmod(d.BackupRoot(), 0700)
	if err == nil || !strings.Contains(err.Error(), "备份 config.json 失败") {
		t.Fatalf("backup failure: %v", err)
	}
	if b, _ := os.ReadFile(path); string(b) != before || len(backups()) != 0 {
		t.Fatalf("a failed backup left: %s %v", b, backups())
	}
	if left, _ := os.ReadDir(d.BackupRoot()); len(left) != 0 {
		t.Fatalf("a failed snapshot left %v", left)
	}
	if s, err := SetTaskLimits(base, with(func(*LimitsEdit) {})); err != nil || len(s.Changes) != 1 || len(backups()) != 1 {
		t.Fatalf("retry: %+v %v %v", s, err, backups())
	}
}

// snapshotConfig reads config.json as the snapshot id holds it.
func snapshotConfig(t *testing.T, id string) ([]byte, error) {
	t.Helper()
	d, err := statefile.DefaultDirs()
	if err != nil {
		return nil, err
	}
	return os.ReadFile(filepath.Join(d.BackupRoot(), id, string(statefile.ConfigRoot), "config.json"))
}
