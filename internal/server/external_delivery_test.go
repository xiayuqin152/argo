package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/argocli"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/sessions"
	"loom/internal/testisolate"
)

type hostedFixture struct {
	e                                                                       *env
	ws, root, engine, sid, socket, pane, log, control, transcript, registry string
	pid                                                                     int
	tmuxEnv                                                                 []string
}

func newHostedFixture(t *testing.T, engine string) *hostedFixture {
	t.Helper()
	e := newEnvWith(t, Timing{QueueEvery: time.Hour, PollEvery: time.Hour, KnownEnterDelay: 100 * time.Millisecond})
	t.Setenv("SHELL", "/bin/bash")
	root := sessionRoot(t, e, "hosted")
	f := &hostedFixture{e: e, root: root, ws: e.workspace(root), engine: engine, sid: "11111111-2222-4333-8444-" + queueID(), socket: filepath.Join(e.home, "tmux.sock"), log: filepath.Join(e.home, "input.raw"), control: filepath.Join(e.home, "mode")}
	f.transcript = filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(root), f.sid+".jsonl")
	if engine == "codex" {
		f.transcript = filepath.Join(e.home, ".codex", "sessions", "2026", "11", "11", "rollout-"+f.sid+".jsonl")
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
	var scope *testisolate.Scope
	var err error
	f.tmuxEnv, scope, err = testisolate.TrackEnv(os.Environ(), owned)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := scope.Close(); err != nil {
			t.Errorf("private hosted resources: %v", err)
		}
	})
	f.recordDone(t)
	write(t, f.control, "idle")
	write(t, f.log, "")
	fixture, err := os.ReadFile("testdata/hosted_cli.py")
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(e.home, "bin", engine)
	writeExec(t, cli, string(fixture))
	pidfile := filepath.Join(e.home, "cli.pid")
	// This fresh socket is the only socket this fixture can command.
	cmd := "exec " + shellQuote([]string{cli, engine, f.sid, f.transcript, f.control, f.log, pidfile})
	b, err := f.tmux("-S", f.socket, "-f", "/dev/null", "new-session", "-d", "-P", "-F", "#{pane_id}", "-s", "private-hosted", "-c", root, "-x", "100", "-y", "30", cmd).CombinedOutput()
	if err != nil {
		t.Fatalf("private tmux: %s %v", b, err)
	}
	f.pane = strings.TrimSpace(string(b))
	waitFile(t, pidfile)
	b, err = os.ReadFile(pidfile)
	if err != nil {
		t.Fatal(err)
	}
	f.pid, err = strconv.Atoi(string(b))
	if err != nil {
		t.Fatal(err)
	}
	if engine == "claude" {
		f.registry = filepath.Join(e.home, ".claude", "sessions", fmt.Sprint(f.pid)+".json")
		f.register(t, f.sid, "idle")
	}
	var last string
	t.Cleanup(func() {
		if t.Failed() {
			t.Log("last hosted resolve:", last)
		}
	})
	eventually(t, "private pane empty composer", func() bool {
		_, origin, d, err := e.s.hostedSession(f.ws, engine, f.sid)
		if err != nil {
			last = err.Error()
			return false
		}
		screen, err := (hostedDeliveryTarget{e.s, d, origin}).verify()
		last = fmt.Sprintf("%+v %v", screen, err)
		return err == nil && providers.ComposerIdle(engine, screen.Lines, screen.CursorX, screen.CursorY)
	})
	return f
}

func (f *hostedFixture) tmux(args ...string) *exec.Cmd {
	cmd := exec.Command("tmux", args...)
	cmd.Env = f.tmuxEnv
	return cmd
}

func (f *hostedFixture) register(t *testing.T, sid, status string) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"pid": f.pid, "procStart": procid.Start(f.pid), "sessionId": sid, "cwd": f.root, "kind": "interactive", "entrypoint": "cli", "status": status, "statusUpdatedAt": time.Now().UnixMilli()})
	write(t, f.registry, string(b))
}

