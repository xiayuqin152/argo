package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A scheduled round left running by the previous daemon is reconciled during
// scheduler startup. The notification subscriber must already be attached, or
// the failure notice published by that reconciliation is lost (docs v1.39).
func TestE2ERestartFailureNoticeIsDelivered(t *testing.T) {
	e := newE2E(t)

	got := make(chan map[string]any, 4)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		select {
		case got <- m:
		default:
		}
		_, _ = w.Write([]byte(`{"code":0}`))
	}))
	defer hook.Close()

	now := time.Now().UTC()
	state := map[string]any{
		"version": 1,
		"items": []any{map[string]any{
			"id": "i1", "name": "巡检", "cron": "* * * * *", "projectId": "p1", "workspaceId": "ws1",
			"dir": e.base, "mode": "shell", "command": "true", "enabled": false,
			"created": now, "updated": now,
		}},
		"runs": []any{map[string]any{
			"id": "r1", "itemId": "i1", "plan": now, "trigger": "schedule", "status": "running",
			"taskId": "t-does-not-exist", "started": now,
		}},
		"cursors": map[string]any{},
		"notices": []any{},
	}
	raw, _ := json.Marshal(state)
	statePath := filepath.Join(e.state, "loom", "scheduled_tasks.json")
	if err := os.MkdirAll(filepath.Dir(statePath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	notifyCfg := map[string]any{"version": 1, "targets": []any{map[string]any{
		"id": "n1", "name": "本地", "kind": "json", "url": hook.URL + "/hook",
		"events": []string{"schedule.result"}, "includeBody": true, "onlyWhenAway": false, "enabled": true,
	}}}
	raw, _ = json.Marshal(notifyCfg)
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "notify.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}

	e.startDaemon()
	select {
	case m := <-got:
		if m["event"] != "schedule.result" {
			t.Fatalf("event = %v", m["event"])
		}
		if title, _ := m["title"].(string); !strings.Contains(title, "巡检") || !strings.Contains(title, "失败") {
			t.Fatalf("title = %q", title)
		}
		// A missing task record is an authoritative terminal state (os.ErrNotExist
		// from the task store), not a transient read failure: the notice says the
		// record no longer exists. The old "读取运行状态失败" wording conflated
		// not-found with the unknown-status case, which now keeps the round
		// running and retries instead of producing a failure notice.
		if body, _ := m["body"].(string); !strings.Contains(body, "重启后任务或终端记录已不存在") {
			t.Fatalf("body = %q", body)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the restart-reconciliation failure notice was not delivered")
	}
}

// The scheduler publishes restart-reconciliation notices from Start. The
// process must subscribe notifications first; the real-loomd e2e above covers
// delivery, and this pins the ordering deterministically.
func TestNotificationSubscriptionPrecedesSchedulerStart(t *testing.T) {
	var order []string
	startNotificationThenScheduler(
		func() { order = append(order, "notify") },
		func() { order = append(order, "scheduler") },
	)
	if len(order) != 2 || order[0] != "notify" || order[1] != "scheduler" {
		t.Fatalf("startup order = %v", order)
	}
}
