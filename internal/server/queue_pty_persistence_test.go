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
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/statefile"
	"loom/internal/workspace"
)

// Forward guarded input to a real private ptyd. The callback runs after the
// PTY accepted the bytes and before the server receives its acknowledgement.
func ptyPersistenceProxy(t *testing.T, socket string, input func(ptyd.Request) bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "persist.sock")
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
					if json.Unmarshal(data, &request) != nil || ptyd.WriteFrame(upstream, kind, data) != nil {
						return
					}
					kind, reply, err := ptyd.ReadFrame(upstream)
					if err != nil {
						return
					}
					if request.Op == "input-agent" && !input(request) {
						return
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
		for c := range connections {
			c.Close()
		}
		mu.Unlock()
		workers.Wait()
	})
	return path
}

func TestPTYReceiptSaveFailureNeverReplays(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, delivery := range []string{"queued", "direct", "manual", "enter-only"} {
		for _, stage := range []string{"paste-unknown", "paste-held", "enter-unknown", "enter-accepted"} {
			if delivery == "enter-only" && strings.HasPrefix(stage, "paste-") {
				continue
			}
			t.Run(delivery+"/"+stage, func(t *testing.T) {
				var inputs atomic.Int32
				var armed atomic.Bool
				var injected atomic.Bool
				fault := make(chan error, 1)
				timing := Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond}
				e := newEnvUsing(t, func(token string, ws *workspace.Store, client *ptyd.Client, web fs.FS, exe string, extras ...Registrar) (*Server, error) {
					proxy := ptyPersistenceProxy(t, client.Socket, func(req ptyd.Request) bool {
						inputs.Add(1)
						if !armed.Load() || strings.HasPrefix(stage, "paste-") == (string(req.Data) == "\r") || !injected.CompareAndSwap(false, true) {
							return true
						}
						dir, err := store.Dir(req.Run)
						path := filepath.Join(dir, queueFileName)
						if err == nil {
							err = os.Rename(path, path+".checkpoint")
							if errors.Is(err, os.ErrNotExist) {
								err = nil
							}
						}
						if err == nil {
							err = os.Mkdir(path, 0700) // every receipt write now fails
						}
						fault <- err
						return stage == "enter-accepted" || stage == "paste-held"
					})
					return newServer(timing, token, ws, &ptyd.Client{Socket: proxy}, web, exe, extras...)
				})
				fakeAgent(t, e)
				writeExec(t, filepath.Join(filepath.Dir(e.s.Exe), "fakecc"), "#!/bin/sh\nstty raw -echo\nprintf notify-ready\nexec tee \"$HOME/input-$LOOM_RUN_ID\"\n")
				root, _ := e.repos()
				ws := e.workspace(root)
				terminal, manifest := notificationAgent(t, e, ws, root)
				identity := managedOrigin(manifest)
				notificationHook(t, manifest, "UserPromptSubmit", nil)
				waitCard(t, e, ws, manifest.ID, func(c agentCard) bool { return c.State == state.Working })
				stubScreen(t, idleScreen, nil)
				if stage == "paste-held" {
					old := resumeScreen
					t.Cleanup(func() { resumeScreen = old })
					resumeScreen = func(_ *Server, _ string) (ptyd.Screen, error) {
						if injected.Load() {
							return permissionScreen, nil
						}
						return idleScreen, nil
					}
				}
				const text = "synthetic crash-boundary PTY instruction"
				base := "/api/agents/" + manifest.ID + "/queue"
				const id = "pty-checkpoint-message"
				opt := DeliverOptions{ID: id, Source: "ios", Submit: true, User: true, Target: &identity}
				if delivery != "direct" {
					res, err := e.s.Deliver(manifest.ID, text, opt)
					if err != nil || res.Delivered || res.Item == nil {
						t.Fatalf("enqueue: %+v %v", res, err)
					}
					// Set up the existing pasted-head contract, without submitting
					// it. The tested operation must send only its missing Enter.
					if delivery == "enter-only" {
						if err := e.s.writeAgentInput(ptyBoundaryInfo(t, e, terminal.ID), bracketedPaste(text), true); err != nil {
							t.Fatal(err)
						}
						q, err := e.s.queue.get(manifest.ID)
						if err != nil {
							t.Fatal(err)
						}
						q.mu.Lock()
						err = q.keepPasted(manifest.ID, q.doc.Items[0], &pastedMark{At: time.Now(), Engine: "claude"})
						q.mu.Unlock()
						e.s.queue.release(manifest.ID, q)
						if err != nil {
							t.Fatal(err)
						}
						rule := strings.Repeat("─", 40)
						stubScreen(t, ptyd.Screen{Lines: []string{rule, "❯ " + text, rule}, CursorX: 2 + len(text), CursorY: 1}, nil)
					}
				}
				notificationHook(t, manifest, "Stop", nil)
				waitCard(t, e, ws, manifest.ID, func(c agentCard) bool { return c.State == state.Done })
				armed.Store(true)
				switch delivery {
				case "direct":
					res, err := e.s.Deliver(manifest.ID, text, opt)
					if err == nil || res.Delivered {
						t.Fatalf("receipt persistence failure falsely succeeded: %+v %v", res, err)
					}
				case "queued":
					terms, err := e.s.agentTerminals()
					if err != nil {
						t.Fatal(err)
					}
					if _, err := e.s.queue.deliverReady(manifest.ID, terms); err == nil {
						t.Fatal("automatic receipt failure was hidden")
					}
				default:
					if w := e.do(http.MethodPost, base+"/"+id+"/send", nil, bearer); w.Code == http.StatusOK {
						t.Fatalf("manual receipt failure falsely succeeded: %s", w.Body)
					}
				}
				if !injected.Load() {
					t.Fatal("fixture did not reach the PTY side effect")
				}
				if err := <-fault; err != nil {
					t.Fatal(err)
				}
				want := ps + text + pe
				if !strings.HasPrefix(stage, "paste-") {
					want += "\r"
				}
				waitNotificationInput(t, e, manifest.ID, want)
				writes := inputs.Load()
				dir, _ := store.Dir(manifest.ID)
				path := filepath.Join(dir, queueFileName)
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(path+".checkpoint", path); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
				if stage == "paste-held" {
					stubScreen(t, idleScreen, nil) // permission answered before the retry
				}
				// A fresh owner reads only the durable checkpoint, discarding all
				// volatile sent IDs and unknown/error state from the failed call.
				q, err := e.s.queue.get(manifest.ID)
				if err != nil {
					t.Fatal(err)
				}
				q.mu.Lock()
				err = q.load(manifest.ID)
				checkpoint := q.doc
				q.mu.Unlock()
				e.s.queue.release(manifest.ID, q)
				if err != nil {
					t.Fatal(err)
				}
				res, err := e.s.Deliver(manifest.ID, text, opt)
				if err != nil {
					t.Fatal(err)
				}
				manual := e.do(http.MethodPost, base+"/"+id+"/send", nil, bearer)
				if inputs.Load() != writes {
					t.Fatalf("checkpoint replay duplicated PTY input: before=%d after=%d", writes, inputs.Load())
				}
				if len(checkpoint.Items) != 1 || checkpoint.Items[0].ID != id || checkpoint.Items[0].DeliveryUnknown == "" || checkpoint.Items[0].Target == nil || !identity.Matches(*checkpoint.Items[0].Target) {
					t.Fatalf("restart lost its durable unknown claim: %+v", checkpoint)
				}
				if res.Delivered || manual.Code != http.StatusConflict {
					t.Fatalf("reloaded unknown acknowledged or sent: %+v, manual=%d %s", res, manual.Code, manual.Body)
				}
				// A later message keeps its FIFO position behind the unknown one.
				opt.ID = "after-unknown"
				res, err = e.s.Deliver(manifest.ID, "synthetic later message", opt)
				if err != nil || res.Delivered {
					t.Fatalf("FIFO behind unknown: %+v %v", res, err)
				}
				e.s.queue.deliverAll()
				e.s.queue.deliverAll()
				if w := e.do(http.MethodPost, base+"/"+id+"/send", nil, bearer); w.Code != http.StatusConflict {
					t.Fatalf("manual replay after reload: %d %s", w.Code, w.Body)
				}
				if inputs.Load() != writes {
					t.Fatalf("checkpoint replay duplicated PTY input: before=%d after=%d", writes, inputs.Load())
				}
				waitNotificationInput(t, e, manifest.ID, want)
				current, err := e.s.PTY.Get(terminal.ID)
				if err != nil || agentOf(current).Launch != manifest.LaunchID || agentOf(current).Run != manifest.ID {
					t.Fatalf("PTY identity changed: %+v %v", current, err)
				}
				t.Logf("%s: persisted unknown, original input once (%d PTY writes), same run/native/terminal, FIFO blocked", delivery+"/"+stage, writes)
			})
		}
	}
}