func (f *hostedFixture) recordDone(t *testing.T) {
	t.Helper()
	at := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	var records []map[string]any
	if f.engine == "claude" {
		records = []map[string]any{
			{"type": "user", "sessionId": f.sid, "cwd": f.root, "uuid": "user", "timestamp": at, "message": map[string]any{"role": "user", "content": "finish"}},
			{"type": "assistant", "sessionId": f.sid, "cwd": f.root, "uuid": "answer", "timestamp": at, "message": map[string]any{"role": "assistant", "content": "Finished.", "stop_reason": "end_turn", "usage": map[string]any{"input_tokens": 190000}}},
		}
	} else {
		records = []map[string]any{
			{"type": "session_meta", "timestamp": at, "payload": map[string]any{"id": f.sid, "cwd": f.root}},
			{"type": "response_item", "timestamp": at, "payload": map[string]any{"type": "message", "role": "user", "id": "user", "content": []any{map[string]any{"type": "input_text", "text": "finish"}}}},
			{"type": "response_item", "timestamp": at, "payload": map[string]any{"type": "message", "role": "assistant", "id": "answer", "phase": "final_answer", "content": []any{map[string]any{"type": "output_text", "text": "Finished."}}}},
			{"type": "event_msg", "timestamp": at, "payload": map[string]any{"type": "token_count", "info": map[string]any{"model_context_window": 200000, "last_token_usage": map[string]any{"total_tokens": 190000}}}},
			{"type": "event_msg", "timestamp": at, "payload": map[string]any{"type": "task_complete"}},
		}
	}
	var text strings.Builder
	for _, record := range records {
		b, _ := json.Marshal(record)
		text.Write(b)
		text.WriteByte('\n')
	}
	write(t, f.transcript, text.String())
}

func (f *hostedFixture) endpoint(action string) string {
	return "/api/sessions/" + f.sid + "/" + action + "?engine=" + f.engine + "&ws=" + f.ws
}

func TestHostedTmuxScreenUsesOriginalTerminal(t *testing.T) {
	cmd := exec.Command("cat")
	pt, err := pty.Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { pt.Close(); cmd.Process.Kill(); cmd.Wait() }()
	pid := cmd.Process.Pid
	bin := t.TempDir()
	writeExec(t, filepath.Join(bin, "tmux"), `#!/bin/sh
[ "$1" = -S ] && [ "$6" = '%0' ] || exit 1
case "$2" in
  /inner) pid=$CLI_PID ;;
  /outer) pid=$PPID ;;
  *) exit 1 ;;
esac
printf 'screen\n%s\t%s\t0\t0\t0\t0\t80\t24' "$6" "$pid"
case "$*" in *pane_synchronized*) printf '\t%s' "$SYNC" ;; esac
printf '\n'
`)
	t.Setenv("PATH", bin)
	t.Setenv("CLI_PID", strconv.Itoa(pid))
	t.Setenv("SYNC", "0")
	target := hostedDeliveryTarget{s: &Server{ctx: t.Context()}, origin: terminalAgentIdentity{PID: pid, Start: procid.Start(pid)},
		destination: deliveryDestination{Kind: "tmux", Socket: "/inner", Pane: "%0"}}
	if _, err := target.tmuxScreen(); err != nil {
		t.Fatal(err)
	}
	target.destination.Socket = "/outer"
	if _, err := target.tmuxScreen(); err == nil {
		t.Error("accepted an ancestor pane with a different controlling terminal")
	}
	target.destination.Socket = "/inner"
	for _, sync := range []string{"1", ""} {
		t.Setenv("SYNC", sync)
		if _, err := target.tmuxScreen(); err == nil {
			t.Errorf("accepted synchronized input %q", sync)
		}
	}
}

func TestHostedDeliveryRealPrivateTmux(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			f := newHostedFixture(t, engine)
			text := "第一行 (中文)\n第二行 /compact 是文字"
			var receipt terminalWake
			w := f.e.do("POST", f.endpoint("send"), f.sendBody(t, text, ""), bearer)
			if w.Code != 200 {
				b, _ := f.tmux("-S", f.socket, "capture-pane", "-p", "-t", f.pane).Output()
				raw, _ := os.ReadFile(f.log)
				t.Fatalf("send: %d %s raw=%q screen=%s", w.Code, w.Body.String(), raw, b)
			}
			if err := json.Unmarshal(w.Body.Bytes(), &receipt); err != nil {
				t.Fatal(err)
			}
			if receipt.Status != "delivered" || receipt.Destination.Socket != f.socket || receipt.Destination.Pane != f.pane || receipt.Destination.Host != "tmux:private-hosted:0.0" {
				t.Fatalf("bad destination receipt: %+v; expected socket=%q pane=%q", receipt, f.socket, f.pane)
			}
			want := pasteStart + text + pasteEnd + "\r"
			waitWakeText(t, f.log, want)
			b, _ := os.ReadFile(f.log)
			if string(b) != want {
				t.Fatalf("not literal bracketed paste + Enter: %q", b)
			}
			var activity struct{ Items []activityEvent }
			f.e.api("GET", "/api/activity?ws="+f.ws, nil, &activity)
			if len(activity.Items) != 1 || activity.Items[0].ID != "delivery/"+receipt.ID || !strings.Contains(activity.Items[0].Text, "已发送") || activity.Items[0].Target.Run != externalRun(engine, f.sid) {
				t.Fatalf("missing audit: %+v", activity)
			}
		})
	}
}

