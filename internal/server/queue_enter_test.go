package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/ptyd"
)

func TestQueueEnterKeyboard(t *testing.T) {
	for _, tc := range []struct {
		name, text, box string
		images          []string
		hold, confirm   bool
	}{
		{"restored", "look", "look", nil, true, true},
		{"fold", "a\nb\nc", "[Pasted text #1 +2 lines]", nil, true, false},
		{"covered-fold", "a\nb\nc", "[Pasted text #1 +2 lines]", nil, true, true},
		{"between-images", "look", "[Image #1] [Image #2] look", []string{"a.png", "b.png"}, true, false},
		{"images", "look", "[Image #1] [Image #2] look", []string{"a.png", "b.png"}, false, false},
		{"lost-keyboard", "look", "look", nil, true, false},
		{"different-pty", "look", "look", nil, true, false},
		{"redraw", "look", "", nil, false, false},
		{"append", "look", "before look after", nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, m, term := managedInputFixture(t)
			notificationHook(t, m, "UserPromptSubmit", nil)
			notificationHook(t, m, "Stop", nil)
			stubQueueTerminals(t, map[string]ptyd.Info{m.ID: term})
			first := ptyd.KeyboardState{ID: "one"}
			keys, box := first, ""
			if tc.name == "append" {
				box = "before after"
			}
			rule := strings.Repeat("─", 40)
			stubScreen(t, idleScreen, nil)
			resumeScreen = func(*Server, string) (ptyd.Screen, error) {
				return ptyd.Screen{Lines: []string{rule, "❯ " + box, rule}, CursorY: 1, CursorX: 2 + len(box), Keyboard: keys}, nil
			}
			old := queueWriteAgentInput
			t.Cleanup(func() { queueWriteAgentInput = old })
			var writes []string
			race := false
			queueWriteAgentInput = func(_ *Server, _ context.Context, _ ptyd.Info, data []byte, _ bool, check func() error) error {
				if race {
					keys.Seq++ // a key during the confirmation handshake
				}
				if err := check(); err != nil {
					return markNotSent(err)
				}
				if tc.name == "covered-fold" && string(data) == "\r" && len(writes) == 1 && box == "" {
					return markNotSent(errDialog)
				}
				writes = append(writes, string(data))
				if string(data) == "\r" {
					box = ""
				} else if len(writes) <= len(tc.images) {
					box += fmt.Sprintf("[Image #%d] ", len(writes))
				} else {
					box = tc.box
				}
				if tc.hold && len(writes) == 1 {
					switch tc.name {
					case "covered-fold":
						box = ""
					case "lost-keyboard":
						keys = ptyd.KeyboardState{}
					case "different-pty":
						keys.ID = "two"
					default:
						keys.Seq++
					}
				}
				return nil
			}
			res, err := s.Deliver(m.ID, tc.text, DeliverOptions{When: "now", User: true, Submit: true, Images: tc.images})
			pastes := len(tc.images) + 1
			if err != nil || res.Pasted != tc.hold || res.Delivered == tc.hold {
				t.Fatalf("delivered=%t pasted=%t writes=%q err=%v", res.Delivered, res.Pasted, writes, err)
			}
			if !tc.hold {
				if len(writes) != pastes+1 || writes[pastes] != "\r" {
					t.Fatalf("unchanged keyboard: %q", writes)
				}
				return
			}
			saved := loadSavedQueue(t, m.ID)
			head := saved.pastedHead()
			if head == nil || head.Pasted.Keyboard != first || len(writes) != pastes ||
				len(saved.doc.Sent)+len(saved.doc.inputs) > 0 || !saved.doc.SubmittedAt.IsZero() {
				t.Fatalf("held draft: head=%+v writes=%q", head, writes)
			}
			reloadQueueHub(t, s)
			box = tc.box
			mux := http.NewServeMux()
			s.registerQueue(mux)
			send := func() int {
				return boundaryRequest(mux, "POST", "/api/agents/"+m.ID+"/queue/"+head.ID+"/send", nil, "").Code
			}
			if tc.name == "restored" {
				race = true
				if code := send(); code != 409 || len(writes) != pastes {
					t.Fatalf("confirmation raced a key: HTTP %d, writes=%q", code, writes)
				}
				race = false
			}
			if code := send(); tc.confirm && (code != 200 || len(writes) != pastes+1 || writes[pastes] != "\r") ||
				!tc.confirm && (code != 409 || len(writes) != pastes) {
				t.Fatalf("confirmation: HTTP %d, writes=%q", code, writes)
			}
		})
	}
}

