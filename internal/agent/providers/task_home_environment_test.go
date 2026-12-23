package providers

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/paths"
)

func taskEnvValue(env []string, key string) (string, bool) {
	for _, entry := range env {
		if name, value, ok := strings.Cut(entry, "="); ok && name == key {
			return value, true
		}
	}
	return "", false
}

func TestAgentHomeEnvironment(t *testing.T) {
	for _, engine := range []string{"codex", "claude"} {
		t.Run(engine, func(t *testing.T) {
			key, other := "CODEX_HOME", "CLAUDE_CONFIG_DIR"
			if engine == "claude" {
				key, other = other, key
			}
			login := []string{"HOME=/user", key + "=/login", other + "=/other", key + "=/terminal", "PATH=/tools"}
			original := slices.Clone(login)
			want := []string{"HOME=/user", other + "=/other", "PATH=/tools", key + "=/selected"}
			for _, tc := range []struct{ command, declared string }{
				{engine, ""},
				{"/bin/" + engine, ""},
				{"wrapper", "/declared"},
			} {
				p := model.Profile{Engine: engine, Command: tc.command, NativeHome: tc.declared}
				if got := AgentHomeEnvironment(login, model.Manifest{Profile: p, NativeHome: "/selected"}); !slices.Equal(got, want) {
					t.Errorf("%s: got %q, want %q", p.Command, got, want)
				}
			}
			p := model.Profile{Engine: engine, Command: "wrapper", Path: "/bin/" + engine}
			for _, env := range [][]string{nil, login} {
				if got := AgentHomeEnvironment(env, model.Manifest{Profile: p, NativeHome: "/selected"}); !slices.Equal(got, env) {
					t.Errorf("undeclared wrapper: got %q, want %q", got, env)
				}
			}
			record := "sessions/rollout-id.jsonl"
			if engine == "claude" {
				record = "projects/-project/id.jsonl"
			}
			m := model.Manifest{Profile: p, NativeHome: "/selected", Resume: true, Transcript: record}
			if got := AgentHomeEnvironment(login, m); !slices.Equal(got, login) {
				t.Errorf("relative record changed wrapper defaults: %q", got)
			}
			m.Transcript = filepath.Join(m.NativeHome, record)
			if got := AgentHomeEnvironment(login, m); !slices.Equal(got, want) {
				t.Errorf("wrapper resume: got %q, want %q", got, want)
			}
			if engine == "codex" {
				fork := model.Manifest{Profile: p, NativeHome: "/selected", ForkSourceID: "parent"}
				if got := AgentHomeEnvironment(login, fork); !slices.Equal(got, want) {
					t.Errorf("native fork: got %q, want %q", got, want)
				}
			}
			if !slices.Equal(login, original) {
				t.Fatalf("shared login environment changed: %q", login)
			}
		})
	}
}

// An undeclared wrapper keeps control of its own default. The task still
// records EffectiveHome for session identity checks, but does not inject that
// value into the wrapper's environment.
func TestTaskUndeclaredWrapperKeepsOwnHomeDefault(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	profile := model.Profile{Name: "Home CC", Engine: "claude", Command: "fake-home-cc"}
	config := `{"profiles":[{"name":"Home CC","engine":"claude","command":"fake-home-cc"}]}`
	if err := os.WriteFile(filepath.Join(dir, "config", "loom", "config.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, found := taskEnvValue(TaskProfileEnvironment(nil, profile), "CLAUDE_CONFIG_DIR"); found {
		t.Fatal("the precheck injected an undeclared wrapper home")
	}
	rec := filepath.Join(dir, "rec")
	fakeCLI(t, filepath.Join(dir, "claude"), rec, jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	envFile := filepath.Join(dir, "wrapper-env.txt")
	taskTestScript(t, filepath.Join(dir, "fake-home-cc"),
		`export CLAUDE_CONFIG_DIR="${CLAUDE_CONFIG_DIR:-$HOME/.homecc}"
printf '%s' "$CLAUDE_CONFIG_DIR" > `+envFile+`
exec claude "$@"`)
	done := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: profile.Name, Autonomy: AutonomyFull, Workdir: dir, Prompt: "research"}, testRunner(t, dir)))
	b, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.TrimSpace(string(b)), filepath.Join(dir, ".homecc"); got != want {
		t.Fatalf("wrapper home = %q, want its own default %q", got, want)
	}
	if want := paths.Canonical(filepath.Join(dir, ".claude")); done.NativeHome != want || done.HomeSource != "native-default" {
		t.Fatalf("identity home = %q/%q, want EffectiveHome %q/native-default", done.NativeHome, done.HomeSource, want)
	}
}

