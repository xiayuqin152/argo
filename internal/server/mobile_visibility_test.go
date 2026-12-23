package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/workspace"
)

// Match the observed Codex 0.163 contract: the native receiver writes a user
// response_item and a UserMessage event to its own rollout. Argo only reads it.
func mobileNativeTranscript(t *testing.T, c *codexAgent) {
	t.Helper()
	t.Setenv("MOBILE_NATIVE_TRANSCRIPT", c.transcript)
	const record = `  python3 - "$@" <<'PY'
import datetime, json, os, sys
args = dict(arg.split('=', 1) for arg in sys.argv[1:] if '=' in arg)
text, thread = args['--message'], args['--thread']
at = datetime.datetime.now(datetime.timezone.utc).isoformat()
with open(os.environ['MOBILE_NATIVE_TRANSCRIPT'], 'a') as f:
    for record in [
        {'type': 'response_item', 'payload': {'type': 'message', 'id': 'native-message', 'role': 'user', 'content': [{'type': 'input_text', 'text': text}]}},
        {'type': 'event_msg', 'payload': {'type': 'item_completed', 'thread_id': thread, 'item': {'type': 'UserMessage', 'id': 'native-event', 'content': [{'type': 'text', 'text': text}]}}},
    ]:
        record['timestamp'] = at
        f.write(json.dumps(record)+'\n')
PY
`
	script := strings.Replace(codexAgentScript, `  if [ -n "$QUEUE_FAIL" ]`, record+`  if [ -n "$QUEUE_FAIL" ]`, 1)
	writeExec(t, filepath.Join(filepath.Dir(c.e.s.Exe), "fakecodex"), script)
}

func mobileChatIdentity(t *testing.T, c *codexAgent) (string, terminalAgentIdentity, int64) {
	t.Helper()
	terminal, err := c.e.s.agentTerminal(c.run)
	if err != nil {
		t.Fatal(err)
	}
	var page struct {
		Identity terminalAgentIdentity
		End      int64
	}
	c.e.api(http.MethodGet, "/api/terminals/"+terminal.ID+"/chat", nil, &page)
	if page.Identity.Run != c.run || page.Identity.Session != c.thread {
		t.Fatalf("phone conversation identity: %+v", page.Identity)
	}
	return terminal.ID, page.Identity, page.End
}

