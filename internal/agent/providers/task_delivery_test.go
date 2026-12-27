package providers

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/testisolate"
)

func TestTaskProgressBeforeProcessExit(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			release := testisolate.NewGate(t)
			progress := protocolFrame(t, TaskFrame{Kind: "progress", Summary: "visible before exit"})
			result := protocolFrame(t, TaskFrame{Kind: "result", Report: successfulReport()})
			text := func(value string) object {
				if engine == "codex" {
					return object{"type": "item.completed", "item": object{"type": "agent_message", "id": "native", "text": value}}
				}
				return object{"type": "assistant", "message": object{"content": []any{object{"type": "text", "text": value}}}}
			}
			terminal := object{"type": "result", "is_error": false, "result": result}
			if engine == "codex" {
				terminal = object{"type": "turn.completed"}
			}
			script := fmt.Sprintf("cat >/dev/null\ncat <<'JSON'\n%sJSON\n%s || exit $?\ncat <<'JSON'\n%sJSON", jsonLines(t, text(progress)), release.Command(), jsonLines(t, text(result), terminal))
			taskTestScript(t, filepath.Join(dir, engine), script)
			var meta TaskMeta
			t.Cleanup(func() {
				release.Release()
				if meta.ID == "" {
					return
				}
				if _, err := waitTask(meta.ID, 4*time.Second); err != nil {
					if err := StopTask(meta.ID); err != nil {
						t.Error(err)
					}
					if _, err := waitTask(meta.ID, 4*time.Second); err != nil {
						t.Error(err)
					}
				}
				if meta.RunnerPID > 0 {
					if err := waitAdmissionTestActor(meta.RunnerPID); err != nil {
						t.Error(err)
					}
				}
			})
			meta, err := StartTaskSpec(TaskSpec{CLI: engine, Autonomy: AutonomyReadonly, Workdir: dir, Prompt: "fixture read"}, testRunner(t, dir))
			if err != nil {
				t.Fatal(err)
			}
			view, err := EventsTask(meta.ID, 0, time.Second)
			if err != nil || view.Progress == nil || view.Progress.Summary != "visible before exit" || view.Status != TaskRunning {
				t.Fatalf("live progress: %+v %v", view, err)
			}
			if _, err := EventsTask(meta.ID, view.Cursor, 20*time.Millisecond); !errors.Is(err, ErrWaitTimeout) {
				t.Fatalf("events did not wait for new data: %v", err)
			}
			if _, err := SendTask(meta.ID, "concurrent continuation", meta.Executable); err == nil {
				t.Fatal("running session accepted continuation")
			}
			release.Release()
			done, err := waitTask(meta.ID, 4*time.Second)
			if err != nil || done.Outcome != OutcomeReportedDone {
				t.Fatalf("final result: %+v %v", done, err)
			}
		})
	}
}

func TestNativeTaskFatalAndDiagnosticEvents(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, scenario := range []struct {
		name, engine string
		events       []any
		want         string
	}{
		{"fatal zero exit", "codex", []any{object{"type": "turn.failed", "error": object{"message": "fatal"}}}, TaskFailed},
		{"item error diagnostic", "codex", []any{object{"type": "item.completed", "item": object{"type": "error", "message": "nonfatal diagnostic"}}, object{"type": "turn.completed"}}, TaskDone},
		{"recovered top error", "codex", []any{object{"type": "error", "message": "reconnecting"}, object{"type": "turn.completed"}}, TaskDone},
		{"top error eof", "codex", []any{object{"type": "error", "message": "lost upstream"}}, TaskFailed},
		{"claude native failure", "claude", []any{object{"type": "result", "is_error": true, "result": "fatal API error"}}, TaskFailed},
		{"subagent cannot fail owner", "claude", []any{object{"type": "result", "parent_tool_use_id": "child", "is_error": true, "result": "child error"}, object{"type": "result", "is_error": false}}, TaskDone},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			meta := TaskMeta{ID: "native", Engine: scenario.engine, CLI: scenario.engine, Workdir: dir, Status: TaskRunning, Created: time.Now()}
			path := writeTaskFixture(t, meta, "x")
			meta, _ = ReadTask(meta.ID)
			if err := os.WriteFile(filepath.Join(path, "events.jsonl"), []byte(jsonLines(t, scenario.events...)), 0600); err != nil {
				t.Fatal(err)
			}
			finishTask(&meta, nil)
			if meta.Status != scenario.want {
				t.Fatalf("native status: %+v", meta)
			}
			if scenario.want == TaskFailed && meta.Error == "" {
				t.Fatal("fatal error was swallowed")
			}
		})
	}
}

