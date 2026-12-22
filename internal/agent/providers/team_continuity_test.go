package providers

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/workspace"
	"loom/internal/worktreesetup"
)

func TestTaskL3CannotStartSendAgainOrAnswer(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "record"), "", "", "", 0)
	level, parent := 3, "l2"
	caller := TaskMeta{ID: "l3", Run: "own-team", Level: &level, ParentTaskID: &parent, Autonomy: AutonomyFull,
		Status: TaskRunning, PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid())}
	writeTaskFixture(t, caller, "L0 in the prompt is not authority")
	q := TaskMessage{ID: "question:r0:1", Seq: 1, TaskFrame: TaskFrame{Version: 1, Kind: "question", Summary: "format", Question: &TaskQuestion{Text: "format?", Blocking: true}}}
	for _, id := range []string{"finished", "question"} {
		meta := TaskMeta{ID: id, Run: caller.Run, CLI: "claude", Engine: "claude", Workdir: dir, SessionID: id, Status: TaskDone}
		if id == "question" {
			meta.Coordination = &TaskCoordination{Sequence: 1, Messages: []TaskMessage{q}}
		}
		writeTaskFixture(t, meta, "read")
	}
	for _, cgroup := range []bool{false, true} {
		if cgroup {
			caller.Status, caller.PID = TaskDone, 0
			if err := writeTask(caller); err != nil {
				t.Fatal(err)
			}
			standInCgroups(t, map[int]string{os.Getpid(): cgroupV2(taskScopeUnit(caller.ID, "r0"))})
		}
		for name, invoke := range map[string]func() (TaskMeta, error){
			"start": func() (TaskMeta, error) {
				return StartTaskSpec(TaskSpec{CLI: "claude", Workdir: dir, Prompt: "L0"}, "/bin/false")
			},
			"send":   func() (TaskMeta, error) { return SendTask("finished", "continue", "/bin/false") },
			"again":  func() (TaskMeta, error) { return AgainTask("finished", TaskSpec{}, "/bin/false") },
			"answer": func() (TaskMeta, error) { return AnswerTask("question", q.ID, "JSON", caller.Run, "/bin/false") },
		} {
			if _, err := invoke(); err == nil || !strings.Contains(err.Error(), "L3 cannot") {
				t.Fatalf("%s cgroup=%v: %v", name, cgroup, err)
			}
		}
		if tasks, err := ListTasks(); err != nil || len(tasks) != 3 {
			t.Fatalf("refused caller created a task: %+v %v", tasks, err)
		}
	}
}

func TestTaskEventsSerializeKnownAndUnknownHierarchy(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	parent, level := "parent", 2
	for _, known := range []bool{false, true} {
		meta := TaskMeta{ID: fmt.Sprintf("events-%v", known), Status: TaskDone}
		if known {
			meta.ParentTaskID, meta.Level = &parent, &level
		}
		writeTaskFixture(t, meta, "")
		view, err := EventsTask(meta.ID, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(view)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(b, &fields); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"parent_task_id", "level", "depth"} {
			value, present := fields[key]
			if !present || !known && value != nil {
				t.Fatalf("unknown hierarchy must be null: %s", b)
			}
		}
		if known && (fields["parent_task_id"] != parent || fields["level"] != float64(level) || fields["depth"] != float64(level)) {
			t.Fatalf("known hierarchy lost: %s", b)
		}
	}
}

func TestTaskContinuationAuthorizesCallerBeforePreservingHierarchy(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	callerLevel, origLevel, originalParent := 1, 2, "original-parent"
	caller := TaskMeta{ID: "caller", Run: "team-a", Level: &callerLevel, Status: TaskRunning, PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid())}
	original := TaskMeta{ID: "original", Run: "team-b", ParentTaskID: &originalParent, Level: &origLevel}
	next := TaskMeta{Run: original.Run}
	if err := recordTaskParent(&next, []TaskMeta{caller, original}, original.ID); err == nil || !strings.Contains(err.Error(), "belongs to run") {
		t.Fatalf("cross-team continuation bypassed caller verification: %+v %v", next, err)
	}
	original.Run = caller.Run
	if err := recordTaskParent(&next, []TaskMeta{caller, original}, original.ID); err != nil || next.ParentTaskID != original.ParentTaskID || next.Level != original.Level || next.Run != original.Run {
		t.Fatalf("authorized continuation changed recorded hierarchy: %+v %v", next, err)
	}
	// Continuing an execution at or above the caller's own level (or unlevelled)
	// would reset delegation depth and must be rejected.
	callerLevel = 2
	if err := recordTaskParent(&next, []TaskMeta{caller, original}, original.ID); err == nil || !strings.Contains(err.Error(), "L3 delegation limit") {
		t.Fatalf("L2 continuing L2 bypassed L3 delegation ceiling: %+v %v", next, err)
	}
	caller.Level = nil
	next = TaskMeta{}
	if err := recordTaskParent(&next, []TaskMeta{caller}, ""); err != nil || next.ParentTaskID == nil || *next.ParentTaskID != caller.ID || next.Level != nil {
		t.Fatalf("historical caller invented a level: %+v %v", next, err)
	}
}

