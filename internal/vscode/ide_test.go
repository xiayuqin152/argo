package vscode

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSelectionReachesOnSelection(t *testing.T) {
	l := testEnv(t)
	dirs := mkdirs(t, t.TempDir(), "a")
	root := dirs[0]
	ch := make(chan Selection, 4)
	ts := newTestServer(t, Options{
		Roots:       rootsOf(map[string][]Root{"w1": {{Path: root}}}),
		OnSelection: func(s Selection) { ch <- s },
	})
	scope := openScope(t, ts, "w1", "root:"+root, root)
	page := ts.dialBridge("w1")
	readPage(t, page, "windows")
	ext := dialExt(t, l, scope, root)
	readPage(t, page, "windows")
	file := filepath.Join(root, "main.go")
	// A selection that ends at column 0 of line 4: the page reference says
	// lines 2-3, the IDE protocol gets the raw end (line 4, character 0).
	ext.send(map[string]any{
		"type": "selection", "path": file, "startLine": 2, "endLine": 3, "selectionEndLine": 4,
		"startCharacter": 4, "endCharacter": 0, "text": "func x", "language": "go",
	})
	next := func() Selection {
		t.Helper()
		select {
		case s := <-ch:
			return s
		case <-time.After(5 * time.Second):
			t.Fatal("OnSelection was not called")
		}
		return Selection{}
	}
	s := next()
	readPage(t, page, "selection")
	if s.Path != file || s.StartLine != 2 || s.EndLine != 4 || s.StartChar != 4 || s.EndChar != 0 || s.Text != "func x" ||
		len(s.Workspaces) != 1 || s.Workspaces[0] != "w1" {
		t.Fatalf("selection %+v", s)
	}
	// Clearing reaches the IDE side only, as an empty selection at the cursor.
	ext.send(map[string]any{"type": "selection_clear", "path": file, "line": 7, "column": 3})
	s = next()
	if s.Path != file || s.Text != "" || s.StartLine != 7 || s.EndLine != 7 || s.StartChar != 3 || s.EndChar != 3 {
		t.Fatalf("clear %+v", s)
	}
	if ev := readPageAny(t, page, 300*time.Millisecond); ev != nil {
		t.Fatalf("selection_clear reached the page: %v", ev)
	}
}

// readPageAny returns the next page event or nil after timeout (the read
// timeout closes the connection, so call it last).
func readPageAny(t *testing.T, c *bridgePage, timeout time.Duration) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, b, err := c.Read(ctx)
	if err != nil {
		return nil
	}
	var v map[string]any
	json.Unmarshal(b, &v)
	return v
}

func TestIDEToolsReachTheExtension(t *testing.T) {
	f := newBridgeFixture(t)
	page := f.ts.dialBridge("w1")
	readPage(t, page, "windows")
	ext := dialExt(t, f.l, f.scopeA, f.a)
	readPage(t, page, "windows")
	file := filepath.Join(f.a, "main.go")
	if err := os.WriteFile(file, []byte("package a\n"), 0644); err != nil {
		t.Fatal(err)
	}
	m := f.ts.m
	ctx := context.Background()

	// openFile
	done := make(chan error, 1)
	go func() { done <- m.IDEOpen(ctx, "w1", f.ctxA, file, true, true, 3, 2) }()
	req := ext.read()
	if req["type"] != "ide_open" || req["path"] != file || req["preview"] != true ||
		req["preserveFocus"] != true || req["line"] != float64(3) || req["column"] != float64(2) {
		t.Fatalf("ide_open forwarded as %v", req)
	}
	ext.send(map[string]any{"id": req["id"], "result": map[string]any{"ok": true}})
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// openDiff
	go func() {
		done <- m.IDEDiff(ctx, "w1", f.ctxA, file, "package a\n", "package a\n// new\n", "✻ diff", true, true)
	}()
	req = ext.read()
	if req["type"] != "ide_diff" || req["content"] != "package a\n// new\n" || req["oldContent"] != "package a\n" || req["title"] != "✻ diff" ||
		req["preview"] != true || req["preserveFocus"] != true {
		t.Fatalf("ide_diff forwarded as %v", req)
	}
	ext.send(map[string]any{"id": req["id"], "result": map[string]any{"ok": true}})
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// getDiagnostics
	go func() {
		b, err := m.IDEDiagnostics(ctx, "w1", f.ctxA, file)
		if err == nil && len(b) == 0 {
			err = os.ErrInvalid
		}
		done <- err
	}()
	req = ext.read()
	if req["type"] != "ide_diagnostics" || req["path"] != file {
		t.Fatalf("ide_diagnostics forwarded as %v", req)
	}
	ext.send(map[string]any{"id": req["id"], "result": []any{map[string]any{"uri": file, "diagnostics": []any{}}}})
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// close_tab
	go func() { done <- m.IDECloseTab(ctx, "w1", f.ctxA, "✻ diff") }()
	req = ext.read()
	if req["type"] != "ide_close_tab" || req["title"] != "✻ diff" {
		t.Fatalf("ide_close_tab forwarded as %v", req)
	}
	ext.send(map[string]any{"id": req["id"], "result": map[string]any{"closed": 1}})
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// Outside the workspace is refused before it reaches the extension.
	secret := filepath.Join(f.other, "secret")
	if err := m.IDEOpen(ctx, "w1", f.ctxA, secret, false, false, 0, 0); err == nil {
		t.Fatal("outside path accepted")
	}
}
