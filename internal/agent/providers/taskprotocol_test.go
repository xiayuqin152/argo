package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func protocolFrame(t *testing.T, frame TaskFrame) string {
	t.Helper()
	frame.Version = TaskProtocolVersion
	b, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	return "```argo-task\n" + string(b) + "\n```"
}

func successfulReport() *TaskReport {
	return &TaskReport{Status: "done", Summary: "已核对限定范围", Changed: []string{}, Commits: []string{}, Verified: []VerifiedStep{{Cmd: "fixture verification", OK: true}}, Assumptions: []string{}, Blockers: []string{}}
}

// Read the copyable frames themselves, rather than rebuilding their JSON from
// TaskFrame: an example can look right while violating the real wire contract.
func taskGuidanceExamples(t *testing.T, text string) map[string]string {
	t.Helper()
	lines := strings.Split(text, "\n")
	for i := range lines {
		lines[i] = strings.TrimPrefix(lines[i], "  ") // Markdown list indentation.
	}
	examples := make(map[string]string)
	for _, text := range regexp.MustCompile("(?m)^```argo-task\n[^\n]*\n```$").FindAllString(strings.Join(lines, "\n"), -1) {
		frame, err := parseTaskFrame(text)
		if err != nil || frame == nil {
			t.Fatalf("guidance example rejected: %s: %v", text, err)
		}
		if _, duplicate := examples[frame.Kind]; duplicate {
			t.Fatalf("duplicate %s example", frame.Kind)
		}
		examples[frame.Kind] = text
	}
	for _, kind := range []string{"progress", "question", "blocked", "result"} {
		if examples[kind] == "" {
			t.Fatalf("guidance lacks a complete %s example", kind)
		}
	}
	if len(examples) != 4 {
		t.Fatalf("got %d examples, want four", len(examples))
	}
	return examples
}

func TestTaskGuidanceExamples(t *testing.T) {
	t.Parallel()
	doc, err := os.ReadFile("../../../docs/api.md")
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"new input":     TaskInput(Role{Name: "coder"}, TaskMeta{Autonomy: AutonomyFull}, "fixture only"),
		"resumed input": TaskInput(Role{Name: "coder"}, TaskMeta{Autonomy: AutonomyFull, Resume: true}, "fixture only"),
		"API docs":      string(doc),
	} {
		t.Run(name, func(t *testing.T) {
			examples := taskGuidanceExamples(t, text)
			for _, kind := range []string{"progress", "result"} {
				frame, _ := parseTaskFrame(examples[kind])
				if frame.ReportFile == "" {
					t.Fatalf("%s example does not show report_file", kind)
				}
			}
			result, _ := parseTaskFrame(examples["result"])
			if len(result.Report.Changed) != 1 || result.Report.Changed[0] != "research/report.md" {
				t.Fatal("result example must show a nonempty string path array")
			}
			if !strings.Contains(result.Report.Summary, "head/base/tree") {
				t.Fatal("result example must place revision metadata in the summary or report text")
			}
		})
	}
}

func TestTaskDuplicateResultInvalidatesRound(t *testing.T) {
	t.Parallel()
	task := TaskMeta{ProtocolVersion: 1, Status: TaskDone, Coordination: &TaskCoordination{NativeComplete: true}}
	first := TaskFrame{Version: 1, Kind: "result", Report: successfulReport()}
	appendTaskMessage(&task, first, TaskSource{Offset: 1})
	revised := TaskFrame{Version: 1, Kind: "result", Report: successfulReport()}
	revised.Report.Summary = "修订说明"
	appendTaskMessage(&task, revised, TaskSource{Offset: 2})
	if got := taskOutcome(task); got != OutcomeProtocolError || task.Report != first.Report {
		t.Fatalf("conflicting result: got %s, report %+v", got, task.Report)
	}
}

