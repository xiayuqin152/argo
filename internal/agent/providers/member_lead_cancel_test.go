package providers

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func memberCancelFixture(t *testing.T, engine string) (*Loader, model.Manifest, string) {
	t.Helper()
	dir := taskTestEnvironment(t)
	path := filepath.Join(dir, "lead.jsonl")
	child := filepath.Join(dir, "lead", "subagents", "agent-child.jsonl")
	m := model.Manifest{ID: store.NewID(), RootSessionID: "lead", Transcript: path, CWD: dir, NativeHome: dir, Profile: model.Profile{Engine: engine}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	l := &Loader{}
	root := model.Agent{ID: "lead", Name: "Lead", Kind: engine, Source: path}
	if engine == "claude" {
		writeLines(t, path, claudePrompt("2026-01-01T00:00:01Z", "first"), claudeAssistant("2026-01-01T00:00:02Z", "end_turn", object{"type": "text", "text": "lead-complete"}))
		writeLines(t, child, claudeAssistant("2026-01-01T00:00:03Z", "end_turn", object{"type": "text", "text": "child-complete"}))
		l.state.claude = newClaudeSession(path, root, time.Time{})
	} else {
		child = filepath.Join(dir, "child.jsonl")
		writeLines(t, path, codexMeta("lead", "", ""), call("spawn", "spawn_agent", object{"task_name": "/root/child", "message": "fixture"}, 1), activity("spawn", "started", "child", "/root/child", 2), memberCancelCodexAnswer("lead-complete"))
		writeLines(t, child, codexMeta("child", "lead", "/root/child"), memberCancelCodexAnswer("child-complete"))
		l.state.codex = newCodexCollector(root)
	}
	l.state.tasks.teams = func(model.Manifest) (map[string]bool, error) { return map[string]bool{m.ID: true}, nil }
	l.state.tasks.tasks = map[string]*taskMember{}
	for i, id := range []string{"exact-execution", "later-execution"} {
		meta := TaskMeta{ID: id, TaskID: "shared-family", Run: m.ID, CLI: "codex", Engine: "codex", Workdir: dir, Status: TaskDone, Created: time.Now().Add(time.Duration(i-2) * time.Minute), Attempts: 1}
		taskDir := writeTaskFixture(t, meta, "fixture prompt")
		writeLines(t, filepath.Join(taskDir, "events.jsonl"), object{"type": "item.completed", "item": object{"type": "agent_message", "text": id}})
		l.state.tasks.tasks[id] = &taskMember{readOnly: true}
	}
	return l, m, child
}

func memberCancelCodexAnswer(text string) object {
	return native("response_item", object{"type": "message", "id": text, "role": "assistant", "phase": "final_answer", "content": []any{object{"type": "output_text", "text": text}}}, 3)
}

func memberCancelReader(l *Loader, reader func(context.Context, *os.File) io.Reader) {
	if c := l.state.claude; c != nil {
		c.main.jsonl.reader, c.readSource = reader, reader
	} else {
		l.state.codex.readSource = reader
	}
}

func memberCancelOffsets(l *Loader) map[string]*jsonlFile {
	files := map[string]*jsonlFile{}
	if c := l.state.claude; c != nil {
		files[c.path] = &c.main.jsonl
		for _, sub := range c.subs {
			files[sub.file.jsonl.path] = &sub.file.jsonl
		}
	} else if c := l.state.codex; c != nil {
		for _, file := range c.files {
			files[file.jsonl.path] = &file.jsonl
		}
	}
	return files
}

// Unlike the frozen scout probe, cancellation itself releases this fake
// reader; release is failure cleanup only. Every started caller is joined.
func cancelMemberAt(t *testing.T, l *Loader, m model.Manifest, path string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	entered, release := make(chan context.Context, 1), make(chan struct{})
	blocked := false
	memberCancelReader(l, func(readCtx context.Context, f *os.File) io.Reader {
		if f.Name() == path && !blocked {
			blocked = true
			entered <- readCtx
			var stopped <-chan struct{}
			if readCtx != nil {
				stopped = readCtx.Done()
			}
			select {
			case <-stopped:
			case <-release:
			}
		}
		return f
	})
	type outcome struct {
		snapshot model.Snapshot
		metadata map[string]TaskMeta
		err      error
	}
	done, joined := make(chan outcome, 1), make(chan struct{})
	go func() {
		defer close(joined)
		s, metadata, err := l.LoadMember(ctx, m, TaskMemberID("exact-execution"))
		done <- outcome{s, metadata, err}
	}()
	defer func() { cancel(); close(release); <-joined }()
	select {
	case got := <-entered:
		if got != ctx {
			t.Fatalf("reader did not receive exact request context: %v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("requested transcript never reached reader")
	}
	cancel()
	select {
	case got := <-done:
		if !errors.Is(got.err, context.Canceled) || len(got.snapshot.Agents) != 0 || got.snapshot.Revision != "" || got.metadata != nil {
			t.Fatalf("cancel published a partial snapshot: err=%v snapshot=%+v", got.err, got.snapshot)
		}
	case <-time.After(time.Second):
		t.Fatal("cancel did not return while reader release remained closed off")
	}
	<-joined
	if l.state.tasks.ctx != nil || l.state.tasks.detail != "" || l.state.claude != nil && l.state.claude.readContext != nil || l.state.codex != nil && l.state.codex.readContext != nil {
		t.Fatal("request context retained by incremental loader")
	}
	for _, file := range memberCancelOffsets(l) {
		if file.ctx != nil {
			t.Fatal("request context retained by transcript")
		}
	}
}

func assertMemberRetry(t *testing.T, l *Loader, m model.Manifest) model.Snapshot {
	t.Helper()
	s, metadata, err := l.LoadMember(context.Background(), m, TaskMemberID("exact-execution"))
	if err != nil {
		t.Fatal(err)
	}
	if len(metadata) != 2 || metadata["exact-execution"].Attempts != 1 || metadata["later-execution"].ID != "later-execution" {
		t.Fatalf("private snapshot lost matching metadata: %+v", metadata)
	}
	for id, answer := range map[string]string{"lead": "lead-complete", "child": "child-complete", TaskMemberID("exact-execution"): "exact-execution"} {
		a := agentByID(&s, id)
		if a == nil || lastAssistant(*a) != answer {
			t.Fatalf("retry lost complete contents or changed execution %q: %+v", id, a)
		}
	}
	other := agentByID(&s, TaskMemberID("later-execution"))
	if other == nil || len(other.Entries) != 0 {
		t.Fatal("member read consumed another execution in the same family")
	}
	for path, file := range memberCancelOffsets(l) {
		info, err := os.Stat(path)
		if err != nil || file.offset != info.Size() || !file.eof {
			t.Fatalf("retry offset incomplete: %s offset=%d err=%v", path, file.offset, err)
		}
	}
	return s
}

func TestMemberLeadCancelAndRetry(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		for _, target := range []string{"lead", "new-child"} {
			t.Run(engine+"/"+target, func(t *testing.T) {
				l, m, child := memberCancelFixture(t, engine)
				path := m.Transcript
				if target == "new-child" {
					path = child
				}
				cancelMemberAt(t, l, m, path)
				if file := memberCancelOffsets(l)[path]; file == nil || file.offset != 0 {
					t.Fatal("cancelled reader consumed a record")
				}
				first := assertMemberRetry(t, l, m)
				again := assertMemberRetry(t, l, m)
				if len(first.Agents[0].Entries) != len(again.Agents[0].Entries) {
					t.Fatal("unchanged retry duplicated records")
				}
			})
		}
	}
}

func TestMemberLeadBackgroundNilContext(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			l, m, _ := memberCancelFixture(t, engine)
			reads := 0
			memberCancelReader(l, func(ctx context.Context, f *os.File) io.Reader {
				reads++
				if ctx != nil {
					t.Fatal("background load acquired request context")
				}
				return f
			})
			s := l.Load(m)
			if reads < 2 || len(s.Agents) < 4 || lastAssistant(s.Agents[0]) != "lead-complete" {
				t.Fatalf("ordinary background load changed: reads=%d agents=%+v", reads, s.Agents)
			}
		})
	}
}

