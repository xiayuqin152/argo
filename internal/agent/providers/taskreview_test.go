package providers

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"loom/internal/control"
)

// UT-09: review notes are copied when recorded and go once with the next
// send; a copy changed in between is refused instead of sent.
func TestTaskReviewNotesGoWithTheNextSendOnce(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	rec := filepath.Join(dir, "rec")
	fakeCLI(t, filepath.Join(dir, "claude"), rec, jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	runner := testRunner(t, dir)
	first := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "claude", Workdir: dir, Autonomy: AutonomyReadonly, Prompt: "做事"}, runner))

	var ce *control.Error
	for _, c := range []ReviewChange{{State: "approved"}, {State: ReviewAccepted, Head: "HEAD"}} {
		if _, err := SetTaskReview(first.ID, c); !errors.As(err, &ce) || ce.Code != control.CodeUsage {
			t.Fatalf("%+v: %v", c, err)
		}
	}
	notes := filepath.Join(dir, "notes.md")
	os.WriteFile(notes, []byte("第 2 节的测试漏了边界\n"), 0600)
	r, err := SetTaskReview(first.ID, ReviewChange{State: ReviewChanges, Notes: notes})
	if err != nil || r.State != ReviewChanges || r.Notes == nil || len(r.Notes.SHA256) != 64 {
		t.Fatalf("review: %+v %v", r, err)
	}
	os.WriteFile(notes, []byte("后来改的\n"), 0600) // the copy is what gets sent

	second := tasker{t}.await(SendTask(first.ID, "按审查意见改", runner))
	if in := recorded(t, rec, "stdin", 1); !strings.Contains(in, "第 2 节的测试漏了边界") || strings.Contains(in, "后来改的") || !strings.Contains(in, "按审查意见改") {
		t.Fatalf("second round input:\n%s", in)
	}
	if r := checkReviewAttachment(t, first.ID, second.ID); r.State != ReviewChanges {
		t.Fatalf("after send: %+v", r)
	}
	latest := tasker{t}.await(SendTask(second.ID, "再跑一遍", runner))
	if in := recorded(t, rec, "stdin", 2); strings.Contains(in, "第 2 节") {
		t.Fatalf("notes sent twice:\n%s", in)
	}

	// New notes whose copy is changed before the send are refused.
	if _, err := SetTaskReview(latest.ID, ReviewChange{State: ReviewChanges, Notes: notes}); err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(mustTaskDir(t, first.ID), "review-notes.md")
	writeReviewFile(t, copyPath, []byte("被改过\n"))
	if _, err := SendTask(latest.ID, "x", runner); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("tampered notes: %v", err)
	}
	// Even a matching digest must not turn the private copy into a link.
	if err := os.Remove(copyPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(notes, copyPath); err != nil {
		t.Fatal(err)
	}
	if next, err := SendTask(latest.ID, "x", runner); err == nil || next.ID != "" {
		t.Fatalf("followed a substituted copy: %s, %v", next.ID, err)
	}
}

const reviewNoteBody = "补上空输入测试"

func writeReviewFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func checkReviewAttachment(t *testing.T, family, want string) *TaskReview {
	t.Helper()
	r, err := ReadTaskReview(family)
	if err != nil || r == nil || r.Notes == nil {
		t.Fatalf("review of %s: %+v, %v", family, r, err)
	}
	if r.Notes.Attached != want {
		t.Fatalf("review of %s attached to %q, want %q", family, r.Notes.Attached, want)
	}
	return r
}

