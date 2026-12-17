package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func TestNativeImagesValidationIdempotencyAndEdit(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, fastTiming())
	root, _ := e.repos()
	ws := e.workspace(root)
	term, m := notificationAgent(t, e, ws, root)
	// Keep Claude working so queue POSTs stay queued for validation/edit/preview checks.
	notificationHook(t, m, "UserPromptSubmit", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })

	// 1. Missing text/data without images is rejected with 400 + notSent.
	w := e.do(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{"submit": true}, bearer)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing text without images = %d %s", w.Code, w.Body)
	}
	assertNotSent(t, w, true)

	w = e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"submit": true}, bearer)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing data without images = %d %s", w.Code, w.Body)
	}
	assertNotSent(t, w, true)

	// 2. Invalid image arrays rejected on both endpoints.
	tooMany := make([]string, uploadMaxFiles+1)
	for i := range tooMany {
		tooMany[i] = "/tmp/img.png"
	}
	badImageCases := []struct {
		name   string
		images []string
	}{
		{"too-many", tooMany},
		{"empty-path", []string{""}},
		{"whitespace-path", []string{"   "}},
		{"too-long", []string{"/" + strings.Repeat("a", 4096)}},
		{"newline", []string{"/tmp/a\nb.png"}},
		{"cr", []string{"/tmp/a\rb.png"}},
		{"esc", []string{"/tmp/a\x1bb.png"}},
		{"nul", []string{"/tmp/a\x00b.png"}},
		{"paste-end", []string{"/tmp/a" + pasteEnd + "b.png"}},
		{"paste-start", []string{"/tmp/a" + pasteStart + "b.png"}},
	}
	for _, tc := range badImageCases {
		w := e.do(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{"text": "hi", "images": tc.images, "submit": true}, bearer)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("queue bad images %s = %d %s", tc.name, w.Code, w.Body)
		}
		assertNotSent(t, w, true)

		w = e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": "", "images": tc.images, "submit": true}, bearer)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("terminal input bad images %s = %d %s", tc.name, w.Code, w.Body)
		}
		assertNotSent(t, w, true)
	}
	// Invalid UTF-8 rejected directly by checkQueueImages.
	if _, err := checkQueueImages([]string{"/tmp/\xff.png"}); err == nil {
		t.Fatal("checkQueueImages accepted invalid UTF-8")
	}

	// 3. Omitted text allowed when images present; X-Loom-Attempt digest covers images.
	const attempt = "native-img-attempt-01"
	postAttempt := func(body map[string]any) *http.Response {
		w := e.do(http.MethodPost, "/api/agents/"+m.ID+"/queue", body, bearer, func(r *http.Request) {
			r.Header.Set(attemptHeader, attempt)
		})
		return w.Result()
	}
	w1 := e.do(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"images": []string{"/tmp/one.png"}, "submit": true, "source": "chat",
	}, bearer, func(r *http.Request) { r.Header.Set(attemptHeader, attempt) })
	if w1.Code != http.StatusOK {
		t.Fatalf("image-only enqueue = %d %s", w1.Code, w1.Body)
	}
	var res1 DeliverResult
	if err := json.Unmarshal(w1.Body.Bytes(), &res1); err != nil || res1.Item == nil || res1.Item.Text != "" || !slices.Equal(res1.Item.Images, []string{"/tmp/one.png"}) {
		t.Fatalf("res1 = %+v err=%v", res1, err)
	}
	// Same attempt + different images -> 409 conflict, notSent.
	wConflict := e.do(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"images": []string{"/tmp/two.png"}, "submit": true, "source": "chat",
	}, bearer, func(r *http.Request) { r.Header.Set(attemptHeader, attempt) })
	if wConflict.Code != http.StatusConflict {
		t.Fatalf("different images same attempt = %d %s", wConflict.Code, wConflict.Body)
	}
	assertNotSent(t, wConflict, true)
	// Same attempt + same images + explicit "" text -> idempotent replay.
	respDup := postAttempt(map[string]any{"text": "", "images": []string{"/tmp/one.png"}, "submit": true, "source": "chat"})
	if respDup.StatusCode != http.StatusOK || respDup.Header.Get("X-Loom-Duplicate") != "1" {
		t.Fatalf("idempotent replay = %d dup=%q", respDup.StatusCode, respDup.Header.Get("X-Loom-Duplicate"))
	}

	// 4. PUT edit allows empty text on item with images, rejects empty text on text-only item.
	wEdit := e.do(http.MethodPut, "/api/agents/"+m.ID+"/queue/"+res1.Item.ID, map[string]any{"text": "updated caption"}, bearer)
	if wEdit.Code != http.StatusOK {
		t.Fatalf("edit image item caption = %d %s", wEdit.Code, wEdit.Body)
	}
	wEditEmpty := e.do(http.MethodPut, "/api/agents/"+m.ID+"/queue/"+res1.Item.ID, map[string]any{"text": "   "}, bearer)
	if wEditEmpty.Code != http.StatusOK {
		t.Fatalf("edit image item back to empty = %d %s", wEditEmpty.Code, wEditEmpty.Body)
	}
	// Bounded preview returns images intact.
	wBounded := e.do(http.MethodGet, "/api/agents/"+m.ID+"/queue?bounded=1", nil, bearer)
	if wBounded.Code != http.StatusOK || !strings.Contains(wBounded.Body.String(), "/tmp/one.png") {
		t.Fatalf("bounded queue view = %d %s", wBounded.Code, wBounded.Body)
	}

	// Text-only item still rejects empty text edit.
	var textRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{"text": "plain", "submit": true}, &textRes)
	wTextEmpty := e.do(http.MethodPut, "/api/agents/"+m.ID+"/queue/"+textRes.Item.ID, map[string]any{"text": ""}, bearer)
	if wTextEmpty.Code != http.StatusBadRequest {
		t.Fatalf("text-only empty edit = %d %s", wTextEmpty.Code, wTextEmpty.Body)
	}
}

