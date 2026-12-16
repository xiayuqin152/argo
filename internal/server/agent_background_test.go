package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/ptyd"
)

// FT120-01: what 「后台 N」 opens: each command, how long it has run and the
// last lines of its output, read from the end of the file (4 KB), without
// terminal controls, and never through a symlink.
func TestAgentBackgroundCommands(t *testing.T) {
	dir := t.TempDir()
	origRoot := bgCommandTaskRoot
	bgCommandTaskRoot = func() string { return dir }
	t.Cleanup(func() { bgCommandTaskRoot = origRoot })
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	long := strings.Repeat("早", 2000) + "\n" // 6000 bytes: the 4 KB window starts inside a character
	test := write("test.output", long+"=== RUN TestA\n\x1b[32mok\x1b[0m  loom/a 1.2s\n\n--- FAIL: TestB\n")
	link := filepath.Join(dir, "link.output")
	if err := os.Symlink(test, link); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 6, 10, 30, 0, 0, time.UTC)
	agents := []model.Agent{
		{Background: map[string]model.BackgroundTask{
			"b1": {Description: "跑全量测试", Started: now.Add(-12 * time.Minute), Output: test},
			"b2": {Description: "make build", Started: now.Add(-2 * time.Minute), Output: link},
		}},
		{Background: map[string]model.BackgroundTask{"b3": {Description: "子 Agent 的服务", Started: now.Add(-time.Hour)}}},
	}
	list := bgCommandList(agents, now)
	if len(list) != 3 || list[0].ID != "b3" || list[1].ID != "b1" || list[2].ID != "b2" {
		t.Fatalf("order (oldest first): %+v", list)
	}
	b1 := list[1]
	if b1.Seconds != 12*60 || !b1.Output || strings.Join(b1.Tail, "|") != "=== RUN TestA|ok  loom/a 1.2s|--- FAIL: TestB" {
		t.Fatalf("b1 %+v", b1)
	}
	if list[2].Output || len(list[2].Tail) != 0 || list[2].Note == "" {
		t.Fatalf("a symlink is not read: %+v", list[2])
	}
	if list[0].Output || list[0].Note != "" {
		t.Fatalf("no output file known: %+v", list[0])
	}
	// The whole output, for the read-only viewer, from its own window.
	text, cut, err := bgCommandOutput(test, 64)
	if err != nil || !cut || !strings.HasSuffix(text, "--- FAIL: TestB\n") || strings.Contains(text, "\x1b") || !strings.HasPrefix(text, "=== RUN") {
		t.Fatalf("output %q cut %v err %v", text, cut, err)
	}
	if _, _, err := bgCommandOutput(link, 64); err == nil {
		t.Fatal("a symlink is refused")
	}
}

// FT120-02: the card names the first background commands (oldest first,
// without reading any output) so the close confirmation can list them.
func TestBackgroundNamesOnTheCard(t *testing.T) {
	now := time.Now()
	agents := []model.Agent{{Background: map[string]model.BackgroundTask{
		"b": {Description: "make build", Started: now.Add(-time.Minute)},
		"a": {Description: "go test ./...", Started: now.Add(-2 * time.Minute)},
		"c": {Description: "", Started: now},
		"d": {Description: "npm run dev", Started: now.Add(time.Second)},
	}}}
	if got := strings.Join(bgCommandNames(agents), "|"); got != "go test ./...|make build|npm run dev" {
		t.Fatalf("names %q", got)
	}
}

func TestBackgroundNamesDeterministicOrderAndDedup(t *testing.T) {
	sameTime := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	agents := []model.Agent{
		{Background: map[string]model.BackgroundTask{
			"bg-3": {Description: "swift test", Started: sameTime},
			"bg-1": {Description: "go test ./...", Started: sameTime},
			"bg-2": {Description: "make build", Started: sameTime},
			"bg-4": {Description: "npm run dev", Started: sameTime},
		}},
		// Duplicate ID across agents must not appear twice; earliest Started wins.
		{Background: map[string]model.BackgroundTask{
			"bg-2": {Description: "make build", Started: sameTime.Add(time.Second)},
		}},
	}
	want := []string{"go test ./...", "make build", "swift test"}
	for range 30 {
		got := bgCommandNames(agents)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("bgCommandNames = %#v, want deterministic %#v", got, want)
		}
	}
}

