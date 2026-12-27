package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/ptyd"
)

func TestTerminalChatNavigationBoundSearchAndAround(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	term, m := notificationAgent(t, e, ws, root)
	path := providers.ClaudeTranscriptPath(providers.NativeHome(m), root, m.RootSessionID)
	var b strings.Builder
	add := func(v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	blocks := make([]any, 901)
	for i := range blocks {
		blocks[i] = map[string]any{"type": "text", "text": fmt.Sprintf("early-needle Block%d", i)}
	}
	add(map[string]any{"type": "assistant", "uuid": "giant", "message": map[string]any{"content": blocks}})
	questionOffset := int64(b.Len())
	add(map[string]any{"type": "user", "uuid": "question", "message": map[string]any{"content": "question-only"}})
	for i := range 650 {
		add(map[string]any{"type": "assistant", "uuid": fmt.Sprintf("later-%d", i), "message": map[string]any{"content": "later message"}})
	}
	write(t, path, b.String())
	other := providers.ClaudeTranscriptPath(providers.NativeHome(m), root, "other-native-session")
	write(t, other, `{"type":"user","uuid":"foreign","message":{"content":"foreign-only"}}`+"\n")
	base := "/api/terminals/" + term.ID + "/chat"
	var page struct {
		Identity         terminalAgentIdentity
		Items            []providers.ChatItem
		Start, End, Size int64
		Older, Newer     bool
	}
	e.api("GET", base+"/navigation?q=early-needle", nil, &page)
	if page.Identity.Session != m.RootSessionID || len(page.Items) != 901 || page.Start != 0 || page.End != int64(b.Len()) {
		t.Fatalf("cross-page search: items=%d span=%d/%d/%d identity=%+v", len(page.Items), page.Start, page.End, page.Size, page.Identity)
	}
	hit := page.Items[400]
	e.api("GET", base+"?around=0&session="+m.RootSessionID, nil, &page)
	if len(page.Items) != 901 || page.Items[400].ID != hit.ID || page.Items[400].Offset != 0 || !page.Newer {
		t.Fatalf("precise around zero: items=%d newer=%v", len(page.Items), page.Newer)
	}
	e.api("GET", base+"/navigation?role=user", nil, &page)
	if len(page.Items) != 1 || page.Items[0].Text != "question-only" || page.Items[0].Offset != questionOffset {
		t.Fatalf("directory: %+v", page.Items)
	}
	e.api("GET", base+"/navigation?q=foreign-only", nil, &page)
	if len(page.Items) != 0 {
		t.Fatalf("search escaped bound session: %+v", page.Items)
	}
	for _, q := range []string{"/navigation?role=system", "/navigation?around=0", "?around=", "?around=-1", "?around=0&after=0", "?before=0&around=0", "/navigation?before=1", "?around=1"} {
		w := e.do("GET", base+q, nil, bearer)
		want := http.StatusBadRequest
		if q == "/navigation?before=1" || q == "?around=1" {
			want = http.StatusConflict
		}
		if w.Code != want {
			t.Fatalf("%s: %d %s", q, w.Code, w.Body)
		}
	}
	w := e.do("GET", base+"/navigation?session=old-session&q=needle", nil, bearer)
	if w.Code != http.StatusConflict {
		t.Fatalf("stale navigation: %d %s", w.Code, w.Body)
	}
	w = e.do("GET", base+"/navigation?q=needle", nil, bearer)
	if strings.Contains(w.Body.String(), e.home) {
		t.Fatal("native path leaked")
	}
}

func TestTerminalChatNavigationCodexUserNoticeAndCompaction(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)

	sid := "019a0000-0000-4000-8000-000000000505"
	codexTranscript := filepath.Join(e.home, ".codex", "sessions", "2026", "12", "01", "rollout-2026-12-01T10-00-00-"+sid+".jsonl")
	var sb strings.Builder
	addRaw := func(line string) int64 {
		off := int64(sb.Len())
		sb.WriteString(line)
		sb.WriteByte('\n')
		return off
	}
	addRaw(`{"type":"session_meta","timestamp":"2026-12-01T10:00:00Z","payload":{"id":"` + sid + `","cwd":"` + root + `"}}`)
	addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:00:01Z","payload":{"type":"message","id":"cx-u1","role":"user","cwd":"` + root + `","content":[{"type":"input_text","text":"Deploy service"}]}}`)
	offBare := addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:00:02Z","payload":{"type":"function_call","id":"fc_srv_bare","call_id":"call_srv_bare","name":"send_message_to_user_async","cwd":"` + root + `","arguments":"{\"message\":\"Progress HTTP_NOTICE_ALPHA complete\"}"}}`)
	offFn := addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:00:03Z","payload":{"type":"function_call","id":"fc_srv_fn","call_id":"call_srv_fn","name":"functions.send_message_to_user_async","cwd":"` + root + `","arguments":"{\"message\":\"Progress HTTP_NOTICE_BETA complete\"}"}}`)
	offLate := addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:00:04Z","payload":{"type":"function_call","id":"fc_srv_late","call_id":"call_srv_late","arguments":"{\"message\":\"` + strings.Repeat("k", 4400) + ` HTTP_NOTICE_LATE\"}","name":"send_message_to_user_async"}}`)
	addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:00:05Z","payload":{"type":"function_call","id":"fc_srv_bad","call_id":"call_srv_bad","name":"mcp__team__send_message_to_user_async","arguments":"{\"message\":\"HTTP_EXCLUDED_NOTICE\"}"}}`)
	addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:00:06Z","payload":{"type":"function_call","id":"fc_srv_malformed","call_id":"call_srv_malformed","name":"send_message_to_user_async","arguments":"{\"message\":\"HTTP_EXCLUDED_NOTICE"}}`)
	addRaw(`{"type":"response_item","timestamp":"2026-12-01T10:00:07Z","metadata":{"compaction_output":true},"payload":{"type":"message","id":"cmp_srv","role":"assistant","content":[{"type":"output_text","text":"## Handoff Summary\nHTTP_COMPACTION_HIDDEN"}]}}`)
	write(t, codexTranscript, sb.String())

	var shell terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root, "command": []string{"/bin/sh", "-c", "sleep 60"}}, &shell)

	origLive := chatLiveUnmanagedIdentity
	t.Cleanup(func() { chatLiveUnmanagedIdentity = origLive })
	chatLiveUnmanagedIdentity = func(s *Server, info ptyd.Info) (string, string, string, terminalAgentIdentity, string) {
		if info.ID == shell.ID {
			return "codex", sid, "process", terminalAgentIdentity{Engine: "codex", Session: sid, PID: info.PID, Start: "s1", Started: time.Now().UTC()}, codexTranscript
		}
		return origLive(s, info)
	}

	base := "/api/terminals/" + shell.ID + "/chat"
	var nav struct {
		Identity         terminalAgentIdentity
		Items            []providers.ChatItem
		Start, End, Size int64
	}
	for _, tc := range []struct {
		query  string
		wantID string
		wantAt int64
	}{
		{"HTTP_NOTICE_ALPHA", "fc_srv_bare", offBare},
		{"HTTP_NOTICE_BETA", "fc_srv_fn", offFn},
		{"HTTP_NOTICE_LATE", "fc_srv_late", offLate},
	} {
		nav = struct {
			Identity         terminalAgentIdentity
			Items            []providers.ChatItem
			Start, End, Size int64
		}{}
		e.api("GET", fmt.Sprintf("%s/navigation?session=%s&q=%s&role=assistant", base, sid, tc.query), nil, &nav)
		if len(nav.Items) != 1 || nav.Items[0].ID != tc.wantID || nav.Items[0].Offset != tc.wantAt || nav.Items[0].Type != "message" || nav.Items[0].Role != "assistant" {
			t.Fatalf("query=%s nav=%+v", tc.query, nav.Items)
		}
		nav.Items = nil
		e.api("GET", fmt.Sprintf("%s/navigation?session=%s&q=%s&role=user", base, sid, tc.query), nil, &nav)
		if len(nav.Items) != 0 {
			t.Fatalf("query=%s role=user leaked notice: %+v", tc.query, nav.Items)
		}
		var around struct {
			Items []providers.ChatItem
		}
		e.api("GET", fmt.Sprintf("%s?session=%s&around=%d", base, sid, tc.wantAt), nil, &around)
		matched := false
		for _, it := range around.Items {
			if it.ID == tc.wantID && it.Offset == tc.wantAt {
				matched = true
			}
		}
		if !matched {
			t.Fatalf("query=%s around=%d missing ID %q in %+v", tc.query, tc.wantAt, tc.wantID, around.Items)
		}
	}

	for _, q := range []string{"HTTP_EXCLUDED_NOTICE", "HTTP_COMPACTION_HIDDEN"} {
		nav.Items = nil
		e.api("GET", fmt.Sprintf("%s/navigation?session=%s&q=%s", base, sid, q), nil, &nav)
		if len(nav.Items) != 0 {
			t.Fatalf("query=%s unexpectedly matched: %+v", q, nav.Items)
		}
	}
}