func TestMemberLeadMutexWaitCancellation(t *testing.T) {
	l, m, _ := memberCancelFixture(t, "claude")
	l.state.Lock()
	locked := true
	defer func() {
		if locked {
			l.state.Unlock()
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done, joined := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(joined)
		_, _, err := l.LoadMember(ctx, m, TaskMemberID("exact-execution"))
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("did not wait for the held loader mutex: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		l.state.Unlock()
		locked = false
		<-joined
		t.Fatal("cancel waited for the loader mutex")
	}
	<-joined
	l.state.Unlock()
	locked = false
	assertMemberRetry(t, l, m)
}

func TestMemberLeadRetryGeneration(t *testing.T) {
	l, m, _ := memberCancelFixture(t, "claude")
	first := assertMemberRetry(t, l, m)
	firstMetadata := l.TaskMetadata()
	old := agentByID(&first, TaskMemberID("exact-execution")).Clone()
	info, err := os.Stat(m.Transcript)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(m.Transcript, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(`{"type":"assistant","message":{"content":[{"type":"text","text":"lead-after-cancel"}]}}` + "\n")
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	cancelMemberAt(t, l, m, m.Transcript)
	if l.state.claude.main.jsonl.offset != info.Size() {
		t.Fatal("cancelled append advanced completed offset")
	}
	meta, err := ReadTask("exact-execution")
	if err != nil {
		t.Fatal(err)
	}
	meta.Attempts++
	if err := writeTask(meta); err != nil {
		t.Fatal(err)
	}
	path, err := TaskFile(meta.ID, "events.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	writeLines(t, path, object{"type": "item.completed", "item": object{"type": "agent_message", "text": "new-generation"}})
	s, metadata, err := l.LoadMember(context.Background(), m, TaskMemberID(meta.ID))
	if err != nil {
		t.Fatal(err)
	}
	if metadata[meta.ID].Attempts != 2 || firstMetadata[meta.ID].Attempts != 1 {
		t.Fatal("private metadata mixed retry generations or mutated the old map")
	}
	a := agentByID(&s, TaskMemberID(meta.ID))
	if a == nil || lastAssistant(*a) != "new-generation" || len(a.Entries) != 1 || a.Entries[0].NativeID != taskRecordID(meta.Attempts, 0) || lastAssistant(s.Agents[0]) != "lead-after-cancel" {
		t.Fatalf("retry mixed generation/execution/offset: %+v", s.Agents)
	}
	member := l.state.tasks.tasks[meta.ID]
	if member.generation != 2 || member.events.offset == 0 || lastAssistant(old) != "exact-execution" || lastAssistant(*agentByID(&first, TaskMemberID(meta.ID))) != "exact-execution" {
		t.Fatal("retry mutated prior snapshot or failed to reset generation")
	}
}

type memberCancelReaderFunc func([]byte) (int, error)

func (f memberCancelReaderFunc) Read(p []byte) (int, error) { return f(p) }

func TestMemberLeadJSONLCancelDuringRead(t *testing.T) {
	for _, large := range []bool{false, true} {
		t.Run(map[bool]string{false: "record", true: "record-fragments"}[large], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "read.jsonl")
			first := "{\"type\":\"one\"}\n"
			second := "{\"type\":\"two\",\"pad\":\""
			if large {
				second += strings.Repeat("x", 300<<10)
			}
			second += "\"}\n"
			if err := os.WriteFile(path, []byte(first+second), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f := jsonlFile{path: path, ctx: ctx}
			f.reader = func(context.Context, *os.File) io.Reader {
				chunks := []string{first, second}
				if large {
					chunks = []string{first, second[:256<<10], second[256<<10:]}
				}
				i := 0
				return memberCancelReaderFunc(func(p []byte) (int, error) {
					if i == len(chunks)-1 {
						cancel()
					}
					if i == len(chunks) {
						return 0, io.EOF
					}
					n := copy(p, chunks[i])
					chunks[i] = chunks[i][n:]
					if chunks[i] == "" {
						i++
					}
					return n, nil
				})
			}
			visited := 0
			if err := f.read(nil, func(object) { visited++ }); !errors.Is(err, context.Canceled) || visited != 1 || f.offset != int64(len(first)) || f.bad != 0 {
				t.Fatalf("cancelled bytes committed: err=%v visited=%d offset=%d", err, visited, f.offset)
			}
			f.ctx, f.reader = nil, nil
			if err := f.read(nil, func(object) { visited++ }); err != nil || visited != 2 || f.offset != int64(len(first)+len(second)) {
				t.Fatalf("retry lost complete boundary: err=%v visited=%d offset=%d", err, visited, f.offset)
			}
		})
	}
}
