package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/control"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/sessions"
	"loom/internal/testisolate"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

func hostedExpected(t *testing.T, engine, sid, file string, pid int) map[string]any {
	t.Helper()
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	stat := info.Sys().(*syscall.Stat_t)
	start := procid.Start(pid)
	started, ok := procid.Started(start)
	if !ok {
		t.Fatal("private CLI has no stable start identity")
	}
	return map[string]any{"origin": terminalAgentIdentity{Engine: engine, Session: sid, PID: pid, Start: start, Started: started.UTC()}, "native": fmt.Sprintf("%d:%d", stat.Dev, stat.Ino)}
}

func (f *hostedFixture) sendBody(t *testing.T, text, source string) map[string]any {
	t.Helper()
	return map[string]any{"text": text, "source": source, "expected": hostedExpected(t, f.engine, f.sid, f.transcript, f.pid)}
}

// Use the actual index, receipt store and HTTP handlers without a listener
// or a process scan. All invalid destinations fail at record selection.
func TestHostedWakesBySource(t *testing.T) {
	s, home := newVaultBodyCacheServer(t)
	f := hostedFixture{engine: "codex", sid: "11111111-2222-4333-8444-" + queueID(), root: t.TempDir()}
	ws, err := workspacetest.Create(s.WS, "hosted", []workspace.Root{{Path: f.root}})
	if err != nil {
		t.Fatal(err)
	}
	f.ws = ws.ID
	s.external = &externalWatch{s: s}
	s.agents = &agentHub{}
	s.wakes, err = openTerminalWakes(s)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.wakes.untext)
	now := time.Now().UTC()
	key := externalRun(f.engine, f.sid)
	var rows []sessions.External
	makeCopy := func(dir string, pid int) (terminalAgentIdentity, deliveryDestination) {
		t.Helper()
		f.transcript = filepath.Join(dir, "sessions", "rollout-"+f.sid+".jsonl")
		f.recordDone(t)
		s.sessions.AddHome(f.engine, dir)
		row := sessions.External{Engine: f.engine, ID: f.sid, Home: dir, Transcript: f.transcript, CWD: f.root}
		rows = append(rows, row)
		record, _ := row.RecordCandidate()
		origin := terminalAgentIdentity{Engine: f.engine, Session: f.sid, PID: pid, Started: now, Start: "fixture"}
		return origin, deliveryDestination{Kind: "tmux", WS: ws.ID, Native: nativeSource(f.transcript), SessionSource: sessions.SessionSource(record)}
	}
	a, destA := makeCopy(filepath.Join(home, ".codex"), 101)
	_, destB := makeCopy(filepath.Join(home, "other", ".codex"), os.Getpid())
	expected := hostedExpected(t, f.engine, f.sid, f.transcript, os.Getpid())
	b := expected["origin"].(terminalAgentIdentity)
	add := func(origin terminalAgentIdentity, dest deliveryDestination, message string) terminalWake {
		t.Helper()
		it, err := s.wakes.addDestination(key, origin, message, "wake", now.Add(time.Hour), dest)
		if err != nil {
			t.Fatal(err)
		}
		return it
	}
	legacy := destA
	legacy.SessionSource = ""
	add(a, legacy, "legacy A")
	for i := 1; i < agentPendingMax; i++ {
		add(a, destA, "private A")
	}
	if _, err := s.wakes.addDestination(key, a, "full", "wake", now.Add(time.Hour), destA); err == nil {
		t.Fatal("same source exceeded its pending limit")
	}
	wake := add(b, destB, "private B")
	s.wakes.reload()
	stored := s.wakes.list(key)
	if len(stored) != agentPendingMax+1 || stored[agentPendingMax].Destination != destB {
		t.Fatalf("wrong destinations after reload: %+v", stored)
	}
	target := s.deliveryTarget(stored[agentPendingMax]).(hostedDeliveryTarget)
	if _, err := s.deliveryTarget(stored[0]).(hostedDeliveryTarget).rebind(); !errors.As(err, new(*sessions.AmbiguousError)) {
		t.Fatalf("legacy receipt with two sources: %v", err)
	}
	stale := target
	stale.destination.SessionSource = "stale"
	if _, err := stale.rebind(); !errors.Is(err, sessions.ErrSourceChanged) {
		t.Fatalf("stale source selected a replacement: %v", err)
	}
	view := s.externalView(sessions.ExternalReport{Sessions: rows}, ws, "")
	for i, count := range []int{agentPendingMax, 1} {
		if v := view.Sessions[i].Scheduled; v == nil || v.Count != count {
			t.Fatalf("scheduled count for row %d: %+v", i, v)
		}
	}
	live := rows[1]
	live.Live, live.PID, live.ProcessStart = true, b.PID, b.Start
	current := func() externalSessionView {
		return s.externalView(sessions.ExternalReport{Sessions: []sessions.External{live}}, ws, "").Sessions[0]
	}
	if v := current(); v.Scheduled == nil || v.Scheduled.Count != 1 {
		t.Fatal("missing current CLI's wake")
	}
	live.PID++
	if v := current(); v.Expected == nil || v.Scheduled != nil {
		t.Error("replacement CLI inherited a pending wake")
	}
	request := func(method, source string, peer *hostedCaller) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, f.endpoint("wakes")+"&source="+source, nil)
		req.SetPathValue("id", f.sid)
		if peer != nil {
			req = req.WithContext(context.WithValue(req.Context(), cliCallerKey{}, cliCaller{Agent: true, External: peer}))
		}
		w := httptest.NewRecorder()
		if method == "DELETE" {
			req.SetPathValue("wake", wake.ID)
			s.cancelHostedWake(w, req)
		} else {
			s.hostedWakes(w, req)
		}
		return w
	}
	peer := &hostedCaller{Engine: b.Engine, Session: f.sid, Workspace: f.ws, Source: destB.SessionSource}
	for _, tc := range []struct {
		source       string
		caller       *hostedCaller
		status       int
		want, absent string
	}{
		{"", nil, 409, "session_ambiguous", "private"},
		{destA.SessionSource, nil, 200, "legacy A", "private B"},
		{destB.SessionSource, nil, 200, "private B", "private A"},
		{"", peer, 200, "private B", "private A"},
		{destA.SessionSource, peer, 409, "调用进程", "private A"},
	} {
		w := request("GET", tc.source, tc.caller)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.want) || strings.Contains(w.Body.String(), tc.absent) {
			t.Fatalf("list wakes: %d %s", w.Code, w.Body)
		}
	}
	if w := request("DELETE", destA.SessionSource, nil); w.Code != 404 {
		t.Fatalf("cross-home cancel: %d %s", w.Code, w.Body)
	}
	sibling, err := s.WS.Create("sibling", ws.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	f.ws = sibling.ID
	sameRecord := destA
	sameRecord.WS = sibling.ID
	if _, err := s.wakes.addDestination(key, a, "full", "wake", now.Add(time.Hour), sameRecord); err == nil {
		t.Fatal("second workspace reset the source's pending limit")
	}
	if w := request("GET", destB.SessionSource, nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"items":[]`) {
		t.Errorf("cross-workspace receipts: %d %s", w.Code, w.Body)
	}
	if s.externalView(sessions.ExternalReport{Sessions: rows}, sibling, "").Sessions[1].Scheduled != nil {
		t.Error("another workspace displayed a pending wake")
	}
	if w := request("DELETE", destB.SessionSource, nil); w.Code != 404 {
		t.Errorf("cross-workspace cancel: %d", w.Code)
	}
	f.ws = ws.ID
	// Even a discarded send stores its text. Never record B's message in A.
	body, err := json.Marshal(map[string]any{"text": "for B", "expected": expected})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", f.endpoint("send")+"&source="+destA.SessionSource, strings.NewReader(string(body)))
	req.SetPathValue("id", f.sid)
	rejected := httptest.NewRecorder()
	s.sendHostedSession(rejected, req)
	if rejected.Code != http.StatusConflict || len(s.wakes.list(key)) != len(stored) {
		t.Errorf("stale send recorded against A: %d %s", rejected.Code, rejected.Body)
	}
	local := httptest.NewRequest("GET", "/api/terminals/other/wakes", nil)
	local.SetPathValue("id", key)
	w := httptest.NewRecorder()
	s.getTerminalWakes(w, local)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"items":[]`) {
		t.Fatalf("local terminal returned hosted receipts: %d %s", w.Code, w.Body)
	}
	if w := request("DELETE", destB.SessionSource, nil); w.Code != 200 {
		t.Fatalf("cancel after process exit: %d %s", w.Code, w.Body)
	}

	// A failed turn in B must not discard A's retry, or vice versa.
	lead := model.Agent{Status: model.Failed, StatusAt: now, Upstream: true}
	native := &unmanagedNative{Snap: &model.Snapshot{Agents: []model.Agent{lead}}}
	for _, it := range []terminalWake{{Origin: a, Destination: destA}, {Origin: b, Destination: destB}, {Origin: a, Destination: destA}} {
		u := &terminalUnmanaged{identity: it.Origin, State: "error"}
		if err := s.wakes.observeContinueAt(ptyd.Info{ID: key, Alive: true}, u, native, now, it.Destination); err != nil {
			t.Fatal(err)
		}
	}
	retries := s.wakes.list(key)[len(stored):]
	if len(retries) != 2 || retries[0].Destination != destA || retries[1].Destination != destB || retries[0].Status != "pending" || retries[1].Status != "pending" {
		t.Fatalf("retries crossed sources: %+v", retries)
	}

	bound := providers.ManualSession{Engine: f.engine, ID: f.sid, Transcript: rows[1].Transcript}
	if !destB.binds(bound) {
		t.Fatal("selected CLI record was rejected")
	}
	if err := os.Rename(bound.Transcript, bound.Transcript+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(rows[0].Transcript, bound.Transcript); err != nil {
		t.Fatal(err)
	}
	if destA.binds(bound) || destB.binds(bound) {
		t.Fatal("a hard link is neither the selected home A nor the original file B")
	}
	if row, err := target.rebind(); row.Transcript != bound.Transcript || !errors.Is(err, errWakeOrigin) {
		t.Fatalf("rebind of replaced record: got %q, err=%v", row.Transcript, err)
	}
}

func TestHostedRetryRetentionBySource(t *testing.T) {
	now := time.Now().UTC()
	key := externalRun("codex", "same-id")
	var items []terminalWake
	for _, dest := range []deliveryDestination{
		{Kind: "tmux", Native: "1:10"}, // legacy receipt
		{Kind: "tmux", Native: "1:11", SessionSource: "other"},
	} {
		items = append(items,
			terminalWake{Terminal: key, Destination: dest, Source: terminalContinueSource, Status: "cancelled", FinishedAt: now.Add(-time.Hour)},
			terminalWake{Terminal: key, Destination: dest, Source: "wake", Status: "delivered", FinishedAt: now.Add(-queueSettle / 2)},
		)
	}
	for i := 0; i < terminalWakeHistoryMax; i++ {
		items = append(items, terminalWake{Source: "wake", Status: "cancelled", FinishedAt: now})
	}
	got := retainTerminalWakes(items, now)
	if len(got) != terminalWakeHistoryMax || !slices.Equal(got[:4], items[:4]) {
		t.Fatal("history pressure erased one home's retry budget or submit cooldown")
	}
}

func TestHostedDeliveryBindsClickedSource(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newHostedFixture(t, "codex")
	otherHome := filepath.Join(f.e.home, "foreign")
	otherFile := filepath.Join(otherHome, ".codex", "sessions", "2026", "11", "11", "rollout-"+f.sid+".jsonl")
	b, err := os.ReadFile(f.transcript)
	if err != nil {
		t.Fatal(err)
	}
	write(t, otherFile, string(b))
	otherLog, otherMode, otherPID := filepath.Join(otherHome, "input.raw"), filepath.Join(otherHome, "mode"), filepath.Join(otherHome, "pid")
	write(t, otherLog, "")
	write(t, otherMode, "idle")
	cli := filepath.Join(f.e.home, "bin", "codex")
	command := "exec env " + shellQuote([]string{"HOME=" + otherHome, "CODEX_HOME=" + filepath.Join(otherHome, ".codex"), cli, "codex", f.sid, otherFile, otherMode, otherLog, otherPID})
	if b, err := f.tmux("-S", f.socket, "new-window", "-d", "-t", "private-hosted", "-c", f.root, command).CombinedOutput(); err != nil {
		t.Fatalf("private foreign CLI: %s %v", b, err)
	}
	waitFile(t, otherPID)
	b, err = os.ReadFile(otherPID)
	if err != nil {
		t.Fatal(err)
	}
	copyPID, err := strconv.Atoi(string(b))
	if err != nil {
		t.Fatal(err)
	}
	var lastList externalList
	t.Cleanup(func() {
		if t.Failed() {
			for _, row := range lastList.Sessions {
				if row.ID == f.sid && row.Engine == f.engine {
					t.Logf("sidebar A=%d B=%d: %+v", f.pid, copyPID, row)
				}
			}
			for _, pid := range []int{copyPID, f.pid} {
				p, _ := procid.Stat(pid)
				bound, ok := providers.BindManualSession("codex", []providers.ForegroundProcess{{PID: pid, PPID: p.PPID, Start: p.Start, Name: p.Name, Argv: procid.Args(pid)}})
				t.Logf("binding %d: %+v %v process=%+v", pid, bound, ok, p)
			}
		}
	})
	eventually(t, "sidebar exposes each live copy with its own identity", func() bool {
		var listed externalList
		f.e.api("GET", "/api/sessions/external?ws="+f.ws, nil, &listed)
		lastList = listed
		found := map[int]bool{}
		for _, row := range listed.Sessions {
			if row.ID == f.sid && row.Engine == f.engine && row.Live {
				file := map[int]string{f.pid: f.transcript, copyPID: otherFile}[row.PID]
				found[row.PID] = file != "" && row.Delivery == "tmux" && row.Expected != nil &&
					row.Expected.Origin.PID == row.PID && row.Expected.Origin.Start == procid.Start(row.PID) &&
					row.Expected.Native == nativeSource(file) && row.Source == sessionSourceOf(f.engine, providers.Binding{SessionID: f.sid, Transcript: file})
			}
		}
		return found[copyPID] && found[f.pid]
	})
	eventually(t, "indexed A is ready to receive", func() bool {
		sess, origin, d, err := f.e.s.hostedSession(f.ws, f.engine, f.sid)
		if err != nil || sess.Transcript != f.transcript || origin.PID != f.pid {
			return false
		}
		screen, err := (hostedDeliveryTarget{f.e.s, d, origin}).verify()
		return err == nil && providers.ComposerIdle(f.engine, screen.Lines, screen.CursorX, screen.CursorY)
	})
	w := f.e.do("POST", f.endpoint("send"), map[string]any{"text": "给 B 的中文\n(不可错投 A)", "expected": hostedExpected(t, f.engine, f.sid, otherFile, copyPID)}, bearer)
	if w.Code != http.StatusConflict {
		t.Fatalf("clicked foreign B must not retarget A: %d %s", w.Code, w.Body.String())
	}
	for _, file := range []string{f.log, otherLog} {
		b, err := os.ReadFile(file)
		if err != nil || len(b) != 0 {
			t.Fatalf("source mismatch wrote input: %q %v", b, err)
		}
	}
	if !strings.Contains(w.Body.String(), "身份") && !strings.Contains(w.Body.String(), "来源") {
		t.Fatalf("source mismatch needs an explicit explanation: %s", w.Body.String())
	}
	f.e.s.sessions.AddHome(f.engine, filepath.Join(otherHome, ".codex"))
	sourceB := sessions.SessionSource(sessions.Session{Engine: f.engine, ID: f.sid, Home: filepath.Join(otherHome, ".codex"), Transcript: otherFile})
	expectedB := hostedExpected(t, f.engine, f.sid, otherFile, copyPID)
	t.Run("explicit-source", func(t *testing.T) {
		const text = "只发送给 B"
		w := f.e.do("POST", f.endpoint("send")+"&source="+sourceB, map[string]any{"text": text, "expected": expectedB}, bearer)
		if w.Code != http.StatusOK {
			t.Fatalf("selected source send: %d %s", w.Code, w.Body.String())
		}
		waitWakeText(t, otherLog, pasteStart+text+pasteEnd+"\r")
		assertWakeAbsent(t, f.log, text)
	})
	t.Run("bound-peer", func(t *testing.T) {
		caller := f.e.s.externalPeer(copyPID)
		if caller == nil || caller.Expected.Origin.PID != copyPID || caller.Expected.Native != nativeSource(otherFile) {
			t.Fatalf("same-ID peer bound to wrong source: %+v", caller)
		}
	})
	t.Run("scheduled-source-after-reload", func(t *testing.T) {
		const text = "定时发送给 B"
		at := time.Now().Add(time.Hour)
		w := f.e.do("POST", f.endpoint("wakes")+"&source="+sourceB, map[string]any{"text": text, "notBefore": at, "expected": expectedB}, bearer)
		if w.Code != http.StatusOK {
			t.Fatalf("selected source schedule: %d %s", w.Code, w.Body.String())
		}
		f.e.s.wakes.reload()
		f.e.s.wakes.deliverDue(at)
		waitWakeText(t, otherLog, pasteStart+"[Argo 定时] "+text+pasteEnd+"\r")
		assertWakeAbsent(t, f.log, text)
	})
	// The automatic observer must also keep B's error tied to B's source.
	at := time.Now().UTC()
	failure, _ := json.Marshal(map[string]any{"type": "event_msg", "timestamp": at, "payload": map[string]any{"type": "task_complete", "error": map[string]any{"message": "503 upstream failed"}}})
	for _, file := range []string{otherFile, f.transcript} {
		h, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = h.Write(append(failure, '\n'))
		closeErr := h.Close()
		if err != nil || closeErr != nil {
			t.Fatalf("copied native error: %v %v", err, closeErr)
		}
	}
	if err := os.Chtimes(f.transcript, at.Add(2*time.Second), at.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	live := sessions.NewLiveInHomes(f.e.s.sessions)
	rep, err := live.External(f.e.s.ctx, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	boundB := false
	for _, row := range rep.Sessions {
		if row.ID == f.sid && row.Engine == f.engine && row.PID == copyPID {
			boundB = row.Transcript == otherFile
		}
	}
	sourceA := sessions.SessionSource(sessions.Session{Engine: f.engine, ID: f.sid, Home: filepath.Join(f.e.home, ".codex"), Transcript: f.transcript})
	sess, origin, _, err := f.e.s.hostedSession(f.ws, f.engine, f.sid, sessions.Selection{Source: sourceA})
	if !boundB || err != nil || origin.PID != f.pid || sess.Transcript != f.transcript {
		t.Fatalf("automatic fixture needs B observation and selected A: B=%v origin=%+v file=%s err=%v", boundB, origin, sess.Transcript, err)
	}
	f.e.s.continues.hostedLive = live
	on := true
	if _, err := f.e.s.continues.updateSettings(nil, nil, &on); err != nil {
		t.Fatal(err)
	}
	f.e.s.continues.observeTerminalErrors(nil)
	expected := map[int]struct{ native, source string }{
		f.pid:   {nativeSource(f.transcript), sourceA},
		copyPID: {nativeSource(otherFile), sourceB},
	}
	for _, item := range f.e.s.wakes.list(externalRun(f.engine, f.sid)) {
		if item.Source != terminalContinueSource {
			continue
		}
		want, ok := expected[item.Origin.PID]
		if !ok || item.Destination.Native != want.native || item.Destination.SessionSource != want.source || item.Status != "pending" {
			t.Fatalf("automatic retry lost its destination: %+v", item)
		}
		delete(expected, item.Origin.PID)
	}
	if len(expected) != 0 {
		t.Fatalf("missing retries for %v", expected)
	}
}

func TestHostedDeliveryEmptyComposerRequired(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			f := newHostedFixture(t, engine)
			for _, mode := range []string{"draft-home", "multiline-home", "blank-first-home", "unknown"} {
				t.Run(mode, func(t *testing.T) {
					write(t, f.control, mode)
					eventually(t, "caret moved to draft beginning", func() bool {
						b, _ := f.tmux("-S", f.socket, "capture-pane", "-p", "-t", f.pane).Output()
						return mode == "unknown" && strings.Contains(string(b), "Unknown input view") || mode == "draft-home" && strings.Contains(string(b), "已有草稿") || strings.Contains(mode, "line") && strings.Contains(string(b), "第二行草稿") || mode == "blank-first-home" && strings.Contains(string(b), "第二行草稿")
					})
					w := f.e.do("POST", f.endpoint("send"), f.sendBody(t, "不可追加\n(中文)", ""), bearer)
					if w.Code != http.StatusConflict {
						t.Fatalf("nonempty/unknown composer accepted: %d %s", w.Code, w.Body.String())
					}
					b, err := os.ReadFile(f.log)
					if err != nil || len(b) != 0 {
						t.Fatalf("guard must write zero bytes: %q %v", b, err)
					}
				})
			}
			if engine == "codex" {
				write(t, f.control, "placeholder")
				eventually(t, "known Codex placeholder", func() bool {
					b, _ := f.tmux("-S", f.socket, "capture-pane", "-p", "-t", f.pane).Output()
					return strings.Contains(string(b), "Ask Codex to do anything")
				})
				text := "第一行中文 (括号)\n第二行原文"
				w := f.e.do("POST", f.endpoint("send"), f.sendBody(t, text, ""), bearer)
				if w.Code != 200 {
					t.Fatalf("real empty placeholder refused: %d %s", w.Code, w.Body.String())
				}
				want := pasteStart + text + pasteEnd + "\r"
				waitWakeText(t, f.log, want)
				b, _ := os.ReadFile(f.log)
				if string(b) != want {
					t.Fatalf("literal text changed: %q", b)
				}
			}
		})
	}
}