func TestStartTaskSpecChecksParentBeforeWorktree(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name, caller, continuation, run, team, want string
		foreign                                     bool
	}{
		{name: "worker again", caller: "worker", continuation: "again", foreign: true, want: "belongs to run"},
		{name: "worker prev", caller: "worker", continuation: "prev", foreign: true, want: "belongs to run"},
		{name: "lead again", caller: "lead", continuation: "again", foreign: true, want: "belongs to run"},
		{name: "lead prev", caller: "lead", continuation: "prev", foreign: true, want: "belongs to run"},
		{name: "missing original", continuation: "missing", want: "not found"},
		{name: "again run conflict", continuation: "again", run: "conflicting-run", want: "--run"},
		{name: "again team conflict", continuation: "again", team: "conflicting-team", want: "--team"},
		{name: "prev run conflict", continuation: "prev", run: "conflicting-run", want: "--run"},
		{name: "prev team conflict", continuation: "prev", team: "conflicting-team", want: "--team"},
		{name: "parent run conflict", caller: "worker", run: "conflicting-run", want: "--run"},
		{name: "parent team conflict", caller: "worker", team: "conflicting-team", want: "--team"},
		{name: "lead run conflict", caller: "lead", run: "conflicting-run", want: "--run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			t.Setenv("SHELL", "/bin/sh")
			taskTestScript(t, filepath.Join(dir, "claude"), "exit 0")
			repo := newGitRepo(t)
			gitFixture(t, repo, "branch", "-m", "trunk")
			origin := filepath.Join(dir, "origin.git")
			gitFixture(t, dir, "clone", "-q", "--bare", repo, origin)
			gitFixture(t, repo, "remote", "add", "origin", origin)
			gitFixture(t, repo, "fetch", "-q", "origin")
			gitFixture(t, repo, "remote", "set-head", "origin", "trunk")
			old := gitFixture(t, repo, "rev-parse", "HEAD")
			newer := gitFixture(t, origin, "commit-tree", old+"^{tree}", "-p", old, "-m", "remote advance")
			gitFixture(t, origin, "update-ref", "refs/heads/trunk", newer)
			fetchHead, err := os.ReadFile(filepath.Join(repo, ".git", "FETCH_HEAD"))
			if err != nil {
				t.Fatal(err)
			}
			worktrees := gitFixture(t, repo, "worktree", "list", "--porcelain")
			var config map[string]any
			if err := json.Unmarshal([]byte(taskTestConfig), &config); err != nil {
				t.Fatal(err)
			}
			config["tasks"] = map[string]any{"worktreeRoot": filepath.Join(dir, "worktrees")}
			config[workspace.LocalMainFastForwardKey] = true
			b, err := json.Marshal(config)
			if err != nil {
				t.Fatal(err)
			}
			configPath, err := ConfigPath()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(configPath, b, 0600); err != nil {
				t.Fatal(err)
			}
			setupMarker := filepath.Join(dir, "setup-ran")
			t.Setenv("PREFLIGHT_SETUP_MARKER", setupMarker)
			if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{Init: `printf setup > "$PREFLIGHT_SETUP_MARKER"`}); err != nil {
				t.Fatal(err)
			}
			original := TaskMeta{ID: "original", Run: "original-run", Team: "original-team", Status: TaskDone,
				CLI: "claude", Engine: "claude", Workdir: repo, SessionID: "native-original"}
			writeTaskFixture(t, original, "continue")
			callerRun := original.Run
			if tc.foreign {
				callerRun = "other-run"
			}
			wantTasks := 1
			switch tc.caller {
			case "worker":
				writeTaskFixture(t, TaskMeta{ID: "caller", Run: callerRun, Team: original.Team, Status: TaskRunning,
					PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid())}, "")
				wantTasks++
			case "lead":
				if err := store.Create(model.Manifest{ID: callerRun, Created: time.Now(), CWD: repo}); err != nil {
					t.Fatal(err)
				}
				if err := store.Write(callerRun, "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid())}); err != nil {
					t.Fatal(err)
				}
			}
			tracePath := filepath.Join(dir, "git-trace")
			t.Setenv("GIT_TRACE", tracePath)
			spec := TaskSpec{CLI: "claude", Autonomy: AutonomyFull, Workdir: repo, Prompt: "continue",
				Worktree: "feat/preflight", Run: tc.run, Team: tc.team}
			var startErr error
			if tc.continuation == "again" {
				_, startErr = AgainTask(original.ID, spec, "/bin/false")
			} else {
				if tc.continuation == "prev" {
					spec.Prev = original.ID
				} else if tc.continuation == "missing" {
					spec.Again = "missing"
				}
				_, startErr = StartTaskSpec(spec, "/bin/false")
			}
			if startErr == nil || !strings.Contains(startErr.Error(), tc.want) {
				t.Errorf("expected %q refusal, got %v", tc.want, startErr)
			}
			if tc.run != "" || tc.team != "" {
				var usage *control.Error
				if !errors.As(startErr, &usage) || usage.Code != control.CodeUsage {
					t.Errorf("explicit identity conflict must be a usage error: %v", startErr)
				}
			}
			trace, err := os.ReadFile(tracePath)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			for _, command := range []string{"git fetch", "git worktree add"} {
				if strings.Contains(string(trace), command) {
					t.Errorf("refused launch ran %s", command)
				}
			}
			if got := gitFixture(t, repo, "rev-parse", "trunk"); got != old {
				t.Errorf("refused launch fast-forwarded trunk: %s, want %s", got, old)
			}
			if got := gitFixture(t, repo, "rev-parse", "origin/trunk"); got != old {
				t.Errorf("refused launch fetched origin/trunk: %s, want %s", got, old)
			}
			if got, err := os.ReadFile(filepath.Join(repo, ".git", "FETCH_HEAD")); err != nil || string(got) != string(fetchHead) {
				t.Errorf("refused launch changed FETCH_HEAD: %q %v", got, err)
			}
			if got := gitFixture(t, repo, "worktree", "list", "--porcelain"); got != worktrees {
				t.Errorf("refused launch changed worktrees: %s", got)
			}
			if got := gitFixture(t, repo, "branch", "--list", spec.Worktree); got != "" {
				t.Errorf("refused launch created branch: %s", got)
			}
			if _, err := os.Stat(setupMarker); !os.IsNotExist(err) {
				t.Errorf("refused launch ran setup: %v", err)
			}
			if tasks, err := ListTasks(); err != nil || len(tasks) != wantTasks {
				t.Errorf("refused launch task count = %d, want %d: %v", len(tasks), wantTasks, err)
			}
		})
	}
}

