package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"loom/internal/agent/providers"
	"loom/internal/ptyd"
)

func TestUnmanagedChatFollowUpWhileClaudeShowsQueuedPlaceholder(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, fastTiming())
	root, _ := e.repos()
	ws := e.workspace(root)
	sid := "82333333-2222-4333-8444-555555555501"
	rawLog := filepath.Join(t.TempDir(), "unmanaged-queued-pty.log")
	cli := filepath.Join(e.home, "bin", "claude")
	writeExec(t, cli, "#!/bin/sh\nstty raw -echo 2>/dev/null\ncat > "+rawLog+"\n")
	write(t, providers.ClaudeTranscriptPath(filepath.Join(e.home, ".claude"), root, sid),
		`{"type":"user","sessionId":"`+sid+`","cwd":"`+root+`","message":{"content":"first task"}}`+"\n")

	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": cli + " --session-id " + sid + "\n"}, nil)
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Session != nil && u.Engine == "claude" })
	waitFile(t, rawLog)

	var chatPage struct {
		Identity terminalAgentIdentity `json:"identity"`
	}
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat", nil, &chatPage)
	if !chatPage.Identity.Valid() {
		t.Fatalf("unmanaged chat identity invalid: %+v", chatPage.Identity)
	}
	target := chatPage.Identity

	rule := strings.Repeat("─", 56)

	// Simulate a working Claude Code screen whose input box displays the built-in
	// queued-message placeholder with DimRows: nil (older ptyd / non-faint attrs),
	// echoes pasted images + text as a draft, and immediately repaints the queued
	// placeholder once Enter (\r) is received.
	t.Cleanup(swapResumeScreen(func(*Server, string) (ptyd.Screen, error) {
		raw, _ := os.ReadFile(rawLog)
		cur := string(raw)
		if idx := strings.LastIndex(cur, "\r"); idx >= 0 {
			cur = cur[idx+1:]
		}
		if cur == "" {
			return ptyd.Screen{
				Lines: []string{
					"✻ Thinking… (esc to interrupt)",
					rule,
					"❯ Press up to edit queued messages",
					rule,
					"  ⏵⏵ auto mode on",
				},
				CursorX:      0,
				CursorY:      0,
				CursorHidden: true,
				DimRows:      nil,
			}, nil
		}
		chips := strings.Count(cur, ".png "+pasteEnd)
		var line strings.Builder
		line.WriteString("❯ ")
		for i := 1; i <= chips; i++ {
			line.WriteString("[Image #")
			line.WriteByte(byte('0' + i))
			line.WriteString("] ")
		}
		// Render any trailing non-image paste text.
		rest := cur
		for {
			start := strings.Index(rest, pasteStart)
			if start < 0 {
				break
			}
			end := strings.Index(rest[start+len(pasteStart):], pasteEnd)
			if end < 0 {
				break
			}
			chunk := rest[start+len(pasteStart) : start+len(pasteStart)+end]
			rest = rest[start+len(pasteStart)+end+len(pasteEnd):]
			if !strings.HasSuffix(chunk, ".png ") {
				line.WriteString(chunk)
			}
		}
		prompt := line.String()
		return ptyd.Screen{
			Lines: []string{
				"✻ Thinking… (esc to interrupt)",
				rule,
				prompt,
				rule,
				"  ⏵⏵ auto mode on",
			},
			CursorX:      utf8.RuneCountInString(prompt),
			CursorY:      2,
			CursorHidden: false,
			DimRows:      nil,
		}, nil
	}))

	// 1. Follow-up text message with target + source:"chat" succeeds and sends exactly one Enter.
	w1 := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data":   pasteStart + "follow up message" + pasteEnd,
		"submit": true,
		"guard":  true,
		"source": "chat",
		"target": target,
	}, bearer)
	if w1.Code != http.StatusOK {
		t.Fatalf("follow-up text send = %d %s, want 200 ok", w1.Code, w1.Body)
	}
	var okResp map[string]bool
	if err := json.Unmarshal(w1.Body.Bytes(), &okResp); err != nil || !okResp["ok"] {
		t.Fatalf("follow-up text body = %s, want {ok:true}", w1.Body)
	}
	want1 := pasteStart + "follow up message" + pasteEnd + "\r"
	waitLog(t, rawLog, want1)
	// Wait past submitClearCheckpoints (~160ms) to confirm no spurious second \r is emitted.
	stayLog(t, rawLog, want1, 220*time.Millisecond)

	// 2. Follow-up with image attachment + text while still showing queued placeholder succeeds
	// with exactly one Enter (no draft refusal and no double Enter).
	img := "/tmp/followup-shot.png"
	w2 := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data":   pasteStart + "继续处理第二项" + pasteEnd,
		"images": []string{img},
		"submit": true,
		"guard":  true,
		"source": "chat",
		"target": target,
	}, bearer)
	if w2.Code != http.StatusOK {
		t.Fatalf("follow-up image+text send = %d %s, want 200 ok", w2.Code, w2.Body)
	}
	want2 := want1 + pasteStart + img + " " + pasteEnd + pasteStart + "继续处理第二项" + pasteEnd + "\r"
	waitLog(t, rawLog, want2)
	stayLog(t, rawLog, want2, 220*time.Millisecond)
}