func (f *hostedFixture) upstreamFailure(t *testing.T) time.Time {
	t.Helper()
	at := time.Now().UTC()
	h, err := os.OpenFile(f.transcript, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	err = json.NewEncoder(h).Encode(map[string]any{"type": "assistant", "sessionId": f.sid, "uuid": "failure", "timestamp": at, "isApiErrorMessage": true, "error": "server_error", "message": map[string]any{"role": "assistant", "model": "<synthetic>", "content": []any{map[string]any{"type": "text", "text": "503 upstream failed"}}}})
	closeErr := h.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("error fixture: %v %v", err, closeErr)
	}
	return at
}

func TestHostedDeliveryRegistryWinsAtBothStages(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, phase := range []string{"before-paste", "before-enter"} {
		for _, status := range []string{"busy", "shell", "waiting"} {
			for _, source := range []string{"reply", "compact", "wake", "retry"} {
				t.Run(phase+"/"+status+"/"+source, func(t *testing.T) {
					f := newHostedFixture(t, "claude")
					_, origin, d, err := f.e.s.hostedSession(f.ws, f.engine, f.sid)
					if err != nil {
						t.Fatal(err)
					}
					var it terminalWake
					text := "守卫中文\n(原文)"
					if source == "compact" {
						text = "/compact"
					}
					if source == "retry" {
						f.upstreamFailure(t)
						on := true
						if _, err := f.e.s.continues.updateSettings(nil, nil, &on); err != nil {
							t.Fatal(err)
						}
						f.e.s.continues.observeTerminalErrors(nil)
						items := f.e.s.wakes.list(externalRun(f.engine, f.sid))
						if len(items) != 1 || items[0].Status != "pending" {
							t.Fatalf("retry fixture not armed: %+v", items)
						}
						it, text = items[0], items[0].Text
					} else if source == "wake" {
						it, err = f.e.s.wakes.addDestination(externalRun(f.engine, f.sid), origin, text, "wake", time.Now(), d)
						if err != nil {
							t.Fatal(err)
						}
					}
					if phase == "before-paste" {
						f.register(t, f.sid, status)
					} else {
						write(t, f.control, "registry-after-paste-"+status)
						time.Sleep(60 * time.Millisecond)
					}
					if source == "wake" || source == "retry" {
						f.e.s.wakes.deliverDue(it.NotBefore)
					} else {
						bodySource := ""
						if source == "compact" {
							bodySource = "compact"
						}
						w := f.e.do("POST", f.endpoint("send"), f.sendBody(t, text, bodySource), bearer)
						if w.Code != 409 {
							t.Fatalf("registry %s accepted %s at %s: %d %s", status, source, phase, w.Code, w.Body.String())
						}
					}
					items := f.e.s.wakes.list(externalRun(f.engine, f.sid))
					wantStatus := "discarded"
					if source == "wake" && phase == "before-paste" {
						wantStatus = "pending"
					}
					if len(items) != 1 || items[0].Status != wantStatus || items[0].Reason == "" {
						t.Fatalf("registry receipt %s/%s: %+v", phase, source, items)
					}
					want := ""
					if phase == "before-enter" {
						want = pasteStart + text + pasteEnd
						waitWakeText(t, f.log, want)
					}
					b, _ := os.ReadFile(f.log)
					if string(b) != want {
						t.Fatalf("registry guard wrote unexpected bytes: %q want=%q", b, want)
					}
					f.e.s.wakes.reload()
					f.e.s.wakes.deliverDue(it.NotBefore.Add(time.Second))
					b, _ = os.ReadFile(f.log)
					if string(b) != want {
						t.Fatalf("uncertain paste replayed: %q", b)
					}
				})
			}
		}
	}
}