func TestNoHookEnterKeyboard(t *testing.T) {
	for _, stage := range []string{"before-check", "after-check", "unchanged"} {
		t.Run(stage, func(t *testing.T) {
			s, _, term := managedInputFixture(t)
			dest := target{info: term, engine: "other", prompt: "gemini", name: "Gemini CLI"}
			sc := newGeminiScreens(t, "1-empty").read()
			sc.Keyboard.ID = "one"
			resumeScreen = func(*Server, string) (ptyd.Screen, error) { return sc, nil }
			old := queueWriteAgentInput
			t.Cleanup(func() { queueWriteAgentInput = old })
			var writes []string
			queueWriteAgentInput = func(_ *Server, _ context.Context, _ ptyd.Info, data []byte, _ bool, check func() error) error {
				if err := check(); err != nil {
					return markNotSent(err)
				}
				if string(data) == "\r" && stage == "after-check" {
					return markNotSent(errKeyboardChanged)
				}
				writes = append(writes, string(data))
				sc.Lines[sc.CursorY] = " > text"
				if stage == "before-check" {
					sc.Keyboard.Seq++
				}
				return nil
			}
			err := s.queue.write(&runQueue{}, dest, queueItem{Text: "text", Submit: true})
			want := []string{string(bracketedPaste("text"))}
			var refused errNoEnter
			if stage == "unchanged" {
				want = append(want, "\r")
			} else if !errors.As(err, &refused) {
				t.Fatalf("expected no-hook refusal, got %v", err)
			}
			if !slices.Equal(writes, want) || stage == "unchanged" && err != nil {
				t.Fatalf("no-hook draft: writes=%q err=%v", writes, err)
			}
		})
	}
}

func TestQuickCommandEnterKeyboard(t *testing.T) {
	s := &Server{ctx: t.Context()}
	info := ptyd.Info{ID: "term"}
	sc := idleScreen
	sc.Keyboard.ID = "one"
	stubScreen(t, sc, nil)
	text := "look"
	body := terminalInput{Data: &text, Submit: true}
	var writes []string
	err := s.writeTerminalParts(t.Context(), info.ID, "claude", body, func(data []byte, stage error) error {
		return s.quickWrite(t.Context(), info, "claude", stage, &body, func(check func() error) error {
			if err := check(); err != nil {
				return markNotSent(err)
			}
			writes = append(writes, string(data))
			sc.Keyboard.Seq++
			stubScreen(t, sc, nil)
			return nil
		})
	})
	if !errors.Is(err, errAgentWaitingEnter) || isNotSent(err) || !slices.Equal(writes, []string{text}) {
		t.Fatalf("quick command: writes=%q err=%v", writes, err)
	}
}

// An older daemon has InputAt but no keyboard sequence. A replacement can
// reuse a fold number or have just as many image chips as the original.
func TestQueueLegacyEnterAfterReplacement(t *testing.T) {
	for _, tc := range []struct {
		name, text, original, current string
		images                        []string
		key, send                     bool
	}{
		{"different-image", "look", "[Image #1] look", "[Image #2] look", []string{"/one.png"}, false, false},
		{"same-image-number", "look", "[Image #1] look", "[Image #1] look", []string{"/one.png"}, true, false},
		{"same-fold-number", "a\nb\nc", "[Pasted text #1 +2 lines]", "[Pasted text #1 +2 lines]", nil, true, false},
		{"original-fold", "a\nb\nc", "[Pasted text #1 +2 lines]", "[Pasted text #1 +2 lines]", nil, false, true},
		{"original-image", "look", "[Image #1] look", "[Image #1] look", []string{"/one.png"}, false, true},
		{"restored-text", "look", "look", "look", nil, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, m, term := managedInputFixture(t)
			notificationHook(t, m, "UserPromptSubmit", nil)
			notificationHook(t, m, "Stop", nil)
			terms := map[string]ptyd.Info{m.ID: term}
			stubQueueTerminals(t, terms)
			rule := strings.Repeat("─", 40)
			box := func(text string) ptyd.Screen {
				return ptyd.Screen{Lines: []string{rule, "❯ " + text, rule}, CursorX: 2 + len(text), CursorY: 1}
			}
			screen := box("")
			stubScreen(t, screen, nil)
			resumeScreen = func(*Server, string) (ptyd.Screen, error) { return screen, nil }
			var writes []string
			old := queueWriteAgentInput
			t.Cleanup(func() { queueWriteAgentInput = old })
			queueWriteAgentInput = func(_ *Server, _ context.Context, _ ptyd.Info, data []byte, _ bool, check func() error) error {
				if err := check(); err != nil {
					return markNotSent(err)
				}
				writes = append(writes, string(data))
				if len(writes) <= len(tc.images) {
					screen = box("[Image #1]")
				} else {
					screen = permissionScreen
				}
				return nil
			}
			res, err := s.Deliver(m.ID, tc.text, DeliverOptions{When: "now", User: true, Submit: true, Images: tc.images})
			if err != nil || !res.Pasted || len(writes) != len(tc.images)+1 {
				t.Fatalf("paste: %+v, writes=%q, err=%v", res, writes, err)
			}
			screen = box(tc.original)
			if _, err := s.queue.deliverReady(m.ID, terms); err != nil {
				t.Fatal(err)
			}
			reloadQueueHub(t, s)
			if tc.key {
				term.InputAt = time.Now()
				terms[m.ID] = term
			}
			screen = box(tc.current)
			mux := http.NewServeMux()
			s.registerQueue(mux)
			want, status := slices.Clone(writes), http.StatusConflict
			if tc.send {
				want, status = append(want, "\r"), http.StatusOK
			}
			w := boundaryRequest(mux, "POST", "/api/agents/"+m.ID+"/queue/"+res.Item.ID+"/send", nil, "")
			if w.Code != status || !slices.Equal(writes, want) {
				t.Fatalf("legacy confirmation: HTTP %d, writes=%q, want HTTP %d, writes=%q", w.Code, writes, status, want)
			}
		})
	}
}
