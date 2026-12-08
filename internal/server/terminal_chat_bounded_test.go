package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/sessions"
)

func TestTerminalChatBoundedRouteAndLegacy(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	term, m := notificationAgent(t, e, ws, root)
	path := providers.ClaudeTranscriptPath(providers.NativeHome(m), root, m.RootSessionID)
	base := "/api/terminals/" + term.ID + "/chat"
	w := e.do("GET", base+"?bounded=1", nil, bearer)
	var fresh struct {
		Bounded   bool
		ByteLimit int
		Fresh     bool
		Waiting   string
		Identity  terminalAgentIdentity
		Start     string
		End       string
		Items     []sessions.BoundedChatItem
	}
	if err := json.Unmarshal(w.Body.Bytes(), &fresh); err != nil || w.Code != http.StatusOK || !fresh.Bounded || fresh.ByteLimit != 1<<20 || !fresh.Fresh || fresh.Waiting != "" || !fresh.Identity.Valid() || fresh.Identity.Session != m.RootSessionID || fresh.Start != "0:0" || fresh.End != "0:0" || len(fresh.Items) != 0 {
		t.Fatalf("fresh bounded empty page mismatch: %d %s", w.Code, w.Body)
	}
	write(t, path, "")
	f, err := os.OpenFile(path, os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	encoder := json.NewEncoder(f)
	for i := range 70 {
		if err := encoder.Encode(map[string]any{"type": "user", "uuid": fmt.Sprintf("u-%02d", i), "message": map[string]any{"content": strings.Repeat("u", 256<<10)}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	read := func(query string) sessions.BoundedChatPage {
		t.Helper()
		w := e.do("GET", base+"?bounded=1&session="+url.QueryEscape(m.RootSessionID)+query, nil, bearer)
		var page sessions.BoundedChatPage
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || w.Code != http.StatusOK || w.Body.Len() > 1<<20 || !page.Bounded || page.ByteLimit != 1<<20 || page.Identity.Session != m.RootSessionID {
			t.Fatalf("bounded HTTP body: code=%d bytes=%d err=%v", w.Code, w.Body.Len(), err)
		}
		return page
	}
	for _, forward := range []bool{false, true} {
		query := ""
		if forward {
			query = "&after=0:0"
		}
		seen := map[string]bool{}
		pages := 0
		for {
			page := read(query)
			pages++
			for _, item := range page.Items {
				if seen[item.ID] || !item.Truncated || len(item.TruncatedFields) == 0 {
					t.Fatalf("duplicate or unmarked large block: %s", item.ID)
				}
				seen[item.ID] = true
			}
			if forward && !page.Newer || !forward && !page.Older {
				break
			}
			if pages > 70 {
				t.Fatal("HTTP cursor failed to advance")
			}
			query = "&before=" + url.QueryEscape(page.Start)
			if forward {
				query = "&after=" + url.QueryEscape(page.End)
			}
		}
		if len(seen) != 70 || pages < 2 {
			t.Fatalf("HTTP history forward=%v: %d records in %d pages", forward, len(seen), pages)
		}
	}
	// The unmodified default path still returns its full, >16 MiB legal page.
	w = e.do("GET", base, nil, bearer)
	var legacy struct {
		Bounded          bool
		Items            []providers.ChatItem
		Start, End, Size int64
	}
	if err := json.Unmarshal(w.Body.Bytes(), &legacy); err != nil || w.Code != http.StatusOK || legacy.Bounded || len(legacy.Items) != 70 || w.Body.Len() <= 16<<20 {
		t.Fatalf("legacy page changed: code=%d items=%d bytes=%d err=%v", w.Code, len(legacy.Items), w.Body.Len(), err)
	}
	blocks := make([]any, 901)
	for i := range blocks {
		blocks[i] = map[string]any{"type": "text", "text": fmt.Sprintf("Block%d", i)}
	}
	raw, err := json.Marshal(map[string]any{"type": "assistant", "uuid": "multi", "message": map[string]any{"content": blocks}})
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, string(raw)+"\n")
	page := read("&after=0:300")
	if len(page.Items) != 300 || page.Items[0].ID != "multi:300" || page.Start != "0:300" || page.End != "0:600" {
		t.Fatalf("block cursor not routed: span=%s/%s items=%d", page.Start, page.End, len(page.Items))
	}
	page = read("&before=0:300")
	if len(page.Items) != 300 || page.Items[299].ID != "multi:299" || page.Start != "0:0" || page.End != "0:300" {
		t.Fatal("backward block cursor not routed")
	}
	page = read("&around=0:450")
	if page.Items[0].ID != "multi:450" {
		t.Fatal("around block cursor not routed")
	}
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"?bounded=0", http.StatusBadRequest},
		{"?bounded=", http.StatusBadRequest},
		{"?bounded=1&bounded=1", http.StatusBadRequest},
		{"/navigation?bounded=1", http.StatusBadRequest},
		{"?bounded=1&before=0:0&after=0:0", http.StatusBadRequest},
		{"?bounded=1&around=", http.StatusBadRequest},
		{"?bounded=1&after=0:0&after=0:1", http.StatusBadRequest},
		{"?bounded=1&before=0", http.StatusConflict},
		{"?bounded=1&after=1:0", http.StatusConflict},
		{"?bounded=1&after=-1:0", http.StatusConflict},
		{"?bounded=1&after=0:901", http.StatusConflict},
		{fmt.Sprintf("?bounded=1&after=%d:1", len(raw)+1), http.StatusConflict},
		{fmt.Sprintf("?bounded=1&after=%d:0", len(raw)+2), http.StatusConflict},
		{"?bounded=1&session=old-session", http.StatusConflict},
	} {
		w := e.do("GET", base+tc.query, nil, bearer)
		if w.Code != tc.want {
			t.Fatalf("%s: got %d want %d: %s", tc.query, w.Code, tc.want, w.Body)
		}
	}
	if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: "replacement-native"}); err != nil {
		t.Fatal(err)
	}
	w = e.do("GET", base+"?bounded=1&after=0:300&session="+url.QueryEscape(m.RootSessionID), nil, bearer)
	if w.Code != http.StatusConflict {
		t.Fatalf("session switch accepted stale cursor: %d %s", w.Code, w.Body)
	}
}