func TestHostedDeliveryRefusesUnsafePane(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, mode := range []string{"draft", "dialog", "busy", "dialog-after-paste", "wrong-pane", "session-change", "scope"} {
		t.Run(mode, func(t *testing.T) {
			f := newHostedFixture(t, "claude")
			if mode == "wrong-pane" {
				b, err := f.tmux("-S", f.socket, "new-window", "-d", "-P", "-F", "#{pane_id}", "-t", "private-hosted", "sleep 60").Output()
				if err != nil {
					t.Fatal(err)
				}
				_, origin, d, err := f.e.s.hostedSession(f.ws, f.engine, f.sid)
				if err != nil {
					t.Fatal(err)
				}
				d.Pane = strings.TrimSpace(string(b))
				data := pasteStart + "unsafe" + pasteEnd
				if err := (hostedDeliveryTarget{f.e.s, d, origin}).writeInput(terminalInput{Data: &data, Submit: true}); err == nil {
					t.Fatal("wrong pane accepted")
				}
				assertWakeAbsent(t, f.log, "unsafe")
				return
			}
			if mode == "scope" {
				other := f.e.workspace(sessionRoot(t, f.e, "elsewhere"))
				w := f.e.do("POST", strings.Replace(f.endpoint("send"), f.ws, other, 1), f.sendBody(t, "unsafe", ""), bearer)
				if w.Code != http.StatusConflict {
					t.Fatalf("escaped scope: %d %s", w.Code, w.Body.String())
				}
				assertWakeAbsent(t, f.log, "unsafe")
				return
			}
			if mode != "session-change" {
				write(t, f.control, mode)
				eventually(t, "fixture screen mode", func() bool {
					b, _ := f.tmux("-S", f.socket, "capture-pane", "-p", "-t", f.pane).Output()
					return mode == "dialog-after-paste" || mode == "draft" && strings.Contains(string(b), "已有草稿") || mode == "dialog" && strings.Contains(string(b), "Enter to confirm") || mode == "busy" && strings.Contains(string(b), "esc to interrupt")
				})
			}
			if mode == "session-change" {
				go func() {
					for i := 0; i < 200; i++ {
						b, _ := os.ReadFile(f.log)
						if strings.Contains(string(b), "unsafe") {
							f.register(t, "22222222-3333-4444-8555-666666666666", "idle")
							return
						}
						time.Sleep(5 * time.Millisecond)
					}
				}()
			}
			w := f.e.do("POST", f.endpoint("send"), f.sendBody(t, "unsafe", ""), bearer)
			if w.Code != http.StatusConflict {
				t.Fatalf("unsafe accepted: %d %s", w.Code, w.Body.String())
			}
			b, _ := os.ReadFile(f.log)
			if mode == "dialog-after-paste" || mode == "session-change" {
				if string(b) != pasteStart+"unsafe"+pasteEnd {
					t.Fatalf("unsafe Enter after paste: %q", b)
				}
			} else if len(b) != 0 {
				t.Fatalf("unsafe paste: %q", b)
			}
			items := f.e.s.wakes.list(externalRun(f.engine, f.sid))
			if len(items) != 1 || items[0].Status != "discarded" || items[0].Reason == "" {
				t.Fatalf("missing refusal receipt: %+v", items)
			}
		})
	}
}

