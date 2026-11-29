package review

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// fakeSnapshots installs per-run snapshots for the test and removes them after.
func fakeSnapshots(t *testing.T, snaps map[string]model.Snapshot) {
	t.Helper()
	SetSnapshots(func(m model.Manifest, wait time.Duration) (model.Snapshot, bool) {
		s, ok := snaps[m.ID]
		return s, ok || wait == 0
	})
	t.Cleanup(func() { SetSnapshots(nil) })
}

func touch(t *testing.T, path, content string, at time.Time) {
	t.Helper()
	write(t, path, content)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// WF-06: 「某 Agent 的改动」 lists the files it changed through commands
// (not in its edit records) when their last write lies in its busy time and
// in no other Agent's; idle gaps, a VS Code save and another Agent's busy
// time keep a file out, and files the review cannot attribute are counted.
func TestAgentCompareIncludesCommandChanges(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	now := time.Now()
	t1 := now.Add(-10 * time.Minute) // first turn: t1 … t1+1m
	t2 := now.Add(-2 * time.Minute)  // current turn, still working
	abs := func(rel string) string { return filepath.Join(e.repo, rel) }
	store.Create(model.Manifest{Version: 1, ID: "run-a", Created: now.Add(-time.Hour), CWD: e.repo})
	store.Create(model.Manifest{Version: 1, ID: "run-b", Created: now.Add(-time.Hour), CWD: filepath.Join(e.repo, "src")})
	store.Create(model.Manifest{Version: 1, ID: "run-c", Created: now.Add(-time.Hour), CWD: "/elsewhere/repo"})
	fakeSnapshots(t, map[string]model.Snapshot{
		"run-a": {Agents: []model.Agent{{
			Status:    model.Active,
			UserTurns: []model.Entry{{Time: t1, Text: "生成代码"}, {Time: t2, Text: "再跑一次"}},
			Entries:   []model.Entry{{Time: t1, Role: "user"}, {Time: t1.Add(time.Minute), Role: "assistant"}, {Time: t2, Role: "user"}},
			Changes:   []model.Change{{Path: abs("src/app.go"), Kind: "update", At: t1.Add(20 * time.Second)}},
			Seen:      now,
		}}},
		// run-b works in the same repository right now (a subdirectory of it).
		"run-b": {Agents: []model.Agent{{Status: model.Active, UserTurns: []model.Entry{{Time: now.Add(-15 * time.Second)}}}}},
		// run-c works elsewhere at the same time: it does not matter here.
		"run-c": {Agents: []model.Agent{{Status: model.Active, UserTurns: []model.Entry{{Time: t2}}}}},
	})
	touch(t, abs("src/app.go"), "package app // edited\n", t1.Add(20*time.Second)) // edit record
	touch(t, abs("gen/out.go"), "package gen\n", t1.Add(30*time.Second))           // Bash in turn 1
	touch(t, abs("idle.txt"), "user\n", t1.Add(5*time.Minute))                     // between turns
	touch(t, abs("README.md"), "hello again\n", now.Add(-60*time.Second))          // Bash in turn 2
	touch(t, abs("saved.txt"), "user save\n", now.Add(-50*time.Second))            // saved in VS Code
	touch(t, abs("shared.txt"), "who?\n", now.Add(-10*time.Second))                // run-b busy too
	touch(t, abs("old.txt"), "before\n", now.Add(-50*time.Minute))                 // before any turn
	EditorSaved(abs("saved.txt"))
	saves.Lock()
	saves.at[abs("saved.txt")] = now.Add(-50 * time.Second) // the save was that write
	saves.Unlock()

	c, err := Resolve(ctx, e.repo, Spec{Kind: KindAgent, Run: "run-a"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"README.md", "gen/out.go"}; !slices.Equal(c.Shell, want) {
		t.Fatalf("shell = %v, want %v", c.Shell, want)
	}
	if want := []string{"README.md", "gen/out.go", "src/app.go"}; !slices.Equal(c.Paths, want) {
		t.Fatalf("paths = %v, want %v", c.Paths, want)
	}
	if c.Unlisted != 1 {
		t.Fatalf("unlisted = %d, want 1 (shared.txt)", c.Unlisted)
	}
	files, _, err := Files(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	src := map[string]string{}
	for _, f := range files {
		src[f.Path] = f.Source
	}
	if len(files) != 3 || src["gen/out.go"] != "shell" || src["README.md"] != "shell" || src["src/app.go"] != "" {
		t.Fatalf("files %+v", files)
	}

	// Once the Agent is done, a write after its last record is not its own.
	fakeSnapshots(t, map[string]model.Snapshot{
		"run-a": {Agents: []model.Agent{{
			Status:    model.Done,
			UserTurns: []model.Entry{{Time: t1}, {Time: t2}},
			Entries:   []model.Entry{{Time: t2.Add(30 * time.Second), Role: "assistant"}},
			Seen:      t2.Add(30 * time.Second),
		}}},
	})
	touch(t, abs("README.md"), "after\n", t2.Add(90*time.Second))
	if c, err = Resolve(ctx, e.repo, Spec{Kind: KindAgent, Run: "run-a"}); err != nil || slices.Contains(c.Shell, "README.md") {
		t.Fatalf("idle write attributed: %v %+v", err, c)
	}
}

func TestBusySpans(t *testing.T) {
	at := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	min := func(n int) time.Time { return at.Add(time.Duration(n) * time.Minute) }
	s := model.Snapshot{Agents: []model.Agent{
		{Status: model.Done, UserTurns: []model.Entry{{Time: min(0)}, {Time: min(10)}},
			Entries: []model.Entry{{Time: min(3)}, {Time: min(12)}}, Seen: min(12)},
		{Started: min(20), Seen: min(25)}, // a subagent of turn 2: the turn lasts while it works
	}}
	spans := busySpans(s, min(60))
	for _, tc := range []struct {
		t    time.Time
		busy bool
	}{{min(1), true}, {min(5), false}, {min(11), true}, {min(13), true}, {min(22), true}, {min(30), false}} {
		if covers(spans, tc.t) != tc.busy {
			t.Errorf("%v busy=%v, want %v (%v)", tc.t.Sub(at), !tc.busy, tc.busy, spans)
		}
	}
	s.Agents[0].Open = []model.ToolCall{{Name: "Bash"}} // still running a command
	if !covers(busySpans(s, min(60)), min(50)) {
		t.Error("a running command does not keep the last turn open")
	}
}

// RF-1, RF-2, RF-3, RF-4: what a command change of run-a must not take.
// Another Agent whose cwd is elsewhere but whose edit records name this
// repository (RF-1), files a pull brought in after the start (RF-2), an
// Agent without user turns (a task: RF-3) and the list limit (RF-4, counted
// apart from the other Agents).
func TestCommandChangesExcludeOthersAndPulls(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	now := time.Now()
	abs := func(rel string) string { return filepath.Join(e.repo, rel) }
	for _, m := range []model.Manifest{
		{ID: "run-a", CWD: e.repo}, {ID: "run-x", CWD: "/tmp/elsewhere"}, {ID: "run-y", CWD: "/tmp/elsewhere2"}, {ID: "run-z", CWD: e.repo},
	} {
		m.Version, m.Created = 1, now.Add(-time.Hour)
		store.Create(m)
	}
	RecordAgentStart(ctx, "run-a", e.repo)
	busy := model.Agent{Status: model.Active, UserTurns: []model.Entry{{Time: now.Add(-10 * time.Minute)}}}
	// run-x worked from -90 s to -50 s; run-a's own writes come later.
	x := model.Agent{Status: model.Done, UserTurns: []model.Entry{{Time: now.Add(-90 * time.Second)}}, Seen: now.Add(-50 * time.Second),
		Changes: []model.Change{{Path: abs("other.go"), At: now.Add(-time.Minute)}, {Path: abs("other2.go"), At: now.Add(-time.Minute)}}}
	fakeSnapshots(t, map[string]model.Snapshot{
		"run-a": {Agents: []model.Agent{busy}},
		"run-x": {Agents: []model.Agent{x}},    // cwd elsewhere, edits this repository by absolute path
		"run-y": {Agents: []model.Agent{busy}}, // cwd elsewhere, never touches it
		// A task: no user turns, busy from its first to its latest record.
		"run-z": {Agents: []model.Agent{{Status: model.Done, Started: now.Add(-4 * time.Minute), Seen: now.Add(-3 * time.Minute)}}},
	})
	// A colleague's commit arrives through a pull after run-a started.
	run(t, e.repo, "checkout", "-q", "-b", "upstream")
	write(t, abs("pulled.go"), "package pulled\n")
	run(t, e.repo, "add", "pulled.go")
	run(t, e.repo, "-c", "user.name=c", "-c", "user.email=c@x", "commit", "-qm", "colleague")
	run(t, e.repo, "checkout", "-q", "main")
	run(t, e.repo, "merge", "-q", "--ff-only", "upstream")
	touch(t, abs("mine1.go"), "package a\n", now.Add(-30*time.Second)) // run-a's Bash
	touch(t, abs("mine2.go"), "package a\n", now.Add(-20*time.Second)) // run-a's Bash, over the limit
	touch(t, abs("other.go"), "package x\n", now.Add(-time.Minute))
	touch(t, abs("other2.go"), "package x\n", now.Add(-40*time.Second)) // in run-x's records, last written after its turn
	touch(t, abs("other3.go"), "package x\n", now.Add(-70*time.Second)) // run-x's Bash: no record, in its turn
	touch(t, abs("task.go"), "package z\n", now.Add(-210*time.Second))
	defer func(n int) { maxShellPaths = n }(maxShellPaths)
	maxShellPaths = 1
	c, err := e.svc.resolve(ctx, e.repo, Spec{Kind: KindAgent, Run: "run-a"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(c.Shell, ",") != "mine1.go" {
		t.Fatalf("shell %v, want [mine1.go]", c.Shell)
	}
	if c.Unlisted != 4 || c.ViaCommits != 1 || c.Truncated != 1 {
		t.Fatalf("unlisted %d (other*.go, task.go), viaCommits %d (pulled.go), truncated %d (mine2.go)", c.Unlisted, c.ViaCommits, c.Truncated)
	}
}

// cli_more 缺口 6: a run of another engine (gemini, opencode) has no native
// records. Its own Agent review lists every file changed while it ran, except
// those in a claude/codex run's busy time; it never hides a claude run's
// command changes in turn.
func TestAgentCompareForAnEngineWithoutRecords(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	now := time.Now()
	abs := func(rel string) string { return filepath.Join(e.repo, rel) }
	store.Create(model.Manifest{Version: 1, ID: "run-gem", Created: now.Add(-20 * time.Minute), CWD: e.repo, Profile: model.Profile{Name: "Gemini CLI", Engine: "other"}})
	store.Create(model.Manifest{Version: 1, ID: "run-cc", Created: now.Add(-time.Hour), CWD: e.repo, Profile: model.Profile{Name: "Claude Code", Engine: "claude"}})
	turn := now.Add(-5 * time.Minute)
	fakeSnapshots(t, map[string]model.Snapshot{
		"run-gem": {Agents: []model.Agent{{Status: model.Unknown}}},
		"run-cc": {Agents: []model.Agent{{Status: model.Done, UserTurns: []model.Entry{{Time: turn}},
			Entries: []model.Entry{{Time: turn}, {Time: turn.Add(time.Minute), Role: "assistant"}}, Seen: turn.Add(time.Minute)}}},
	})
	touch(t, abs("gem.txt"), "gemini\n", now.Add(-10*time.Minute))    // only the gemini run was there
	touch(t, abs("claude.txt"), "claude\n", turn.Add(30*time.Second)) // claude's turn
	touch(t, abs("before.txt"), "older\n", now.Add(-30*time.Minute))  // before the gemini run
	c, err := Resolve(ctx, e.repo, Spec{Kind: KindAgent, Run: "run-gem"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"gem.txt"}; !slices.Equal(c.Shell, want) || c.Unlisted != 1 {
		t.Fatalf("gemini review: shell %v unlisted %d, want %v and 1 (claude.txt)", c.Shell, c.Unlisted, want)
	}
	c, err = Resolve(ctx, e.repo, Spec{Kind: KindAgent, Run: "run-cc"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"claude.txt"}; !slices.Equal(c.Shell, want) || c.Unlisted != 0 {
		t.Fatalf("claude review: shell %v unlisted %d, want %v and 0", c.Shell, c.Unlisted, want)
	}
}

// BG21-01: a run whose manifest cannot be read has no directory and no busy
// spans to compare with. While its wrapper may have been running, a file
// written then is of unknown source: counted (Unknown), never listed as
// this Agent's command change (MR and discard take the listed paths). A run
// that had ended by then, or never launched, keeps nothing out.
func TestCommandChangesWithAnUnreadableRun(t *testing.T) {
	now := time.Now()
	ended := now.Add(-5 * time.Minute)
	for _, tc := range []struct {
		name    string
		runtime string // "" = no runtime.json
		unknown bool
	}{
		{"wrapper running", jsonOf(t, model.Runtime{PID: 1, Started: now.Add(-10 * time.Minute)}), true},
		{"runtime unreadable", `{"pid":`, true},
		{"ended before the write", jsonOf(t, model.Runtime{PID: 1, Started: now.Add(-10 * time.Minute), Exited: &ended}), false},
		{"never launched", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			store.Create(model.Manifest{Version: 1, ID: "run-a", Created: now.Add(-time.Hour), CWD: e.repo})
			fakeSnapshots(t, map[string]model.Snapshot{"run-a": {Agents: []model.Agent{{
				Status: model.Active, UserTurns: []model.Entry{{Time: now.Add(-2 * time.Minute)}}, Seen: now,
			}}}})
			store.Create(model.Manifest{Version: 1, ID: "run-bad"})
			dir, _ := store.Dir("run-bad")
			write(t, filepath.Join(dir, "manifest.json"), `{"version":1,"id":"run-b`)
			if tc.runtime != "" {
				write(t, filepath.Join(dir, "runtime.json"), tc.runtime)
			}
			const rel = "gen/o[u]t*?.go" // a pathspec-looking name
			touch(t, filepath.Join(e.repo, rel), "package gen\n", now.Add(-time.Minute))

			c, err := Resolve(context.Background(), e.repo, Spec{Kind: KindAgent, Run: "run-a"})
			if err != nil {
				t.Fatal(err)
			}
			listed := slices.Contains(c.Shell, rel) && slices.Contains(c.Paths, rel)
			if tc.unknown && (c.Unknown != 1 || len(c.Shell) != 0 || len(c.Paths) != 0) ||
				!tc.unknown && (c.Unknown != 0 || !listed) {
				t.Fatalf("unknown=%d shell=%v paths=%v, want unknown source %v", c.Unknown, c.Shell, c.Paths, tc.unknown)
			}
			if c.Unlisted != 0 {
				t.Fatalf("unlisted = %d: an unreadable run is not another Agent's known work", c.Unlisted)
			}
		})
	}
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// FT10-03: an Agent comparison asks loomd which other Agents also changed
// its files (edit records at their time, command changes at their mtime)
// and tags exactly those files.
func TestAgentCompareTagsFilesOtherAgentsChanged(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)
	abs := func(rel string) string { return filepath.Join(e.repo, rel) }
	edit := now.Add(-90 * time.Second)
	store.Create(model.Manifest{Version: 1, ID: "run-a", Created: now.Add(-time.Hour), CWD: e.repo})
	fakeSnapshots(t, map[string]model.Snapshot{"run-a": {Agents: []model.Agent{{
		Status: model.Active, UserTurns: []model.Entry{{Time: now.Add(-2 * time.Minute)}},
		Changes: []model.Change{{Path: abs("a [1].go"), Kind: "update", At: edit}}, Seen: now,
	}}}})
	touch(t, abs("a [1].go"), "edited\n", edit)
	touch(t, abs("gen.go"), "generated\n", now.Add(-time.Minute)) // a command change
	var asked map[string]time.Time
	SetOverlaps(func(run string, changed map[string]time.Time) map[string][]OtherAgent {
		if run != "run-a" {
			t.Errorf("asked for run %q", run)
		}
		asked = changed
		return map[string][]OtherAgent{abs("a [1].go"): {{Run: "run-b", WS: "ws", Title: "B"}}}
	})
	t.Cleanup(func() { SetOverlaps(nil) })
	c, err := Resolve(ctx, e.repo, Spec{Kind: KindAgent, Run: "run-a"})
	if err != nil {
		t.Fatal(err)
	}
	files, _, err := Files(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if len(asked) != 2 || !asked[abs("a [1].go")].Equal(edit) || !asked[abs("gen.go")].Equal(now.Add(-time.Minute)) {
		t.Fatalf("asked %v", asked)
	}
	also := map[string]int{}
	for _, f := range files {
		also[f.Path] = len(f.AlsoBy)
	}
	if len(files) != 2 || also["a [1].go"] != 1 || also["gen.go"] != 0 {
		t.Fatalf("files %+v", files)
	}
}