func TestNativeImagesManagedClaudeAtomicDeliveryQueueSteerInterruptAndResume(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, fastTiming())
	root, _ := e.repos()
	ws := e.workspace(root)
	_, m := notificationAgent(t, e, ws, root)
	notificationHook(t, m, "UserPromptSubmit", nil)
	notificationHook(t, m, "Stop", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Done })

	rule := strings.Repeat("─", 40)
	inputPath := filepath.Join(e.home, "input-"+m.ID)
	// Simulate Claude's screen rendering [Image #1], [Image #2] as image pastes arrive!
	oldScreen := resumeScreen
	t.Cleanup(func() { resumeScreen = oldScreen })
	var screenMu sync.Mutex
	draftOnScreen := false
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		screenMu.Lock()
		hasDraft := draftOnScreen
		screenMu.Unlock()
		if hasDraft {
			return ptyd.Screen{Lines: []string{rule, "❯ user draft typing", rule}, CursorX: 21, CursorY: 1}, nil
		}
		raw, _ := os.ReadFile(inputPath)
		s := string(raw)
		if idx := strings.LastIndex(s, "\r"); idx >= 0 {
			s = s[idx+1:]
		}
		chips := strings.Count(s, ".png "+pasteEnd)
		line := "❯ "
		for i := 1; i <= chips; i++ {
			line += "[Image #" + string(rune('0'+i)) + "] "
		}
		return ptyd.Screen{Lines: []string{rule, line, rule}, CursorX: utf8.RuneCountInString(line), CursorY: 1}, nil
	}

	// 1. Pre-write draft refusal: auto queues without writing ANY byte to PTY.
	screenMu.Lock()
	draftOnScreen = true
	screenMu.Unlock()
	var draftedRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": "blocked by draft", "images": []string{"/tmp/draft.png"}, "submit": true, "source": "chat",
	}, &draftedRes)
	if draftedRes.Delivered || draftedRes.Item == nil {
		t.Fatalf("draft should queue instead of writing: %+v", draftedRes)
	}
	if b, _ := os.ReadFile(inputPath); len(b) != 0 {
		t.Fatalf("draft leaked bytes to PTY: %q", b)
	}
	// Withdraw the queued draft test item and clear draft.
	e.api(http.MethodDelete, "/api/agents/"+m.ID+"/queue/"+draftedRes.Item.ID, nil, nil)
	screenMu.Lock()
	draftOnScreen = false
	screenMu.Unlock()

	// 2. Multi-image + text + Enter atomic delivery (never self-blocks on our own [Image #1]).
	img1, img2 := "/tmp/shot1.png", "/tmp/shot2.png"
	var res DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": "对比两张图", "images": []string{img1, img2}, "submit": true, "source": "chat",
	}, &res)
	if !res.Delivered {
		t.Fatalf("multi-image idle send not delivered: %+v", res)
	}
	want1 := pasteStart + img1 + " " + pasteEnd + pasteStart + img2 + " " + pasteEnd + pasteStart + "对比两张图" + pasteEnd + "\r"
	waitNotificationInput(t, e, m.ID, want1)

	// 3. Queued while working: zero leak into live terminal, persisted in queue-session.json v5, survives reload!
	notificationHook(t, m, "UserPromptSubmit", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })

	img3 := "/tmp/queued3.png"
	var queuedRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": "", "images": []string{img3}, "submit": true, "source": "chat",
	}, &queuedRes)
	if queuedRes.Delivered || queuedRes.Item == nil {
		t.Fatalf("working image-only send should queue: %+v", queuedRes)
	}
	// Verify zero leak into PTY while working.
	time.Sleep(40 * time.Millisecond)
	if got, _ := os.ReadFile(inputPath); string(got) != want1 {
		t.Fatalf("queued image leaked into working PTY: got %q, want %q", got, want1)
	}
	// Verify routed to queue-session.json v5, NOT queue.json.
	dir, _ := store.Dir(m.ID)
	ordinary, _ := os.ReadFile(filepath.Join(dir, queueFileName))
	if bytes.Contains(ordinary, []byte(img3)) {
		t.Fatalf("image item leaked into unversioned queue.json: %s", ordinary)
	}
	sessionRaw, err := os.ReadFile(filepath.Join(dir, sessionQueueFile))
	if err != nil {
		t.Fatalf("queue-session.json missing: %v", err)
	}
	var sessionDoc sessionQueueDoc
	if err := json.Unmarshal(sessionRaw, &sessionDoc); err != nil || sessionDoc.Version != 5 || len(sessionDoc.Items) != 1 || !slices.Equal(sessionDoc.Items[0].Item.Images, []string{img3}) {
		t.Fatalf("queue-session.json = %s err=%v", sessionRaw, err)
	}
	// Force reload from disk (item has no Target and no attempt!) and confirm it is NOT discarded.
	q, err := e.s.queue.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	if err := q.load(m.ID); err != nil {
		q.mu.Unlock()
		e.s.queue.release(m.ID, q)
		t.Fatalf("reload session queue: %v", err)
	}
	if len(q.doc.Items) != 1 || q.doc.Items[0].Target != nil || !slices.Equal(q.doc.Items[0].Images, []string{img3}) {
		q.mu.Unlock()
		e.s.queue.release(m.ID, q)
		t.Fatalf("reloaded image item corrupted: %+v", q.doc.Items)
	}
	q.mu.Unlock()
	e.s.queue.release(m.ID, q)

	// 4. Steer with images while working delivers immediately mid-turn.
	imgSteer := "/tmp/steer.png"
	var steerRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": "插话看图", "images": []string{imgSteer}, "submit": true, "when": "steer", "source": "chat",
	}, &steerRes)
	if !steerRes.Delivered || !steerRes.Steered {
		t.Fatalf("steer with image failed: %+v", steerRes)
	}
	want2 := want1 + pasteStart + imgSteer + " " + pasteEnd + pasteStart + "插话看图" + pasteEnd + "\r"
	waitNotificationInput(t, e, m.ID, want2)

	// 4b. Interrupt with images stops the running turn and delivers images + text + Enter atomically.
	imgInt := "/tmp/interrupt.png"
	oldInterrupt := interruptInput
	t.Cleanup(func() { interruptInput = oldInterrupt })
	interruptInput = func(s *Server, _ context.Context, info ptyd.Info, data []byte, _ func() error) error {
		notificationHook(t, m, "Stop", nil)
		return nil
	}
	var intRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": "打断看图", "images": []string{imgInt}, "submit": true, "when": "interrupt", "source": "chat",
	}, &intRes)
	if !intRes.Delivered {
		t.Fatalf("interrupt with image failed: %+v", intRes)
	}
	want2b := want2 + pasteStart + imgInt + " " + pasteEnd + pasteStart + "打断看图" + pasteEnd + "\r"
	waitNotificationInput(t, e, m.ID, want2b)

	// 5. Once the interrupted turn finishes (Stop), the queued image-only item delivers automatically.
	notificationHook(t, m, "UserPromptSubmit", nil)
	notificationHook(t, m, "Stop", nil)
	want3 := want2b + pasteStart + img3 + " " + pasteEnd + "\r"
	waitNotificationInput(t, e, m.ID, want3)

	// 6. Error-resume with image delivers directly when prompt is idle.
	notificationHook(t, m, "UserPromptSubmit", nil)
	notificationHook(t, m, "StopFailure", map[string]any{"error": "server_error", "error_details": "503"})
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Error })
	imgErr := "/tmp/err-resume.png"
	var errRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": "重试看图", "images": []string{imgErr}, "submit": true, "source": "chat",
	}, &errRes)
	if !errRes.Delivered {
		t.Fatalf("error-resume with image failed: %+v", errRes)
	}
	want4 := want3 + pasteStart + imgErr + " " + pasteEnd + pasteStart + "重试看图" + pasteEnd + "\r"
	waitNotificationInput(t, e, m.ID, want4)
	// A real retry starts a fresh turn. A Stop without an intervening
	// UserPromptSubmit still belongs to the earlier failed prompt.
	notificationHook(t, m, "UserPromptSubmit", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })

	// 7. Scheduled notBefore with images persists in queue-session.json Later and promotes cleanly.
	imgSched := "/tmp/sched.png"
	due := time.Now().Add(350 * time.Millisecond)
	var schedRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": "定时看图", "images": []string{imgSched}, "submit": true, "notBefore": due, "source": "chat",
	}, &schedRes)
	if schedRes.Delivered || schedRes.Item == nil || !slices.Equal(schedRes.Item.Images, []string{imgSched}) {
		t.Fatalf("scheduled image item = %+v", schedRes)
	}
	sessionRaw, _ = os.ReadFile(filepath.Join(dir, sessionQueueFile))
	var schedDoc sessionQueueDoc
	if err := json.Unmarshal(sessionRaw, &schedDoc); err != nil || len(schedDoc.Later) != 1 || !slices.Equal(schedDoc.Later[0].Item.Images, []string{imgSched}) {
		t.Fatalf("scheduled image missing from queue-session.json Later: %s", sessionRaw)
	}
	notificationHook(t, m, "Stop", nil)
	want5 := want4 + pasteStart + imgSched + " " + pasteEnd + pasteStart + "定时看图" + pasteEnd + "\r"
	waitNotificationInput(t, e, m.ID, want5)
}