func taskWithReviewNotes(t *testing.T, question bool) (TaskMeta, ReviewChange, string) {
	t.Helper()
	dir := taskTestEnvironment(t)
	rec := filepath.Join(dir, "rec")
	fakeCLI(t, filepath.Join(dir, "claude"), rec, jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	first := TaskMeta{ID: "first", CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly,
		SessionID: "session", Workdir: dir, Status: TaskDone, Created: time.Now()}
	if question {
		first.Coordination = &TaskCoordination{Sequence: 1, Messages: []TaskMessage{{
			ID: "first:r0:1", Seq: 1, TaskFrame: TaskFrame{Version: 1, Kind: "question",
				Question: &TaskQuestion{Text: "格式？", Blocking: true}},
		}}}
	}
	writeTaskFixture(t, first, "做事")
	change := ReviewChange{State: ReviewChanges, Notes: filepath.Join(dir, "notes.md")}
	writeReviewFile(t, change.Notes, []byte(reviewNoteBody))
	if _, err := SetTaskReview(first.ID, change); err != nil {
		t.Fatal(err)
	}
	return first, change, rec
}

func TestTaskReviewNotesRecoverFailedAttachment(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, op := range []string{"send", "answer"} {
		t.Run(op, func(t *testing.T) {
			first, change, rec := taskWithReviewNotes(t, op == "answer")
			runner := testRunner(t, first.Workdir)

			// Keep the review readable and fail only the post-send write.
			tmp := filepath.Join(mustTaskDir(t, first.ID), "review.json.tmp")
			if err := os.Mkdir(tmp, 0700); err != nil {
				t.Fatal(err)
			}
			var second TaskMeta
			var err error
			if op == "answer" {
				second, err = AnswerTask(first.ID, "first:r0:1", "JSON", "", runner)
			} else {
				second, err = SendTask(first.ID, "JSON", runner)
			}
			awaitWriteFailure := func(next TaskMeta, err error) TaskMeta {
				t.Helper()
				if err == nil || !strings.Contains(err.Error(), tmp) || next.ID == "" || !strings.Contains(err.Error(), next.ID) {
					t.Fatalf("expected review write failure after creating successor, got %+v, %v", next, err)
				}
				return tasker{t}.await(next, nil)
			}
			latest := awaitWriteFailure(second, err)
			if in := recorded(t, rec, "stdin", 0); strings.Count(in, reviewNoteBody) != 1 || !strings.Contains(in, "\n---\nJSON") {
				t.Fatalf("first delivery missing: %s", in)
			}
			if op == "answer" {
				// Another continuation while the record is still unwritable.
				latest = awaitWriteFailure(SendTask(second.ID, "再检查一次", runner))
				if in := recorded(t, rec, "stdin", 1); strings.Contains(in, reviewNoteBody) || !strings.Contains(in, "再检查一次") {
					t.Fatalf("review notes sent twice after %s", op)
				}
			}
			if err := os.Remove(tmp); err != nil {
				t.Fatal(err)
			}
			if op == "send" {
				// Without readable evidence, do not launch a duplicate.
				prompt := filepath.Join(mustTaskDir(t, second.ID), "prompt.md")
				if err := os.Rename(prompt, prompt+".saved"); err != nil {
					t.Fatal(err)
				}
				if next, err := SendTask(second.ID, "继续", runner); err == nil || next.ID != "" || !strings.Contains(err.Error(), second.ID) {
					t.Fatalf("unreadable history: %s, %v", next.ID, err)
				}
				if err := os.Rename(prompt+".saved", prompt); err != nil {
					t.Fatal(err)
				}
				// --again may branch from an older execution. The carrier is
				// still part of the family even when it is not a Prev ancestor.
				latest = tasker{t}.await(AgainTask(first.ID, TaskSpec{}, runner))
			}
			if _, err := SetTaskReview(latest.ID, ReviewChange{State: ReviewPending}); err != nil {
				t.Fatal(err)
			}
			continued := tasker{t}.await(SendTask(latest.ID, "继续检查", runner))
			if in := recorded(t, rec, "stdin", 2); strings.Contains(in, reviewNoteBody) || !strings.Contains(in, "继续检查") {
				t.Fatalf("review notes sent twice after %s", op)
			}
			if r := checkReviewAttachment(t, first.ID, second.ID); r.State != ReviewPending {
				t.Fatalf("state lost on recovery: %+v", r)
			}

			// Explicitly submitting the same file again is a new review.
			if _, err := SetTaskReview(first.ID, change); err != nil {
				t.Fatal(err)
			}
			tasker{t}.await(SendTask(continued.ID, "重新检查", runner))
			if in := recorded(t, rec, "stdin", 3); strings.Count(in, reviewNoteBody) != 1 {
				t.Fatalf("new review missing: %s", in)
			}
		})
	}
}

func TestTaskReviewNotesRemainPendingWhenRunnerCannotStart(t *testing.T) {
	if isolate(t) {
		return
	}
	first, _, rec := taskWithReviewNotes(t, false)
	failed, err := SendTask(first.ID, "尝试", filepath.Join(first.Workdir, "missing-runner"))
	if !errors.Is(err, os.ErrNotExist) || failed.ID == "" {
		t.Fatalf("expected runner launch failure, got %+v, %v", failed, err)
	}
	// The same launch failure can happen in the immediate queue drain.
	// In this case StartTaskSpec returns the failed record without an error.
	usage := readTaskUsage
	readTaskUsage = func(context.Context) (TaskUsage, error) {
		readTaskUsage = usage
		return TaskUsage{CPU: 100}, nil
	}
	failed, err = SendTask(failed.ID, "排队重试", filepath.Join(first.Workdir, "missing-runner"))
	if err != nil || failed.Status != TaskFailed || failed.RunnerPID != 0 || failed.Dispatched == nil {
		t.Fatalf("expected failed dispatch in queue drain, got %+v, %v", failed, err)
	}
	next := tasker{t}.await(SendTask(failed.ID, "重试", testRunner(t, first.Workdir)))
	if in := recorded(t, rec, "stdin", 0); !strings.Contains(in, reviewNoteBody) {
		t.Fatal("runner launch failure consumed pending review notes")
	}
	checkReviewAttachment(t, first.ID, next.ID)
}

func TestTaskReviewNotesDelayedDispatchFailure(t *testing.T) {
	if isolate(t) {
		return
	}
	first, _, rec := taskWithReviewNotes(t, false)
	writeTaskConfig(t, `{"tasks":{"limit":1}}`)
	holder := TaskMeta{ID: "holder", Status: TaskRunning, CLI: "codex", Engine: "codex", Autonomy: AutonomyReadonly,
		Workdir: t.TempDir(), RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid()), Created: time.Now()}
	writeTaskFixture(t, holder, "占用名额")
	queued, err := SendTask(first.ID, "排队", filepath.Join(first.Workdir, "missing-runner"))
	if err != nil || queued.Status != TaskQueued {
		t.Fatalf("expected queued send: %+v, %v", queued, err)
	}
	checkReviewAttachment(t, first.ID, queued.ID)
	holder.Status = TaskDone
	writeTaskFixture(t, holder, "已结束")
	if err := DrainQueue(); err != nil {
		t.Fatal(err)
	}
	if failed, err := ReadTask(queued.ID); err != nil || failed.Status != TaskFailed || failed.RunnerPID != 0 {
		t.Fatalf("expected failed dispatch: %+v, %v", failed, err)
	}
	next := tasker{t}.await(SendTask(queued.ID, "重试", testRunner(t, first.Workdir)))
	if !strings.Contains(recorded(t, rec, "stdin", 0), reviewNoteBody) {
		t.Fatal("delayed runner launch failure consumed pending review notes")
	}
	checkReviewAttachment(t, first.ID, next.ID)
}

