package server

import (
	"strings"
	"testing"
	"time"

	"loom/internal/notify"
)

// feat/notify-outbox: the activity timeline reuses the persisted delivery
// records instead of a second tracker: one record is one notify event, its
// time is the decision time and its Kind is the current delivery status.
func TestCollectNotifyEvents(t *testing.T) {
	now := time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)
	window := notify.HistoryWindow{HostID: "host-a", Records: []notify.OutboxRecord{
		{ID: "t1-1", EventID: "host-a/1-x", Target: "t1", TargetName: "研发群", Status: "sent",
			Created: now, StatusAt: now.Add(time.Second),
			Payload: notify.OutboxPayload{Event: notify.EventAgentQuestion, Title: "Argo · 演示工作区 · 完成登录页 等你回答", WS: "ws-1", Run: "run-1", Terminal: "term-1"}},
		{ID: "t1-2", EventID: "host-a/2-y", Target: "t1", TargetName: "研发群", Status: "failed",
			Created: now.Add(time.Minute), Error: "HTTP 500",
			Payload: notify.OutboxPayload{Event: notify.EventTaskFailed, Title: "Argo · 演示工作区 · 构建 失败", WS: "ws-1", TaskID: "task-1"}},
		{ID: "t1-3", EventID: "host-a/3-z", Target: "t1", TargetName: "研发群", Status: "pending",
			Created: now.Add(2 * time.Minute),
			Payload: notify.OutboxPayload{Event: notify.EventScheduleResult, Title: "定时任务「巡检」完成"}},
	}}
	events := collectNotifyEvents(window)
	if len(events) != 3 {
		t.Fatalf("events = %d", len(events))
	}
	first := events[0]
	if first.ID != "notify/t1-1" || first.Type != activityNotify || !first.At.Equal(now) ||
		first.WS != "ws-1" || first.Run != "run-1" || first.Terminal != "term-1" ||
		first.HostID != "host-a" || first.Kind != "sent" || first.Failed ||
		first.Agent != "研发群" || !strings.Contains(first.Text, "研发群") || !strings.Contains(first.Text, "等你回答") {
		t.Fatalf("sent event: %+v", first)
	}
	if strings.Contains(first.Text, "已送达") {
		t.Fatalf("a delivered record needs no status suffix: %q", first.Text)
	}
	failed := events[1]
	if !failed.Failed || !strings.Contains(failed.Text, "发送失败") || failed.Kind != "failed" {
		t.Fatalf("failed event: %+v", failed)
	}
	pending := events[2]
	if pending.WS != "" || !strings.Contains(pending.Text, "待投递") || pending.Kind != "pending" {
		t.Fatalf("pending event: %+v", pending)
	}
	// The body is never copied onto the timeline.
	for _, ev := range events {
		if strings.Contains(ev.Text, "HTTP 500") {
			t.Fatalf("timeline leaked the body/error: %+v", ev)
		}
	}
	if !activityTypes[activityNotify] {
		t.Fatal("notify is not an accepted activity type")
	}
	sources := activitySources()
	if _, ok := sources["notify"].(string); !ok {
		t.Fatalf("sources lack the notify description: %v", sources["notify"])
	}
	missing, _ := sources["missing"].([]string)
	for _, m := range missing {
		if strings.Contains(m, "通知没有逐条历史") {
			t.Fatalf("the old missing-history note survived: %q", m)
		}
	}
}

// The handler reads the same window as the rest of the timeline and applies
// the normal ws/run/type filters to notify records.
func TestActivityTimelineServesNotifyHistory(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, fastTiming())
	now := time.Now().Add(-time.Minute)
	e.s.NotifyHistory = func(from, to time.Time) notify.HistoryWindow {
		if now.Before(from) || now.After(to) {
			t.Fatal("timeline did not pass the requested notify window")
		}
		return notify.HistoryWindow{HostID: "host-a", Records: []notify.OutboxRecord{
			{ID: "t1-1", EventID: "host-a/1-x", Target: "t1", TargetName: "研发群", Status: "sent",
				Created: now, Payload: notify.OutboxPayload{Event: notify.EventAgentQuestion, Title: "Argo · 演示工作区 · 完成登录页 等你回答", WS: "ws-a", Run: "run-a", Terminal: "term-a"}},
			{ID: "t1-2", EventID: "host-a/2-y", Target: "t1", TargetName: "研发群", Status: "failed",
				Created: now.Add(time.Second), Error: "HTTP 500", Payload: notify.OutboxPayload{Event: notify.EventAgentError, Title: "另一个工作区出错", WS: "ws-b", Run: "run-b"}},
		}}
	}
	var result struct {
		Items   []activityEvent `json:"items"`
		Sources map[string]any  `json:"sources"`
	}
	e.api("GET", "/api/activity?type=notify&ws=ws-a&run=run-a", nil, &result)
	if len(result.Items) != 1 {
		t.Fatalf("notify/ws/run filter: %+v", result.Items)
	}
	item := result.Items[0]
	if item.Type != activityNotify || item.ID != "notify/t1-1" || item.WS != "ws-a" || item.Run != "run-a" ||
		item.HostID != "host-a" || item.Kind != "sent" || !strings.Contains(item.Text, "研发群") {
		t.Fatalf("notify timeline item: %+v", item)
	}
	if result.Sources["notify"] == nil {
		t.Fatal("notify source is not described")
	}
	e.api("GET", "/api/activity?type=notify", nil, &result)
	if len(result.Items) != 2 {
		t.Fatalf("notify without filters: %+v", result.Items)
	}
	e.api("GET", "/api/activity?type=tool", nil, &result)
	if len(result.Items) != 0 {
		t.Fatal("notify events escaped a different type filter")
	}
}