func TestWriteTerminalPartsCapturesPreTextScreenAfterImageWaitTimeout(t *testing.T) {
	if isolate(t) {
		return
	}
	timing := fastTiming()
	timing.PollEvery = time.Hour
	timing.ImagePasteGap = time.Millisecond
	timing.ImagePasteSettle = 15 * time.Millisecond
	e := newEnvWith(t, timing)
	root, _ := e.repos()
	ws := e.workspace(root)
	sid := "82333333-2222-4333-8444-555555555502"
	rawLog := filepath.Join(t.TempDir(), "unmanaged-img-timeout.log")
	cli := filepath.Join(e.home, "bin", "claude")
	writeExec(t, cli, "#!/bin/sh\nstty raw -echo 2>/dev/null\ncat > "+rawLog+"\n")
	write(t, providers.ClaudeTranscriptPath(filepath.Join(e.home, ".claude"), root, sid),
		`{"type":"user","sessionId":"`+sid+`","cwd":"`+root+`","message":{"content":"seed"}}`+"\n")

	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root}, &term)
	e.api(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{"data": cli + " --session-id " + sid + "\n"}, nil)
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.Session != nil && u.Engine == "claude" })
	waitFile(t, rawLog)

	var chatPage struct {
		Identity terminalAgentIdentity `json:"identity"`
	}
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat", nil, &chatPage)

	initInfo, err := e.s.PTY.Get(term.ID)
	if err != nil {
		t.Fatalf("get terminal before input: %v", err)
	}

	rule := strings.Repeat("─", 56)
	img := "/tmp/slow-chip.png"
	var (
		mu             sync.Mutex
		lastInputAt    = initInfo.InputAt
		writes         int
		textPolls      int
		enterAt        time.Time
		textRenderedAt time.Time
	)
	// Track each PTY write synchronously via ptyd's InputAt stamp rather than
	// polling `cat > rawLog`, which can lag past ImagePasteSettle under heavy
	// CPU load.
	t.Cleanup(swapResumeScreen(func(s *Server, id string) (ptyd.Screen, error) {
		info, err := s.PTY.Get(id)
		if err != nil {
			return ptyd.Screen{}, err
		}
		mu.Lock()
		defer mu.Unlock()
		if id == term.ID && info.InputAt.After(lastInputAt) {
			lastInputAt = info.InputAt
			writes++
		}
		switch writes {
		case 0:
			return ptyd.Screen{
				Lines:   []string{rule, "❯ Press up to edit queued messages", rule},
				CursorX: 0, CursorY: 0, CursorHidden: true,
			}, nil
		case 1:
			// Image paste reached the PTY; intentionally render the raw image path
			// instead of an [Image #1] chip so waitImagePaste times out and returns
			// an empty ptyd.Screen{}, forcing writeTerminalParts to snapshot
			// preTextLines before writing the text part.
			return ptyd.Screen{
				Lines:   []string{rule, "❯ " + img, rule},
				CursorX: utf8.RuneCountInString("❯ " + img), CursorY: 1,
			}, nil
		case 2:
			// Text part reached the PTY; keep rendering only the raw image path for
			// the first 2 screenContext polls (matching preTextLines), then render
			// the text on the 3rd poll (~30ms << pasteRenderWait=200ms).
			textPolls++
			if textPolls <= 2 {
				return ptyd.Screen{
					Lines:   []string{rule, "❯ " + img, rule},
					CursorX: utf8.RuneCountInString("❯ " + img), CursorY: 1,
				}, nil
			}
			if textRenderedAt.IsZero() {
				textRenderedAt = time.Now()
			}
			line := "❯ " + img + " follow up message"
			return ptyd.Screen{
				Lines:   []string{rule, line, rule},
				CursorX: utf8.RuneCountInString(line), CursorY: 1,
			}, nil
		default:
			if enterAt.IsZero() {
				enterAt = time.Now()
			}
			return ptyd.Screen{
				Lines:   []string{rule, "❯ Press up to edit queued messages", rule},
				CursorX: 0, CursorY: 0, CursorHidden: true,
			}, nil
		}
	}))

	w := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data":   pasteStart + "follow up message" + pasteEnd,
		"images": []string{img},
		"submit": true,
		"guard":  true,
		"source": "chat",
		"target": chatPage.Identity,
	}, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("image timeout + text send = %d %s, want 200", w.Code, w.Body)
	}
	want := pasteStart + img + " " + pasteEnd + pasteStart + "follow up message" + pasteEnd + "\r"
	waitLog(t, rawLog, want)

	mu.Lock()
	defer mu.Unlock()
	if textRenderedAt.IsZero() {
		t.Fatal("waitPasteRendered fired Enter before delayed text rendered (preTextLines not captured after image wait timeout)")
	}
	if !enterAt.IsZero() && enterAt.Before(textRenderedAt) {
		t.Fatalf("Enter observed at %v before text rendered at %v", enterAt, textRenderedAt)
	}
}