func TestTaskReviewNotesRecoverUnlaunchedAnswer(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, terminal := range []string{TaskCancelled, TaskCrashed} {
		t.Run(terminal, func(t *testing.T) {
			first, _, rec := taskWithReviewNotes(t, true)
			runner := testRunner(t, first.Workdir)
			writeTaskConfig(t, `{"tasks":{"limit":1}}`)
			holder := TaskMeta{ID: "holder", Status: TaskRunning, CLI: "codex", Engine: "codex", Autonomy: AutonomyReadonly,
				Workdir: t.TempDir(), RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid()), Created: time.Now()}
			writeTaskFixture(t, holder, "占用名额")
			queued, err := AnswerTask(first.ID, "first:r0:1", "JSON", "", runner)
			if err != nil || queued.Status != TaskQueued {
				t.Fatalf("queue answer: %+v, %v", queued, err)
			}
			checkReviewAttachment(t, first.ID, queued.ID)
			if terminal == TaskCancelled {
				done := make(chan error, 2)
				go func() { done <- StopTask(queued.ID) }()
				go func() { done <- DrainQueue() }()
				for range 2 {
					if err := <-done; err != nil {
						t.Fatal(err)
					}
				}
				if err := DrainQueue(); err != nil {
					t.Fatal(err)
				}
			} else {
				// Recreate the dispatch record left if the creator exits before
				// spawning a runner, with the startup deadline already elapsed.
				if _, err := updateTask(queued.ID, func(cur *TaskMeta) bool {
					dispatched := time.Now().Add(-StartTimeout - time.Second)
					cur.Status, cur.Dispatched = TaskStarting, &dispatched
					return true
				}); err != nil {
					t.Fatal(err)
				}
			}
			stopped, err := RefreshTask(queued.ID)
			if err != nil || stopped.Status != terminal || stopped.RunnerPID != 0 || stopped.Started != nil {
				t.Fatalf("unlaunched answer: %+v, %v", stopped, err)
			}
			if _, err := os.Stat(filepath.Join(rec, "stdin-0")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("queued answer produced an input: %v", err)
			}
			holder.Status = TaskDone
			writeTaskFixture(t, holder, "已结束")
			other := first
			other.ID, other.Coordination = "other-family", nil
			writeTaskFixture(t, other, "another family using the same session")
			tasker{t}.await(SendTask(other.ID, "独立执行", runner))
			if n := strings.Count(recorded(t, rec, "stdin", 0), reviewNoteBody); n != 0 {
				t.Fatalf("other family received %d copies of the notes", n)
			}
			resumed := tasker{t}.await(SendTask(queued.ID, "重试", runner))
			if n := strings.Count(recorded(t, rec, "stdin", 1), reviewNoteBody); n != 1 {
				t.Fatalf("resumed answer received %d copies of the notes, want 1", n)
			}
			checkReviewAttachment(t, first.ID, resumed.ID)
		})
	}
}

func TestTaskReviewNotesWaitForManualContinuation(t *testing.T) {
	if isolate(t) {
		return
	}
	first, _, rec := taskWithReviewNotes(t, false)
	runner := testRunner(t, first.Workdir)
	if _, err := updateTask(first.ID, func(cur *TaskMeta) bool {
		cur.Executable, cur.AutoLimit, cur.AutoContinue, cur.AutoPending = runner, 1, 1, true
		return true
	}); err != nil {
		t.Fatal(err)
	}
	autoContinueTask(first.ID)
	parent, err := ReadTask(first.ID)
	if err != nil || parent.AutoNext == "" {
		t.Fatalf("automatic continuation: %v, %s", err, parent.AutoError)
	}
	tasker{t}.await(ReadTask(parent.AutoNext))
	again := tasker{t}.await(AgainTask(first.ID, TaskSpec{}, runner))
	// At the provider boundary a pending review can itself be the prompt.
	manual := tasker{t}.await(SendTask(again.ID, "", runner))
	for i := 0; i < 3; i++ {
		if strings.Contains(recorded(t, rec, "stdin", i), reviewNoteBody) != (i == 2) {
			t.Fatalf("wrong delivery in continuation %d", i)
		}
	}
	checkReviewAttachment(t, first.ID, manual.ID)
}