func TestTaskMessagesRejectForgedCallerRun(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	caller := TaskMeta{ID: "worker-a", Run: "team-a", Status: TaskRunning, Autonomy: AutonomyFull,
		PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid())}
	writeTaskFixture(t, caller, "")
	q := TaskMessage{ID: "worker-b:r0:1", Seq: 1, TaskFrame: TaskFrame{Version: 1, Kind: "question", Summary: "input", Question: &TaskQuestion{Text: "input?", Blocking: true}}}
	writeTaskFixture(t, TaskMeta{ID: "worker-b", Run: "team-b", Status: TaskDone, Coordination: &TaskCoordination{Sequence: 1, Messages: []TaskMessage{q}}}, "")
	t.Setenv("LOOM_RUN_ID", "team-b")
	t.Setenv("LOOM_TASK_ID", "worker-b")
	for _, cgroup := range []bool{false, true} {
		if cgroup {
			caller.Status, caller.PID = TaskDone, 0
			if err := writeTask(caller); err != nil {
				t.Fatal(err)
			}
			standInCgroups(t, map[int]string{os.Getpid(): cgroupV2(taskScopeUnit(caller.ID, "r0"))})
		}
		if _, err := TaskRunIdentity(os.Getpid(), "", "team-b"); err == nil {
			t.Fatal("forged LOOM_RUN_ID admitted")
		}
		if _, err := AckTask("worker-b", q.ID, "team-b"); err == nil {
			t.Fatal("forged caller acknowledged another team's task")
		}
		if _, err := AnswerTask("worker-b", q.ID, "yes", "team-b", "/bin/false"); err == nil || !strings.Contains(err.Error(), "caller team") {
			t.Fatalf("forged answer reached continuation: %v", err)
		}
		meta, err := ReadTask("worker-b")
		if err != nil || meta.Coordination.AckedThrough != 0 || meta.AutoNext != "" {
			t.Fatalf("refusal changed target: %+v %v", meta, err)
		}
	}
}

func TestHistoricalDefaultHomeTeamsUseRecordedTranscript(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			path := filepath.Join(dir, ".codex", "sessions", "native.jsonl")
			if engine == "claude" {
				path = filepath.Join(dir, ".claude", "projects", "project", "native.jsonl")
			}
			old := model.Manifest{ID: engine + "-old", Created: time.Now().Add(-time.Hour), WorkspaceID: "ws", Profile: model.Profile{Engine: engine}}
			if err := store.Create(old); err != nil {
				t.Fatal(err)
			}
			if err := store.Write(old.ID, "binding.json", Binding{SessionID: "native", Transcript: path}); err != nil {
				t.Fatal(err)
			}
			next := old
			next.ID, next.Created, next.Resume = engine+"-resumed", old.Created.Add(time.Minute), true
			next.RootSessionID, next.Transcript = "native", path
			if err := store.Create(next); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(dir, "wrong-current-claude"))
			t.Setenv("CODEX_HOME", filepath.Join(dir, "wrong-current-codex"))
			if runs, err := TeamRuns(next.ID); err != nil || !runs[old.ID] {
				t.Fatalf("recorded default home lost: %v %v", runs, err)
			}
			// No recorded layout: the current environment must not invent it.
			next.ID, next.Transcript = engine+"-unknown", filepath.Join(dir, "unknown.jsonl")
			if err := store.Create(next); err != nil {
				t.Fatal(err)
			}
			if runs, err := TeamRuns(next.ID); err != nil || len(runs) != 1 {
				t.Fatalf("unknown home inherited a team: %v %v", runs, err)
			}
		})
	}
}