func TestTaskGuidanceRejectsInvalidFrames(t *testing.T) {
	t.Parallel()
	examples := taskGuidanceExamples(t, TaskInput(Role{}, TaskMeta{}, "fixture only"))
	question, result := examples["question"], examples["result"]
	invalid := map[string]string{
		"question with report_file":        strings.Replace(question, `"v":1`, `"v":1,"report_file":"research/report.md"`, 1),
		"blocked with report_file":         strings.Replace(examples["blocked"], `"v":1`, `"v":1,"report_file":"research/report.md"`, 1),
		"annotated changed path":           strings.Replace(result, `"changed":["research/report.md"]`, `"changed":["internal/agent/providers/taskresult.go:30：说明SHA"]`, 1),
		"changed object":                   strings.Replace(result, `"changed":["research/report.md"]`, `"changed":[{"path":"research/report.md"}]`, 1),
		"null changed":                     strings.Replace(result, `"changed":["research/report.md"]`, `"changed":null`, 1),
		"annotated artifact path":          strings.Replace(result, `"path":"research/report.md"`, `"path":"research/report.md:30：说明SHA"`, 1),
		"top-level blocking":               strings.Replace(question, `"v":1`, `"v":1,"blocking":true`, 1),
		"nonblocking question":             strings.Replace(question, `"blocking":true`, `"blocking":false`, 1),
		"missing question summary":         strings.Replace(question, `"summary":"缺少验收信息",`, "", 1),
		"status alternatives as one value": strings.Replace(result, `"status":"partial"`, `"status":"done|partial|blocked"`, 1),
		"report as array":                  "```argo-task\n" + `{"v":1,"kind":"result","report":[]}` + "\n```",
		"forged result identity":           strings.Replace(result, `"v":1`, `"v":1,"run":"forged"`, 1),
	}
	for _, field := range []string{"head", "base", "tree"} {
		invalid["top-level "+field] = strings.Replace(result, `"v":1`, `"v":1,"`+field+`":"synthetic-metadata"`, 1)
		invalid["report "+field] = strings.Replace(result, `"report":{`, `"report":{"`+field+`":"synthetic-metadata",`, 1)
	}
	for name, text := range invalid {
		t.Run(name, func(t *testing.T) {
			if frame, err := parseTaskFrame(text); err == nil || frame != nil {
				t.Fatalf("accepted invalid frame: %+v %v", frame, err)
			}
		})
	}
	for _, field := range []string{"commits", "verified", "assumptions", "blockers"} {
		t.Run("null "+field, func(t *testing.T) {
			text := strings.Replace(result, `"`+field+`":[]`, `"`+field+`":null`, 1)
			if _, err := parseTaskFrame(text); err == nil {
				t.Fatal("accepted null report array")
			}
		})
	}
}

func TestTaskGuidanceSourceIsolation(t *testing.T) {
	t.Parallel()
	result := taskGuidanceExamples(t, TaskInput(Role{}, TaskMeta{}, "fixture only"))["result"]
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			root := evidenceText(engine, "root", result)
			if parts := taskAssistantTexts(root, engine); len(parts) != 1 || parts[0].Text != result {
				t.Fatalf("root assistant example lost: %+v", parts)
			}
			child := evidenceText(engine, "child", result)
			child["parent_tool_use_id"] = "child-tool"
			for _, event := range []object{
				child,
				{"type": "result", "result": result},
				{"type": "user", "message": object{"content": []any{object{"type": "tool_result", "content": result}}}},
				{"type": "item.completed", "item": object{"type": "command_execution", "aggregated_output": result}},
				{"type": "item.completed", "item": object{"type": "reasoning", "text": result}},
			} {
				if parts := taskAssistantTexts(event, engine); len(parts) != 0 {
					t.Fatalf("non-root text published protocol: %+v", parts)
				}
			}
		})
	}
}

