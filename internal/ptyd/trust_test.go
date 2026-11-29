package ptyd

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	termvt "github.com/charmbracelet/x/vt"
	"github.com/creack/pty"
)

const trustFixtureCwd = "/tmp/argo-codex-trust-20261101/round4/repo"

func trustFixtureText(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/claude-2.1.289-untrusted.bin")
	if err != nil {
		t.Fatal(err)
	}
	emu := termvt.NewSafeEmulator(120, 40)
	closer, _ := emu.InputPipe().(io.Closer)
	go io.Copy(io.Discard, emu)
	defer closer.Close()
	if _, err := emu.Write(raw); err != nil {
		t.Fatal(err)
	}
	return emu.String()
}

func TestClaudeTrustMatcherFromNativeScreen(t *testing.T) {
	t.Parallel()
	text := trustFixtureText(t)
	if got := claudeTrustMatchText(text, trustFixtureCwd); got.action != trustActionDown {
		t.Fatalf("native screen action = %+v, want Down\n%s", got, text)
	}
	if got := claudeTrustMatchText(text, "/tmp/other"); got.action != trustActionReject {
		t.Fatalf("wrong cwd = %+v", got)
	}
	if got := claudeTrustMatchText(strings.Replace(text, "❯ No, exit", "  No, exit", 1), trustFixtureCwd); got.action != trustActionNone {
		t.Fatalf("missing focus = %+v", got)
	}
	focusedYes := strings.Replace(text, "❯ No, exit", "  No, exit", 1)
	focusedYes = strings.Replace(focusedYes, "  Yes, I trust this folder", "❯ Yes, I trust this folder", 1)
	if got := claudeTrustMatchText(focusedYes, trustFixtureCwd); got.action != trustActionEnter {
		t.Fatalf("focused Yes = %+v", got)
	}
	extra := strings.Replace(text, "Security guide", "This folder adds 2 permission rules\nSecurity guide", 1)
	if got := claudeTrustMatchText(extra, trustFixtureCwd); got.action != trustActionReject {
		t.Fatalf("extra grants = %+v", got)
	}
	if got := claudeTrustMatchText("auto mode on\n❯ ", trustFixtureCwd); got.action != trustActionComposer {
		t.Fatalf("composer = %+v", got)
	}
	if got := claudeTrustMatchText("Do you want to proceed?\n❯ 1. Yes", trustFixtureCwd); got.action != trustActionNone {
		t.Fatalf("permission prompt = %+v", got)
	}
}

func TestNewTrustObserverRequiresOwnedLaunch(t *testing.T) {
	t.Parallel()
	cwd := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(cwd, 0755); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(map[string]string{"run": "run-1", "engine": "claude"})
	ok := &TrustSpec{Kind: "claude-trust", Run: "run-1", Engine: "claude", Path: cwd}
	argv := []string{"/bin/argo", "_agent", "run-1", "--", "claude"}
	tr, err := newTrustObserver(ok, argv, meta, cwd, 80, 24)
	if err != nil || tr == nil {
		t.Fatalf("valid observer: %v", err)
	}
	tr.close()
	for name, mutate := range map[string]func(*TrustSpec, *[]string, *[]byte, *string){
		"wrong kind":   func(s *TrustSpec, _ *[]string, _ *[]byte, _ *string) { s.Kind = "other" },
		"wrong run":    func(s *TrustSpec, _ *[]string, _ *[]byte, _ *string) { s.Run = "run-2" },
		"wrong engine": func(s *TrustSpec, _ *[]string, _ *[]byte, _ *string) { s.Engine = "codex" },
		"wrong cwd":    func(s *TrustSpec, _ *[]string, _ *[]byte, c *string) { *c = "/tmp/other" },
		"not _agent":   func(_ *TrustSpec, a *[]string, _ *[]byte, _ *string) { (*a)[1] = "hook" },
		"wrong meta": func(_ *TrustSpec, _ *[]string, m *[]byte, _ *string) {
			*m = []byte(`{"run":"run-2","engine":"claude"}`)
		},
		"root": func(s *TrustSpec, _ *[]string, _ *[]byte, c *string) { s.Path, *c = "/", "/" },
	} {
		t.Run(name, func(t *testing.T) {
			spec, av, mm, cc := *ok, append([]string(nil), argv...), append([]byte(nil), meta...), cwd
			mutate(&spec, &av, &mm, &cc)
			if tr, err := newTrustObserver(&spec, av, mm, cc, 80, 24); err == nil || tr != nil {
				t.Fatalf("mismatched spec accepted: %v", err)
			}
		})
	}
}

