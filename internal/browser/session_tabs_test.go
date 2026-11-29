package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sessionBrowser(t *testing.T) (*brokerEnv, *fakeHost) {
	t.Helper()
	e := newBrokerEnv(t)
	f := e.dial(t)
	t.Cleanup(func() { _ = f.conn.CloseNow() })
	e.waitReady(t, f)
	f.grant(AllWorkspaces)
	return e, f
}

func replySessionPage(f *fakeHost, m hostMessage) {
	id := messageTabID(m.Tab)
	url := m.Args["url"].(string)
	st := map[string]any{"url": url, "title": "Page " + url, "loading": false, "seq": uint64(10 + f.commandID(m))}
	if m.Op == "open" {
		f.reply(f.commandID(m), map[string]any{"tabState": st})
	} else {
		f.send(map[string]any{"type": "state", "tab": id, "seq": st["seq"], "fields": map[string]any{"url": url, "title": st["title"]}})
		f.reply(f.commandID(m), map[string]any{"page": map[string]any{"url": url, "title": st["title"]}})
	}
}

func sessionOpenPage(t *testing.T, e *brokerEnv, f *fakeHost, c Caller, url string, fresh bool) (Tab, string) {
	t.Helper()
	a, _ := json.Marshal(map[string]any{"url": url, "new": fresh})
	ch := e.doAsync(c, Params{Op: "open", Args: a})
	m := f.nextCommand()
	if m.Op != "open" && m.Op != "goto" {
		t.Fatalf("unexpected command: %+v", m)
	}
	replySessionPage(f, m)
	r := <-ch
	if r.err != nil {
		t.Fatal(r.err)
	}
	return r.v.(map[string]any)["tab"].(Tab), m.Op
}

func groupRequest(t *testing.T, e *brokerEnv, method, ws, id, body string) (int, []byte) {
	t.Helper()
	p := "/api/browser/groups"
	if id != "" {
		p += "/" + id
	}
	req, err := http.NewRequest(method, e.srv.URL+p+"?ws="+ws, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+brokerToken)
	req.Header.Set("Content-Type", "application/json")
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	return r.StatusCode, b
}

