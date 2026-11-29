package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// This helper is the private PTY's wrapper, including the real viewer RPCs.
// It execs only the fixture CLI, never an installed agent or a model request.
func TestChatModelViewerWrapper(t *testing.T) {
	if os.Getenv("CHAT_MODEL_VIEWER_WRAPPER") != "1" {
		return
	}
	var args []string
	for i, arg := range os.Args {
		if arg == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	if len(args) < 5 || args[0] != "_agent" || args[2] != "--await-viewer" || args[3] != "--" {
		t.Fatalf("invalid private viewer wrapper argv: %q", args)
	}
	client := &ptyd.Client{Socket: os.Getenv("CHAT_MODEL_VIEWER_SOCKET")}
	term, run, launch := os.Getenv("LOOM_TERMINAL_ID"), os.Getenv("LOOM_RUN_ID"), os.Getenv("LOOM_LAUNCH_ID")
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := client.WaitViewer(ctx, term, run, launch); err != nil {
		t.Fatal(err)
	}
	if err := client.ViewerStarted(term, run, launch, time.Now()); err != nil {
		t.Fatal(err)
	}
	fmt.Print(ptyd.ViewerStartBoundary(launch))
	if err := syscall.Exec(args[4], args[4:], os.Environ()); err != nil {
		t.Fatal(err)
	}
}

// Generate the POST with the production browser factory, including its health
// capability check/pageLaunch, rather than maintaining a parallel Go body.
func chatModelPageRequest(t *testing.T, run string, target terminalAgentIdentity) map[string]any {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"model": "fixture-new", "target": target, "force": false, "cols": 80, "rows": 24})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "--input-type=module", "-e", `
import fs from 'node:fs'; import vm from 'node:vm';
const source = fs.readFileSync('../../web/js/api.js', 'utf8');
const start = source.indexOf('export function createApi(hostClient) {');
const end = source.indexOf('\n  };\n}', start);
if (start < 0 || end <= start) throw Error('createApi not found');
const host = {hostID:'private-fixture'}; let post;
const scope = {enc:encodeURIComponent, SLOW_READ:{}, ApiError:Error,
  request:async (client, method, path, body) => {
    if (client !== host) throw Error('host changed');
    if (method === 'GET' && path === '/api/health') return {capabilities:['agents.await-viewer']};
    if (method !== 'POST' || path !== '/api/agents/'+process.argv[1]+'/restart') throw Error('unexpected request');
    post=body; return {};
  }};
vm.runInNewContext(source.slice(start,end+7).replace('export function','function')+'\nglobalThis.factory=createApi;',scope);
await scope.factory(host).restartAgent(process.argv[1],JSON.parse(process.argv[2]));
if (!post.awaitViewer) throw Error('pageLaunch lost viewer intent');
console.log(JSON.stringify(post));`, run, string(body))
	out, err := cmd.CombinedOutput() // Run waits for this bounded child.
	if err != nil {
		t.Fatalf("real createApi request: %v: %s", err, out)
	}
	var request map[string]any
	if err := json.Unmarshal(out, &request); err != nil || request["awaitViewer"] != true {
		t.Fatalf("real page request: %s (%v)", out, err)
	}
	return request
}

func TestChatModelPageViewerRestart(t *testing.T) {
	if isolate(t) {
		return
	}
	a := chatModelFixture(t, "codex")
	m, _ := store.Manifest(a.run)
	request := chatModelPageRequest(t, a.run, managedOrigin(m))
	// Keep the production restore wiring, queue initialization and PTY viewer
	// implementation. Only the CLI executable is replaced by a private helper.
	t.Setenv("CHAT_MODEL_VIEWER_WRAPPER", "1")
	t.Setenv("CHAT_MODEL_VIEWER_SOCKET", a.e.s.PTY.Socket)
	t.Setenv("LOOM_REPLY_HOOK_CHILD", "1")
	a.e.s.AgentEnv = func(model.Manifest) ([]string, error) {
		return []string{"CHAT_MODEL_VIEWER_WRAPPER=1", "CHAT_MODEL_VIEWER_SOCKET=" + a.e.s.PTY.Socket, "LOOM_REPLY_HOOK_CHILD=1"}, nil
	}
	write(t, a.e.s.Exe, fmt.Sprintf("#!/bin/sh\nexec %q -test.run=^TestChatModelViewerWrapper$ -- \"$@\"\n", os.Args[0]))
	old := a.term.ID
	done := make(chan struct{})
	var code int
	var res restartResult
	var body string
	go func() { code, res, body = a.restart(t, request); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		stack := make([]byte, 128<<10)
		t.Logf("actual restart stacks:\n%s", stack[:runtime.Stack(stack, true)])
		t.Fatal("REAL_VIEWER_RESTART_BLOCKED: restart did not return through actual restore/holdViewerStart")
	}
	if code != http.StatusOK || !res.Resumed || res.Old != old || res.Terminal.Agent.Run != a.run {
		t.Fatalf("viewer restart: %d %s", code, body)
	}
	info, err := a.e.s.PTY.Get(res.Terminal.ID)
	if err != nil || info.ViewerDeadline.IsZero() || !info.CLIStartedAt.IsZero() {
		t.Fatalf("expected real protected launch before viewer: %+v %v", info, err)
	}
	stream, _, err := a.e.s.PTY.AttachWith(info.ID, ptyd.AttachOptions{Flow: true})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	events := make(chan error, 1)
	go func() {
		for {
			_, ev, err := stream.Next()
			if err != nil {
				events <- err
				return
			}
			if ev != nil && ev.Viewer != nil {
				events <- stream.ViewerReady(ev.Viewer)
				return
			}
		}
	}()
	select {
	case err := <-events:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		screen, _ := a.e.s.PTY.Screen(info.ID)
		t.Fatalf("viewer proof was not offered: %q", screen.Lines)
	}
	lines := a.launched(t, 2)
	if !strings.Contains(lines[1], "-m fixture-new") || !strings.Contains(lines[1], "resume "+managedOrigin(m).Session) {
		t.Fatalf("viewer launch lost model/session: %q", lines)
	}
	// Queue reads remain responsive while viewer readiness owns its own hold.
	if a.e.s.queue.count(a.run) != 0 {
		t.Fatal("model restart created a message")
	}
	q, err := a.e.s.queue.get(a.run)
	if err != nil {
		t.Fatal(err)
	}
	defer a.e.s.queue.release(a.run, q)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(3 * time.Second)
	for {
		q.mu.Lock()
		ready := !q.starting && !q.switchingModel
		q.mu.Unlock()
		if ready {
			break
		}
		select {
		case <-tick.C:
		case <-deadline:
			t.Fatal("viewer queue hold did not release on readiness")
		}
	}
	dir, _ := store.Dir(a.run)
	if _, err := os.Stat(filepath.Join(dir, "args.log")); err != nil {
		t.Fatal(err)
	}
}