func TestHostedWakeAndCompactShareDestination(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newHostedFixture(t, "codex")
	_, origin, d, err := f.e.s.hostedSession(f.ws, f.engine, f.sid)
	if err != nil {
		t.Fatal(err)
	}
	legacy := d
	legacy.SessionSource = ""
	it, err := f.e.s.wakes.addDestination(externalRun(f.engine, f.sid), origin, "scheduled 中文", "wake", time.Now(), legacy)
	if err != nil {
		t.Fatal(err)
	}
	f.e.s.wakes.deliverDue(time.Now())
	items := f.e.s.wakes.list(it.Terminal)
	if len(items) != 1 || items[0].Status != "delivered" {
		t.Fatalf("wake not delivered: %+v", items)
	}
	waitWakeText(t, f.log, pasteStart+"scheduled 中文"+pasteEnd+"\r")
	eventually(t, "fixture idle after wake", func() bool {
		screen, err := (hostedDeliveryTarget{f.e.s, d, origin}).verify()
		return err == nil && providers.ComposerIdle("codex", screen.Lines, screen.CursorX, screen.CursorY)
	})
	var receipt terminalWake
	f.e.api("POST", f.endpoint("send"), f.sendBody(t, "/compact", "compact"), &receipt)
	if receipt.Status != "delivered" || receipt.Source != "compact" || receipt.Destination != d {
		t.Fatalf("compact: %+v", receipt)
	}
	waitWakeText(t, f.log, pasteStart+"/compact"+pasteEnd+"\r")
	// Receipt and destination survive a real statefile reload.
	f.e.s.wakes.reload()
	if got := f.e.s.wakes.list(it.Terminal); len(got) != 2 || got[0].Destination != legacy {
		t.Fatalf("lost destination: %+v", got)
	}
}

func TestHostedPersonaStop(t *testing.T) {
	if isolate(t) {
		return
	}
	s := newContinueServer(t)
	s.external = &externalWatch{}
	if _, err := s.continues.updateSettings(nil, nil, boolPtr(true)); err != nil {
		t.Fatal(err)
	}
	// CurrentStatus binds the registry to this fixture's process and HOME.
	home := t.TempDir()
	proc := exec.Command("cat")
	proc.Env = []string{"HOME=" + home}
	proc.Dir = home
	in, err := proc.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		if err := proc.Wait(); err != nil {
			t.Error(err)
		}
	})
	session := sessions.Session{ID: "11111111-2222-4333-8444-555555555555", Engine: "claude", CWD: home, Home: filepath.Join(home, ".claude")}
	session.Transcript = providers.ClaudeTranscriptPath(session.Home, home, session.ID)
	if err := os.MkdirAll(filepath.Dir(session.Transcript), 0700); err != nil {
		t.Fatal(err)
	}
	ms := providers.ManualSession{Engine: session.Engine, ID: session.ID, Transcript: session.Transcript,
		PID: proc.Process.Pid, ProcessStart: procid.Start(proc.Process.Pid)}
	origin := ms.Identity()
	f := hostedFixture{pid: origin.PID, root: home, registry: filepath.Join(session.Home, "sessions", strconv.Itoa(origin.PID)+".json")}
	f.register(t, session.ID, "idle")
	info := ptyd.Info{ID: externalRun(session.Engine, session.ID), Alive: true}
	u := &terminalUnmanaged{identity: origin, Engine: session.Engine}
	observe := func(records ...string) time.Time {
		t.Helper()
		writeNativeTranscript(t, session.Transcript, records...)
		a, err := s.external.turns.Snapshot(t.Context(), ms)
		if err != nil || a.Status != model.Failed || !a.Upstream {
			t.Fatalf("expected upstream error: status=%s upstream=%v err=%v", a.Status, a.Upstream, err)
		}
		u.State = string(externalTurnState(a, "idle", time.Time{}, time.Now()).State)
		native := &unmanagedNative{Snap: &model.Snapshot{Agents: []model.Agent{a}}}
		d := deliveryDestination{Kind: "tmux", SessionSource: sessions.SessionSource(session), Native: nativeSource(session.Transcript)}
		if err := s.wakes.observeContinueAt(info, u, native, time.Now(), d); err != nil {
			t.Fatal(err)
		}
		return a.StatusAt
	}
	previous := strings.Replace(personaFailure, "10:00:04", "10:00:00", 1)
	at := observe(previous)
	body := terminalInput{automatic: true, errorAt: at}
	if err := s.hostedReady(session, origin, body); err != nil || len(s.wakes.list(info.ID)) != 1 {
		t.Fatalf("ordinary retry not ready: %v", err)
	}
	body.errorAt = observe(previous, personaStopRecord, personaFailure)
	var held errHeld
	if err := s.hostedReady(session, origin, body); !errors.As(err, &held) {
		t.Fatalf("failed Stop acknowledgement allowed hosted retry: %v", err)
	}
	if items := s.wakes.list(info.ID); len(items) != 1 {
		t.Fatalf("retry count after Stop = %d, want 1", len(items))
	} else if items[0].Status != "discarded" || !items[0].Retry.Settled {
		t.Errorf("Stop left old retry pending: status=%s retry=%+v", items[0].Status, items[0].Retry)
	}
	const prompt = `{"type":"user","timestamp":"2026-11-01T10:00:05Z","uuid":"next","message":{"role":"user","content":"continue"}}`
	body.errorAt = observe(previous, personaStopRecord, personaFailure, prompt, strings.Replace(personaFailure, "10:00:04", "10:00:06", 1))
	if items := s.wakes.list(info.ID); len(items) != 2 {
		t.Fatalf("retry count after new prompt = %d, want 2", len(items))
	} else if items[1].Status != "pending" || items[1].Retry.AutoRound != 1 {
		t.Fatalf("new user turn inherited retry budget: status=%s retry=%+v", items[1].Status, items[1].Retry)
	}
	if err := s.hostedReady(session, origin, body); err != nil {
		t.Fatal(err)
	}
	f.register(t, session.ID, "waiting")
	if status, _, err := sessions.CurrentStatus(session, origin.PID, origin.Start); err != nil || status != "waiting" {
		t.Fatalf("fixture registry: status=%q err=%v", status, err)
	}
	if err := s.hostedReady(session, origin, body); !errors.As(err, &held) {
		t.Fatalf("registry wait allowed hosted retry: %v", err)
	}
	f.register(t, session.ID, "idle")
	if _, err := s.continues.updateSettings(nil, nil, boolPtr(false)); err != nil {
		t.Fatal(err)
	}
	if err := s.hostedReady(session, origin, body); !errors.As(err, &held) {
		t.Fatalf("disabled retry allowed hosted write: %v", err)
	}
}

