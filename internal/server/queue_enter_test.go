package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"loom/internal/ptyd"
)

func TestQueueNoHookEnterKeyboard(t *testing.T) {
	s, _, term := managedInputFixture(t)
	target := target{info: term, engine: "other", prompt: "gemini", name: "Gemini CLI"}
	screen := newGeminiScreens(t, "1-empty").read()
	screen.Keyboard.PID = 42
	stubScreen(t, screen, nil)
	send := queueWriteAgentInput
	t.Cleanup(func() { queueWriteAgentInput = send })
	var pasted bool
	queueWriteAgentInput = func(_ *Server, _ context.Context, _ ptyd.Info, data []byte, _ bool, check func() error) error {
		if err := check(); err != nil {
			t.Fatalf("prompt refused: %v", err)
		}
		if string(data) == "\r" {
			return markNotSent(errKeyboardChanged) // key after the draft check
		}
		pasted = true
		screen.Lines[screen.CursorY] = " > text"
		return nil
	}
	var noEnter errNoEnter
	err := s.queue.write(&runQueue{}, target, queueItem{Text: "text", Submit: true})
	if !pasted || !errors.As(err, &noEnter) || noEnter.msg != errKeyboardChanged.msg {
		t.Fatalf("no-hook Enter refusal: pasted=%v err=%v", pasted, err)
	}
}

func TestQueueEnterKeyboard(t *testing.T) {
	for _, tc := range []struct {
		name, when, text, before, after string
		images                          []string
		hold, legacy                    bool
	}{
		{"unseen", "queue", "original", "", "original", nil, true, false},
		{"edited", "now", "original", "", "original extra", nil, true, false},
		{"same-fold", "now", "a\nb\nc", "", "[Pasted text #1 +2 lines]", nil, true, false},
		{"covered-fold", "now", "a\nb\nc", "", "[Pasted text #1 +2 lines]", nil, true, false},
		{"same-image", "queue", "", "", "[Image #1]", []string{"one.png"}, true, false},
		{"between-images", "now", "explain", "", "[Image #1] [Image #2] explain", []string{"one.png", "two.png"}, true, false},
		{"question", "now", "answer", "", "answer", nil, true, false},
		{"insert", "now", "original", "original a b", "original a original b", nil, false, false},
		{"two-folds", "now", "a\nb\nc", "[Pasted text #1 +2 lines]", "[Pasted text #1 +2 lines] [Pasted text #2 +2 lines]", nil, false, false},
		{"redraw", "queue", strings.Repeat("long\n", 200), "", "Try /help", nil, false, false},
		{"images", "now", "explain", "", "[Image #1] [Image #2]", []string{"one.png", "two.png"}, false, false},
		{"old-daemon", "queue", "original", "", "", nil, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, m, term := managedInputFixture(t)
			notificationHook(t, m, "UserPromptSubmit", nil)
			notificationHook(t, m, "Stop", nil)
			stubQueueTerminals(t, map[string]ptyd.Info{m.ID: term})
			keys := ptyd.KeyboardState{}
			if !tc.legacy {
				keys.PID = 42
			}
			box, rule := tc.before, strings.Repeat("─", 40)
			stubScreen(t, idleScreen, nil)
			resumeScreen = func(*Server, string) (ptyd.Screen, error) {
				return ptyd.Screen{Lines: []string{rule, "❯ " + box, rule}, CursorX: 2 + len(box), CursorY: 1, Keyboard: keys}, nil
			}
			var writes, want []string
			for _, img := range tc.images {
				want = append(want, string(bracketedPaste(img+" ")))
			}
			if tc.text != "" {
				want = append(want, string(bracketedPaste(tc.text)))
			}
			if !tc.hold {
				want = append(want, "\r")
			}
			send := queueWriteAgentInput
			covered := tc.name == "covered-fold"
			t.Cleanup(func() { queueWriteAgentInput = send })
			queueWriteAgentInput = func(_ *Server, _ context.Context, _ ptyd.Info, data []byte, _ bool, check func() error) error {
				if covered && string(data) == "\r" {
					covered = false
					return markNotSent(errDialog)
				}
				if err := check(); err != nil {
					return markNotSent(err)
				}
				writes = append(writes, string(data))
				box = tc.after
				if tc.name == "question" {
					askQuestion(t, m, "waiting-for-reply")
				} else if tc.hold && !covered && len(writes) == 1 {
					keys.Seq++
				}
				return nil
			}
			opt := DeliverOptions{When: tc.when, User: true, Submit: true, Images: tc.images}
			res, err := s.Deliver(m.ID, tc.text, opt)
			if err != nil || !slices.Equal(writes, want) || res.Pasted != tc.hold || res.Delivered == tc.hold {
				t.Fatalf("writes=%q delivered=%v pasted=%v, want %q, err=%v", writes, res.Delivered, res.Pasted, want, err)
			}
			if !tc.hold {
				return
			}
			saved := loadSavedQueue(t, m.ID)
			head := saved.pastedHead()
			if res.Note == "" || head == nil || head.Text != tc.text || head.DeliveryUnknown != "" || head.Pasted.Placeholder != "" ||
				len(saved.doc.Sent) != 0 || len(saved.doc.inputs) != 0 || !saved.doc.SubmittedAt.IsZero() {
				t.Fatalf("missing unsubmitted paste: note=%q head=%+v", res.Note, head)
			}
			reloadQueueHub(t, s)
			mux := http.NewServeMux()
			s.registerQueue(mux)
			path := "/api/agents/" + m.ID + "/queue/" + head.ID + "/send"
			if tc.text == "original" || tc.name == "covered-fold" {
				if tc.text == "original" {
					box = tc.text
				}
				want = append(want, "\r")
				if w := boundaryRequest(mux, "POST", path, nil, ""); w.Code != 200 || !slices.Equal(writes, want) {
					t.Fatalf("confirm original: HTTP %d writes=%q", w.Code, writes)
				}
			} else if w := boundaryRequest(mux, "POST", path, nil, ""); w.Code != 409 || !slices.Equal(writes, want) {
				t.Fatalf("confirmed replacement: HTTP %d writes=%q", w.Code, writes)
			}
		})
	}
}