func TestNativeImagesManagedCodexBypassNativeDeliver(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true)
	c.record("event_msg", map[string]any{"type": "task_complete"})
	waitCard(t, c.e, c.ws, c.run, func(card agentCard) bool { return card.State == state.Done })
	stubScreen(t, ptyd.Screen{Lines: []string{"› ", "", "? for shortcuts"}, CursorX: 2, CursorY: 0}, nil)

	// Text-only uses native `codex queue`.
	var textRes DeliverResult
	c.e.api(http.MethodPost, "/api/agents/"+c.run+"/queue", map[string]any{"text": "native text only", "submit": true, "source": "chat"}, &textRes)
	waitFile(t, c.queueLog)
	beforeQueueLog, _ := os.ReadFile(c.queueLog)
	if !strings.Contains(string(beforeQueueLog), "native text only") {
		t.Fatalf("expected text-only in codex queueLog: %q", beforeQueueLog)
	}
	c.startPrompt("native text only")
	waitCard(t, c.e, c.ws, c.run, func(card agentCard) bool { return card.State == state.Working })
	c.record("event_msg", map[string]any{"type": "task_complete", "turn_id": "t1"})
	waitCard(t, c.e, c.ws, c.run, func(card agentCard) bool { return card.State == state.Done })

	// Image + text MUST bypass `codex queue` and write directly to PTY!
	img1, img2 := "/tmp/codex1.png", "/tmp/codex2.png"
	var imgRes DeliverResult
	c.e.api(http.MethodPost, "/api/agents/"+c.run+"/queue", map[string]any{
		"text": "check codex image", "images": []string{img1, img2}, "submit": true, "source": "chat",
	}, &imgRes)
	if !imgRes.Delivered {
		t.Fatalf("codex image send = %+v, want delivered via PTY", imgRes)
	}
	wantPTY := pasteStart + img1 + " " + pasteEnd + pasteStart + img2 + " " + pasteEnd + pasteStart + "check codex image" + pasteEnd + "\r"
	waitLog(t, c.ptyLog, wantPTY)
	afterQueueLog, _ := os.ReadFile(c.queueLog)
	if string(afterQueueLog) != string(beforeQueueLog) {
		t.Fatalf("image message leaked into codex nativeDeliver queueLog: %q", afterQueueLog)
	}
}

