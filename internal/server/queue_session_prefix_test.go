package server

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/store"
)

// Exercise the real HTTP enqueue/rollback with a kernel write failure. The
// ordinary metadata exceeds the process-local file-size limit, while the
// session document fits. Both files remain readable throughout the request.
func TestSessionQueueMigrationHTTPFailedAddition(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, outcome := range []string{"visible-unknown", "hidden-unknown", "hidden-accepted"} {
		t.Run(outcome, func(t *testing.T) {
			c := startCodexAgent(t, true, func(tm *Timing) { tm.QueueEvery = time.Hour })
			c.ask()
			c.waitState("waiting")
			manifest, err := store.Manifest(c.run)
			if err != nil {
				t.Fatal(err)
			}
			origin := managedOrigin(manifest)
			a := queueItem{ID: "attempt-prefix-a", Text: "synthetic committed native body", Submit: true, Source: "ios"}
			if err := store.Write(c.run, queueFileName, queueDoc{Items: []queueItem{a}, Notice: strings.Repeat("synthetic metadata;", 2048)}); err != nil {
				t.Fatal(err)
			}
			a.Target = &origin
			a.Native = &nativeHandoff{State: nativeUnknown, Note: nativePreparingNote, home: "/synthetic/home", terminal: "synthetic-terminal"}
			a.DeliveryUnknown = nativePreparingNote
			if outcome == "hidden-accepted" {
				a.Native.State, a.Native.Note, a.DeliveryUnknown = nativeAccepted, nativeAcceptedNote, ""
			}
			row := sessionQueueItem{Item: a, NativeHome: a.Native.home, Terminal: a.Native.terminal}
			disk := sessionQueueDoc{Version: sessionQueueState.Current, Items: []sessionQueueItem{row}}
			if strings.HasPrefix(outcome, "hidden-") {
				row.HiddenAt = time.Now().UTC()
				disk.Items, disk.Hidden = nil, []sessionQueueItem{row}
			}
			path, _ := sessionQueuePath(c.run)
			if err := sessionQueueState.Write(path, disk); err != nil {
				t.Fatal(err)
			}
			reopenNativeQueue(t, c)
			// Warm the queue so the request reaches save, not a read failure.
			q, err := c.e.s.queue.get(c.run)
			if err != nil {
				t.Fatal(err)
			}
			defer c.e.s.queue.release(c.run, q)

			var previous syscall.Rlimit
			if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &previous); err != nil {
				t.Fatal(err)
			}
			limited := previous
			limited.Cur = 8192
			sig := make(chan os.Signal, 1)
			signal.Notify(sig, syscall.SIGXFSZ)
			defer signal.Stop(sig)
			if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limited); err != nil {
				t.Fatal(err)
			}
			url := "/api/agents/" + c.run + "/queue"
			const rejected = "synthetic rejected HTTP addition"
			w := func() *httptest.ResponseRecorder {
				defer func() {
					if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &previous); err != nil {
						t.Fatal(err)
					}
				}()
				return c.e.do(http.MethodPost, url, map[string]any{"text": rejected, "submit": true, "source": "ios", "when": "queue", "target": origin}, bearer, func(r *http.Request) { r.Header.Set(attemptHeader, "prefix-rejected-b") })
			}()
			if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), syscall.EFBIG.Error()) {
				t.Fatalf("ordinary write fault not reached: %d %s", w.Code, w.Body)
			}
			q.mu.Lock()
			inMemory := slices.ContainsFunc(q.doc.Items, func(it queueItem) bool { return it.Text == rejected })
			q.mu.Unlock()
			if inMemory {
				t.Fatal("HTTP failure did not roll back the enqueue")
			}
			var recovered runQueue
			if err := recovered.load(c.run); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if slices.ContainsFunc(recovered.doc.Items, func(it queueItem) bool { return it.Text == rejected }) || bytes.Contains(raw, []byte(rejected)) {
				t.Fatalf("HTTP 500 resurrected rejected B from disk: %s", raw)
			}
			retained := recovered.hidden
			if outcome == "visible-unknown" {
				if len(recovered.doc.Items) != 1 || recovered.doc.Items[0].Native == nil {
					t.Fatalf("native history lost: %+v", recovered.doc.Items)
				}
				retained = []sessionQueueItem{{Item: recovered.doc.Items[0], NativeHome: recovered.doc.Items[0].Native.home, Terminal: recovered.doc.Items[0].Native.terminal}}
			}
			if len(retained) != 1 || retained[0].Item.Text != a.Text || retained[0].Item.Native == nil || retained[0].Item.Native.State != a.Native.State || retained[0].Item.DeliveryUnknown != a.DeliveryUnknown || retained[0].Item.Target == nil || !retained[0].Item.Target.Matches(origin) || retained[0].NativeHome != row.NativeHome || retained[0].Terminal != row.Terminal {
				t.Fatalf("native body/outcome/identity lost: %+v", retained)
			}
			reopenNativeQueue(t, c)
			if outcome == "visible-unknown" {
				c.e.api(http.MethodDelete, url+"/"+a.ID+"/native", nil, nil)
			}
			c.record("response_item", map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "<send_user_message_question_reply>synthetic answer</send_user_message_question_reply>"}}})
			c.done()
			c.waitState("done")
			c.e.s.queue.deliverAll()
			if len(c.nativeCalls()) != 0 || c.ptyInput() != "" {
				t.Fatalf("failed addition or native A replayed: native=%q PTY=%q", c.nativeCalls(), c.ptyInput())
			}
			t.Logf("HTTP=500 ordinary=EFBIG memory_B=false disk_B=false retained_A=%s native_calls=0 PTY_bytes=0", outcome)
		})
	}
}

