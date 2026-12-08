package ptyd

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRenderScreenDimRows(t *testing.T) {
	t.Parallel()
	// Row 0: normal rule
	// Row 1: Claude prompt with dim ghost suggestion
	// Row 2: wrapped dim ghost continuation
	// Row 3: prompt with real user text + dim suffix (MUST NOT be dim)
	// Row 4: normal user draft (MUST NOT be dim)
	// Row 5: empty prompt (MUST NOT be dim)
	// Row 6: boxed prompt with dim placeholder
	// Row 7: closed left+right bordered box with dim placeholder
	// Row 8: closed left+right bordered box with real text (MUST NOT be dim)
	out := strings.Join([]string{
		"────────────────────────────────────────",
		"❯ \x1b[2mTry \"fix typecheck errors\"\x1b[0m",
		"  \x1b[2min internal/server/terminals.go\x1b[0m",
		"❯ hello\x1b[2m world\x1b[0m",
		"❯ real user draft",
		"❯ ",
		"│ › \x1b[2mAsk Codex anything\x1b[0m",
		"│ › \x1b[2mAsk Codex anything\x1b[0m   │",
		"│ › real text            │",
	}, "\r\n")
	sc := RenderScreen([]byte(out), 80, 10)
	want := []int{1, 2, 6, 7}
	if !slices.Equal(sc.DimRows, want) {
		t.Fatalf("DimRows = %v, want %v (lines=%q)", sc.DimRows, want, sc.Lines)
	}
	cloned := cloneScreen(sc)
	cloned.DimRows[0] = 99
	if sc.DimRows[0] != 1 {
		t.Fatal("cloneScreen aliased DimRows slice")
	}
}

func TestRepaintSendsSameSizeSIGWINCHWithoutResizeEvent(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, SocketName)
	srv := NewServer()
	if err := srv.Listen(sock); err != nil {
		t.Fatal(err)
	}
	go srv.Serve()
	t.Cleanup(func() { srv.Close() })

	client := &Client{Socket: sock}
	marker := filepath.Join(dir, "winch.count")
	script := `trap 'echo W >> "` + marker + `"' WINCH; echo READY; while :; do sleep 1; done`
	info, err := client.Create(CreateSpec{
		WS:      "ws1",
		CWD:     dir,
		Command: []string{"/bin/sh", "-c", script},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Wait until the shell has installed the WINCH trap and printed READY.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sc, err := client.Screen(info.ID)
		if err == nil && strings.Contains(strings.Join(sc.Lines, "\n"), "READY") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Attach a flow client to verify Repaint emits NO resize events.
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := WriteJSON(conn, Request{Op: "hello", Version: Version}); err != nil {
		t.Fatal(err)
	}
	var hello Response
	if err := readJSON(conn, &hello); err != nil || !hello.OK {
		t.Fatalf("hello: %+v err=%v", hello, err)
	}
	if err := WriteJSON(conn, Request{Op: "attach", ID: info.ID, Flow: true}); err != nil {
		t.Fatal(err)
	}
	var attachResp Response
	if err := readJSON(conn, &attachResp); err != nil || !attachResp.OK {
		t.Fatalf("attach: %+v err=%v", attachResp, err)
	}
	resizeSeen := make(chan Event, 4)
	stopRead := make(chan struct{})
	go func() {
		defer close(stopRead)
		for {
			kind, payload, err := ReadFrame(conn)
			if err != nil {
				return
			}
			if kind == FrameJSON {
				var ev Event
				if err := json.Unmarshal(payload, &ev); err == nil && ev.Type == "resize" {
					resizeSeen <- ev
				}
			}
		}
	}()

	if err := client.Repaint(info.ID); err != nil {
		t.Fatalf("Repaint: %v", err)
	}

	gotWinch := false
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(marker); err == nil && strings.Contains(string(b), "W") {
			gotWinch = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !gotWinch {
		t.Fatal("foreground process did not receive SIGWINCH from Repaint")
	}

	after, err := client.Get(info.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Cols != 80 || after.Rows != 24 {
		t.Fatalf("Repaint altered terminal size: got %dx%d, want 80x24", after.Cols, after.Rows)
	}
	select {
	case ev := <-resizeSeen:
		t.Fatalf("Repaint unexpectedly emitted client resize event: %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}

	// Repaint must be a no-op when AwaitingViewer or dead.
	term, err := srv.lookup(info.ID)
	if err != nil {
		t.Fatal(err)
	}
	beforeCount := 0
	if b, err := os.ReadFile(marker); err == nil {
		beforeCount = strings.Count(string(b), "W")
	}
	term.mu.Lock()
	term.meta.AwaitingViewer = true
	term.mu.Unlock()
	if err := client.Repaint(info.ID); err != nil {
		t.Fatalf("Repaint while awaitingViewer: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if b, err := os.ReadFile(marker); err == nil && strings.Count(string(b), "W") != beforeCount {
		t.Fatal("Repaint signaled process while AwaitingViewer was true")
	}
	term.mu.Lock()
	term.meta.AwaitingViewer = false
	term.mu.Unlock()

	conn.Close()
	<-stopRead
}