func TestNativeImagesManagedErrPastedAndPostPasteUnknown(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, fastTiming())
	root, _ := e.repos()
	ws := e.workspace(root)
	term, m := notificationAgent(t, e, ws, root)
	notificationHook(t, m, "UserPromptSubmit", nil)
	notificationHook(t, m, "Stop", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Done })

	rule := strings.Repeat("─", 40)
	inputPath := filepath.Join(e.home, "input-"+m.ID)
	permScreen := ptyd.Screen{Lines: []string{"Allow Bash?", "❯ 1. Yes", "  2. No"}, CursorX: 0, CursorY: 1}
	oldScreen := resumeScreen
	t.Cleanup(func() { resumeScreen = oldScreen })

	var mu sync.Mutex
	mode := "popup-before-enter"
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		mu.Lock()
		cur := mode
		mu.Unlock()
		switch cur {
		case "popup-before-enter":
			raw, _ := os.ReadFile(inputPath)
			if strings.Contains(string(raw), "explain") {
				return permScreen, nil
			}
			if strings.Contains(string(raw), "img1.png") {
				return ptyd.Screen{Lines: []string{rule, "❯ [Image #1] ", rule}, CursorX: 13, CursorY: 1}, nil
			}
			return ptyd.Screen{Lines: []string{rule, "❯ ", rule}, CursorX: 2, CursorY: 1}, nil
		case "edited":
			return ptyd.Screen{Lines: []string{rule, "❯ [Image #1] edited", rule}, CursorX: 19, CursorY: 1}, nil
		case "exact":
			return ptyd.Screen{Lines: []string{rule, "❯ [Image #1] explain", rule}, CursorX: 20, CursorY: 1}, nil
		default:
			return ptyd.Screen{Lines: []string{rule, "❯ ", rule}, CursorX: 2, CursorY: 1}, nil
		}
	}

	// 1. Permission dialog pops after paste, before Enter -> errPasted (Pasted: true), no Enter written.
	var pastedRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": "explain", "images": []string{"/tmp/img1.png"}, "submit": true, "source": "chat",
	}, &pastedRes)
	if !pastedRes.Pasted || pastedRes.Delivered || pastedRes.Item == nil {
		t.Fatalf("expected errPasted result, got %+v", pastedRes)
	}
	wantPastedOnly := pasteStart + "/tmp/img1.png " + pasteEnd + pasteStart + "explain" + pasteEnd
	waitNotificationInput(t, e, m.ID, wantPastedOnly)

	// 2. enterPasted refuses when box was edited (PasteEdited), sends nothing.
	mu.Lock()
	mode = "edited"
	mu.Unlock()
	wEdited := e.do(http.MethodPost, "/api/agents/"+m.ID+"/queue/"+pastedRes.Item.ID+"/send", nil, bearer)
	if wEdited.Code != http.StatusConflict {
		t.Fatalf("enterPasted on edited box = %d %s", wEdited.Code, wEdited.Body)
	}
	if b, _ := os.ReadFile(inputPath); string(b) != wantPastedOnly {
		t.Fatalf("edited box wrote bytes: %q", b)
	}

	// 3. enterPasted succeeds on exact [Image #1] + text match (PastedInBoxWithImages == PasteExact), sending ONLY \r!
	mu.Lock()
	mode = "exact"
	mu.Unlock()
	var enterRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue/"+pastedRes.Item.ID+"/send", nil, &enterRes)
	if !enterRes.Delivered {
		t.Fatalf("enterPasted exact = %+v", enterRes)
	}
	waitNotificationInput(t, e, m.ID, wantPastedOnly+"\r")

	// 4. Mid-sequence error after image 1 marks DeliveryUnknown and never replays image 1.
	mu.Lock()
	mode = "idle"
	mu.Unlock()
	// Finish the turn submitted by the manual Enter. A second Stop on
	// the preceding turn does not acknowledge a new message.
	notificationHook(t, m, "UserPromptSubmit", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })
	notificationHook(t, m, "Stop", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Done })
	// Kill terminal right after image 1 is written by closing it during waitImagePaste.
	var closedOnce sync.Once
	resumeScreen = func(s *Server, id string) (ptyd.Screen, error) {
		raw, _ := os.ReadFile(inputPath)
		if strings.Contains(string(raw), "mid1.png") {
			closedOnce.Do(func() {
				_ = s.PTY.Kill(term.ID)
				for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
					if info, err := s.PTY.Get(term.ID); err != nil || !info.Alive {
						break
					}
					time.Sleep(5 * time.Millisecond)
				}
			})
			return ptyd.Screen{}, os.ErrClosed
		}
		return ptyd.Screen{Lines: []string{rule, "❯ ", rule}, CursorX: 2, CursorY: 1}, nil
	}
	wMid := e.do(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": "after mid", "images": []string{"/tmp/mid1.png", "/tmp/mid2.png"}, "submit": true, "source": "chat",
	}, bearer)
	var midRes DeliverResult
	if wMid.Code == http.StatusOK {
		if err := json.Unmarshal(wMid.Body.Bytes(), &midRes); err != nil || midRes.Delivered || midRes.Item == nil || midRes.Item.DeliveryUnknown == "" {
			t.Fatalf("mid-sequence failure should mark DeliveryUnknown: %d %s", wMid.Code, wMid.Body)
		}
	} else {
		assertNotSent(t, wMid, false)
	}
	gotFinal, _ := os.ReadFile(inputPath)
	if strings.Count(string(gotFinal), "/tmp/mid1.png") != 1 {
		t.Fatalf("mid1.png must be written once and never replayed: %q", gotFinal)
	}
}