func TestTaskReviewNotesFailedReplacement(t *testing.T) {
	if isolate(t) {
		return
	}
	first, change, rec := taskWithReviewNotes(t, false)
	tmp := filepath.Join(mustTaskDir(t, first.ID), "review.json.tmp")
	if err := os.Mkdir(tmp, 0700); err != nil {
		t.Fatal(err)
	}
	writeReviewFile(t, change.Notes, []byte("替换意见"))
	if _, err := SetTaskReview(first.ID, change); err == nil {
		t.Fatal("expected review replacement to fail")
	}
	if err := os.Remove(tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(change.Notes, tmp); err != nil {
		t.Fatal(err)
	}
	next, err := SendTask(first.ID, "按原意见改", testRunner(t, first.Workdir))
	if err != nil {
		t.Fatalf("failed replacement broke pending notes: %v", err)
	}
	tasker{t}.await(next, nil)
	if in := recorded(t, rec, "stdin", 0); !strings.Contains(in, reviewNoteBody) || strings.Contains(in, "替换意见") {
		t.Fatalf("wrong notes after failed replacement: %s", in)
	}
	if b, err := os.ReadFile(change.Notes); err != nil || string(b) != "替换意见" {
		t.Fatalf("writing through a linked review temp file changed the source: %q, %v", b, err)
	}
}

func TestTaskReviewNotesRecoverInterruptedReplacement(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, phase := range []string{"staged", "copied", "first-copy"} {
		t.Run(phase, func(t *testing.T) {
			first, change, rec := taskWithReviewNotes(t, false)
			root := mustTaskDir(t, first.ID)
			reviewPath := filepath.Join(root, "review.json")
			const replacement = "中断期间提交的替换意见"
			notes := &TaskReviewNotes{Source: change.Notes, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(replacement)))}
			staged := taskReviewFile{TaskReview: TaskReview{State: ReviewChanges, Notes: notes, At: time.Now().UTC()}}
			b, err := json.Marshal(staged)
			if err != nil {
				t.Fatal(err)
			}
			if phase == "first-copy" {
				if err := os.Remove(reviewPath); err != nil {
					t.Fatal(err)
				}
			}
			writeReviewFile(t, reviewPath+".tmp", b)
			want, absent := reviewNoteBody, replacement
			if phase != "staged" {
				writeReviewFile(t, reviewNotesPath(reviewPath), []byte(replacement))
				want, absent = replacement, reviewNoteBody
			}
			if phase == "copied" {
				// A later metadata-only update must preserve the recovered notes.
				r, err := SetTaskReview(first.ID, ReviewChange{State: ReviewPending})
				if err != nil || r.Notes == nil || r.Notes.SHA256 != notes.SHA256 {
					t.Fatalf("state change lost the interrupted replacement: %+v, %v", r, err)
				}
			}
			runner := testRunner(t, first.Workdir)
			next := tasker{t}.await(SendTask(first.ID, "继续", runner))
			if in := recorded(t, rec, "stdin", 0); strings.Count(in, want) != 1 || strings.Contains(in, absent) {
				t.Fatalf("wrong review delivered after %s: %s", phase, in)
			}
			checkReviewAttachment(t, first.ID, next.ID)
			tasker{t}.await(SendTask(next.ID, "再检查", runner))
			if in := recorded(t, rec, "stdin", 1); strings.Contains(in, want) || strings.Contains(in, absent) {
				t.Fatalf("replayed review after %s: %s", phase, in)
			}
		})
	}
}

func TestTaskReviewNotesConcurrentChange(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("resubmit=%t", replace), func(t *testing.T) {
			first, change, rec := taskWithReviewNotes(t, false)
			runner := testRunner(t, first.Workdir)
			// Hold admission after selecting the prompt, before publishing the
			// successor. A concurrent review can now update the family record.
			ready, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			wait := sync.OnceFunc(func() { close(ready); <-resume })
			usage := readTaskUsage
			readTaskUsage = func(ctx context.Context) (TaskUsage, error) { wait(); return usage(ctx) }
			var next TaskMeta
			var sendErr error
			go func() {
				next, sendErr = SendTask(first.ID, "修改", runner)
				close(done)
			}()
			select {
			case <-ready:
			case <-done:
				t.Fatalf("send did not reach admission: %v", sendErr)
			}
			change.State = ReviewPending
			if !replace {
				change.Notes = ""
			}
			_, err := SetTaskReview(first.ID, change)
			close(resume)
			<-done
			tasker{t}.await(next, sendErr)
			if err != nil {
				t.Fatal(err)
			}
			want := next.ID
			if replace {
				want = ""
			}
			if r := checkReviewAttachment(t, first.ID, want); r.State != ReviewPending {
				t.Fatalf("concurrent review lost: %+v", r)
			}
			tasker{t}.await(SendTask(next.ID, "再检查", runner))
			if !strings.Contains(recorded(t, rec, "stdin", 0), reviewNoteBody) ||
				strings.Contains(recorded(t, rec, "stdin", 1), reviewNoteBody) != replace {
				t.Fatal("only a new submission should be sent again")
			}
		})
	}
}