func TestHostedContinueUsesExistingToggleAndRetryBudget(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			f := newHostedFixture(t, engine)
			at := time.Now().UTC()
			var record any = map[string]any{"type": "event_msg", "timestamp": at, "payload": map[string]any{"type": "task_complete", "error": map[string]any{"message": "503 upstream failed"}}}
			if engine == "claude" {
				record = map[string]any{"type": "assistant", "sessionId": f.sid, "uuid": "failure", "timestamp": at, "isApiErrorMessage": true, "error": "server_error", "message": map[string]any{"role": "assistant", "model": "<synthetic>", "content": []any{map[string]any{"type": "text", "text": "503 upstream failed"}}}}
			}
			b, _ := json.Marshal(record)
			h, err := os.OpenFile(f.transcript, os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			_, err = h.Write(append(b, '\n'))
			_ = h.Close()
			if err != nil {
				t.Fatal(err)
			}
			f.e.s.continues.observeTerminalErrors(nil)
			if items, _ := f.e.s.wakes.snapshot(); len(items) != 0 {
				t.Fatalf("default auto retry must stay off: %+v", items)
			}
			on := true
			if _, err := f.e.s.continues.updateSettings(nil, nil, &on); err != nil {
				t.Fatal(err)
			}
			f.e.s.continues.observeTerminalErrors(nil)
			key := externalRun(engine, f.sid)
			items := f.e.s.wakes.list(key)
			if len(items) != 1 || items[0].Retry.AutoRound != 1 || items[0].Retry.AutoLimit != autoResumeLimit || items[0].Destination.Pane != f.pane {
				t.Fatalf("no hosted error retry: %+v", items)
			}
			f.e.s.wakes.deliverDue(items[0].NotBefore)
			items = f.e.s.wakes.list(key)
			if len(items) != 1 || items[0].Status != "delivered" {
				t.Fatalf("retry not delivered: %+v", items)
			}
			waitWakeText(t, f.log, "[Argo 自动续跑]")
			f.e.s.continues.hostedAt = time.Time{}
			f.e.s.continues.observeTerminalErrors(nil)
			if len(f.e.s.wakes.list(key)) != 1 {
				t.Fatal("same upstream failure retried twice")
			}
		})
	}
}