func TestAliasTaskSurvivesFileCollision(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	t.Setenv("LOOM_CLI_PATH", dir)
	rc := fixtureAliasBash(t, "alias persona='command claude --model shell'\n")
	rec := filepath.Join(dir, "rec")
	fakeCLI(t, filepath.Join(dir, "claude"), rec, jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	RescanCLIs()
	runner := testRunner(t, dir)
	orig := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "persona", Workdir: dir, Prompt: "first"}, runner))
	if orig.Status != TaskDone || orig.Profile != "persona" || orig.ProfileAlias == nil || !*orig.ProfileAlias {
		t.Fatalf("initial alias task: %+v", orig)
	}
	// Editing the login file invalidates the disk cache. Resolution must
	// wait for the pending scan even before a manual rescan has run.
	writeAliasFixture(t, rc, "# changed\nalias persona='command claude --model shell'\n", 0600)
	if p, err := orig.ResolveProfile(); err != nil || !p.Alias {
		t.Fatalf("lost task alias while refreshing: %+v, %v", p, err)
	}
	// Both entries run the same engine. Only the launch kind tells them apart.
	file := taskTestScript(t, filepath.Join(dir, "persona"), `exec claude --model file "$@"`)
	for i, want := range []string{"persona (alias)", "persona"} {
		if i == 1 {
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
		}
		RescanCLIs()
		if i == 0 {
			legacy := orig
			legacy.ProfileAlias = nil
			if _, err := legacy.ResolveProfile(); err == nil {
				t.Fatal("ambiguous legacy task selected the same-name executable")
			}
		}
		next := tasker{t}.await(SendTask(orig.ID, "continue", runner))
		if next.Status != TaskDone || next.Profile != want || next.SessionID != orig.SessionID ||
			!strings.HasPrefix(recorded(t, rec, "args", i+1), "--model\nshell\n") {
			t.Fatalf("alias continuation %d: %+v", i, next)
		}
		next.AutoReason = autoGateway
		if !isAutomaticSuccessor(orig, next) {
			t.Fatalf("lost automatic successor after rename to %q", want)
		}
		orig = next
	}
	// A hand-written name can have the same spelling as an automatic
	// label. Removing it must not switch the task to another configuration.
	config := filepath.Join(dir, "config", "loom", "config.json")
	const named = `{"name":"persona","command":"persona","engine":"claude","alias":true}`
	const other = `{"name":"persona (alias)","command":"persona","engine":"claude","alias":true,"args":["other"]}`
	writeAliasFixture(t, config, `{"profiles":[`+named+","+other+`]}`, 0600)
	done := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "persona", Workdir: dir, Prompt: "named"}, runner))
	if done.Status != TaskDone || !done.NamedAlias {
		t.Fatalf("lost explicit alias name: %+v", done)
	}
	writeAliasFixture(t, config, `{"profiles":[`+other+`]}`, 0600)
	if p, err := done.ResolveProfile(); err == nil {
		t.Fatalf("deleted profile resumed as %+v", p)
	}
}