func TestNativeImagesMidPastePermissionDialogIsPartialNotErrPasted(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, fastTiming())
	root, _ := e.repos()
	ws := e.workspace(root)
	_, m := notificationAgent(t, e, ws, root)
	notificationHook(t, m, "UserPromptSubmit", nil)
	notificationHook(t, m, "Stop", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Done })

	rule := strings.Repeat("─", 40)
	inputPath := filepath.Join(e.home, "input-"+m.ID)
	permScreen := ptyd.Screen{Lines: []string{"Allow Bash?", "❯ 1. Yes", "  2. No"}, CursorX: 0, CursorY: 1}
	oldScreen := resumeScreen
	t.Cleanup(func() { resumeScreen = oldScreen })
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		raw, _ := os.ReadFile(inputPath)
		if strings.Contains(string(raw), "part1.png") {
			return permScreen, nil
		}
		return ptyd.Screen{Lines: []string{rule, "❯ ", rule}, CursorX: 2, CursorY: 1}, nil
	}

	// Permission dialog pops AFTER image 1, BEFORE image 2 and text:
	// MUST return 409 dialog_enter (omitting notSent), NOT Pasted: true (errPasted),
	// and must not write image 2, text, or Enter.
	w := e.do(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": "never pasted", "images": []string{"/tmp/part1.png", "/tmp/part2.png"}, "submit": true, "source": "chat",
	}, bearer)
	if w.Code != http.StatusConflict {
		t.Fatalf("mid-paste permission = %d %s, want 409", w.Code, w.Body)
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp["code"] != "dialog_enter" {
		t.Fatalf("mid-paste permission body = %s", w.Body)
	}
	assertNotSent(t, w, false)
	waitNotificationInput(t, e, m.ID, pasteStart+"/tmp/part1.png "+pasteEnd)
	if raw, _ := os.ReadFile(inputPath); strings.Contains(string(raw), "part2.png") || strings.Contains(string(raw), "never pasted") || strings.Contains(string(raw), "\r") {
		t.Fatalf("mid-paste permission leaked subsequent parts: %q", raw)
	}
	var view queueView
	e.api(http.MethodGet, "/api/agents/"+m.ID+"/queue", nil, &view)
	if len(view.Items) != 0 {
		t.Fatalf("mid-paste permission must not leave fake pasted head: %+v", view.Items)
	}
}

