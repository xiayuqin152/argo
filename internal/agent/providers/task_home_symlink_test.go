package providers

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/apierr"
)

// symlinkedHome makes <dir>/home a symlink to <dir>/srv/data/home (the shape of a
// /home/u → /srv/data/home/u machine) with a Claude home inside, points $HOME at
// the link, and returns both spellings of that Claude home.
func symlinkedHome(t *testing.T, dir string) (alias, canonical string) {
	t.Helper()
	real := filepath.Join(dir, "srv", "data", "home")
	if err := os.MkdirAll(filepath.Join(real, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "home")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", link)
	alias = filepath.Join(link, ".claude")
	canonical, err := filepath.EvalSymlinks(alias)
	if err != nil {
		t.Fatal(err)
	}
	if alias == canonical {
		t.Fatalf("fixture needs two spellings of one home, got %s", alias)
	}
	return alias, canonical
}

func runningTask(t *testing.T, id, home string) {
	t.Helper()
	writeTaskFixture(t, TaskMeta{ID: id, Engine: "claude", CLI: "claude", Autonomy: AutonomyFull,
		NativeHome: home, SessionID: "sid-1", Workdir: t.TempDir(), WriteRoot: t.TempDir(),
		Status: TaskRunning, PID: os.Getpid(), RunnerPID: os.Getpid(), Created: time.Now()}, "write")
}

// A task records its home canonically (taskHome resolves symlinks) while a
// restart or CLI switch asks about NativeHome(m), the $HOME spelling. The busy
// check has to see one home in both spellings, or two CLIs write one transcript.
func TestCheckTaskSessionBusyComparesHomesNotSpellings(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	alias, canonical := symlinkedHome(t, dir)
	other := filepath.Join(dir, "other-home")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		recorded string // the running task's native_home
		asked    string // the home the caller passes
		busy     bool
	}{
		{"same spelling", canonical, canonical, true},
		{"caller spells the symlink", canonical, alias, true},
		{"task recorded the symlink spelling", alias, canonical, true},
		{"another home is another conversation", canonical, other, false},
		{"unknown caller home may be any home", canonical, "", true},
		{"unknown task home may be any home", "", alias, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.RemoveAll(mustTaskDir(t, "owner")); err != nil {
				t.Fatal(err)
			}
			meta := TaskMeta{ID: "owner", Engine: "claude", CLI: "claude", Autonomy: AutonomyFull, NativeHome: tc.recorded,
				SessionID: "sid-1", Workdir: dir, WriteRoot: dir, Status: TaskRunning, PID: os.Getpid(), RunnerPID: os.Getpid(), Created: time.Now()}
			writeTaskFixture(t, meta, "write")
			if tc.recorded == "" {
				// writeTaskFixture fills an empty home for claude; the unknown-home
				// case is a wrapper whose home was never resolved.
				meta, _ = ReadTask("owner")
				meta.NativeHome = ""
				if err := writeTask(meta); err != nil {
					t.Fatal(err)
				}
			}
			err := WithTaskLaunchLock(func() error { return CheckTaskSessionBusy("claude", tc.asked, "sid-1") })
			if busy := errors.Is(err, ErrTaskSessionBusy); busy != tc.busy || (!tc.busy && err != nil) {
				t.Fatalf("CheckTaskSessionBusy(home %q) with a task on %q: err=%v, want busy=%v", tc.asked, tc.recorded, err, tc.busy)
			}
			// The same answer through SessionBusy, which restore.reopenAgent calls.
			err = WithTaskLaunchLock(func() error { return SessionBusy("claude", tc.asked, "sid-1") })
			if busy := errors.Is(err, ErrTaskSessionBusy); busy != tc.busy || (!tc.busy && err != nil) {
				t.Fatalf("SessionBusy(home %q) with a task on %q: err=%v, want busy=%v", tc.asked, tc.recorded, err, tc.busy)
			}
		})
	}
}