func TestChatRefusalWordingForSourceWithoutTargetAndQuickCommands(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, fastTiming())
	root, _ := e.repos()
	ws := e.workspace(root)
	term, m := notificationAgent(t, e, ws, root)
	target := managedOrigin(m)

	rule := strings.Repeat("─", 40)
	// Genuine user draft with Ink's parked/hidden cursor (so both target==nil and target!=nil refuse).
	draftParked := ptyd.Screen{
		Lines:        []string{rule, "❯ unfinished text", rule, "  status"},
		CursorX:      0,
		CursorY:      0,
		CursorHidden: true,
	}
	showScreen(t, draftParked)

	// 1. source:"chat" with target == nil rewrites "常用命令没有发送" -> "消息没有发送".
	wChatNoTarget := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data": pasteStart + "follow up message" + pasteEnd, "submit": true, "guard": true, "source": "chat",
	}, bearer)
	if wChatNoTarget.Code != http.StatusConflict {
		t.Fatalf("chat (target==nil) draft refusal = %d %s, want 409", wChatNoTarget.Code, wChatNoTarget.Body)
	}
	if !strings.Contains(wChatNoTarget.Body.String(), "消息没有发送") || strings.Contains(wChatNoTarget.Body.String(), "常用命令") {
		t.Fatalf("chat (target==nil) refusal wording = %s, want 消息没有发送 without 常用命令", wChatNoTarget.Body)
	}

	// 2. source:"" with target == nil preserves "常用命令没有发送".
	wQuickEmpty := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data": pasteStart + "make test" + pasteEnd, "submit": true, "guard": true,
	}, bearer)
	if wQuickEmpty.Code != http.StatusConflict {
		t.Fatalf("quick command (source==\"\") refusal = %d %s, want 409", wQuickEmpty.Code, wQuickEmpty.Body)
	}
	if !strings.Contains(wQuickEmpty.Body.String(), "常用命令没有发送") {
		t.Fatalf("quick command (source==\"\") wording = %s, want 常用命令没有发送", wQuickEmpty.Body)
	}

	// 3. source:"quick-command" with target == nil also preserves "常用命令没有发送".
	wQuickExplicit := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data": pasteStart + "make test" + pasteEnd, "submit": true, "guard": true, "source": "quick-command",
	}, bearer)
	if wQuickExplicit.Code != http.StatusConflict {
		t.Fatalf("quick command (source==quick-command) refusal = %d %s, want 409", wQuickExplicit.Code, wQuickExplicit.Body)
	}
	if !strings.Contains(wQuickExplicit.Body.String(), "常用命令没有发送") {
		t.Fatalf("quick command (source==quick-command) wording = %s, want 常用命令没有发送", wQuickExplicit.Body)
	}

	// 4. Visible cursor on genuine draft with target != nil returns draft refusal with "消息没有发送".
	showScreen(t, ptyd.Screen{Lines: []string{rule, "❯ unfinished text", rule}, CursorX: 17, CursorY: 1})
	wChatWithTarget := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data": pasteStart + "follow up message" + pasteEnd, "submit": true, "guard": true, "source": "chat", "target": target,
	}, bearer)
	if wChatWithTarget.Code != http.StatusConflict {
		t.Fatalf("chat (target!=nil) draft refusal = %d %s, want 409", wChatWithTarget.Code, wChatWithTarget.Body)
	}
	if !strings.Contains(wChatWithTarget.Body.String(), "终端输入框里有你还没发出的内容") ||
		!strings.Contains(wChatWithTarget.Body.String(), "消息没有发送") ||
		strings.Contains(wChatWithTarget.Body.String(), "常用命令") {
		t.Fatalf("chat (target!=nil) draft refusal = %s", wChatWithTarget.Body)
	}

	// 5. Permission dialog with target == nil + source:"chat" rewrites to "消息没有发送",
	// while source:"" preserves "常用命令没有发送".
	showScreen(t, permissionScreen)
	wDlgChat := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data": pasteStart + "follow up message" + pasteEnd, "submit": true, "guard": true, "source": "chat",
	}, bearer)
	if wDlgChat.Code != http.StatusConflict ||
		!strings.Contains(wDlgChat.Body.String(), "消息没有发送") ||
		strings.Contains(wDlgChat.Body.String(), "常用命令") {
		t.Fatalf("chat (target==nil) dialog wording = %d %s", wDlgChat.Code, wDlgChat.Body)
	}
	wDlgQuick := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/input", map[string]any{
		"data": pasteStart + "make test" + pasteEnd, "submit": true, "guard": true,
	}, bearer)
	if wDlgQuick.Code != http.StatusConflict || !strings.Contains(wDlgQuick.Body.String(), "常用命令没有发送") {
		t.Fatalf("quick command dialog wording = %d %s", wDlgQuick.Code, wDlgQuick.Body)
	}

	// 6. Direct rewriteChatRefusal punctuation preservation (both "；" and "，" and multiple occurrences).
	in := postPasteErr{err: refusal{
		msg:   "原因一，常用命令没有发送，并且常用命令没有发送；请检查",
		stage: errAgentWaiting,
	}}
	got := rewriteChatRefusal(in)
	wantMsg := "原因一，消息没有发送，并且消息没有发送；请检查"
	if got.Error() != wantMsg {
		t.Fatalf("rewriteChatRefusal = %q, want %q", got.Error(), wantMsg)
	}
}
