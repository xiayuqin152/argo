package providers

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func TestGeminiTaskLaunchedByLeadJoinsTheTeam(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	user := t.TempDir()
	t.Setenv("HOME", user)
	root := t.TempDir()
	t.Setenv("LOOM_EXTERNAL_TASKS", root)
	tasks := filepath.Join(root, "gemcc-tasks")
	home := filepath.Join(t.TempDir(), "claude")
	m := model.Manifest{ID: "external-run", CWD: "/example/project", RootSessionID: "root", NativeHome: home, Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	const id = "task_1793333001_59f395"
	path := filepath.Join(home, "projects", ClaudeProjectPath(m.CWD), "root.jsonl")
	launched := claudeResult("g", false, object{"stdout": "任务已在后台启动: " + id}, 3)
	writeLines(t, path, object{"type": "user", "message": object{"content": "调研"}},
		claudeTool("s", "Bash", object{"command": "gemcc-task status task_1700000000_aaaaaa"}, 1),
		claudeResult("s", false, object{"stdout": "task_1700000000_aaaaaa completed"}, 2),
		claudeTool("g", "Bash", object{"command": "cd /repo && gemcc-task start --name 日志调研 -f /tmp/p.md"}, 2), launched)
	if s := Load(m); len(s.Agents) != 1 {
		t.Fatalf("a task id without its task directory joined the team: %+v", s.Agents)
	}
	// The runner's own files: meta.json, the prompt and gemcc's transcript.
	created := float64(time.Date(2026, 1, 1, 0, 0, 3, 0, time.UTC).Unix())
	finished := created + 60
	writeLines(t, filepath.Join(tasks, id, "meta.json"), object{"id": id, "name": "日志调研", "session_id": "gem", "workdir": "/repo", "status": "running", "created_at": created, "started_at": created})
	if err := os.WriteFile(filepath.Join(tasks, id, "prompt.txt"), []byte("总结 runner.log 里的报错"), 0600); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(user, ".claude", "projects", ClaudeProjectPath("/repo"), "gem.jsonl")
	writeLines(t, transcript, object{"type": "user", "timestamp": "2026-01-01T00:00:04Z", "message": object{"content": "总结 runner.log 里的报错"}},
		claudeTool("r", "Bash", object{"command": "grep -n ERROR runner.log"}, 5))
	s := Load(m)
	if len(s.Agents) != 2 || s.Agents[1].ID != "gemcc:"+id || s.Agents[1].ParentID != "root" {
		t.Fatalf("launched task: %+v", s.Agents)
	}
	a := s.Agents[1]
	if a.Name != "日志调研 · gemcc" || a.Task != "总结 runner.log 里的报错" || a.Status != model.Active || a.Activity != "搜 ERROR" || len(a.Steps) != 1 {
		t.Fatalf("running task: %+v", a)
	}
	writeLines(t, filepath.Join(tasks, id, "meta.json"), object{"id": id, "name": "日志调研", "session_id": "gem", "workdir": "/repo", "status": "completed", "created_at": created, "started_at": created, "finished_at": finished, "exit_code": 0})
	// A later meta.json write changes the snapshot's inputs.
	before := s.Revision
	s = Load(m)
	if s.Agents[1].Status != model.Complete || s.Revision == before {
		t.Fatalf("completed task: %v revision changed=%v", s.Agents[1].Status, s.Revision != before)
	}
	if len(s.Agents) != 2 {
		t.Fatal("a status query added a member")
	}
}

func TestCodexGeminiLaunchFromCodeModeOutput(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "root.jsonl")
	const id = "task_1793333002_abcdef"
	writeLines(t, path, codexMeta("root", "", ""),
		execCall(`await tools.exec_command({cmd:"gemcc-task start --name scan 'x'"})`, 1),
		native("response_item", object{"type": "custom_tool_call_output", "call_id": "cawa", "output": []any{object{"type": "input_text", "text": "Output:\n任务 ID: " + id}}}, 2))
	c := newCodexCollector(model.Agent{ID: "root"})
	c.parse(path, "root")
	if len(c.launches) != 1 || c.launches[0].ID != id || c.launches[0].Parent != "root" {
		t.Fatalf("launches = %+v", c.launches)
	}
}

// The same launch through a plain exec_command call; this branch of the
// parser also hands the command to the CommandReader (BG463-01).
func TestCodexGeminiLaunchFromExecCommand(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "root.jsonl")
	const id = "task_1793333003_abcdef"
	writeLines(t, path, codexMeta("root", "", ""),
		call("fc1", "exec_command", object{"cmd": "gemcc-task start --name scan 'x'"}, 1),
		native("response_item", object{"type": "function_call_output", "call_id": "fc1", "output": "Output:\n任务 ID: " + id}, 2))
	c := newCodexCollector(model.Agent{ID: "root"})
	c.parse(path, "root")
	if len(c.launches) != 1 || c.launches[0].ID != id || c.launches[0].Parent != "root" {
		t.Fatalf("launches = %+v", c.launches)
	}
}

func TestReplacedRecordIsReadAgainFromTheStart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "r.jsonl")
	writeLines(t, path, object{"n": 1}, object{"n": 2})
	f := jsonlFile{path: path}
	var got []float64
	visit := func(o object) { n, _ := o["n"].(float64); got = append(got, n) }
	if err := f.read(nil, visit); err != nil {
		t.Fatal(err)
	}
	// A bigger file renamed over the old one is a different file.
	writeLines(t, filepath.Join(dir, "new.jsonl"), object{"n": 10}, object{"n": 20}, object{"n": 30}, object{"n": 40})
	if err := os.Rename(filepath.Join(dir, "new.jsonl"), path); err != nil {
		t.Fatal(err)
	}
	if err := f.read(nil, visit); err != errTruncated {
		t.Fatalf("replaced file read on from the old offset: %v %v", err, got)
	}
}