// Two background tasks on one session conflict however each spelled the home.
func TestCheckTaskOwnershipComparesHomesNotSpellings(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	alias, canonical := symlinkedHome(t, dir)
	other := TaskMeta{ID: "first", Engine: "claude", SessionID: "sid-1", NativeHome: canonical, Autonomy: AutonomyReadonly, Status: TaskRunning}
	next := TaskMeta{ID: "second", Engine: "claude", SessionID: "sid-1", NativeHome: alias, Autonomy: AutonomyReadonly, Status: TaskStarting}
	if err := checkTaskOwnership([]TaskMeta{other}, next); !errors.Is(err, ErrTaskSessionBusy) {
		t.Fatalf("the same session through the symlinked home was not refused: %v", err)
	}
	next.NativeHome = filepath.Join(dir, "other-home")
	if err := checkTaskOwnership([]TaskMeta{other}, next); errors.Is(err, ErrTaskSessionBusy) {
		t.Fatalf("a different home was refused as the same session: %v", err)
	}
}

// The reproduction from the field: HOME is a symlink, the task is recorded
// under the resolved home, and reopening the Agent asks for $HOME/.claude.
func TestReopenSeesRunningTaskUnderSymlinkedHome(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	alias, canonical := symlinkedHome(t, dir)
	runningTask(t, "owner", canonical)
	m := model.Manifest{ID: "agent", CWD: dir, Profile: model.Profile{Name: "Claude Code", Engine: "claude", Command: "claude"}}
	if got := NativeHome(m); got != alias {
		t.Fatalf("NativeHome(m) = %s, want the $HOME spelling %s", got, alias)
	}
	err := WithTaskLaunchLock(func() error { return SessionBusy("claude", NativeHome(m), "sid-1") })
	if !errors.Is(err, ErrTaskSessionBusy) {
		t.Fatalf("a running task on the same session was not seen through the symlinked $HOME: %v", err)
	}
}

