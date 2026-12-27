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

	// Claude Code 2.1.358 redesigned trust screen ("Trust this folder?" vs broadened "home folder?").
	v2Folder := strings.Join([]string{
		"────────────────────────────────────────────────────────",
		" Trust this folder?",
		"",
		" " + trustFixtureCwd,
		"",
		" Files here can run code without asking. Learn more",
		"",
		" ❯ No, exit",
		"   Yes, I trust this folder",
		"",
		" enter to confirm · esc to cancel",
	}, "\n")
	if got := claudeTrustMatchText(v2Folder, trustFixtureCwd); got.action != trustActionDown {
		t.Fatalf("v2 folder trust = %+v, want Down", got)
	}
	v2FocusedYes := strings.Replace(strings.Replace(v2Folder, "❯ No, exit", "  No, exit", 1), "  Yes, I trust this folder", "❯ Yes, I trust this folder", 1)
	if got := claudeTrustMatchText(v2FocusedYes, trustFixtureCwd); got.action != trustActionEnter {
		t.Fatalf("v2 focused Yes = %+v, want Enter", got)
	}
	v2BroadHome := strings.Join([]string{
		"────────────────────────────────────────────────────────",
		" Trust this repository and your home folder?",
		"",
		" /tmp",
		" Opened from " + trustFixtureCwd,
		"",
		" Files here can run code without asking. Learn more",
		"",
		" ❯ No, exit",
		"   Yes, I trust this repository and my home folder",
		"",
		" enter to confirm · esc to cancel",
	}, "\n")
	if got := claudeTrustMatchText(v2BroadHome, trustFixtureCwd); got.action != trustActionReject {
		t.Fatalf("v2 broad home trust = %+v, want Reject", got)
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
	if !tr.closed || tr.phase != trustRejected || tr.emu != nil || tr.term != nil {
		t.Fatalf("timeout left observer or emulator alive: closed=%v phase=%d emu=%v term=%v", tr.closed, tr.phase, tr.emu != nil, tr.term != nil)
	}
}

