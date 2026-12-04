package review

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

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
