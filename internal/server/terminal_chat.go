package server

import (
	"errors"
	"net/http"
	"os"
	"strconv"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/apierr"
	"loom/internal/ptyd"
	"loom/internal/sessions"
	"loom/internal/usagestats"
)

// terminalChat reads only the root native transcript bound to this terminal.
// Neither paths supplied by the page nor the newest file in a cwd can bind it.
func (s *Server) terminalChat(w http.ResponseWriter, r *http.Request) {
	s.readTerminalChat(w, r, false)
}

func (s *Server) terminalChatNavigation(w http.ResponseWriter, r *http.Request) {
	s.readTerminalChat(w, r, true)
}

func (s *Server) readTerminalChat(w http.ResponseWriter, r *http.Request, navigation bool) {
	query := r.URL.Query()
	if values, present := query["identity"]; present {
		if len(values) != 1 || values[0] != "1" || navigation || query.Has("bounded") || query.Has("before") || query.Has("after") || query.Has("around") {
			fail(w, invalid("仅聊天接口支持 identity=1"))
			return
		}
		origin, err := s.chatOrigin(r.PathValue("id"))
		if err != nil {
			fail(w, err)
			return
		}
		if expected := query.Get("session"); expected != "" && expected != origin.Session {
			apierr.WriteBody(w, http.StatusConflict, apierr.Body{Error: errWakeOrigin.Error(), Code: "session_changed"})
			return
		}
		if !origin.Valid() {
			writeJSON(w, http.StatusOK, map[string]any{"waiting": "正在等待当前 CLI 的原生会话记录"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"identity": origin})
		return
	}
	if values, present := query["bounded"]; present {
		if len(values) != 1 || values[0] != "1" || navigation {
			fail(w, invalid("仅聊天分页支持 bounded=1"))
			return
		}
		s.readBoundedTerminalChat(w, r)
		return
	}
	expected := query.Get("session")
	origin, path, err := s.chatSource(r.PathValue("id"), expected)
	if err != nil {
		fail(w, err)
		return
	}
	if expected != "" && expected != origin.Session {
		apierr.WriteBody(w, http.StatusConflict, apierr.Body{Error: errWakeOrigin.Error(), Code: "session_changed"})
		return
	}
	if !origin.Valid() || path == "" {
		writeJSON(w, http.StatusOK, map[string]any{"waiting": "正在等待当前 CLI 的原生会话记录", "items": []providers.ChatItem{}})
		return
	}
	before, after := r.URL.Query().Get("before"), r.URL.Query().Get("after")
	around, hasAround := r.URL.Query()["around"]
	count := 0
	for _, present := range []bool{before != "", after != "", hasAround} {
		if present {
			count++
		}
	}
	if count > 1 {
		fail(w, invalid("before、after、around 只能用一个"))
		return
	}
	raw := before
	if after != "" {
		raw = after
	}
	if hasAround {
		raw = around[0]
		if raw == "" {
			fail(w, invalid("around 必须是非负整数"))
			return
		}
	}
	var at int64
	if raw != "" {
		at, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || at < 0 {
			fail(w, invalid("游标必须是非负整数"))
			return
		}
	}
	var page sessions.Page
	items := []providers.ChatItem{}
	if navigation {
		role := r.URL.Query().Get("role")
		if role != "" && role != "user" && role != "assistant" {
			fail(w, invalid("role 只能是 user 或 assistant"))
			return
		}
		if hasAround {
			fail(w, invalid("导航只接受 before 或 after 游标"))
			return
		}
		page, items, err = sessions.ReadChatNavigation(r.Context(), origin.Engine, path, at, after != "", r.URL.Query().Get("q"), role)
	} else if hasAround {
		page, err = sessions.ReadChatPageAround(r.Context(), origin.Engine, path, at)
	} else if after != "" {
		page, err = sessions.ReadChatPageAfter(r.Context(), origin.Engine, path, at)
	} else {
		page, err = sessions.ReadChatPage(r.Context(), origin.Engine, path, at)
	}
	if errors.Is(err, sessions.ErrBadCursor) {
		apierr.WriteBody(w, http.StatusConflict, apierr.Body{Error: err.Error(), Code: "bad_cursor"})
		return
	}
	if errors.Is(err, os.ErrNotExist) {
		writeJSON(w, http.StatusOK, map[string]any{"waiting": "正在等待 CLI 写入原生记录", "items": []providers.ChatItem{}})
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	if !navigation {
		for _, rec := range page.Records {
			items = append(items, rec.Chat...)
		}
	}
	source := sessionSourceOf(origin.Engine, providers.Binding{SessionID: origin.Session, Transcript: path})
	writeJSON(w, http.StatusOK, map[string]any{"identity": origin, "source": source, "items": items, "start": page.Start, "end": page.End, "size": page.Size, "older": page.Start > 0, "newer": page.End < page.Size, "skipped": page.Skipped})
}

// The mobile opt-in owns its block cursors and byte budget. The ordinary chat
// and navigation paths above keep their existing whole-record semantics.
func (s *Server) readBoundedTerminalChat(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	raw, direction := "", "before"
	count := 0
	for _, name := range []string{"before", "after", "around"} {
		if values, present := query[name]; present {
			if len(values) != 1 || values[0] == "" {
				fail(w, invalid("%s 必须是 recordOffset:blockIndex 游标", name))
				return
			}
			count++
			raw, direction = values[0], name
		}
	}
	if count > 1 {
		fail(w, invalid("before、after、around 只能用一个"))
		return
	}
	expected := query.Get("session")
	origin, path, err := s.chatSource(r.PathValue("id"), expected)
	if err != nil {
		fail(w, err)
		return
	}
	if expected != "" && expected != origin.Session {
		apierr.WriteBody(w, http.StatusConflict, apierr.Body{Error: errWakeOrigin.Error(), Code: "session_changed"})
		return
	}
	waiting := func(message string) {
		writeJSON(w, http.StatusOK, map[string]any{"bounded": true, "byteLimit": sessions.BoundedChatBytes, "waiting": message, "items": []sessions.BoundedChatItem{}})
	}
	if !origin.Valid() || path == "" {
		waiting("正在等待当前 CLI 的原生会话记录")
		return
	}
	page, err := sessions.ReadBoundedChatPage(r.Context(), origin.Engine, path, raw, direction, origin)
	if errors.Is(err, sessions.ErrBadCursor) {
		apierr.WriteBody(w, http.StatusConflict, apierr.Body{Error: err.Error(), Code: "bad_cursor"})
		return
	}
	if errors.Is(err, os.ErrNotExist) {
		waiting("正在等待 CLI 写入原生记录")
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

var (
	chatForegroundProcesses   = providers.ForegroundProcesses
	chatBindManualSession     = providers.BindManualSessionWithManaged
	chatLiveUnmanagedIdentity = (*Server).unmanagedIdentity
)

func (s *Server) chatOrigin(id string) (terminalAgentIdentity, error) {
	info, err := s.PTY.Get(id)
	if err != nil {
		return terminalAgentIdentity{}, err
	}
	if a := agentOf(info); a != nil {
		m, err := s.agents.manifest(a.Run)
		if err != nil {
			return terminalAgentIdentity{}, err
		}
		return managedOrigin(m), nil
	}
	_, _, _, origin, _ := chatLiveUnmanagedIdentity(s, info)
	return origin, nil
}

func (s *Server) chatSource(id, expectedSession string) (terminalAgentIdentity, string, error) {
	info, err := s.PTY.Get(id)
	if err != nil {
		return terminalAgentIdentity{}, "", err
	}
	var origin terminalAgentIdentity
	path := ""
	if a := agentOf(info); a != nil {
		m, err := s.agents.manifest(a.Run)
		if err != nil {
			return origin, "", err
		}
		origin = managedOrigin(m)
		b := providers.BindExplicit(m)
		if b.SessionID == origin.Session {
			if origin.Engine == "claude" {
				path = providers.ClaudeRunTranscript(m)
			} else {
				path = b.Transcript
			}
		}
		if path == "" {
			files := usagestats.SessionTranscripts(origin.Engine, providers.NativeHome(m), m.CWD, origin.Session)
			if len(files) > 0 {
				path = files[0]
			}
		}
	} else {
		origin, path = s.unmanagedChatSource(info, expectedSession)
	}
	return origin, path, nil
}

func (s *Server) unmanagedChatSource(info ptyd.Info, expectedSession string) (terminalAgentIdentity, string) {
	if !info.Alive || info.PID <= 0 {
		return terminalAgentIdentity{}, ""
	}
	procs := s.terminalObservations.foreground(info, chatForegroundProcesses)
	engine, _ := providers.UnmanagedProcessEngine(procs)
	var origin terminalAgentIdentity
	var path string
	if engine != "" {
		ownerPID := 0
		ownerStart := ""
		for _, p := range procs {
			if e, _ := providers.UnmanagedProcessEngine([]providers.ForegroundProcess{p}); e == engine {
				ownerPID, ownerStart = p.PID, p.Start
				break
			}
		}
		if ms, ok := s.terminalObservations.manualSession(info, engine, ownerPID, ownerStart, func() (providers.ManualSession, bool) {
			return chatBindManualSession(engine, procs, s.managedNativeSessions(info.CwdNow)...)
		}); ok {
			path = ms.Transcript
			if ms.ProcessStart != "" && providers.ProcessStart(ms.PID) == ms.ProcessStart {
				origin = ms.Identity()
			}
		}
	}
	needLive := !origin.Valid() || path == "" || (expectedSession != "" && expectedSession != origin.Session)
	if !needLive {
		if _, err := os.Stat(path); err != nil {
			needLive = true
		}
	}
	if needLive {
		refreshStart := time.Now()
		_, _, _, liveOrigin, livePath := chatLiveUnmanagedIdentity(s, info)
		if liveOrigin != origin || livePath != path {
			s.terminalObservations.clearManualSession(info.ID, refreshStart)
		}
		return liveOrigin, livePath
	}
	return origin, path
}

// verifyChatTarget runs under the existing submit lock before each PTY write.
func (s *Server) verifyChatTarget(id string, expected terminalAgentIdentity) error {
	info, err := s.PTY.Get(id)
	if err != nil {
		return err
	}
	if !info.Alive {
		return errWakeOrigin
	}
	if a := agentOf(info); a != nil {
		m, err := s.agents.manifest(a.Run)
		if err != nil {
			return err
		}
		if expected.Matches(managedOrigin(m)) {
			return nil
		}
	} else if _, _, _, origin, _ := chatLiveUnmanagedIdentity(s, info); origin.Valid() && expected.Matches(origin) {
		return nil
	}
	return errWakeOrigin
}

// waitChatDraft waits for the CLI to consume an earlier Enter and repaint its
// input. It never clears a draft or guesses that displayed text is disposable.
// A real user draft stays untouched and returns the same explicit refusal.
func (s *Server) waitChatDraft(id string, expected terminalAgentIdentity) error {
	deadline := time.Now().Add(time.Second)
	for {
		if err := s.verifyChatTarget(id, expected); err != nil {
			return guardRefusal(errAgentWaiting, err.Error())
		}
		screen, err := resumeScreen(s, id)
		if err != nil {
			return guardRefusal(errAgentWaiting, "读不到终端画面（"+err.Error()+"）")
		}
		if providers.DialogShown(expected.Engine, screen.Lines) || (expected.Engine == "claude" && providers.ClaudePermissionShown(screen.Lines)) {
			return dialogRefusal(errAgentWaiting)
		}
		hasDraft := providers.ComposerDraft(expected.Engine, screen.Lines, screen.CursorX, screen.CursorY) ||
			(expected.Engine == "claude" && providers.ClaudeInputBoxOpen(screen.Lines) && !providers.ClaudeInputBoxEmpty(screen.Lines))
		if !hasDraft {
			return nil
		}
		if !time.Now().Before(deadline) {
			return guardRefusal(errAgentWaiting, "终端输入框里有你还没发出的内容，请先发出或清空")
		}
		if !s.sleep(25 * time.Millisecond) {
			return guardRefusal(errAgentWaiting, "Argo 正在退出，消息未发送")
		}
	}
}

// Hand-started CLIs have no managed run/queue to interrupt. Reuse the same
// interrupt key, submit lock and native identity, and require the CLI's live
// running footer: Esc at an idle prompt would open an unrelated CLI menu.
func (s *Server) interruptTerminal(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Target terminalAgentIdentity `json:"target"`
	}
	if err := decode(r, 4096, &body); err != nil {
		fail(w, err)
		return
	}
	if !body.Target.Valid() || body.Target.Run != "" {
		fail(w, invalid("需要手动启动会话的当前身份；托管 Agent 请使用 run 打断接口"))
		return
	}
	id := r.PathValue("id")
	defer s.lockSubmit(id)()
	if err := s.verifyChatTarget(id, body.Target); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	screen, err := resumeScreen(s, id)
	if err != nil {
		fail(w, err)
		return
	}
	if !providers.ComposerRunning(body.Target.Engine, screen.Lines, screen.CursorY) || providers.DialogShown(body.Target.Engine, screen.Lines) {
		writeJSON(w, http.StatusOK, map[string]any{"sent": false, "reason": "not_working"})
		return
	}
	// Reading a screen can race a process exit or /resume too.
	if err := s.verifyChatTarget(id, body.Target); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	if err := interruptInput(s, ptyd.Info{ID: id}, []byte(interruptKey(body.Target.Engine))); err != nil {
		fail(w, err)
		return
	}
	// Keep the submit lock until the CLI consumes Esc. A second window must
	// not see the old running footer and send another Esc into the idle menu.
	stopped := false
	deadline := time.Now().Add(interruptWait)
	for {
		fresh, err := resumeScreen(s, id)
		if err != nil {
			break // the key was already sent; its acknowledgement is unknown
		}
		if !providers.ComposerRunning(body.Target.Engine, fresh.Lines, fresh.CursorY) {
			stopped = true
			break
		}
		if time.Now().After(deadline) || !s.sleep(50*time.Millisecond) {
			break
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"sent": true, "stopped": stopped})
}