func TestTaskReviewNotesFileAndLineEndings(t *testing.T) {
	if isolate(t) {
		return
	}
	first, change, rec := taskWithReviewNotes(t, false)
	t.Chdir(first.Workdir)
	writeReviewFile(t, change.Notes, []byte(strings.Repeat("x", maxReviewNotes)))
	if _, err := SetTaskReview(first.ID, change); err != nil {
		t.Fatalf("notes of exactly 1 MiB: %v", err)
	}
	const body = "  首行\r\n第二行\n\n---\n尾行  \r\n"
	const text = "按意见改\n保留换行\n"
	const name = "审查 意见\n第二行.md"
	writeReviewFile(t, change.Notes, []byte(body))
	if err := os.Symlink(change.Notes, name); err != nil {
		t.Fatal(err)
	}
	r, err := SetTaskReview(first.ID, ReviewChange{State: ReviewChanges, Notes: name})
	source := filepath.Join(first.Workdir, name)
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	if err != nil || r.Notes == nil || r.Notes.Source != source || r.Notes.SHA256 != sum {
		t.Fatalf("notes source or digest: %+v, %v", r.Notes, err)
	}
	if err := syscall.Mkfifo("pipe", 0600); err != nil {
		t.Fatal(err)
	}
	writeReviewFile(t, "blank", []byte(" \r\n\t"))
	writeReviewFile(t, "oversize", []byte(strings.Repeat("x", maxReviewNotes+1)))
	for _, invalid := range []string{".", "pipe", "missing", "blank", "oversize"} {
		var ce *control.Error
		if _, err := SetTaskReview(first.ID, ReviewChange{State: ReviewChanges, Notes: invalid}); !errors.As(err, &ce) || ce.Code != control.CodeUsage {
			t.Fatalf("invalid notes %q: %v", invalid, err)
		}
	}
	next := tasker{t}.await(SendTask(first.ID, text, testRunner(t, first.Workdir)))
	in, err := os.ReadFile(filepath.Join(mustTaskDir(t, next.ID), "prompt.md"))
	want := fmt.Sprintf("审查意见（argo task review --notes %q，sha256 %.12s）：\n%s\n\n---\n%s", source, sum, body, text)
	if err != nil || string(in) != want {
		t.Fatalf("prompt = %q, %v; want %q", in, err, want)
	}
	if !strings.Contains(recorded(t, rec, "stdin", 0), want) {
		t.Fatal("line endings changed on the way to the CLI")
	}
}

func TestTaskReviewNotesHistoryAndJSON(t *testing.T) {
	if isolate(t) {
		return
	}
	first, change, _ := taskWithReviewNotes(t, false)
	// Old review.json has just the review time, even for pending notes.
	r := checkReviewAttachment(t, first.ID, "")
	var fields map[string]string
	if b, err := json.Marshal(r.Notes); err != nil || json.Unmarshal(b, &fields) != nil || len(fields) != 2 || fields["source"] != change.Notes || fields["sha256"] != r.Notes.SHA256 {
		t.Errorf("review notes API changed: %s, %v", b, err)
	}
	// Older senders wrote the source verbatim, even across line breaks.
	source := change.Notes + "\n历史"
	old := fmt.Sprintf(`{"state":"changes","notes":{"source":%q,"sha256":%q},"at":%q}`, source, r.Notes.SHA256, r.At.Format(time.RFC3339Nano))
	writeReviewFile(t, filepath.Join(mustTaskDir(t, first.ID), "review.json"), []byte(old))
	prefix := fmt.Sprintf("审查意见（argo task review --notes %s，sha256 %.12s）：\n%s\n\n---\n", source, r.Notes.SHA256, reviewNoteBody)
	// Only the complete prefix of a manual continuation in this family counts.
	prev := first
	for i, id := range []string{"unrelated", "auto", "again", "partial", "carrier"} {
		next := first
		next.ID, next.TaskID, next.Prev = id, first.ID, prev.ID
		next.Created = r.At.Add(time.Duration(i+1) * time.Nanosecond)
		prompt := prefix + "原指令"
		switch id {
		case "unrelated":
			next.TaskID = "other"
		case "auto":
			next.AutoReason = "partial"
		case "again":
			next.Again, next.Prev = first.ID, ""
		case "partial":
			prompt = strings.TrimSuffix(prefix, "---\n")
		}
		writeTaskFixture(t, next, prompt)
		if id != "unrelated" {
			prev = next
		}
	}
	if _, err := SetTaskReview(prev.ID, ReviewChange{State: ReviewPending}); err != nil {
		t.Fatal(err)
	}
	next := tasker{t}.await(SendTask(prev.ID, "继续", testRunner(t, first.Workdir)))
	in, err := os.ReadFile(filepath.Join(mustTaskDir(t, next.ID), "prompt.md"))
	if err != nil || string(in) != "继续" {
		t.Fatalf("replayed historical notes: %q, %v", in, err)
	}
	checkReviewAttachment(t, first.ID, "carrier")
}

func TestTaskReviewNotesNoUnrelatedReads(t *testing.T) {
	if isolate(t) {
		return
	}
	first, change, _ := taskWithReviewNotes(t, false)
	broken := writeTaskFixture(t, TaskMeta{ID: "unrelated", Status: TaskDone}, "x")
	writeReviewFile(t, filepath.Join(broken, "meta.json"), []byte("{"))
	for _, c := range []ReviewChange{change, {State: ReviewPending}} {
		if _, err := SetTaskReview(first.ID, c); err != nil {
			t.Fatalf("notes-only update read unrelated tasks: %v", err)
		}
	}
}

