package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/sessions"
)

func TestTerminalChatFileReferencesBoundedOnly(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	term, m := notificationAgent(t, e, ws, root)
	transcript := providers.ClaudeTranscriptPath(providers.NativeHome(m), root, m.RootSessionID)
	text := "文件引用：@\"/work/中文 \\\"文档\\\".txt\"\n[file](file:///work/other%20file.pdf) [remote](file://remote/work/no.txt)\n文件引用：@\"/work/a\x00b.txt\"\n[file](file:///work/a\x00b.txt) [near](/work/near.txt)"
	record := map[string]any{"type": "user", "uuid": "native-file-ref", "message": map[string]any{"content": text}}
	native, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	write(t, transcript, string(native)+"\n")
	base := "/api/terminals/" + term.ID + "/chat"
	query := "?bounded=1&after=0:0&session=" + url.QueryEscape(m.RootSessionID)
	w := e.do(http.MethodGet, base+query, nil, bearer)
	var page sessions.BoundedChatPage
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || w.Code != http.StatusOK || w.Body.Len() > 1<<20 || len(page.Items) != 1 {
		t.Fatalf("bounded handler: code=%d bytes=%d err=%v body=%s", w.Code, w.Body.Len(), err, w.Body)
	}
	want := []sessions.ChatFileReference{
		{Path: "/work/中文 \"文档\".txt", Name: "中文 \"文档\".txt", Origin: "text-reference"},
		{Path: "/work/other file.pdf", Name: "other file.pdf", Origin: "text-reference"},
		{Path: "/work/near.txt", Name: "near.txt", Origin: "text-reference"},
	}
	item := page.Items[0]
	if item.ID != "native-file-ref" || item.Text != strings.ReplaceAll(text, "\x00", "") || item.Cursor != "0:0" || item.Offset != 0 || item.Truncated || !reflect.DeepEqual(item.FileRefs, want) {
		t.Fatalf("native item/ref contract: %+v want %+v", item, want)
	}
	if page.Identity.Session != m.RootSessionID || page.Identity.Run != m.ID || page.Start != "0:0" || page.Newer || page.Older {
		t.Fatalf("native identity/span changed: %+v", page)
	}
	// The legacy response stays byte-for-byte equal to its established item
	// projection, and contains no newly inferred attachment field.
	w = e.do(http.MethodGet, base+"?after=0", nil, bearer)
	var legacy struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &legacy); err != nil || w.Code != http.StatusOK || len(legacy.Items) != 1 {
		t.Fatalf("legacy handler: %d %s err=%v", w.Code, w.Body, err)
	}
	wantLegacy, _ := json.Marshal(providers.ChatRecord("claude", record)[0])
	if string(legacy.Items[0]) != string(wantLegacy) {
		t.Fatalf("legacy item changed: got %s want %s", legacy.Items[0], wantLegacy)
	}
	if w := e.do(http.MethodGet, base+query, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("chat auth: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodGet, base+"?bounded=1&session=stale", nil, bearer); w.Code != http.StatusConflict {
		t.Fatalf("session guard: %d %s", w.Code, w.Body)
	}
}
