package providers

import (
	"math/rand"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func execCall(input string, second int) object {
	return native("response_item", object{"type": "custom_tool_call", "call_id": "c" + input[:3], "name": "exec", "input": input}, second)
}

func completed(item object, second int) object {
	return native("event_msg", object{"type": "item_completed", "item": item}, second)
}

func userText(text string, second int) object {
	return native("response_item", object{"type": "message", "role": "user", "content": []any{object{"type": "input_text", "text": text}}}, second)
}

func TestCodexActivityUsageChangesAndQuestions(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "root.jsonl")
	writeLines(t, path, codexMeta("root", "", ""),
		execCall(`const r = await tools.exec_command({cmd:"go test ./...\nmake check"})`, 1),
		native("event_msg", object{"type": "token_count", "info": object{"last_token_usage": object{"input_tokens": 1000, "output_tokens": 200, "total_tokens": 1200}, "model_context_window": 4000}}, 2),
		completed(object{"type": "FileChange", "status": "completed", "changes": object{
			"/repo/b.go": object{"type": "update", "unified_diff": "@@ -1,2 +1,3 @@\n-old\n+new\n+more\n context"},
			"/repo/a.go": object{"type": "add", "content": "package a\n\nfunc A() {}\n"},
		}}, 3),
		completed(object{"type": "FileChange", "status": "completed", "changes": object{"/repo/b.go": object{"type": "update", "unified_diff": "-x\n+y"}}}, 4),
		completed(object{"type": "FileChange", "status": "failed", "changes": object{"/repo/c.go": object{"type": "delete", "content": "gone"}}}, 4),
		completed(object{"type": "ContextCompaction"}, 5),
		call("ask", "request_user_input_async", object{"questions": []any{object{"title": "删除失败的 Pack 实例并重建？", "options": []any{"允许", "保留"}}}}, 6),
	)
	c := newCodexCollector(model.Agent{ID: "root", Status: model.Unknown})
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	a := c.agents["root"]
	if a.Activity != "向你提问" || a.Usage.Context != 1200 || a.Usage.Window != 4000 || a.Usage.Compactions != 1 {
		t.Fatalf("activity or usage: %q %#v", a.Activity, a.Usage)
	}
	if len(a.Changes) != 2 || a.Changes[0].Path != "/repo/b.go" || a.Changes[0].Added != 3 || a.Changes[0].Removed != 2 || a.Changes[0].Edits != 2 || a.Changes[1].Kind != "add" || a.Changes[1].Added != 3 {
		t.Fatalf("file changes: %#v", a.Changes)
	}
	if a.Ask == nil || a.Ask.ID != "ask" || a.Ask.Text != "删除失败的 Pack 实例并重建？" || strings.Join(a.Ask.Options, "/") != "允许/保留" {
		t.Fatalf("pending question: %#v", a.Ask)
	}
	appendRaw(t, path, encoded(t, userText("先看看别的", 7)))
	if c.parse(path, "root"); a.Ask == nil {
		t.Fatal("a steering message does not answer the pending question")
	}
	appendRaw(t, path, encoded(t, userText("<send_user_message_question_reply>\n[{\"answer\":\"允许\"}]", 8)))
	if c.parse(path, "root"); a.Ask != nil {
		t.Fatal("the question reply did not clear the pending question")
	}
	if got := codexExecActivity(`tools.exec_command({cmd:"go test ./..."}); tools.exec_command({cmd:"ls"})`); got != "跑测试 等 2 条命令" {
		t.Fatalf("exec activity: %q", got)
	}
	if got := codexExecActivity("const patch = \"*** Begin Patch\\n*** Update File: /repo/internal/tui/view.go\\n@@\""); got != "改 view.go" {
		t.Fatalf("patch activity: %q", got)
	}
}

func TestExecCommandsFindWhatTheirPatternMatches(t *testing.T) {
	t.Parallel()
	pattern := regexp.MustCompile(`cmd\s*:\s*("(?:[^"\\]|\\.)*")`)
	parts := []string{"cmd", "cmd:", "c", "md", ":", " ", "\t", "\n", "\f", "\r", "\v", `"`, `\`, `\"`, `\\`, "\\\n", "a", "正", "\xff", "{cmd: ", "})", ",", "cmdcmd"}
	random := rand.New(rand.NewSource(1))
	for i := 0; i < 50000; i++ {
		var b strings.Builder
		for n := random.Intn(10); n >= 0; n-- {
			b.WriteString(parts[random.Intn(len(parts))])
		}
		s := b.String()
		matches := pattern.FindAllStringSubmatch(s, -1)
		want := ""
		if len(matches) > 0 {
			want = matches[0][1]
		}
		if first, n := execCommands(s); first != want || n != len(matches) {
			t.Fatalf("execCommands(%q) = %q, %d; the pattern finds %q, %d", s, first, n, want, len(matches))
		}
	}
}