func TestSessionBrowserOpen(t *testing.T) {
	t.Run("reuse and explicit new page survive restart", func(t *testing.T) {
		e, f := sessionBrowser(t)
		c := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
		first, _ := sessionOpenPage(t, e, f, c, "https://one/", false)
		for _, url := range []string{"https://two/", "https://three/"} {
			page, op := sessionOpenPage(t, e, f, c, url, false)
			if op != "goto" || page.ID != first.ID || page.Group != first.Group || page.URL != url {
				t.Fatalf("default open did not reuse: %+v (%s)", page, op)
			}
		}
		second, op := sessionOpenPage(t, e, f, c, "https://new/", true)
		if op != "open" || second.ID == first.ID || second.Group != first.Group {
			t.Fatalf("new page escaped group: %+v", second)
		}
		page, _ := sessionOpenPage(t, e, f, c, "https://current/", false)
		if page.ID != second.ID {
			t.Fatal("new page was not made current")
		}
		// Selecting a page in the UI also changes the session's default page.
		f.send(map[string]any{"type": "ui", "requestId": "select-first", "ws": "w1", "tab": first.ID, "action": "activate"})
		if !f.readType("uiResult").OK {
			t.Fatal("activate failed")
		}
		page, _ = sessionOpenPage(t, e, f, c, "https://selected/", false)
		if page.ID != first.ID {
			t.Fatal("open ignored the selected page")
		}
		h2, err := New(Options{Layout: Layout{State: e.dir}})
		if err != nil {
			t.Fatal(err)
		}
		defer h2.Close()
		g := h2.callerGroupLocked(c)
		if g == nil || g.ID != first.Group || g.Current != first.ID || g.Terminal != "term1" || len(h2.state.Tabs) != 2 || len(h2.state.Groups) != 1 {
			t.Fatalf("binding was not persisted: %+v", h2.state)
		}
	})
	t.Run("two concurrent runs cannot claim a user group or each other's group", func(t *testing.T) {
		e, f := sessionBrowser(t)
		user, _ := sessionOpenPage(t, e, f, Caller{WS: "w1", User: true}, "https://user/", false)
		ca, cb := mustCaller("w1", "a"), mustCaller("w1", "b")
		a := e.doAsync(ca, Params{Op: "open", Args: json.RawMessage(`{"url":"https://a/"}`)})
		b := e.doAsync(cb, Params{Op: "open", Args: json.RawMessage(`{"url":"https://b/"}`)})
		// Both commands must arrive before either reply: no global open lock.
		ma, mb := f.nextCommand(), f.nextCommand()
		replySessionPage(f, mb)
		replySessionPage(f, ma)
		ra, rb := <-a, <-b
		if ra.err != nil || rb.err != nil {
			t.Fatalf("concurrent open: %v / %v", ra.err, rb.err)
		}
		ta, tb := ra.v.(map[string]any)["tab"].(Tab), rb.v.(map[string]any)["tab"].(Tab)
		if ta.Group == tb.Group || ta.Group == user.Group || tb.Group == user.Group {
			t.Fatal("sessions shared a group")
		}
		for i, c := range []Caller{ca, cb} {
			page, op := sessionOpenPage(t, e, f, c, fmt.Sprintf("https://next%d/", i), false)
			want := []Tab{ta, tb}[i]
			if page.ID != want.ID || op != "goto" {
				t.Fatal("session current was stolen")
			}
		}
		if _, err := e.h.Do(context.Background(), ca, Params{Op: "use", Tab: user.ID}); faultCode(err) != "forbidden" {
			t.Fatalf("agent claimed user group: %v", err)
		}
	})
	t.Run("same session concurrent first opens create one page", func(t *testing.T) {
		e, f := sessionBrowser(t)
		c := mustCaller("w1", "a")
		a := e.doAsync(c, Params{Op: "open", Args: json.RawMessage(`{"url":"https://a/"}`)})
		b := e.doAsync(c, Params{Op: "open", Args: json.RawMessage(`{"url":"https://b/"}`)})
		m := f.nextCommand()
		replySessionPage(f, m)
		m = f.nextCommand()
		replySessionPage(f, m)
		ra, rb := <-a, <-b
		if ra.err != nil || rb.err != nil {
			t.Fatalf("same session: %v / %v", ra.err, rb.err)
		}
		ta, tb := ra.v.(map[string]any)["tab"].(Tab), rb.v.(map[string]any)["tab"].(Tab)
		if ta.ID != tb.ID || m.Op != "goto" {
			t.Fatal("parallel first opens made duplicate pages")
		}
	})
	t.Run("manual terminal and external CLI sessions are independent", func(t *testing.T) {
		e, f := sessionBrowser(t)
		seen := map[string]bool{}
		for _, c := range []Caller{{WS: "w1", Terminal: "term1"}, {WS: "w1", Terminal: "term2"}, {WS: "w1", Session: "42:start"}, {WS: "w1", Session: "43:start"}} {
			first, _ := sessionOpenPage(t, e, f, c, "https://first/", false)
			next, op := sessionOpenPage(t, e, f, c, "https://next/", false)
			if first.ID != next.ID || op != "goto" || first.Owner == "user" || seen[first.Group] {
				t.Fatalf("manual caller lost identity: %+v %+v", c, next)
			}
			seen[first.Group] = true
		}
	})
	t.Run("user closes group then agent rebinds", func(t *testing.T) {
		e, f := sessionBrowser(t)
		c := mustCaller("w1", "a")
		first, _ := sessionOpenPage(t, e, f, c, "https://first/", false)
		if status, b := groupRequest(t, e, "DELETE", "w1", first.Group, ""); status != 200 {
			t.Fatalf("close: %d %s", status, b)
		}
		next, op := sessionOpenPage(t, e, f, c, "https://next/", false)
		if op != "open" || next.Group == first.Group || next.ID == first.ID {
			t.Fatalf("did not rebind: %+v", next)
		}
	})
	t.Run("takeover still blocks default navigation", func(t *testing.T) {
		e, f := sessionBrowser(t)
		c := mustCaller("w1", "a")
		page, _ := sessionOpenPage(t, e, f, c, "https://first/", false)
		f.send(map[string]any{"type": "ui", "requestId": "hold", "ws": "w1", "tab": page.ID, "action": "takeover", "active": true})
		f.readType("uiResult")
		_, err := e.h.Do(context.Background(), c, Params{Op: "open", Args: json.RawMessage(`{"url":"https://next/"}`)})
		if faultCode(err) != "takeover" {
			t.Fatalf("takeover bypass: %v", err)
		}
	})
}