func TestTrustObserverReleasesEmulatorAndDoneFastPath(t *testing.T) {
	cwd := t.TempDir()
	meta, _ := json.Marshal(map[string]string{"run": "run-fast", "engine": "claude"})
	spec := &TrustSpec{Kind: "claude-trust", Run: "run-fast", Engine: "claude", Path: cwd}
	argv := []string{"/bin/argo", "_agent", "run-fast", "--", "claude"}

	// 1. close() releases emu and term and enables lock-free done fast-path.
	tr1, err := newTrustObserver(spec, argv, meta, cwd, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	tr1.term = &terminal{}
	tr1.close()
	tr1.mu.Lock()
	if tr1.emu != nil || tr1.term != nil || !tr1.closed {
		tr1.mu.Unlock()
		t.Fatalf("close() retained references: emu=%v term=%v closed=%v", tr1.emu != nil, tr1.term != nil, tr1.closed)
	}
	// While tr1.mu is held, active() and observe() must return immediately via
	// the atomic done fast-path without acquiring tr1.mu (no deadlock).
	if tr1.active() {
		tr1.mu.Unlock()
		t.Fatal("active() returned true after close()")
	}
	tr1.observe(nil, []byte("hello"), 5)
	tr1.mu.Unlock()

	// 2. finishLocked() (e.g. composer accept) releases emu and term immediately.
	tr2, err := newTrustObserver(spec, argv, meta, cwd, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	tr2.term = &terminal{}
	tr2.mu.Lock()
	tr2.finishLocked(trustAccepted, "")
	if tr2.emu != nil || tr2.term != nil || !tr2.closed || !tr2.done.Load() {
		tr2.mu.Unlock()
		t.Fatalf("finishLocked() retained references: emu=%v term=%v closed=%v done=%v", tr2.emu != nil, tr2.term != nil, tr2.closed, tr2.done.Load())
	}
	if tr2.active() {
		tr2.mu.Unlock()
		t.Fatal("active() returned true after finishLocked()")
	}
	tr2.observe(nil, []byte("more"), 9)
	tr2.mu.Unlock()
}

func TestTrustStaleTimerGenerationIsNoop(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	meta, _ := json.Marshal(map[string]string{"run": "run-gen", "engine": "claude"})
	spec := &TrustSpec{Kind: "claude-trust", Run: "run-gen", Engine: "claude", Path: cwd}
	argv := []string{"/bin/argo", "_agent", "run-gen", "--", "claude"}

	tr, err := newTrustObserver(spec, argv, meta, cwd, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.close()

	// 1. Direct stale generation call after phase re-arm must be a complete no-op.
	tr.mu.Lock()
	staleGen := tr.timerGen
	origSlot := tr.slot
	if staleGen != 1 || origSlot == nil || tr.emu == nil {
		tr.mu.Unlock()
		t.Fatalf("initial state: gen=%d slot=%v emu=%v", staleGen, origSlot, tr.emu)
	}
	tr.phase = trustWaitFocus
	tr.armLocked(trustFocusWait)
	focusGen := tr.timerGen
	tr.mu.Unlock()
	if focusGen != staleGen+1 {
		t.Fatalf("armLocked gen = %d, want %d", focusGen, staleGen+1)
	}

	tr.timeoutGen(staleGen)
	tr.mu.Lock()
	if tr.closed || tr.done.Load() || tr.phase != trustWaitFocus || tr.slot != origSlot || tr.emu != origSlot.emu || tr.reason != "" {
		tr.mu.Unlock()
		t.Fatalf("stale timeoutGen(%d) mutated active phase: closed=%v done=%v phase=%d slot=%v reason=%q",
			staleGen, tr.closed, tr.done.Load(), tr.phase, tr.slot, tr.reason)
	}

	// 2. Real time.AfterFunc firing while tr.mu is held across a phase transition
	// must be ignored once it acquires tr.mu.
	tr.armLocked(time.Millisecond)
	time.Sleep(15 * time.Millisecond) // let the previous generation timer fire and block on tr.mu.Lock()
	tr.phase = trustWaitComposer
	tr.armLocked(trustAcceptWait)
	composerGen := tr.timerGen
	tr.mu.Unlock()

	time.Sleep(20 * time.Millisecond)
	tr.mu.Lock()
	if tr.closed || tr.done.Load() || tr.phase != trustWaitComposer || tr.slot != origSlot || tr.emu != origSlot.emu {
		tr.mu.Unlock()
		t.Fatalf("raced stale AfterFunc aborted new phase: closed=%v done=%v phase=%d slot=%v reason=%q",
			tr.closed, tr.done.Load(), tr.phase, tr.slot, tr.reason)
	}
	tr.mu.Unlock()

	// 3. Current generation timeout still closes observer and releases slot.
	tr.timeoutGen(composerGen)
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if !tr.closed || !tr.done.Load() || tr.phase != trustRejected || tr.slot != nil || tr.emu != nil {
		t.Fatalf("current timeoutGen(%d) did not close observer: closed=%v done=%v phase=%d slot=%v emu=%v",
			composerGen, tr.closed, tr.done.Load(), tr.phase, tr.slot, tr.emu)
	}
}

func TestTrustRefusesSymlinkHomeRootAndWrappedUnsafeGrants(t *testing.T) {
	fakeHomeReal := filepath.Join(t.TempDir(), "real-home")
	if err := os.MkdirAll(fakeHomeReal, 0700); err != nil {
		t.Fatal(err)
	}
	fakeHomeLink := filepath.Join(t.TempDir(), "home-link")
	if err := os.Symlink(fakeHomeReal, fakeHomeLink); err != nil {
		t.Fatal(err)
	}
	rootLink := filepath.Join(t.TempDir(), "root-link")
	if err := os.Symlink("/", rootLink); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHomeLink)

	meta, _ := json.Marshal(map[string]string{"run": "run-sym", "engine": "claude"})
	argv := []string{"/bin/argo", "_agent", "run-sym", "--", "claude"}
	for _, badDir := range []string{fakeHomeLink, fakeHomeReal, rootLink} {
		spec := &TrustSpec{Kind: "claude-trust", Run: "run-sym", Engine: "claude", Path: badDir}
		if tr, err := newTrustObserver(spec, argv, meta, badDir, 80, 24); err == nil || tr != nil {
			t.Fatalf("newTrustObserver(%q) accepted symlinked/canonical home or root: %v", badDir, err)
		}
		if trustPathMatches([]string{badDir}, badDir) || trustPathMatches([]string{fakeHomeReal}, badDir) || trustPathMatches([]string{"/"}, badDir) {
			t.Fatalf("trustPathMatches(%q) accepted forbidden home or root", badDir)
		}
	}

	// Narrow-pane wrapped unsafe-grant warnings and wrapped home-folder headings must reject.
	wrappedUnsafeV2 := strings.Join([]string{
		"────────────────────────────────────────",
		" Trust this folder?",
		"",
		" " + trustFixtureCwd,
		"",
		" Files here can run code without asking.",
		" Learn more",
		" Project settings in this folder will apply",
		" without asking.",
		"",
		" ❯ No, exit",
		"   Yes, I trust this folder",
		"",
		" enter to confirm · esc to cancel",
	}, "\n")
	if got := claudeTrustMatchText(wrappedUnsafeV2, trustFixtureCwd); got.action != trustActionReject {
		t.Fatalf("wrapped unsafe V2 grant = %+v, want Reject", got)
	}

	wrappedHomeV2 := strings.Join([]string{
		"────────────────────────────────────────",
		" Trust this repository and your",
		" home folder?",
		"",
		" /tmp",
		"",
		" Files here can run code without asking.",
		"",
		" ❯ No, exit",
		"   Yes, I trust this repository",
		"",
		" enter to confirm · esc to cancel",
	}, "\n")
	if got := claudeTrustMatchText(wrappedHomeV2, trustFixtureCwd); got.action != trustActionReject {
		t.Fatalf("wrapped V2 home heading = %+v, want Reject", got)
	}
}