func TestResumedTeamRechecksHomeAliasBeforeTaskHandoff(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	alias := filepath.Join(dir, "current")
	a, b := t.TempDir(), t.TempDir()
	for _, home := range []string{a, b} {
		writeLines(t, filepath.Join(home, ".codex", "sessions", "native.jsonl"), codexMeta("native", "", ""))
	}
	if err := os.Symlink(a, alias); err != nil {
		t.Fatal(err)
	}
	lead := model.Manifest{ID: "lead", Created: time.Now().Add(-time.Hour), WorkspaceID: "ws", CWD: dir,
		Profile: model.Profile{Engine: "codex"}, NativeHome: filepath.Join(a, ".codex"), RootSessionID: "native",
		Transcript: filepath.Join(a, ".codex", "sessions", "native.jsonl")}
	next := lead
	next.ID, next.Created, next.Resume, next.TeamID = "resumed", lead.Created.Add(time.Minute), true, lead.ID
	next.NativeHome = filepath.Join(alias, ".codex")
	next.Transcript = filepath.Join(next.NativeHome, "sessions", "native.jsonl")
	for _, m := range []model.Manifest{lead, next} {
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	task := TaskMeta{ID: "worker", Run: lead.ID}
	if err := taskRunMatches(task, next.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(b, alias); err != nil {
		t.Fatal(err)
	}
	if err := taskRunMatches(task, next.ID); err == nil || !strings.Contains(err.Error(), "belongs to run") {
		t.Fatalf("retargeted HOME retained the original team's task access: %v", err)
	}
}

func TestResumedTeamFiltersAndInteractiveWriterExemption(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	old := model.Manifest{ID: "old", Created: time.Now().Add(-time.Hour), WorkspaceID: "ws", CWD: dir,
		Profile: model.Profile{Engine: "codex"}, NativeHome: filepath.Join(dir, ".codex"), RootSessionID: "native", Transcript: filepath.Join(dir, ".codex", "sessions", "native.jsonl")}
	if err := store.Create(old); err != nil {
		t.Fatal(err)
	}
	resumed := old
	resumed.ID, resumed.Created, resumed.Resume = "resumed", old.Created.Add(time.Minute), true
	if err := store.Create(resumed); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(resumed.ID, "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid())}); err != nil {
		t.Fatal(err)
	}
	meta := TaskMeta{ID: "worker", Run: old.ID, Team: "retained-team", Name: "fix", Status: TaskDone, Workdir: dir, WriteRoot: dir, CLI: "claude", Engine: "claude", SessionID: "worker-native"}
	writeTaskFixture(t, meta, "read")
	got, err := ResolveTaskRef(TaskRef{Name: "fix", Run: resumed.ID})
	if err != nil || got.ID != meta.ID || got.Run != old.ID {
		t.Fatalf("name lost historical task: %+v %v", got, err)
	}
	if rows, err := TaskBoard(BoardFilter{Run: resumed.ID}, false); err != nil || len(rows) != 1 || rows[0].Run != old.ID || rows[0].Family != meta.ID {
		t.Fatalf("board lost original ownership: %+v %v", rows, err)
	}
	if err := checkInteractiveWriters(meta); err != nil {
		t.Fatalf("resumed Lead not exempt: %v", err)
	}
	// The process claim names the live resumed Lead, while continuations
	// inherit the original run and family without ForceShared.
	t.Setenv("LOOM_RUN_ID", resumed.ID)
	fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "record"), jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	runner := testRunner(t, dir)
	next := tasker{t}.await(SendTask(meta.ID, "continue", runner))
	again := tasker{t}.await(AgainTask(next.ID, TaskSpec{}, runner))
	direct := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "claude", Autonomy: AutonomyFull, Workdir: dir,
		Name: meta.Name, Prompt: "continue", Again: meta.ID, TaskID: meta.ID}, runner))
	q := TaskMessage{ID: "question:r0:1", Seq: 1, TaskFrame: TaskFrame{Version: 1, Kind: "question", Summary: "format", Question: &TaskQuestion{Text: "format?", Blocking: true}}}
	meta.ID, meta.SessionID, meta.Name = "question", "question-native", "question"
	meta.Coordination = &TaskCoordination{Sequence: 1, Messages: []TaskMessage{q}}
	writeTaskFixture(t, meta, "read")
	answer := tasker{t}.await(AnswerTask(meta.ID, q.ID, "JSON", resumed.ID, runner))
	for _, round := range []TaskMeta{next, again, direct, answer} {
		if round.Run != old.ID || round.Team != meta.Team || round.ForceShared || round.ParentTaskID != nil || round.Level != nil {
			t.Fatalf("continuation rewrote original identity: %+v", round)
		}
	}
	// Another live run in this same team is still a competing writer when
	// it is not the caller. The fixture owns and closes this process.
	peer := exec.Command("/bin/cat")
	input, err := peer.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := peer.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { input.Close(); peer.Wait() })
	sibling := resumed
	sibling.ID, sibling.Created = "same-team-writer", resumed.Created.Add(time.Minute)
	if err := store.Create(sibling); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(sibling.ID, "runtime.json", model.Runtime{PID: peer.Process.Pid, ProcessStart: ProcessStart(peer.Process.Pid)}); err != nil {
		t.Fatal(err)
	}
	if err := checkInteractiveWriters(meta); !errors.Is(err, ErrInteractiveWriter) || !strings.Contains(err.Error(), sibling.ID) {
		t.Fatalf("another same-team writer was exempted: %v", err)
	}
	writeTaskFixture(t, TaskMeta{ID: "duplicate", Run: resumed.ID, Name: "fix", Status: TaskDone}, "")
	if _, err := ResolveTaskRef(TaskRef{Name: "fix", Run: resumed.ID}); err == nil || !strings.Contains(err.Error(), "2 个") {
		t.Fatalf("name ambiguity lost: %v", err)
	}
	other := old
	other.ID, other.WorkspaceID = "other", "another-workspace"
	if err := store.Create(other); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(other.ID, "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid())}); err != nil {
		t.Fatal(err)
	}
	if err := checkInteractiveWriters(meta); !errors.Is(err, ErrInteractiveWriter) {
		t.Fatalf("unrelated live writer exempted: %v", err)
	}
	if _, err := ResolveTaskRef(TaskRef{Name: "fix", Run: other.ID}); err == nil {
		t.Fatal("name crossed workspace scope")
	}
}

