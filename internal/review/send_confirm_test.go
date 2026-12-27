package review

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/workspace"
)

func TestReviewSendReceipts(t *testing.T) {
	repo := newRepo(t, filepath.Join(isolate(t), "repo"))
	ws := workspace.Workspace{ID: "w", Roots: []workspace.Root{{Path: repo}}}
	s := &Service{Notes: openNotesAt(t.TempDir())}
	create := func(t *testing.T) string {
		t.Helper()
		n, err := s.createNote(t.Context(), ws, repo, NewNote{Path: "src/app.go", StartLine: 3, EndLine: 3, Body: "question"}, AuthorUser, "")
		if err != nil {
			t.Fatal(err)
		}
		return n.ID
	}
	prepare := func(t *testing.T, request string, ids ...string) {
		t.Helper()
		if _, err := s.send(t.Context(), ws, SendRequest{IDs: ids, RequestID: request, To: &SentTo{Run: request}}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("workspace", func(t *testing.T) {
		id := create(t)
		prepare(t, "ws", id)
		if err := s.confirmSend(workspace.Workspace{ID: ws.ID}, "ws"); !errors.Is(err, workspace.ErrForbidden) {
			t.Fatalf("confirmed after removing repository: %v", err)
		}
		if err := s.confirmSend(ws, "ws"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("overlap", func(t *testing.T) {
		a, b := create(t), create(t)
		prepare(t, "batch", a, b)
		prepare(t, "single", a)
		for _, request := range []string{"single", "batch"} {
			if err := s.confirmSend(ws, request); err != nil {
				t.Fatal(err)
			}
		}
		for id, run := range map[string]string{a: "single", b: "batch"} {
			if n, err := s.Notes.Get(id); err != nil || n.SentTo == nil || n.SentTo.Run != run {
				t.Fatalf("late receipt overwrote target: want %s, got %+v, %v", run, n.SentTo, err)
			}
		}
	})
	t.Run("replay", func(t *testing.T) {
		id := create(t)
		prepare(t, "once", id)
		events, cancel := s.hub.subscribe(ws.ID)
		defer cancel()
		results := make(chan error, 2)
		for range 2 {
			go func() { results <- s.confirmSend(ws, "once") }()
		}
		if a, b := <-results, <-results; (a == nil) == (b == nil) || len(events) != 1 {
			t.Fatalf("concurrent confirmations: %v, %v, events=%d", a, b, len(events))
		}
		if _, err := s.send(t.Context(), ws, SendRequest{IDs: []string{create(t)}, RequestID: "once"}); err == nil {
			t.Fatal("reused requestId for a different note")
		}
		body := "question"
		if got, err := s.Notes.Update(id, Patch{Body: &body}); err != nil || !got.SentToAgent || got.SentAt == nil {
			t.Fatalf("same body cleared send state: sent=%v, %v", got.SentToAgent, err)
		}
	})
	t.Run("validate before snapshot or launch", func(t *testing.T) {
		id := create(t)
		head := run(t, repo, "rev-parse", "HEAD")
		snapshots, launches := 0, 0
		original := snapshotCommit
		defer func() { snapshotCommit = original }()
		snapshotCommit = func(context.Context, string, map[string]string) (string, error) {
			snapshots++
			return head, nil
		}
		s.StartTask = func(string, string, string, string, string) (providers.TaskMeta, error) {
			launches++
			return providers.TaskMeta{}, nil
		}
		if _, err := s.send(t.Context(), ws, SendRequest{IDs: []string{id, id}, Mode: SendFix, RequestID: "twice"}); err == nil {
			t.Error("duplicate thread accepted")
		}
		if _, err := s.send(t.Context(), ws, SendRequest{IDs: []string{id}, Target: "new", CLI: "test", To: &SentTo{Run: "../bad"}}); err == nil {
			t.Error("invalid target accepted")
		}
		for _, req := range []SendRequest{
			{IDs: []string{id}, Mode: SendFix, RequestID: "one-snapshot"},
			{IDs: []string{id}, Target: "new", CLI: "测试配置 A", RequestID: "one-task"},
		} {
			if _, err := s.send(t.Context(), ws, req); err != nil {
				t.Fatal(err)
			}
			if _, err := s.send(t.Context(), ws, req); err == nil {
				t.Errorf("duplicate %s accepted", req.RequestID)
			}
		}
		if snapshots != 1 || launches != 1 {
			t.Fatalf("duplicate preparation: %d snapshots, %d launches", snapshots, launches)
		}
	})
	for _, action := range []string{"edit", "reanchor", "followup", "answer"} {
		t.Run(action, func(t *testing.T) {
			a, b := create(t), create(t)
			prepare(t, action, a, b)
			var err error
			switch action {
			case "edit":
				body := "revised"
				_, err = s.Notes.Update(b, Patch{Body: &body})
			case "reanchor":
				_, err = s.Notes.Reanchor(b, 3, 3, Anchor{Selected: "func B() {}"})
			case "followup":
				_, err = s.Notes.Reply(b, AuthorUser, "", "question")
			case "answer":
				_, err = s.Notes.Reply(b, AgentAuthor("run"), "", "answered")
			}
			if err != nil {
				t.Fatal(err)
			}
			wantSent := action == "answer"
			if err := s.confirmSend(ws, action); (err == nil) != wantSent {
				t.Errorf("confirmation after %s: %v", action, err)
			}
			for _, id := range []string{a, b} {
				got, err := s.Notes.Get(id)
				if err != nil || got.SentToAgent != wantSent || (got.SentAt != nil) != wantSent || (wantSent && id == b && !got.Unread) {
					t.Fatalf("after %s: sent=%v at=%v unread=%v, %v", action, got.SentToAgent, got.SentAt, got.Unread, err)
				}
			}
		})
	}
	t.Run("late fix", func(t *testing.T) {
		id := create(t)
		head := run(t, repo, "rev-parse", "HEAD")
		original := snapshotCommit
		defer func() { snapshotCommit = original }()
		var newer SincePoint
		snapshotCommit = func(context.Context, string, map[string]string) (string, error) {
			newer = SincePoint{Commit: head, Why: SinceViewed, At: s.Notes.now().UTC()}
			return head, s.Notes.SetSince(repo, newer)
		}
		if _, err := s.send(t.Context(), ws, SendRequest{IDs: []string{id}, Mode: SendFix, RequestID: "fix"}); err != nil {
			t.Fatal(err)
		}
		if err := s.confirmSend(ws, "fix"); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Notes.Since(repo); err != nil || got == nil || *got != newer {
			t.Errorf("late fix rolled back review point: %+v, %v", got, err)
		}
		snapshotCommit = func(context.Context, string, map[string]string) (string, error) {
			return "", errors.New("snapshot failed")
		}
		if _, err := s.send(t.Context(), ws, SendRequest{IDs: []string{id}, Mode: SendFix, RequestID: "retry"}); err != nil {
			t.Fatal(err)
		}
		if err := s.confirmSend(ws, "retry"); err != nil {
			t.Fatal(err)
		}
		if n, err := s.Notes.Get(id); err != nil || !n.SentToAgent || n.SentBase != "" || n.SentLines != nil {
			t.Fatalf("failed snapshot reused previous fix: %+v, %v", n, err)
		}
	})
}

func TestTerminalSendMarkedOnlyAfterDeliveryConfirm(t *testing.T) {
	e := newTestEnv(t)
	var n Note
	if code := e.do(t, "POST", "/api/review/notes", map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": "src/app.go", "startLine": 3, "endLine": 3, "body": "改这里"}, &n); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	req := map[string]any{
		"ws": e.ws.ID, "ids": []string{n.ID}, "mode": "fix", "requestId": "send-fix-1",
		"to": map[string]any{"run": "run-a", "terminal": "t1", "name": "Claude"},
	}
	var prepared SendResult
	if code := e.do(t, "POST", "/api/review/notes/send", req, &prepared); code != http.StatusOK || prepared.Text == "" {
		t.Fatalf("prepare: %d %+v", code, prepared)
	}
	got, err := e.svc.Notes.Get(n.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.SentToAgent || got.SentTo != nil || got.SentBase != "" || got.SentLines != nil {
		t.Fatalf("准备文本就记录了已发送：%+v", got)
	}
	if point, err := e.svc.Notes.Since(e.repo); err != nil || point != nil {
		t.Fatalf("准备文本就记录了审阅点：%+v, %v", point, err)
	}

	// 页面投递期间 Agent 已经改动时，确认仍使用投递前取得的快照。
	write(t, filepath.Join(e.repo, "src/app.go"), "package app\n\nfunc A() { /* fixed */ }\n")
	if code := e.do(t, "POST", "/api/review/notes/send/confirm", map[string]any{"ws": e.ws.ID, "requestId": "send-fix-1"}, nil); code != http.StatusOK {
		t.Fatalf("confirm: %d", code)
	}
	got, err = e.svc.Notes.Get(n.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.SentToAgent || got.SentTo == nil || got.SentTo.Run != "run-a" || got.SentBase == "" || got.SentLines == nil {
		t.Fatalf("确认后没有完整记录发送：%+v", got)
	}
	if point, err := e.svc.Notes.Since(e.repo); err != nil || point == nil || point.Why != SinceFix || point.Commit != got.SentBase {
		t.Fatalf("确认后的审阅点：%+v, %v; SentBase=%q", point, err, got.SentBase)
	}
	var list []Note
	if code := e.do(t, "GET", "/api/review/notes?"+q("ws", e.ws.ID, "repo", e.repo), nil, &list); code != http.StatusOK || len(list) != 1 {
		t.Fatalf("list: %d %+v", code, list)
	}
	if list[0].Touched != TouchedYes {
		t.Fatalf("快照取在了确认之后，投递期间的改动被漏掉：%q", list[0].Touched)
	}

	var failure struct{ Error string }
	if code := e.do(t, "POST", "/api/review/notes/send/confirm", map[string]any{"ws": e.ws.ID, "requestId": "send-fix-1"}, &failure); code != http.StatusBadRequest {
		t.Fatalf("重复确认不应再次成功：%d %q", code, failure.Error)
	}
}

func TestSendRejectsOversizedHandoffBeforeHoldSend(t *testing.T) {
	e := newTestEnv(t)
	ids := make([]string, 0, 10)
	body := strings.Repeat("x", 60<<10) // 60 KiB each -> 10 notes > 512 KiB
	for i := 0; i < 10; i++ {
		var n Note
		if code := e.do(t, "POST", "/api/review/notes", map[string]any{"ws": e.ws.ID, "repo": e.repo, "path": "src/app.go", "startLine": 1, "endLine": 1, "body": body}, &n); code != http.StatusCreated {
			t.Fatalf("create %d: %d", i, code)
		}
		ids = append(ids, n.ID)
	}
	var failure struct{ Error string }
	code := e.do(t, "POST", "/api/review/notes/send", map[string]any{
		"ws": e.ws.ID, "ids": ids, "mode": "fix", "requestId": "send-oversized-1",
		"to": map[string]any{"run": "run-a", "terminal": "t1", "name": "Claude"},
	}, &failure)
	if code != http.StatusBadRequest || !strings.Contains(failure.Error, "512 KiB") {
		t.Fatalf("oversized handoff: status=%d err=%q, want 400 mentioning 512 KiB", code, failure.Error)
	}
	e.svc.sendMu.Lock()
	_, held := e.svc.pendingSends["send-oversized-1"]
	e.svc.sendMu.Unlock()
	if held {
		t.Fatal("oversized handoff was held in pendingSends instead of rejected before holdSend")
	}
}
