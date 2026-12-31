package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/ptyd"
)

func TestTerminalDialogReadAndAnswer(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	sid := "82111111-2222-4333-8444-666666666666"
	cli := filepath.Join(e.home, "bin", "claude")
	writeExec(t, cli, "#!/bin/sh\nwhile :; do sleep 1; done\n")
	write(t, providers.ClaudeTranscriptPath(filepath.Join(e.home, ".claude"), root, sid), `{"type":"user","sessionId":"`+sid+`","cwd":"`+root+`","message":{"content":"hello"}}`+"\n")
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": cli + " --session-id " + sid + "\n"}, nil)
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Session != nil })
	info, err := e.s.PTY.Get(term.ID)
	if err != nil {
		t.Fatal(err)
	}
	u := e.s.unmanagedOf(info)

	dialogScreen := ptyd.Screen{
		Lines: []string{
			" git status",
			"╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌",
			" Do you want to proceed?",
			" ❯ 1. Yes",
			"   2. Yes, and don't ask again for git status",
			"   3. No",
			" Esc to cancel",
		},
		CursorX: 1,
		CursorY: 3,
	}
	origInput := interruptInput
	defer func() { interruptInput = origInput }()

	var written []string
	interruptInput = func(_ *Server, _ context.Context, got ptyd.Info, data []byte, check func() error) error {
		if got.ID != term.ID {
			t.Fatalf("unexpected terminal %s", got.ID)
		}
		if check != nil {
			if err := check(); err != nil {
				return err
			}
		}
		written = append(written, string(data))
		return nil
	}
	defer swapResumeScreen(func(*Server, string) (ptyd.Screen, error) { return dialogScreen, nil })()

	var view struct {
		Open bool `json:"open"`
		Menu struct {
			Prompt      string   `json:"prompt"`
			Detail      string   `json:"detail"`
			Options     []string `json:"options"`
			Fingerprint string   `json:"fingerprint"`
		} `json:"menu"`
	}
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/dialog", nil, &view)
	if !view.Open || view.Menu.Prompt != "Do you want to proceed?" || len(view.Menu.Options) != 3 {
		t.Fatalf("unexpected dialog view: %+v", view)
	}

	// Mismatched fingerprint is rejected without writing to PTY.
	wBad := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/dialog", map[string]any{
		"target":      u.identity,
		"fingerprint": "stale-fingerprint",
		"index":       0,
		"label":       "Yes",
	}, bearer)
	if wBad.Code != http.StatusConflict || len(written) != 0 {
		t.Fatalf("stale fingerprint accepted: %d %s written=%v", wBad.Code, wBad.Body, written)
	}

	// Exact match sends the chosen digit key ('3' for No).
	wOK := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/dialog", map[string]any{
		"target":      u.identity,
		"fingerprint": view.Menu.Fingerprint,
		"index":       2,
		"label":       "No",
	}, bearer)
	if wOK.Code != http.StatusOK || len(written) != 1 || written[0] != "3" {
		t.Fatalf("dialog answer failed: %d %s written=%v", wOK.Code, wOK.Body, written)
	}
	var resp map[string]any
	if err := json.Unmarshal(wOK.Body.Bytes(), &resp); err != nil || resp["sent"] != true {
		t.Fatalf("unexpected response: %s", wOK.Body)
	}
}