func TestResumedTeamKeepsHistoricalTasksAndAuthorization(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	old := model.Manifest{Version: 1, ID: "old-lead", Created: time.Now().Add(-3 * time.Minute), WorkspaceID: "workspace", CWD: dir,
		Profile: model.Profile{Engine: "codex", Command: "codex"}, NativeHome: filepath.Join(dir, ".codex"), Leader: true}
	if err := store.Create(old); err != nil {
		t.Fatal(err)
	}
	// A real Codex launch learns its session from binding.json, after start.
	binding := Binding{SessionID: "native-lead", Transcript: filepath.Join(dir, ".codex", "sessions", "lead.jsonl")}
	if err := store.Write(old.ID, "binding.json", binding); err != nil {
		t.Fatal(err)
	}
	q := TaskMessage{TaskFrame: TaskFrame{Version: 1, Kind: "question", Summary: "need input", Question: &TaskQuestion{Text: "format?", Blocking: true}}, ID: "worker:r0:1", Seq: 1}
	writeTaskFixture(t, TaskMeta{ID: "worker", Run: old.ID, CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly, SessionID: "worker-native", Workdir: dir, Status: TaskDone, Created: old.Created,
		Coordination: &TaskCoordination{Sequence: 1, Messages: []TaskMessage{q}}}, "read")
	resumed := old
	resumed.ID, resumed.Created, resumed.Resume = "resumed-lead", old.Created.Add(time.Minute), true
	resumed.RootSessionID, resumed.Transcript = binding.SessionID, binding.Transcript
	for range 2 {
		if err := store.Create(resumed); err != nil {
			t.Fatal(err)
		}
		t.Run(resumed.ID, func(t *testing.T) {
			var members taskMembers
			snap := model.Snapshot{Agents: []model.Agent{{ID: "lead"}}}
			loadTasks(resumed, &snap, &members)
			if len(snap.Agents) != 2 || snap.Agents[1].ID != TaskMemberID("worker") {
				t.Errorf("resumed team lost its original worker: %+v", snap)
			}
			if _, err := AckTask("worker", q.ID, resumed.ID); err != nil {
				t.Errorf("resumed Lead cannot acknowledge original worker: %v", err)
			}
		})
		resumed.ID, resumed.Created = "resumed-again", resumed.Created.Add(time.Minute)
	}
	fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "record"), jsonLines(t, claudeStream(protocolFrame(t, TaskFrame{Kind: "result", Report: successfulReport()}), false)...), "", "", 0)
	runner := testRunner(t, dir)
	if _, err := AnswerTask("worker", "wrong-question", "JSON", "resumed-again", runner); err == nil {
		t.Fatal("resume bypassed the question identity boundary")
	}
	answered := tasker{t}.await(AnswerTask("worker", q.ID, "JSON", "resumed-again", runner))
	if answered.Run != old.ID || answered.Prev != "worker" || answered.TaskID != "worker" || answered.InReplyTo != q.ID || answered.ParentTaskID != nil || answered.Level != nil {
		t.Fatalf("answer changed original ownership or invented historical ancestry: %+v", answered)
	}
	got, err := ReadTask("worker")
	if err != nil || got.Run != old.ID {
		t.Fatalf("original ownership changed: %+v %v", got, err)
	}
	for _, change := range []string{"workspace", "engine", "home", "transcript", "session", "fork", "missing-transcript"} {
		t.Run(change, func(t *testing.T) {
			other := resumed
			other.ID, other.Created = "other-"+change, resumed.Created.Add(time.Minute)
			switch change {
			case "workspace":
				other.WorkspaceID = "elsewhere"
			case "engine":
				other.Profile.Engine = "claude"
			case "home":
				other.NativeHome = filepath.Join(dir, "different-home")
			case "transcript":
				other.Transcript = filepath.Join(dir, "different-transcript")
			case "session":
				other.RootSessionID = "different-session"
			case "fork":
				other.Resume, other.ForkSourceID, other.ForkRunID = false, binding.SessionID, old.ID
			case "missing-transcript":
				other.Transcript = ""
			}
			if err := store.Create(other); err != nil {
				t.Fatal(err)
			}
			var members taskMembers
			snap := model.Snapshot{Agents: []model.Agent{{ID: "lead"}}}
			loadTasks(other, &snap, &members)
			if len(snap.Agents) != 1 {
				t.Fatalf("unrelated scope inherited tasks: %+v", snap)
			}
			if _, err := AckTask("worker", q.ID, other.ID); err == nil {
				t.Fatal("unrelated scope acknowledged original worker")
			}
			if _, err := AnswerTask("worker", q.ID, "JSON", other.ID, "/bin/false"); err == nil {
				t.Fatal("unrelated scope answered original worker")
			}
		})
	}
	if _, err := os.Stat(filepath.Join(mustTaskDir(t, "worker"), "meta.json")); err != nil {
		t.Fatal(err)
	}
}