func TestNativeImagesPreviewDeduplicatesTruncatedImagesFieldAndImageOnlySteerSeen(t *testing.T) {
	// 1. Multiple truncated image paths record "images" once in TruncatedFields.
	longA := "/" + strings.Repeat("a", 500) + ".png"
	longB := "/" + strings.Repeat("b", 500) + ".png"
	preview := newQueuePreviewStrings(t.Context())
	preview.cap = 128
	item := previewQueueItem(queueItem{ID: "i1", Images: []string{longA, longB}}, preview)
	count := 0
	for _, f := range item.TruncatedFields {
		if f == "images" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("TruncatedFields = %v, want exactly one \"images\" entry", item.TruncatedFields)
	}

	// 2. Image-only steer (empty text) transitions to Seen=true on image prompt (not tool_result).
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, fastTiming())
	root, _ := e.repos()
	ws := e.workspace(root)
	_, m := notificationAgent(t, e, ws, root)
	notificationHook(t, m, "UserPromptSubmit", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })

	rule := strings.Repeat("─", 40)
	stubScreen(t, ptyd.Screen{Lines: []string{rule, "❯ ", rule}, CursorX: 2, CursorY: 1}, nil)
	var steerRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": "", "images": []string{"/tmp/img-only-steer.png"}, "submit": true, "when": "steer", "source": "chat",
	}, &steerRes)
	if !steerRes.Delivered || !steerRes.Steered || steerRes.Item == nil {
		t.Fatalf("image-only steer = %+v", steerRes)
	}
	transcript := providers.RunTranscript(m)
	if err := os.MkdirAll(filepath.Dir(transcript), 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(transcript, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}` + "\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	terms, _ := e.s.agentTerminals()
	e.s.queue.seeSteers(m.ID, terms)
	var v1 queueView
	e.api(http.MethodGet, "/api/agents/"+m.ID+"/queue", nil, &v1)
	if len(v1.Steers) != 1 || v1.Steers[0].Seen {
		t.Fatalf("tool_result falsely marked image-only steer seen: %+v", v1.Steers)
	}
	f, err = os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"type":"user","message":{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}}` + "\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	e.s.queue.seeSteers(m.ID, terms)
	var v2 queueView
	e.api(http.MethodGet, "/api/agents/"+m.ID+"/queue", nil, &v2)
	if len(v2.Steers) != 1 || !v2.Steers[0].Seen {
		t.Fatalf("image-only steer did not transition to Seen=true: %+v", v2.Steers)
	}
}