func TestChatModelFailedRestartRetry(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			a := chatModelFixture(t, engine)
			m, _ := store.Manifest(a.run)
			origin := managedOrigin(m)
			// Fail in the shared real LaunchAgent path after restore has
			// prepared the new manifest. Restore must roll it back for retry.
			a.e.s.AgentEnv = func(model.Manifest) ([]string, error) {
				return nil, errors.New("fixture launch unavailable")
			}
			request := map[string]any{"model": "fixture-new", "target": origin}
			if code, _, body := a.restart(t, request); code != http.StatusInternalServerError || !strings.Contains(body, "fixture launch unavailable") {
				t.Fatalf("expected real failed restore: %d %s", code, body)
			}
			var rt model.Runtime
			if err := store.Read(m.ID, "runtime.json", &rt); err != nil || rt.LaunchID != m.LaunchID || rt.EndReason != model.EndUserRestart || providers.RunProcessAlive(m.ID) {
				t.Fatalf("untrusted retry state: %+v %v", rt, err)
			}
			if w := a.e.do(http.MethodGet, "/api/agents/"+m.ID, nil, bearer); w.Code != http.StatusNotFound {
				t.Fatalf("failed relaunch detail: %d", w.Code)
			}
			a.e.s.AgentEnv = nil
			for _, kind := range []string{"session", "engine", "run", "launch", "reason", "live-process", "absent-runtime"} {
				bad := origin
				changed := rt
				switch kind {
				case "session":
					bad.Session = "other-native"
				case "engine":
					bad.Engine = "other-engine"
				case "run":
					bad.Run = "other-run"
				case "launch":
					changed.LaunchID = "other-launch"
				case "reason":
					changed.EndReason = model.EndUserClose
				case "live-process":
					changed.PID, changed.ProcessStart = os.Getpid(), providers.ProcessStart(os.Getpid())
				}
				if err := store.Write(m.ID, "runtime.json", changed); err != nil {
					t.Fatal(err)
				}
				if kind == "absent-runtime" {
					dir, _ := store.Dir(m.ID)
					if err := os.Remove(filepath.Join(dir, "runtime.json")); err != nil {
						t.Fatal(err)
					}
				}
				if code, _, body := a.restart(t, map[string]any{"model": "fixture-new", "target": bad}); code == http.StatusOK || code >= 500 {
					t.Fatalf("retry authority %s: %d %s", kind, code, body)
				}
				if err := store.Write(m.ID, "runtime.json", rt); err != nil {
					t.Fatal(err)
				}
			}
			code, res, body := a.restart(t, request)
			if code != http.StatusOK || !res.Resumed || res.Old != "" || res.Terminal.Agent.Run != m.ID {
				t.Fatalf("same-session retry: %d %s", code, body)
			}
			lines := a.launched(t, 2)
			flag, resume := "--model fixture-new", "--resume "+origin.Session
			if engine == "codex" {
				flag, resume = "-m fixture-new", "resume "+origin.Session
			}
			if !strings.Contains(lines[1], flag) || !strings.Contains(lines[1], resume) {
				t.Fatalf("retry argv: %q", lines)
			}
			after, _ := store.Manifest(m.ID)
			if !origin.Matches(managedOrigin(after)) || after.WorkspaceID != m.WorkspaceID || after.NativeHome != m.NativeHome || after.Leader != m.Leader {
				t.Fatal("retry changed the session's ownership")
			}
		})
	}
}

func TestChatModelHoldProtectsAllQueueDelivery(t *testing.T) {
	if isolate(t) {
		return
	}
	a := chatModelFixture(t, "claude")
	m, _ := store.Manifest(a.run)
	origin := managedOrigin(m)
	release, err := a.e.s.holdModelSwitch(m, &origin)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	// Reads and viewer initialization can take q.mu, while all admission/write
	// paths retain an explicit refusal instead of reassigning input a model.
	if a.e.s.queue.count(m.ID) != 0 {
		t.Fatal("nonempty fixture queue")
	}
	for _, when := range []string{"auto", "now", "steer", "interrupt", "queue", "scheduled"} {
		opt := DeliverOptions{Submit: true, Source: "chat", When: when}
		if when == "scheduled" {
			opt.When, opt.NotBefore = "queue", time.Now().Add(time.Hour)
		}
		if _, err := a.e.s.Deliver(m.ID, "must stay unsent", opt); err == nil || !strings.Contains(err.Error(), modelSwitchHold) {
			t.Fatalf("delivery during switch %s: %v", when, err)
		}
	}
	if a.e.s.queue.count(m.ID) != 0 {
		t.Fatal("switch accepted queued input")
	}
}
