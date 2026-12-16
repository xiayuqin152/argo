package herdrcore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/testisolate"
)

type isolatedHCEnv struct {
	root string
	sock string
	seed string
}

func newIsolatedHC(t *testing.T) isolatedHCEnv {
	t.Helper()
	seed := testisolate.HerdrCorePath()
	if seed == "" {
		var err error
		seed, err = EnsureSeed()
		if err != nil {
			t.Fatalf("live herdr-core seed unavailable: %v", err)
		}
	}

	scopeRoot, err := os.MkdirTemp("", "hc-live-")
	if err != nil {
		t.Fatal(err)
	}
	scopeRoot, err = filepath.EvalSymlinks(scopeRoot)
	if err != nil {
		t.Fatal(err)
	}
	env, scope, err := testisolate.TrackEnv(os.Environ(), scopeRoot)
	if err != nil {
		_ = os.RemoveAll(scopeRoot)
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := scope.Close(); err != nil {
			t.Errorf("scope.Close: %v", err)
		}
	})

	var sock string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "ARGO_HC_SOCKET="); ok {
			sock = v
		}
	}
	if sock == "" {
		t.Fatal("TrackEnv did not assign ARGO_HC_SOCKET")
	}

	home := filepath.Join(scopeRoot, "home")
	for _, pair := range [][2]string{
		{"HOME", home},
		{"XDG_CONFIG_HOME", filepath.Join(scopeRoot, "config")},
		{"XDG_STATE_HOME", filepath.Join(scopeRoot, "state")},
		{"XDG_DATA_HOME", filepath.Join(scopeRoot, "data")},
		{"XDG_CACHE_HOME", filepath.Join(scopeRoot, "cache")},
		{"XDG_RUNTIME_DIR", filepath.Join(scopeRoot, "run")},
	} {
		if err := os.MkdirAll(pair[1], 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(pair[0], pair[1])
	}
	t.Setenv("ARGO_HC_SOCKET", sock)
	t.Setenv("ARGO_HERDR_CORE_SEED", seed)
	t.Setenv("ARGO_HERDR_CORE_BIN", "")
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "ARGO_GO_TEST_SCOPE="); ok {
			t.Setenv("ARGO_GO_TEST_SCOPE", v)
		}
	}
	invalidateProbeCache()
	return isolatedHCEnv{root: scopeRoot, sock: sock, seed: seed}
}