func TestHostedDeliveryInitialRefusalsHaveReceipts(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, mode := range []string{"exited", "socket", "compact"} {
		t.Run(mode, func(t *testing.T) {
			f := newHostedFixture(t, "claude")
			body := f.sendBody(t, "合法请求中文", "")
			if mode == "exited" {
				if b, err := f.tmux("-S", f.socket, "kill-server").CombinedOutput(); err != nil {
					t.Fatalf("private close: %s %v", b, err)
				}
				eventually(t, "private CLI exited", func() bool { return procid.Start(f.pid) == "" })
			}
			if mode == "socket" {
				moved := f.socket + ".moved"
				if err := os.Rename(f.socket, moved); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "compact" {
				f.register(t, f.sid, "busy")
				body = f.sendBody(t, "/compact", "compact")
			}
			before := time.Now().UTC()
			w := f.e.do("POST", f.endpoint("send"), body, bearer)
			if w.Code != 409 {
				t.Fatalf("initial refusal: %d %s", w.Code, w.Body.String())
			}
			items := f.e.s.wakes.list(externalRun(f.engine, f.sid))
			if len(items) != 1 || items[0].Status != "discarded" || items[0].Reason == "" || items[0].CreatedAt.Before(before) || items[0].FinishedAt.Before(items[0].CreatedAt) {
				t.Fatalf("missing initial refusal receipt: %+v", items)
			}
			if mode == "exited" && items[0].Origin.PID != 0 || mode == "socket" && items[0].Destination.Socket != "" {
				t.Fatalf("unproved target was retained: %+v", items[0])
			}
			var activity struct{ Items []activityEvent }
			f.e.api("GET", "/api/activity?ws="+f.ws, nil, &activity)
			if len(activity.Items) != 1 || activity.Items[0].ID != "delivery/"+items[0].ID || !activity.Items[0].Failed || !strings.Contains(activity.Items[0].Text, items[0].Reason) {
				t.Fatalf("missing refusal activity: %+v", activity)
			}
			b, _ := os.ReadFile(f.log)
			if len(b) != 0 {
				t.Fatalf("initial refusal wrote keys: %q", b)
			}
		})
	}
}

func TestHostedExternalPeerChoosesNearestCLI(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newHostedFixture(t, "claude")
	c := control.NewServer()
	t.Cleanup(func() { c.Close() })
	c.SetGate(f.e.s.ControlGate)
	f.e.s.RegisterCLIControl(c)
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	inner := *f
	inner.engine = "codex"
	inner.sid = "aaaaaaaa-bbbb-4ccc-8ddd-" + queueID()
	inner.transcript = filepath.Join(f.e.home, ".codex", "sessions", "2026", "11", "11", "rollout-"+inner.sid+".jsonl")
	inner.control = filepath.Join(f.e.home, "inner.mode")
	inner.log = filepath.Join(f.e.home, "inner.raw")
	inner.recordDone(t)
	fixture, err := os.ReadFile("testdata/hosted_cli.py")
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(f.e.home, "bin", "codex")
	writeExec(t, cli, string(fixture))
	peer, err := os.ReadFile("testdata/hosted_peer.py")
	if err != nil {
		t.Fatal(err)
	}
	peerFile := filepath.Join(f.e.home, "peer.py")
	write(t, peerFile, string(peer))
	inputs, output := filepath.Join(f.e.home, "peer-input.json"), filepath.Join(f.e.home, "peer-output.json")
	write(t, inner.log, "")
	write(t, inner.control, "run:exec "+shellQuote([]string{"python3", peerFile, socket, inputs, output}))
	pidfile := filepath.Join(f.e.home, "inner.pid")
	write(t, f.control, "run:exec "+shellQuote([]string{cli, "codex", inner.sid, inner.transcript, inner.control, inner.log, pidfile}))
	waitFile(t, pidfile)
	b, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatal(err)
	}
	inner.pid, err = strconv.Atoi(string(b))
	if err != nil {
		t.Fatal(err)
	}
	p, ok := procid.Stat(inner.pid)
	if !ok || !processAncestors(p.PPID)[f.pid] {
		t.Fatalf("fixture is not Claude A -> Codex B: %+v A=%d", p, f.pid)
	}
	b, err = json.Marshal(map[string]any{"id": inner.sid, "pid": inner.pid, "path": inner.endpoint("wakes"), "outerPath": f.endpoint("wakes"), "notBefore": time.Now().Add(time.Hour), "expected": hostedExpected(t, inner.engine, inner.sid, inner.transcript, inner.pid), "outerExpected": hostedExpected(t, f.engine, f.sid, f.transcript, f.pid)})
	if err != nil {
		t.Fatal(err)
	}
	write(t, inputs, string(b))
	var result struct {
		OK    bool
		Error string
	}
	// The peer deliberately performs repeated authenticated discovery. Wait
	// for a complete result even on the instrumented race build.
	complete := false
	for deadline := time.Now().Add(45 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		b, err = os.ReadFile(output)
		if err == nil && json.Unmarshal(b, &result) == nil {
			complete = true
			break
		}
	}
	if !complete || !result.OK {
		t.Fatalf("nested peer regression: %s", b)
	}
	if f.e.s.externalPeer(os.Getpid()) != nil {
		t.Fatal("unrelated process acquired native caller")
	}
	for _, raw := range []string{f.log, inner.log} {
		b, _ := os.ReadFile(raw)
		if len(b) != 0 {
			t.Fatalf("context/wake creation wrote terminal input: %q", b)
		}
	}
}