func TestClaudeUsageEditsQuestionsAndPermissionPrompt(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	home := t.TempDir()
	m := model.Manifest{ID: "claude-semantic", CWD: "/example/project", RootSessionID: "root", NativeHome: home, Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "projects", ClaudeProjectPath("/example/project"), "root.jsonl")
	usage := object{"type": "assistant", "timestamp": "2026-01-01T00:00:01Z", "message": object{"usage": object{"input_tokens": 3, "cache_creation_input_tokens": 100, "cache_read_input_tokens": 2000, "output_tokens": 50}, "content": []any{object{"type": "text", "text": "Working"}}}}
	writeLines(t, path, object{"type": "user", "message": object{"content": "Fix it"}}, usage,
		claudeTool("e1", "Edit", object{"file_path": "/p/a.go", "old_string": "a\nb", "new_string": "c"}, 2), claudeResult("e1", false, nil, 3),
		claudeTool("e2", "Edit", object{"file_path": "/p/b.go", "old_string": "x", "new_string": "y"}, 4), claudeResult("e2", true, nil, 5),
		claudeTool("q", "AskUserQuestion", object{"questions": []any{object{"question": "Use the new API?", "options": []any{object{"label": "Yes"}, object{"label": "No"}}}}}, 6))
	s := Load(m)
	a := s.Agents[0]
	if a.Usage.Context != 2103 || len(a.Changes) != 1 || a.Changes[0].Path != "/p/a.go" || a.Changes[0].Added != 1 || a.Changes[0].Removed != 2 {
		t.Fatalf("usage or successful edits only: %#v %#v", a.Usage, a.Changes)
	}
	if a.Ask == nil || a.Ask.ID != "q" || a.Ask.Text != "Use the new API?" || len(a.Ask.Options) != 2 || a.Activity != "向你提问" {
		t.Fatalf("question: %#v %q", a.Ask, a.Activity)
	}
	appendRaw(t, path, encoded(t, claudeResult("q", false, nil, 7)))
	if Load(m).Agents[0].Ask != nil {
		t.Fatal("the answered question is still pending")
	}
	dir, _ := store.Dir(m.ID)
	prompt := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
	writeLines(t, filepath.Join(dir, "events.jsonl"), HookEvent{Received: prompt, Event: "Notification", SessionID: "root", Message: "Claude needs your permission to use Bash", NotificationType: "permission_prompt"})
	if ask := Load(m).Agents[0].Ask; ask == nil || ask.Kind != "permission" {
		t.Fatalf("permission prompt: %#v", ask)
	}
	appendRaw(t, path, encoded(t, claudeTool("b", "Bash", object{"command": "go test ./..."}, 31)))
	if a := Load(m).Agents[0]; a.Ask != nil || a.Activity != "跑测试" {
		t.Fatalf("later native activity did not resolve the permission prompt: %#v %q", a.Ask, a.Activity)
	}
	// Claude shows its own question through the permission dialog, whose
	// notification must not replace the question's text and options.
	appendRaw(t, path, encoded(t, claudeTool("q2", "AskUserQuestion", object{"questions": []any{object{"question": "Ship it?", "options": []any{object{"label": "Yes"}, object{"label": "Later"}}}}}, 40)))
	appendRaw(t, filepath.Join(dir, "events.jsonl"), encoded(t, HookEvent{Received: prompt.Add(11 * time.Second), Event: "Notification", SessionID: "root", Message: "Claude needs your permission", NotificationType: "permission_prompt"}))
	if ask := Load(m).Agents[0].Ask; ask == nil || ask.Kind != "question" || ask.Text != "Ship it?" || len(ask.Options) != 2 {
		t.Fatalf("a permission notice replaced the pending question: %#v", ask)
	}
	appendRaw(t, path, encoded(t, claudeResult("q2", false, nil, 42)))
	appendRaw(t, filepath.Join(dir, "events.jsonl"), encoded(t, HookEvent{Received: prompt.Add(13 * time.Second), Event: "Notification", SessionID: "root", Message: "An MCP server needs your input", NotificationType: "elicitation_url_dialog"}))
	if ask := Load(m).Agents[0].Ask; ask == nil || ask.Text != "An MCP server needs your input" {
		t.Fatalf("an MCP input request does not wait for the user: %#v", ask)
	}
}