func TestLiveFramedAttachFlowControlReadRmAndEvents(t *testing.T) {
	iso := newIsolatedHC(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	fc, err := NewFramedClient(ClientOptions{Socket: iso.sock, AutoStart: true})
	if err != nil {
		t.Fatal(err)
	}
	defer fc.Close()

	hello, err := fc.Connect(ctx)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if hello.Version != PinnedVersion || hello.Generation != RequiredGeneration || !hello.Framed {
		t.Fatalf("unexpected HelloResult: %+v", hello)
	}

	st, err := fc.ServerStatus(ctx)
	if err != nil || st.PID == 0 || st.Version != PinnedVersion {
		t.Fatalf("ServerStatus = %+v, err=%v", st, err)
	}

	sub, err := fc.Subscribe(ctx, SubscribeParams{})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Close()

	// Spawn a shell that streams 256 KiB of output, reads a line, echoes it, and exits 42.
	trm, err := fc.TerminalRun(ctx, RunParams{
		Argv: []string{
			"/bin/sh", "-c",
			"i=0; while [ $i -lt 4096 ]; do printf 'LINE_%04d_0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ\\n' $i; i=$((i+1)); done; printf 'PROMPT_READY\\n'; read line; printf 'ECHO:%s\\n' \"$line\"; exit 42",
		},
		NoParent: true,
		Labels:   map[string]string{"role": "stream-test"},
	})
	if err != nil {
		t.Fatalf("TerminalRun: %v", err)
	}

	// Verify events.subscribe observed terminal creation.
	evCtx, evCancel := context.WithTimeout(ctx, 5*time.Second)
	ev, err := sub.Next(evCtx)
	evCancel()
	if err != nil || ev.Terminal != trm.Address {
		t.Fatalf("Subscribe Next = %+v, err=%v (want terminal %s)", ev, err, trm.Address)
	}

	att, err := fc.Attach(ctx, AttachParams{
		Terminal:            trm.Address,
		Cols:                100,
		Rows:                30,
		ResizeNotifications: true,
	})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	defer att.Close()

	if err := att.Focus(true); err != nil {
		t.Fatalf("Focus: %v", err)
	}
	if err := att.Resize(110, 32); err != nil {
		t.Fatalf("Resize: %v", err)
	}

	var out bytes.Buffer
	sentReply := false
	var closeInfo *CloseInfo
	for closeInfo == nil {
		fev, err := att.Next(ctx)
		if err != nil {
			t.Fatalf("att.Next: %v", err)
		}
		switch fev.Kind {
		case FrameData:
			out.Write(fev.Data)
			if !sentReply && bytes.Contains(out.Bytes(), []byte("PROMPT_READY")) {
				sentReply = true
				if err := att.WriteInput([]byte("hello_framed_world\n"), false); err != nil {
					t.Fatalf("WriteInput: %v", err)
				}
			}
		case FrameClose:
			closeInfo = fev.Close
		}
	}

	if !strings.Contains(out.String(), "LINE_4095_") || !strings.Contains(out.String(), "ECHO:hello_framed_world") {
		t.Fatalf("stream output missing expected markers (total %d bytes)", out.Len())
	}
	if closeInfo.ExitCode == nil || *closeInfo.ExitCode != 42 || closeInfo.Reason != "exited" {
		t.Fatalf("CloseInfo = %+v, want exit_code=42 reason=exited", closeInfo)
	}

	// Read scrollback lines from finished terminal, then remove it via terminal.rm.
	readRes, err := fc.TerminalRead(ctx, trm.Address, 200)
	if err != nil {
		t.Fatalf("TerminalRead finished: %v", err)
	}
	if !strings.Contains(readRes.Text, "ECHO:hello_framed_world") {
		t.Fatalf("TerminalRead missing ECHO line: %q", readRes.Text)
	}

	rmRes, err := fc.TerminalRm(ctx, trm.Address)
	if err != nil || rmRes.Removed != trm.Address {
		t.Fatalf("TerminalRm = %+v, err=%v", rmRes, err)
	}
	if _, err := fc.TerminalGet(ctx, trm.Address); !IsKind(err, "not_found") {
		t.Fatalf("TerminalGet after rm = %v, want not_found", err)
	}
}

func TestLiveAutomaticInputDoesNotTriggerDraftWait(t *testing.T) {
	iso := newIsolatedHC(t)
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()

	fc, err := NewFramedClient(ClientOptions{Socket: iso.sock, AutoStart: true})
	if err != nil {
		t.Fatal(err)
	}
	defer fc.Close()

	// Program emits OSC 7501 idle status and reads stdin lines without exiting.
	trm, err := fc.TerminalRun(ctx, RunParams{
		Argv: []string{
			"/bin/sh", "-c",
			`printf '\033]7501;{"app":"claude-code","state":"idle"}\007READY_IDLE\n'; while IFS= read -r l; do printf 'RECV:%s\n' "$l"; done`,
		},
		NoParent: true,
	})
	if err != nil {
		t.Fatalf("TerminalRun: %v", err)
	}
	defer func() { _, _ = fc.TerminalKill(context.Background(), trm.Address) }()

	att, err := fc.Attach(ctx, AttachParams{
		Terminal: trm.Address,
		Cols:     80,
		Rows:     24,
	})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	defer att.Close()

	if !att.Result.AutomaticInput {
		t.Fatal("expected hc 0.1.22 AttachResult.AutomaticInput == true")
	}

	// Drain until READY_IDLE appears on screen.
	var screen bytes.Buffer
	for !bytes.Contains(screen.Bytes(), []byte("READY_IDLE")) {
		ev, err := att.Next(ctx)
		if err != nil {
			t.Fatalf("waiting for READY_IDLE: %v", err)
		}
		if ev.Kind == FrameData {
			screen.Write(ev.Data)
		}
	}

	plain, err := NewClient(ClientOptions{Socket: iso.sock, AutoStart: false})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Non-human input (user=false -> AUTOMATIC_INPUT kind=6) without Enter MUST NOT
	// trigger herdr-core's 60s human draft_wait: terminal.send completes in ~3s quiet pause!
	if err := att.WriteInput([]byte("auto_prefix_"), false); err != nil {
		t.Fatalf("WriteInput(user=false): %v", err)
	}
	sendStart := time.Now()
	sendCtx, sendCancel := context.WithTimeout(ctx, 10*time.Second)
	err = plain.Call(sendCtx, 10*time.Second, "terminal.send", map[string]any{
		"terminal": trm.Address,
		"text":     "after_auto",
	}, nil)
	sendCancel()
	if err != nil {
		t.Fatalf("terminal.send after AUTOMATIC_INPUT timed out (draft_wait was triggered!): %v", err)
	}
	if elapsed := time.Since(sendStart); elapsed > 9*time.Second {
		t.Fatalf("terminal.send took %s, expected fast completion without 60s draft_wait", elapsed)
	}

	// Drain until RECV:auto_prefix_after_auto is echoed.
	for !bytes.Contains(screen.Bytes(), []byte("RECV:auto_prefix_after_auto")) {
		ev, err := att.Next(ctx)
		if err != nil {
			t.Fatalf("draining RECV: %v", err)
		}
		if ev.Kind == FrameData {
			screen.Write(ev.Data)
		}
	}

	// 2. Contrast: human input (user=true -> DATA kind=0) without Enter DOES start the
	// 60s human draft_wait, so a 4.5s terminal.send holds and times out instead of clobbering!
	if err := att.WriteInput([]byte("human_unsent_draft"), true); err != nil {
		t.Fatalf("WriteInput(user=true): %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	holdCtx, holdCancel := context.WithTimeout(ctx, 4500*time.Millisecond)
	err = plain.Call(holdCtx, 4500*time.Millisecond, "terminal.send", map[string]any{
		"terminal": trm.Address,
		"text":     "should_wait_for_human_draft",
	}, nil)
	holdCancel()
	if err == nil {
		t.Fatal("expected terminal.send after human DATA draft to hold past 4.5s under 60s draft_wait")
	}
}

func TestLiveUpdateFromHotRestartKeepsShellPIDAndStreamAlive(t *testing.T) {
	iso := newIsolatedHC(t)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()

	fc, err := NewFramedClient(ClientOptions{Socket: iso.sock, AutoStart: true})
	if err != nil {
		t.Fatal(err)
	}
	defer fc.Close()

	stBefore, err := fc.ServerStatus(ctx)
	if err != nil {
		t.Fatalf("ServerStatus before update: %v", err)
	}

	// Place a valid herdr-app document on the live core and test SyncHerdrAppPlacement too!
	initialDoc := map[string]any{
		"spaces": []any{},
		"theme":  "dark",
	}
	if _, err := fc.DocSet(ctx, HerdrAppDocName, initialDoc, 0); err != nil {
		t.Fatalf("DocSet initial herdr-app: %v", err)
	}

	cwd := t.TempDir()
	trm, err := fc.TerminalRun(ctx, RunParams{
		Argv:     []string{"/bin/sh"},
		Cwd:      cwd,
		Labels:   map[string]string{"argo.owned": "1"},
		Keep:     true,
		NoParent: true,
	})
	if err != nil {
		t.Fatalf("TerminalRun shell: %v", err)
	}
	defer func() { _, _ = fc.TerminalKill(context.Background(), trm.Address) }()

	if err := SyncHerdrAppPlacement(ctx, fc, cwd, "live-ws", "Live Shell", trm.Address); err != nil {
		t.Fatalf("SyncHerdrAppPlacement live: %v", err)
	}
	infoBefore, err := fc.TerminalGet(ctx, trm.Address)
	if err != nil {
		t.Fatalf("TerminalGet before update: %v", err)
	}
	if infoBefore.Labels[LabelWhere] != "live-ws / Live Shell" || infoBefore.Labels[LabelHerdrSeen] != "0" {
		t.Fatalf("unexpected live labels: %+v", infoBefore.Labels)
	}

	att1, err := fc.Attach(ctx, AttachParams{
		Terminal: trm.Address,
		Cols:     80,
		Rows:     24,
	})
	if err != nil {
		t.Fatalf("Attach before update: %v", err)
	}
	if err := att1.WriteInput([]byte("echo SHELL_PID_BEFORE=$$\n"), false); err != nil {
		t.Fatalf("WriteInput before update: %v", err)
	}

	shellPIDBefore := readShellPIDMarker(t, ctx, att1, "SHELL_PID_BEFORE=")

	// Perform Update --from <seed> while the shell and FramedClient are live!
	updRes, err := Update(ctx, UpdateOptions{
		FromFile: iso.seed,
		Force:    true,
	})
	if err != nil {
		t.Fatalf("Update --from: %v", err)
	}
	wantInstalled := filepath.Join(os.Getenv("HOME"), ".local", "bin", "herdr-core")
	if !updRes.Restarted || updRes.Path != wantInstalled {
		t.Fatalf("UpdateResult = %+v, want Restarted=true Path=%s", updRes, wantInstalled)
	}

	// Old attachment observes ErrDisconnected (NOT FrameClose exit!) during hot restart.
	for {
		ev, err := att1.Next(ctx)
		if err != nil {
			if !errors.Is(err, ErrDisconnected) {
				t.Fatalf("att1 after hot restart returned %v, want ErrDisconnected", err)
			}
			break
		}
		if ev.Kind == FrameClose {
			t.Fatalf("live shell unexpectedly exited during hot restart: %+v", ev.Close)
		}
	}
	_ = att1.Close()

	// FramedClient automatically reconnects with fast backoff (25ms..250ms) to the new core!
	stAfter, err := fc.ServerStatus(ctx)
	if err != nil {
		t.Fatalf("ServerStatus after hot restart: %v", err)
	}
	if stAfter.PID == stBefore.PID {
		t.Fatalf("expected core PID to rotate after hot restart, stayed %d", stAfter.PID)
	}
	if stAfter.Live < 1 {
		t.Fatalf("expected live terminal count >= 1 after hot restart, got %d", stAfter.Live)
	}

	// Re-attach on the same FramedClient and verify the EXACT SAME shell PID is still running!
	att2, err := fc.Attach(ctx, AttachParams{
		Terminal: trm.Address,
		Cols:     80,
		Rows:     24,
		Resumed:  true,
	})
	if err != nil {
		t.Fatalf("re-Attach after hot restart: %v", err)
	}
	defer att2.Close()

	if err := att2.WriteInput([]byte("echo SHELL_PID_AFTER=$$\n"), false); err != nil {
		t.Fatalf("WriteInput after hot restart: %v", err)
	}
	shellPIDAfter := readShellPIDMarker(t, ctx, att2, "SHELL_PID_AFTER=")
	if shellPIDAfter != shellPIDBefore {
		t.Fatalf("shell PID changed across hot restart: before=%d after=%d", shellPIDBefore, shellPIDAfter)
	}
}

func readShellPIDMarker(t *testing.T, ctx context.Context, att *Attachment, prefix string) int {
	t.Helper()
	var buf bytes.Buffer
	for {
		ev, err := att.Next(ctx)
		if err != nil {
			t.Fatalf("reading %s: %v (output so far: %q)", prefix, err, buf.String())
		}
		if ev.Kind != FrameData {
			continue
		}
		buf.Write(ev.Data)
		text := buf.String()
		// Search past the echoed command line (`echo SHELL_PID_...=$$`) for a numeric value!
		search := text
		for {
			idx := strings.Index(search, prefix)
			if idx < 0 {
				break
			}
			after := search[idx+len(prefix):]
			nl := strings.IndexAny(after, "\r\n")
			if nl >= 0 {
				candidate := strings.TrimSpace(after[:nl])
				if pid, err := strconv.Atoi(candidate); err == nil && pid > 0 {
					return pid
				}
				search = after[nl:]
			} else {
				break
			}
		}
	}
}

func ExampleClient_Probe() {
	// Model an absent socket without relying on a global /tmp name being
	// unused or on permission to dial Unix sockets in the test environment.
	c, _ := NewClient(ClientOptions{
		Socket:    "/tmp/nonexistent-example.sock",
		AutoStart: false,
		DialFunc:  func(context.Context, string) (net.Conn, error) { return nil, os.ErrNotExist },
	})
	_, err := c.Probe(context.Background())
	fmt.Println(errors.Is(err, ErrNoSocket))
	// Output: true
}
