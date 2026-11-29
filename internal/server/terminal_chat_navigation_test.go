package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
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