func TestNativeImagesUnmanagedTerminalAtomicAndGuards(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, fastTiming())
	root, _ := e.repos()
	ws := e.workspace(root)
	sid := "82222222-2222-4333-8444-555555555555"
	rawLog := filepath.Join(t.TempDir(), "unmanaged-pty.log")
	cli := filepath.Join(e.home, "bin", "claude")
	writeExec(t, cli, "#!/bin/sh\nstty raw -echo 2>/dev/null\ncat > "+rawLog+"\n")
	write(t, providers.ClaudeTranscriptPath(filepath.Join(e.home, ".claude"), root, sid),
		`{"type":"user","sessionId":"`+sid+`","cwd":"`+root+`","message":{"content":"hello"}}`+"\n")
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": cli + " --session-id " + sid + "\n"}, nil)
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Session != nil })
	waitFile(t, rawLog)
	var chatPage struct {
		Identity terminalAgentIdentity `json:"identity"`
	}
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat", nil, &chatPage)
	if !chatPage.Identity.Valid() {
		t.Fatalf("unmanaged chat identity invalid: %+v", chatPage.Identity)
	}
	target := chatPage.Identity

	rule := strings.Repeat("─", 40)
	oldScreen := resumeScreen
	t.Cleanup(func() { resumeScreen = oldScreen })

	// 1. Pre-write draft refusal returns 409 + notSent: true and writes 0 bytes.
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		return ptyd.Screen{Lines: []string{rule, "❯ pre-existing user draft", rule}, CursorX: 25, CursorY: 1}, nil
	}
	wDraft := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data":   pasteStart + "check" + pasteEnd,
		"images": []string{"/tmp/u0.png"},
		"submit": true,
		"guard":  true,
		"target": target,
	}, bearer)
	if wDraft.Code != http.StatusConflict {
		t.Fatalf("unmanaged draft refusal = %d %s", wDraft.Code, wDraft.Body)
	}
	assertNotSent(t, wDraft, true)
	if b, _ := os.ReadFile(rawLog); len(b) != 0 {
		t.Fatalf("unmanaged draft wrote bytes: %q", b)
	}

	// 2. Atomic multi-image + text + Enter (composer displays [Image #1], [Image #2] after each paste; must NOT self-block on waitChatDraft!).
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		raw, _ := os.ReadFile(rawLog)
		s := string(raw)
		if idx := strings.LastIndex(s, "\r"); idx >= 0 {
			s = s[idx+1:]
		}
		chips := strings.Count(s, ".png "+pasteEnd)
		line := "❯ "
		for i := 1; i <= chips; i++ {
			line += "[Image #" + string(rune('0'+i)) + "] "
		}
		return ptyd.Screen{Lines: []string{rule, line, rule}, CursorX: utf8.RuneCountInString(line), CursorY: 1}, nil
	}
	u1, u2 := "/tmp/u1.png", "/tmp/u2.png"
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data":   pasteStart + "unmanaged caption" + pasteEnd,
		"images": []string{u1, u2},
		"submit": true,
		"guard":  true,
		"target": target,
	}, nil)
	want1 := pasteStart + u1 + " " + pasteEnd + pasteStart + u2 + " " + pasteEnd + pasteStart + "unmanaged caption" + pasteEnd + "\r"
	waitLog(t, rawLog, want1)

	// 3. Image-only unmanaged send with data: "" (never emits empty bracketed paste).
	u3 := "/tmp/u3.png"
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data":   "",
		"images": []string{u3},
		"submit": true,
		"guard":  true,
		"target": target,
	}, nil)
	want2 := want1 + pasteStart + u3 + " " + pasteEnd + "\r"
	waitLog(t, rawLog, want2)

	// 4. Mid-sequence dialog after image 1 -> 409 dialog_enter, omits notSent, stops before image 2 / text / Enter.
	u4, u5 := "/tmp/u4.png", "/tmp/u5.png"
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		raw, _ := os.ReadFile(rawLog)
		if strings.Contains(string(raw), u4) {
			return ptyd.Screen{Lines: []string{"Do you want to run?", "❯ 1. Yes", "  2. No"}, CursorX: 0, CursorY: 1}, nil
		}
		return ptyd.Screen{Lines: []string{rule, "❯ ", rule}, CursorX: 2, CursorY: 1}, nil
	}
	wDlg := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data":   pasteStart + "never pasted" + pasteEnd,
		"images": []string{u4, u5},
		"submit": true,
		"guard":  true,
		"target": target,
	}, bearer)
	if wDlg.Code != http.StatusConflict {
		t.Fatalf("mid-sequence dialog = %d %s", wDlg.Code, wDlg.Body)
	}
	var dlgResp map[string]any
	if err := json.Unmarshal(wDlg.Body.Bytes(), &dlgResp); err != nil || dlgResp["code"] != "dialog_enter" {
		t.Fatalf("mid-sequence dialog body = %s", wDlg.Body)
	}
	assertNotSent(t, wDlg, false)
	waitLog(t, rawLog, want2+pasteStart+u4+" "+pasteEnd)
	if got, _ := os.ReadFile(rawLog); strings.Contains(string(got), u5) || strings.Contains(string(got), "never pasted") {
		t.Fatalf("mid-sequence dialog did not stop subsequent writes: %q", got)
	}
}