func TestParseTaskFrame(t *testing.T) {
	t.Parallel()
	for _, frame := range []TaskFrame{
		{Kind: "progress", Summary: "正在分析"},
		{Kind: "question", Summary: "需要验收信息", Question: &TaskQuestion{Text: "输出格式是什么？", Blocking: true}},
		{Kind: "blocked", Summary: "无权限", Blockers: []string{"缺仓库读取权限"}},
		{Kind: "result", Report: successfulReport(), Artifacts: []TaskArtifact{{Path: "notes/research.md", Label: "报告"}}},
		{Kind: "progress", Summary: "写到第 3 节", ReportFile: "notes/报告 [草稿]*.md"}, // UT-08
		{Kind: "result", Report: successfulReport(), ReportFile: "/abs/report.md"},
	} {
		text := protocolFrame(t, frame)
		got, err := parseTaskFrame(text)
		if err != nil || got == nil || got.Kind != frame.Kind {
			t.Fatalf("frame %s: %+v %v", frame.Kind, got, err)
		}
	}
	for _, text := range []string{
		"```argo-task\n{\"v\":2,\"kind\":\"progress\",\"summary\":\"x\"}\n```",
		"```argo-task\n{\"v\":1,\"kind\":\"progress\",\"summary\":\"x\",\"run\":\"forged\"}\n```",
		"```argo-task\n{\"v\":1,\"kind\":\"progress\",\"summary\":\"x\"} {}\n```",
		"```argo-task\n{\"v\":1,\"kind\":\"result\",\"report\":{\"status\":\"done\"}}\n```",
		"```argo-task\n{\"v\":1,\"kind\":\"question\",\"summary\":\"x\",\"question\":{\"text\":\"x\",\"blocking\":false}}\n```",
		"```argo-task\n{}",
		"```argo-task\n{\"v\":1,\"kind\":\"blocked\",\"summary\":\"x\",\"blockers\":[\"y\"],\"report_file\":\"r.md\"}\n```",
		"```argo-task\n{\"v\":1,\"kind\":\"progress\",\"summary\":\"x\",\"report_file\":\"../escape.md\"}\n```",
	} {
		if _, err := parseTaskFrame(text); err == nil {
			t.Errorf("accepted malformed protocol %q", text)
		}
	}
	for _, path := range []string{"../escape", "javascript:alert(1)", "data:text/html,x", "https://example.invalid/x", "file\x00.md"} {
		frame := TaskFrame{Kind: "result", Report: successfulReport(), Artifacts: []TaskArtifact{{Path: path, Label: "artifact"}}}
		if _, err := parseTaskFrame(protocolFrame(t, frame)); err == nil {
			t.Errorf("accepted unsafe artifact path %q", path)
		}
	}
	for _, text := range []string{"ordinary output", "tool example: ```argo-task\n{}\n```", "```json\n{\"status\":\"done\"}\n```"} {
		got, err := parseTaskFrame(text)
		if err != nil || got != nil {
			t.Fatalf("non-protocol output was consumed: %+v %v", got, err)
		}
	}
}

func TestTaskStreamProtocol(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			meta := TaskMeta{ID: "stream", CLI: engine, Engine: engine, Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskRunning, PID: os.Getpid(), Created: time.Now()}
			path := writeTaskFixture(t, meta, "x")
			meta, _ = ReadTask(meta.ID)
			f, err := os.Create(filepath.Join(path, "events.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			writer := &taskStreamWriter{file: f, task: meta}
			progress := protocolFrame(t, TaskFrame{Kind: "progress", Summary: "先读代码"})
			result := protocolFrame(t, TaskFrame{Kind: "result", Report: successfulReport()})
			var events []any
			if engine == "claude" {
				events = []any{
					object{"type": "user", "message": object{"content": []any{object{"type": "tool_result", "content": result}}}},
					object{"type": "assistant", "message": object{"id": "progress", "content": []any{object{"type": "text", "text": progress}}}},
					object{"type": "assistant", "message": object{"id": "result", "content": []any{object{"type": "text", "text": result}}}},
					object{"type": "result", "is_error": false, "result": result},
				}
			} else {
				events = []any{
					object{"type": "item.completed", "item": object{"type": "command_execution", "aggregated_output": result}},
					object{"type": "item.completed", "item": object{"type": "agent_message", "id": "progress", "text": progress}},
					object{"type": "item.completed", "item": object{"type": "agent_message", "id": "result", "text": result}},
					object{"type": "turn.completed"},
				}
			}
			raw := jsonLines(t, events...)
			// Split within JSON strings and fences: partial writes cannot publish.
			for i := 0; i < len(raw); i += 7 {
				if _, err := writer.Write([]byte(raw[i:min(i+7, len(raw))])); err != nil {
					t.Fatal(err)
				}
			}
			got, _ := ReadTask(meta.ID)
			if got.Report == nil || got.Coordination.Progress == nil || len(got.Coordination.Messages) != 1 || got.Outcome != OutcomeRunning {
				t.Fatalf("stream state: %+v", got)
			}
			if b, _ := os.ReadFile(filepath.Join(path, "events.jsonl")); string(b) != raw {
				t.Fatal("raw output changed")
			}
			got.Status = TaskDone
			if taskOutcome(got) != OutcomeReportedDone {
				t.Fatalf("valid result not ready for review: %+v", got)
			}
		})
	}
}