func TestRevisionChangesOnlyWithNativeInput(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("GEMCC_TASKS_DIR", t.TempDir())
	path := filepath.Join(t.TempDir(), "rollout-root.jsonl")
	writeLines(t, path, codexMeta("root", "", ""), execCall(`tools.exec_command({cmd:"ls"})`, 1))
	m := model.Manifest{ID: "revision", Profile: model.Profile{Engine: "codex"}, Transcript: path}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	first := Load(m).Revision
	if first == "" || Load(m).Revision != first {
		t.Fatal("an unchanged run must keep its revision")
	}
	appendRaw(t, path, encoded(t, execCall(`tools.exec_command({cmd:"pwd"})`, 2)))
	if Load(m).Revision == first {
		t.Fatal("a new native record did not change the revision")
	}
}

func TestQuestionsEndWithTheAgentThatAsked(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("GEMCC_TASKS_DIR", t.TempDir())
	path := filepath.Join(t.TempDir(), "rollout-root.jsonl")
	writeLines(t, path, codexMeta("root", "", ""), call("ask", "request_user_input_async", object{"questions": []any{object{"title": "要不要同时改测试？"}}}, 1))
	m := model.Manifest{ID: "asked", RootSessionID: "root", Profile: model.Profile{Engine: "codex"}, Transcript: path}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if lead := Load(m).Agents[0]; lead.Ask == nil {
		t.Fatal("the running lead lost its question")
	}
	exited, code := time.Now(), 1
	if err := store.Write(m.ID, "runtime.json", model.Runtime{Exited: &exited, ExitCode: &code}); err != nil {
		t.Fatal(err)
	}
	if lead := Load(m).Agents[0]; lead.Status != model.Failed || lead.Ask != nil {
		t.Fatalf("a failed lead still waits for an answer: %s %#v", lead.Status, lead.Ask)
	}
}

func TestCodexQuestionAnsweredByWritingBackClearsWhenTheTurnEnds(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "root.jsonl")
	writeLines(t, path, codexMeta("root", "", ""),
		call("ask", "request_user_input_async", object{"questions": []any{object{"title": "Which chart?", "options": []any{"A", "B"}}}}, 1),
		native("event_msg", object{"type": "task_complete"}, 2),
		userText("就用 A 吧", 3),
	)
	c := newCodexCollector(model.Agent{ID: "root", Status: model.Unknown})
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	if c.agents["root"].Ask == nil {
		t.Fatal("the question cleared before the turn the answer started ended")
	}
	appendRaw(t, path, encoded(t, native("event_msg", object{"type": "task_complete"}, 4)))
	if c.parse(path, "root"); c.agents["root"].Ask != nil {
		t.Fatal("a question the user answered in the chat still waits after the turn ended")
	}
	appendRaw(t, path, encoded(t, call("ask2", "request_user_input_async", object{"questions": []any{object{"title": "Deploy now?"}}}, 5)))
	appendRaw(t, path, encoded(t, native("event_msg", object{"type": "task_complete"}, 6)))
	if c.parse(path, "root"); c.agents["root"].Ask == nil {
		t.Fatal("a new question was dropped without any answer")
	}
	appendRaw(t, path, encoded(t, userText("先别部署，看看别的", 7)))
	appendRaw(t, path, encoded(t, native("event_msg", object{"type": "turn_aborted"}, 8)))
	if c.parse(path, "root"); c.agents["root"].Ask != nil {
		t.Fatal("a question the user wrote past still waits after the user aborted that turn")
	}
}

func TestCodexRenameMovesTheFilesChanges(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "root.jsonl")
	writeLines(t, path, codexMeta("root", "", ""),
		completed(object{"type": "FileChange", "status": "completed", "changes": object{"/repo/old.go": object{"type": "update", "unified_diff": "-a\n+b\n+c"}}}, 1),
		completed(object{"type": "FileChange", "status": "completed", "changes": object{"/repo/old.go": object{"type": "update", "move_path": "/repo/new.go", "unified_diff": "-x\n+y"}}}, 2),
	)
	c := newCodexCollector(model.Agent{ID: "root", Status: model.Unknown})
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	changes := c.agents["root"].Changes
	if len(changes) != 1 || changes[0].Path != "/repo/new.go" || changes[0].Kind != "move" || changes[0].Added != 3 || changes[0].Removed != 2 || changes[0].Edits != 2 {
		t.Fatalf("a renamed file's changes did not follow it: %#v", changes)
	}
}