func assertMobileChat(t *testing.T, c *codexAgent, terminal, text string, after int64) {
	t.Helper()
	for _, query := range []string{"", "?bounded=1", fmt.Sprintf("?after=%d", after)} {
		var page struct {
			Identity terminalAgentIdentity
			Items    []providers.ChatItem
		}
		c.e.api(http.MethodGet, "/api/terminals/"+terminal+"/chat"+query, nil, &page)
		if page.Identity.Run != c.run || page.Identity.Session != c.thread {
			t.Fatalf("desktop read changed conversation: %+v", page.Identity)
		}
		count := 0
		for _, item := range page.Items {
			if item.Role == "user" && item.Text == text {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("desktop chat%s: user message count=%d, items=%+v", query, count, page.Items)
		}
	}
}

func TestMobileNativeMessageVisibleInSameConversation(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, mode := range []string{"idle", "working", "queued"} {
		t.Run(mode, func(t *testing.T) {
			c := startCodexAgent(t, true, func(tm *Timing) { tm.QueueEvery = time.Hour })
			mobileNativeTranscript(t, c)
			c.working()
			if mode == "idle" {
				c.done()
				c.waitState("done")
			} else if mode == "queued" {
				c.askSync()
				c.waitState("waiting")
			} else {
				c.waitState("working")
			}
			terminal, identity, boundary := mobileChatIdentity(t, c)
			text := "synthetic mobile " + mode
			result := c.post(map[string]any{"text": text, "submit": true, "source": "ios", "when": "auto", "target": identity})
			if mode == "queued" {
				if result.Delivered || result.Item == nil || len(c.nativeCalls()) != 0 || c.ptyInput() != "" {
					t.Fatalf("waiting message incorrectly delivered: %+v", result)
				}
				c.record("response_item", map[string]any{"type": "function_call_output", "call_id": "ask-sync-1", "output": `{"answer":"synthetic answer"}`})
				c.done()
				c.waitState("done")
				c.e.s.queue.deliverAll()
			} else if result.Delivered || result.Item == nil || !result.Item.nativeAccepted() || result.Item.Text != text {
				t.Fatalf("native acceptance not returned: %+v", result)
			}
			c.waitNative(text)
			c.e.s.queue.deliverAll()
			if calls := c.nativeCalls(); len(calls) != 1 || !strings.Contains(calls[0], "--thread="+c.thread) || strings.Count(calls[0], text) != 1 {
				t.Fatalf("native Agent input: %q", calls)
			}
			if v := c.queue(); c.ptyInput() != "" || len(v.Items) != 1 || !v.Items[0].nativeAccepted() || v.Items[0].Text != text || v.Pending != 0 || v.NativeHistory != 1 {
				t.Fatalf("native instruction was pasted or its read-only body disappeared: %+v", v)
			}
			assertMobileChat(t, c, terminal, text, boundary)
		})
	}
}

// A queue process can accept the instruction before its final acknowledgement
// fails. Neither the delivery loop nor Send now may inject that instruction a
// second time while its outcome is unknown.
func TestMobileNativeUnknownNeverResubmits(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true)
	mobileNativeTranscript(t, c)
	t.Setenv("QUEUE_FAIL", "synthetic acknowledgement lost after accepting")
	c.working()
	c.waitState("working")
	terminal, identity, boundary := mobileChatIdentity(t, c)
	const text = "synthetic mobile instruction with uncertain native receipt"
	result := c.post(map[string]any{"text": text, "submit": true, "source": "ios", "when": "auto", "target": identity})
	if result.Delivered || result.Item == nil {
		t.Fatalf("unknown native receipt reported as delivered: %+v", result)
	}
	c.waitNative(text)
	// Cross the old first retry deadline and poll repeatedly.
	time.Sleep(1600 * time.Millisecond)
	if calls := c.nativeCalls(); len(calls) != 1 || !strings.Contains(calls[0], "--thread="+c.thread) || strings.Count(calls[0], text) != 1 {
		t.Fatalf("original native instruction was submitted more than once: %q", calls)
	}
	queue := c.queue()
	if len(queue.Items) != 1 || !strings.Contains(queue.Hold, "未知") {
		t.Fatalf("uncertain delivery must remain visible as unknown: %+v", queue)
	}
	path := "/api/agents/" + c.run + "/queue/" + result.Item.ID
	if w := c.e.do(http.MethodPost, path+"/send", nil, bearer); w.Code != http.StatusConflict {
		t.Fatalf("Send now must not duplicate uncertain input: %d %s", w.Code, w.Body)
	}
	if input := c.ptyInput(); input != "" {
		t.Fatalf("uncertain native delivery was also pasted: %q", input)
	}
	assertMobileChat(t, c, terminal, text, boundary)
	if w := c.e.do(http.MethodPut, path, map[string]any{"text": text}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("editing must not clear the unknown result: %d %s", w.Code, w.Body)
	}
	// Reopen the persisted queue as after a server restart. The unknown
	// instruction must keep its status even without transient failure metadata.
	q, err := c.e.s.queue.get(c.run)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.doc.Native = nil
	if err := q.save(c.run); err != nil {
		t.Fatal(err)
	}
	q.loaded = false
	q.mu.Unlock()
	c.e.s.queue.release(c.run, q)
	c.e.s.queue.deliverAll()
	if q := c.queue(); len(q.Items) != 1 || q.Items[0].DeliveryUnknown == "" || len(c.nativeCalls()) != 1 {
		t.Fatalf("reload lost unknown receipt: %+v", q)
	}
}