func TestHostedPeerAndWakeOwnership(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newHostedFixture(t, "claude")
	caller := f.e.s.externalPeer(f.pid)
	if caller == nil || caller.Session != f.sid || caller.Workspace != f.ws {
		t.Fatalf("unbound external caller: %+v", caller)
	}
	if f.e.s.externalPeer(os.Getpid()) != nil {
		t.Fatal("unrelated caller claimed hosted CLI")
	}
	path := f.endpoint("wakes")
	data, _ := json.Marshal(map[string]any{"text": "later", "notBefore": time.Now().Add(time.Hour), "expected": hostedExpected(t, f.engine, f.sid, f.transcript, f.pid)})
	r, err := f.e.s.cliRequest(f.e.s.ctx, f.e.s.apiMux, argocli.Request{Method: "POST", Path: path, Body: data}, cliCaller{Agent: true, Peer: f.pid, Workspace: f.ws, External: caller})
	if err != nil || r.Status != 200 {
		t.Fatalf("own hosted wake: %+v %v", r, err)
	}
	r, err = f.e.s.cliRequest(f.e.s.ctx, f.e.s.apiMux, argocli.Request{Method: "GET", Path: path}, cliCaller{Agent: true, Workspace: f.ws})
	if err != nil || r.Status != 403 {
		t.Fatalf("foreign hosted wake visible: %+v %v", r, err)
	}
	r, err = f.e.s.cliRequest(f.e.s.ctx, f.e.s.apiMux, argocli.Request{Method: "POST", Path: f.endpoint("send"), Body: json.RawMessage(`{"text":"unsafe"}`)}, cliCaller{Agent: true, Workspace: "another"})
	if err != nil || r.Status != 403 {
		t.Fatalf("write-own-ws escaped: %+v %v", r, err)
	}
}

func TestTmuxPaneRejectsNestedPTY(t *testing.T) {
	cmd := exec.Command("/bin/cat")
	ptmx, err := pty.Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { ptmx.Close(); cmd.Process.Kill(); cmd.Wait() }()
	pid := cmd.Process.Pid
	origin := terminalAgentIdentity{PID: pid, Start: procid.Start(pid)}
	if err := verifyTmuxForeground(origin, pid); err != nil {
		t.Fatal(err)
	}
	if err := verifyTmuxForeground(origin, os.Getpid()); err == nil {
		t.Fatal("ancestor accepted a foreground job on a different PTY")
	}
}

func TestHostedDestinationMustOwnTheCLIPIDChain(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newHostedFixture(t, "claude")
	b, err := f.tmux("-S", f.socket, "new-window", "-d", "-P", "-F", "#{pane_id}", "-t", "private-hosted", "sleep 60").Output()
	if err != nil {
		t.Fatal(err)
	}
	other := strings.TrimSpace(string(b))
	oldPID := f.pid
	pidfile := filepath.Join(f.e.home, "cli.pid")
	if err := os.Remove(pidfile); err != nil {
		t.Fatal(err)
	}
	cmd := "exec env TMUX_PANE=" + other + " " + shellQuote([]string{filepath.Join(f.e.home, "bin", "claude"), "claude", f.sid, f.transcript, f.control, f.log, pidfile})
	if b, err := f.tmux("-S", f.socket, "respawn-pane", "-k", "-t", f.pane, cmd).CombinedOutput(); err != nil {
		t.Fatalf("respawn: %s %v", b, err)
	}
	waitFile(t, pidfile)
	b, err = os.ReadFile(pidfile)
	if err != nil {
		t.Fatal(err)
	}
	f.pid, err = strconv.Atoi(string(b))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.registry); err != nil {
		t.Fatal(err)
	}
	f.registry = filepath.Join(f.e.home, ".claude", "sessions", fmt.Sprint(f.pid)+".json")
	f.register(t, f.sid, "idle")
	if f.pid == oldPID {
		t.Fatal("fixture did not replace its CLI")
	}
	_, origin, d, err := f.e.s.hostedSession(f.ws, f.engine, f.sid)
	if err != nil {
		t.Fatal(err)
	}
	if d.Pane != other {
		t.Fatal("fixture must test the process-provided wrong pane")
	}
	if _, err := (hostedDeliveryTarget{f.e.s, d, origin}).verify(); err == nil {
		t.Fatal("same-user pane accepted without matching the CLI PID ancestry")
	}
	assertWakeAbsent(t, f.log, "unsafe")
}