func TestTaskQuestionAnswerAndAck(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	rec := filepath.Join(dir, "rec")
	question := protocolFrame(t, TaskFrame{Kind: "question", Summary: "缺验收信息", Question: &TaskQuestion{Text: "目标输出格式？", Blocking: true}})
	fakeCLI(t, filepath.Join(dir, "claude"), rec, jsonLines(t, claudeStream(question, false)...), "", "", 0)
	runner := testRunner(t, dir)
	parent := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "claude", Autonomy: AutonomyReadonly, Name: "current-round", Run: "lead", Workdir: dir, Prompt: "read"}, runner))
	if parent.Outcome != OutcomeBlocked || len(parent.Coordination.Messages) != 1 {
		t.Fatalf("question not surfaced: %+v", parent)
	}
	message := parent.Coordination.Messages[0]
	if _, err := SendTask(parent.ID, "unrelated instruction", runner); err == nil {
		t.Fatal("send bypassed pending question")
	}
	if _, err := AckTask(parent.ID, message.ID, "other"); err == nil {
		t.Fatal("wrong run acked question")
	}
	if _, err := AckTask(parent.ID, "another-task:r0:1", "lead"); err == nil {
		t.Fatal("cross-task ack accepted")
	}
	if _, err := AckTask(parent.ID, parent.ID+":r0:999", "lead"); err == nil {
		t.Fatal("future ack accepted")
	}
	for range 2 {
		if _, err := AckTask(parent.ID, message.ID, "lead"); err != nil {
			t.Fatal(err)
		}
	}
	acked, _ := ReadTask(parent.ID)
	if acked.Outcome != OutcomeBlocked || acked.Coordination.AckedThrough != message.Seq {
		t.Fatal("ack changed work acceptance")
	}
	result := protocolFrame(t, TaskFrame{Kind: "result", Report: successfulReport()})
	fakeCLI(t, filepath.Join(dir, "claude"), rec, jsonLines(t, claudeStream(result, false)...), "", "", 0)
	if _, err := AnswerTask(parent.ID, "wrong question", "JSON", "lead", runner); err == nil {
		t.Fatal("wrong question accepted")
	}
	var wg sync.WaitGroup
	results := make(chan TaskMeta, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if next, err := AnswerTask(parent.ID, message.ID, "JSON", "lead", runner); err == nil {
				results <- next
			}
		}()
	}
	wg.Wait()
	close(results)
	var children []TaskMeta
	for next := range results {
		children = append(children, next)
		got, err := waitTask(next.ID, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = syscall.Wait4(next.RunnerPID, nil, 0, nil)
		if got.Name != parent.Name || got.SessionID != parent.SessionID || got.InReplyTo != message.ID || got.TaskID != parent.TaskID || got.Outcome != OutcomeReportedDone {
			t.Fatalf("answer continuation: %+v", got)
		}
	}
	if len(children) != 1 {
		t.Fatalf("answer created %d successors", len(children))
	}
}

func TestWaitTaskResultsAttention(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	q := TaskMessage{TaskFrame: TaskFrame{Version: 1, Kind: "question", Summary: "need input", Question: &TaskQuestion{Text: "format?", Blocking: true}}, ID: "blocked:r0:1", Seq: 1}
	writeTaskFixture(t, TaskMeta{ID: "blocked", Engine: "claude", CLI: "claude", Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskRunning, PID: os.Getpid(), Created: time.Now(), Coordination: &TaskCoordination{Sequence: 1, Messages: []TaskMessage{q}}}, "x")
	writeTaskFixture(t, TaskMeta{ID: "long", Engine: "claude", CLI: "claude", Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskRunning, PID: os.Getpid(), Created: time.Now()}, "y")
	tasks, err := WaitTaskResults([]string{"blocked", "long"}, time.Second)
	if err != nil || len(tasks) != 2 || tasks[0].Outcome != OutcomeBlocked || tasks[1].Status != TaskRunning {
		t.Fatalf("blocked multi-wait: %+v %v", tasks, err)
	}
	if _, err := WaitTasks([]string{"blocked", "long"}, 20*time.Millisecond); err != ErrWaitTimeout {
		t.Fatalf("process-only wait changed: %v", err)
	}
}