// A /clear (or Codex /new) moves a run's binding to a new session, not the
// run to another team: a resumed Lead keeps showing and answering the
// original workers, whether its team was recorded at launch or is related
// from its launch record.
func TestResumedTeamSurvivesASessionSwitch(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	old := model.Manifest{Version: 1, ID: "old-lead", Created: time.Now().Add(-time.Hour), WorkspaceID: "workspace", CWD: dir,
		Profile: model.Profile{Engine: "codex", Command: "codex"}, NativeHome: filepath.Join(dir, ".codex"), Leader: true}
	if err := store.Create(old); err != nil {
		t.Fatal(err)
	}
	binding := Binding{SessionID: "native-lead", Transcript: filepath.Join(dir, ".codex", "sessions", "lead.jsonl")}
	if err := store.Write(old.ID, "binding.json", binding); err != nil {
		t.Fatal(err)
	}
	q := TaskMessage{TaskFrame: TaskFrame{Version: 1, Kind: "question", Summary: "need input", Question: &TaskQuestion{Text: "format?", Blocking: true}}, ID: "worker:r0:1", Seq: 1}
	writeTaskFixture(t, TaskMeta{ID: "worker", Run: old.ID, CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskDone, Created: old.Created,
		Coordination: &TaskCoordination{Sequence: 1, Messages: []TaskMessage{q}}}, "read")
	for i, team := range []string{"", old.ID} {
		resumed := old
		resumed.ID, resumed.Created, resumed.Resume, resumed.TeamID = fmt.Sprintf("resumed-%d", i), old.Created.Add(time.Duration(i+1)*time.Minute), true, team
		resumed.RootSessionID, resumed.Transcript = binding.SessionID, binding.Transcript
		if err := store.Create(resumed); err != nil {
			t.Fatal(err)
		}
		cleared := Binding{SessionID: "cleared-" + resumed.ID, Transcript: filepath.Join(dir, ".codex", "sessions", resumed.ID+".jsonl")}
		if err := store.Write(resumed.ID, "binding.json", cleared); err != nil {
			t.Fatal(err)
		}
		var members taskMembers
		snap := model.Snapshot{Agents: []model.Agent{{ID: "lead"}}}
		loadTasks(resumed, &snap, &members)
		if len(snap.Agents) != 2 || snap.Agents[1].ID != TaskMemberID("worker") {
			t.Errorf("%s (team %q) lost its original worker after a session switch: %+v", resumed.ID, team, snap.Agents)
		}
		if _, err := AckTask("worker", q.ID, resumed.ID); err != nil {
			t.Errorf("%s (team %q) cannot acknowledge its original worker after a session switch: %v", resumed.ID, team, err)
		}
	}
	// A native launch has no earlier resume to preserve s0 for it. After
	// /clear, both the launch session and the current binding retain its team.
	for _, layout := range []string{"codex", "claude", "claude-default", "claude-profile-home", "claude-binding-home"} {
		t.Run(layout, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			engine := "claude"
			if layout == "codex" {
				engine = "codex"
			}
			home := filepath.Join(dir, "."+engine)
			transcript := func(session string) string {
				if engine == "claude" {
					return filepath.Join(home, "projects", ClaudeProjectPath(dir), session+".jsonl")
				}
				return filepath.Join(home, "sessions", session+".jsonl")
			}
			original := model.Manifest{Version: 1, ID: "native", Created: time.Now().Add(-time.Hour), WorkspaceID: "workspace", CWD: dir,
				Profile: model.Profile{Engine: engine}, NativeHome: home, RootSessionID: "s0", Transcript: transcript("s0"), Leader: true}
			if strings.HasPrefix(layout, "claude-") {
				original.Transcript = "" // normal Claude launches record the ID before the transcript exists
			}
			if layout == "claude-profile-home" {
				original.NativeHome, original.Profile.NativeHome = "", home
			}
			if layout == "claude-binding-home" {
				original.NativeHome = "" // the recorded s1 layout establishes the same home
			}
			if err := store.Create(original); err != nil {
				t.Fatal(err)
			}
			if err := store.Write(original.ID, "binding.json", Binding{SessionID: "s1", Transcript: transcript("s1")}); err != nil {
				t.Fatal(err)
			}
			writeTaskFixture(t, TaskMeta{ID: "worker", Run: original.ID, CLI: engine, Engine: engine, Status: TaskDone,
				Coordination: &TaskCoordination{Sequence: 1, Messages: []TaskMessage{q}}}, "read")
			t.Setenv("LOOM_RUN_ID", "unrelated")
			t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(dir, "unrelated-claude"))
			t.Setenv("CODEX_HOME", filepath.Join(dir, "unrelated-codex"))
			check := func(m model.Manifest) {
				t.Helper()
				if team, err := ResumeTeamID(m); err != nil || team != original.ID {
					t.Errorf("%s resolved team %q, want %q: %v", m.ID, team, original.ID, err)
				}
				if rows, err := TaskBoard(BoardFilter{Run: m.ID}, false); err != nil || len(rows) != 1 || rows[0].Run != original.ID || rows[0].Family != "worker" {
					t.Errorf("%s lost original run/family: %+v %v", m.ID, rows, err)
				}
				if _, err := AckTask("worker", q.ID, m.ID); err != nil {
					t.Errorf("%s cannot acknowledge original worker: %v", m.ID, err)
				}
			}
			check(original)
			for i, session := range []string{"s1", "s0", "s0"} {
				resumed := original
				resumed.ID, resumed.Created, resumed.Resume = fmt.Sprintf("history-%d", i), original.Created.Add(time.Duration(i+1)*time.Minute), true
				resumed.RootSessionID, resumed.Transcript = session, transcript(session)
				if err := store.Create(resumed); err != nil {
					t.Fatal(err)
				}
				// A subsequent /clear makes the next s0 resume follow an alias
				// of an intermediate run, which must still resolve to the root.
				if err := store.Write(resumed.ID, "binding.json", Binding{SessionID: resumed.ID, Transcript: transcript(resumed.ID)}); err != nil {
					t.Fatal(err)
				}
				check(resumed)
			}
			if task, err := ReadTask("worker"); err != nil || task.Run != original.ID || task.TaskID != "worker" {
				t.Fatalf("original task ownership changed: %+v %v", task, err)
			}
		})
	}
}

func TestPreClearTeamRequiresTrustedLaunch(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, change := range []string{
		"workspace", "home", "engine", "session", "transcript", "fork", "forged-team",
		"unknown-workspace", "unknown-home", "relative-home", "unknown-cwd", "relative-cwd", "unknown-session",
		"codex-missing-transcript", "relative-transcript", "foreign-transcript-home", "transcript-session-mismatch", "unreadable-binding", "foreign-project-layout",
	} {
		t.Run(change, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			home := filepath.Join(dir, ".claude")
			path := filepath.Join(home, "projects", ClaudeProjectPath(dir), "s0.jsonl")
			old := model.Manifest{Version: 1, ID: "native", Created: time.Now().Add(-time.Hour), WorkspaceID: "workspace", CWD: dir,
				Profile: model.Profile{Engine: "claude"}, NativeHome: home, RootSessionID: "s0", Transcript: path}
			resumed := old
			resumed.ID, resumed.Created, resumed.Resume = "history", old.Created.Add(time.Minute), true
			binding := Binding{SessionID: "s1", Transcript: filepath.Join(home, "projects", ClaudeProjectPath(dir), "s1.jsonl")}
			switch change {
			case "workspace":
				resumed.WorkspaceID = "other-workspace"
			case "home":
				resumed.NativeHome = filepath.Join(dir, "other-home")
			case "engine":
				resumed.Profile.Engine = "codex"
			case "session":
				resumed.RootSessionID = "other-session"
			case "transcript":
				resumed.Transcript = filepath.Join(home, "projects", "other", "s0.jsonl")
			case "fork":
				resumed.Resume, resumed.ForkRunID = false, old.ID
			case "forged-team":
				old.Resume, old.TeamID = true, "unrecorded-team"
			case "unknown-workspace":
				old.WorkspaceID = ""
			case "unknown-home":
				old.NativeHome, old.Transcript, binding.Transcript = "", "", ""
			case "relative-home":
				old.NativeHome, old.Transcript = ".claude", ""
			case "unknown-cwd":
				old.CWD, old.Transcript = "", ""
			case "relative-cwd":
				old.CWD, old.Transcript = "relative", ""
			case "unknown-session":
				old.RootSessionID = ""
			case "codex-missing-transcript":
				old.Profile.Engine, resumed.Profile.Engine, old.Transcript = "codex", "codex", ""
			case "relative-transcript":
				old.Transcript = "s0.jsonl"
			case "foreign-transcript-home":
				old.Transcript = filepath.Join(dir, "foreign-home", "projects", "p", "s0.jsonl")
				resumed.Transcript = old.Transcript
			case "transcript-session-mismatch":
				old.Transcript = filepath.Join(home, "projects", ClaudeProjectPath(dir), "another.jsonl")
				resumed.Transcript = old.Transcript
			case "foreign-project-layout":
				old.Transcript = ""
				resumed.Transcript = filepath.Join(home, "projects", "another-workspace", "s0.jsonl")
				writeLines(t, resumed.Transcript, object{"sessionId": "s0"})
			}
			if err := store.Create(old); err != nil {
				t.Fatal(err)
			}
			if err := store.Write(old.ID, "binding.json", binding); err != nil {
				t.Fatal(err)
			}
			if change == "unreadable-binding" {
				d, err := store.Dir(old.ID)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(d, "binding.json"), []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("CLAUDE_CONFIG_DIR", home)
			t.Setenv("LOOM_RUN_ID", old.ID)
			if team, err := ResumeTeamID(resumed); err != nil || team != resumed.ID {
				t.Fatalf("untrusted launch joined team %q, want independent %q: %v", team, resumed.ID, err)
			}
		})
	}
}