func TestHostedSameIDInAnotherNativeHomeCannotReceiveInput(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newHostedFixture(t, "codex")
	otherHome := filepath.Join(f.e.home, "other-home")
	otherFile := filepath.Join(otherHome, ".codex", "sessions", "2026", "11", "11", "rollout-"+f.sid+".jsonl")
	b, err := os.ReadFile(f.transcript)
	if err != nil {
		t.Fatal(err)
	}
	write(t, otherFile, string(b))
	otherLog, otherMode, otherPID := filepath.Join(otherHome, "input.raw"), filepath.Join(otherHome, "mode"), filepath.Join(otherHome, "pid")
	write(t, otherLog, "")
	write(t, otherMode, "idle")
	cmd := "exec env HOME=" + shellQuote([]string{otherHome}) + " CODEX_HOME=" + shellQuote([]string{filepath.Join(otherHome, ".codex")}) + " " + shellQuote([]string{filepath.Join(f.e.home, "bin", "codex"), "codex", f.sid, otherFile, otherMode, otherLog, otherPID})
	if b, err := f.tmux("-S", f.socket, "new-window", "-d", "-t", "private-hosted", "-c", f.root, cmd).CombinedOutput(); err != nil {
		t.Fatalf("foreign home fixture: %s %v", b, err)
	}
	waitFile(t, otherPID)
	// The original CLI exits; a copy of the ID is still live in a different
	// native home. Its same uid, cwd and tmux server do not grant a write.
	if b, err := f.tmux("-S", f.socket, "kill-pane", "-t", f.pane).CombinedOutput(); err != nil {
		t.Fatalf("close private original: %s %v", b, err)
	}
	eventually(t, "original CLI exited", func() bool { return procid.Start(f.pid) == "" })
	b, err = os.ReadFile(otherPID)
	if err != nil {
		t.Fatal(err)
	}
	copyPID, err := strconv.Atoi(string(b))
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "copy holds its own native transcript", func() bool {
		for _, file := range procid.FDs(copyPID) {
			if file == otherFile {
				return true
			}
		}
		return false
	})
	owner, held := f.e.s.sessions.SessionOwner(f.engine, f.sid, nil)
	if !held || owner.PID != copyPID {
		t.Fatalf("foreign-copy fixture has no live session owner: %+v held=%v expected=%d", owner, held, copyPID)
	}
	for i := 0; i < 3; i++ {
		_, _, _, err := f.e.s.hostedSession(f.ws, f.engine, f.sid)
		if err == nil {
			t.Fatal("same native ID in another HOME selected as the original delivery target")
		}
		t.Logf("foreign copy refused: %v (owner=%+v)", err, owner)
	}
	if b, err := os.ReadFile(otherLog); err != nil || len(b) != 0 {
		t.Fatalf("another native home received input: %q %v", b, err)
	}
}

func TestHostedWakeRestoresAnUnchangedHoldAfterItsIntentReceipt(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newHostedFixture(t, "codex")
	_, origin, d, err := f.e.s.hostedSession(f.ws, f.engine, f.sid)
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(f.transcript, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	err = json.NewEncoder(file).Encode(map[string]any{"type": "event_msg", "timestamp": time.Now().UTC(), "payload": map[string]any{"type": "task_started", "turn_id": "new-working-turn"}})
	_ = file.Close()
	if err != nil {
		t.Fatal(err)
	}
	it, err := f.e.s.wakes.addDestination(externalRun(f.engine, f.sid), origin, "wait for this turn", "wake", time.Now(), d)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		f.e.s.wakes.deliverDue(time.Now())
		items := f.e.s.wakes.list(it.Terminal)
		if len(items) != 1 || items[0].Status != "pending" || !strings.Contains(items[0].Reason, "正忙") {
			t.Fatalf("hold %d lost after intent receipt: %+v", i, items)
		}
	}
	f.e.s.wakes.reload()
	if items := f.e.s.wakes.list(it.Terminal); len(items) != 1 || items[0].Status != "pending" {
		t.Fatalf("hold did not survive reload: %+v", items)
	}
	b, err := os.ReadFile(f.log)
	if err != nil || len(b) != 0 {
		t.Fatalf("busy wake wrote input: %q %v", b, err)
	}
}

