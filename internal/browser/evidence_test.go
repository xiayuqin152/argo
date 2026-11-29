package browser

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestEvidenceRequiresBrowserSession(t *testing.T) {
	e, f := sessionBrowser(t)
	page, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, "https://user-page/", false)
	status, out := bearerRequest(t, e, "POST", "/api/browser/evidence?ws=w1", map[string]any{"tab": page.ID})
	if status != 403 || !strings.Contains(fmt.Sprint(out["error"]), "只有网页里的用户") {
		t.Fatalf("bearer evidence: %d %+v", status, out)
	}
	expectNoHostCommand(t, e)
}

func TestEvidenceReadsExistingOperationsAsRedactedUser(t *testing.T) {
	e, f := sessionBrowser(t)
	page, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, "https://user-page/", false)
	type answer struct {
		status int
		out    map[string]any
	}
	done := make(chan answer, 1)
	go func() {
		status, out := userPageRequest(t, e, "POST", "/api/browser/evidence?ws=w1", map[string]any{"tab": page.ID})
		done <- answer{status, out}
	}()
	for i, op := range []string{"snapshot", "console", "network"} {
		m := f.nextCommand()
		if m.Op != op || messageTabID(m.Tab) != page.ID || m.Caller["user"] != true || m.Caller["run"] != "" {
			t.Fatalf("evidence command %d: %+v", i, m)
		}
		switch op {
		case "snapshot":
			if m.Args["viewport"] != true || m.Args["max"] != float64(evidenceSnapshotLines) {
				t.Fatalf("snapshot args: %+v", m.Args)
			}
			f.reply(f.commandID(m), map[string]any{"snapshot": "可见文本 password=hunter2!", "title": "内部平台", "url": "https://example.test/?token=abcdef123456!"})
		case "console":
			if m.Args["errors"] != true || m.Args["limit"] != float64(evidenceObserveLines) {
				t.Fatalf("console args: %+v", m.Args)
			}
			f.reply(f.commandID(m), map[string]any{"entries": []any{map[string]any{"seq": 1, "level": "error", "text": "token=abcdef123456!"}}, "total": 1})
		case "network":
			if m.Args["failed"] != true || m.Args["limit"] != float64(evidenceObserveLines) {
				t.Fatalf("network args: %+v", m.Args)
			}
			f.reply(f.commandID(m), map[string]any{"entries": []any{map[string]any{"seq": 2, "method": "GET", "url": "https://example.test/api?password=hunter2!", "status": 500}}, "total": 1})
		}
	}
	got := <-done
	if got.status != 200 || got.out["tab"] != page.ID || got.out["capturedAt"] == "" {
		t.Fatalf("evidence response: %d %+v", got.status, got.out)
	}
	encoded, _ := json.Marshal(got.out)
	text := string(encoded)
	for _, secret := range []string{"hunter2", "abcdef123456"} {
		if strings.Contains(text, secret) {
			t.Fatalf("unredacted %q in %s", secret, text)
		}
	}
	if !strings.Contains(text, "可见文本") || !strings.Contains(text, "***") {
		t.Fatalf("evidence content missing: %s", text)
	}
}

func TestScrubObservationsBoundsBytesAndKeepsNewest(t *testing.T) {
	entries := make([]any, 30)
	for i := range entries {
		entries[i] = map[string]any{"seq": i + 1, "text": strings.Repeat("界", 1500)}
	}
	got := scrubObservations(map[string]any{"entries": entries, "total": len(entries)}).(map[string]any)
	kept := got["entries"].([]any)
	if len(kept) == 0 || len(kept) >= len(entries) || got["evidenceTruncated"] != true {
		t.Fatalf("bounded entries: %d/%d %+v", len(kept), len(entries), got)
	}
	first := kept[0].(map[string]any)
	last := kept[len(kept)-1].(map[string]any)
	start := 30 - len(kept) + 1
	if first["seq"] != start || last["seq"] != 30 || len(first["text"].(string)) > evidenceStringBytes {
		t.Fatalf("newest whole entries changed: first=%v last=%v", first["seq"], last["seq"])
	}
	encoded, _ := json.Marshal(kept)
	if len(encoded) > evidenceObserveBytes+4096 { // one whole entry may cross the budget
		t.Fatalf("observation bytes = %d", len(encoded))
	}
	if got["total"] != 30 {
		t.Fatalf("total should retain the match count: %v", got["total"])
	}
}

func TestScrubTextRedactsBeforeUTF8Truncation(t *testing.T) {
	got := scrubText(strings.Repeat("界", 40)+" password=hunter2!"+strings.Repeat("x", 5000), 100)
	if !utf8.ValidString(got) || strings.Contains(got, "hunter2") || !strings.HasSuffix(got, "…[截断]") || len(got) > 100 {
		t.Fatalf("scrubText = %q (%d bytes)", got, len(got))
	}
}