func TestQueuedFamilySendKeepsOriginalNativeHome(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("wrapper", func(t *testing.T) { testQueuedFamilyHome(t, "") })
	for _, shell := range []string{"bash", "dash"} {
		t.Run(shell, func(t *testing.T) { testQueuedFamilyHome(t, shell) })
	}
}

func occupyTaskSlot(t *testing.T) func() {
	t.Helper()
	writeTaskFixture(t, TaskMeta{ID: "occupied-slot", Status: TaskRunning, PID: os.Getpid(), Autonomy: AutonomyReadonly, Created: time.Now()}, "")
	return func() {
		t.Helper()
		if _, err := updateTask("occupied-slot", func(slot *TaskMeta) bool {
			now := time.Now()
			slot.Status, slot.Finished = TaskDone, &now
			return true
		}); err != nil {
			t.Fatal(err)
		}
		if err := DrainQueue(); err != nil {
			t.Fatal(err)
		}
	}
}

// A queued native resume already chose its source on the submitting host.
// --again starts a new session using the current host's default instead.
func TestQueuedNativeHomeAfterMachineChange(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			dir, next := taskTestEnvironment(t), t.TempDir()
			writeTaskConfig(t, `{"tasks":{"limit":1}}`)
			firstHome, nextHome := filepath.Join(dir, "."+engine), filepath.Join(next, "."+engine)
			if err := os.Mkdir(nextHome, 0700); err != nil {
				t.Fatal(err)
			}
			key, events := "CLAUDE_CONFIG_DIR", jsonLines(t, claudeStream(reportBlock, false)...)
			if engine == "codex" {
				key = "CODEX_HOME"
				events = jsonLines(t, object{"type": "thread.started", "thread_id": "__SID__"}, object{"type": "turn.completed"})
			}
			visits := filepath.Join(dir, "visits")
			fakeCLI(t, filepath.Join(dir, engine), filepath.Join(dir, "rec"), events, reportBlock,
				`printf '%s\n' "$`+key+`" >> `+shellQuote(visits), 0)
			writeTaskFixture(t, TaskMeta{ID: "prev", Engine: engine, CLI: engine, SessionID: "old-thread", Workdir: dir,
				Status: TaskDone, Autonomy: AutonomyReadonly, Created: time.Now().Add(-time.Minute)}, "original")
			release := occupyTaskSlot(t)
			runner := testRunner(t, dir)
			queued, err := SendTask("prev", "continue", runner)
			if err != nil || queued.Status != TaskQueued || queued.NativeHome != firstHome {
				t.Fatalf("queue native resume: %+v, %v", queued, err)
			}
			t.Setenv("HOME", next)
			release()
			done, err := waitTask(queued.ID, 8*time.Second)
			if err != nil || done.Status != TaskDone || done.NativeHome != firstHome || done.SessionID != "old-thread" {
				t.Fatalf("resumed on wrong host: %+v, %v", done, err)
			}
			again := tasker{t}.await(AgainTask(done.ID, TaskSpec{}, runner))
			if again.Status != TaskDone || again.Resume || again.NativeHome != nextHome || again.SessionID == done.SessionID {
				t.Fatalf("new session reused its predecessor's home: %+v", again)
			}
			if b, err := os.ReadFile(visits); err != nil || string(b) != firstHome+"\n"+nextHome+"\n" {
				t.Errorf("native directories = %q, %v", b, err)
			}
		})
	}
}

// Read only the fixture's startup file, including when testing login Bash.
func taskAliasTestShell(t *testing.T, dir, shell string) string {
	t.Helper()
	if shell == "bash" {
		return fixtureAliasBash(t, "")
	}
	if _, err := os.Stat("/bin/dash"); err != nil {
		t.Skipf("dash unavailable: %v", err)
	}
	t.Setenv("SHELL", taskTestScript(t, filepath.Join(dir, "dash"), `ENV="$HOME/task.rc" exec /bin/dash -ic "$2"`))
	return filepath.Join(dir, "task.rc")
}