func TestHostedWakeHoldsOnPrePasteScreenRefusalAndDeliversWhenIdle(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		mode   string
		marker string
	}{
		{mode: "busy", marker: "esc to interrupt"},
		{mode: "dialog", marker: "Enter to confirm"},
		{mode: "draft", marker: "已有草稿"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			f := newHostedFixture(t, "claude")
			_, origin, d, err := f.e.s.hostedSession(f.ws, f.engine, f.sid)
			if err != nil {
				t.Fatal(err)
			}
			write(t, f.control, tc.mode)
			eventually(t, "fixture screen mode "+tc.mode, func() bool {
				b, _ := f.tmux("-S", f.socket, "capture-pane", "-p", "-t", f.pane).Output()
				return strings.Contains(string(b), tc.marker)
			})
			text := "hold until idle"
			it, err := f.e.s.wakes.addDestination(externalRun(f.engine, f.sid), origin, text, "wake", time.Now(), d)
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				f.e.s.wakes.deliverDue(time.Now())
				items := f.e.s.wakes.list(it.Terminal)
				if len(items) != 1 || items[0].Status != "pending" || items[0].Reason == "" {
					t.Fatalf("pre-paste refusal %s tick %d discarded wake: %+v", tc.mode, i, items)
				}
			}
			f.e.s.wakes.reload()
			if items := f.e.s.wakes.list(it.Terminal); len(items) != 1 || items[0].Status != "pending" {
				t.Fatalf("pending wake after %s did not survive reload: %+v", tc.mode, items)
			}
			if b, err := os.ReadFile(f.log); err != nil || len(b) != 0 {
				t.Fatalf("pre-paste refusal %s wrote bytes: %q %v", tc.mode, b, err)
			}

			write(t, f.control, "idle")
			eventually(t, "fixture returned to idle", func() bool {
				screen, err := (hostedDeliveryTarget{f.e.s, d, origin}).verify()
				return err == nil && providers.ComposerIdle(f.engine, screen.Lines, screen.CursorX, screen.CursorY)
			})
			f.e.s.wakes.deliverDue(time.Now())
			items := f.e.s.wakes.list(it.Terminal)
			if len(items) != 1 || items[0].Status != "delivered" || items[0].Reason != "" {
				t.Fatalf("held wake did not deliver once idle: %+v", items)
			}
			want := pasteStart + text + pasteEnd + "\r"
			waitWakeText(t, f.log, want)
			if b, err := os.ReadFile(f.log); err != nil || string(b) != want {
				t.Fatalf("delivered payload = %q (err=%v), want %q", b, err, want)
			}
		})
	}

	t.Run("dialog-after-paste-still-discards", func(t *testing.T) {
		f := newHostedFixture(t, "claude")
		_, origin, d, err := f.e.s.hostedSession(f.ws, f.engine, f.sid)
		if err != nil {
			t.Fatal(err)
		}
		write(t, f.control, "dialog-after-paste")
		// Wait briefly for the fixture loop to observe control mode before delivery.
		time.Sleep(60 * time.Millisecond)
		text := "paste once only"
		it, err := f.e.s.wakes.addDestination(externalRun(f.engine, f.sid), origin, text, "wake", time.Now(), d)
		if err != nil {
			t.Fatal(err)
		}
		f.e.s.wakes.deliverDue(time.Now())
		items := f.e.s.wakes.list(it.Terminal)
		if len(items) != 1 || items[0].Status != "discarded" || items[0].Reason == "" {
			t.Fatalf("post-paste refusal must discard wake: %+v", items)
		}
		want := pasteStart + text + pasteEnd
		waitWakeText(t, f.log, want)
		if b, err := os.ReadFile(f.log); err != nil || string(b) != want {
			t.Fatalf("post-paste log = %q (err=%v), want %q", b, err, want)
		}
		write(t, f.control, "idle")
		f.e.s.wakes.reload()
		f.e.s.wakes.deliverDue(time.Now().Add(time.Second))
		if b, err := os.ReadFile(f.log); err != nil || string(b) != want {
			t.Fatalf("post-paste refusal was replayed: %q (err=%v)", b, err)
		}
	})
}