func TestTerminalDialogBindsScrollablePermissionToCurrentAsk(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	root, _ := e.repos()
	term, m := notificationAgent(t, e, e.workspace(root), root)
	showScreen(t, ptyd.Screen{Lines: []string{
		" │ echo finished", strings.Repeat("╌", 80),
		" │ Dangerous rm operation on possibly-empty variable path: ${…}/srv",
		"", " Do you want to proceed?", " ❯ 1. Yes", "   2. No",
		" ↑ 121 more lines", " tab to amend · esc to cancel",
	}})
	notificationHook(t, m, "PermissionRequest", map[string]any{
		"tool_name": "Bash", "tool_input": map[string]any{"command": "echo demo"},
	})
	q := waitingQuestion(t, e, m.ID)
	path := "/api/terminals/" + term.ID + "/dialog"
	var view struct {
		Open bool                 `json:"open"`
		Menu providers.ClaudeMenu `json:"menu"`
	}
	e.api(http.MethodGet, path, nil, &view)
	if !view.Open || view.Menu.HiddenLines != 121 {
		t.Fatalf("expected the active scrollable permission: %+v", view)
	}
	body := map[string]any{
		"agent": q.Agent, "questionID": "previous-permission",
		"fingerprint": view.Menu.Fingerprint, "index": 0, "label": "Yes",
	}
	stale := e.do(http.MethodPost, path, body, bearer)
	if stale.Code != http.StatusConflict {
		t.Fatalf("stale permission accepted: %d %s", stale.Code, stale.Body)
	}
	assertNotSent(t, stale, true)
	body["questionID"], body["index"], body["label"] = q.QuestionID, 1, "No"
	e.api(http.MethodPost, path, body, nil)
	waitNotificationInput(t, e, m.ID, "2")
}

func TestCancelDialogBindsVisiblePermission(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	root, _ := e.repos()
	term, manifest := notificationAgent(t, e, e.workspace(root), root)
	showScreen(t, ptyd.Screen{Lines: []string{
		" │ echo demo", strings.Repeat("╌", 80), " Do you want to proceed?",
		" ❯ 1. Yes", "   2. No", " Esc to cancel",
	}})
	notificationHook(t, manifest, "PermissionRequest", map[string]any{
		"tool_name": "Bash", "tool_input": map[string]any{"command": "echo demo"},
	})
	q := waitingQuestion(t, e, manifest.ID)
	base := "/api/terminals/" + term.ID
	var view struct{ Menu providers.ClaudeMenu }
	e.api(http.MethodGet, base+"/dialog", nil, &view)
	if view.Menu.Fingerprint == "" {
		t.Fatal("missing menu fingerprint")
	}
	path := base + "/cancel-dialog"
	for _, body := range []map[string]any{
		{"questionID": "previous", "agent": q.Agent, "fingerprint": view.Menu.Fingerprint},
		{"questionID": q.QuestionID, "agent": q.Agent, "fingerprint": "different menu"},
	} {
		w := e.do(http.MethodPost, path, body, bearer)
		if w.Code != http.StatusConflict {
			t.Fatalf("stale cancel %v: %d %s", body, w.Code, w.Body)
		}
		assertNotSent(t, w, true)
	}
	e.api(http.MethodPost, path, map[string]any{
		"questionID": q.QuestionID, "agent": q.Agent, "fingerprint": view.Menu.Fingerprint,
	}, nil)
	waitNotificationInput(t, e, manifest.ID, "\x1b")
}