func testQueuedFamilyHome(t *testing.T, shell string) {
	dir := taskTestEnvironment(t)
	homeA, homeB := filepath.Join(dir, "home-a"), filepath.Join(dir, "home-b")
	config := `{"tasks":{"limit":1},"profiles":[{"name":"Wrapped Codex","engine":"codex","command":"wrapped-codex"}]}`
	autonomy := AutonomyReadonly
	switchHome := func(home string) { t.Setenv("CODEX_HOME", home) }
	if shell != "" {
		// Leave the submitter and runner on A. Only the rc changes in queue.
		t.Setenv("CODEX_HOME", homeA)
		rc := taskAliasTestShell(t, dir, shell)
		config = `{"tasks":{"limit":1},"profiles":[{"name":"Wrapped Codex","engine":"codex","command":"persona","alias":true}]}`
		autonomy = AutonomyFull
		switchHome = func(home string) {
			writeAliasFixture(t, rc, "export CODEX_HOME="+shellQuote(home)+"\nalias persona=':; command wrapped-codex'\n", 0600)
		}
	}
	writeAliasFixture(t, filepath.Join(dir, "config", "loom", "config.json"), config, 0600)
	for _, home := range []string{homeA, homeB} {
		sessions := filepath.Join(home, "sessions")
		if err := os.MkdirAll(sessions, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sessions, "same-thread"), []byte(filepath.Base(home)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	switchHome(homeA)
	selected := filepath.Join(dir, "selected-session")
	newHome := filepath.Join(dir, "new-task-home")
	t.Setenv("TASK_TEST_SELECTED_SESSION", selected)
	t.Setenv("TASK_TEST_NEW_HOME", newHome)
	fakeCLI(t, filepath.Join(dir, "codex"), filepath.Join(dir, "rec"), jsonLines(t,
		object{"type": "thread.started", "thread_id": "same-thread"},
		object{"type": "turn.completed"}), reportBlock, "", 0)
	taskTestScript(t, filepath.Join(dir, "wrapped-codex"), `if [ "$1" = exec ] && [ "$2" = resume ]; then
  for arg in "$@"; do sid="$last"; last="$arg"; done
  cat "$CODEX_HOME/sessions/$sid" > "$TASK_TEST_SELECTED_SESSION" || exit 1
else
  printf '%s' "$CODEX_HOME" > "$TASK_TEST_NEW_HOME"
fi
exec codex "$@"`)
	runner := testRunner(t, dir)
	orig := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "Wrapped Codex", Autonomy: autonomy, Workdir: dir, Prompt: "original"}, runner))
	if orig.Status != TaskDone || orig.NativeHome != homeA || orig.HomeSource != "environment.CODEX_HOME" || orig.SessionID != "same-thread" {
		t.Fatalf("original task did not record the expected home and session: %+v", orig)
	}
	if got, err := os.ReadFile(newHome); err != nil || string(got) != homeA {
		t.Fatalf("original task used home %q, want %q: %v", got, homeA, err)
	}
	release := occupyTaskSlot(t)
	latest, err := ResolveTaskRef(TaskRef{Family: FamilyID(orig)})
	if err != nil {
		t.Fatal(err)
	}
	queued, err := SendTaskWithRoundName(latest.ID, "continue", "", runner, false)
	if err != nil || queued.Status != TaskQueued || queued.QueueReason != QueueLimitTotal || queued.NativeHome != homeA || queued.Prev != orig.ID {
		t.Fatalf("family send did not queue the original session: %+v, %v", queued, err)
	}
	fresh, err := StartTaskSpec(TaskSpec{CLI: "Wrapped Codex", Autonomy: autonomy, Workdir: t.TempDir(), Prompt: "fresh task"}, runner)
	if err != nil || fresh.Status != TaskQueued || fresh.Resume || fresh.NativeHome != homeA {
		t.Fatalf("new task did not queue: %+v, %v", fresh, err)
	}
	switchHome(homeB)
	release()
	done, err := waitTask(queued.ID, 8*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(selected); err == nil {
		t.Fatalf("queued resume opened %q for the original session in %q", got, filepath.Base(homeA))
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if done.Status != TaskFailed || done.PID != 0 || !strings.Contains(done.Error, "native_home changed") ||
		!strings.Contains(done.Error, homeA) || !strings.Contains(done.Error, homeB) {
		t.Fatalf("expected queued resume to fail before opening either session: %+v", done)
	}
	if done.ErrorCode != "native_home_changed" || !strings.Contains(done.ErrorSummary, "不能续跑") {
		t.Errorf("queued refusal lost its error code or summary: %q %q", done.ErrorCode, done.ErrorSummary)
	}
	done, err = waitTask(fresh.ID, 8*time.Second)
	if err != nil || done.Status != TaskDone {
		t.Fatalf("new task did not run after the refusal: %+v, %v", done, err)
	}
	if got, err := os.ReadFile(newHome); err != nil || string(got) != homeB {
		t.Fatalf("new task used home %q, want inherited home %q: %v", got, homeB, err)
	}
	if done.NativeHome != homeB || done.HomeSource != "environment.CODEX_HOME" {
		t.Errorf("new task recorded the wrong launch home: %s (%s)", done.NativeHome, done.HomeSource)
	}
	resumed, err := SendTaskWithRoundName(done.ID, "continue fresh", "", runner, false)
	if err != nil {
		t.Fatalf("cannot resume the new task in its launch home: %v", err)
	}
	finished := tasker{t}.await(resumed, nil)
	if got, err := os.ReadFile(selected); err != nil || string(got) != "home-b" || finished.Status != TaskDone {
		t.Fatalf("new task resumed the wrong session: %q, %v, %s", got, err, finished.Status)
	}
}

func TestTaskAliasRejectsFailedHomeExport(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	rc := taskAliasTestShell(t, dir, "bash")
	writeAliasFixture(t, rc, `export CODEX_HOME="$HOME/other"
readonly CODEX_HOME
alias persona=':; echo ran > "$HOME/launched"'
`, 0600)
	if out, err := runAliasLoginShell(t, LoginShellCommand([]string{"persona"}, "CODEX_HOME="+dir)); err == nil {
		t.Fatalf("alias ran after its home export failed: %s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "launched")); !os.IsNotExist(err) {
		t.Errorf("a later command in the alias ran: %v", err)
	}
}

func taskAliasLoginCases(t *testing.T, run func(*testing.T, string, model.Profile)) {
	t.Helper()
	if isolate(t) {
		return
	}
	for _, name := range []string{"inherited", "declared"} {
		t.Run(name, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			p := model.Profile{Name: "Shell", Engine: "claude", Command: "persona", Alias: true}
			if name == "declared" {
				p.NativeHome = dir
			}
			writeTaskHomeProfile(t, p)
			run(t, dir, p)
		})
	}
}

func TestStopTaskDuringAliasLogin(t *testing.T) {
	taskAliasLoginCases(t, func(t *testing.T, dir string, p model.Profile) {
		t.Setenv("SHELL", taskTestScript(t, filepath.Join(dir, "shell"), `
if [ -n "$LOOM_TASK_ID" ]; then
    : > "$HOME/ready"
    sleep 10
fi
persona() { echo ran > "$HOME/launched"; }
eval "$2"`))
		meta, err := StartTaskSpec(TaskSpec{CLI: p.Name, Workdir: dir, Prompt: "cancel"}, testRunner(t, dir))
		if err != nil {
			t.Fatal(err)
		}
		awaitTaskCondition(t, func() bool {
			_, err := os.Stat(filepath.Join(dir, "ready"))
			return err == nil
		})
		if err := StopTask(meta.ID); err != nil {
			t.Fatal(err)
		}
		done := tasker{t}.await(meta, nil)
		if done.Status != TaskCancelled || done.PID != 0 || done.Started != nil {
			t.Fatalf("stop during login published a CLI launch: %+v", done)
		}
		if _, err := os.Stat(filepath.Join(dir, "launched")); !os.IsNotExist(err) {
			t.Errorf("alias started after stop: %v", err)
		}
	})
}

func TestTaskAliasRechecksWorktreeAfterLogin(t *testing.T) {
	taskAliasLoginCases(t, func(t *testing.T, dir string, p model.Profile) {
		primary, repo := newGitRepo(t), filepath.Join(dir, "linked")
		gitFixture(t, primary, "worktree", "add", "-qb", "expected", repo)
		// Simulate the checkout changing while the login shell is starting.
		t.Setenv("SHELL", taskTestScript(t, filepath.Join(dir, "shell"), `
if [ -n "$LOOM_TASK_ID" ]; then
    git -C `+shellQuote(repo)+` symbolic-ref HEAD refs/heads/changed || exit 1
fi
persona() { echo ran > "$HOME/launched"; }
eval "$2"`))
		meta := TaskMeta{ID: "checkout-drift", CLI: p.Command, Profile: p.Name, Engine: p.Engine,
			ProfileAlias: &p.Alias, NamedAlias: true, NativeHome: p.NativeHome,
			Status: TaskStarting, Workdir: repo, Autonomy: AutonomyFull,
			Worktree: &TaskWorktree{Repo: primary, Path: repo, Branch: "expected"}}
		if p.NativeHome != "" {
			meta.HomeSource = "profile.native_home"
		}
		writeTaskFixture(t, meta, "test")
		_, err := runTaskAttempt(t.Context(), meta)
		if err == nil || !strings.Contains(err.Error(), "changed") || !strings.Contains(err.Error(), "expected") {
			t.Fatalf("missing checkout refusal after login: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "launched")); !os.IsNotExist(err) {
			t.Fatalf("alias ran in another checkout: %v", err)
		}
	})
}

func TestTaskAliasHomeAndSameCommandReplacement(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	home := filepath.Join(dir, "declared home")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "config", "loom", "config.json")
	profiles := `{"profiles":[{"name":"Shell","engine":"claude","command":"claude","alias":true,"native_home":"` + home + `"}]}`
	writeAliasFixture(t, config, profiles, 0600)
	fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "rec"), jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(dir, "inherited"))
	t.Setenv("SHELL", taskTestScript(t, filepath.Join(dir, "login-shell"), `
account=$CLAUDE_CONFIG_DIR
export CLAUDE_CONFIG_DIR="$HOME/rc"
claude() {
    printf '%s|%s' "$account" "$CLAUDE_CONFIG_DIR" > "$HOME/alias-home"
    command claude "$@"
}
eval "$2"`))
	runner := testRunner(t, dir)
	done := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "Shell", Workdir: dir, Prompt: "alias", Autonomy: AutonomyFull}, runner))
	if got, err := os.ReadFile(filepath.Join(dir, "alias-home")); err != nil || string(got) != home+"|"+home {
		t.Errorf("worker alias homes before and after login: %q, %v", got, err)
	}
	writeAliasFixture(t, config, strings.Replace(profiles, `"alias":true`, `"alias":false`, 1), 0600)
	if _, err := recordedTaskProfile(done); err == nil {
		t.Error("recorded alias silently switched to the same-name executable")
	}
	// Admission checks identity under the queue lock, after SendTask's
	// initial lookup. A change between the two must not cross launch kinds.
	next, err := StartTaskSpec(TaskSpec{CLI: done.Profile, Workdir: dir, Prompt: "continue", Autonomy: done.Autonomy,
		Prev: done.ID, Resume: true, SessionID: done.SessionID, NativeHome: done.NativeHome}, runner)
	if err == nil {
		tasker{t}.await(next, nil)
	}
	if err == nil || !strings.Contains(err.Error(), "continuation identity") {
		t.Errorf("queue admitted an alias-to-file continuation: %v", err)
	}
	file := false
	successor := done
	successor.ID, successor.Prev, successor.Resume, successor.AutoReason = "next", done.ID, true, autoGateway
	successor.ProfileAlias = &file
	if isAutomaticSuccessor(done, successor) {
		t.Error("automatic follow merged an alias with a file")
	}
	done.ProfileAlias = nil
	if !isAutomaticSuccessor(done, successor) {
		t.Error("lost a legacy continuation without a recorded launch kind")
	}
}