func TestTaskReviewDefaultHeadUsesBranch(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	const branch = "review-topic"
	gitFixture(t, repo, "branch", "-m", branch)
	tagHead := gitFixture(t, repo, "rev-parse", "HEAD")
	gitFixture(t, repo, "tag", branch)
	gitFixture(t, repo, "commit", "--allow-empty", "-qm", "branch tip")
	branchHead := gitFixture(t, repo, "rev-parse", "HEAD")
	const id, into = "review-default", "old-integration"
	worktree := &TaskWorktree{Repo: repo, Branch: branch, Base: "master", Path: repo}
	writeTaskFixture(t, TaskMeta{ID: id, TaskID: id, CLI: "claude", Workdir: repo, WriteRoot: repo, Worktree: worktree, Status: TaskDone, Created: time.Now()}, "x")
	for _, tc := range []struct {
		name   string
		before TaskReview
		change ReviewChange
		head   string
		merge  string
		into   string
	}{
		{name: "default-records-branch", change: ReviewChange{State: ReviewAccepted}, head: branchHead},
		{name: "same-head-dirty-record-is-preserved", before: TaskReview{Head: branchHead, Merge: tagHead, Into: into}, change: ReviewChange{State: ReviewAccepted}, head: branchHead, merge: tagHead, into: into},
		{name: "changed-default-head-clears-association", before: TaskReview{Head: tagHead, Merge: tagHead, Into: into}, change: ReviewChange{State: ReviewAccepted}, head: branchHead},
		{name: "default-with-explicit-merge", before: TaskReview{Head: tagHead, Merge: branchHead, Into: into}, change: ReviewChange{State: ReviewAccepted, Merge: "refs/tags/" + branch}, head: branchHead, merge: tagHead, into: into},
		{name: "explicit-short-head-keeps-git-precedence", before: TaskReview{Head: branchHead, Merge: tagHead, Into: into}, change: ReviewChange{State: ReviewAccepted, Head: branch}, head: tagHead},
		{name: "explicit-tag-head", change: ReviewChange{State: ReviewAccepted, Head: "refs/tags/" + branch}, head: tagHead},
		{name: "explicit-branch-head", change: ReviewChange{State: ReviewAccepted, Head: "refs/heads/" + branch}, head: branchHead},
		{name: "pending-without-head-keeps-record", before: TaskReview{Head: tagHead, Merge: tagHead, Into: into}, change: ReviewChange{State: ReviewPending}, head: tagHead, merge: tagHead, into: into},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := (taskReviewFile{TaskReview: tc.before}).write(id, nil); err != nil {
				t.Fatal(err)
			}
			r, err := SetTaskReview(id, tc.change)
			if err != nil || r.State != tc.change.State || r.Head != tc.head || r.Merge != tc.merge || r.Into != tc.into {
				t.Fatalf("review = %+v, err = %v; want state=%s head=%s merge=%s into=%s", r, err, tc.change.State, tc.head, tc.merge, tc.into)
			}
			stored, err := ReadTaskReview(id)
			if err != nil || stored == nil || stored.State != r.State || stored.Head != r.Head || stored.Merge != r.Merge || stored.Into != r.Into {
				t.Fatalf("stored review = %+v, err = %v; want %+v", stored, err, r)
			}
		})
	}
}

func TestTaskReviewNewHeadDoesNotInheritMerge(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	commit := func(body string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, "review.txt"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		gitFixture(t, repo, "add", "review.txt")
		gitFixture(t, repo, "commit", "-qm", body)
		return gitFixture(t, repo, "rev-parse", "HEAD")
	}
	first, second := commit("first"), commit("second")
	id := "review-transition"
	worktree := &TaskWorktree{Repo: repo, Branch: "master", Base: "master", Path: repo}
	writeTaskFixture(t, TaskMeta{ID: id, TaskID: id, CLI: "claude", Workdir: repo, WriteRoot: repo, Worktree: worktree, Status: TaskDone, Created: time.Now()}, "x")
	old := taskReviewFile{TaskReview: TaskReview{State: ReviewMerged, Head: first, Merge: first, Into: "old-integration"}}
	if err := old.write(id, nil); err != nil {
		t.Fatal(err)
	}
	r, err := SetTaskReview(id, ReviewChange{State: ReviewAccepted, Head: first})
	if err != nil || r.Merge != first || r.Into != "old-integration" {
		t.Fatalf("same head must retain the old merge and target: %+v %v", r, err)
	}
	r, err = SetTaskReview(id, ReviewChange{State: ReviewAccepted, Head: second})
	if err != nil || r.Head != second || r.Merge != "" || r.Into != "" {
		t.Fatalf("a new head inherited the old merge: %+v %v", r, err)
	}
	r, err = SetTaskReview(id, ReviewChange{State: ReviewMerged, Head: first, Merge: first})
	if err != nil || r.Head != first || r.Merge != first {
		t.Fatalf("an explicit merge must win even with a new head: %+v %v", r, err)
	}
	r, err = SetTaskReview(id, ReviewChange{State: ReviewPending, Head: second})
	if err != nil || r.Head != second || r.Merge != "" || r.Into != "" {
		t.Fatalf("merged to pending retained a merge from another head: %+v %v", r, err)
	}
	r, err = SetTaskReview(id, ReviewChange{State: ReviewMerged, Merge: second})
	if err != nil || r.Head != second || r.Merge != second {
		t.Fatalf("an explicit merge on the current head was not retained: %+v %v", r, err)
	}
	r, err = SetTaskReview(id, ReviewChange{State: ReviewAccepted, Head: first})
	if err != nil || r.Head != first || r.Merge != "" || r.Into != "" {
		t.Fatalf("merged to accepted retained a merge from another head: %+v %v", r, err)
	}
}