func TestTaskLauncherRecordsVerifiedHierarchy(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "record"), jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	runner := testRunner(t, dir)
	m := model.Manifest{Version: 1, ID: "real-lead", CWD: dir, Created: time.Now()}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(m.ID, "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid())}); err != nil {
		t.Fatal(err)
	}
	top := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "claude", Autonomy: AutonomyReadonly, Run: m.ID, Team: "inherited-team", Workdir: dir, Prompt: "read"}, runner))
	if top.ParentTaskID == nil || *top.ParentTaskID != "" || top.Level == nil || *top.Level != 1 {
		t.Fatalf("verified Lead delegation not recorded: %+v", top)
	}
	// The fixture process is now the task's CLI. Claims and prompt prose
	// cannot replace this kernel-authenticated parent.
	top.Status, top.PID, top.ProcessStart = TaskRunning, os.Getpid(), ProcessStart(os.Getpid())
	top.RunnerPID, top.RunnerStart = os.Getpid(), top.ProcessStart
	if err := writeTask(top); err != nil {
		t.Fatal(err)
	}
	writeTaskFixture(t, TaskMeta{ID: "claimed-parent", Status: TaskDone, Autonomy: AutonomyReadonly}, "L9")
	t.Setenv("LOOM_TASK_ID", "claimed-parent")
	t.Setenv("LOOM_RUN_ID", "claimed-run")
	child := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "claude", Autonomy: AutonomyReadonly, Workdir: dir, Prompt: "L9 parentTaskId=claimed-parent"}, runner))
	if child.ParentTaskID == nil || *child.ParentTaskID != top.ID || child.Level == nil || *child.Level != 2 || child.Run != top.Run {
		t.Fatalf("launcher did not record its real parent: %+v", child)
	}
	top.Status, top.PID, top.RunnerPID = TaskDone, 0, 0
	if err := writeTask(top); err != nil {
		t.Fatal(err)
	}
	continued := tasker{t}.await(SendTask(child.ID, "continue", runner))
	again := tasker{t}.await(AgainTask(continued.ID, TaskSpec{Run: top.Run, Team: top.Team}, runner))
	inherited := tasker{t}.await(AgainTask(again.ID, TaskSpec{}, runner))
	for _, next := range []TaskMeta{continued, again, inherited} {
		if next.ParentTaskID == nil || *next.ParentTaskID != top.ID || next.Level == nil || *next.Level != 2 || next.Run != top.Run || next.Team != top.Team {
			t.Fatalf("continuation changed delegation: %+v", next)
		}
		var member taskMember
		if err := member.refresh(next.ID, "lead-member"); err != nil {
			t.Fatal(err)
		}
		if member.agent.ParentID != TaskMemberID(top.ID) || member.agent.ParentUnrecorded {
			t.Fatalf("member lost verified parent: %+v", member.agent)
		}
	}
}

func TestTaskLauncherDoesNotInferUnrecordedParent(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	parent := TaskMeta{ID: "claimed", PID: os.Getpid(), ProcessStart: "stale", Status: TaskRunning}
	t.Setenv("LOOM_TASK_ID", parent.ID)
	next := TaskMeta{}
	if err := recordTaskParent(&next, []TaskMeta{parent}, ""); err != nil || next.ParentTaskID != nil || next.Level != nil {
		t.Fatalf("environment/stale PID invented a parent: %+v %v", next, err)
	}
	// Two live records claiming the launcher prove neither; the launch goes
	// on with its parent unrecorded.
	twin := TaskMeta{ID: "twin-a", PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()), Status: TaskRunning}
	other := twin
	other.ID = "twin-b"
	if err := recordTaskParent(&next, []TaskMeta{twin, other}, ""); err != nil || next.ParentTaskID != nil || next.Level != nil {
		t.Fatalf("ambiguous launcher identity: %+v %v", next, err)
	}
	// A Lead record that cannot be read (here an invalid run id) proves no
	// parent and does not refuse the launch.
	unread := TaskMeta{Run: "not/a run"}
	if err := recordTaskParent(&unread, nil, ""); err != nil || unread.ParentTaskID != nil || unread.Level != nil || unread.Run != "not/a run" {
		t.Fatalf("unreadable Lead record: %+v %v", unread, err)
	}
	// Adopted processes retain a proven task identity through their cgroup,
	// even when the parent has ended and its own ancestry is historical.
	parent.Status = TaskDone
	standInCgroups(t, map[int]string{os.Getpid(): cgroupV2(taskScopeUnit(parent.ID, "r0"))})
	if err := recordTaskParent(&next, []TaskMeta{parent}, ""); err != nil || next.ParentTaskID == nil || *next.ParentTaskID != parent.ID || next.Level != nil {
		t.Fatalf("cgroup parent or unknown ancestry lost: %+v %v", next, err)
	}
}

