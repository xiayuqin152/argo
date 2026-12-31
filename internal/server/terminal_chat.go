package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/apierr"
	"loom/internal/artifact"
	"loom/internal/paths"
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
		origin, path, lc, cleared, err := s.chatOriginWithLifecycleContext(r.Context(), r.PathValue("id"), query.Get("session"))
		if err != nil {
			fail(w, err)
			return
		}
		if expected := query.Get("session"); expected != "" && expected != origin.Session && (lc.Alive || origin.Valid()) {
			apierr.WriteBody(w, http.StatusConflict, apierr.Body{Error: errWakeOrigin.Error(), Code: "session_changed"})
			return
		}
		if !origin.Valid() {
			resp := map[string]any{"waiting": lc.waitingMessage()}
			lc.applyMap(resp)
			writeJSON(w, http.StatusOK, resp)
			return
		}
		resp := map[string]any{
			"identity": origin,
			"source":   sessionSourceOf(origin.Engine, providers.Binding{SessionID: origin.Session, Transcript: path}),
		}
		if lc.Alive && cleared {
			resp["cleared"] = true
			resp["end"] = int64(0)
		} else if path != "" {
			if st, err := os.Stat(path); err == nil {
				resp["end"] = st.Size()
			}
		}
		lc.applyMap(resp)
		writeJSON(w, http.StatusOK, resp)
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
	origin, path, lc, liveEngine, runID, cleared, mi, err := s.chatSourceInfoContext(r.Context(), r.PathValue("id"), expected)
	if err != nil {
		fail(w, err)
		return
	}
	if expected != "" && expected != origin.Session && (lc.Alive || origin.Valid()) {
		apierr.WriteBody(w, http.StatusConflict, apierr.Body{Error: errWakeOrigin.Error(), Code: "session_changed"})
		return
	}
	writeWaiting := func(message string) {
		resp := map[string]any{"waiting": message, "items": []providers.ChatItem{}}
		applyChatModelInfo(resp, mi)
		lc.applyMap(resp)
		writeJSON(w, http.StatusOK, resp)
	}
	if !origin.Valid() {
		if lc.Alive && liveEngine == "codex" {
			resp := map[string]any{
				"waiting":  lc.waitingMessage(),
				"writable": true,
				"fresh":    true,
				"engine":   "codex",
				"items":    []providers.ChatItem{},
			}
			if runID != "" {
				resp["run"] = runID
			}
			applyChatModelInfo(resp, mi)
			lc.applyMap(resp)
			writeJSON(w, http.StatusOK, resp)
			return
		}
		writeWaiting(lc.waitingMessage())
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
	role := ""
	if navigation {
		role = r.URL.Query().Get("role")
		if role != "" && role != "user" && role != "assistant" {
			fail(w, invalid("role 只能是 user 或 assistant"))
			return
		}
		if hasAround {
			fail(w, invalid("导航只接受 before 或 after 游标"))
			return
		}
	}
	writeFreshEmpty := func(isCleared bool) {
		if at > 0 && !(isCleared && after != "") {
			code := "bad_cursor"
			if isCleared {
				code = "session_changed"
			}
			apierr.WriteBody(w, http.StatusConflict, apierr.Body{Error: sessions.ErrBadCursor.Error(), Code: code})
			return
		}
		source := sessionSourceOf(origin.Engine, providers.Binding{SessionID: origin.Session, Transcript: path})
		resp := map[string]any{
			"identity": origin,
			"source":   source,
			"fresh":    true,
			"items":    []providers.ChatItem{},
			"start":    int64(0),
			"end":      int64(0),
			"size":     int64(0),
			"older":    false,
			"newer":    false,
			"skipped":  0,
		}
		if isCleared {
			resp["cleared"] = true
		}
		applyChatModelInfo(resp, mi)
		lc.applyMap(resp)
		writeJSON(w, http.StatusOK, resp)
	}
	if path == "" {
		if lc.Alive {
			writeFreshEmpty(cleared)
			return
		}
		writeWaiting(lc.waitingMessage())
		return
	}
	if lc.Alive && cleared {
		writeFreshEmpty(true)
		return
	}
	var page sessions.Page
	items := []providers.ChatItem{}
	if navigation {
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
		if lc.Alive {
			writeFreshEmpty(false)
			return
		}
		writeWaiting(lc.waitingMessage())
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
	resp := map[string]any{"identity": origin, "source": source, "items": items, "start": page.Start, "end": page.End, "size": page.Size, "older": page.Start > 0, "newer": page.End < page.Size, "skipped": page.Skipped}
	if s.TPS != nil && !navigation && !query.Has("before") && !hasAround {
		if p, ok := s.TPS.Performance(origin.Engine, path, page.Stamp); ok {
			resp["performance"] = p
		}
	}
	applyChatModelInfo(resp, mi)
	lc.applyMap(resp)
	writeJSON(w, http.StatusOK, resp)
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
	origin, path, lc, liveEngine, runID, cleared, mi, err := s.chatSourceInfoContext(r.Context(), r.PathValue("id"), expected)
	if err != nil {
		fail(w, err)
		return
	}
	if expected != "" && expected != origin.Session && (lc.Alive || origin.Valid()) {
		apierr.WriteBody(w, http.StatusConflict, apierr.Body{Error: errWakeOrigin.Error(), Code: "session_changed"})
		return
	}
	waiting := func(message string) {
		resp := map[string]any{"bounded": true, "byteLimit": sessions.BoundedChatBytes, "waiting": message, "items": []sessions.BoundedChatItem{}}
		applyChatModelInfo(resp, mi)
		lc.applyMap(resp)
		writeJSON(w, http.StatusOK, resp)
	}
	if !origin.Valid() {
		if lc.Alive && liveEngine == "codex" {
			resp := map[string]any{
				"bounded":   true,
				"byteLimit": sessions.BoundedChatBytes,
				"waiting":   lc.waitingMessage(),
				"writable":  true,
				"fresh":     true,
				"engine":    "codex",
				"items":     []sessions.BoundedChatItem{},
			}
			if runID != "" {
				resp["run"] = runID
			}
			applyChatModelInfo(resp, mi)
			lc.applyMap(resp)
			writeJSON(w, http.StatusOK, resp)
			return
		}
		waiting(lc.waitingMessage())
		return
	}
	writeFreshEmpty := func(isCleared bool) {
		if raw != "" && raw != "0:0" {
			code := "bad_cursor"
			if isCleared {
				code = "session_changed"
			}
			apierr.WriteBody(w, http.StatusConflict, apierr.Body{Error: sessions.ErrBadCursor.Error(), Code: code})
			return
		}
		slc := lc.toSessions()
		writeJSON(w, http.StatusOK, sessions.BoundedChatPage{
			Bounded:        true,
			ByteLimit:      sessions.BoundedChatBytes,
			Identity:       origin,
			Fresh:          true,
			Cleared:        isCleared,
			Alive:          slc.Alive,
			Exited:         slc.Exited,
			Released:       slc.Released,
			AwaitingViewer: slc.AwaitingViewer,
			ExitCode:       slc.ExitCode,
			DefaultModel:   mi.DefaultModel,
			ModelSelection: mi.ModelSelection,
			Items:          []sessions.BoundedChatItem{},
			Start:          "0:0",
			End:            "0:0",
			Size:           0,
			Older:          false,
			Newer:          false,
			Skipped:        0,
		})
	}
	if path == "" {
		if lc.Alive {
			writeFreshEmpty(cleared)
			return
		}
		waiting(lc.waitingMessage())
		return
	}
	if lc.Alive && cleared {
		writeFreshEmpty(true)
		return
	}
	page, err := sessions.ReadBoundedChatPageWithLifecycle(r.Context(), origin.Engine, path, raw, direction, origin, lc.toSessions())
	if errors.Is(err, sessions.ErrBadCursor) {
		apierr.WriteBody(w, http.StatusConflict, apierr.Body{Error: err.Error(), Code: "bad_cursor"})
		return
	}
	if errors.Is(err, os.ErrNotExist) {
		if lc.Alive {
			writeFreshEmpty(false)
			return
		}
		waiting(lc.waitingMessage())
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	page.DefaultModel, page.ModelSelection = mi.DefaultModel, mi.ModelSelection
	writeJSON(w, http.StatusOK, page)
}

var (
	chatForegroundProcesses   = providers.ForegroundProcesses
	chatBindManualSession     = (*Server).probeManualSession
	chatLiveUnmanagedIdentity = (*Server).unmanagedIdentity
	chatReadUserTurns         = sessions.ReadChatUserTurns
)

// defaultChatLiveUnmanagedIdentity lets the context-aware path keep the
// package's test hook: tests replace chatLiveUnmanagedIdentity directly.
var defaultChatLiveUnmanagedIdentity = chatLiveUnmanagedIdentity

type chatLifecycle struct {
	Alive          bool
	Exited         bool
	Released       bool
	AwaitingViewer bool
	ExitCode       *int
}

func (lc chatLifecycle) applyMap(m map[string]any) {
	m["alive"] = lc.Alive
	if lc.Exited {
		m["exited"] = true
	}
	if lc.Released {
		m["released"] = true
	}
	if lc.AwaitingViewer {
		m["awaitingViewer"] = true
	}
	if lc.Exited && lc.ExitCode != nil {
		m["exitCode"] = *lc.ExitCode
	}
}

func (lc chatLifecycle) toSessions() sessions.ChatLifecycle {
	alive := lc.Alive
	out := sessions.ChatLifecycle{
		Alive:          &alive,
		Exited:         lc.Exited,
		Released:       lc.Released,
		AwaitingViewer: lc.AwaitingViewer,
	}
	if lc.Exited && lc.ExitCode != nil {
		code := *lc.ExitCode
		out.ExitCode = &code
	}
	return out
}

func (lc chatLifecycle) waitingMessage() string {
	if lc.Released {
		return "原 Agent 已退出并返回终端 shell"
	}
	if lc.Exited || !lc.Alive {
		return "当前终端或 CLI 已退出"
	}
	return "正在等待当前 CLI 的原生会话记录"
}

// Older terminals may lack a launch ID. Only a known mismatch rules out
// their read-only history. This comparison must never authorize input.
func sameChatLaunch(a, b string) bool {
	return a == "" || b == "" || a == b
}

func copyExitCode(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// A released shell names one launch. Reject a replacement manifest before
// consulting either its binding or its runtime, even for legacy runtimes
// without a launch ID. The shell's own exit code is independent of the run.
func releasedChatLaunch(ea *agentMeta, shellCode *int) (model.Manifest, chatLifecycle) {
	lc := chatLifecycle{Exited: true, Released: true, ExitCode: copyExitCode(shellCode)}
	m, err := store.ManifestReadOnly(ea.Run)
	if err != nil || !sameChatLaunch(ea.Launch, m.LaunchID) {
		return model.Manifest{}, lc
	}
	if shellCode == nil {
		if rt, err := store.ReadWrapperProcess(ea.Run); err == nil && sameChatLaunch(rt.LaunchID, m.LaunchID) && sameChatLaunch(rt.LaunchID, ea.Launch) {
			lc.ExitCode = rt.ExitCode
		}
	}
	return m, lc
}

func (s *Server) chatLifecycleOf(info ptyd.Info, liveEngine string) chatLifecycle {
	lc, _ := s.chatLifecycleOfContext(context.Background(), info, liveEngine)
	return lc
}

func (s *Server) chatLifecycleOfContext(ctx context.Context, info ptyd.Info, liveEngine string) (chatLifecycle, error) {
	if err := ctx.Err(); err != nil {
		return chatLifecycle{}, err
	}
	if a := agentOf(info); a != nil {
		var rt model.Runtime
		current := store.Read(a.Run, "runtime.json", &rt) == nil
		if current && s != nil && s.agents != nil {
			m, err := s.agents.manifestContext(ctx, a.Run)
			if err != nil {
				if ctx.Err() != nil {
					return chatLifecycle{}, err
				}
			} else {
				current = sameChatLaunch(rt.LaunchID, m.LaunchID)
			}
		}
		if !info.Alive || current && rt.Exited != nil {
			code := copyExitCode(info.ExitCode)
			if code == nil && current {
				code = rt.ExitCode
			}
			return chatLifecycle{
				Alive:    false,
				Exited:   true,
				ExitCode: code,
			}, nil
		}
		return chatLifecycle{
			Alive:          true,
			AwaitingViewer: info.AwaitingViewer,
		}, nil
	}

	if ea := endedAgentOf(info); ea != nil {
		if info.Alive && liveEngine != "" {
			return chatLifecycle{Alive: true}, nil
		}
		_, lc := releasedChatLaunch(ea, info.ExitCode)
		return lc, nil
	}

	if info.Alive {
		return chatLifecycle{Alive: true}, nil
	}
	return chatLifecycle{
		Alive:    false,
		Exited:   true,
		ExitCode: copyExitCode(info.ExitCode),
	}, nil
}

func (s *Server) chatOrigin(id string) (terminalAgentIdentity, error) {
	origin, _, _, _, err := s.chatOriginWithLifecycle(id, "")
	return origin, err
}

func (s *Server) chatOriginWithPath(id string) (terminalAgentIdentity, string, error) {
	origin, path, _, _, err := s.chatOriginWithLifecycle(id, "")
	return origin, path, err
}

func (s *Server) chatOriginWithLifecycle(id, expectedSession string) (terminalAgentIdentity, string, chatLifecycle, bool, error) {
	return s.chatOriginWithLifecycleContext(context.Background(), id, expectedSession)
}

func (s *Server) chatOriginWithLifecycleContext(ctx context.Context, id, expectedSession string) (terminalAgentIdentity, string, chatLifecycle, bool, error) {
	if err := ctx.Err(); err != nil {
		return terminalAgentIdentity{}, "", chatLifecycle{}, false, err
	}
	info, err := s.PTY.GetContext(ctx, id)
	if err != nil {
		return terminalAgentIdentity{}, "", chatLifecycle{}, false, err
	}
	if a := agentOf(info); a != nil {
		m, err := s.agents.manifestContext(ctx, a.Run)
		if err != nil {
			return terminalAgentIdentity{}, "", chatLifecycle{}, false, err
		}
		origin, path := managedChatSource(m)
		cleared := false
		if origin.Engine == "codex" && origin.Session != "" {
			cleared = s.codexSessionCleared(a.Run, origin.Session, m.LaunchID)
		}
		lc, err := s.chatLifecycleOfContext(ctx, info, m.Profile.Engine)
		if err != nil {
			return terminalAgentIdentity{}, "", chatLifecycle{}, false, err
		}
		return origin, path, lc, cleared, nil
	}
	if err := ctx.Err(); err != nil {
		return terminalAgentIdentity{}, "", chatLifecycle{}, false, err
	}
	liveEngine, _, _, origin, path := chatLiveUnmanagedIdentityContext(ctx, s, info)
	if err := ctx.Err(); err != nil {
		return terminalAgentIdentity{}, "", chatLifecycle{}, false, err
	}
	if liveEngine == "" {
		origin, path, lc, _, err := s.previousChatSourceContext(ctx, info, expectedSession)
		if err != nil {
			return terminalAgentIdentity{}, "", chatLifecycle{}, false, err
		}
		return origin, path, lc, false, nil
	}
	lc, err := s.chatLifecycleOfContext(ctx, info, liveEngine)
	if err != nil {
		return terminalAgentIdentity{}, "", chatLifecycle{}, false, err
	}
	return origin, path, lc, false, nil
}

// Read-only history when no CLI is in the foreground. An interactive
// shell can outlive its manual CLI. Only show that CLI as exited once
// its recorded process has gone, and never use this fallback for input.
func (s *Server) previousChatSource(info ptyd.Info, expectedSession string) (origin terminalAgentIdentity, path string, lc chatLifecycle, run string) {
	origin, path, lc, run, _ = s.previousChatSourceContext(context.Background(), info, expectedSession)
	return origin, path, lc, run
}

func (s *Server) previousChatSourceContext(ctx context.Context, info ptyd.Info, expectedSession string) (origin terminalAgentIdentity, path string, lc chatLifecycle, run string, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	// Attaching a managed CLI retires prior manual observations. A subsequent
	// manual CLI owns the shell's history, including during a foreground gap.
	ea := endedAgentOf(info)
	// A live, unbound shell has no current model or source. A reader
	// following its last session explicitly can still finish the history.
	if info.Alive && ea == nil && expectedSession == "" {
		return origin, "", chatLifecycle{Alive: true}, "", nil
	}
	if ms, ok := s.lastManualSession(info.ID); ok && ms.follows(ea) {
		info.EndedAgent = nil // never inherit the earlier managed exit code
		lc, err = s.chatLifecycleOfContext(ctx, info, "")
		if err != nil {
			return
		}
		if info.Alive {
			if providers.ProcessStart(ms.PID) == ms.ProcessStart {
				return
			}
			lc = chatLifecycle{Exited: true, Released: true}
		}
		return ms.Identity(), ms.Transcript, lc, "", nil
	}
	if ea == nil {
		lc, err = s.chatLifecycleOfContext(ctx, info, "")
		return
	}
	// Pin this launch while reading its final binding. Never run live
	// process discovery or rebind a released CLI from its old shell.
	unlock, err := s.agents.lockRunContext(ctx, ea.Run)
	if err != nil {
		return
	}
	defer unlock()
	if err = ctx.Err(); err != nil {
		return
	}
	m, lc := releasedChatLaunch(ea, info.ExitCode)
	if err = ctx.Err(); err != nil {
		return
	}
	if m.ID != "" {
		run = m.ID
		b := providers.BindExplicit(m)
		origin = terminalAgentIdentity{Run: run, Engine: m.Profile.Engine, Session: b.SessionID}
		path = managedChatTranscriptPath(m, b)
	}
	return
}

// Resolve the ID and file from a single observation. Re-reading the saved
// binding after live validation can bring back a rejected or replaced file.
func managedChatSource(m model.Manifest) (terminalAgentIdentity, string) {
	origin, b := managedBinding(m)
	return origin, managedChatTranscriptPath(m, b)
}

// managedReadChatSource serves high-frequency read-only sidecars (user-turns,
// embedded images) using the short-TTL Codex binding cache, falling back to a
// live probe when the caller's expected session differs from the cached one.
func managedReadChatSource(m model.Manifest, expectedSession string) (terminalAgentIdentity, string) {
	if m.Profile.Engine != "codex" {
		return managedChatSource(m)
	}
	b := providers.CachedLiveCodexBinding(m)
	if expectedSession != "" && b.SessionID != expectedSession {
		b = providers.LiveCodexBinding(m)
	}
	origin := terminalAgentIdentity{Run: m.ID, Engine: m.Profile.Engine, Session: b.SessionID}
	return origin, managedChatTranscriptPath(m, b)
}

func managedChatTranscriptPath(m model.Manifest, b providers.Binding) string {
	if b.SessionID == "" {
		return ""
	}
	if path := providers.RunTranscriptFor(m, b); path != "" {
		return path
	}
	home := providers.RunSessionHomeFor(m, b)
	files := usagestats.SessionTranscripts(m.Profile.Engine, home, m.CWD, b.SessionID)
	if m.Profile.Engine != "codex" {
		if len(files) == 0 {
			return ""
		}
		return files[0]
	}
	// A rollout filename is only a hint. Rank matching roots by active
	// directory, modification time and finally the timestamped path.
	var best string
	var bestActive bool
	var bestMtime time.Time
	for _, p := range files {
		b.Transcript = p
		if providers.CodexRootBinding(home, m.CWD, b).SessionID == "" {
			continue
		}
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		active, mtime := isActiveCodexTranscript(home, p), info.ModTime()
		if best == "" || active && !bestActive ||
			active == bestActive && (mtime.After(bestMtime) || mtime.Equal(bestMtime) && p > best) {
			best, bestActive, bestMtime = p, active, mtime
		}
	}
	return best
}

func isActiveCodexTranscript(home, path string) bool {
	if home == "" || path == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Join(home, "sessions"), path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (s *Server) chatSource(id, expectedSession string) (terminalAgentIdentity, string, error) {
	return s.chatSourceContext(context.Background(), id, expectedSession)
}

func (s *Server) chatSourceContext(ctx context.Context, id, expectedSession string) (terminalAgentIdentity, string, error) {
	origin, path, _, _, _, _, _, err := s.chatSourceInfoContext(ctx, id, expectedSession)
	return origin, path, err
}

func (s *Server) chatReadSidecarSourceContext(ctx context.Context, id, expectedSession string) (terminalAgentIdentity, string, error) {
	if err := ctx.Err(); err != nil {
		return terminalAgentIdentity{}, "", err
	}
	info, err := s.PTY.GetContext(ctx, id)
	if err != nil {
		return terminalAgentIdentity{}, "", err
	}
	if a := agentOf(info); a != nil {
		m, err := s.agents.manifestContext(ctx, a.Run)
		if err != nil {
			return terminalAgentIdentity{}, "", err
		}
		origin, path := managedReadChatSource(m, expectedSession)
		return origin, path, nil
	}
	origin, path, _, _, _, _, _, err := s.chatSourceFromTerminalContext(ctx, info, expectedSession)
	return origin, path, err
}

func (s *Server) chatSourceInfo(id, expectedSession string) (origin terminalAgentIdentity, path string, lc chatLifecycle, liveEngine string, runID string, cleared bool, mi chatModelInfo, err error) {
	return s.chatSourceInfoContext(context.Background(), id, expectedSession)
}

func (s *Server) chatSourceInfoContext(ctx context.Context, id, expectedSession string) (origin terminalAgentIdentity, path string, lc chatLifecycle, liveEngine string, runID string, cleared bool, mi chatModelInfo, err error) {
	if err = ctx.Err(); err != nil {
		return terminalAgentIdentity{}, "", chatLifecycle{}, "", "", false, chatModelInfo{}, err
	}
	info, err := s.PTY.GetContext(ctx, id)
	if err != nil {
		return terminalAgentIdentity{}, "", chatLifecycle{}, "", "", false, chatModelInfo{}, err
	}
	return s.chatSourceFromTerminalContext(ctx, info, expectedSession)
}

func (s *Server) chatSourceFromTerminal(info ptyd.Info, expectedSession string) (origin terminalAgentIdentity, path string, lc chatLifecycle, liveEngine string, runID string, cleared bool, mi chatModelInfo, err error) {
	return s.chatSourceFromTerminalContext(context.Background(), info, expectedSession)
}

func (s *Server) chatSourceFromTerminalContext(ctx context.Context, info ptyd.Info, expectedSession string) (origin terminalAgentIdentity, path string, lc chatLifecycle, liveEngine string, runID string, cleared bool, mi chatModelInfo, err error) {
	if err = ctx.Err(); err != nil {
		return terminalAgentIdentity{}, "", chatLifecycle{}, "", "", false, chatModelInfo{}, err
	}
	if a := agentOf(info); a != nil {
		runID = a.Run
		m, err := s.agents.manifestContext(ctx, a.Run)
		if err != nil {
			lc, _ = s.chatLifecycleOfContext(ctx, info, "")
			return origin, "", lc, "", runID, false, chatModelInfo{}, err
		}
		liveEngine = m.Profile.Engine
		origin, path = managedChatSource(m)
		if origin.Engine == "codex" && origin.Session != "" {
			cleared = s.codexSessionCleared(a.Run, origin.Session, m.LaunchID)
		}
		mi = managedChatModelInfo(m, m.CWD)
		lc, err = s.chatLifecycleOfContext(ctx, info, liveEngine)
		if err != nil {
			return terminalAgentIdentity{}, "", chatLifecycle{}, "", runID, false, chatModelInfo{}, err
		}
		return origin, path, lc, liveEngine, runID, cleared, mi, nil
	}
	if err = ctx.Err(); err != nil {
		return terminalAgentIdentity{}, "", chatLifecycle{}, "", "", false, chatModelInfo{}, err
	}
	origin, path, liveEngine, err = s.unmanagedChatSourceContext(ctx, info, expectedSession)
	if err != nil {
		return terminalAgentIdentity{}, "", chatLifecycle{}, "", "", false, chatModelInfo{}, err
	}
	if liveEngine == "" {
		origin, path, lc, runID, err = s.previousChatSourceContext(ctx, info, expectedSession)
		if err != nil {
			return terminalAgentIdentity{}, "", chatLifecycle{}, "", "", false, chatModelInfo{}, err
		}
		if runID != "" {
			if err = ctx.Err(); err != nil {
				return terminalAgentIdentity{}, "", chatLifecycle{}, "", "", false, chatModelInfo{}, err
			}
			if m, merr := store.ManifestReadOnly(runID); merr == nil {
				mi = managedChatModelInfo(m, m.CWD)
			}
		}
		return origin, path, lc, "", runID, false, mi, nil
	}
	if err = ctx.Err(); err != nil {
		return terminalAgentIdentity{}, "", chatLifecycle{}, "", "", false, chatModelInfo{}, err
	}
	mi = s.unmanagedTerminalChatModelInfo(info, liveEngine, path)
	if err = ctx.Err(); err != nil {
		return terminalAgentIdentity{}, "", chatLifecycle{}, "", "", false, chatModelInfo{}, err
	}
	lc, err = s.chatLifecycleOfContext(ctx, info, liveEngine)
	if err != nil {
		return terminalAgentIdentity{}, "", chatLifecycle{}, "", runID, false, chatModelInfo{}, err
	}
	return origin, path, lc, liveEngine, runID, false, mi, nil
}

func (s *Server) unmanagedChatSource(info ptyd.Info, expectedSession string) (terminalAgentIdentity, string, string) {
	origin, path, engine, _ := s.unmanagedChatSourceContext(context.Background(), info, expectedSession)
	return origin, path, engine
}

func (s *Server) unmanagedChatSourceContext(ctx context.Context, info ptyd.Info, expectedSession string) (terminalAgentIdentity, string, string, error) {
	if err := ctx.Err(); err != nil {
		return terminalAgentIdentity{}, "", "", err
	}
	if !info.Alive || info.PID <= 0 {
		return terminalAgentIdentity{}, "", "", nil
	}
	procs := s.terminalObservations.foreground(info, chatForegroundProcesses)
	if err := ctx.Err(); err != nil {
		return terminalAgentIdentity{}, "", "", err
	}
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
		if err := ctx.Err(); err != nil {
			return terminalAgentIdentity{}, "", "", err
		}
		if ms, ok := s.manualSessionProbeContext(ctx, info, engine, ownerPID, ownerStart, func() (providers.ManualSession, bool, bool) {
			return chatBindManualSession(s, ctx, engine, procs, info.ID)
		}); ok {
			path = ms.Transcript
			if ms.ProcessStart != "" && providers.ProcessStart(ms.PID) == ms.ProcessStart {
				origin = ms.Identity()
			}
		}
		if err := ctx.Err(); err != nil {
			return terminalAgentIdentity{}, "", "", err
		}
	}
	needLive := !origin.Valid() || path == "" || (expectedSession != "" && expectedSession != origin.Session)
	if !needLive {
		if _, err := os.Stat(path); err != nil {
			needLive = true
		}
	}
	if needLive {
		if err := ctx.Err(); err != nil {
			return terminalAgentIdentity{}, "", "", err
		}
		refreshStart := time.Now()
		liveEngine, _, _, liveOrigin, livePath := chatLiveUnmanagedIdentityContext(ctx, s, info)
		if err := ctx.Err(); err != nil {
			return terminalAgentIdentity{}, "", "", err
		}
		if liveOrigin != origin || livePath != path {
			if !liveOrigin.Valid() {
				s.terminalObservations.clearManualSession(info.ID, refreshStart)
			}
		}
		return liveOrigin, livePath, liveEngine, nil
	}
	return origin, path, engine, nil
}

// chatLiveUnmanagedIdentityContext runs the live unmanaged identity probe with
// the caller's context, while honoring tests that replace chatLiveUnmanagedIdentity.
func chatLiveUnmanagedIdentityContext(ctx context.Context, s *Server, info ptyd.Info) (string, string, string, terminalAgentIdentity, string) {
	if chatLiveUnmanagedIdentity != nil &&
		reflect.ValueOf(chatLiveUnmanagedIdentity).Pointer() != reflect.ValueOf(defaultChatLiveUnmanagedIdentity).Pointer() {
		return chatLiveUnmanagedIdentity(s, info)
	}
	return s.unmanagedIdentityContext(ctx, info)
}

// unmanagedIdentityContext resolves the live unmanaged identity with ctx so
// queued ptyd observation and manual-session probes stop on cancellation.
func (s *Server) unmanagedIdentityContext(ctx context.Context, info ptyd.Info) (engine, process, name string, identity terminalAgentIdentity, transcript string) {
	if ctx.Err() != nil {
		return "", "", "", terminalAgentIdentity{}, ""
	}
	engine, process, name, ms, ok := s.bindUnmanagedSessionContext(ctx, info, true)
	if ctx.Err() != nil {
		return "", "", "", terminalAgentIdentity{}, ""
	}
	if ok {
		transcript = ms.Transcript
		if ms.ProcessStart != "" && providers.ProcessStart(ms.PID) == ms.ProcessStart {
			identity = ms.Identity()
		}
	}
	return engine, process, name, identity, transcript
}

// verifyChatTarget runs under the existing submit lock before each PTY write.
func (s *Server) verifyChatTarget(id string, expected terminalAgentIdentity) error {
	return s.verifyChatTargetContext(context.Background(), id, expected)
}

func (s *Server) verifyChatTargetContext(ctx context.Context, id string, expected terminalAgentIdentity) error {
	info, err := s.PTY.GetContext(ctx, id)
	if err != nil {
		return err
	}
	if !info.Alive {
		return errWakeClosed
	}
	if a := agentOf(info); a != nil {
		m, err := s.agents.manifestContext(ctx, a.Run)
		if err != nil {
			return err
		}
		if expected.Matches(managedOrigin(m)) {
			return nil
		}
	} else if _, _, _, origin, _ := chatLiveUnmanagedIdentityContext(ctx, s, info); origin.Valid() && expected.Matches(origin) {
		return nil
	} else if err := ctx.Err(); err != nil {
		return err
	}
	return errWakeOrigin
}

func chatTargetRefusal(stage error, err error) refusal {
	if errors.Is(err, errWakeClosed) {
		return codedRefusal(stage, "terminal_exited", "当前终端已退出")
	}
	if errors.Is(err, errWakeOrigin) {
		return codedRefusal(stage, "session_changed", err.Error())
	}
	return guardRefusal(stage, err.Error())
}

// waitChatDraft waits for the CLI to consume an earlier Enter and repaint its
// input. It never clears a draft or guesses that displayed text is disposable.
// A real user draft stays untouched and returns the same explicit refusal.
func (s *Server) waitChatDraft(id string, expected terminalAgentIdentity) error {
	return s.waitChatDraftContext(context.Background(), id, expected)
}

func (s *Server) waitChatDraftContext(ctx context.Context, id string, expected terminalAgentIdentity) error {
	deadline := time.Now().Add(time.Second)
	repainted := false
	eval := func(screen ptyd.Screen) (dialog, hasDraft bool) {
		if screenShowsDialog(expected.Engine, screen) {
			return true, false
		}
		return false, screenHasDraft(expected.Engine, screen)
	}
	for {
		if err := s.verifyChatTargetContext(ctx, id, expected); err != nil {
			return chatTargetRefusal(errAgentWaiting, err)
		}
		screen, err := s.screenContext(ctx, id)
		if err != nil {
			return guardRefusal(errAgentWaiting, "读不到终端画面（"+err.Error()+"）")
		}
		dialog, hasDraft := eval(screen)
		if !repainted && ((dialog && screenNeedsRepaint(expected.Engine, screen)) || (hasDraft && (screenNeedsRepaint(expected.Engine, screen) || screen.CursorHidden))) {
			repainted = true
			if fresh, ok := s.repaintAndRescreenContext(ctx, id, screen); ok {
				dialog, hasDraft = eval(fresh)
			}
		}
		if dialog {
			return dialogRefusal(errAgentWaiting)
		}
		if !hasDraft {
			return nil
		}
		if !time.Now().Before(deadline) {
			return guardRefusal(errAgentWaiting, "终端输入框里有你还没发出的内容，请先发出或清空")
		}
		if err := s.sleepContext(ctx, 25*time.Millisecond); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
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
		Source string                `json:"source,omitempty"` // source returned alongside the chat identity
	}
	if err := decode(r, 4096, &body); err != nil {
		fail(w, markNotSent(err))
		return
	}
	if !body.Target.Valid() || body.Target.Run != "" {
		fail(w, markNotSent(invalid("需要手动启动会话的当前身份；托管 Agent 请使用 run 打断接口")))
		return
	}
	key := interruptKey(body.Target.Engine)
	if key == "" {
		writeError(w, http.StatusConflict, markNotSent(errHeld{"这个 CLI 的打断键还没有核对过，请在它的终端里打断"}))
		return
	}
	id := r.PathValue("id")
	ctx := r.Context()
	writeTargetConflict := func(err error) {
		if errors.Is(err, errWakeClosed) {
			writeError(w, http.StatusConflict, withCode(markNotSent(err), "terminal_exited"))
			return
		}
		if errors.Is(err, errWakeOrigin) {
			writeError(w, http.StatusConflict, withCode(markNotSent(err), "session_changed"))
			return
		}
		writeError(w, http.StatusConflict, markNotSent(err))
	}
	// An in-flight submit can start another turn while we wait for its
	// lock. Pin this turn first, then recheck it under the lock after hello.
	info, err := s.PTY.GetContext(ctx, id)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		fail(w, markNotSent(err))
		return
	}
	_, check, err := s.chatInputCheck(ctx, info, &body.Target, body.Source, true)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		writeTargetConflict(err)
		return
	}
	unlock, err := s.lockSubmitContext(ctx, id)
	if err != nil {
		return
	}
	defer unlock()
	if ctx.Err() != nil {
		return
	}
	notWorking := errors.New("Agent 已不在运行")
	err = interruptInput(s, ctx, info, []byte(key), func() error {
		screen, err := s.screenContext(ctx, id)
		if err != nil {
			return err
		}
		if !providers.ComposerRunning(body.Target.Engine, screen.Lines, screen.CursorY) || providers.DialogShown(body.Target.Engine, screen.Lines) {
			return notWorking
		}
		return check()
	})
	if errors.Is(err, notWorking) {
		writeJSON(w, http.StatusOK, map[string]any{"sent": false, "reason": "not_working"})
		return
	}
	if err != nil {
		if uncertainInput(err) {
			keepAttempt(w)
			writeError(w, http.StatusConflict, withCode(errors.New("终端写入结果未确认，请先在终端核对并手动处理，不要重复发送"), "guard"))
			return
		}
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return
		}
		var held errHeld
		var remote *ptyd.RemoteError
		if errors.Is(err, errWakeClosed) || errors.Is(err, errWakeOrigin) || errors.As(err, &held) ||
			errors.As(err, &remote) && remote.Code() == "terminal_exited" {
			writeTargetConflict(err)
			return
		}
		fail(w, markNotSent(err))
		return
	}
	// Keep the submit lock until the CLI consumes Esc. A second window must
	// not see the old running footer and send another Esc into the idle menu.
	stopped := false
	deadline := time.Now().Add(interruptWait)
	for {
		fresh, err := s.screen(id)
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

var overlayDismissHints = []string{
	"esc to close",
	"esc to exit",
	"esc to dismiss",
	"esc to go back",
	"press esc",
	"escape to cancel",
}

func terminalDialogOpen(engine string, screen ptyd.Screen) bool {
	if providers.DialogShown(engine, screen.Lines) {
		return true
	}
	if engine == "claude" && providers.ClaudePermissionShown(screen.Lines) {
		return true
	}
	if engine != "claude" && engine != "codex" {
		return false
	}
	// Never send Esc to a running turn or an idle prompt / input box.
	if providers.ComposerRunning(engine, screen.Lines, screen.CursorY) {
		return false
	}
	if providers.ComposerAtPrompt(engine, screen.Lines, screen.CursorY) ||
		providers.ComposerInBox(engine, screen.Lines, screen.CursorX, screen.CursorY) {
		return false
	}
	// Inspect only the bottom modal footer area (last 10 non-empty lines) so
	// older assistant scrollback mentioning "press esc" never false-triggers.
	checked := 0
	for i := len(screen.Lines) - 1; i >= 0 && checked < 10; i-- {
		trimmed := strings.TrimSpace(screen.Lines[i])
		if trimmed == "" {
			continue
		}
		checked++
		lower := strings.ToLower(trimmed)
		for _, hint := range overlayDismissHints {
			if strings.Contains(lower, hint) {
				return true
			}
		}
	}
	return false
}

// cancelTerminalDialog is POST /api/terminals/{id}/cancel-dialog: under the
// terminal submit lock it verifies liveness and optional target identity, then
// sends Esc ONLY when a dialog/permission/overlay is positively on screen.
func (s *Server) cancelTerminalDialog(w http.ResponseWriter, r *http.Request) {
	var body dialogTarget
	if r.ContentLength != 0 {
		if err := decode(r, 4096, &body); err != nil {
			fail(w, markNotSent(err))
			return
		}
	}
	if body.Target != nil && !body.Target.Valid() {
		fail(w, markNotSent(invalid("无效的会话身份")))
		return
	}
	id := r.PathValue("id")
	ctx := r.Context()
	unlock, err := s.lockSubmitContext(ctx, id)
	if err != nil {
		return
	}
	defer unlock()
	info, err := s.PTY.GetContext(ctx, id)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		fail(w, markNotSent(err))
		return
	}
	profile, check, err := s.chatInputCheck(ctx, info, body.Target, "", false)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		writeError(w, http.StatusConflict, markNotSent(err))
		return
	}
	engine := profile.Engine
	screen, err := s.screenContext(ctx, id)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		var remote *ptyd.RemoteError
		if errors.As(err, &remote) && remote.Code() == "terminal_exited" {
			writeError(w, http.StatusConflict, markNotSent(err))
			return
		}
		fail(w, markNotSent(err))
		return
	}
	if !terminalDialogOpen(engine, screen) {
		writeJSON(w, http.StatusOK, map[string]any{"sent": false, "reason": "no_dialog"})
		return
	}
	if ctx.Err() != nil {
		return
	}
	if body.Fingerprint != "" {
		menu, ok := providers.ClaudeDialogMenu(screen.Lines)
		if !ok || menu.Fingerprint != body.Fingerprint {
			writeError(w, http.StatusConflict, markNotSent(errHeld{"终端对话框已变化，没有发送取消键"}))
			return
		}
	}
	err = s.writeDialogInput(ctx, info, body, []byte("\x1b"), func() error {
		current, err := s.screenContext(ctx, id)
		if err != nil {
			return err
		}
		if !slices.Equal(screen.Lines, current.Lines) || !terminalDialogOpen(engine, current) {
			return errHeld{"终端对话框已变化，没有发送取消键"}
		}
		if check != nil {
			return check()
		}
		return nil
	})
	if err != nil {
		if uncertainInput(err) {
			keepAttempt(w)
			writeError(w, http.StatusConflict, withCode(errors.New("终端写入结果未确认，请先在终端核对并手动处理，不要重复发送"), "guard"))
			return
		}
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return
		}
		var held errHeld
		var remote *ptyd.RemoteError
		if errors.As(err, &held) || errors.Is(err, errStaleQuestion) || errors.Is(err, errWakeOrigin) || errors.Is(err, errWakeClosed) ||
			errors.As(err, &remote) && remote.Code() == "terminal_exited" {
			writeError(w, http.StatusConflict, markNotSent(err))
			return
		}
		fail(w, markNotSent(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sent": true})
}

const maxChatImageRecordBytes = 28 << 20

// An equal-length edit with a restored mtime can also reproduce ctime
// within one Linux clock tick. Only a cache miss needs to wait it out.
func waitChatStamps(ctx context.Context, stamps ...fileStamp) error {
	for _, st := range stamps {
		if st.ok {
			stamp := providers.TranscriptStamp{CTime: time.Unix(st.ctimeSec, st.ctimeNsec).UnixNano()}
			if err := stamp.WaitStable(ctx); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

// terminalUserTurns exposes up to the latest 200 deduplicated real user turns
// for both managed and unmanaged Claude/Codex terminals, with strong ETag / 304
// conditional caching and without leaking raw transcript paths.
func (s *Server) terminalUserTurns(w http.ResponseWriter, r *http.Request) {
	expected := r.URL.Query().Get("session")
	id := r.PathValue("id")
	origin, path, err := s.chatReadSidecarSourceContext(r.Context(), id, expected)
	if err != nil {
		fail(w, err)
		return
	}
	if expected != "" && expected != origin.Session {
		apierr.WriteBody(w, http.StatusConflict, apierr.Body{Error: errWakeOrigin.Error(), Code: "session_changed"})
		return
	}
	if !origin.Valid() || path == "" {
		writeConditionalJSON(w, r, map[string]any{"waiting": "正在等待当前 CLI 的原生会话记录", "userTurns": []sessions.ChatUserTurn{}})
		return
	}
	transcriptBefore := statStamp(path)
	autoPath := ""
	var autoBefore fileStamp
	if origin.Run != "" {
		if dir, derr := store.Dir(origin.Run); derr == nil {
			autoPath = filepath.Join(dir, store.AutoInputsFile)
			autoBefore = statStamp(autoPath)
		}
	}
	if body, etag, ok := s.userTurns.get(origin, path, transcriptBefore, autoBefore); ok {
		writeConditionalJSONBytes(w, r, body, etag)
		return
	}
	if err := waitChatStamps(r.Context(), transcriptBefore, autoBefore); err != nil {
		fail(w, err)
		return
	}
	turns, size, err := chatReadUserTurns(r.Context(), origin.Engine, path)
	if errors.Is(err, os.ErrNotExist) {
		writeConditionalJSON(w, r, map[string]any{"waiting": "正在等待 CLI 写入原生记录", "userTurns": []sessions.ChatUserTurn{}})
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	if turns == nil {
		turns = []sessions.ChatUserTurn{}
	}
	var autoErr error
	if origin.Run != "" && len(turns) > 0 {
		var inputs []model.AutoInput
		inputs, autoErr = store.ReadAutoInputs(origin.Run)
		if autoErr == nil && len(inputs) > 0 {
			entries := make([]model.Entry, len(turns))
			for i, t := range turns {
				entries[i] = model.Entry{NativeID: t.NativeID, Text: t.Text}
				if t.At != "" {
					if parsed, perr := time.Parse(time.RFC3339Nano, t.At); perr == nil {
						entries[i].Time = parsed
					}
				}
			}
			marked := model.MarkAutoTurns(entries, inputs)
			for i, e := range marked {
				if e.Auto != nil {
					turns[i].By = "argo"
					turns[i].Reason = e.Auto.Reason
					turns[i].Error = e.Auto.Error
				}
			}
		}
	}
	source := sessionSourceOf(origin.Engine, providers.Binding{SessionID: origin.Session, Transcript: path})
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(map[string]any{
		"identity":  origin,
		"source":    source,
		"size":      size,
		"userTurns": turns,
	}); err != nil {
		fail(w, err)
		return
	}
	b := buf.Bytes()
	etag := formatStrongETag(sha256.Sum256(b))
	if r.Context().Err() == nil && autoErr == nil && transcriptBefore.ok && (origin.Run == "" || autoPath != "") {
		transcriptAfter := statStamp(path)
		var autoAfter fileStamp
		if autoPath != "" {
			autoAfter = statStamp(autoPath)
		}
		if transcriptAfter == transcriptBefore && autoAfter == autoBefore {
			s.userTurns.put(origin, path, transcriptBefore, autoBefore, b, etag)
		}
	}
	writeConditionalJSONBytes(w, r, b, etag)
}

// Only validated embedded images have a transcript-only lifetime. Referenced
// files must go through the record, scope and file checks on every request.
type chatImageKey struct {
	origin                     terminalAgentIdentity
	terminal, transcript, item string
	offset                     int64
	index                      int
	stamp                      providers.TranscriptStamp
}

type chatImageTag struct {
	mime, etag string
}

const maxChatImageTags = 64

type chatImageCache struct {
	mu   sync.RWMutex
	tags map[chatImageKey]chatImageTag
	hits atomic.Uint64
	puts atomic.Uint64
}

// chatImages retains only embedded image validators, never the image data.
var chatImages chatImageCache

func (c *chatImageCache) match(key chatImageKey, etag string) (chatImageTag, bool) {
	if etag == "" {
		return chatImageTag{}, false
	}
	key.origin.Started = key.origin.Started.UTC().Round(0)
	c.mu.RLock()
	tag, ok := c.tags[key]
	c.mu.RUnlock()
	// Leave ETag lists to the full ServeContent path.
	if ok && (etag == "*" || strings.TrimPrefix(etag, "W/") == tag.etag) {
		c.hits.Add(1)
		return tag, true
	}
	return chatImageTag{}, false
}

func (c *chatImageCache) put(key chatImageKey, opened providers.TranscriptStamp, tag chatImageTag) {
	// Both path snapshots and the descriptor that supplied the record must agree,
	// and the stamp must already be older than the current filesystem clock tick.
	if key.stamp.Size == 0 || !key.stamp.Stable() || opened != key.stamp || chatImageStamp(key.transcript) != opened {
		return
	}
	// Do not retain an entire request URL through its path or query substrings.
	if len(key.terminal)+len(key.item) > 1024 {
		return
	}
	key.origin.Started = key.origin.Started.UTC().Round(0)
	key.terminal = strings.Clone(key.terminal)
	key.transcript = strings.Clone(key.transcript)
	key.item = strings.Clone(key.item)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tags == nil {
		c.tags = make(map[chatImageKey]chatImageTag)
	}
	if _, exists := c.tags[key]; !exists && len(c.tags) >= maxChatImageTags {
		for old := range c.tags {
			delete(c.tags, old)
			break
		}
	}
	c.tags[key] = tag
	c.puts.Add(1)
}

func (c *chatImageCache) clear() {
	c.mu.Lock()
	clear(c.tags)
	c.mu.Unlock()
}

func (c *chatImageCache) size() int {
	c.mu.RLock()
	n := len(c.tags)
	c.mu.RUnlock()
	return n
}

func chatImageStamp(path string) providers.TranscriptStamp {
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
		return providers.StampTranscript(info)
	}
	return providers.TranscriptStamp{}
}

func (tag chatImageTag) serve(w http.ResponseWriter, r *http.Request, data []byte) {
	if r.Context().Err() != nil {
		return
	}
	w.Header().Set("Content-Type", tag.mime)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", "inline")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Header().Set("ETag", tag.etag)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
}

// terminalChatImage serves either an embedded native base64 image block (Mode A:
// offset + item + index) or a local image file genuinely referenced by that
// exact transcript record (Mode B: offset + path).
func (s *Server) terminalChatImage(w http.ResponseWriter, r *http.Request) {
	if r.Context().Err() != nil {
		return
	}
	query := r.URL.Query()
	origin, transcriptPath, err := s.chatReadSidecarSourceContext(r.Context(), r.PathValue("id"), query.Get("session"))
	if err != nil {
		fail(w, err)
		return
	}
	s.serveChatImage(w, r, query, origin, transcriptPath)
}

func (s *Server) serveChatImage(w http.ResponseWriter, r *http.Request, query url.Values, origin terminalAgentIdentity, transcriptPath string) {
	if r.Context().Err() != nil {
		return
	}
	if expected := query.Get("session"); expected != "" && expected != origin.Session {
		apierr.WriteBody(w, http.StatusConflict, apierr.Body{Error: errWakeOrigin.Error(), Code: "session_changed"})
		return
	}
	if !origin.Valid() || transcriptPath == "" {
		writeError(w, http.StatusNotFound, errors.New("当前终端没有已绑定的原生会话记录"))
		return
	}
	offsetStr := query.Get("offset")
	if offsetStr == "" {
		fail(w, invalid("缺少 offset 参数"))
		return
	}
	offset, err := strconv.ParseInt(offsetStr, 10, 64)
	if err != nil || offset < 0 {
		fail(w, invalid("offset 必须是非负整数"))
		return
	}

	pathParam := query.Get("path")
	itemParam := query.Get("item")
	indexParam := query.Get("index")
	modeA := itemParam != "" || indexParam != ""
	modeB := pathParam != ""
	if modeA == modeB {
		fail(w, invalid("必须提供 item+index 或 path 中的一种参数"))
		return
	}
	ctx := r.Context()
	var imgIndex int
	var key chatImageKey
	if modeA {
		if itemParam == "" || indexParam == "" {
			fail(w, invalid("item 和 index 参数必须同时提供"))
			return
		}
		imgIndex, err = strconv.Atoi(indexParam)
		if err != nil || imgIndex < 0 {
			fail(w, invalid("index 必须是非负整数"))
			return
		}
		// A same-size edit in the current filesystem clock tick can keep
		// both timestamps. Reuse only stable versions and wait on a fresh miss.
		if stamp := chatImageStamp(transcriptPath); stamp.Size > 0 {
			originKey := origin
			originKey.Started = originKey.Started.UTC().Round(0)
			key = chatImageKey{origin: originKey, terminal: r.PathValue("id"), transcript: transcriptPath,
				item: itemParam, offset: offset, index: imgIndex, stamp: stamp}
			if stamp.Stable() {
				if tag, ok := chatImages.match(key, r.Header.Get("If-None-Match")); ok {
					// A known match needs no body. ServeContent still applies
					// If-Match precedence and strips representation headers.
					tag.serve(w, r, nil)
					return
				}
			} else if err := stamp.WaitStable(ctx); err != nil {
				return
			}
		}
	} else {
		if !filepath.IsAbs(pathParam) || strings.ContainsRune(pathParam, 0) || !utf8.ValidString(pathParam) {
			fail(w, invalid("path 必须是有效的绝对路径"))
			return
		}
	}

	line, opened, err := sessions.ReadRecordAt(ctx, transcriptPath, offset, maxChatImageRecordBytes)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		switch {
		case errors.Is(err, sessions.ErrBadCursor):
			apierr.WriteBody(w, http.StatusConflict, apierr.Body{Error: err.Error(), Code: "bad_cursor"})
		case errors.Is(err, sessions.ErrRecordTooLarge):
			writeError(w, http.StatusRequestEntityTooLarge, err)
		case errors.Is(err, os.ErrNotExist):
			writeError(w, http.StatusNotFound, err)
		default:
			fail(w, err)
		}
		return
	}
	record, err := sessions.DecodeChatRecord(line)
	if err != nil {
		writeError(w, http.StatusNotFound, errors.New("会话记录不包含有效图片"))
		return
	}

	if ctx.Err() != nil {
		return
	}
	if modeA {
		mimeType, data, ok := providers.ExtractChatImage(origin.Engine, record, offset, itemParam, imgIndex)
		if !ok || len(data) == 0 {
			writeError(w, http.StatusNotFound, errors.New("未找到对应图片"))
			return
		}
		if mimeType == "" || mimeType == "image/svg+xml" {
			writeError(w, http.StatusUnsupportedMediaType, errors.New("不是支持的栅格图片类型"))
			return
		}
		tag := chatImageTag{mimeType, formatStrongETag(sha256.Sum256(data))}
		if ctx.Err() != nil {
			return
		}
		chatImages.put(key, opened, tag)
		tag.serve(w, r, data)
		return
	}

	info, err := s.PTY.GetContext(ctx, r.PathValue("id"))
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	s.serveReferencedChatImage(w, r, info, origin.Engine, record, pathParam)
}

func (s *Server) serveReferencedChatImage(w http.ResponseWriter, r *http.Request, info ptyd.Info, engine string, record map[string]any, pathParam string) {
	var verifiedCand string
	var aliasRoots []string
	scope, err := s.artifactScope(info, func(real string) (bool, error) {
		return sameNoSymlinkPath(verifiedCand, real, aliasRoots), nil
	})
	if err != nil {
		artifact.RespondError(w, err)
		return
	}
	aliasRoots = trustedAliasRoots(scope)
	recordCwd := providers.ChatRecordCWD(engine, record)
	var ok bool
	verifiedCand, ok = verifyChatRecordImagePath(engine, record, recordCwd, pathParam, aliasRoots)
	if !ok {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		apierr.Write(w, http.StatusForbidden, artifact.ErrForbidden)
		return
	}
	f, err := artifact.Read(verifiedCand, scope, true)
	if r.Context().Err() != nil {
		return
	}
	if err != nil {
		if !errors.Is(err, artifact.ErrForbidden) {
			if real, rerr := filepath.EvalSymlinks(verifiedCand); rerr == nil && !sameNoSymlinkPath(verifiedCand, real, aliasRoots) {
				artifact.RespondError(w, artifact.ErrForbidden)
				return
			}
		}
		artifact.RespondError(w, err)
		return
	}
	if !sameNoSymlinkPath(verifiedCand, f.Path, aliasRoots) {
		artifact.RespondError(w, artifact.ErrForbidden)
		return
	}
	w.Header().Set("Content-Type", f.Type)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": f.Name}))
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("ETag", f.ETag)
	if f.Type == "image/svg+xml" || f.Type == "text/html; charset=utf-8" {
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	}
	http.ServeContent(w, r, f.Name, time.Time{}, bytes.NewReader(f.Data))
}

func (s *Server) artifactScope(info ptyd.Info, recent func(string) (bool, error)) (artifact.Scope, error) {
	info = s.resolveExternalTerminal(info, "")
	if info.WS != "" && s.WS != nil {
		ws, err := s.WS.Get(info.WS)
		if err != nil {
			return artifact.Scope{}, err
		}
		return artifact.NewScope(ws, &info, recent)
	}
	scope := artifact.Scope{Recent: recent}
	if len(info.Agent) > 0 {
		scope.CWD = info.CWD
	}
	return scope, nil
}

// trustedAliasRoots collects trusted root directories whose OS-level symlink
// prefix (such as macOS /tmp -> /private/tmp or symlinked XDG_STATE_HOME/$HOME)
// may alias a path without permitting any symlink component below the root.
func trustedAliasRoots(scope artifact.Scope) []string {
	var roots []string
	seen := map[string]bool{}
	add := func(r string) {
		if r == "" || !filepath.IsAbs(r) {
			return
		}
		clean := filepath.Clean(r)
		if !seen[clean] {
			seen[clean] = true
			roots = append(roots, clean)
		}
	}
	for _, r := range scope.Roots {
		add(r)
	}
	add(scope.CWD)
	add("/tmp")
	add(os.Getenv("XDG_RUNTIME_DIR"))
	if uploads, err := paths.UploadsDir(); err == nil {
		add(uploads)
	}
	if home, err := os.UserHomeDir(); err == nil {
		add(home)
	}
	return roots
}

// rootCanonicalForms maps p under each trusted root to filepath.Join(EvalSymlinks(root), rel)
// without resolving any symlink components below the root.
func rootCanonicalForms(p string, trustedRoots []string) []string {
	clean := filepath.Clean(p)
	forms := []string{clean}
	seen := map[string]bool{clean: true}
	for _, rawRoot := range trustedRoots {
		if rawRoot == "" || !filepath.IsAbs(rawRoot) {
			continue
		}
		rel, err := filepath.Rel(rawRoot, clean)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		canonRoot, err := filepath.EvalSymlinks(rawRoot)
		if err != nil {
			continue
		}
		mapped := filepath.Join(canonRoot, rel)
		if !seen[mapped] {
			seen[mapped] = true
			forms = append(forms, mapped)
		}
	}
	return forms
}

// sameNoSymlinkPath reports whether rawPath resolves to canonical real with
// zero symlink components below any trusted root (neither intermediate
// directory symlinks nor leaf symlinks).
func sameNoSymlinkPath(rawPath, real string, trustedRoots []string) bool {
	if rawPath == "" || real == "" {
		return false
	}
	return slices.Contains(rootCanonicalForms(rawPath, trustedRoots), filepath.Clean(real))
}

var (
	chatAttachedImagesRe = regexp.MustCompile(`(?s)<attached_images>(.*?)</attached_images>`)
	chatBlockedSchemeRe  = regexp.MustCompile(`(?i)\b[a-z][\w+.-]*://[^\s"'` + "`" + `]+|\b(?:data|javascript):[^\s"'` + "`" + `]+|//[^\s"'` + "`" + `]+`)
	chatQuotedImageRe    = regexp.MustCompile(`(?i)["'` + "`" + `]([^"'` + "`" + `\r\n]+\.(?:png|jpe?g|gif|webp|svg))["'` + "`" + `]`)
	chatPlainImageRe     = regexp.MustCompile(`(?i)([~/.\p{L}\p{N}_+@-]+\.(?:png|jpe?g|gif|webp|svg))(?::\d+(?::\d+)?)?`)
	chatMarkdownDestRe   = regexp.MustCompile(`!?\[(?:\\.|[^\]\\])*\]\([ \t]*(?:<([^>\r\n]+)>|((?:[^\s()\r\n]|\([^\s()\r\n]*\))+))(?:[ \t]+"[^"\r\n]*")?[ \t]*\)`)
	chatRemoteSchemeRe   = regexp.MustCompile(`(?i)^[a-z][\w+.-]*:`)
)

func isImagePathTool(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if i := strings.LastIndex(lower, "."); i >= 0 {
		lower = lower[i+1:]
	}
	return lower == "read" || lower == "read_file" || lower == "readfile" ||
		lower == "view_image" || lower == "imageview" ||
		strings.HasSuffix(lower, "__view_image")
}

// verifyChatRecordImagePath reports whether requestedPath is genuinely
// referenced by this exact transcript record (and returns the matched clean
// candidate path from the record).
func verifyChatRecordImagePath(engine string, record map[string]any, recordCwd, requestedPath string, trustedRoots []string) (string, bool) {
	items := providers.ChatRecord(engine, record)
	if len(items) == 0 {
		return "", false
	}
	home, _ := os.UserHomeDir()
	candidates := map[string]bool{}
	var order []string
	add := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" || strings.ContainsRune(raw, 0) || !utf8.ValidString(raw) {
			return
		}
		raw = strings.TrimPrefix(raw, "@")
		if strings.HasPrefix(raw, "//") {
			return
		}
		if chatRemoteSchemeRe.MatchString(raw) {
			u, err := url.Parse(raw)
			if err != nil || !strings.EqualFold(u.Scheme, "file") || u.Opaque != "" || u.User != nil ||
				(u.Host != "" && !strings.EqualFold(u.Host, "localhost")) || strings.HasPrefix(u.Path, "//") ||
				u.RawQuery != "" || u.Fragment != "" {
				return
			}
			raw = u.Path
		}
		if strings.HasPrefix(raw, "~/") {
			if home == "" {
				return
			}
			raw = filepath.Join(home, raw[2:])
		}
		if !filepath.IsAbs(raw) {
			if recordCwd == "" || !filepath.IsAbs(recordCwd) {
				return
			}
			raw = filepath.Join(recordCwd, raw)
		}
		clean := filepath.Clean(raw)
		if !filepath.IsAbs(clean) || len(clean) > 4096 || strings.ContainsRune(clean, utf8.RuneError) || strings.IndexFunc(clean, unicode.IsControl) >= 0 {
			return
		}
		if !candidates[clean] {
			candidates[clean] = true
			order = append(order, clean)
		}
	}

	scanText := func(text string) {
		if text == "" {
			return
		}
		for _, p := range sessions.AllChatFileReferencePaths(text) {
			add(p)
		}
		for _, m := range chatAttachedImagesRe.FindAllStringSubmatch(text, -1) {
			for line := range strings.Lines(m[1]) {
				v := strings.TrimSpace(line)
				if len(v) >= 5 && strings.EqualFold(v[:5], "path:") {
					v = strings.TrimSpace(v[5:])
				}
				v = strings.TrimPrefix(v, "@")
				if strings.HasPrefix(v, `"`) && strings.HasSuffix(v, `"`) && len(v) >= 2 {
					var decoded string
					if json.Unmarshal([]byte(v), &decoded) == nil {
						v = decoded
					}
				} else if strings.HasPrefix(v, `'`) && strings.HasSuffix(v, `'`) && len(v) >= 2 {
					v = v[1 : len(v)-1]
				}
				add(v)
			}
		}
		for _, m := range chatMarkdownDestRe.FindAllStringSubmatch(text, -1) {
			dest := m[1]
			if dest == "" {
				dest = m[2]
			}
			if dest == "" || strings.ContainsAny(dest, "?#") || strings.HasPrefix(dest, "//") {
				continue
			}
			if !chatRemoteSchemeRe.MatchString(dest) {
				if unescaped, err := url.PathUnescape(dest); err == nil {
					dest = unescaped
				}
			}
			add(dest)
		}
		blocked := chatBlockedSchemeRe.FindAllStringIndex(text, -1)
		overlaps := func(start, end int) bool {
			for _, b := range blocked {
				if start < b[1] && end > b[0] {
					return true
				}
			}
			return false
		}
		for _, loc := range chatQuotedImageRe.FindAllStringSubmatchIndex(text, -1) {
			if !overlaps(loc[2], loc[3]) {
				add(text[loc[2]:loc[3]])
			}
		}
		for _, loc := range chatPlainImageRe.FindAllStringSubmatchIndex(text, -1) {
			if overlaps(loc[0], loc[1]) {
				continue
			}
			if loc[1] < len(text) {
				r, _ := utf8.DecodeRuneInString(text[loc[1]:])
				if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '.' {
					continue
				}
			}
			add(text[loc[2]:loc[3]])
		}
	}

	for _, it := range items {
		for _, img := range it.Images {
			if img.Path != "" {
				add(img.Path)
			}
		}
		if it.Type == "tool" && isImagePathTool(it.Name) {
			var input map[string]any
			if json.Unmarshal([]byte(it.Text), &input) == nil {
				for _, key := range []string{"file_path", "path", "image_path", "file"} {
					if v, ok := input[key].(string); ok {
						add(v)
					}
				}
				if list, ok := input["paths"].([]any); ok {
					for _, elem := range list {
						if v, ok := elem.(string); ok {
							add(v)
						}
					}
				}
			}
		}
		scanText(it.Text)
		if it.Output != "" {
			scanText(it.Output)
		}
	}

	reqClean := filepath.Clean(requestedPath)
	if candidates[reqClean] {
		return reqClean, true
	}
	// Handle OS-level trusted root symlinks (e.g. macOS /tmp -> /private/tmp,
	// symlinked XDG_STATE_HOME, or symlinked $HOME) without resolving any
	// symlink components below those trusted roots.
	reqForms := rootCanonicalForms(reqClean, trustedRoots)
	for _, cand := range order {
		for _, cf := range rootCanonicalForms(cand, trustedRoots) {
			if slices.Contains(reqForms, cf) {
				return cand, true
			}
		}
	}
	return "", false
}