// UT-10: a family branch merges --no-ff into an integration checkout; every
// refusal leaves the checkout as it was, a conflict is aborted.
func TestMergeTaskIntoAnIntegrationCheckout(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "fixture")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "fixture@invalid")
	}
	repo := newGitRepo(t)
	if real, err := filepath.EvalSymlinks(repo); err == nil {
		repo = real
	}
	commit := func(path, name, body string) {
		t.Helper()
		os.WriteFile(filepath.Join(path, name), []byte(body), 0600)
		gitFixture(t, path, "add", "-A")
		gitFixture(t, path, "commit", "-qm", name)
	}
	integ := filepath.Join(filepath.Dir(repo), "integ")
	gitFixture(t, repo, "worktree", "add", "-q", "-b", "next", integ)
	plan, err := planTaskWorktree(repo, "feat/x", "next", filepath.Join(dir, "wt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	commit(plan.Path, "x.txt", "task\n")
	at := time.Now().Add(-time.Hour)
	writeTaskFixture(t, TaskMeta{ID: "m1", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull, Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan, Status: TaskDone, Created: at}, "x")
	state := func() string {
		return gitFixture(t, integ, "rev-parse", "HEAD") + gitFixture(t, integ, "status", "--porcelain", "--untracked-files=all")
	}
	refuse := func(why string, wants ...string) {
		t.Helper()
		before := state()
		_, err := MergeTask("m1", integ)
		var re *RaceError
		if !errors.As(err, &re) {
			t.Fatalf("%s: %v", why, err)
		}
		for _, w := range wants {
			if !strings.Contains(err.Error(), w) {
				t.Fatalf("%s: %v lacks %q", why, err, w)
			}
		}
		if state() != before {
			t.Fatalf("%s changed the integration checkout", why)
		}
	}
	os.WriteFile(filepath.Join(integ, "wip.txt"), []byte("mine"), 0600)
	refuse("a dirty target", "未提交改动")
	os.Remove(filepath.Join(integ, "wip.txt"))
	writeTaskFixture(t, TaskMeta{ID: "writer", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull, Workdir: integ, WriteRoot: integ, Status: TaskRunning, PID: os.Getpid(), Created: at}, "x")
	refuse("a writer in the target", "writer")
	writeTaskFixture(t, TaskMeta{ID: "writer", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull, Workdir: integ, WriteRoot: integ, Status: TaskDone, Created: at}, "x")
	os.WriteFile(filepath.Join(plan.Path, "y.txt"), []byte("uncommitted"), 0600)
	refuse("uncommitted task work", plan.Path)
	os.Remove(filepath.Join(plan.Path, "y.txt"))
	if _, err := MergeTask("m1", t.TempDir()); err == nil {
		t.Fatal("a directory outside the repository was accepted")
	}
	commit(integ, "x.txt", "next\n")
	refuse("a conflict", "冲突", "x.txt", "merge --abort", "merge --no-ff refs/heads/feat/x") // BG74-02: the manual command names the branch, not a same-named tag

	gitFixture(t, integ, "reset", "-q", "--hard", "HEAD~1")
	res, err := MergeTask("m1", integ)
	if err != nil || res.Target != "next" || res.Commit != gitFixture(t, integ, "rev-parse", "HEAD") {
		t.Fatalf("merge: %+v %v", res, err)
	}
	if parents := strings.Fields(gitFixture(t, integ, "log", "-1", "--format=%P")); len(parents) != 2 {
		t.Fatalf("not --no-ff: %v", parents)
	}
	if r, _ := ReadTaskReview("m1"); r == nil || r.State != ReviewMerged || r.Merge != res.Commit || r.Into != integ || r.Head != gitFixture(t, repo, "rev-parse", "feat/x") {
		t.Fatalf("review: %+v", r)
	}
	refuse("nothing left to merge", "没有可合并的内容")
}

// BG62-03: a tag named like the task branch must not be what gets merged
// (git resolves refs/tags/<name> before refs/heads/<name>).
func TestMergeTaskIgnoresATagNamedLikeTheBranch(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "fixture")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "fixture@invalid")
	}
	repo := newGitRepo(t)
	integ := filepath.Join(filepath.Dir(repo), "integ-tag")
	gitFixture(t, repo, "worktree", "add", "-q", "-b", "next", integ)
	plan, err := planTaskWorktree(repo, "feat/t", "next", filepath.Join(dir, "wt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, repo, "tag", "feat/t", "next") // same name, at the base
	os.WriteFile(filepath.Join(plan.Path, "t.txt"), []byte("task\n"), 0600)
	gitFixture(t, plan.Path, "add", "-A")
	gitFixture(t, plan.Path, "commit", "-qm", "work")
	writeTaskFixture(t, TaskMeta{ID: "tg", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull, Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan, Status: TaskDone, Created: time.Now()}, "x")
	// task diff and the board count the branch's commit, not the tag's.
	if d, err := DiffTask("tg", "stat"); err != nil || len(d.Commits) != 1 {
		t.Fatalf("diff beside a same-named tag: %+v %v", d.Commits, err)
	}
	if rows, err := TaskBoard(BoardFilter{IDs: []string{"tg"}}, false); err != nil || rows[0].Worktree.Commits != 1 || rows[0].Worktree.Committed.Files != 1 {
		t.Fatalf("board beside a same-named tag: %+v %v", rows, err)
	}
	res, err := MergeTask("tg", integ)
	if err != nil {
		t.Fatalf("merge beside a same-named tag: %v", err)
	}
	if _, err := os.Stat(filepath.Join(integ, "t.txt")); err != nil {
		t.Fatalf("the branch's work is not in the target (%+v): %v", res, err)
	}
	if r, _ := ReadTaskReview("tg"); r.Head != gitFixture(t, repo, "rev-parse", "refs/heads/feat/t") {
		t.Fatalf("recorded head %s", r.Head)
	}
}

func TestTaskMergeIgnoresSameNamedTargetBranchTag(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "fixture")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "fixture@invalid")
	}
	repo := newGitRepo(t)
	if real, err := filepath.EvalSymlinks(repo); err == nil {
		repo = real
	}
	integ := filepath.Join(filepath.Dir(repo), "integ-target-tag")
	gitFixture(t, repo, "worktree", "add", "-q", "-b", "next", integ)
	// Same-named tag on the integration branch causes `symbolic-ref --short HEAD`
	// to return "heads/next".
	gitFixture(t, repo, "tag", "next", "HEAD")

	plan, err := planTaskWorktree(repo, "feat/target-tag", "next", filepath.Join(dir, "wt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plan.Path, "ok.txt"), []byte("ok\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, plan.Path, "add", "-A")
	gitFixture(t, plan.Path, "commit", "-qm", "work")
	writeTaskFixture(t, TaskMeta{
		ID: "tg-target", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan,
		Status: TaskDone, Created: time.Now(),
	}, "x")

	res, err := MergeTask("tg-target", integ)
	if err != nil {
		t.Fatalf("MergeTask with same-named target branch tag failed: %v", err)
	}
	if res.Target != "next" {
		t.Fatalf("MergeTask target branch = %q, want next", res.Target)
	}
	if _, err := os.Stat(filepath.Join(integ, "ok.txt")); err != nil {
		t.Fatalf("merged file missing in integration checkout: %v", err)
	}
}