func TestQueuedLegacyAliasCannotResumeMissingHome(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	writeAliasFixture(t, filepath.Join(dir, "config", "loom", "config.json"),
		`{"profiles":[{"name":"Shell","engine":"claude","command":"claude","alias":true}]}`, 0600)
	// Only exported values reach the CLI. A new shell-local variable must
	// not hide the return to the engine default after unset.
	t.Setenv("SHELL", taskTestScript(t, filepath.Join(dir, "shell"), `unset CLAUDE_CONFIG_DIR
CLAUDE_CONFIG_DIR="$HOME/local"
claude() { echo launched > "$HOME/launched"; }
eval "$2"`))
	missing, current := filepath.Join(dir, "missing"), filepath.Join(dir, ".claude")
	t.Setenv("CLAUDE_CONFIG_DIR", missing)
	// Existing records have no profile_alias. The configured alias still
	// inherits its home, even when named exactly like the native binary.
	meta := TaskMeta{ID: "queued-alias", CLI: "claude", Engine: "claude", Profile: "Shell",
		Status: TaskRunning, NativeHome: missing, HomeSource: "environment.CLAUDE_CONFIG_DIR",
		Resume: true, SessionID: "shared", Workdir: dir, Autonomy: AutonomyFull}
	writeTaskFixture(t, meta, "continue")
	_, launchErr := runTaskAttempt(t.Context(), meta)
	done, err := ReadTask(meta.ID)
	if err != nil || launchErr == nil || done.Status != TaskFailed || done.ErrorCode != "native_home_unavailable" ||
		!strings.Contains(done.Error, missing) || !strings.Contains(done.Error, current) || !strings.Contains(done.ErrorSummary, "不能续跑") {
		t.Errorf("missing recorded home lost its refusal: %s %q (%v, %v)", done.ErrorCode, done.Error, launchErr, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "launched")); !os.IsNotExist(err) {
		t.Errorf("resumed in another home: %v", err)
	}
}