func TestTerminalDialogAttemptReplaysUncertainWrite(t *testing.T) {
	dialogScreen := ptyd.Screen{
		Lines: []string{
			" git status",
			"╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌",
			" Do you want to proceed?",
			" ❯ 1. Yes",
			"   2. Yes, and don't ask again for git status",
			"   3. No",
			" Esc to cancel",
		},
		CursorX: 1,
		CursorY: 3,
	}
	menu, ok := providers.ClaudeDialogMenu(dialogScreen.Lines)
	if !ok {
		t.Fatal("fixture did not parse as Claude dialog menu")
	}

	for _, tc := range []struct {
		name      string
		injectErr error
	}{
		{name: "agent-input-unknown", injectErr: fmt.Errorf("%w: %w", errAgentInputUnknown, ptyd.ErrNoAnswer)},
		{name: "maybe-sent", injectErr: markMaybeSent(ptyd.ErrNoAnswer)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, term := managedInputFixture(t)
			s.attempts = newAttemptCache()
			s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
				return ptyd.Response{OK: true, Terminal: &term, Screen: &dialogScreen}
			})
			origInput := interruptInput
			t.Cleanup(func() { interruptInput = origInput })

			var calls atomic.Int32
			interruptInput = func(_ *Server, _ context.Context, _ ptyd.Info, _ []byte, _ func() error) error {
				calls.Add(1)
				return tc.injectErr
			}

			mux := http.NewServeMux()
			s.registerTerminalRoutes(mux)
			body := map[string]any{
				"fingerprint": menu.Fingerprint,
				"index":       0,
				"label":       menu.Options[0],
			}
			first := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/dialog", body, "dialog-attempt-1")
			again := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/dialog", body, "dialog-attempt-1")
			if first.Code != http.StatusConflict || !strings.Contains(first.Body.String(), `"code":"guard"`) {
				t.Fatalf("first = %d %s", first.Code, first.Body)
			}
			if again.Code != http.StatusConflict || again.Header().Get("X-Loom-Duplicate") != "1" ||
				again.Body.String() != first.Body.String() || calls.Load() != 1 {
				t.Fatalf("replay = %d %s dup=%q calls=%d", again.Code, again.Body, again.Header().Get("X-Loom-Duplicate"), calls.Load())
			}
			assertNotSent(t, first, false)
			assertNotSent(t, again, false)
		})
	}

	t.Run("pre-write-held-remains-retryable", func(t *testing.T) {
		s, _, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			return ptyd.Response{OK: true, Terminal: &term, Screen: &dialogScreen}
		})
		origInput := interruptInput
		t.Cleanup(func() { interruptInput = origInput })

		var calls atomic.Int32
		interruptInput = func(_ *Server, _ context.Context, _ ptyd.Info, _ []byte, _ func() error) error {
			if calls.Add(1) == 1 {
				return errHeld{"终端选项已变化，请核对最新提示后再选"}
			}
			return nil
		}

		mux := http.NewServeMux()
		s.registerTerminalRoutes(mux)
		body := map[string]any{
			"fingerprint": menu.Fingerprint,
			"index":       0,
			"label":       menu.Options[0],
		}
		first := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/dialog", body, "dialog-attempt-2")
		if first.Code != http.StatusConflict {
			t.Fatalf("first = %d %s", first.Code, first.Body)
		}
		assertNotSent(t, first, true)
		retry := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/dialog", body, "dialog-attempt-2")
		if retry.Code != http.StatusOK || retry.Header().Get("X-Loom-Duplicate") != "" || calls.Load() != 2 {
			t.Fatalf("retry = %d %s dup=%q calls=%d", retry.Code, retry.Body, retry.Header().Get("X-Loom-Duplicate"), calls.Load())
		}
	})
}

