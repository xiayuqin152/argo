package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func TestTerminalSubmitRefusesInterveningKey(t *testing.T) {
	for _, mode := range []string{"plain", "cli-send", "manual", "managed", "no-hook"} {
		paste := pasteStart + "original" + pasteEnd
		if mode == "cli-send" {
			paste = "original"
		}
		for _, edit := range []bool{false, true} {
			name, status, want := "own-paste", http.StatusOK, paste+"\r"
			if edit {
				name, status, want = "edited", http.StatusConflict, paste
			}
			t.Run(mode+"/"+name, func(t *testing.T) {
				s, m, term := managedInputFixture(t)
				body := map[string]any{"data": paste, "submit": true, "guard": true}
				before, after := idleScreen, ptyd.Screen{Lines: []string{"❯ original"}, CursorX: 10}
				switch mode {
				case "plain":
					term.Agent = nil
				case "cli-send":
					term.Agent = nil
					body["user"] = false // argo-cli terminal send --submit
				case "manual":
					term.Agent, term.PID = nil, os.Getpid()
					body["target"] = stubManualModel(t)
				case "managed":
					s.signalWatch = map[string]*signalWatch{term.ID: {}}
				case "no-hook":
					m.Profile.Engine, m.Profile.Command = "other", "gemini"
					if err := store.Promote(m); err != nil {
						t.Fatal(err)
					}
					meta, err := json.Marshal(agentMeta{Run: m.ID, Launch: m.LaunchID, Engine: "other"})
					if err != nil {
						t.Fatal(err)
					}
					term.Agent = meta
					box := newGeminiScreens(t, "1-empty")
					before, after = box.read(), box.read()
					after.Lines[after.CursorY] = " > original"
				}
				// Read both frames from the fake daemon, including for the CLI fixtures.
				old := resumeScreen
				t.Cleanup(func() { resumeScreen = old })
				resumeScreen = nil
				var mu sync.Mutex
				var got string
				keys := ptyd.KeyboardState{ID: "terminal-generation"}
				s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
					return &ptyd.Response{OK: true, Version: ptyd.Version, PID: 42, KeyboardGuard: true}
				}, func(req ptyd.Request) ptyd.Response {
					mu.Lock()
					defer mu.Unlock()
					switch req.Op {
					case "get":
						snapshot := term
						snapshot.Keyboard = keys
						return ptyd.Response{OK: true, Terminal: &snapshot}
					case "screen":
						sc := before
						if got != "" {
							sc = after // the paste is visible, the intervening key isn't yet
						}
						sc.Keyboard = keys
						return ptyd.Response{OK: true, Screen: &sc}
					case "input", "input-agent":
						if req.Keyboard.ID != "" && req.Keyboard != keys {
							return ptyd.Response{Error: ptyd.ErrKeyboardChanged.Error()}
						}
						if req.Op == "input" && !req.Delivery && (req.User == nil || *req.User) {
							keys.Seq++ // only raw user frames count
						}
						got += string(req.Data)
						if edit && string(req.Data) == paste {
							keys.Seq++
						}
					default:
						t.Errorf("unexpected PTY request %q", req.Op)
					}
					return ptyd.Response{OK: true}
				})
				mux := http.NewServeMux()
				s.registerTerminalRoutes(mux)
				w := boundaryRequest(mux, "POST", "/api/terminals/"+term.ID+"/input", body, "")
				mu.Lock()
				defer mu.Unlock()
				if w.Code != status || got != want {
					t.Fatalf("HTTP %d writes=%q, want %d writes=%q", w.Code, got, status, want)
				}
				assertNotSent(t, w, false)
			})
		}
	}
}