func TestTaskMergeRechecksFamilyUnderWorktreeMutationLock(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "fixture")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "fixture@invalid")
	}
	repo := newGitRepo(t)
	if real, err := filepath.EvalSymlinks(repo); err == nil {
		repo = real
	}
	integ := filepath.Join(filepath.Dir(repo), "integ-lock")
	gitFixture(t, repo, "worktree", "add", "-q", "-b", "next", integ)
	plan, err := planTaskWorktree(repo, "feat/recheck", "next", filepath.Join(dir, "wt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plan.Path, "x.txt"), []byte("x\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, plan.Path, "add", "-A")
	gitFixture(t, plan.Path, "commit", "-qm", "work")
	baseCreated := time.Now().UTC().Add(-time.Minute)
	writeTaskFixture(t, TaskMeta{
		ID: "mr1", TaskID: "mr1", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan,
		Status: TaskDone, Created: baseCreated,
	}, "round 1")

	beforeHead := gitFixture(t, integ, "rev-parse", "HEAD")
	unlock, err := LockWorktreeMutation(repo)
	if err != nil {
		t.Fatal(err)
	}
	type mergeOutcome struct {
		res TaskMergeResult
		err error
	}
	done := make(chan mergeOutcome, 1)
	go func() {
		res, err := MergeTask("mr1", integ)
		done <- mergeOutcome{res, err}
	}()
	select {
	case got := <-done:
		unlock()
		t.Fatalf("MergeTask proceeded while LockWorktreeMutation was held: %+v %v", got.res, got.err)
	case <-time.After(200 * time.Millisecond):
	}
	// Publish a newer non-ended round in the same family while the repo mutation lock is held.
	writeTaskFixture(t, TaskMeta{
		ID: "mr2", TaskID: "mr1", Prev: "mr1", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan,
		Status: TaskRunning, Created: time.Now().UTC(), RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid()),
	}, "round 2")
	unlock()

	got := <-done
	var re *RaceError
	if got.err == nil || !errors.As(got.err, &re) || re.Kind != "conflict" || !strings.Contains(got.err.Error(), "mr2") {
		t.Fatalf("MergeTask did not re-check family rounds under LockWorktreeMutation: %+v %v", got.res, got.err)
	}
	if head := gitFixture(t, integ, "rev-parse", "HEAD"); head != beforeHead {
		t.Fatalf("refused MergeTask changed integration checkout HEAD: %s -> %s", beforeHead, head)
	}
}
