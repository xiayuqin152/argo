package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// FT89-01: the capacity rows count what admission counts and free slots
// are bounded by the total.
func TestTaskCapacity(t *testing.T) {
	now := time.Now()
	task := func(cli, engine, status, reason string) TaskMeta {
		return TaskMeta{CLI: cli, Engine: engine, Status: status, QueueReason: reason, Created: now}
	}
	var tasks []TaskMeta
	for range 17 {
		tasks = append(tasks, task("mycc", "claude", TaskRunning, ""))
	}
	for range 6 {
		tasks = append(tasks, task("dscc", "claude", TaskRunning, ""))
	}
	tasks = append(tasks, task("codex", "codex", TaskStarting, ""), task("mycc", "claude", TaskQueued, QueueAfter),
		task("mycc", "claude", TaskDone, ""), task("Claude", "claude", TaskRunning, ""))
	keep := KeepFull{Keys: []string{"mycc"}, Text: DefaultFillText}
	cases := []struct {
		name   string
		limits TaskLimits
		want   string // key running/limit free queued keep; then other
		load   bool
	}{
		{"per CLI", TaskLimits{Total: 40, Per: map[string]int{"mycc": 30, "dscc": 6}}, "mycc 17/30 free 13 q1 keep|dscc 6/6 free 0 q0|other 2", false},
		{"total bounds free", TaskLimits{Total: 26, Per: map[string]int{"mycc": 30, "dscc": 6}}, "mycc 17/30 free 1 q1 keep|dscc 6/6 free 0 q0|other 2", false},
		// an engine key counts every task of the engine, as admission does (BG159-01)
		{"engine key", TaskLimits{Total: 40, Per: map[string]int{"mycc": 30, "CLAUDE": 4}}, "mycc 17/30 free 13 q1 keep|CLAUDE 24/4 free 0 q1|other 1", false},
		{"no limits", TaskLimits{Total: 40, Per: map[string]int{}}, "other 25", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := TaskCapacityOf(tasks, c.limits, keep, now)
			var parts []string
			for _, r := range got.Rows {
				s := r.Key + " " + itoa(r.Running) + "/" + itoa(r.Limit) + " free " + itoa(r.Free) + " q" + itoa(r.Queued)
				if r.KeepFull {
					s += " keep"
				}
				parts = append(parts, s)
			}
			parts = append(parts, "other "+itoa(got.Other))
			if s := strings.Join(parts, "|"); s != c.want || got.LoadQueued != c.load || got.Active != 25 || got.Total != c.limits.Total {
				t.Fatalf("capacity %s %+v, want %s", s, got, c.want)
			}
		})
	}
	held := append(tasks[:len(tasks):len(tasks)], task("claude", "claude", TaskQueued, QueueLoad),
		task("claude", "claude", TaskQueued, QueueCPU), task("claude", "claude", TaskQueued, QueueCPU),
		task("codex", "codex", TaskQueued, QueueSample))
	if got := TaskCapacityOf(held, TaskLimits{Total: 40}, keep, now); !got.LoadQueued || got.Text != DefaultFillText ||
		got.QueuedByReason[QueueCPU] != 2 || got.QueuedByReason[QueueSample] != 1 || got.QueuedByReason[QueueLoad] != 1 {
		t.Fatalf("load-held queue: %+v", got)
	}
}