func TestMobileReceiptTracksItsMessageAfterEarlierDelivery(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true, func(tm *Timing) { tm.QueueEvery = time.Hour })
	script := strings.Replace(codexAgentScript, `  if [ -n "$QUEUE_FAIL" ]`, `  case "$*" in *unknown*) echo 'synthetic unknown receipt' >&2; exit 1;; esac
  if [ -n "$QUEUE_FAIL" ]`, 1)
	writeExec(t, filepath.Join(filepath.Dir(c.e.s.Exe), "fakecodex"), script)
	c.working()
	c.askSync()
	c.waitState("waiting")
	_, identity, _ := mobileChatIdentity(t, c)
	first := c.post(map[string]any{"text": "earlier mobile message", "submit": true, "source": "ios", "target": identity})
	if first.Delivered || first.Item == nil || first.Item.Native != nil || len(c.nativeCalls()) != 0 {
		t.Fatalf("first message must wait: %+v", first)
	}
	c.record("response_item", map[string]any{"type": "function_call_output", "call_id": "ask-sync-1", "output": `{"answer":"synthetic answer"}`})
	c.done()
	c.waitState("done")
	result := c.post(map[string]any{"text": "second mobile message unknown", "submit": true, "source": "ios", "target": identity})
	if result.Delivered || result.Item == nil || result.Item.ID == first.Item.ID || result.Item.DeliveryUnknown == "" || !strings.Contains(result.Queue.Hold, "未知") {
		t.Fatalf("earlier delivery falsely acknowledged the new message: %+v", result)
	}
	if calls := c.nativeCalls(); len(calls) != 2 || c.ptyInput() != "" {
		t.Fatalf("expected one attempt per distinct instruction: native=%q PTY=%q", calls, c.ptyInput())
	}
}

func TestMobileRejectedNativeIdentityHasNoInput(t *testing.T) {
	if isolate(t) {
		return
	}
	c := startCodexAgent(t, true, func(tm *Timing) { tm.QueueEvery = time.Hour })
	c.working()
	c.waitState("working")
	terminal, identity, _ := mobileChatIdentity(t, c)
	identity.Session = "synthetic-obsolete-thread"
	w := c.e.do(http.MethodPost, "/api/agents/"+c.run+"/queue", map[string]any{"text": "synthetic rejected message", "submit": true, "source": "ios", "target": identity}, bearer)
	if w.Code != http.StatusConflict || len(c.nativeCalls()) != 0 || c.ptyInput() != "" {
		t.Fatalf("rejected identity entered Agent input: %d %s", w.Code, w.Body)
	}
	var page struct{ Items []providers.ChatItem }
	c.e.api(http.MethodGet, "/api/terminals/"+terminal+"/chat", nil, &page)
	for _, item := range page.Items {
		if item.Text == "synthetic rejected message" {
			t.Fatal("rejected input appeared as a delivered message")
		}
	}
	if raw, err := os.ReadFile(c.transcript); err != nil || strings.Contains(string(raw), "synthetic rejected message") {
		t.Fatalf("rejected text written to native transcript: %q %v", raw, err)
	}
}