func TestHostedDeliveryInvalidRequestsDoNotRecordText(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newHostedFixture(t, "claude")
	other := f.e.workspace(sessionRoot(t, f.e, "outside"))
	for _, mode := range []string{"json", "unauthenticated", "workspace", "missing-identity", "empty-text", "source"} {
		t.Run(mode, func(t *testing.T) {
			body := f.sendBody(t, "不可审计的私密正文", "")
			endpoint := f.endpoint("send")
			options := []reqOpt{bearer}
			want := 400
			switch mode {
			case "json":
				body = nil
				options = append(options, func(r *http.Request) {
					r.Body = io.NopCloser(strings.NewReader(`{"text":"不可审计的私密正文",`))
				})
			case "unauthenticated":
				options = nil
				want = 401
			case "workspace":
				endpoint = strings.Replace(endpoint, f.ws, other, 1)
				want = 409
			case "missing-identity":
				delete(body, "expected")
			case "empty-text":
				body["text"] = ""
			case "source":
				body["source"] = "arbitrary"
			}
			w := f.e.do("POST", endpoint, body, options...)
			if w.Code != want {
				t.Fatalf("invalid request status: %d %s", w.Code, w.Body.String())
			}
			if items, err := f.e.s.wakes.snapshot(); err != nil || len(items) != 0 {
				t.Fatalf("invalid request persisted sensitive text: %+v %v", items, err)
			}
		})
	}
}