func TestStartupInputChecksCurrentReplayBoundary(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer ptmx.Close()
	defer tty.Close()
	term := newTestTerminal(ptmx, Info{Alive: true, CWD: cwd, Cols: 80, Rows: 24,
		Command: []string{"/bin/argo", "_agent", "run-1", "--", "claude"}}, 1024)
	old := term.replay.End()
	term.replay.Write([]byte("new output"))
	if err := term.startupInput(1, []byte("down"), cwd, "run-1", old, 80, 24); !errors.Is(err, errSnapshotStale) {
		t.Fatalf("stale replay boundary = %v", err)
	}
}

// The terminal records that the daemon itself answered the trust screen
// (Enter written), so loomd does not have to infer it from input times.
func TestStartupInputRecordsConfirmation(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer ptmx.Close()
	defer tty.Close()
	term := newTestTerminal(ptmx, Info{Alive: true, CWD: cwd, Cols: 80, Rows: 24, StartupTrust: TrustPending,
		Command: []string{"/bin/argo", "_agent", "run-1", "--", "claude"}}, 1024)
	end := term.replay.End()
	if err := term.startupInput(1, []byte("\x1b[B"), cwd, "run-1", end, 80, 24); err != nil || term.meta.StartupTrust != TrustPending {
		t.Fatalf("after Down: %v %q", err, term.meta.StartupTrust)
	}
	before := time.Now()
	if err := term.startupInput(2, []byte("\r"), cwd, "run-1", end, 80, 24); err != nil {
		t.Fatal(err)
	}
	if term.meta.StartupTrust != TrustConfirmed || term.meta.StartupTrustAt.Before(before) {
		t.Fatalf("after Enter: %q %v", term.meta.StartupTrust, term.meta.StartupTrustAt)
	}
}

func TestTrustResizeSameSizeAndCleanup(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	meta, _ := json.Marshal(map[string]string{"run": "run-1", "engine": "claude"})
	spec := &TrustSpec{Kind: "claude-trust", Run: "run-1", Engine: "claude", Path: cwd}
	argv := []string{"/bin/argo", "_agent", "run-1", "--", "claude"}
	tr, err := newTrustObserver(spec, argv, meta, cwd, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer ptmx.Close()
	defer tty.Close()
	term := newTestTerminal(ptmx, Info{Alive: true, CWD: cwd, Cols: 80, Rows: 24, Command: argv}, 1024)
	term.trust = tr
	if err := term.resize(80, 24); err != nil {
		t.Fatal(err)
	}
	tr.mu.Lock()
	if tr.closed || tr.phase != trustWaitScreen {
		t.Fatalf("same-size resize changed trust: closed=%v phase=%d", tr.closed, tr.phase)
	}
	tr.mu.Unlock()
	if err := term.resize(81, 24); err != nil {
		t.Fatal(err)
	}
	tr.mu.Lock()
	if tr.closed || tr.feedEnd != -1 {
		t.Fatalf("pre-stage resize did not wait for new output: closed=%v feedEnd=%d", tr.closed, tr.feedEnd)
	}
	tr.phase = trustWaitFocus
	tr.mu.Unlock()
	if err := term.resize(82, 24); err != nil {
		t.Fatal(err)
	}
	tr.mu.Lock()
	if !tr.closed || tr.phase != trustRejected {
		t.Fatalf("post-stage resize was not cleaned up: closed=%v phase=%d", tr.closed, tr.phase)
	}
	tr.mu.Unlock()
}

func TestTrustTimeoutClosesEmulator(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	meta, _ := json.Marshal(map[string]string{"run": "run-1", "engine": "claude"})
	spec := &TrustSpec{Kind: "claude-trust", Run: "run-1", Engine: "claude", Path: cwd}
	tr, err := newTrustObserver(spec, []string{"/bin/argo", "_agent", "run-1", "--", "claude"}, meta, cwd, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	tr.timeout()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if !tr.closed || tr.phase != trustRejected {
		t.Fatalf("timeout left observer alive: closed=%v phase=%d", tr.closed, tr.phase)
	}
}
