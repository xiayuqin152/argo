package review

import (
	"context"
	"encoding/json"
	"net/http"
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

func TestAgentCompareAfterMoveAndOtherRunExit(t *testing.T) {
	repo := newRepo(t, filepath.Join(isolate(t), "repo"))
	now := time.Now()
	start, exit := now.Add(-time.Hour), now.Add(-time.Minute)
	for _, id := range []string{"run-a", "run-b"} {
		if err := store.Create(model.Manifest{Version: 1, ID: id, Created: start, CWD: repo}); err != nil {
			t.Fatal(err)
		}
	}
	RecordAgentStart(t.Context(), "run-a", repo)
	if err := store.Write("run-b", "runtime.json", model.Runtime{Started: start, Exited: &exit}); err != nil {
		t.Fatal(err)
	}
	fakeSnapshots(t, map[string]model.Snapshot{
		"run-a": {Agents: []model.Agent{{Started: start, Status: model.Active,
			Changes: []model.Change{{Path: "draft.txt", Kind: "add", At: now}}}}},
		"run-b": {Agents: []model.Agent{{Started: start, Status: model.Done, Seen: exit,
			Changes: []model.Change{{Path: "README.md", At: exit.Add(-time.Minute)}}}}},
	})
	// The uncommitted edit survives run-b, even if touched after exit.
	other := filepath.Join(repo, "README.md")
	touch(t, other, "run-b\n", exit.Add(-time.Minute))
	if err := os.Chtimes(other, now, now); err != nil {
		t.Fatal(err)
	}
	// A shell move leaves the old name in the edit record.
	draft := filepath.Join(repo, "draft.txt")
	touch(t, draft, "run-a\n", now)
	if err := os.Rename(draft, filepath.Join(repo, "mine.txt")); err != nil {
		t.Fatal(err)
	}
	c, err := Resolve(t.Context(), repo, Spec{Kind: KindAgent, Run: "run-a"})
	if err != nil || c.Inferred != InferredSnapshot || !slices.Equal(c.Paths, []string{"mine.txt"}) || !slices.Equal(c.Shell, c.Paths) || c.Unlisted != 1 {
		t.Fatalf("base=%s paths=%v shell=%v unlisted=%d err=%v", c.Inferred, c.Paths, c.Shell, c.Unlisted, err)
	}
}

func TestAgentFilesDoNotExpandADeletedFileIntoADirectory(t *testing.T) {
	repo := newRepo(t, filepath.Join(isolate(t), "repo"))
	run(t, repo, "mv", "src/app.go", "moved.go")
	old := filepath.Join(repo, "README.md")
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	// The other run's copy looks like a rename of the deleted README.
	write(t, filepath.Join(old, "copy"), "hello\n")
	write(t, filepath.Join(old, "other"), "unrelated\n")
	run(t, repo, "add", "-A")
	c := Compare{Kind: KindAgent, Repo: repo, Base: "HEAD", Paths: []string{"README.md", "moved.go", "src/app.go"}}
	files, totals, err := Files(t.Context(), c)
	if err != nil || !slices.Equal(statusList(files), []string{"D README.md", "R moved.go"}) ||
		files[1].OldPath != "src/app.go" || totals.Added != 0 || totals.Removed != 1 {
		t.Fatalf("files=%+v totals=%+v err=%v", files, totals, err)
	}
}

func TestCommandChangesRespectDirectoryBoundaries(t *testing.T) {
	base := isolate(t)
	repo := newRepo(t, filepath.Join(base, "repo"))
	// The old tracked file is deleted. A different file reachable through
	// the new link must not supply a modification time for that deletion.
	run(t, repo, "rm", "-q", "src/app.go")
	outside := filepath.Join(base, "outside")
	write(t, filepath.Join(outside, "app.go"), "other\n")
	if err := os.Symlink(outside, filepath.Join(repo, "src")); err != nil {
		t.Fatal(err)
	}
	// Git lists a nested bare repository's metadata as untracked. A file
	// named HEAD in an ordinary directory still belongs to this checkout.
	run(t, repo, "init", "-q", "--bare", "nested.git")
	write(t, filepath.Join(repo, "ordinary/HEAD"), "ordinary\n")
	c := Compare{Kind: KindAgent, Repo: repo, Base: "HEAD"}
	snap := model.Snapshot{Agents: []model.Agent{{Status: model.Active, Started: time.Now().Add(-time.Minute)}}}
	err := commandChanges(t.Context(), &c, model.Manifest{CWD: repo}, model.Runtime{}, false, snap)
	if err != nil || !slices.Equal(c.Shell, []string{"ordinary/HEAD", "src"}) {
		t.Fatalf("shell=%v err=%v", c.Shell, err)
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

func TestBusySpansMonotonicCursorEquivalence(t *testing.T) {
	base := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	sec := func(n int) time.Time { return base.Add(time.Duration(n) * time.Second) }
	now := sec(1000)

	// Reference quadratic busySpans for exact semantic comparison.
	refBusySpans := func(s model.Snapshot, now time.Time) []span {
		if len(s.Agents) == 0 {
			return nil
		}
		var starts, marks []time.Time
		for _, ut := range s.Agents[0].UserTurns {
			if !ut.Time.IsZero() {
				starts = append(starts, ut.Time)
			}
		}
		working := false
		var out []span
		for i, a := range s.Agents {
			for _, list := range [][]model.Entry{a.Entries, a.Steps} {
				for _, e := range list {
					marks = append(marks, e.Time)
				}
			}
			for _, c := range a.Changes {
				marks = append(marks, c.At)
			}
			marks = append(marks, a.Seen, a.StatusAt, a.ActivityAt)
			live := a.Status == model.Active || a.Status == model.Waiting || len(a.Open) > 0 || len(a.Background) > 0
			working = working || live
			if i > 0 && !a.Started.IsZero() {
				to := a.Seen
				if live {
					to = now
				}
				if to.After(a.Started) {
					out = append(out, span{a.Started.Add(-busySlack), to.Add(busySlack)})
				}
			}
		}
		if len(starts) == 0 && !s.Agents[0].Started.IsZero() {
			a := s.Agents[0]
			to := a.Seen
			if working {
				to = now
			}
			if !to.Before(a.Started) {
				out = append(out, span{a.Started.Add(-busySlack), to.Add(busySlack)})
			}
		}
		slices.SortFunc(starts, func(a, b time.Time) int { return a.Compare(b) })
		slices.SortFunc(marks, func(a, b time.Time) int { return a.Compare(b) })
		for i, from := range starts {
			to := from
			last := i == len(starts)-1
			for _, m := range marks {
				if m.Before(from) {
					continue
				}
				if !last && !m.Before(starts[i+1]) {
					break
				}
				to = m
			}
			if last && working {
				to = now
			}
			out = append(out, span{from.Add(-busySlack), to.Add(busySlack)})
		}
		return out
	}

	cases := []struct {
		name string
		snap model.Snapshot
	}{
		{
			name: "duplicate starts and out-of-order marks",
			snap: model.Snapshot{Agents: []model.Agent{{
				Status: model.Done,
				UserTurns: []model.Entry{
					{Time: sec(200)},
					{Time: sec(100)},
					{Time: sec(100)}, // duplicate start
					{Time: sec(300)},
					{Time: sec(300)}, // duplicate last start
				},
				Entries: []model.Entry{{Time: sec(250)}, {Time: sec(120)}, {Time: sec(50)}},
				Steps:   []model.Entry{{Time: sec(320)}, {Time: sec(100)}, {Time: sec(150)}},
				Changes: []model.Change{{At: sec(299)}, {At: sec(350)}},
			}}},
		},
		{
			name: "empty marks with multiple turns",
			snap: model.Snapshot{Agents: []model.Agent{{
				Status:    model.Done,
				UserTurns: []model.Entry{{Time: sec(300)}, {Time: sec(100)}, {Time: sec(100)}},
			}}},
		},
		{
			name: "overlapping subagents and active main agent",
			snap: model.Snapshot{Agents: []model.Agent{
				{
					Status:    model.Active,
					UserTurns: []model.Entry{{Time: sec(400)}, {Time: sec(100)}},
					Entries:   []model.Entry{{Time: sec(180)}, {Time: sec(420)}},
				},
				{Started: sec(150), Seen: sec(260)},
				{Started: sec(255), Seen: sec(350)},
				{Started: sec(50), Seen: sec(90)},
			}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := busySpans(tc.snap, now)
			want := refBusySpans(tc.snap, now)
			// Verify merged invariant: strictly sorted, disjoint, non-inverted.
			for i, s := range got {
				if s.from.After(s.to) {
					t.Fatalf("inverted span[%d]: %+v", i, s)
				}
				if i > 0 && !s.from.After(got[i-1].to) {
					t.Fatalf("unmerged/unsorted spans %+v and %+v", got[i-1], s)
				}
			}
			// Sample every second across the whole timeline and verify exact coverage parity.
			for s := 0; s <= 1010; s++ {
				pt := sec(s)
				if coversMerged(got, pt) != covers(want, pt) {
					t.Fatalf("at +%ds: coversMerged=%v, ref covers=%v (got=%v want=%v)", s, coversMerged(got, pt), covers(want, pt), got, want)
				}
			}
		})
	}
}

func TestMergeSpansCoversMergedAndRuntimeClamping(t *testing.T) {
	base := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	sec := func(n int) time.Time { return base.Add(time.Duration(n) * time.Second) }

	cases := []struct {
		name  string
		input []span
	}{
		{"empty", nil},
		{"single", []span{{sec(10), sec(20)}}},
		{"adjacent", []span{{sec(20), sec(30)}, {sec(10), sec(20)}}},
		{"overlapping and unsorted", []span{{sec(40), sec(50)}, {sec(10), sec(25)}, {sec(15), sec(20)}, {sec(22), sec(35)}}},
		{"inverted dropped", []span{{sec(30), sec(10)}, {sec(15), sec(20)}, {sec(50), sec(40)}}},
		{"all inverted", []span{{sec(30), sec(10)}, {sec(50), sec(40)}}},
		{"zero-from unreadableSpan", []span{{sec(50), sec(60)}, {time.Time{}, sec(30)}}},
	}
	probes := []time.Time{time.Time{}, sec(0), sec(5), sec(10), sec(15), sec(20), sec(25), sec(30), sec(35), sec(40), sec(45), sec(50), sec(60), sec(70)}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := slices.Clone(tc.input)
			merged := mergeSpans(slices.Clone(tc.input))
			for i, s := range merged {
				if s.from.After(s.to) {
					t.Fatalf("inverted span in merged: %+v", s)
				}
				if i > 0 && !s.from.After(merged[i-1].to) {
					t.Fatalf("overlapping/unsorted spans in merged: %+v %+v", merged[i-1], s)
				}
			}
			for _, pt := range probes {
				if coversMerged(merged, pt) != covers(raw, pt) {
					t.Fatalf("probe %v: coversMerged=%v, covers=%v (merged=%v raw=%v)", pt, coversMerged(merged, pt), covers(raw, pt), merged, raw)
				}
			}
		})
	}

	// runSpansWithRuntime clamping when spans extend past or start after rt.Exited + busySlack.
	exited := sec(100)
	rt := model.Runtime{Started: sec(10), Exited: &exited}
	m := model.Manifest{ID: "run-clamp", Created: sec(10), Profile: model.Profile{Engine: "claude"}}
	snap := model.Snapshot{Agents: []model.Agent{{
		Status: model.Done,
		UserTurns: []model.Entry{
			{Time: sec(20)},  // [18, 52] - fully before limit (102)
			{Time: sec(80)},  // [78, 122] -> clamped to [78, 102]
			{Time: sec(200)}, // [198, 222] -> starts after limit (102), must be dropped
		},
		Entries: []model.Entry{{Time: sec(50)}, {Time: sec(120)}, {Time: sec(220)}},
	}}}
	got := runSpansWithRuntime(m, rt, true, snap, true, sec(500))
	if len(got) != 2 {
		t.Fatalf("clamped spans = %v, want 2 spans", got)
	}
	limit := exited.Add(busySlack)
	if !got[1].to.Equal(limit) {
		t.Fatalf("clamped span[1].to = %v, want %v", got[1].to, limit)
	}
	if coversMerged(got, sec(103)) || !coversMerged(got, limit) || coversMerged(got, sec(200)) {
		t.Fatalf("clamped coverage mismatch: %v", got)
	}

	// Non-native engine where start - busySlack > exited + busySlack returns nil (no inverted span).
	earlyExit := sec(10)
	mOther := model.Manifest{ID: "run-other", Created: sec(100), Profile: model.Profile{Engine: "other"}}
	if spans := runSpansWithRuntime(mOther, model.Runtime{Exited: &earlyExit}, true, model.Snapshot{}, false, sec(500)); len(spans) != 0 {
		t.Fatalf("inverted non-native span not dropped: %v", spans)
	}
}