func TestTaskProfileChangeFailsExplicitly(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	meta := TaskMeta{Profile: "Claude Code", CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly, NativeHome: filepath.Join(dir, ".claude")}
	if err := os.WriteFile(filepath.Join(dir, "config", "loom", "config.json"), []byte(`{"profiles":[{"name":"Claude Code","command":"claude","engine":"codex"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := recordedTaskProfile(meta); err == nil || !strings.Contains(err.Error(), "changed engine") {
		t.Fatalf("engine change was accepted: %v", err)
	}
	taskTestScript(t, filepath.Join(dir, "claude"), "exit 9")
	config := fmt.Sprintf(`{"profiles":[{"name":"Claude Code","command":"claude","engine":"claude","native_home":%q}]}`, filepath.Join(dir, "changed-home"))
	if err := os.WriteFile(filepath.Join(dir, "config", "loom", "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := StartTaskSpec(TaskSpec{CLI: "Claude Code", Workdir: dir, Prompt: "continue", Autonomy: AutonomyReadonly, Resume: true, SessionID: "native", NativeHome: meta.NativeHome}, filepath.Join(dir, "not-started"))
	if err == nil || !strings.Contains(err.Error(), "native_home") {
		t.Fatalf("home change was accepted: %v", err)
	}
}

func TestTaskAckProgressCancelAndPersistenceFailure(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	meta := TaskMeta{ID: "delivery", Engine: "claude", CLI: "claude", Run: "lead", Workdir: dir, Status: TaskRunning, Created: time.Now()}
	path := writeTaskFixture(t, meta, "x")
	meta, _ = ReadTask(meta.ID)
	f, err := os.Create(filepath.Join(path, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := &taskStreamWriter{file: f, task: meta}
	question := protocolFrame(t, TaskFrame{Kind: "question", Summary: "decision", Question: &TaskQuestion{Text: "format?", Blocking: true}})
	raw := jsonLines(t, object{"type": "assistant", "message": object{"content": []any{object{"type": "text", "text": question}}}})
	if _, err := w.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	fresh, _ := ReadTask(meta.ID)
	message := fresh.Coordination.Messages[0].ID
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for _, fn := range []func() error{
		func() error { _, err := AckTask(meta.ID, message, "lead"); return err },
		func() error { return StopTask(meta.ID) },
		func() error {
			_, err := w.Write([]byte(jsonLines(t, object{"type": "assistant", "message": object{"content": []any{object{"type": "text", "text": protocolFrame(t, TaskFrame{Kind: "progress", Summary: "progress"})}}}})))
			return err
		},
	} {
		wg.Add(1)
		go func(fn func() error) { defer wg.Done(); errs <- fn() }(fn)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	fresh, _ = ReadTask(meta.ID)
	if !fresh.StopRequested || fresh.Coordination.AckedThrough != 1 || len(fresh.Coordination.Messages) != 1 {
		t.Fatalf("lost receipt/stop: %+v", fresh)
	}
	metaFile := filepath.Join(path, "meta.json")
	if err := os.Rename(metaFile, metaFile+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(metaFile, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(raw)); err == nil {
		t.Fatal("metadata persistence error was swallowed")
	}
}

func TestHistoricalTaskIsUnsupportedAndRetained(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	path, err := TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(path, "old")
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	before := `{"id":"old","status":"done","engine":"claude","cli":"claude","session_id":"old-session"}`
	if err := os.WriteFile(filepath.Join(path, "meta.json"), []byte(before), 0600); err != nil {
		t.Fatal(err)
	}
	meta, err := ReadTask("old")
	if err != nil || meta.Outcome != OutcomeUnsupported {
		t.Fatalf("old record: %+v %v", meta, err)
	}
	if err := RunTask("old"); err == nil {
		t.Fatal("historical protocol executed")
	}
	if _, err := SendTask("old", "continue", filepath.Join(dir, "not-started")); err == nil {
		t.Fatal("historical task resumed without recorded profile/home")
	}
	if after, _ := os.ReadFile(filepath.Join(path, "meta.json")); string(after) != before {
		t.Fatal("historical metadata was rewritten")
	}
}