func TestGuardedInputDialogDuringHello(t *testing.T) {
	const paste = "\x1b[200~继续\x1b[201~"
	for _, tc := range []struct {
		code string
		want string
	}{
		{"dialog", ""},
		{"dialog_enter", paste},
	} {
		t.Run(tc.code, func(t *testing.T) {
			s, _, term := managedInputFixture(t)
			s.submitLocks = map[string]*submitLock{term.ID: {}}
			ready := make(chan struct{})
			close(ready)
			s.signalWatch = map[string]*signalWatch{term.ID: {ready: ready}}
			// The last identity read sees a prompt. A permission dialog
			// opens during the following input handshake.
			var armed, dialog atomic.Bool
			writes := make(chan string, 2)
			s.PTY = fakePTYWithHello(t, func() *ptyd.Response {
				dialog.Store(armed.Load())
				return &ptyd.Response{OK: true, Version: ptyd.Version}
			}, func(req ptyd.Request) ptyd.Response {
				switch req.Op {
				case "get":
					armed.Store(tc.want == "" || len(writes) > 0)
					return ptyd.Response{OK: true, Terminal: &term}
				case "input-agent":
					writes <- string(req.Data)
				case "repaint":
				default:
					t.Errorf("unexpected request %q", req.Op)
				}
				return ptyd.Response{OK: true}
			})
			stubScreen(t, promptScreen, nil)
			resumeScreen = func(*Server, string) (ptyd.Screen, error) {
				if dialog.Load() {
					return permissionScreen, nil
				}
				return promptScreen, nil
			}
			mux := http.NewServeMux()
			mux.HandleFunc("POST /{id}", s.inputTerminal)
			w := boundaryRequest(mux, "POST", "/"+term.ID, map[string]any{"data": paste, "submit": true}, "")
			var got string
			for len(writes) > 0 {
				got += <-writes
			}
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"`+tc.code+`"`) || got != tc.want {
				t.Fatalf("input %q: %d %s", got, w.Code, w.Body)
			}
			assertNotSent(t, w, tc.want == "")
		})
	}
}

func TestReplyQuestionIDHasOneSpellingPerItem(t *testing.T) {
	// The persisted reply claim compares the exact ID, even while the
	// terminal still shows the same question after a successful write.
	for _, k := range []int{0, 1, 12} {
		if base, got := splitItemID(itemID("ask", k)); base != "ask" || got != k {
			t.Fatalf("item %d resolved to %q, %d", k, base, got)
		}
	}
	for _, id := range []string{"ask#0", "ask#01", "ask#+1", "ask#012"} {
		if _, k := splitItemID(id); k >= 0 {
			t.Errorf("%q aliases item %d", id, k)
		}
	}
}

func TestReplyRejectsChangedLaunchBeforeClaim(t *testing.T) {
	s, m, term := managedInputFixture(t)
	askQuestion(t, m, "question")
	e, err := s.agents.load(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	id := questionIdentity(m, e.snap.Agents[0])
	e.mu.Unlock()
	if id == "" {
		t.Fatal("missing question ID")
	}
	// The listing still has the old launch. The fresh PTY read sees the
	// same terminal and run with a different CLI behind them.
	current := term
	current.Agent, err = json.Marshal(agentMeta{Run: m.ID, Launch: "restarted", Engine: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	s.PTY = fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
		switch req.Op {
		case "list":
			return ptyd.Response{OK: true, Terminals: []ptyd.Info{term}}
		case "get":
			return ptyd.Response{OK: true, Terminal: &current}
		case "input-agent":
			t.Errorf("sent %q to launch %q", req.Data, req.Launch)
		}
		return ptyd.Response{Error: "unexpected request"}
	})
	mux := http.NewServeMux()
	mux.HandleFunc("POST /{run}", s.replyToQuestion)
	w := boundaryRequest(mux, "POST", "/"+m.ID, map[string]string{"terminal": term.ID, "questionID": id, "text": "同意"}, "")
	if w.Code != http.StatusConflict {
		t.Fatalf("reply: %d %s", w.Code, w.Body)
	}
	assertNotSent(t, w, true)
	var claims map[string]string
	if err := store.Read(m.ID, "question-replies.json", &claims); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected reply claim: %v, %v", claims, err)
	}
}

func TestReplyMultilinePasteBoundary(t *testing.T) {
	// The limit counts UTF-8 bytes after normalizing line endings.
	line := strings.Repeat("中", (64<<10-4)/3)
	text, err := messageText("term", line+"\r\n\tX\r")
	if err != nil || text != line+"\n\tX\n" {
		t.Fatalf("normalized reply: %d bytes, %v", len(text), err)
	}
	ask := &model.Ask{Options: []string{"甲", "乙"}}
	for engine, prefix := range map[string]string{"claude": "3", "codex": "\x7f\x1b[B\x1b[B\x1b[B"} {
		keys, err := answerKeys(engine, ask, text)
		if err != nil || string(keys) != prefix+"\x1b[200~"+text+"\x1b[201~\r" {
			t.Errorf("%s: expected one bracketed paste and one Enter, got %d bytes, %v", engine, len(keys), err)
		}
	}
	for _, invalid := range []string{text + "x", "中\x07文", "中\x1b[201~文"} {
		if _, err := messageText("term", invalid); err == nil {
			t.Errorf("accepted invalid reply of %d bytes", len(invalid))
		}
	}
}