func TestHostedDeliveryExpectedIdentityOnlyValidates(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newHostedFixture(t, "claude")
	key := externalRun(f.engine, f.sid)
	for _, field := range []string{"pid", "start", "started", "session", "engine", "native"} {
		t.Run(field, func(t *testing.T) {
			expected := hostedExpected(t, f.engine, f.sid, f.transcript, f.pid)
			origin := expected["origin"].(terminalAgentIdentity)
			switch field {
			case "pid":
				origin.PID++
			case "start":
				origin.Start = "stale-start"
			case "started":
				origin.Started = origin.Started.Add(time.Second)
			case "session":
				origin.Session = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
			case "engine":
				origin.Engine = "codex"
			case "native":
				expected["native"] = "/tmp/this-is-not-an-executable-address"
			}
			expected["origin"] = origin
			before := len(f.e.s.wakes.list(key))
			w := f.e.do("POST", f.endpoint("send"), map[string]any{"text": "不能用期望身份改写目标", "expected": expected}, bearer)
			if w.Code != 409 {
				t.Fatalf("changed expected %s accepted: %d %s", field, w.Code, w.Body.String())
			}
			items := f.e.s.wakes.list(key)
			if field == "pid" || field == "start" || field == "started" {
				if len(items) != before+1 || items[before].Origin.PID != 0 || items[before].Destination.Kind != "unavailable" {
					t.Fatalf("attributed refusal to the replacement CLI: %+v", items)
				}
			} else if len(items) != before {
				t.Fatal("recorded text against a different conversation")
			}
			b, _ := os.ReadFile(f.log)
			if len(b) != 0 {
				t.Fatalf("expected identity routed input: %q", b)
			}
		})
	}
	text := "  正常中文 (括号)\n第二行  "
	body := f.sendBody(t, text, "")
	body["socket"], body["pane"], body["path"] = "/tmp/not-a-socket", "%999", "/tmp/not-a-command"
	w := f.e.do("POST", f.endpoint("send"), body, bearer)
	if w.Code != 200 {
		t.Fatalf("server-resolved delivery failed: %d %s", w.Code, w.Body.String())
	}
	want := pasteStart + text + pasteEnd + "\r"
	waitWakeText(t, f.log, want)
	b, _ := os.ReadFile(f.log)
	if string(b) != want {
		t.Fatalf("request fields retargeted/changed content: %q", b)
	}
}