func TestTaskOutcomeValidation(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name   string
		change func(*TaskMeta)
		want   string
	}{
		{"valid", func(*TaskMeta) {}, OutcomeReportedDone},
		{"no verification", func(t *TaskMeta) { t.Report.Verified = []VerifiedStep{} }, OutcomePartial},
		{"verification failed", func(t *TaskMeta) { t.Report.Verified[0].OK = false }, OutcomePartial},
		{"blocked", func(t *TaskMeta) { t.Report.Status = "blocked" }, OutcomeBlocked},
		{"missing", func(t *TaskMeta) { t.Report = nil }, OutcomeUnreported},
		{"no native terminal", func(t *TaskMeta) { t.Coordination.NativeComplete = false }, OutcomeUnreported},
		{"protocol error", func(t *TaskMeta) { t.Coordination.Error = "invalid frame" }, OutcomeProtocolError},
		{"fatal beats report", func(t *TaskMeta) { t.Status = TaskFailed }, OutcomeFailed},
		{"cancellation beats report", func(t *TaskMeta) { t.Status = TaskCancelled }, OutcomeCancelled},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			meta := TaskMeta{ProtocolVersion: 1, Status: TaskDone, Report: successfulReport(), Coordination: &TaskCoordination{NativeComplete: true}}
			scenario.change(&meta)
			if got := taskOutcome(meta); got != scenario.want {
				t.Fatalf("got %s want %s", got, scenario.want)
			}
		})
	}
	// A markup-looking label stays data; it is not a URL or execution hook.
	frame := TaskFrame{Kind: "result", Report: successfulReport(), Artifacts: []TaskArtifact{{Path: "notes.md", Label: "<img src=x onerror=alert(1)>"}}}
	if got, err := parseTaskFrame(protocolFrame(t, frame)); err != nil || !strings.HasPrefix(got.Artifacts[0].Label, "<img") {
		t.Fatalf("label data: %+v %v", got, err)
	}
}

func TestTaskCoordinationBounds(t *testing.T) {
	t.Parallel()
	meta := TaskMeta{ID: "bounded", ProtocolVersion: 1, Status: TaskRunning}
	appendTaskMessage(&meta, TaskFrame{Version: 1, Kind: "progress", Summary: "retained"}, TaskSource{Offset: 1})
	appendTaskMessage(&meta, TaskFrame{Version: 1, Kind: "progress", Summary: "large native identity"}, TaskSource{Offset: 2, NativeID: strings.Repeat("x", maxTaskMeta)})
	if meta.Coordination.Error == "" || meta.Coordination.Progress.Summary != "retained" {
		t.Fatal("oversized progress metadata was accepted or lost the previous snapshot")
	}
	meta = TaskMeta{ID: "bounded", ProtocolVersion: 1, Status: TaskRunning}
	for i := range maxTaskMessages + 1 {
		appendTaskMessage(&meta, TaskFrame{Version: 1, Kind: "error", Summary: "native error"}, TaskSource{Offset: int64(i)})
	}
	if len(meta.Coordination.Messages) != maxTaskMessages || meta.Coordination.Error == "" {
		t.Fatal("important message limit evicted old data or failed silently")
	}
	if _, err := parseTaskFrame("```argo-task\n" + strings.Repeat("x", maxTaskFrame) + "\n```"); err == nil {
		t.Fatal("oversized wire frame accepted")
	}
}