func TestTaskRecordedHomeEnvironment(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		key := "CLAUDE_CONFIG_DIR"
		if engine == "codex" {
			key = "CODEX_HOME"
		}
		t.Run(engine, func(t *testing.T) {
			undeclared := TaskMeta{CLI: "fake-" + engine, Engine: engine, NativeHome: "/engine/default", HomeSource: "native-default", Autonomy: AutonomyReadonly, Workdir: t.TempDir()}
			for _, source := range []string{"native-default", "environment." + key} {
				undeclared.HomeSource = source
				got := taskRecordedHomeEnvironment([]string{"PATH=/bin"}, undeclared)
				if _, found := taskEnvValue(got, key); found {
					t.Fatalf("undeclared wrapper (%s) received %s: %v", source, key, got)
				}
				cmd, err := checkProcess(undeclared, "true")
				if err != nil {
					t.Fatal(err)
				}
				if _, found := taskEnvValue(cmd.Env, key); found {
					t.Fatalf("checkProcess injected an undeclared wrapper home (%s)", source)
				}
			}
			caller := []string{key + "=/caller"}
			if got := taskRecordedHomeEnvironment(caller, undeclared); !slices.Equal(got, caller) {
				t.Fatalf("caller environment changed: %v", got)
			}

			declared := undeclared
			declared.NativeHome, declared.HomeSource = "/declared/home", "profile.native_home"
			for name, env := range map[string][]string{
				"runner": taskRecordedHomeEnvironment(nil, declared),
				"check": func() []string {
					cmd, err := checkProcess(declared, "true")
					if err != nil {
						t.Fatal(err)
					}
					return cmd.Env
				}(),
			} {
				if got, _ := taskEnvValue(env, key); got != declared.NativeHome {
					t.Fatalf("%s declared home = %q, want %q", name, got, declared.NativeHome)
				}
			}

			standard := undeclared
			standard.CLI = engine
			standard.NativeHome = "/standard/home"
			if got, _ := taskEnvValue(taskRecordedHomeEnvironment(nil, standard), key); got != standard.NativeHome {
				t.Fatalf("standard command home = %q, want %q", got, standard.NativeHome)
			}
		})
	}
}

