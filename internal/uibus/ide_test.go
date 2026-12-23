package uibus

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/control"
	"loom/internal/events"
	"loom/internal/ide"
	"loom/internal/workspace"
)

func TestNativeSelectionScope(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "x.go")
	if err := os.WriteFile(path, []byte("abc\n"), 0600); err != nil {
		t.Fatal(err)
	}
	store := workspace.OpenAt(filepath.Join(t.TempDir(), "ws.json"))
	_, ws, err := store.CreateProject("native", root)
	if err != nil {
		t.Fatal(err)
	}
	var got []ide.Selection
	b := New(store)
	b.OnSelection = func(sel ide.Selection) { got = append(got, sel) }
	mux := http.NewServeMux()
	b.Register(mux)
	post := func(ws, path, text string, end int) int {
		body, _ := json.Marshal(map[string]any{
			"ws": ws, "workspaces": []string{"other"}, "path": path, "text": text,
			"startLine": 1, "startCharacter": 1, "endLine": 1, "endCharacter": end,
		})
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/ui/selection", bytes.NewReader(body)))
		return w.Code
	}
	if post(ws.ID, path, "bc", 3) != 204 || post(ws.ID, path, "", 1) != 204 ||
		len(got) != 2 || len(got[0].Workspaces) != 1 || got[0].Workspaces[0] != ws.ID ||
		got[0].Path != path || got[0].Text != "bc" || got[0].StartChar != 1 || got[0].EndChar != 3 || got[1].Text != "" {
		t.Fatalf("selection and clear: %+v", got)
	}
	if post("", path, "bc", 3) != 400 || post("other", path, "bc", 3) != 403 ||
		post(ws.ID, root, "bc", 3) != 400 || post(ws.ID, t.TempDir(), "bc", 3) != 403 || post(ws.ID, path, "bc", 0) != 400 ||
		post(ws.ID, path, strings.Repeat("x", (64<<10)+1), 3) != 400 || len(got) != 2 {
		t.Fatal("invalid selection forwarded")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if post(ws.ID, path, "bc", 3) != 403 || post(ws.ID, filepath.Join(t.TempDir(), "other"), "", 1) != 403 ||
		post(ws.ID, path, "", 1) != 204 || len(got) != 3 || got[2].Text != "" {
		t.Fatal("only a scoped clear is allowed after deletion")
	}
}