func TestMobileClaudePTYMessageVisibleInSameTerminal(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, mode := range []string{"idle", "queued"} {
		t.Run(mode, func(t *testing.T) {
			e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
			// The receiving CLI records and echoes its actual PTY input. Argo
			// supplies only the original paste and Enter; no echo input exists.
			writeExec(t, filepath.Join(filepath.Dir(e.s.Exe), "fakecc"), "#!/bin/sh\nstty raw -echo\nprintf notify-ready\nexec tee \"$HOME/input-$LOOM_RUN_ID\"\n")
			root, _ := e.repos()
			ws := e.workspace(root)
			terminal, manifest := notificationAgent(t, e, ws, root)
			identity := managedOrigin(manifest)
			if identity.Run != manifest.ID || identity.Session != manifest.RootSessionID {
				t.Fatalf("Claude identity before phone send: %+v", identity)
			}
			notificationHook(t, manifest, "UserPromptSubmit", nil)
			if mode == "idle" {
				notificationHook(t, manifest, "Stop", nil)
				waitCard(t, e, ws, manifest.ID, func(c agentCard) bool { return c.State == state.Done })
			} else {
				waitCard(t, e, ws, manifest.ID, func(c agentCard) bool { return c.State == state.Working })
			}
			stubScreen(t, idleScreen, nil)
			conn, _, err := e.dial("/api/terminals/"+terminal.ID+"/io", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.CloseNow()
			readScreen(t, conn, "notify-ready")
			text := "synthetic Claude mobile " + mode
			var result DeliverResult
			e.api(http.MethodPost, "/api/agents/"+manifest.ID+"/queue", map[string]any{"text": text, "submit": true, "source": "ios", "target": identity}, &result)
			if mode == "queued" {
				input, err := os.ReadFile(filepath.Join(e.home, "input-"+manifest.ID))
				if result.Delivered || result.Item == nil || err != nil || len(input) != 0 {
					t.Fatalf("working Claude received queued input: %+v %q %v", result, input, err)
				}
				notificationHook(t, manifest, "Stop", nil)
				waitCard(t, e, ws, manifest.ID, func(c agentCard) bool { return c.State == state.Done })
				e.s.queue.deliverAll()
			} else if !result.Delivered {
				t.Fatalf("idle Claude did not receive message: %+v", result)
			}
			want := ps + text + pe + "\r"
			waitNotificationInput(t, e, manifest.ID, want)
			output, _ := readScreen(t, conn, text)
			if strings.Count(output, text) != 1 {
				t.Fatalf("desktop terminal stream user message: %q", output)
			}
			e.s.queue.deliverAll()
			waitNotificationInput(t, e, manifest.ID, want)
			if current := managedOrigin(manifest); !identity.Matches(current) || len(getQueue(t, e, manifest.ID).Items) != 0 {
				t.Fatalf("Claude delivery changed identity or remained queued: %+v", current)
			}
		})
	}
}

// The proxy forwards to a real private ptyd, then drops the selected input
// acknowledgement after the daemon committed it. Other reads and streams use
// the unchanged protocol, including the desktop terminal subscription.
func mobileLostPTYAck(t *testing.T, socket, stage string, inputs *atomic.Int32) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ack.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	connections := map[net.Conn]bool{}
	var workers sync.WaitGroup
	workers.Add(1)
	go func() {
		defer workers.Done()
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			connections[client] = true
			mu.Unlock()
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer client.Close()
				defer func() { mu.Lock(); delete(connections, client); mu.Unlock() }()
				upstream, err := net.Dial("unix", socket)
				if err != nil {
					return
				}
				defer upstream.Close()
				for {
					kind, data, err := ptyd.ReadFrame(client)
					if err != nil {
						return
					}
					var request ptyd.Request
					if json.Unmarshal(data, &request) != nil {
						return
					}
					if stage == "partial" && request.Op == "input-agent" {
						request.Data = request.Data[:len(request.Data)/2]
						data, _ = json.Marshal(request)
					}
					if ptyd.WriteFrame(upstream, kind, data) != nil {
						return
					}
					kind, reply, err := ptyd.ReadFrame(upstream)
					if err != nil {
						return
					}
					if request.Op == "input-agent" {
						inputs.Add(1)
						if stage == "partial" {
							ptyd.WriteJSON(client, ptyd.Response{Error: "synthetic PTY partial write failure"})
							return
						}
						if stage == "paste" && string(request.Data) != "\r" || stage == "enter" && string(request.Data) == "\r" {
							return
						}
					}
					if ptyd.WriteFrame(client, kind, reply) != nil {
						return
					}
					if request.Op == "attach" || request.Op == "subscribe" {
						done := make(chan struct{})
						go func() { io.Copy(upstream, client); upstream.Close(); close(done) }()
						io.Copy(client, upstream)
						client.Close()
						<-done
						return
					}
				}
			}()
		}
	}()
	t.Cleanup(func() {
		listener.Close()
		mu.Lock()
		for connection := range connections {
			connection.Close()
		}
		mu.Unlock()
		workers.Wait()
	})
	return path
}