func TestBrowserGroupMetadata(t *testing.T) {
	e, f := sessionBrowser(t)
	c := mustCaller("w1", "a")
	page, _ := sessionOpenPage(t, e, f, c, "https://first/", false)
	if status, b := groupRequest(t, e, "PATCH", "w1", page.Group, `{"name":"我的任务"}`); status != 200 {
		t.Fatalf("rename: %d %s", status, b)
	}
	sessionOpenPage(t, e, f, c, "https://new-title/", false)
	sessionOpenPage(t, e, f, c, "https://another-page/", true)
	h2, err := New(Options{Layout: Layout{State: e.dir}})
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	if g := h2.callerGroupLocked(c); g == nil || g.Name != "我的任务" {
		t.Fatalf("title overwrote saved group name: %+v", g)
	}
	for _, method := range []string{"PATCH", "DELETE"} {
		if status, _ := groupRequest(t, e, method, "w2", page.Group, `{"name":"wrong"}`); status != 404 {
			t.Fatalf("cross workspace %s: %d", method, status)
		}
	}
	if status, _ := groupRequest(t, e, "PATCH", "w1", page.Group, `{"name":""}`); status != 200 {
		t.Fatal("clear name failed")
	}
}

func TestBrowserGroupDeleteReceipt(t *testing.T) {
	seed := func(t *testing.T) *brokerEnv {
		t.Helper()
		e := newBrokerEnv(t)
		e.h.mu.Lock()
		e.h.state.Revision, e.h.state.Next = 11, 7
		e.h.state.Groups = []Group{{ID: "b1", WS: "w1", Current: "t2"}, {ID: "b4", WS: "w2", Current: "t5"}}
		e.h.state.Tabs = []Tab{
			{ID: "t2", WS: "w1", Group: "b1", URL: "https://first/", Owner: "user", Created: "2026-11-13T01:00:00Z"},
			{ID: "t3", WS: "w1", Group: "b1", URL: "https://unseen/", Owner: "user", Created: "2026-11-13T01:01:00Z"},
			{ID: "t5", WS: "w2", Group: "b4", URL: "https://keep/", Owner: "user", Created: "2026-11-13T01:02:00Z"},
		}
		err := e.h.saveLocked()
		e.h.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	type receipt struct {
		OK      bool `json:"ok"`
		Closure *struct {
			Epoch    string              `json:"epoch"`
			Revision uint64              `json:"revision"`
			Tabs     []map[string]string `json:"tabs"`
			Live     []map[string]string `json:"live"`
		} `json:"closure"`
	}
	for _, connected := range []bool{false, true} {
		t.Run(fmt.Sprintf("hello_pending_%t", connected), func(t *testing.T) {
			e := seed(t)
			epoch := ""
			if connected {
				// hello has the pre-delete revision and both members, but no
				// ready was sent, so DELETE cannot broadcast its new catalog.
				f := e.dial(t)
				t.Cleanup(func() { _ = f.conn.CloseNow() })
				epoch = f.epoch
				if f.rev != 11 || e.hostReady(f) {
					t.Fatal("expected an unready host with the old hello")
				}
			}
			status, body := groupRequest(t, e, "DELETE", "w1", "b1", "")
			var result receipt
			if err := json.Unmarshal(body, &result); err != nil || status != http.StatusOK || !result.OK || result.Closure == nil {
				t.Fatalf("delete: %d %s (%v)", status, body, err)
			}
			c := result.Closure
			if c.Epoch != epoch || c.Revision != 14 || len(c.Tabs) != 2 ||
				len(c.Live) != 1 || c.Live[0]["id"] != "t5" || c.Live[0]["created"] != "2026-11-13T01:02:00Z" ||
				c.Tabs[0]["id"] != "t2" || c.Tabs[0]["created"] != "2026-11-13T01:00:00Z" ||
				c.Tabs[1]["id"] != "t3" || c.Tabs[1]["created"] != "2026-11-13T01:01:00Z" {
				t.Fatalf("receipt lost committed membership/identity: %s", body)
			}
			persisted, err := loadCatalog(e.dir)
			if err != nil || persisted.Revision != c.Revision || len(persisted.Tabs) != 1 || persisted.Tabs[0].ID != "t5" ||
				len(persisted.Groups) != 1 || persisted.Groups[0].ID != "b4" {
				t.Fatalf("receipt disagrees with committed catalog: %+v (%v)", persisted, err)
			}
			status, body = groupRequest(t, e, "DELETE", "w1", "b1", "")
			var failed map[string]json.RawMessage
			if err := json.Unmarshal(body, &failed); err != nil || status != http.StatusNotFound || failed["closure"] != nil {
				t.Fatalf("repeated DELETE invented a receipt: %d %s", status, body)
			}
		})
	}
	t.Run("empty_group", func(t *testing.T) {
		e := newBrokerEnv(t)
		status, body := groupRequest(t, e, "POST", "w1", "", "")
		var group Group
		if err := json.Unmarshal(body, &group); err != nil || status != http.StatusOK {
			t.Fatalf("create: %d %s", status, body)
		}
		status, body = groupRequest(t, e, "DELETE", "w1", group.ID, "")
		var result receipt
		if err := json.Unmarshal(body, &result); err != nil || status != http.StatusOK || result.Closure == nil ||
			result.Closure.Tabs == nil || len(result.Closure.Tabs) != 0 || result.Closure.Epoch != "" {
			t.Fatalf("empty group requires an empty array receipt: %d %s", status, body)
		}
		if result.Closure.Live == nil || len(result.Closure.Live) != 0 {
			t.Fatalf("empty catalog requires an explicit complete live set: %s", body)
		}
	})
	for _, remaining := range []bool{false, true} {
		t.Run(fmt.Sprintf("already_deleted_remaining_%t", remaining), func(t *testing.T) {
			e := seed(t)
			e.h.mu.Lock()
			e.h.removeTabLocked("t2")
			if !remaining {
				e.h.removeTabLocked("t3")
			}
			err := e.h.saveLocked() // committed single-tab close; no native ACK/catalog delivered
			e.h.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			status, body := groupRequest(t, e, "DELETE", "w1", "b1", "")
			var result receipt
			if err := json.Unmarshal(body, &result); err != nil || status != http.StatusOK || result.Closure == nil {
				t.Fatalf("delete: %d %s (%v)", status, body, err)
			}
			c := result.Closure
			wantMembers := 0
			if remaining {
				wantMembers = 1
			}
			if len(c.Tabs) != wantMembers || len(c.Live) != 1 || c.Live[0]["id"] != "t5" {
				t.Fatalf("receipt lost absence or surviving other-workspace membership: %s", body)
			}
			persisted, err := loadCatalog(e.dir)
			if err != nil || persisted.Revision != c.Revision || len(persisted.Tabs) != len(c.Live) {
				t.Fatalf("live facts not from committed revision: %+v (%v)", persisted, err)
			}
		})
	}
	t.Run("moved_instance_is_live", func(t *testing.T) {
		e := seed(t)
		e.h.mu.Lock()
		e.h.state.Tabs[0].WS, e.h.state.Tabs[0].Group = "w2", "b4"
		e.h.state.Revision++
		err := e.h.saveLocked()
		e.h.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		status, body := groupRequest(t, e, "DELETE", "w1", "b1", "")
		var result receipt
		if err := json.Unmarshal(body, &result); err != nil || status != http.StatusOK || result.Closure == nil {
			t.Fatalf("delete: %d %s (%v)", status, body, err)
		}
		if len(result.Closure.Tabs) != 1 || len(result.Closure.Live) != 2 ||
			result.Closure.Live[0]["id"] != "t2" || result.Closure.Live[0]["created"] != "2026-11-13T01:00:00Z" {
			t.Fatalf("moved instance must survive with exact identity: %s", body)
		}
	})
	for _, failure := range []string{"wrong_workspace", "save_failure"} {
		t.Run(failure, func(t *testing.T) {
			e := seed(t)
			ws := "w2"
			if failure == "save_failure" {
				ws = "w1"
				file := filepath.Join(e.dir, "tabs.json")
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(file, 0700); err != nil {
					t.Fatal(err)
				}
			}
			status, body := groupRequest(t, e, "DELETE", ws, "b1", "")
			var result map[string]json.RawMessage
			if err := json.Unmarshal(body, &result); err != nil || status < 400 || result["closure"] != nil {
				t.Fatalf("failed DELETE emitted a receipt: %d %s", status, body)
			}
			e.h.mu.Lock()
			defer e.h.mu.Unlock()
			if e.h.state.Revision != 11 || len(e.h.state.Tabs) != 3 || e.h.groupLocked("b1") == nil {
				t.Fatal("failed DELETE changed the catalog")
			}
		})
	}
}

func TestBrowserOpenOptions(t *testing.T) {
	for _, key := range []string{"new", "newTab"} {
		t.Run(key, func(t *testing.T) {
			for _, value := range []any{false, true, "yes"} {
				a, _ := json.Marshal(map[string]any{"url": "https://example/", key: value})
				_, err := checkArgs("open", ops["open"], a)
				if (err != nil) != (value == "yes") {
					t.Fatalf("%s=%v: %v", key, value, err)
				}
			}
			var sent Params
			m := &MCP{Call: func(_ context.Context, p Params) (json.RawMessage, error) {
				sent = p
				return json.RawMessage(`{}`), nil
			}}
			if text, isErr := direct(t, m, "browser_open", map[string]any{"url": "https://example/", key: true}); isErr {
				t.Fatal(text)
			}
			var args map[string]any
			if err := json.Unmarshal(sent.Args, &args); err != nil || sent.Op != "open" || args[key] != true {
				t.Fatalf("MCP lost %s: %+v %v", key, sent, err)
			}
		})
	}
}

func TestBrowserLegacyGroupBinding(t *testing.T) {
	c := newCatalog()
	c.Next = 6
	c.Tabs = []Tab{
		{ID: "t1", WS: "w1", Owner: "agent:r1", Name: "Saved page"},
		{ID: "t2", WS: "w1", Owner: "agent:r1"},
		{ID: "t3", WS: "w1", Owner: "user"},
		{ID: "t4", WS: "w1", Owner: "terminal:term1"},
		{ID: "t5", WS: "w1", Owner: "session:42:start"},
	}
	c.Current["w1/run/r1"] = "t2"
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := decodeCatalog(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(restored.Groups) != 4 || restored.Tabs[0].Group != restored.Tabs[1].Group || restored.Tabs[0].Group == restored.Tabs[2].Group || restored.Tabs[0].Name != "Saved page" {
		t.Fatalf("legacy pages lost ownership or name: %+v", restored)
	}
	h := &Hub{state: restored}
	caller := Caller{WS: "w1", Run: "r1", Terminal: "term1"}
	g := h.callerGroupLocked(caller)
	if g == nil || g.Current != "t2" {
		t.Fatalf("legacy current was not bound: %+v", g)
	}
	h.selectTabLocked(caller, h.findLocked("t2"))
	if g.Terminal != "term1" {
		t.Fatal("legacy run did not remember its terminal")
	}
	// A legacy terminal or external CLI session keeps driving its own pages.
	for _, tc := range []struct {
		c   Caller
		tab string
	}{{Caller{WS: "w1", Terminal: "term1"}, "t4"}, {Caller{WS: "w1", Session: "42:start"}, "t5"}} {
		if g := h.callerGroupLocked(tc.c); g == nil || g.Current != tc.tab || h.findLocked(tc.tab).Group != g.ID {
			t.Fatalf("legacy page %s was not bound to %+v: %+v", tc.tab, tc.c, g)
		}
	}
}

func TestBrowserSessionCleanup(t *testing.T) {
	for _, managed := range []bool{true, false} {
		t.Run(fmt.Sprint(managed), func(t *testing.T) {
			e, f := sessionBrowser(t)
			c := Caller{WS: "w1", Terminal: "term1"}
			if managed {
				c.Run = "r1"
			}
			first, _ := sessionOpenPage(t, e, f, c, "https://first/", false)
			second, _ := sessionOpenPage(t, e, f, c, "https://second/", true)
			f.send(map[string]any{"type": "ui", "requestId": "hold", "ws": "w1", "tab": first.ID, "action": "takeover", "active": true})
			f.readType("uiResult")
			e.h.TerminalClosed("w1", "term1")
			e.h.mu.Lock()
			kept, gone := e.h.findLocked(first.ID), e.h.findLocked(second.ID)
			g := e.h.groupLocked(first.Group)
			if kept == nil || kept.Owner != "user" || kept.Takeover || gone != nil || g == nil || g.Session != "" || e.h.callerGroupLocked(c) != nil {
				t.Errorf("bad cleanup: kept=%+v gone=%+v group=%+v", kept, gone, g)
			}
			e.h.mu.Unlock()
			next, _ := sessionOpenPage(t, e, f, c, "https://rebound/", false)
			if next.Group == first.Group {
				t.Fatal("agent reclaimed user-owned group")
			}
		})
	}
}

// The UI creates a top-level tab (group) and then opens a page inside it: the
// page must join that group, become its current page and survive a restart.
func TestBrowserAdoptJoinsGroup(t *testing.T) {
	e, f := sessionBrowser(t)
	status, body := groupRequest(t, e, "POST", "w1", "", "")
	if status != 200 {
		t.Fatalf("create group: %d %s", status, body)
	}
	var g Group
	if err := json.Unmarshal(body, &g); err != nil || g.ID == "" || g.WS != "w1" {
		t.Fatalf("group: %+v (%v)", g, err)
	}
	adopt := func(requestID, provisional, url string) Tab {
		t.Helper()
		f.send(map[string]any{"type": "adopt", "requestId": requestID, "provisional": provisional,
			"ws": "w1", "url": url, "user": true, "group": g.ID})
		m := f.readType("adopted")
		raw, _ := json.Marshal(m)
		var envelope map[string]json.RawMessage
		_ = json.Unmarshal(raw, &envelope)
		var tab Tab
		if err := json.Unmarshal(envelope["tab"], &tab); err != nil {
			t.Fatalf("adopted tab: %v", err)
		}
		return tab
	}
	first := adopt("a1", "p1", "https://first/")
	if first.Group != g.ID || first.WS != "w1" || first.Owner != "user" {
		t.Fatalf("page escaped its group: %+v", first)
	}
	second := adopt("a2", "p2", "https://second/")
	if second.Group != g.ID || second.ID == first.ID {
		t.Fatalf("second page did not join the same group: %+v", second)
	}
	e.h.mu.Lock()
	group, pages := e.h.groupLocked(g.ID), 0
	for _, tab := range e.h.state.Tabs {
		if tab.Group == g.ID {
			pages++
		}
	}
	ok := group != nil && group.Current == second.ID && group.Session == ""
	e.h.mu.Unlock()
	if !ok || pages != 2 {
		t.Fatalf("group did not collect the pages: %+v pages=%d", group, pages)
	}
	h2, err := New(Options{Layout: Layout{State: e.dir}})
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	h2.mu.Lock()
	restored := h2.groupLocked(g.ID)
	h2.mu.Unlock()
	if restored == nil || restored.Current != second.ID {
		t.Fatalf("group was not persisted: %+v", restored)
	}
}

// A stale or cross-workspace group id is refused instead of silently creating
// an ungrouped page.
func TestBrowserAdoptRejectsUnknownGroup(t *testing.T) {
	e, f := sessionBrowser(t)
	status, body := groupRequest(t, e, "POST", "w2", "", "")
	if status != 200 {
		t.Fatalf("create group: %d %s", status, body)
	}
	var foreign Group
	if err := json.Unmarshal(body, &foreign); err != nil || foreign.ID == "" {
		t.Fatalf("group: %+v (%v)", foreign, err)
	}
	for _, id := range []string{foreign.ID, "b999"} {
		f.send(map[string]any{"type": "adopt", "requestId": "a-" + id, "provisional": "p-" + id,
			"ws": "w1", "url": "https://nope/", "user": true, "group": id})
		if m := f.readType("adoptError"); m.Code != "tab_not_found" {
			t.Fatalf("group %s: %+v", id, m)
		}
	}
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	if len(e.h.state.Tabs) != 0 {
		t.Fatalf("failed adopt left pages: %+v", e.h.state.Tabs)
	}
}