func TestIDEFileEvents(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "a.go")
	if err := os.WriteFile(path, []byte("on disk"), 0600); err != nil {
		t.Fatal(err)
	}
	store := workspace.OpenAt(filepath.Join(t.TempDir(), "workspaces.json"))
	_, ws, err := store.CreateProject("preview", root)
	if err != nil {
		t.Fatal(err)
	}
	b := New(store)
	connect := func(id string) (chanSink, events.Subscription) {
		t.Helper()
		out := make(chanSink, 1)
		sub, err := b.Open(events.Request{WS: id}, out)
		if err != nil {
			t.Fatal(err)
		}
		<-out // hello
		return out, sub
	}
	twin, err := store.Create("twin", ws.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	out, sub := connect(ws.ID)
	other, second := connect(twin.ID)
	defer second.Close()
	done := make(chan error, 1)
	next := func() Event {
		t.Helper()
		var ev Event
		select {
		case data := <-out:
			if err := json.Unmarshal(data, &ev); err != nil {
				t.Fatal(err)
			}
		case <-other:
			t.Fatal("IDE event reached the other workspace on the same root")
		case err := <-done:
			t.Fatalf("returned before delivery: %v", err)
		case <-time.After(2 * time.Second):
			t.Fatal("missing event")
		}
		if ev.Type != "ui" || ev.ID == "" || ev.WS != ws.ID || ev.IDEOptions == nil || ev.Context != "ctx" {
			t.Fatalf("incorrect target: %+v", ev)
		}
		return ev
	}
	ack := func(a Ack) int {
		data, _ := json.Marshal(a)
		w := httptest.NewRecorder()
		b.ack(w, httptest.NewRequest("POST", "/api/ui/ack", bytes.NewReader(data)))
		return w.Code
	}
	go func() { done <- b.IDEOpen(t.Context(), ws.ID, "ctx", path, false, true, 1, 3) }()
	ev := next()
	if ev.Op != "open" || ev.Path != path || ev.Line != 1 || ev.Column != 3 || ev.Preview || !ev.PreserveFocus || ev.Before != nil || ev.After != nil {
		t.Fatalf("open: %+v", ev)
	}
	if ack(Ack{ID: ev.ID, OK: true}) != 200 || <-done != nil {
		t.Fatal("open receipt failed")
	}
	diff := func(ctx context.Context, ws, path, before, after string) error {
		return b.IDEDiff(ctx, ws, "ctx", path, before, after, "change", true, true)
	}
	limit := strings.Repeat("x", 1<<20)
	go func() { done <- diff(t.Context(), ws.ID, path, limit, "") }()
	ev = next()
	if ev.Op != "editor.diff" || ev.Path != path || ev.Title != "change" || !ev.Preview || !ev.PreserveFocus ||
		ev.Before == nil || *ev.Before != limit || ev.After == nil || *ev.After != "" {
		t.Fatal("incorrect diff snapshots or display options")
	}
	if ack(Ack{ID: ev.ID, Error: "rejected"}) != 200 {
		t.Fatal("receipt rejected")
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("page error lost: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	missing := filepath.Join(root, "new.go")
	go func() { done <- diff(ctx, ws.ID, missing, "", "new") }()
	ev = next()
	if ev.Path != missing || ev.Before == nil || *ev.Before != "" || ev.After == nil || *ev.After != "new" {
		t.Fatal("new file lost its empty before snapshot")
	}
	cancel()
	// The receipt can arrive before the waiting goroutine runs its cleanup.
	code := ack(Ack{ID: ev.ID, OK: true})
	if err := <-done; !errors.Is(err, context.Canceled) || code != 404 {
		t.Errorf("ack after cancellation: HTTP %d, call: %v", code, err)
	}

	go func() { done <- b.IDEOpen(t.Context(), ws.ID, "ctx", path, false, false, 0, 0) }()
	lost := next()
	sub.Close()
	code = ack(Ack{ID: lost.ID, OK: true})
	if err := <-done; err == nil || !strings.Contains(err.Error(), "断开") || code != 404 {
		t.Errorf("ack after disconnect: HTTP %d, call: %v", code, err)
	}
	if err := diff(t.Context(), ws.ID, path, "x", "y"); control.ExitCode(err) != control.CodeDisconnected || len(other) != 0 {
		t.Fatalf("diff crossed workspace boundary: %v", err)
	}
	out, sub = connect(ws.ID)
	defer sub.Close()
	go func() { done <- b.IDEOpen(t.Context(), ws.ID, "ctx", path, false, false, 0, 0) }()
	ev = next()
	if ack(Ack{ID: lost.ID, OK: true}) != 404 || ack(Ack{ID: ev.ID, OK: true}) != 200 || <-done != nil {
		t.Fatal("reconnected window did not own its receipt")
	}

	link := filepath.Join(root, "outside")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	b.Timeout = 100 * time.Millisecond
	for _, err := range []error{
		b.IDEOpen(t.Context(), ws.ID, "ctx", path, false, false, 0, 1),
		b.IDEOpen(t.Context(), ws.ID, "ctx", missing, false, false, 0, 0),
		b.IDEDiff(t.Context(), ws.ID, "ctx", path, "", "", "", true, true),
		diff(t.Context(), "", path, "", ""),
		diff(t.Context(), ws.ID, root, "", ""),
		diff(t.Context(), ws.ID, filepath.Join(link, "new.go"), "", ""),
		diff(t.Context(), ws.ID, path, "\xff", ""),
		diff(t.Context(), ws.ID, path, limit+"x", ""),
		diff(t.Context(), ws.ID, path, "", limit+"x"),
	} {
		if err == nil || len(out) != 0 || len(other) != 0 {
			t.Fatalf("invalid request was delivered: %v", err)
		}
	}
}