// Leads that refresh together share one reading of every run's team: with H
// recorded runs and R loads, the bindings are read H+R times per refresh
// period, not R×(H+R). Authorization keeps reading the current records.
func TestSharedTeamsReadOncePerRefreshPeriod(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	const history, leads = 200, 10
	base := time.Now().Add(-time.Hour)
	create := func(m model.Manifest, session string) model.Manifest {
		t.Helper()
		m.Version, m.WorkspaceID, m.CWD, m.Leader = 1, "workspace", dir, true
		m.Profile = model.Profile{Engine: "codex", Command: "codex"}
		m.NativeHome = filepath.Join(dir, ".codex")
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		b := Binding{SessionID: session, Transcript: filepath.Join(dir, ".codex", "sessions", session+".jsonl")}
		if err := store.Write(m.ID, "binding.json", b); err != nil {
			t.Fatal(err)
		}
		return m
	}
	for i := range history {
		create(model.Manifest{ID: fmt.Sprintf("history-%03d", i), Created: base.Add(time.Duration(i) * time.Second)}, fmt.Sprintf("history-%d", i))
	}
	var live []model.Manifest
	q := TaskMessage{TaskFrame: TaskFrame{Version: 1, Kind: "question", Summary: "need input", Question: &TaskQuestion{Text: "format?", Blocking: true}}, ID: "worker-0:r0:1", Seq: 1}
	for i := range leads {
		session := fmt.Sprintf("lead-%d", i)
		origin := create(model.Manifest{ID: fmt.Sprintf("origin-%d", i), Created: base.Add(10 * time.Minute)}, session)
		resumed := model.Manifest{ID: fmt.Sprintf("resumed-%d", i), Created: base.Add(20 * time.Minute), Resume: true,
			RootSessionID: session, Transcript: filepath.Join(dir, ".codex", "sessions", session+".jsonl")}
		if i%2 == 0 {
			resumed.TeamID = origin.ID // a trusted launcher's record; odd ones are historical
		}
		live = append(live, origin, create(resumed, session))
		meta := TaskMeta{ID: fmt.Sprintf("worker-%d", i), Run: origin.ID, CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskDone, Created: base}
		if i == 0 {
			meta.Coordination = &TaskCoordination{Sequence: 1, Messages: []TaskMessage{q}}
		}
		writeTaskFixture(t, meta, "read")
	}
	period := time.Second
	shared := NewSharedTeams(func() time.Duration { return period })
	clock := time.Now()
	shared.now = func() time.Time { return clock }
	shared.build = func(m model.Manifest) (*Teams, error) {
		teams, err := readTeams(m)
		// A controlled slow build, with no wall-clock sleep. Its two
		// seconds must not consume the newly published cache's TTL.
		clock = clock.Add(2 * period)
		return teams, err
	}
	loaders := map[string]*Loader{}
	load := func(m model.Manifest) []string {
		t.Helper()
		if loaders[m.ID] == nil {
			loaders[m.ID] = shared.Loader()
		}
		snap := model.Snapshot{Agents: []model.Agent{{ID: "lead"}}}
		loadTasks(m, &snap, &loaders[m.ID].state.tasks)
		var members []string
		for _, a := range snap.Agents[1:] {
			members = append(members, a.ID)
		}
		return members
	}
	pass := func() {
		t.Helper()
		for i, m := range live {
			want := TaskMemberID(fmt.Sprintf("worker-%d", i/2))
			if got := load(m); len(got) != 1 || got[0] != want {
				t.Fatalf("%s team members = %v, want [%s]", m.ID, got, want)
			}
		}
	}
	records := int64(history + len(live))
	teamBindingReads.Store(0)
	pass()
	pass()
	if got := teamBindingReads.Load(); got != records {
		t.Fatalf("two refreshes of %d Leads read %d bindings; one shared reading is %d", len(live), got, records)
	}
	// A run the reading predates (a new resume) is related at once.
	again := create(model.Manifest{ID: "resumed-again", Created: base.Add(30 * time.Minute), Resume: true, TeamID: "origin-0",
		RootSessionID: "lead-0", Transcript: filepath.Join(dir, ".codex", "sessions", "lead-0.jsonl")}, "lead-0")
	if got := load(again); len(got) != 1 || got[0] != TaskMemberID("worker-0") {
		t.Fatalf("new resume lost its team: %v", got)
	}
	live = append(live, again)
	if got := teamBindingReads.Load(); got != 2*records+1 {
		t.Fatalf("new run: %d binding reads, want one more reading (%d)", got, 2*records+1)
	}
	// Authorization reads the current records itself, never the shared
	// reading: evidence that stops granting access is refused at once, while
	// the display shows the old team until its period ends.
	before := teamBindingReads.Load()
	if _, err := AckTask("worker-0", q.ID, "resumed-0"); err != nil {
		t.Fatal(err)
	}
	if got := teamBindingReads.Load() - before; got != records+1 {
		t.Fatalf("authorization read %d bindings, want the current %d", got, records+1)
	}
	runDir, err := store.Dir("resumed-0")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "binding.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := load(live[1]); len(got) != 1 {
		t.Fatalf("display re-read inside its period: %v", got)
	}
	if _, err := AckTask("worker-0", q.ID, "resumed-0"); err == nil || !strings.Contains(err.Error(), "belongs to run") {
		t.Fatalf("authorization used the shared reading of an unreadable binding: %v", err)
	}
	shared.read = shared.read.Add(-period)
	teamBindingReads.Store(0)
	if got := load(live[1]); len(got) != 0 {
		t.Fatalf("unreadable binding still related after the period: %v", got)
	}
	for _, m := range live[2:] {
		load(m)
	}
	if got := teamBindingReads.Load(); got != records+1 {
		t.Fatalf("next period read %d bindings, want one reading (%d)", got, records+1)
	}
}
