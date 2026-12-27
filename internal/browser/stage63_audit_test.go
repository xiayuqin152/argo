package browser

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestTrimAuditEventsDropsEmptyReconnectEpochsBeforeRealHistory(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	var items []AuditEvent
	// 5 real browsing events in epoch e0.
	for i := range 5 {
		items = append(items, AuditEvent{
			ID: fmt.Sprintf("h1/e0/%d", i+1), HostID: "h1", Epoch: "e0",
			WS: "ws-1", Tab: "t1", Action: "navigate", Origin: "https://example.com",
			At: t0.Add(time.Duration(i) * time.Second),
		})
	}
	// 1,200 empty reconnect-only epochs (2,400 grant/revoke events > MaxAuditEvents=2000).
	for ep := 1; ep <= 1200; ep++ {
		epID := fmt.Sprintf("e%d", ep)
		items = append(items,
			AuditEvent{ID: "h1/" + epID + "/1", HostID: "h1", Epoch: epID, WS: AllWorkspaces, Action: "grant", At: t0.Add(time.Duration(10+ep*2) * time.Second)},
			AuditEvent{ID: "h1/" + epID + "/2", HostID: "h1", Epoch: epID, WS: AllWorkspaces, Action: "revoke", At: t0.Add(time.Duration(11+ep*2) * time.Second)},
		)
	}
	// Live epoch e-live must never be dropped.
	items = append(items, AuditEvent{
		ID: "h1/e-live/1", HostID: "h1", Epoch: "e-live", WS: AllWorkspaces, Action: "grant", At: t0.Add(3000 * time.Second),
	})

	trimmed := trimAuditEvents(items, "h1", "e-live", MaxAuditEvents)
	if len(trimmed) > MaxAuditEvents {
		t.Fatalf("len(trimmed) = %d, want <= %d", len(trimmed), MaxAuditEvents)
	}
	realKept := 0
	liveKept := false
	for _, e := range trimmed {
		if e.Epoch == "e0" && e.Action == "navigate" {
			realKept++
		}
		if e.Epoch == "e-live" {
			liveKept = true
		}
	}
	if realKept != 5 {
		t.Fatalf("real navigate events kept = %d, want all 5 preserved", realKept)
	}
	if !liveKept {
		t.Fatal("live epoch grant event was dropped")
	}
}

func TestFormatCLISeparatesOpenStdoutFromNotices(t *testing.T) {
	payload := map[string]any{
		"crashed": true,
		"reused":  true,
		"tab":     map[string]any{"id": "t42", "url": "https://example.com/app"},
	}
	stdout, stderr := FormatCLI("open", payload)
	if stdout != "t42\thttps://example.com/app\n" {
		t.Fatalf("FormatCLI stdout = %q, want pure tab+url line", stdout)
	}
	if !strings.Contains(stderr, "崩溃过") || !strings.Contains(stderr, "已有同一页面") {
		t.Fatalf("FormatCLI stderr = %q, missing crashed/reused notices", stderr)
	}
	// Format() itself remains combined for MCP callers.
	combined := Format("open", payload)
	if !strings.Contains(combined, "t42\thttps://example.com/app\n") || !strings.Contains(combined, "已有同一页面") {
		t.Fatalf("Format combined changed: %q", combined)
	}
}