// UT-08: the last report_file stays on the execution, also when a later
// frame does not name one and when the round ends without a result.
func TestTaskReportFileIsKept(t *testing.T) {
	t.Parallel()
	meta := TaskMeta{ID: "r", Attempts: 0}
	for i, frame := range []TaskFrame{
		{Version: 1, Kind: "progress", Summary: "a", ReportFile: "notes/a.md"},
		{Version: 1, Kind: "progress", Summary: "b"},
	} {
		appendTaskMessage(&meta, frame, TaskSource{Offset: int64(i)})
	}
	if meta.ReportFile != "notes/a.md" {
		t.Fatalf("report file: %q", meta.ReportFile)
	}
	appendTaskMessage(&meta, TaskFrame{Version: 1, Kind: "result", Report: successfulReport(), ReportFile: "notes/final.md"}, TaskSource{Offset: 9})
	if meta.ReportFile != "notes/final.md" || meta.Report == nil {
		t.Fatalf("result: %q %+v", meta.ReportFile, meta.Report)
	}
}

// FT20-05: what an execution waits on, from this round's frames only.
func TestTaskAsk(t *testing.T) {
	t.Parallel()
	msg := func(kind string, retry int, f func(*TaskMessage)) TaskMessage {
		m := TaskMessage{TaskFrame: TaskFrame{Kind: kind}, Source: TaskSource{Retry: retry}}
		f(&m)
		return m
	}
	q := msg("question", 0, func(m *TaskMessage) { m.Question = &TaskQuestion{Text: "选哪个？", Blocking: true} })
	b := msg("blocked", 0, func(m *TaskMessage) { m.Blockers = []string{"缺权限", "缺 fixture"} })
	old := msg("question", 0, func(m *TaskMessage) { m.Question = &TaskQuestion{Text: "旧一代", Blocking: true} })
	for _, c := range []struct {
		t    TaskMeta
		want string
	}{
		{TaskMeta{Coordination: &TaskCoordination{Messages: []TaskMessage{b, q}}}, "选哪个？"},
		{TaskMeta{Coordination: &TaskCoordination{Messages: []TaskMessage{b}}}, "缺权限；缺 fixture"},
		{TaskMeta{Attempts: 1, Coordination: &TaskCoordination{Messages: []TaskMessage{old}}}, ""},
		{TaskMeta{Attempts: 1, Coordination: &TaskCoordination{Messages: []TaskMessage{b}}}, ""}, // blockers of an earlier retry
		{TaskMeta{Report: &TaskReport{Status: "blocked", Summary: "做不下去"}}, "做不下去"},
		{TaskMeta{Report: &TaskReport{Status: "blocked", Blockers: []string{"x"}}}, "x"},
		{TaskMeta{Report: &TaskReport{Status: "done", Summary: "好了"}}, ""},
	} {
		if got := TaskAsk(c.t); got != c.want {
			t.Errorf("%+v: %q, want %q", c.t, got, c.want)
		}
	}
}

// BG64-01: which tasks wait on the user, by the page's rule.
func TestTaskWaitsOnUser(t *testing.T) {
	t.Parallel()
	asks := &TaskCoordination{Messages: []TaskMessage{{TaskFrame: TaskFrame{Kind: "question", Question: &TaskQuestion{Text: "Q", Blocking: true}}}}}
	base := TaskMeta{Status: TaskDone, Outcome: OutcomeBlocked, Coordination: asks}
	for _, c := range []struct {
		change func(*TaskMeta)
		want   bool
	}{
		{func(*TaskMeta) {}, true},
		{func(t *TaskMeta) { t.Run = "lead" }, false},
		{func(t *TaskMeta) { t.Status = TaskRunning }, false},
		{func(t *TaskMeta) { t.AutoPending = true }, false},
		{func(t *TaskMeta) { t.AutoNext = "t2" }, false},
		{func(t *TaskMeta) { t.Coordination = nil }, false},
		{func(t *TaskMeta) { t.Status, t.Outcome = TaskQueued, OutcomeBlocked }, false}, // a dependency block
	} {
		m := base
		c.change(&m)
		if got := TaskWaitsOnUser(m); got != c.want {
			t.Errorf("%+v: %v", m, got)
		}
	}
}