func TestExternalPeerResolvesClearedProfileHomeOnColdServer(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{QueueEvery: time.Hour, PollEvery: time.Hour, KnownEnterDelay: 100 * time.Millisecond})
	t.Setenv("SHELL", "/bin/bash")
	root := sessionRoot(t, e, "cold-peer")
	ws := e.workspace(root)
	profileHome := filepath.Join(e.home, "profile-claude")
	if err := os.MkdirAll(profileHome, 0700); err != nil {
		t.Fatal(err)
	}
	if err := providers.ImportProfiles([]model.Profile{{Name: "Custom Claude", Engine: "claude", Command: "claude", NativeHome: profileHome}}); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(e.home, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/usr/bin/tmux", filepath.Join(bin, "tmux")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", testisolate.Path(bin))
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Fatal("tmux required for hosted delivery regression")
	}
	owned := filepath.Join(e.home, "hosted-processes")
	if err := os.Mkdir(owned, 0700); err != nil {
		t.Fatal(err)
	}
	tmuxEnv, scope, err := testisolate.TrackEnv(os.Environ(), owned)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := scope.Close(); err != nil {
			t.Errorf("private hosted resources: %v", err)
		}
	})
	writeTranscript := func(sid, prompt string) string {
		t.Helper()
		at := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
		path := filepath.Join(profileHome, "projects", providers.ClaudeProjectPath(root), sid+".jsonl")
		lines := []map[string]any{
			{"type": "user", "sessionId": sid, "cwd": root, "uuid": "u-" + sid, "timestamp": at, "message": map[string]any{"role": "user", "content": prompt}},
			{"type": "assistant", "sessionId": sid, "cwd": root, "uuid": "a-" + sid, "timestamp": at, "message": map[string]any{"role": "assistant", "content": "Done.", "stop_reason": "end_turn"}},
		}
		var sb strings.Builder
		for _, rec := range lines {
			b, _ := json.Marshal(rec)
			sb.Write(b)
			sb.WriteByte('\n')
		}
		write(t, path, sb.String())
		return path
	}
	launchID := "11111111-2222-4333-8444-" + queueID()
	clearedID := "22222222-3333-4444-8555-" + queueID()
	claimedID := "33333333-4444-4555-8666-" + queueID()
	writeTranscript(launchID, "before clear")

	cli := filepath.Join(bin, "claude")
	writeExec(t, cli, `#!/usr/bin/python3
import os, sys, time
from pathlib import Path
pidfile = sys.argv[1]
ready = Path(pidfile + ".ready")
ready.write_text(str(os.getpid()))
os.replace(ready, pidfile)
while True:
    time.sleep(1)
`)
	socket := filepath.Join(e.home, "tmux.sock")
	pidfile := filepath.Join(e.home, "cli.pid")
	command := "exec env " + shellQuote([]string{"CLAUDE_CONFIG_DIR=" + profileHome, cli, pidfile, "--resume", launchID})
	tmuxCmd := exec.Command("tmux", "-S", socket, "-f", "/dev/null", "new-session", "-d", "-s", "cold-peer", "-c", root, command)
	tmuxCmd.Env = tmuxEnv
	if b, err := tmuxCmd.CombinedOutput(); err != nil {
		t.Fatalf("private tmux: %s %v", b, err)
	}
	waitFile(t, pidfile)
	b, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatal(err)
	}
	pidA, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	clearedFile := writeTranscript(clearedID, "after clear")
	if _, ok := providers.FileBirth(clearedFile); !ok {
		t.Skip("filesystem lacks birth times")
	}
	claimedFile := writeTranscript(claimedID, "claimed by peer")
	newer := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(claimedFile, newer, newer); err != nil {
		t.Fatal(err)
	}

	// Register a second non-CLI host process inside the same profile
	// CLAUDE_CONFIG_DIR claiming claimedID. Only reading that profile home's
	// Claude registry exposes this claim during BoundSession.
	peerCmd := exec.Command("/usr/bin/python3", "-c", "import time; time.sleep(60)")
	peerCmd.Dir = root
	peerCmd.Env = append(os.Environ(), "CLAUDE_CONFIG_DIR="+profileHome)
	if err := peerCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = peerCmd.Process.Kill()
		_ = peerCmd.Wait()
	})
	pidB := peerCmd.Process.Pid
	reg, err := json.Marshal(map[string]any{
		"pid":             pidB,
		"procStart":       procid.Start(pidB),
		"sessionId":       claimedID,
		"cwd":             root,
		"kind":            "interactive",
		"entrypoint":      "ide",
		"status":          "idle",
		"statusUpdatedAt": time.Now().UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(profileHome, "sessions", strconv.Itoa(pidB)+".json"), string(reg))

	if e.s.sessions.HasHome(sessions.Session{Engine: "claude", Home: profileHome}) {
		t.Fatal("fixture server is not cold: profile home already registered")
	}
	pA, ok := procid.Stat(pidA)
	if !ok {
		t.Fatalf("missing peer process %d", pidA)
	}
	pA.Argv = procid.Args(pidA)
	raw, ok := providers.BindManualSession("claude", []providers.ForegroundProcess{{PID: pidA, PPID: pA.PPID, Start: pA.Start, Name: pA.Name, Argv: pA.Argv}})
	if !ok || raw.Binding != "new-transcript" || raw.ID != claimedID {
		t.Fatalf("fixture must enter new-transcript guess for claimedID, got %+v ok=%v", raw, ok)
	}

	caller := e.s.externalPeer(pidA)
	wantSource := sessions.SessionSource(sessions.Session{Engine: "claude", ID: clearedID, Home: profileHome, Transcript: clearedFile})
	if caller == nil || caller.Engine != "claude" || caller.Session != clearedID || caller.Workspace != ws ||
		caller.Source != wantSource || caller.Expected.Origin.PID != pidA || caller.Expected.Native != nativeSource(clearedFile) {
		t.Fatalf("cold externalPeer did not resolve cleared profile-home session %s: got %+v", clearedID, caller)
	}
}