func TestOverlapsSymlinksAndRoot(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real", "ws")
	subDir := filepath.Join(realDir, "repo")
	if err := os.MkdirAll(subDir, 0755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(base, "link-ws")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}

	if !overlaps(linkDir, subDir) || !overlaps(subDir, linkDir) {
		t.Fatal("overlaps missed symlinked parent/child")
	}
	if !overlaps(filepath.Join(linkDir, "deleted-sub"), realDir) {
		t.Fatal("overlaps missed deleted subdirectory under symlink")
	}
	if !overlaps("/", "/sub") || !overlaps("/sub", "/") {
		t.Fatal("overlaps missed root directory containment")
	}
	if overlaps("/", "rel") || overlaps("rel", "/") {
		t.Fatal("overlaps matched relative path against root")
	}
	if overlaps("/a/b", "/a/bc") || overlaps("", "/a") {
		t.Fatal("overlaps false positive on sibling prefix or empty path")
	}
}

func TestCommandChangesRecognizesSymlinkedOtherAgent(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	now := time.Now()
	t1 := now.Add(-5 * time.Minute)
	linkRepo := filepath.Join(e.base, "link-repo")
	if err := os.Symlink(e.repo, linkRepo); err != nil {
		t.Fatal(err)
	}

	store.Create(model.Manifest{Version: 1, ID: "run-a", Created: now.Add(-time.Hour), CWD: e.repo})
	store.Create(model.Manifest{Version: 1, ID: "run-b", Created: now.Add(-time.Hour), CWD: linkRepo})
	fakeSnapshots(t, map[string]model.Snapshot{
		"run-a": {Agents: []model.Agent{{Status: model.Active, UserTurns: []model.Entry{{Time: t1}}, Seen: now}}},
		"run-b": {Agents: []model.Agent{{
			Status:    model.Done,
			UserTurns: []model.Entry{{Time: now.Add(-2 * time.Minute)}},
			Seen:      now.Add(-1 * time.Minute),
			Changes:   []model.Change{{Path: filepath.Join(linkRepo, "b_tool.go"), At: now.Add(-90 * time.Second)}},
		}}},
	})
	touch(t, filepath.Join(e.repo, "a_only.go"), "package a\n", now.Add(-30*time.Second))
	touch(t, filepath.Join(e.repo, "b_shell.go"), "package b\n", now.Add(-90*time.Second))
	touch(t, filepath.Join(e.repo, "b_tool.go"), "package b\n", now.Add(-20*time.Second)) // touched during a-only window, but in b's symlinked edit records

	c, err := Resolve(ctx, e.repo, Spec{Kind: KindAgent, Run: "run-a"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.Shell, []string{"a_only.go"}) {
		t.Fatalf("shell = %v, want [a_only.go]", c.Shell)
	}
	if c.Unlisted != 2 {
		t.Fatalf("unlisted = %d, want 2 (b_shell.go, b_tool.go)", c.Unlisted)
	}
}

// K14: othersAround must still collect edited[p] from exited Agents whose
// wrapper exited before earliest - busySlack, so files they edited cannot be
// attributed to another Agent's loose-file list or deleted (e.g., on
// filesystems without birth time or after atomic temp+rename writes), while
// still skipping their busy spans.
func TestLooseFilesProtectsExitedAgentEditedFiles(t *testing.T) {
	e := newRootEnv(t)
	now := time.Now()
	turn := now.Add(-10 * time.Minute)
	exited := now.Add(-30 * time.Minute) // well before earliest (-5m) - busySlack

	store.Create(model.Manifest{Version: 1, ID: "run-a", Created: now.Add(-time.Hour), CWD: e.root})
	store.Create(model.Manifest{Version: 1, ID: "run-b", Created: now.Add(-time.Hour), CWD: e.root})
	store.Create(model.Manifest{Version: 1, ID: "run-c", Created: now.Add(-time.Hour), CWD: e.pack})
	for _, id := range []string{"run-b", "run-c"} {
		if err := store.Write(id, "runtime.json", model.Runtime{
			PID:     1,
			Started: now.Add(-50 * time.Minute),
			Exited:  &exited,
		}); err != nil {
			t.Fatal(err)
		}
	}

	fakeSnapshots(t, map[string]model.Snapshot{
		"run-a": {Agents: []model.Agent{{
			Status:    model.Active,
			UserTurns: []model.Entry{{Time: turn}},
			Seen:      now,
		}}},
		// run-b exited at -30m, but names exited-b.txt in its edit records.
		// Also include a late bogus mark at -5m to verify endedBefore still skips its spans.
		"run-b": {Agents: []model.Agent{{
			Status:    model.Done,
			UserTurns: []model.Entry{{Time: now.Add(-45 * time.Minute)}},
			Entries:   []model.Entry{{Time: now.Add(-5 * time.Minute)}},
			Changes:   []model.Change{{Path: filepath.Join(e.root, "exited-b.txt"), Kind: "create", At: now.Add(-40 * time.Minute)}},
			Seen:      now.Add(-5 * time.Minute),
		}}},
		// run-c worked in e.pack and exited at -30m, but edited exited-c.txt at e.root.
		"run-c": {Agents: []model.Agent{{
			Status:    model.Done,
			UserTurns: []model.Entry{{Time: now.Add(-45 * time.Minute)}},
			Changes:   []model.Change{{Path: filepath.Join(e.root, "exited-c.txt"), Kind: "create", At: now.Add(-40 * time.Minute)}},
			Seen:      now.Add(-35 * time.Minute),
		}}},
	})

	births := map[string]time.Time{}
	write(t, filepath.Join(e.root, "mine.txt"), "a\n")
	births[filepath.Join(e.root, "mine.txt")] = now.Add(-5 * time.Minute)

	// Atomic rewrite gives exited-b.txt a new birth time inside run-a's busy span.
	write(t, filepath.Join(e.root, "exited-b.txt"), "b\n")
	births[filepath.Join(e.root, "exited-b.txt")] = now.Add(-4 * time.Minute)

	// Filesystem without birth time falls back to ModTime inside run-a's busy span.
	touch(t, filepath.Join(e.root, "exited-c.txt"), "c\n", now.Add(-3*time.Minute))

	defer func(f func(string) (time.Time, bool)) { birthOf = f }(birthOf)
	birthOf = func(p string) (time.Time, bool) { at, ok := births[p]; return at, ok }

	var got LooseFiles
	if code := e.do(t, "GET", "/api/review/agent-loose?"+q("ws", e.ws.ID, "run", "run-a"), nil, &got); code != http.StatusOK {
		t.Fatalf("agent-loose = %d", code)
	}
	var names []string
	for _, f := range got.Files {
		names = append(names, f.Name)
	}
	if !slices.Equal(names, []string{"mine.txt"}) {
		t.Fatalf("loose files = %v, want [mine.txt]", names)
	}

	for _, name := range []string{"exited-b.txt", "exited-c.txt"} {
		if code := e.do(t, "POST", "/api/review/agent-loose/delete", map[string]any{
			"ws": e.ws.ID, "run": "run-a", "name": name,
		}, nil); code != http.StatusConflict {
			t.Fatalf("delete %s = %d, want 409 Conflict", name, code)
		}
		if _, err := os.Stat(filepath.Join(e.root, name)); err != nil {
			t.Fatalf("refused delete removed %s: %v", name, err)
		}
	}
}