func TestParseTaskFrame64KiBBoundary(t *testing.T) {
	t.Parallel()
	// A real frame larger than the old 8 KiB limit still decodes.
	big := "```argo-task\n" + `{"v":1,"kind":"progress","summary":"` + strings.Repeat("x", 20<<10) + `"}` + "\n```"
	frame, err := parseTaskFrame(big)
	if err != nil || frame == nil || frame.Kind != "progress" || len(frame.Summary) != 20<<10 {
		t.Fatalf("20 KiB frame: %+v %v", frame, err)
	}
	tooBig := "```argo-task\n" + `{"v":1,"kind":"progress","summary":"` + strings.Repeat("x", 64<<10) + `"}` + "\n```"
	if _, err := parseTaskFrame(tooBig); err == nil || !strings.Contains(err.Error(), "exceeds 64 KiB") {
		t.Fatalf("oversized frame: %v", err)
	}
}

func TestParseTaskFrameRepairsIllegalStringEscapes(t *testing.T) {
	t.Parallel()
	text := "```argo-task\n" + `{"v":1,"kind":"progress","summary":"正则 \d+ 与 \x41 和 \q"}` + "\n```"
	frame, err := parseTaskFrame(text)
	if err != nil || frame == nil {
		t.Fatalf("repaired frame rejected: %+v %v", frame, err)
	}
	if want := `正则 \d+ 与 A 和 \q`; frame.Summary != want {
		t.Fatalf("summary = %q, want %q", frame.Summary, want)
	}
	// Valid JSON escapes stay intact, including escaped quote/backslash pairs.
	valid := protocolFrame(t, TaskFrame{Kind: "progress", Summary: "a\nb\t\"c\"\\d"})
	if got, err := parseTaskFrame(valid); err != nil || got == nil || got.Summary != "a\nb\t\"c\"\\d" {
		t.Fatalf("valid escapes changed: %+v %v", got, err)
	}
	// Repair still goes through the full strict schema checks.
	unknown := "```argo-task\n" + `{"v":1,"kind":"progress","summary":"\d","run":"forged"}` + "\n```"
	if _, err := parseTaskFrame(unknown); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("repaired unknown field accepted: %v", err)
	}
	// Illegal escapes outside string literals are never rewritten.
	outside := "```argo-task\n" + `{"v":1\,"kind":"progress","summary":"x"}` + "\n```"
	if _, err := parseTaskFrame(outside); err == nil {
		t.Fatal("accepted illegal escape outside string")
	}
	// strictJSON itself stays strict for other callers such as taskinbox.
	var target map[string]any
	if err := strictJSON(`{"a":"\d"}`, &target); err == nil {
		t.Fatal("strictJSON accepted illegal escape")
	}
}

func TestParseTaskFrameTrailingBraceTolerance(t *testing.T) {
	t.Parallel()
	base := `{"v":1,"kind":"blocked","summary":"x","blockers":["y"]}`
	for _, suffix := range []string{"", "}", "}}", " \n}}", "}} "} {
		text := "```argo-task\n" + base + suffix + "\n```"
		frame, err := parseTaskFrame(text)
		if err != nil || frame == nil || frame.Kind != "blocked" {
			t.Fatalf("suffix %q rejected: %+v %v", suffix, frame, err)
		}
	}
	// Illegal escapes combine with the narrow trailing-brace tolerance.
	both := "```argo-task\n" + `{"v":1,"kind":"progress","summary":"\d"}}` + "\n```"
	if frame, err := parseTaskFrame(both); err != nil || frame == nil || frame.Summary != `\d` {
		t.Fatalf("repair + trailing braces rejected: %+v %v", frame, err)
	}
	for suffix, wantErr := range map[string]string{
		"}}}":       "多出 3 个",
		"{}":        "多余内容",
		" {}":       "多余内容",
		"} {}":      "多余内容",
		" extra":    "多余内容",
		"}}trailer": "多余内容",
	} {
		text := "```argo-task\n" + base + suffix + "\n```"
		if frame, err := parseTaskFrame(text); err == nil || frame != nil || !strings.Contains(err.Error(), wantErr) {
			t.Fatalf("suffix %q: frame=%+v err=%v, want %q", suffix, frame, err, wantErr)
		}
	}
	// Tail tolerance only applies after the object passes schema validation.
	invalid := "```argo-task\n" + `{"v":1,"kind":"progress"}}` + "\n```"
	if frame, err := parseTaskFrame(invalid); err == nil || frame != nil || !strings.Contains(err.Error(), "summary is required") {
		t.Fatalf("invalid frame with extra braces: %+v %v", frame, err)
	}
}