func ptyBoundaryInfo(t *testing.T, e *env, id string) ptyd.Info {
	t.Helper()
	info, err := e.s.PTY.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func TestPTYPreInputSaveFailureWritesNothing(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, delivery := range []string{"queued", "direct", "manual", "enter-only"} {
		for _, file := range []string{queueFileName, sessionQueueFile} {
			t.Run(delivery+"/"+file, func(t *testing.T) {
				e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
				root, _ := e.repos()
				ws := e.workspace(root)
				terminal, m := notificationAgent(t, e, ws, root)
				notificationHook(t, m, "UserPromptSubmit", nil)
				waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })
				stubScreen(t, idleScreen, nil)
				const text, id = "synthetic no-input on disk failure", "before-input"
				// Ordinary target-less entries exercise the move out of queue.json.
				opt := DeliverOptions{ID: id, Source: "ios", User: true, Submit: true}
				want := ""
				if delivery != "direct" {
					if _, err := e.s.Deliver(m.ID, text, opt); err != nil {
						t.Fatal(err)
					}
				}
				q, err := e.s.queue.get(m.ID) // keep the loaded owner through the fault
				if err != nil {
					t.Fatal(err)
				}
				defer e.s.queue.release(m.ID, q)
				if delivery == "enter-only" {
					if err := e.s.writeAgentInput(ptyBoundaryInfo(t, e, terminal.ID), bracketedPaste(text), true); err != nil {
						t.Fatal(err)
					}
					q.mu.Lock()
					err := q.keepPasted(m.ID, q.doc.Items[0], &pastedMark{At: time.Now(), Engine: "claude"})
					q.mu.Unlock()
					if err != nil {
						t.Fatal(err)
					}
					want = ps + text + pe
					rule := strings.Repeat("─", 40)
					stubScreen(t, ptyd.Screen{Lines: []string{rule, "❯ " + text, rule}, CursorX: 2 + len(text), CursorY: 1}, nil)
				}
				notificationHook(t, m, "Stop", nil)
				waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Done })
				beforeInput := ptyBoundaryInfo(t, e, terminal.ID).InputAt
				dir, _ := store.Dir(m.ID)
				path := filepath.Join(dir, file)
				err = os.Rename(path, path+".before")
				existed := err == nil
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
				base := "/api/agents/" + m.ID + "/queue/" + id + "/send"
				switch delivery {
				case "direct":
					res, err := e.s.Deliver(m.ID, text, opt)
					if err == nil || res.Delivered || !strings.Contains(err.Error(), "没有写入") {
						t.Fatalf("failed claim was not an explicit no-input failure: %+v %v", res, err)
					}
				case "queued":
					terms, err := e.s.agentTerminals()
					if err != nil {
						t.Fatal(err)
					}
					if n, err := e.s.queue.deliverReady(m.ID, terms); n != 0 || err == nil || !strings.Contains(err.Error(), "没有写入") {
						t.Fatalf("automatic failed claim: %d %v", n, err)
					}
				default:
					if w := e.do(http.MethodPost, base, nil, bearer); w.Code == http.StatusOK || !strings.Contains(w.Body.String(), "没有写入") {
						t.Fatalf("manual failed claim: %d %s", w.Code, w.Body)
					}
				}
				if after := ptyBoundaryInfo(t, e, terminal.ID).InputAt; !after.Equal(beforeInput) {
					t.Fatalf("failed persistence reached the PTY: before=%v after=%v", beforeInput, after)
				}
				waitNotificationInput(t, e, m.ID, want)
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if existed {
					if err := os.Rename(path+".before", path); err != nil {
						t.Fatal(err)
					}
				}
				q.mu.Lock()
				err = q.load(m.ID)
				doc := q.doc
				q.mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
				if delivery == "direct" {
					if len(doc.Items) != 0 {
						t.Fatalf("unaccepted direct input was retained: %+v", doc)
					}
				} else if len(doc.Items) != 1 || doc.Items[0].ID != id || doc.Items[0].DeliveryUnknown != "" || (doc.Items[0].Pasted != nil) != (delivery == "enter-only") {
					t.Fatalf("failed claim changed the original queue: %+v", doc)
				}
				t.Logf("%s/%s: zero new PTY bytes; original queue preserved", delivery, file)
			})
		}
	}
}