func TestTerminalUnmanagedBackgroundNames(t *testing.T) {
	dir := t.TempDir()
	sid := "31111111-2222-3333-4444-555555555555"
	transcript := filepath.Join(dir, sid+".jsonl")
	lines := []string{
		`{"type":"assistant","timestamp":"2026-12-09T10:00:00Z","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"c1","name":"Bash","input":{"command":"go test ./...","description":"go test ./...","run_in_background":true}}]}}`,
		`{"type":"user","timestamp":"2026-12-09T10:00:01Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"Command running in background","is_error":false}]},"toolUseResult":{"backgroundTaskId":"bg-1"}}`,
		`{"type":"assistant","timestamp":"2026-12-09T10:00:02Z","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"c2","name":"Bash","input":{"command":"make build","description":"make build","run_in_background":true}}]}}`,
		`{"type":"user","timestamp":"2026-12-09T10:00:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c2","content":"Command running in background","is_error":false}]},"toolUseResult":{"backgroundTaskId":"bg-2"}}`,
		`{"type":"assistant","timestamp":"2026-12-09T10:00:04Z","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Running in background."}]}}`,
	}
	if err := os.WriteFile(transcript, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	origBind, origEnrich, origScreen := unmanagedBindManualSession, unmanagedEnrichManualSession, resumeScreen
	t.Cleanup(func() {
		unmanagedBindManualSession, unmanagedEnrichManualSession, resumeScreen = origBind, origEnrich, origScreen
	})
	resumeScreen = func(*Server, string) (ptyd.Screen, error) { return ptyd.Screen{}, nil }
	unmanagedBindManualSession = func(*Server, context.Context, string, []providers.ForegroundProcess, string) (providers.ManualSession, bool, bool) {
		return providers.ManualSession{
			Engine:     "claude",
			ID:         sid,
			Transcript: transcript,
			CWD:        dir,
		}, true, false
	}
	unmanagedEnrichManualSession = func(ms providers.ManualSession, _ bool) providers.ManualSession {
		return ms
	}

	ready := make(chan struct{})
	close(ready)
	s := &Server{
		ctx:         context.Background(),
		signalWatch: map[string]*signalWatch{"t-bg": {ready: ready}},
	}
	t.Cleanup(s.manualTails.Close)
	info := ptyd.Info{ID: "t-bg", Alive: true, PID: os.Getpid(), CWD: dir, CwdNow: dir}
	procs := []providers.ForegroundProcess{{PID: os.Getpid(), Name: "claude", CWD: dir}}

	var u *terminalUnmanaged
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		u, _ = s.unmanagedReadWithCache(context.Background(), info, procs, unmanagedReadOpts{pollOnly: true}, nil)
		if u != nil && u.hasNative {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if u == nil || !u.hasNative {
		t.Fatalf("expected warm native unmanaged observation, got %+v", u)
	}
	if u.BackgroundCommands != 2 {
		t.Fatalf("BackgroundCommands = %d, want 2", u.BackgroundCommands)
	}
	wantNames := []string{"go test ./...", "make build"}
	if !reflect.DeepEqual(u.BackgroundNames, wantNames) {
		t.Fatalf("BackgroundNames = %#v, want %#v", u.BackgroundNames, wantNames)
	}

	raw, err := json.Marshal(u)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if wire["backgroundCommands"] != float64(2) {
		t.Fatalf("wire backgroundCommands = %#v, want 2", wire["backgroundCommands"])
	}
	gotWireNames, _ := wire["backgroundNames"].([]any)
	if len(gotWireNames) != 2 || gotWireNames[0] != "go test ./..." || gotWireNames[1] != "make build" {
		t.Fatalf("wire backgroundNames = %#v, want %v", wire["backgroundNames"], wantNames)
	}

	// Fingerprint reacts to backgroundNames changes even when backgroundCommands stays equal.
	uRenamed := *u
	uRenamed.BackgroundNames = []string{"go test ./...", "swift test"}
	if fingerprintUnmanaged("ws1", u) == fingerprintUnmanaged("ws1", &uRenamed) {
		t.Fatal("backgroundNames change must alter unmanaged fingerprint")
	}

	// A second complete reply can have the same timestamp, no UUID and
	// leave both state and background commands unchanged.
	appendQueueTranscript(t, transcript, strings.Replace(lines[4], "Running in background.", "Still running.", 1)+"\n")
	read := func() *terminalUnmanaged {
		next, _ := s.unmanagedReadWithCache(t.Context(), info, procs, unmanagedReadOpts{pollOnly: true}, nil)
		return next
	}
	replied := read()
	if replied.State != u.State || fingerprintUnmanaged("ws1", replied) == fingerprintUnmanaged("ws1", u) {
		t.Fatal("new reply did not invalidate the unchanged terminal state")
	}
	appendQueueTranscript(t, transcript, `{"type":"progress","timestamp":"2026-12-09T10:00:05Z"}`+"\n")
	if fingerprintUnmanaged("ws1", read()) != fingerprintUnmanaged("ws1", replied) {
		t.Fatal("progress without a message invalidated the terminal")
	}

	// Once both background tasks complete, count drops to 0 and backgroundNames is omitted from JSON.
	doneLines := []string{
		`{"type":"user","timestamp":"2026-12-09T10:00:10Z","message":{"role":"user","content":"<task-notification>\n<task-id>bg-1</task-id>\n<tool-use-id>c1</tool-use-id>\n<status>completed</status>\n<summary>done</summary>\n</task-notification>"},"origin":{"kind":"task-notification"},"promptSource":"system","turnOrigin":"task_notification"}`,
		`{"type":"user","timestamp":"2026-12-09T10:00:11Z","message":{"role":"user","content":"<task-notification>\n<task-id>bg-2</task-id>\n<tool-use-id>c2</tool-use-id>\n<status>completed</status>\n<summary>done</summary>\n</task-notification>"},"origin":{"kind":"task-notification"},"promptSource":"system","turnOrigin":"task_notification"}`,
	}
	f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(strings.Join(doneLines, "\n") + "\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	uDone, _ := s.unmanagedReadWithCache(context.Background(), info, procs, unmanagedReadOpts{pollOnly: true}, nil)
	if uDone.BackgroundCommands != 0 || len(uDone.BackgroundNames) != 0 {
		t.Fatalf("after completion: BackgroundCommands=%d BackgroundNames=%#v, want 0/empty", uDone.BackgroundCommands, uDone.BackgroundNames)
	}
	rawDone, err := json.Marshal(uDone)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawDone), `"backgroundNames"`) {
		t.Fatalf("empty backgroundNames must be omitted from JSON: %s", rawDone)
	}
}

func TestBgCommandOutputRejectsSymlinkIntermediateFIFOAndHardlink(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "claude-root")
	if err := os.MkdirAll(filepath.Join(root, "proj", "sess", "tasks"), 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(outside, "bg1.output")
	if err := os.WriteFile(secret, []byte("TOP-SECRET-DATA\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	origRoot := bgCommandTaskRoot
	bgCommandTaskRoot = func() string { return root }
	t.Cleanup(func() { bgCommandTaskRoot = origRoot })

	// 1. Legitimate regular file under nested real dirs works.
	legit := filepath.Join(root, "proj", "sess", "tasks", "ok.output")
	if err := os.WriteFile(legit, []byte("line1\nline2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if text, cut, err := bgCommandOutput(legit, 1024); err != nil || cut || text != "line1\nline2\n" {
		t.Fatalf("legit output = %q cut=%v err=%v", text, cut, err)
	}

	// 2. Intermediate directory symlink pointing outside root must be rejected.
	symParent := filepath.Join(root, "proj", "sym-sess")
	if err := os.MkdirAll(symParent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(symParent, "tasks")); err != nil {
		t.Fatal(err)
	}
	if text, _, err := bgCommandOutput(filepath.Join(symParent, "tasks", "bg1.output"), 1024); err == nil || strings.Contains(text, "TOP-SECRET") {
		t.Fatalf("intermediate directory symlink was followed: text=%q err=%v", text, err)
	}

	// 3. FIFO leaf must be rejected promptly without blocking.
	fifoPath := filepath.Join(root, "proj", "sess", "tasks", "pipe.output")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := bgCommandOutput(fifoPath, 1024)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("FIFO was unexpectedly accepted")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("bgCommandOutput blocked on FIFO (missing O_NONBLOCK)")
	}

	// 4. Hard-linked file (Nlink > 1) must be rejected.
	hardlink := filepath.Join(root, "proj", "sess", "tasks", "hard.output")
	if err := os.Link(secret, hardlink); err != nil {
		t.Fatal(err)
	}
	if text, _, err := bgCommandOutput(hardlink, 1024); err == nil || strings.Contains(text, "TOP-SECRET") {
		t.Fatalf("hard link was unexpectedly accepted: text=%q err=%v", text, err)
	}

	// 5. Path outside root must be rejected.
	if text, _, err := bgCommandOutput(secret, 1024); err == nil || strings.Contains(text, "TOP-SECRET") {
		t.Fatalf("outside path was unexpectedly accepted: text=%q err=%v", text, err)
	}

	// 6. Symlinked task root itself must be rejected.
	symRoot := filepath.Join(base, "sym-claude-root")
	if err := os.Symlink(outside, symRoot); err != nil {
		t.Fatal(err)
	}
	bgCommandTaskRoot = func() string { return symRoot }
	if text, _, err := bgCommandOutput(filepath.Join(symRoot, "bg1.output"), 1024); err == nil || strings.Contains(text, "TOP-SECRET") {
		t.Fatalf("symlinked task root was followed: text=%q err=%v", text, err)
	}

	// 7. World-writable task root must be rejected.
	worldRoot := filepath.Join(base, "world-claude-root")
	if err := os.MkdirAll(worldRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(worldRoot, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(worldRoot, 0o700) })
	worldFile := filepath.Join(worldRoot, "ok.output")
	if err := os.WriteFile(worldFile, []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bgCommandTaskRoot = func() string { return worldRoot }
	if _, _, err := bgCommandOutput(worldFile, 1024); err == nil {
		t.Fatal("world-writable task root was accepted")
	}
}
