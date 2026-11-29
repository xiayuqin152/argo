package server

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"loom/internal/browser"
)

func TestActivityTimelineHardReload(t *testing.T) {
	items := collectBrowserEvents([]browser.AuditEvent{{
		ID: "host/epoch/1", WS: "w1", Run: "run-a", Terminal: "term-a", Tab: "t1",
		Action: "hard_reload", Origin: "https://platform.example", At: time.Now(),
	}})
	if len(items) != 1 || items[0].Kind != "hard_reload" || !strings.Contains(items[0].Text, "硬刷新（忽略缓存）") || items[0].Target.Run != "run-a" {
		t.Fatalf("hard reload timeline: %+v", items)
	}
}

func TestActivityTimelineBrowserFilterAndReadFailure(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, fastTiming())
	now := time.Now().Add(-time.Minute)
	e.s.BrowserAudit = func(from, to time.Time) ([]browser.AuditEvent, error) {
		if now.Before(from) || now.After(to) {
			t.Fatal("timeline did not pass the requested audit window")
		}
		return []browser.AuditEvent{
			{ID: "host-a/epoch-a/1", HostID: "host-a", Epoch: "epoch-a", WS: "ws-a", Run: "ended-run", Terminal: "term-a", Tab: "t1", Action: "current_page", Origin: "https://platform.example", At: now},
			{ID: "host-b/epoch-b/1", HostID: "host-b", Epoch: "epoch-b", WS: "ws-b", Run: "other-run", Tab: "t1", Action: "takeover", Origin: "https://other.example", At: now.Add(time.Second)},
		}, nil
	}
	var result struct {
		Items   []activityEvent `json:"items"`
		Sources map[string]any  `json:"sources"`
	}
	e.api("GET", "/api/activity?type=browser&ws=ws-a&run=ended-run&q=platform.example", nil, &result)
	if len(result.Items) != 1 {
		t.Fatalf("browser/run/workspace/query filter: %+v", result.Items)
	}
	item := result.Items[0]
	if item.Type != "browser" || item.Kind != "current_page" || item.Tab != "t1" || item.HostID != "host-a" || item.Epoch != "epoch-a" || item.Origin != "https://platform.example" || item.Target.Run != "ended-run" || !strings.Contains(item.Text, "复用当前页") {
		t.Fatalf("browser event lost identity or readable action: %+v", item)
	}
	if result.Sources["browser"] == nil {
		t.Fatal("browser audit source is not described")
	}
	e.api("GET", "/api/activity?type=tool", nil, &result)
	if len(result.Items) != 0 {
		t.Fatal("browser events escaped a different type filter")
	}
	e.s.BrowserAudit = func(time.Time, time.Time) ([]browser.AuditEvent, error) {
		return nil, errors.New("audit storage unavailable")
	}
	if w := e.do("GET", "/api/activity?type=browser", nil, bearer); w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "audit storage unavailable") {
		t.Fatalf("audit read failure hidden: %d %s", w.Code, w.Body.String())
	}
}