func TestTaskAliasLoginIsolatedFromWorker(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, shell := range []string{"bash", "dash"} {
		t.Run(shell, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			rc := taskAliasTestShell(t, dir, shell)
			// Even valid native events printed by startup scripts belong to
			// login. The CLI must receive the whole prompt, in the task cwd.
			writeAliasFixture(t, rc, `if [ -n "$LOOM_TASK_ID" ]; then
  cat > "$HOME/rc-input"
  echo '{"type":"thread.started","thread_id":"rc-noise"}'
  echo 'RC: upstream HTTP 503' >&2
  cd "$HOME"
  cd() { :; }
fi
export CODEX_HOME="$HOME/login home"
alias persona=':; command codex'
`, 0600)
			p := model.Profile{Name: "Shell", Engine: "codex", Command: "persona", Alias: true}
			home, source := filepath.Join(dir, "login home"), "environment.CODEX_HOME"
			if shell == "dash" {
				home, source = filepath.Join(dir, "pinned home"), "profile.native_home"
				p.NativeHome = home
			}
			writeTaskHomeProfile(t, p)
			rec := filepath.Join(dir, "rec")
			fakeCLI(t, filepath.Join(dir, "codex"), rec, jsonLines(t,
				object{"type": "thread.started", "thread_id": "thread-1"},
				object{"type": "turn.completed"}), reportBlock, `printf '%s|%s' "$PWD" "$CODEX_HOME" > "$HOME/launch"`, 0)
			workdir := t.TempDir()
			done := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "Shell", Workdir: workdir, Prompt: "complete input"}, testRunner(t, dir)))
			if b, err := os.ReadFile(filepath.Join(dir, "rc-input")); err != nil || len(b) != 0 {
				t.Errorf("login consumed %d bytes of the prompt: %v", len(b), err)
			}
			if b, err := os.ReadFile(filepath.Join(mustTaskDir(t, done.ID), "stderr.log")); err != nil || strings.Contains(string(b), "RC: upstream") {
				t.Errorf("login diagnostics reached retry classification: %q, %v", b, err)
			}
			input, err := os.ReadFile(filepath.Join(mustTaskDir(t, done.ID), "input.md"))
			if err != nil || recorded(t, rec, "stdin", 0) != string(input) {
				t.Errorf("CLI did not receive input.md intact: %v", err)
			}
			if b, err := os.ReadFile(filepath.Join(dir, "launch")); err != nil || string(b) != done.Workdir+"|"+home {
				t.Errorf("wrong CLI cwd or home: %q, %v", b, err)
			}
			if done.Status != TaskDone || done.SessionID != "thread-1" || done.NativeHome != paths.Canonical(home) || done.HomeSource != source {
				t.Fatalf("login polluted task identity: %s %q %q (%s) %s", done.Status, done.SessionID, done.NativeHome, done.HomeSource, done.Error)
			}
		})
	}
}