func TestPTYSuccessReceiptSurvivesReload(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, delivery := range []string{"queued", "direct", "manual", "ordinary", "user-now"} {
		t.Run(delivery, func(t *testing.T) {
			e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
			root, _ := e.repos()
			ws := e.workspace(root)
			terminal, m := notificationAgent(t, e, ws, root)
			identity := managedOrigin(m)
			stubScreen(t, idleScreen, nil)
			const text, id = "synthetic successful receipt", "successful-input"
			opt := DeliverOptions{ID: id, Source: "ios", User: true, Submit: true, Target: &identity}
			if delivery == "ordinary" {
				opt.Target = nil
			}
			notificationHook(t, m, "UserPromptSubmit", nil)
			waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })
			if delivery != "direct" && delivery != "user-now" {
				if _, err := e.s.Deliver(m.ID, text, opt); err != nil {
					t.Fatal(err)
				}
			}
			notificationHook(t, m, "Stop", nil)
			waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Done })
			switch delivery {
			case "direct", "user-now":
				if delivery == "user-now" {
					opt.When = "now"
				}
				if res, err := e.s.Deliver(m.ID, text, opt); err != nil || !res.Delivered {
					t.Fatalf("successful direct write: %+v %v", res, err)
				}
			case "manual":
				e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue/"+id+"/send", nil, nil)
			default:
				e.s.queue.deliverAll()
			}
			waitNotificationInput(t, e, m.ID, ps+text+pe+"\r")
			q, err := e.s.queue.get(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			q.mu.Lock()
			err = q.load(m.ID)
			doc := q.doc
			q.mu.Unlock()
			e.s.queue.release(m.ID, q)
			if err != nil || len(doc.Items) != 0 || !slices.Contains(doc.Sent, id) {
				t.Fatalf("receipt must identify this exact message after reload: %+v %v", doc, err)
			}
			beforeInput := ptyBoundaryInfo(t, e, terminal.ID).InputAt
			res, err := e.s.Deliver(m.ID, text, opt)
			if err != nil || !res.Delivered || res.Item != nil {
				t.Fatalf("stable ID did not return the persisted receipt: %+v %v", res, err)
			}
			e.s.queue.deliverAll()
			if after := ptyBoundaryInfo(t, e, terminal.ID).InputAt; !after.Equal(beforeInput) {
				t.Fatalf("successful receipt repeated the input: before=%v after=%v", beforeInput, after)
			}
			waitNotificationInput(t, e, m.ID, ps+text+pe+"\r")
		})
	}
}