func TestTerminalDialogUnnumberedArrowAndPhDropsRecovery(t *testing.T) {
	t.Run("kxn_unnumbered_arrow_navigation", func(t *testing.T) {
		s, _, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		var screenMu sync.Mutex
		curScreen := ptyd.Screen{
			Lines: []string{
				"Opus now runs on usage credits. Switch models?",
				"❯ Continue with usage credits",
				"  Stay on Sonnet",
				"  Learn more",
				"Enter to confirm · Esc to cancel",
			},
		}
		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			screenMu.Lock()
			sc := curScreen
			screenMu.Unlock()
			return ptyd.Response{OK: true, Terminal: &term, Screen: &sc}
		})
		origInput := interruptInput
		t.Cleanup(func() { interruptInput = origInput })

		var written []string
		interruptInput = func(_ *Server, _ context.Context, _ ptyd.Info, data []byte, check func() error) error {
			if check != nil {
				if err := check(); err != nil {
					return err
				}
			}
			written = append(written, string(data))
			return nil
		}

		mux := http.NewServeMux()
		s.registerTerminalRoutes(mux)

		getRec := httptest.NewRecorder()
		mux.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/api/terminals/"+term.ID+"/dialog", nil))
		if getRec.Code != http.StatusOK {
			t.Fatalf("GET dialog = %d %s", getRec.Code, getRec.Body)
		}
		var view struct {
			Open bool                 `json:"open"`
			Menu providers.ClaudeMenu `json:"menu"`
		}
		if err := json.Unmarshal(getRec.Body.Bytes(), &view); err != nil || !view.Open || view.Menu.Numbered || len(view.Menu.Options) != 3 {
			t.Fatalf("unexpected Kxn dialog view: %+v (err=%v)", view, err)
		}

		cases := []struct {
			index int
			label string
			want  string
		}{
			{0, "Continue with usage credits", "\r"},
			{1, "Stay on Sonnet", "\x1b[B\r"},
			{2, "Learn more", "\x1b[B\x1b[B\r"},
		}
		for i, tc := range cases {
			written = nil
			w := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/dialog", map[string]any{
				"fingerprint": view.Menu.Fingerprint,
				"index":       tc.index,
				"label":       tc.label,
			}, fmt.Sprintf("kxn-down-%d", i))
			if w.Code != http.StatusOK || len(written) != 1 || written[0] != tc.want {
				t.Fatalf("index=%d: status=%d body=%s written=%q want=%q", tc.index, w.Code, w.Body, written, tc.want)
			}
		}

		// Move highlight to option 2 and verify Up-arrow navigation.
		screenMu.Lock()
		curScreen = ptyd.Screen{
			Lines: []string{
				"Opus now runs on usage credits. Switch models?",
				"  Continue with usage credits",
				"  Stay on Sonnet",
				"❯ Learn more",
				"Enter to confirm · Esc to cancel",
			},
		}
		screenMu.Unlock()
		written = nil
		wUp := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/dialog", map[string]any{
			"fingerprint": view.Menu.Fingerprint,
			"index":       0,
			"label":       "Continue with usage credits",
		}, "kxn-up-0")
		if wUp.Code != http.StatusOK || len(written) != 1 || written[0] != "\x1b[A\x1b[A\r" {
			t.Fatalf("up nav: status=%d body=%s written=%q want=%q", wUp.Code, wUp.Body, written, "\x1b[A\x1b[A\r")
		}
	})

	t.Run("numbered_not_answered_yet_and_needs_down_arrow", func(t *testing.T) {
		s, _, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		var screenMu sync.Mutex
		curScreen := ptyd.Screen{
			Lines: []string{
				"Switch model?",
				"❯ 1. Yes, switch to claude-sonnet-4-6",
				"  2. No, go back",
				"Not answered yet · wait a second, then press again",
			},
		}
		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			screenMu.Lock()
			sc := curScreen
			screenMu.Unlock()
			return ptyd.Response{OK: true, Terminal: &term, Screen: &sc}
		})
		origInput := interruptInput
		t.Cleanup(func() { interruptInput = origInput })

		var written []string
		interruptInput = func(_ *Server, _ context.Context, _ ptyd.Info, data []byte, check func() error) error {
			if check != nil {
				if err := check(); err != nil {
					return err
				}
			}
			written = append(written, string(data))
			return nil
		}

		mux := http.NewServeMux()
		s.registerTerminalRoutes(mux)

		menu, ok := providers.ClaudeDialogMenu(curScreen.Lines)
		if !ok || !menu.Numbered || !menu.NotAnsweredYet || menu.NeedsDownArrow {
			t.Fatalf("parsed menu = (%+v, %v)", menu, ok)
		}

		// Highlighted option under NotAnsweredYet sends "\r" (not "1").
		wRet := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/dialog", map[string]any{
			"fingerprint": menu.Fingerprint,
			"index":       0,
			"label":       menu.Options[0],
		}, "ph-return")
		if wRet.Code != http.StatusOK || len(written) != 1 || written[0] != "\r" {
			t.Fatalf("NotAnsweredYet highlighted: status=%d body=%s written=%q want=%q", wRet.Code, wRet.Body, written, "\r")
		}

		// Non-highlighted option still uses digit key "2".
		written = nil
		wTwo := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/dialog", map[string]any{
			"fingerprint": menu.Fingerprint,
			"index":       1,
			"label":       menu.Options[1],
		}, "ph-digit-2")
		if wTwo.Code != http.StatusOK || len(written) != 1 || written[0] != "2" {
			t.Fatalf("NotAnsweredYet non-highlighted: status=%d body=%s written=%q want=%q", wTwo.Code, wTwo.Body, written, "2")
		}

		// NeedsDownArrow sends "\x1b[B\x1b[A\r" to unlock Ph.drops() B.dropped=null lockout.
		screenMu.Lock()
		curScreen = ptyd.Screen{
			Lines: []string{
				"Switch model?",
				"❯ 1. Yes, switch to claude-sonnet-4-6",
				"  2. No, go back",
				"Not answered yet · ↓ after a second",
			},
		}
		screenMu.Unlock()
		written = nil
		wUnlock := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/dialog", map[string]any{
			"fingerprint": menu.Fingerprint,
			"index":       0,
			"label":       menu.Options[0],
		}, "ph-down-unlock")
		if wUnlock.Code != http.StatusOK || len(written) != 1 || written[0] != "\x1b[B\x1b[A\r" {
			t.Fatalf("NeedsDownArrow: status=%d body=%s written=%q want=%q", wUnlock.Code, wUnlock.Body, written, "\x1b[B\x1b[A\r")
		}
	})

	t.Run("unnumbered_highlight_drift_refused_after_hello", func(t *testing.T) {
		s, _, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		var reads atomic.Int32
		initial := ptyd.Screen{
			Lines: []string{
				"Opus now runs on usage credits. Switch models?",
				"❯ Continue with usage credits",
				"  Stay on Sonnet",
				"Enter to confirm · Esc to cancel",
			},
		}
		drifted := ptyd.Screen{
			Lines: []string{
				"Opus now runs on usage credits. Switch models?",
				"  Continue with usage credits",
				"❯ Stay on Sonnet",
				"Enter to confirm · Esc to cancel",
			},
		}
		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			sc := initial
			if req.Op == "screen" && reads.Add(1) >= 2 {
				sc = drifted
			}
			return ptyd.Response{OK: true, Terminal: &term, Screen: &sc}
		})
		origInput := interruptInput
		t.Cleanup(func() { interruptInput = origInput })

		var wrote atomic.Bool
		interruptInput = func(_ *Server, _ context.Context, _ ptyd.Info, _ []byte, check func() error) error {
			if check != nil {
				if err := check(); err != nil {
					return err
				}
			}
			wrote.Store(true)
			return nil
		}

		menu, ok := providers.ClaudeDialogMenu(initial.Lines)
		if !ok {
			t.Fatal("expected initial unnumbered menu")
		}
		mux := http.NewServeMux()
		s.registerTerminalRoutes(mux)
		w := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/dialog", map[string]any{
			"fingerprint": menu.Fingerprint,
			"index":       1,
			"label":       "Stay on Sonnet",
		}, "kxn-drift")
		if w.Code != http.StatusConflict || wrote.Load() {
			t.Fatalf("drifted highlight accepted: status=%d body=%s wrote=%v", w.Code, w.Body, wrote.Load())
		}
		assertNotSent(t, w, true)
	})

	t.Run("terminal_dialog_rescreens_blank_screen", func(t *testing.T) {
		s, _, term := managedInputFixture(t)
		var repainted atomic.Bool
		blank := ptyd.Screen{Lines: []string{"", ""}}
		kxn := ptyd.Screen{
			Lines: []string{
				"Opus now runs on usage credits. Switch models?",
				"❯ Continue with usage credits",
				"  Stay on Sonnet",
				"Enter to confirm · Esc to cancel",
			},
		}
		origRepaint := repaintTerminal
		t.Cleanup(func() { repaintTerminal = origRepaint })
		repaintTerminal = func(_ *Server, id string) error {
			if id != term.ID {
				t.Errorf("repaint id = %q, want %q", id, term.ID)
			}
			repainted.Store(true)
			return nil
		}
		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			sc := blank
			if repainted.Load() {
				sc = kxn
			}
			return ptyd.Response{OK: true, Terminal: &term, Screen: &sc}
		})
		mux := http.NewServeMux()
		s.registerTerminalRoutes(mux)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/terminals/"+term.ID+"/dialog", nil))
		if rec.Code != http.StatusOK || !repainted.Load() {
			t.Fatalf("GET blank dialog = %d %s repainted=%v", rec.Code, rec.Body, repainted.Load())
		}
		var view struct {
			Open bool                 `json:"open"`
			Menu providers.ClaudeMenu `json:"menu"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || !view.Open || view.Menu.Numbered || len(view.Menu.Options) != 2 {
			t.Fatalf("repainted dialog view = %+v (err=%v)", view, err)
		}
	})

	t.Run("terminal_dialog_skips_repaint_when_numbered_dialog_already_visible", func(t *testing.T) {
		s, _, term := managedInputFixture(t)
		var repainted atomic.Bool
		numbered := ptyd.Screen{
			Lines: []string{
				"Do you want to proceed?",
				"❯ 1. Yes",
				"  2. No",
				"Esc to cancel",
			},
		}
		origRepaint := repaintTerminal
		t.Cleanup(func() { repaintTerminal = origRepaint })
		repaintTerminal = func(_ *Server, _ string) error {
			repainted.Store(true)
			return nil
		}
		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			return ptyd.Response{OK: true, Terminal: &term, Screen: &numbered}
		})
		mux := http.NewServeMux()
		s.registerTerminalRoutes(mux)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/terminals/"+term.ID+"/dialog", nil))
		if rec.Code != http.StatusOK || repainted.Load() {
			t.Fatalf("GET visible numbered dialog = %d %s repainted=%v (want false)", rec.Code, rec.Body, repainted.Load())
		}
		var view struct {
			Open bool                 `json:"open"`
			Menu providers.ClaudeMenu `json:"menu"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || !view.Open || !view.Menu.Numbered || len(view.Menu.Options) != 2 {
			t.Fatalf("visible numbered dialog view = %+v (err=%v)", view, err)
		}
	})

	t.Run("numbered_stripped_type_something_focused_sends_digit_not_return", func(t *testing.T) {
		s, _, term := managedInputFixture(t)
		s.attempts = newAttemptCache()
		var screenMu sync.Mutex
		curScreen := ptyd.Screen{
			Lines: []string{
				"Switch model?",
				"  1. Yes, switch to claude-sonnet-4-6",
				"  2. No, go back",
				"❯ 3. Type something.",
				"Not answered yet · wait a second, then press again",
			},
		}
		s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			screenMu.Lock()
			sc := curScreen
			screenMu.Unlock()
			return ptyd.Response{OK: true, Terminal: &term, Screen: &sc}
		})
		origInput := interruptInput
		t.Cleanup(func() { interruptInput = origInput })

		var written []string
		interruptInput = func(_ *Server, _ context.Context, _ ptyd.Info, data []byte, check func() error) error {
			if check != nil {
				if err := check(); err != nil {
					return err
				}
			}
			written = append(written, string(data))
			return nil
		}

		mux := http.NewServeMux()
		s.registerTerminalRoutes(mux)

		menu, ok := providers.ClaudeDialogMenu(curScreen.Lines)
		if !ok || !menu.Numbered || menu.Highlighted != -1 || len(menu.Options) != 2 {
			t.Fatalf("parsed menu = (%+v, %v)", menu, ok)
		}
		// Index 0 must send digit "1" directly, never "\r" (which would activate 3. Type something.).
		w := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/dialog", map[string]any{
			"fingerprint": menu.Fingerprint,
			"index":       0,
			"label":       menu.Options[0],
		}, "stripped-type-something-1")
		if w.Code != http.StatusOK || len(written) != 1 || written[0] != "1" {
			t.Fatalf("index=0 with focused Type something.: status=%d body=%s written=%q want=%q", w.Code, w.Body, written, "1")
		}

		// Even under NeedsDownArrow, index 0 must still send digit "1", never "\x1b[B\x1b[A\r".
		screenMu.Lock()
		curScreen = ptyd.Screen{
			Lines: []string{
				"Switch model?",
				"  1. Yes, switch to claude-sonnet-4-6",
				"  2. No, go back",
				"❯ 3. Type something.",
				"Not answered yet · ↓ after a second",
			},
		}
		screenMu.Unlock()
		written = nil
		w2 := boundaryRequest(mux, http.MethodPost, "/api/terminals/"+term.ID+"/dialog", map[string]any{
			"fingerprint": menu.Fingerprint,
			"index":       0,
			"label":       menu.Options[0],
		}, "stripped-type-something-2")
		if w2.Code != http.StatusOK || len(written) != 1 || written[0] != "1" {
			t.Fatalf("index=0 with NeedsDownArrow + focused Type something.: status=%d body=%s written=%q want=%q", w2.Code, w2.Body, written, "1")
		}
	})
}