// The protective write must preserve every previously committed session body,
// including sendable/later input and PTY claims. Candidate edits and additions
// become durable only after the ordinary barrier and the final session write.
func TestSessionQueueMigrationCommittedSnapshot(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, phase := range []string{"ordinary-failed", "ordinary-committed", "final-session-failed", "complete"} {
		t.Run(phase, func(t *testing.T) {
			run := "migration-snapshot-" + phase
			testRun(t, run)
			origin := &terminalAgentIdentity{Run: run, Engine: "codex", Session: "synthetic-thread"}
			a := queueItem{ID: "a", Text: "synthetic ordinary input", Submit: true}
			if err := store.Write(run, queueFileName, queueDoc{Items: []queueItem{a}}); err != nil {
				t.Fatal(err)
			}
			pending := queueItem{ID: "pending", Text: "synthetic committed pending", Target: origin}
			pty := queueItem{ID: "pty", Text: "synthetic committed PTY claim", Target: origin, DeliveryUnknown: errPTYInFlight.Error()}
			later := queueItem{ID: "later", Text: "synthetic committed later", Target: origin, NotBefore: time.Now().UTC().Add(time.Hour)}
			hidden := sessionQueueItem{Item: queueItem{ID: "hidden", Text: "synthetic committed hidden", Target: origin, Native: &nativeHandoff{State: nativeAccepted, Note: nativeAcceptedNote}}, HiddenAt: time.Now().UTC()}
			path, _ := sessionQueuePath(run)
			if err := sessionQueueState.Write(path, sessionQueueDoc{Version: sessionQueueState.Current, Items: []sessionQueueItem{{Position: 1, Item: pending}, {Position: 2, Item: pty}}, Later: []sessionQueueItem{{Item: later}}, Hidden: []sessionQueueItem{hidden}}); err != nil {
				t.Fatal(err)
			}
			var q runQueue
			if err := q.load(run); err != nil {
				t.Fatal(err)
			}
			a.Target = origin
			a.Native = &nativeHandoff{State: nativeUnknown, Note: nativePreparingNote, home: "/synthetic/home", terminal: "synthetic-terminal"}
			a.DeliveryUnknown = nativePreparingNote
			q.doc.Items[0] = a
			committedItems, committedLater, committedHidden := slices.Clone(q.doc.Items), slices.Clone(q.later), slices.Clone(q.hidden)
			q.doc.Items[1].Text = "synthetic candidate edit"
			q.doc.Items = append(q.doc.Items, queueItem{ID: "b", Text: "synthetic candidate addition", Target: origin})
			q.later[0].Text = "synthetic candidate later edit"
			q.later = append(q.later, queueItem{ID: "new-later", Text: "synthetic candidate later addition", Target: origin, NotBefore: later.NotBefore})
			assertRecovered := func(complete bool) {
				t.Helper()
				var recovered runQueue
				if err := recovered.load(run); err != nil {
					t.Fatal(err)
				}
				items, scheduled := committedItems, committedLater
				if complete {
					items, scheduled = q.doc.Items, q.later
				}
				if !reflect.DeepEqual(recovered.doc.Items, items) || !reflect.DeepEqual(recovered.later, scheduled) || !reflect.DeepEqual(recovered.hidden, committedHidden) {
					t.Fatalf("durable prefix changed committed input (complete=%v): items=%+v later=%+v hidden=%+v", complete, recovered.doc.Items, recovered.later, recovered.hidden)
				}
			}
			stopped := errors.New("synthetic stop at " + phase)
			calls := 0
			err := q.saveSession(run, func() error {
				calls++
				assertRecovered(false)
				if phase == "ordinary-failed" {
					return stopped
				}
				doc := q.doc
				doc.Items = withoutSession(doc.Items)
				if err := store.Write(run, queueFileName, doc); err != nil {
					return err
				}
				assertRecovered(false)
				if phase == "ordinary-committed" {
					return stopped
				}
				if phase == "final-session-failed" {
					if err := os.Rename(path, path+".prefix"); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(path, 0700); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			})
			if calls != 1 {
				t.Fatalf("ordinary barrier calls=%d", calls)
			}
			switch phase {
			case "complete":
				if err != nil {
					t.Fatal(err)
				}
			case "final-session-failed":
				if err == nil || !strings.Contains(err.Error(), sessionQueueFile) {
					t.Fatalf("final session fault not reached: %v", err)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(path+".prefix", path); err != nil {
					t.Fatal(err)
				}
			default:
				if !errors.Is(err, stopped) {
					t.Fatalf("checkpoint not reached: %v", err)
				}
			}
			assertRecovered(phase == "complete")
		})
	}
}