// v1 readers that know deliveryUnknown must hold it; the native worker's v2
// format also stops earlier session-queue readers before they can ignore that
// field. Exercise the actual statefile/loadSession gate, preserving the file.
func TestPTYCheckpointReaderNoReplay(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
			root, _ := e.repos()
			ws := e.workspace(root)
			terminal, m := notificationAgent(t, e, ws, root)
			identity := managedOrigin(m)
			notificationHook(t, m, "UserPromptSubmit", nil)
			notificationHook(t, m, "Stop", nil)
			waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Done })
			stubScreen(t, idleScreen, nil)
			const text, id = "synthetic persisted pre-input claim", "claimed-input"
			q, err := e.s.queue.get(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			q.mu.Lock()
			_, err = q.claimPTY(m.ID, queueItem{ID: id, Text: text, Submit: true, Source: "ios", Target: &identity})
			q.loaded = false
			q.mu.Unlock()
			e.s.queue.release(m.ID, q)
			if err != nil {
				t.Fatal(err)
			}
			path, _ := sessionQueuePath(m.ID)
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var doc map[string]json.RawMessage
			if err := json.Unmarshal(b, &doc); err != nil {
				t.Fatal(err)
			}
			doc["version"] = json.RawMessage(strconv.Itoa(version))
			b, err = json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, b, 0600); err != nil {
				t.Fatal(err)
			}
			var ordinary queueDoc
			if err := store.Read(m.ID, queueFileName, &ordinary); err != nil || len(ordinary.Items) != 0 {
				t.Fatalf("legacy queue.json can replay the claim: %+v %v", ordinary, err)
			}
			beforeInput := ptyBoundaryInfo(t, e, terminal.ID).InputAt
			terms, err := e.s.agentTerminals()
			if err != nil {
				t.Fatal(err)
			}
			n, err := e.s.queue.deliverReady(m.ID, terms)
			if version > sessionQueueState.Current {
				var ro *statefile.ReadOnlyError
				if n != 0 || !errors.As(err, &ro) {
					t.Fatalf("old reader must refuse the v2 claim: %d %v", n, err)
				}
				after, readErr := os.ReadFile(path)
				if readErr != nil || string(after) != string(b) {
					t.Fatalf("old reader changed a newer checkpoint: %s %v", after, readErr)
				}
			} else if n != 0 || err != nil {
				t.Fatalf("unknown claim must block delivery: %d %v", n, err)
			}
			if w := e.do(http.MethodPost, "/api/agents/"+m.ID+"/queue/"+id+"/send", nil, bearer); w.Code == http.StatusOK {
				t.Fatalf("reader manually replayed a claim: %s", w.Body)
			}
			if after := ptyBoundaryInfo(t, e, terminal.ID).InputAt; !after.Equal(beforeInput) {
				t.Fatalf("reader replayed PTY input: before=%v after=%v", beforeInput, after)
			}
			waitNotificationInput(t, e, m.ID, "")
		})
	}
}