// A continuation or resume records the profile's home canonically; the same
// home reached by another spelling is not "changed".
func TestStartTaskKeepsHomeCheckAcrossSpellings(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	alias, canonical := symlinkedHome(t, dir)
	taskTestScript(t, filepath.Join(dir, "claude"), "exit 9")
	config := `{"profiles":[{"name":"Claude Code","command":"claude","engine":"claude","native_home":"` + canonical + `"}]}`
	if err := os.WriteFile(filepath.Join(dir, "config", "loom", "config.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	notStarted := filepath.Join(dir, "not-started")
	home := func(err error) bool {
		return err != nil && strings.Contains(err.Error(), "native_home ")
	}
	_, err := StartTaskSpec(TaskSpec{CLI: "Claude Code", Workdir: dir, Prompt: "continue", Autonomy: AutonomyReadonly, Resume: true, SessionID: "native", NativeHome: alias}, notStarted)
	if home(err) {
		t.Fatalf("the same home in its symlink spelling was refused as changed: %v", err)
	}
	_, err = StartTaskSpec(TaskSpec{CLI: "Claude Code", Workdir: dir, Prompt: "continue", Autonomy: AutonomyReadonly, Resume: true, SessionID: "native", NativeHome: filepath.Join(dir, "other-home")}, notStarted)
	if !home(err) {
		t.Fatalf("another home was accepted for a resume: %v", err)
	}
}

func TestContinuationIdentityIgnoresHomeSpelling(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	alias, canonical := symlinkedHome(t, dir)
	taskTestScript(t, filepath.Join(dir, "claude"), "exit 9")
	config := `{"profiles":[{"name":"Claude Code","command":"claude","engine":"claude","native_home":"` + canonical + `"}]}`
	if err := os.WriteFile(filepath.Join(dir, "config", "loom", "config.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	done := time.Now().Add(-time.Minute)
	for _, tc := range []struct {
		name     string
		recorded string // the home the previous execution recorded
		changed  bool
	}{
		{"recorded in the symlink spelling", alias, false},
		{"recorded under another home", filepath.Join(dir, "other-home"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := "orig-" + strings.ReplaceAll(tc.name, " ", "-")
			writeTaskFixture(t, TaskMeta{ID: id, Engine: "claude", CLI: "claude", Profile: "Claude Code", Autonomy: AutonomyReadonly,
				NativeHome: tc.recorded, SessionID: "native", Workdir: dir, Status: TaskDone, Created: done.Add(-time.Minute), Finished: &done}, "first")
			_, err := StartTaskSpec(TaskSpec{CLI: "Claude Code", Workdir: dir, Prompt: "continue", Autonomy: AutonomyReadonly, Prev: id, Resume: true, SessionID: "native", NativeHome: canonical}, filepath.Join(dir, "not-started"))
			if got := err != nil && strings.Contains(err.Error(), "continuation identity"); got != tc.changed {
				t.Fatalf("home recorded as %s: continuation identity refusal = %v, want %v (err=%v)", tc.recorded, got, tc.changed, err)
			}
		})
	}
}

// The real send path carries the recorded home source into the refusal. The
// structured response distinguishes a missing recording from a changed current
// home without inspecting transcripts or exposing the native environment.
func TestSendTaskHomeDiagnostic(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name         string
		recorded     string
		same         bool
		code, reason string
		summary      string
	}{
		{name: "changed", recorded: "directory", code: "native_home_changed", reason: "native_home changed", summary: "当前有效 home 与任务记录不同"},
		{name: "missing", recorded: "missing", code: "native_home_unavailable", reason: "native_home unavailable", summary: "任务记录的会话目录不可用"},
		{name: "not a directory", recorded: "file", code: "native_home_unavailable", reason: "recorded path is not a directory", summary: "任务记录的会话目录不可用"},
		{name: "same path disappeared", recorded: "missing", same: true, code: "native_home_unavailable", reason: "native_home unavailable", summary: "任务记录的会话目录不可用"},
		{name: "same path is a file", recorded: "file", same: true, code: "native_home_unavailable", reason: "recorded path is not a directory", summary: "任务记录的会话目录不可用"},
		{name: "same broken link", recorded: "link", same: true, code: "native_home_unavailable", reason: "native_home unavailable", summary: "任务记录的会话目录不可用"},
		{name: "link loop", recorded: "loop", same: true, code: "native_home_unavailable", reason: "native_home unavailable", summary: "任务记录的会话目录不可用"},
		{name: "parent became file", recorded: "parent", same: true, code: "native_home_unavailable", reason: "native_home unavailable", summary: "任务记录的会话目录不可用"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			recorded := filepath.Join(dir, ".codex-cpa")
			current := filepath.Join(dir, ".codex")
			switch tc.recorded {
			case "directory":
				if err := os.MkdirAll(recorded, 0o700); err != nil {
					t.Fatal(err)
				}
			case "file", "parent":
				if err := os.WriteFile(recorded, []byte("not a home"), 0o600); err != nil {
					t.Fatal(err)
				}
				if tc.recorded == "parent" {
					recorded = filepath.Join(recorded, "nested")
				}
			case "link", "loop":
				target := filepath.Join(dir, "gone")
				if tc.recorded == "loop" {
					target = recorded
				}
				if err := os.Symlink(target, recorded); err != nil {
					t.Fatal(err)
				}
			}
			currentSource := "native-default"
			if tc.same {
				current, currentSource = recorded, "environment.CODEX_HOME"
				t.Setenv("CODEX_HOME", recorded)
			} else if err := os.MkdirAll(current, 0o700); err != nil {
				t.Fatal(err)
			}
			taskTestScript(t, filepath.Join(dir, "codex-cpa"), "exit 9")
			config := `{"profiles":[{"name":"codex-cpa","command":"codex-cpa","engine":"codex"}]}`
			if err := os.WriteFile(filepath.Join(dir, "config", "loom", "config.json"), []byte(config), 0o600); err != nil {
				t.Fatal(err)
			}
			finished := time.Now().Add(-time.Minute)
			writeTaskFixture(t, TaskMeta{ID: "recorded", Profile: "codex-cpa", CLI: "codex-cpa", Engine: "codex", Autonomy: AutonomyReadonly,
				NativeHome: recorded, HomeSource: "environment.CODEX_HOME", SessionID: "native", Workdir: dir,
				Status: TaskDone, Created: finished.Add(-time.Minute), Finished: &finished}, "first")

			next, err := SendTask("recorded", "continue", filepath.Join(dir, "not-started"))
			if err == nil {
				if next.ID != "" {
					_ = StopTask(next.ID)
				}
				t.Fatal("home mismatch accepted a continuation")
			}
			body := apierr.BodyOf(err)
			if body.Code != tc.code || !strings.Contains(body.Error, tc.summary) {
				t.Fatalf("structured error = %+v, want code %q and summary %q", body, tc.code, tc.summary)
			}
			for _, want := range []string{tc.reason, recorded, current, "environment.CODEX_HOME", currentSource} {
				if !strings.Contains(body.Detail, want) {
					t.Errorf("detail %q does not contain %q", body.Detail, want)
				}
			}
			if tc.recorded == "directory" && !strings.Contains(body.Detail, "recorded directory exists") {
				t.Errorf("changed-home detail does not state the verified recording: %q", body.Detail)
			}
			tasks, listErr := ListTasks()
			if listErr != nil || len(tasks) != 1 || tasks[0].ID != "recorded" {
				t.Fatalf("refusal created a task: %+v, %v", tasks, listErr)
			}
		})
	}
}

// The kernel walks through the link before processing "..". Cleaning first
// selects a different, also valid, account in the parent of the link.
func TestTaskHomeThroughParentOfLink(t *testing.T) {
	dir := t.TempDir()
	real, link := filepath.Join(dir, "real"), filepath.Join(dir, "alias")
	home := filepath.Join(real, ".codex")
	for _, d := range []string{home, filepath.Join(real, "child"), filepath.Join(dir, ".codex")} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(real, "child"), link); err != nil {
		t.Fatal(err)
	}
	p := model.Profile{Command: "wrapper", Engine: "codex"}
	raw := link + "/../.codex"
	m := model.Manifest{Profile: model.Profile{Engine: "codex", Command: "codex"}, NativeHome: raw}
	env := AgentHomeEnvironment([]string{"CODEX_HOME=" + filepath.Join(dir, ".codex")}, m)
	if current, _ := EffectiveHome(m.Profile, env); current != home {
		t.Errorf("agent used %q instead of the recorded %q", current, home)
	}
	for _, current := range []string{home, filepath.Join(dir, ".codex")} {
		want := current == home
		if got := continuationIdentity(TaskMeta{NativeHome: raw}, TaskMeta{NativeHome: current}); got != want {
			t.Errorf("continuation home %s matched %s: %v", raw, current, got)
		}
		if got := mayShareHome(raw, current); got != want {
			t.Errorf("task occupancy for %s matched %s: %v", raw, current, got)
		}
		if got := CheckNativeHome(raw, p, []string{"CODEX_HOME=" + current}) == nil; got != want {
			t.Errorf("native resume for %s matched %s: %v", raw, current, got)
		}
	}
	for _, env := range [][]string{
		{"CODEX_HOME=" + link + "/../.codex"},
		{"CODEX_HOME=", "HOME=" + link + "/.."},
	} {
		got, _, err := taskLaunchHome(p, true, home, "native-default", env)
		if err != nil || got != home {
			t.Errorf("resolved %q to %q, want %q: %v", env, got, home, err)
		}
	}
	// A missing component cannot be traversed on a resume, even if a
	// lexical clean would map the path back to the recorded directory.
	broken := []string{"CODEX_HOME=" + real + "/gone/../.codex"}
	if _, _, err := taskLaunchHome(p, true, home, "native-default", broken); err == nil {
		t.Error("accepted a path through a missing directory")
	}
	// A fresh declaration can initialise a new leaf in the real parent.
	p.NativeHome = link + "/../fresh"
	if got, _, err := taskHome(p); err != nil || got != filepath.Join(real, "fresh") {
		t.Errorf("wrong target for a fresh home: %q, %v", got, err)
	}
}