func TestNativeImagesUploadPinsSessionQueueAndFailSafe(t *testing.T) {
	if isolate(t) {
		return
	}
	e, root := uploadEnv(t)
	const run = "pin-session-run"
	testRun(t, run)

	itemImg := decodeUploads(t, e.upload("/api/upload", []upFile{{"item.png", "image/png", testPNG}}, bearer))[0].Path
	laterImg := decodeUploads(t, e.upload("/api/upload", []upFile{{"later.png", "image/png", testPNG}}, bearer))[0].Path
	hiddenImg := decodeUploads(t, e.upload("/api/upload", []upFile{{"hidden.png", "image/png", testPNG}}, bearer))[0].Path
	unpinnedImg := decodeUploads(t, e.upload("/api/upload", []upFile{{"free.png", "image/png", testPNG}}, bearer))[0].Path

	// Write queue-session.json with Items, Later, and Hidden entries referencing uploads via Images.
	path, err := sessionQueuePath(run)
	if err != nil {
		t.Fatal(err)
	}
	doc := sessionQueueDoc{
		Version: sessionQueueState.Current,
		Items:   []sessionQueueItem{{Position: 0, Item: queueItem{ID: "i1", Images: []string{itemImg}}}},
		Later:   []sessionQueueItem{{Position: 0, Item: queueItem{ID: "l1", Images: []string{laterImg}}}},
		Hidden:  []sessionQueueItem{{Position: 0, Item: queueItem{ID: "h1", Images: []string{hiddenImg}}}},
	}
	if err := sessionQueueState.Write(path, doc); err != nil {
		t.Fatal(err)
	}

	pinned, err := queuedUploadDirs(root)
	if err != nil {
		t.Fatalf("queuedUploadDirs: %v", err)
	}
	if !pinned[filepath.Dir(itemImg)] {
		t.Fatalf("session Items image not pinned: %v", pinned)
	}
	if !pinned[filepath.Dir(laterImg)] {
		t.Fatalf("session Later image not pinned: %v", pinned)
	}
	if pinned[filepath.Dir(hiddenImg)] {
		t.Fatalf("session Hidden image must NOT be pinned: %v", pinned)
	}
	if pinned[filepath.Dir(unpinnedImg)] {
		t.Fatalf("unreferenced upload unexpectedly pinned: %v", pinned)
	}

	// Sweeping past uploadKeep preserves itemImg & laterImg, removes hiddenImg & unpinnedImg.
	if err := cleanUploads(root, time.Now().Add(uploadKeep+time.Hour)); err != nil {
		t.Fatalf("cleanUploads: %v", err)
	}
	for _, kept := range []string{itemImg, laterImg} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("pinned upload removed: %s (%v)", kept, err)
		}
	}
	for _, swept := range []string{hiddenImg, unpinnedImg} {
		if _, err := os.Stat(swept); !os.IsNotExist(err) {
			t.Fatalf("unpinned upload survived sweep: %s (%v)", swept, err)
		}
	}

	// BG129-02 fail-safe: corrupt queue-session.json fails queuedUploadDirs and sweeps nothing.
	if err := os.WriteFile(path, []byte("{corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := queuedUploadDirs(root); err == nil {
		t.Fatal("corrupt queue-session.json did not fail queuedUploadDirs")
	}
	// Future-version queue-session.json also fails safe.
	if err := os.WriteFile(path, []byte(`{"version":99,"items":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := queuedUploadDirs(root); err == nil {
		t.Fatal("future-version queue-session.json did not fail queuedUploadDirs")
	}
}