// FT89-01: 「保持满员」 is stored as tasks.keepFull/fillText next to the
// limits; only configured limit keys are accepted (checked at write time,
// under the config lock), other keys survive, and a broken keepFull never
// stops admission from reading its limits.
func TestKeepFullSettings(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	path, _ := ConfigPath()
	os.MkdirAll(filepath.Dir(path), 0700)
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"other":{"a":1},"tasks":{"limit":40,"limits":{"mycc":30,"dscc":6},"maxLoad":0.7}}`)
	if k, err := LoadKeepFull(); err != nil || len(k.Keys) != 0 || k.Text != DefaultFillText {
		t.Fatalf("defaults: %+v %v", k, err)
	}
	k, err := SetKeepFull([]string{"MYCC", "mycc"}, "  {cli} 空 {free} 个  ")
	if err != nil || strings.Join(k.Keys, ",") != "mycc" || k.Text != "{cli} 空 {free} 个" {
		t.Fatalf("set: %+v %v", k, err)
	}
	b, _ := os.ReadFile(path)
	var cfg struct {
		Other map[string]int `json:"other"`
		Tasks struct {
			Limit    int            `json:"limit"`
			Limits   map[string]int `json:"limits"`
			MaxLoad  float64        `json:"maxLoad"`
			KeepFull []string       `json:"keepFull"`
			FillText string         `json:"fillText"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil || cfg.Other["a"] != 1 || cfg.Tasks.Limit != 40 || cfg.Tasks.Limits["dscc"] != 6 || cfg.Tasks.MaxLoad != 0.7 || cfg.Tasks.KeepFull[0] != "mycc" {
		t.Fatalf("config after set: %s %v", b, err)
	}
	for _, bad := range []struct {
		keys []string
		text string
	}{{[]string{"gemini"}, ""}, {nil, "两行\n文字"}, {nil, strings.Repeat("长", 501)}} {
		if _, err := SetKeepFull(bad.keys, bad.text); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	if after, _ := os.ReadFile(path); string(after) != string(b) {
		t.Fatalf("a refused change was written: %s", after)
	}
	// Turning everything off removes both keys; an empty text is the default.
	if k, err := SetKeepFull(nil, ""); err != nil || len(k.Keys) != 0 || k.Text != DefaultFillText {
		t.Fatalf("clear: %+v %v", k, err)
	}
	if b, _ := os.ReadFile(path); strings.Contains(string(b), "keepFull") || strings.Contains(string(b), "fillText") {
		t.Fatalf("cleared settings left keys: %s", b)
	}
	write(`{"tasks":{"limits":{"mycc":30},"keepFull":"mycc"}}`)
	if l, err := LoadTaskLimits(); err != nil || l.Per["mycc"] != 30 {
		t.Fatalf("a broken keepFull blocked admission: %+v %v", l, err)
	}
	if _, err := LoadKeepFull(); err == nil {
		t.Fatal("a broken keepFull read as valid")
	}
	// A failed write leaves config.json as it was.
	write(`{"tasks":{"limits":{"mycc":30}}}`)
	dir := filepath.Dir(path)
	os.Chmod(dir, 0500)
	defer os.Chmod(dir, 0700)
	if _, err := SetKeepFull([]string{"mycc"}, ""); err == nil {
		t.Fatal("a write into a read-only config dir reported success")
	}
	os.Chmod(dir, 0700)
	if b, _ := os.ReadFile(path); string(b) != `{"tasks":{"limits":{"mycc":30}}}` {
		t.Fatalf("a failed write changed config.json: %s", b)
	}
}

// BG159-01: with a CLI key and an engine key side by side, a row counts what
// admission counts for the profiles it applies to — the CLI key its CLI, the
// engine key every task of that engine — so a row shows free slots exactly
// when admission would start one more task of such a profile.
func TestTaskCapacityMatchesAdmission(t *testing.T) {
	now := time.Now()
	limits := TaskLimits{Total: 40, Per: map[string]int{"mycc": 35, "claude": 4}}
	mycc := TaskMeta{CLI: "mycc", Engine: "claude", Status: TaskRunning, Created: now}
	dscc := TaskMeta{CLI: "dscc", Engine: "claude", Status: TaskRunning, Created: now}
	for _, c := range []struct {
		name    string
		running []TaskMeta
		want    string // mycc row|claude row
	}{
		{"four mycc fill the claude engine", []TaskMeta{mycc, mycc, mycc, mycc}, "mycc 4/35 free 31|claude 4/4 free 0"},
		{"mixed", []TaskMeta{mycc, mycc, dscc}, "mycc 2/35 free 33|claude 3/4 free 1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := TaskCapacityOf(c.running, limits, KeepFull{}, now)
			rows := map[string]CapacityRow{}
			var parts []string
			for _, r := range got.Rows {
				rows[r.Key] = r
				parts = append(parts, r.Key+" "+itoa(r.Running)+"/"+itoa(r.Limit)+" free "+itoa(r.Free))
			}
			if s := strings.Join(parts, "|"); s != c.want {
				t.Fatalf("rows %s, want %s", s, c.want)
			}
			active := activeTasks(c.running, now)
			for _, probe := range []TaskMeta{mycc, dscc} {
				key := "mycc"
				if _, byEngine, _ := limits.LimitFor(probe); byEngine {
					key = "claude"
				}
				if fits := limits.Fits(active, probe); fits != (rows[key].Free > 0) {
					t.Fatalf("%s: admission fits=%v but row %s shows free %d", probe.CLI, fits, key, rows[key].Free)
				}
			}
		})
	}
}