// FT177-01: a history session's changed files come from its record alone,
// for both CLIs, failed edits left out; a missing record is an error.
func TestSessionChanges(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	claude, codex := filepath.Join(dir, "c.jsonl"), filepath.Join(dir, "x.jsonl")
	writeLines(t, claude, object{"type": "user", "message": object{"content": "Fix it"}},
		claudeTool("e1", "Edit", object{"file_path": "/p/a.go", "old_string": "a", "new_string": "b"}, 1), claudeResult("e1", false, nil, 2),
		claudeTool("e2", "Edit", object{"file_path": "/p/bad.go", "old_string": "x", "new_string": "y"}, 3), claudeResult("e2", true, nil, 4),
		claudeTool("e3", "Write", object{"file_path": "/p/*b?[c].go", "content": "x"}, 5), claudeResult("e3", false, nil, 6))
	writeLines(t, codex, codexMeta("root", "", ""),
		completed(object{"type": "FileChange", "status": "completed", "changes": object{"/repo/b.go": object{"type": "update", "unified_diff": "-x\n+y"}}}, 1))
	for _, tc := range []struct {
		engine, id, path string
		want             []string
	}{
		{"claude", "s1", claude, []string{"/p/*b?[c].go", "/p/a.go"}},
		{"codex", "root", codex, []string{"/repo/b.go"}},
	} {
		got, err := SessionChanges(tc.engine, tc.id, tc.path)
		var paths []string
		for _, c := range got {
			paths = append(paths, c.Path)
		}
		if err != nil || !slices.Equal(paths, tc.want) {
			t.Errorf("%s: %q %v, want %q", tc.engine, paths, err, tc.want)
		}
	}
	if _, err := SessionChanges("claude", "s1", filepath.Join(dir, "gone.jsonl")); err == nil {
		t.Error("a missing record is not an error")
	}
	if _, err := SessionChanges("gemini", "g", claude); err == nil {
		t.Error("an unknown CLI is not an error")
	}
}

func TestPatchFilesFindWhatTheirPatternMatches(t *testing.T) {
	pattern := regexp.MustCompile(`\*\*\* (?:Add|Update|Delete) File: ([^\n\\]+)`)
	parts := []string{"*** ", "***", "*", "Add File: ", "Update File: ", "Delete File: ", " ", "\n", `\`, "\xff", "a/b.go", "中文.go"}
	random := rand.New(rand.NewSource(1))
	for i := 0; i < 50000; i++ {
		var b strings.Builder
		for n := random.Intn(10); n >= 0; n-- {
			b.WriteString(parts[random.Intn(len(parts))])
		}
		s := b.String()
		matches := pattern.FindAllStringSubmatch(s, -1)
		want := ""
		if len(matches) > 0 {
			want = matches[0][1]
		}
		if first, n := patchFiles(s); first != want || n != len(matches) {
			t.Fatalf("patchFiles(%q) = %q, %d; the pattern finds %q, %d", s, first, n, want, len(matches))
		}
	}
	sample := "*** Begin Patch\n*** Update File: /repo/internal/a.go\n@@ -1 +1 @@\n-x\n+y\n*** Add File: /repo/internal/b.go\n+z\n*** Delete File: /repo/internal/c.go\n"
	if allocs := testing.AllocsPerRun(100, func() {
		first, n := patchFiles(sample)
		if first != "/repo/internal/a.go" || n != 3 {
			t.Fatalf("unexpected patchFiles: %q %d", first, n)
		}
	}); allocs != 0 {
		t.Fatalf("patchFiles allocs = %v, want 0", allocs)
	}
	diffSample := "--- a/f.go\n+++ b/f.go\n@@ -1,2 +1,3 @@\n-old\n+new\n++more\n--less\n context\n"
	if allocs := testing.AllocsPerRun(100, func() {
		a, r := diffCounts(diffSample)
		if a != 2 || r != 2 {
			t.Fatalf("unexpected diffCounts: %d %d", a, r)
		}
	}); allocs != 0 {
		t.Fatalf("diffCounts allocs = %v, want 0", allocs)
	}
}

func TestDiffCounts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		diff      string
		add, rem  int
	}{
		{"empty", "", 0, 0},
		{"no-trailing-newline", "-old\n+new", 1, 1},
		{"trailing-newline", "-old\n+new\n", 1, 1},
		{"headers-ignored", "--- a/x.go\n+++ b/x.go\n@@ -1 +1 @@\n-a\n+b\n", 1, 1},
		{"double-plus-minus-body", "++body-add\n--body-rem\n+++header\n---header\n", 1, 1},
		{"blank-lines", "\n\n+a\n\n-b\n\n", 1, 1},
		{"crlf", "--- a/x.go\r\n+++ b/x.go\r\n-old\r\n+new\r\n+two\r\n", 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			add, rem := diffCounts(tc.diff)
			if add != tc.add || rem != tc.rem {
				t.Fatalf("diffCounts(%q) = %d, %d; want %d, %d", tc.diff, add, rem, tc.add, tc.rem)
			}
		})
	}
	sample := "--- a/x.go\n+++ b/x.go\n-old\n+new\n++body\n--body\n\n context"
	if allocs := testing.AllocsPerRun(100, func() { _, _ = diffCounts(sample) }); allocs != 0 {
		t.Fatalf("diffCounts allocs = %v, want 0", allocs)
	}
}
