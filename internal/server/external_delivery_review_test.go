package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/control"
	"loom/internal/procid"
	"loom/internal/sessions"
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
	// Restart A after B, so the real sidebar's PID ordering selects B.
	pidfile := filepath.Join(f.e.home, "cli.pid")
	if err := os.Remove(pidfile); err != nil {
		t.Fatal(err)
	}
	command = "exec " + shellQuote([]string{cli, "codex", f.sid, f.transcript, f.control, f.log, pidfile})
	if b, err := f.tmux("-S", f.socket, "respawn-pane", "-k", "-t", f.pane, command).CombinedOutput(); err != nil {
		t.Fatalf("private replacement A: %s %v", b, err)
	}
	waitFile(t, pidfile)
	b, err = os.ReadFile(pidfile)
	if err != nil {
		t.Fatal(err)
	}
	f.pid, err = strconv.Atoi(string(b))
	if err != nil || copyPID >= f.pid {
		t.Fatalf("fixture needs older B and newer A: B=%d A=%d err=%v", copyPID, f.pid, err)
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
	eventually(t, "both native copies live and sidebar chooses foreign B", func() bool {
		var listed externalList
		f.e.api("GET", "/api/sessions/external?ws="+f.ws, nil, &listed)
		lastList = listed
		for _, row := range listed.Sessions {
			if row.ID == f.sid && row.Engine == f.engine {
				return row.PID == copyPID && row.Delivery == "tmux" && row.Expected != nil && row.Expected.Origin.PID == copyPID && row.Expected.Origin.Start == procid.Start(copyPID) && row.Expected.Native == nativeSource(otherFile) && procid.Start(f.pid) != ""
			}
		}
		return false
	})
	eventually(t, "index prefers A and A is ready to receive", func() bool {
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
	// Both homes can also be configured. The automatic observer must not
	// exchange B's error/native source for the index's preferred A either.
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
	f.e.s.sessions.AddHome(f.engine, filepath.Join(otherHome, ".codex"))
	live := sessions.NewLiveInHomes(f.e.s.sessions)
	rep, err := live.External(f.e.s.ctx, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	boundB := false
	for _, row := range rep.Sessions {
		if row.ID == f.sid && row.Engine == f.engine {
			boundB = row.PID == copyPID && row.Transcript == otherFile
		}
	}
	sourceA := sessions.SessionSource(sessions.Session{Engine: f.engine, ID: f.sid, Home: filepath.Join(f.e.home, ".codex"), Transcript: f.transcript})
	sess, origin, _, err := f.e.s.hostedSession(f.ws, f.engine, f.sid, sessions.Selection{Source: sourceA})
	if !boundB || err != nil || origin.PID != f.pid || sess.Transcript != f.transcript {
		t.Fatalf("automatic fixture needs B observation and indexed A: B=%v origin=%+v file=%s err=%v", boundB, origin, sess.Transcript, err)
	}
	f.e.s.continues.hostedLive = live
	on := true
	if _, err := f.e.s.continues.updateSettings(nil, nil, &on); err != nil {
		t.Fatal(err)
	}
	f.e.s.continues.observeTerminalErrors(nil)
	for _, item := range f.e.s.wakes.list(externalRun(f.engine, f.sid)) {
		if item.Source == terminalContinueSource && (item.Origin.PID != copyPID || item.Destination.Native != nativeSource(otherFile)) {
			t.Fatalf("automatic observation of B retargeted indexed A: %+v", item)
		}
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
	for _, field := range []string{"pid", "start", "started", "session", "native"} {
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
			case "native":
				expected["native"] = "/tmp/this-is-not-an-executable-address"
			}
			expected["origin"] = origin
			w := f.e.do("POST", f.endpoint("send"), map[string]any{"text": "不能用期望身份改写目标", "expected": expected}, bearer)
			if w.Code != 409 {
				t.Fatalf("changed expected %s accepted: %d %s", field, w.Code, w.Body.String())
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