func TestMobilePTYUnknownNeverResubmits(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, test := range []struct{ stage, delivery string }{{"paste", "queued"}, {"enter", "queued"}, {"paste", "direct"}, {"enter", "direct"}, {"enter", "explicit"}, {"partial", "queued"}, {"partial", "direct"}} {
		t.Run(test.stage+"-"+test.delivery, func(t *testing.T) {
			var inputs atomic.Int32
			timing := Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond}
			e := newEnvUsing(t, func(token string, ws *workspace.Store, client *ptyd.Client, web fs.FS, exe string, extras ...Registrar) (*Server, error) {
				proxy := &ptyd.Client{Socket: mobileLostPTYAck(t, client.Socket, test.stage, &inputs)}
				return newServer(timing, token, ws, proxy, web, exe, extras...)
			})
			fakeAgent(t, e)
			writeExec(t, filepath.Join(filepath.Dir(e.s.Exe), "fakecc"), "#!/bin/sh\nstty raw -echo\nprintf notify-ready\nexec tee \"$HOME/input-$LOOM_RUN_ID\"\n")
			root, _ := e.repos()
			ws := e.workspace(root)
			terminal, manifest := notificationAgent(t, e, ws, root)
			identity := managedOrigin(manifest)
			notificationHook(t, manifest, "UserPromptSubmit", nil)
			if test.delivery == "direct" {
				notificationHook(t, manifest, "Stop", nil)
				waitCard(t, e, ws, manifest.ID, func(c agentCard) bool { return c.State == state.Done })
			} else {
				waitCard(t, e, ws, manifest.ID, func(c agentCard) bool { return c.State == state.Working })
			}
			conn, _, err := e.dial("/api/terminals/"+terminal.ID+"/io", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.CloseNow()
			readScreen(t, conn, "notify-ready")
			stubScreen(t, idleScreen, nil)
			const text = "synthetic phone instruction with lost PTY acknowledgement"
			var result DeliverResult
			e.api(http.MethodPost, "/api/agents/"+manifest.ID+"/queue", map[string]any{"text": text, "source": "ios", "submit": true, "target": identity}, &result)
			if result.Delivered || result.Item == nil {
				t.Fatalf("uncertain message was acknowledged as delivered: %+v", result)
			}
			if test.delivery != "direct" {
				if inputs.Load() != 0 {
					t.Fatalf("working message must remain queued: %+v", result)
				}
				notificationHook(t, manifest, "Stop", nil)
				waitCard(t, e, ws, manifest.ID, func(c agentCard) bool { return c.State == state.Done })
				if test.delivery == "explicit" {
					if w := e.do(http.MethodPost, "/api/agents/"+manifest.ID+"/queue/"+result.Item.ID+"/send", nil, bearer); w.Code == http.StatusOK {
						t.Fatalf("unknown explicit send returned success: %s", w.Body)
					}
				} else {
					e.s.queue.deliverAll()
				}
			}
			want, writes := ps+text+pe, int32(1)
			if test.stage == "enter" {
				want, writes = want+"\r", 2
			} else if test.stage == "partial" {
				want = want[:len(want)/2]
			}
			waitNotificationInput(t, e, manifest.ID, want)
			readScreen(t, conn, strings.TrimPrefix(strings.TrimSuffix(want, pe+"\r"), ps))
			e.s.queue.deliverAll()
			e.s.queue.deliverAll()
			if inputs.Load() != writes {
				t.Fatalf("uncertain PTY input was submitted again: writes=%d want=%d", inputs.Load(), writes)
			}
			q := getQueue(t, e, manifest.ID)
			if len(q.Items) != 1 || q.Items[0].DeliveryUnknown == "" || !strings.Contains(q.Hold, "未知") {
				t.Fatalf("PTY outcome must remain unknown: %+v", q)
			}
			path := "/api/agents/" + manifest.ID + "/queue/" + result.Item.ID + "/send"
			if w := e.do(http.MethodPost, path, nil, bearer); w.Code != http.StatusConflict || inputs.Load() != writes {
				t.Fatalf("manual send repeated uncertain PTY input: %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestMobileClaudeReplyVisibleAndNeverRepeated(t *testing.T) {
	if isolate(t) {
		return
	}
	// Claude custom "Type something" replies are sent as 3 discrete PTY writes:
	// option digit '3', bracketed paste, and Enter.
	for _, tc := range []struct {
		name       string
		lostStage  string
		wantInputs int32
		wantFull   bool
	}{
		{name: "acknowledged", wantFull: true},
		{name: "unknown", lostStage: "enter", wantInputs: 3, wantFull: true},
		{name: "unknown-first-step", lostStage: "paste", wantInputs: 1, wantFull: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var inputs atomic.Int32
			timing := Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond}
			e := newEnvUsing(t, func(token string, ws *workspace.Store, client *ptyd.Client, web fs.FS, exe string, extras ...Registrar) (*Server, error) {
				if tc.lostStage != "" {
					client = &ptyd.Client{Socket: mobileLostPTYAck(t, client.Socket, tc.lostStage, &inputs)}
				}
				return newServer(timing, token, ws, client, web, exe, extras...)
			})
			fakeAgent(t, e)
			writeExec(t, filepath.Join(filepath.Dir(e.s.Exe), "fakecc"), "#!/bin/sh\nstty raw -echo\nprintf notify-ready\nexec tee \"$HOME/input-$LOOM_RUN_ID\"\n")
			root, _ := e.repos()
			ws := e.workspace(root)
			terminal, manifest := notificationAgent(t, e, ws, root)
			identity := managedOrigin(manifest)
			askQuestion(t, manifest, "synthetic-phone-question")
			question := waitingQuestion(t, e, manifest.ID)
			if question.Terminal != terminal.ID || question.Run != manifest.ID {
				t.Fatalf("phone question changed target: %+v", question)
			}
			conn, _, err := e.dial("/api/terminals/"+terminal.ID+"/io", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.CloseNow()
			readScreen(t, conn, "notify-ready")
			const text = "synthetic phone custom reply"
			path := "/api/agents/" + manifest.ID + "/reply"
			w := e.do(http.MethodPost, path, replyBody(question, text), bearer)
			if tc.lostStage != "" {
				if w.Code == http.StatusOK || inputs.Load() != tc.wantInputs || !strings.Contains(w.Body.String(), "终端服务没响应") {
					t.Fatalf("reply with lost receipt reported success: %d %s (inputs=%d want=%d)", w.Code, w.Body, inputs.Load(), tc.wantInputs)
				}
			} else {
				var receipt map[string]string
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &receipt) != nil || receipt["status"] != "sent" || receipt["id"] != question.QuestionID {
					t.Fatalf("reply receipt: %d %s", w.Code, w.Body)
				}
			}
			want := "3"
			if tc.wantFull {
				want = "3" + ps + text + pe + "\r"
			}
			waitNotificationInput(t, e, manifest.ID, want)
			if tc.wantFull {
				output, _ := readScreen(t, conn, text)
				if strings.Count(output, text) != 1 {
					t.Fatalf("desktop reply text: %q", output)
				}
			}
			if w := e.do(http.MethodPost, path, replyBody(question, text), bearer); w.Code != http.StatusConflict {
				t.Fatalf("repeated question reply accepted: %d %s", w.Code, w.Body)
			}
			e.s.queue.deliverAll()
			waitNotificationInput(t, e, manifest.ID, want)
			if !identity.Matches(managedOrigin(manifest)) || len(getQueue(t, e, manifest.ID).Items) != 0 || tc.lostStage != "" && inputs.Load() != tc.wantInputs {
				t.Fatal("reply changed conversation, was queued, or entered Agent input twice")
			}
		})
	}
}

func TestMobileIOSAsyncQuestionNativeHandoff(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name     string
		endTurn  bool
		sendText string
	}{
		{name: "working", endTurn: false, sendText: "synthetic ios async while working"},
		{name: "post-task_complete", endTurn: true, sendText: "synthetic ios async after task complete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := startCodexAgent(t, true, func(tm *Timing) { tm.QueueEvery = time.Hour })
			mobileNativeTranscript(t, c)
			c.working()
			c.ask()
			c.waitState("waiting")
			if tc.endTurn {
				c.done()
				card := waitCard(t, c.e, c.ws, c.run, func(card agentCard) bool { return card.Ask != nil && !card.Ask.Async })
				if card.State != state.Waiting {
					t.Fatalf("unanswered async question after task_complete: %+v", card)
				}
			}
			stubScreen(t, ptyd.Screen{}, errors.New("synthetic unrecognised composer"))

			terminal, identity, boundary := mobileChatIdentity(t, c)
			res := c.post(map[string]any{
				"text":   tc.sendText,
				"submit": true,
				"source": "ios",
				"when":   "auto",
				"target": identity,
			})
			if res.Delivered || res.Steered || res.Item == nil || !res.Item.nativeAccepted() || res.Item.Text != tc.sendText || res.Queue.Pending != 0 {
				t.Fatalf("ios auto during async question %s: %+v", tc.name, res)
			}
			c.waitNative(tc.sendText)
			if calls := c.nativeCalls(); len(calls) != 1 || !strings.Contains(calls[0], "--thread="+c.thread) || !strings.Contains(calls[0], tc.sendText) {
				t.Fatalf("native calls = %q, want single handoff for %q", calls, tc.sendText)
			}
			if got := c.ptyInput(); got != "" {
				t.Fatalf("ios async handoff wrote PTY: %q", got)
			}
			assertMobileChat(t, c, terminal, tc.sendText, boundary)
		})
	}
}

func TestMobileIOSErrorAutoResumeAtIdlePrompt(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	_, m := notificationAgent(t, e, ws, root)
	notificationHook(t, m, "UserPromptSubmit", nil)
	notificationHook(t, m, "StopFailure", map[string]any{"error": "rate_limit"})
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Error })
	origin := managedOrigin(m)

	// A visible dialog on screen must still queue ios sends on state.Error.
	stubScreen(t, ptyd.Screen{Lines: []string{"❯ ", "Do you want to proceed?", "❯ 1. Yes", "  2. No"}, CursorX: 0, CursorY: 2}, nil)
	var dialogRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": "synthetic ios while dialog", "submit": true, "when": "auto", "source": "ios", "target": origin,
	}, &dialogRes)
	if dialogRes.Delivered || dialogRes.Item == nil {
		t.Fatalf("ios auto on state.Error with dialog = %+v, want queued", dialogRes)
	}
	e.api(http.MethodDelete, "/api/agents/"+m.ID+"/queue/"+dialogRes.Item.ID, nil, nil)

	// At a clean idle prompt, ios auto-send resumes directly from state.Error.
	stubScreen(t, idleScreen, nil)
	const resumeText = "synthetic ios error resume"
	var res DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": resumeText, "submit": true, "when": "auto", "source": "ios", "target": origin,
	}, &res)
	if !res.Delivered || len(res.Queue.Items) != 0 {
		t.Fatalf("ios auto on state.Error with clean idle screen = %+v, want Delivered=true", res)
	}
	waitNotificationInput(t, e, m.ID, ps+resumeText+pe+"\r")

	// A rapid second ios send before the turn updates state queues instead of colliding.
	var rapidRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": "synthetic ios rapid follow-up", "submit": true, "when": "auto", "source": "ios", "target": origin,
	}, &rapidRes)
	if rapidRes.Delivered || rapidRes.Item == nil {
		t.Fatalf("rapid second ios auto during justSubmitted = %+v, want queued", rapidRes)
	}

	// Once the run exits while a queued item is still pending (nextLive >= 0),
	// ios auto-send must still fail immediately with 409 terminal_exited (deadHold parity).
	exitedAt := time.Now().UTC()
	code0 := 0
	if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: m.LaunchID, Exited: &exitedAt, ExitCode: &code0}); err != nil {
		t.Fatal(err)
	}
	w := e.do(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{
		"text": "synthetic ios after exit", "submit": true, "when": "auto", "source": "ios", "target": origin,
	}, bearer)
	var errResp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &errResp)
	if w.Code != http.StatusConflict || errResp["code"] != "terminal_exited" || errResp["notSent"] != true {
		t.Fatalf("exited managed ios queue = %d %s, want 409 code=terminal_exited notSent:true", w.Code, w.Body)
	}
}