func TestLeadExitStopsItsNativeMembersButNotGeminiTasks(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("LOOM_EXTERNAL_TASKS", t.TempDir())
	home := t.TempDir()
	m := model.Manifest{ID: "exit-run", CWD: "/example/project", RootSessionID: "root", NativeHome: home, Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	const id = "task_1793333003_abcdef"
	path := filepath.Join(home, "projects", ClaudeProjectPath(m.CWD), "root.jsonl")
	writeLines(t, path, object{"type": "user", "message": object{"content": "go"}},
		claudeTool("agent", "Agent", object{"description": "Inspect", "prompt": "Inspect"}, 1),
		claudeResult("agent", false, object{"agentId": "child", "status": "async_launched"}, 2),
		claudeTool("g", "Bash", object{"command": "gemcc-task start x"}, 3),
		claudeResult("g", false, object{"stdout": id}, 4))
	writeLines(t, filepath.Join(os.Getenv("LOOM_EXTERNAL_TASKS"), "gemcc-tasks", id, "meta.json"), object{"id": id, "status": "running"})
	exited := time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC)
	code := 0
	if err := store.Write(m.ID, "runtime.json", model.Runtime{Exited: &exited, ExitCode: &code}); err != nil {
		t.Fatal(err)
	}
	s := Load(m)
	for _, a := range s.Agents {
		want := model.Stopped
		if a.ID == "gemcc:"+id {
			want = model.Active
		}
		if a.Status != want {
			t.Fatalf("%s is %v after the lead exited, want %v", a.ID, a.Status, want)
		}
	}
	for _, task := range s.Tasks {
		if task.Status != model.Stopped {
			t.Fatalf("task %s is %v after the lead exited", task.ID, task.Status)
		}
	}
}

func TestHookEventsAreReadOnce(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	m := model.Manifest{ID: "hook-log", RootSessionID: "root", Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	dir, _ := store.Dir(m.ID)
	stamp := time.Date(2026, 1, 1, 0, 0, 5, 0, time.UTC)
	events := filepath.Join(dir, "events.jsonl")
	writeLines(t, events, HookEvent{Event: "SubagentStart", AgentID: "a", Received: stamp})
	var log hookLog
	s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
	readHooks(m, &s, &log)
	appendRaw(t, events, encoded(t, HookEvent{Event: "SubagentStart", AgentID: "b", Received: stamp}))
	s = model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
	readHooks(m, &s, &log)
	if len(log.events) != 2 || len(s.Agents) != 3 {
		t.Fatalf("events %d, agents %d", len(log.events), len(s.Agents))
	}
}

// CLI-10: any `<cli>-task` runner of the same family is an external task,
// its meta under ~/.local/share/<cli>-tasks; other commands are not.
func TestExternalTaskCLI(t *testing.T) {
	t.Parallel()
	for command, want := range map[string]string{
		"gemcc-task start --name a -f /tmp/p.md":          "gemcc",
		"cd /repo && ~/.local/bin/altcc-task run -f p.md": "altcc",
		"mycc-task resume task_1793333001_59f395":          "mycc",
		"altcc-task continue x && echo ok":                "altcc",
		"altcc-task status task_1793333001_59f395":        "",
		"altcc-task logs x":                               "",
		"my-task-runner start":                               "",
		"-task start":                                        "",
		"git commit -m 'gemcc-task startup notes'":        "",
	} {
		if got := externalTaskCLI(command); got != want {
			t.Errorf("%q: %q, want %q", command, got, want)
		}
	}
}

func TestOtherTaskRunnerJoinsTheTeam(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	t.Setenv("LOOM_EXTERNAL_TASKS", root)
	home := t.TempDir()
	m := model.Manifest{ID: "other-task-run", CWD: "/example/project", RootSessionID: "root", NativeHome: home, Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	const id = "task_1793333004_abcdef"
	writeLines(t, filepath.Join(home, "projects", ClaudeProjectPath(m.CWD), "root.jsonl"), object{"type": "user", "message": object{"content": "go"}},
		claudeTool("d", "Bash", object{"command": "altcc-task start --name 修测试 -f /tmp/p.md"}, 1),
		claudeResult("d", false, object{"stdout": "任务 ID: " + id}, 2))
	// The id is only text until the runner's own directory has it; a
	// gemcc-tasks directory does not count for a altcc task.
	writeLines(t, filepath.Join(root, "gemcc-tasks", id, "meta.json"), object{"id": id, "status": "running"})
	if s := Load(m); len(s.Agents) != 1 {
		t.Fatalf("joined from another runner's directory: %+v", s.Agents)
	}
	writeLines(t, filepath.Join(root, "altcc-tasks", id, "meta.json"), object{"id": id, "name": "修测试", "status": "running"})
	s := Load(m)
	if len(s.Agents) != 2 {
		t.Fatalf("agents: %+v", s.Agents)
	}
	a := s.Agents[1]
	if a.ID != "altcc:"+id || a.Kind != "external:altcc" || a.Name != "修测试 · altcc" || a.Status != model.Active || !a.OwnsRunner() {
		t.Fatalf("altcc task: %+v", a)
	}
}