func writeTaskHomeProfile(t *testing.T, p model.Profile) {
	t.Helper()
	config, err := ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	writeAliasFixture(t, config, jsonLines(t, object{"profiles": []model.Profile{p}}), 0600)
}

func TestTaskResumeRetryHome(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name, refusal string
		declared      bool
	}{
		{"pinned despite link change", "", true},
		{"inherited link changed", "native_home_changed", false},
		{"pinned directory removed", "native_home_unavailable", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			t.Setenv("LOOM_TEST_TASK_RETRY_BASE", "10ms")
			link, home := filepath.Join(dir, "link"), filepath.Join(dir, "original")
			if err := os.Mkdir(home, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(home, link); err != nil {
				t.Fatal(err)
			}
			p := model.Profile{Name: "Wrapper", Engine: "claude", Command: "wrapped"}
			source, injected := "environment.CLAUDE_CONFIG_DIR", link
			if tc.declared {
				p.NativeHome, source, injected = link, "profile.native_home", home
			}
			writeTaskHomeProfile(t, p)
			t.Setenv("CLAUDE_CONFIG_DIR", link)
			change := `mv "$HOME/link" "$HOME/old-link" && ln -s "$HOME" "$HOME/link"`
			if tc.refusal == "native_home_unavailable" {
				change = `mv "$HOME/original" "$HOME/retired"`
			}
			// Change the path before the process exits so the retry always
			// sees it without relying on the duration of its backoff.
			taskTestScript(t, filepath.Join(dir, "wrapped"), `set -e
echo "$CLAUDE_CONFIG_DIR" >> "$HOME/visits"
if [ ! -f "$HOME/first" ]; then
  : > "$HOME/first"
  `+change+`
  echo 'API Error: 429 Too Many Requests' >&2
  exit 1
fi
exec claude "$@"`)
			fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "rec"), jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
			orig := TaskMeta{ID: "prev", CLI: p.Command, Engine: p.Engine, Profile: p.Name, ProfileAlias: &p.Alias,
				NativeHome: home, HomeSource: source, Autonomy: AutonomyReadonly, SessionID: "thread", Workdir: dir,
				Status: TaskDone, Created: time.Now()}
			writeTaskFixture(t, orig, "original")
			done := tasker{t}.await(SendTask(orig.ID, "continue", testRunner(t, dir)))
			want, visits := TaskDone, injected+"\n"+injected+"\n"
			if tc.refusal != "" {
				want, visits = TaskFailed, injected+"\n"
			}
			if b, err := os.ReadFile(filepath.Join(dir, "visits")); err != nil || string(b) != visits {
				t.Errorf("wrapper received %q, want %q (%v)", b, visits, err)
			}
			if done.Status != want || done.ErrorCode != tc.refusal || done.Attempts != 1 || done.RetryAt != nil ||
				done.NativeHome != home || done.HomeSource != source || done.SessionID != orig.SessionID {
				t.Fatalf("resumed retry: %s %s after %d retries, home %q (%s), session %q: %s",
					done.Status, done.ErrorCode, done.Attempts, done.NativeHome, done.HomeSource, done.SessionID, done.Error)
			}
		})
	}
}

// An inherited path can change while the runner is waiting for the task
// lock. Resolve it when admitting the CLI, after preparing the attempt.
func TestTaskResumeRechecksWrapperHomeAtLaunch(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	link, original := filepath.Join(dir, "link"), filepath.Join(dir, ".claude")
	if err := os.Symlink(original, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", link)
	taskTestScript(t, filepath.Join(dir, "dscc"), `echo ran > "$HOME/launched"`)
	meta := TaskMeta{ID: "waiting", CLI: "dscc", Engine: "claude", Profile: "DeepSeek CC", Workdir: dir,
		Autonomy: AutonomyReadonly, Status: TaskStarting, SessionID: "thread", Resume: true,
		NativeHome: original, HomeSource: "environment.CLAUDE_CONFIG_DIR"}
	path := writeTaskFixture(t, meta, "resume")
	done := make(chan error, 1)
	if err := withTaskLock(meta.ID, func() error {
		go func() {
			_, err := runTaskAttempt(t.Context(), meta)
			done <- err
		}()
		awaitTaskCondition(t, func() bool {
			_, err := os.Stat(filepath.Join(path, "input.md"))
			return err == nil
		})
		if err := os.Rename(link, link+".bak"); err != nil {
			return err
		}
		return os.Symlink(dir, link)
	}); err != nil {
		t.Fatal(err)
	}
	err := <-done
	got := mustRead(t, meta.ID)
	if err == nil || got.Status != TaskFailed || got.ErrorCode != "native_home_changed" || got.NativeHome != original || got.PID != 0 {
		t.Errorf("resume after link changed: status=%s code=%s home=%q pid=%d err=%v", got.Status, got.ErrorCode, got.NativeHome, got.PID, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "launched")); !os.IsNotExist(err) {
		t.Errorf("wrapper ran after its home changed: %v", err)
	}
}

func TestTaskAliasAutoContinueHome(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name, refusal               string
		declared, removeDuringLogin bool
	}{
		{name: "queued declaration survives config edit", declared: true},
		{name: "queued directory gone", declared: true, refusal: "native_home_unavailable"},
		{name: "directory gone during login", declared: true, removeDuringLogin: true, refusal: "native_home_unavailable"},
		{name: "equivalent login path"},
		{name: "login switched account", refusal: "native_home_changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			home, link := filepath.Join(dir, "account"), filepath.Join(dir, "link")
			if err := os.Mkdir(home, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(home, link); err != nil {
				t.Fatal(err)
			}
			t.Setenv("LOOM_TASK_TEST_AUTO_BACKOFF", "1h")
			runner := autoFake(t, dir, "gateway", "done")
			t.Cleanup(func() { cleanupAutoTasks(t) })
			p := model.Profile{Name: "Shell", Command: "persona", Engine: "claude", Alias: true}
			if tc.declared {
				p.NativeHome = link
			}
			writeTaskHomeProfile(t, p)
			login := `
persona() {
  printf '%s\n' "$CLAUDE_CONFIG_DIR" >> "$HOME/visits"
  command claude "$@"
}
`
			rc := fixtureAliasBash(t, "export CLAUDE_CONFIG_DIR="+shellQuote(link)+login)
			first, err := StartTaskSpec(TaskSpec{CLI: p.Name, Workdir: dir, Prompt: "first", AutoLimit: 1, AutoLeft: 1}, runner)
			if err != nil {
				t.Fatal(err)
			}
			var next TaskMeta
			awaitTaskCondition(t, func() bool {
				prev := mustRead(t, first.ID)
				if prev.AutoError != "" {
					t.Fatal(prev.AutoError)
				}
				if prev.AutoNext == "" {
					return false
				}
				next = mustRead(t, prev.AutoNext)
				return true
			})
			if next.Status != TaskQueued || next.QueueReason != QueueBackoff || next.NativeHome != home ||
				!isAutomaticSuccessor(mustRead(t, first.ID), next) {
				t.Fatalf("wrong queued automatic continuation: %+v", next)
			}
			current := home
			if tc.declared {
				p.NativeHome = dir
				writeTaskHomeProfile(t, p)
			}
			if tc.declared || tc.refusal != "" {
				current = dir
			}
			if tc.removeDuringLogin {
				login += `if [ -n "$LOOM_TASK_ID" ]; then mv "$HOME/account" "$HOME/account.retired" || exit 1; fi`
			} else if tc.refusal == "native_home_unavailable" {
				if err := os.Rename(home, home+".retired"); err != nil {
					t.Fatal(err)
				}
			}
			writeAliasFixture(t, rc, "export CLAUDE_CONFIG_DIR="+shellQuote(current)+login, 0600)
			if _, err := updateTask(next.ID, func(cur *TaskMeta) bool {
				cur.NotBefore = nil
				return true
			}); err != nil {
				t.Fatal(err)
			}
			if err := DrainQueue(); err != nil {
				t.Fatal(err)
			}
			done, err := waitTask(first.ID, 10*time.Second)
			want, visits := TaskDone, home+"\n"
			if !tc.declared {
				visits = link + "\n"
			}
			if tc.refusal == "" {
				visits += home + "\n"
			} else {
				want = TaskFailed
			}
			if b, err := os.ReadFile(filepath.Join(dir, "visits")); err != nil || string(b) != visits {
				t.Errorf("alias received %q, want %q (%v)", b, visits, err)
			}
			if err != nil || done.ID != next.ID || done.Status != want || done.ErrorCode != tc.refusal ||
				done.NativeHome != home || done.SessionID != first.SessionID || done.AutoRound != 1 || done.AutoPending {
				t.Fatalf("automatic continuation: %s %s %s home=%q session=%q: %s (%v)",
					done.ID, done.Status, done.ErrorCode, done.NativeHome, done.SessionID, done.Error, err)
			}
		})
	}
}
