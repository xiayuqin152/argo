package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/apierr"
	"loom/internal/argocli"
	"loom/internal/auth"
	"loom/internal/ptyd/ptydtest"
)

func boundaryText(pattern string, limit int) string {
	return strings.Repeat(pattern, limit/len(pattern))
}

func boundaryQueue(pattern string, native, ordinary, later int) queueView {
	identity := terminalAgentIdentity{Run: "boundary-run", Engine: "codex", Session: "original-thread"}
	v := queueView{Run: identity.Run, Items: []queueItem{}, Later: []queueItem{}, Pending: ordinary + later, NativeHistory: native}
	for i := 0; i < native+ordinary+later; i++ {
		maxText := queueMaxText
		if i < native {
			maxText = 100 << 10
		}
		it := queueItem{ID: fmt.Sprintf("item-%03d", i), Text: boundaryText(pattern, maxText), Source: "ios", Submit: true,
			Created: time.Date(2026, 11, 16, 0, 0, i, 0, time.UTC), Target: &identity}
		if i < native {
			it.Native = &nativeHandoff{State: nativeAccepted, Note: nativeAcceptedNote}
		}
		if i < native+ordinary {
			v.Items = append(v.Items, it)
		} else {
			it.NotBefore = time.Now().UTC().Add(time.Duration(i+1) * time.Hour)
			v.Later = append(v.Later, it)
		}
	}
	return v
}

func TestQueueBoundedScoutPayloadsAndMetadata(t *testing.T) {
	for _, pattern := range []string{"A", "readable English sentence. ", "中", "\"\\", "<&>"} {
		t.Run(fmt.Sprintf("pattern-%x", pattern), func(t *testing.T) {
			// Include old queues whose items and later exceed the newer total
			// admission limit. Existing data must remain readable in full order.
			v := boundaryQueue(pattern, 50, 50, 30)
			long := boundaryText(pattern, 100<<10)
			// Distinct long metadata forces adaptive total-budget reduction,
			// beyond merely clipping the duplicated receipt item.
			for i := range v.Items {
				v.Items[i].Origin = &QueueOrigin{Kind: "review", Switch: "reviewHandoff", Ref: "note:original-reference", Label: long, Why: long}
			}
			v.Hold, v.Notice, v.LaterError = long, long, long
			v.PastedOut = &pastedOut{ID: "last-paste", Text: long}
			v.Items[0].Native.State = nativeUnknown
			v.Items[0].Native.Note, v.Items[0].DeliveryUnknown = long, long
			v.Items[0].Pasted = &pastedMark{Engine: "codex", Path: "/synthetic/original.jsonl", Placeholder: long, Offset: 123}
			before := cloneQueueView(v)
			binding := queueReadBinding{WS: "workspace-example", Identity: *v.Items[0].Target}
			for _, receipt := range []bool{false, true} {
				var input any = v
				if receipt {
					input = DeliverResult{Item: &v.Items[0], Queue: v, Note: long}
				}
				body, err := boundedQueueBody(context.Background(), input, binding)
				if err != nil || len(body) >= queuePreviewBytes || !utf8.Valid(body) {
					t.Fatalf("bounded receipt=%v: bytes=%d err=%v", receipt, len(body), err)
				}
				var root struct {
					queuePreviewView
					Queue     queuePreviewView `json:"queue"`
					Item      queuePreviewItem `json:"item"`
					Bounded   bool             `json:"bounded"`
					ByteLimit int              `json:"byteLimit"`
				}
				if err := json.Unmarshal(body, &root); err != nil || !root.Bounded || root.ByteLimit != queuePreviewBytes {
					t.Fatalf("invalid preview: %v", err)
				}
				out := root.queuePreviewView
				if receipt {
					out = root.Queue
					if !slices.Contains(root.Item.TruncatedFields, "text") || !slices.Contains(root.TruncatedFields, "note") {
						t.Fatal("receipt item/note was not marked")
					}
				}
				if len(out.Items) != 100 || len(out.Later) != 30 || out.Pending != 80 || out.NativeHistory != 50 || out.queueReadBinding != binding {
					t.Fatal("entries, counts or current identity changed")
				}
				for i, it := range append(slices.Clone(out.Items), out.Later...) {
					original := append(slices.Clone(v.Items), v.Later...)[i]
					if it.ID != original.ID || !reflect.DeepEqual(it.Target, original.Target) || !slices.Contains(it.TruncatedFields, "text") || !utf8.ValidString(it.Text) {
						t.Fatalf("identity, ordering or truncation marker changed at %d", i)
					}
				}
				if !reflect.DeepEqual(out.Items[0].TruncatedFields, []string{"text", "deliveryUnknown", "native.note", "origin.label", "origin.why", "pasted.placeholder"}) ||
					!reflect.DeepEqual(out.TruncatedFields, []string{"hold", "notice", "laterError", "pastedOut.text"}) ||
					out.Items[0].Native.State != nativeUnknown || out.Items[0].Origin.Ref != v.Items[0].Origin.Ref || out.Items[0].Pasted.Path != v.Items[0].Pasted.Path {
					t.Fatal("metadata lost its exact markers or actionable reference")
				}
				if !reflect.DeepEqual(v, before) {
					t.Fatal("serialization mutated original queue text or metadata")
				}
				t.Logf("pattern=%x receipt=%v items=100 later=30 encodedBytes=%d", pattern, receipt, len(body))
			}
		})
	}
}

// This fixture has no TCP listener or terminal/CLI process. Only an empty,
// isolated Unix-socket ptyd answers metadata reads; Native fails any input.
func boundedQueueFixture(t *testing.T) (*Server, *http.ServeMux, string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	base, err := os.MkdirTemp("/tmp", "queue-preview-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	s := &Server{Token: testToken, PTY: ptydtest.Start(t, filepath.Join(base, "pty.sock")), attempts: newAttemptCache()}
	s.Native = nativeHandoffFunc(func(context.Context, NativeMessage) (bool, error) {
		t.Fatal("read/preview unexpectedly handed text to native")
		return false, nil
	})
	s.agents = newAgentHub(s)
	s.queue = newQueueHub(s)
	t.Cleanup(s.queue.untext)
	run := "boundary-run"
	testRun(t, run)
	if err := store.Write(run, "binding.json", providers.Binding{SessionID: "current-thread"}); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s.registerQueue(mux)
	return s, mux, run
}

func boundaryRequest(mux http.Handler, method, path string, body any, attempt string, opts ...reqOpt) *httptest.ResponseRecorder {
	data, _ := json.Marshal(body)
	r := httptest.NewRequest(method, path, bytes.NewReader(data))
	r.Host = "127.0.0.1:26420"
	if attempt != "" {
		r.Header.Set(attemptHeader, attempt)
	}
	for _, opt := range opts {
		opt(r)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}

// Regression for the independently reproduced HTTP/auth/registered-route
// defect: URL.Query discarded these malformed parameters and admitted a real
// scheduled write. Check both in-memory state and unchanged persisted bytes.
func TestQueueBoundedMalformedParameterIsRejectedBeforeWrite(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, query := range []string{"bounded=%zz", "bounded=1&bounded=%zz", "bounded=1;bounded=0"} {
		t.Run(query, func(t *testing.T) {
			s, mux, run := boundedQueueFixture(t)
			handler := auth.New(testToken, nil).Wrap(mux)
			q, err := s.queue.get(run)
			if err != nil {
				t.Fatal(err)
			}
			defer s.queue.release(run, q)
			if err := q.save(run); err != nil {
				t.Fatal(err)
			}
			if err := q.saveLater(run); err != nil {
				t.Fatal(err)
			}
			dir, _ := store.Dir(run)
			before := map[string][]byte{}
			missing := map[string]bool{}
			for _, name := range []string{queueFileName, laterFileName} {
				before[name], err = os.ReadFile(filepath.Join(dir, name))
				missing[name] = os.IsNotExist(err)
				if err != nil && !missing[name] {
					t.Fatal(err)
				}
			}
			nativeCalls := 0
			s.Native = nativeHandoffFunc(func(context.Context, NativeMessage) (bool, error) {
				nativeCalls++
				return true, nil
			})
			body := map[string]any{"text": "synthetic malformed preview must not enqueue", "source": "ios", "submit": true, "notBefore": time.Now().UTC().Add(time.Hour)}
			w := boundaryRequest(handler, "POST", "/api/agents/"+run+"/queue?"+query, body, "review-malformed-bounded-attempt", bearer)
			items, later := len(q.doc.Items), len(q.later)
			var response struct {
				Bounded bool   `json:"bounded"`
				Error   string `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			t.Logf("QUERY_EVIDENCE query=%q HTTP=%d items=%d later=%d bounded=%v attempts=%d nativeCalls=%d", query, w.Code, items, later, response.Bounded, len(s.attempts.m), nativeCalls)
			if w.Code != http.StatusBadRequest || items != 0 || later != 0 {
				t.Fatalf("MALFORMED_BOUNDED_EXECUTED_WRITE query=%q HTTP=%d items=%d later=%d bounded=%v", query, w.Code, items, later, response.Bounded)
			}
			if response.Error == "" || len(s.attempts.m) != 0 || nativeCalls != 0 {
				t.Fatal("invalid query reached the attempt/delivery handler or lost its explicit error")
			}
			handlerCalls := 0
			probe := boundedQueueResponse(func(http.ResponseWriter, *http.Request) { handlerCalls++ })
			if probeResponse := boundaryRequest(probe, "POST", "/?"+query, nil, ""); probeResponse.Code != 400 || handlerCalls != 0 {
				t.Fatal("invalid query called the wrapped handler before refusal")
			}
			t.Logf("HANDLER_EVIDENCE query=%q handlerCalls=%d", query, handlerCalls)
			for name, original := range before {
				after, err := os.ReadFile(filepath.Join(dir, name))
				if missing[name] != os.IsNotExist(err) || err != nil && !os.IsNotExist(err) || !bytes.Equal(original, after) {
					t.Fatalf("invalid query changed persisted queue %s: %v", name, err)
				}
			}
		})
	}
}

func TestQueueBoundedQueryEncodingModesReplayAndFullReads(t *testing.T) {
	if isolate(t) {
		return
	}
	s, mux, run := boundedQueueFixture(t)
	handler := auth.New(testToken, nil).Wrap(mux)
	base := "/api/agents/" + run + "/queue"
	text := strings.Repeat("synthetic 中 <&> \" \\ text\n", 2000)
	at := time.Now().UTC().Add(time.Hour)
	body := map[string]any{"text": text, "source": "ios", "submit": true, "notBefore": at}
	var id string
	// Both directions share the original attempt even when bounded's name
	// and value are percent-encoded. The legacy representation stays full.
	for i, firstBounded := range []bool{false, true} {
		attempt := fmt.Sprintf("query-mode-attempt-%d", i)
		for j, bounded := range []bool{firstBounded, !firstBounded} {
			query := ""
			if bounded {
				query = "?bounded=1"
				if j == 0 {
					query = "?%62ounded=%31"
				}
			}
			w := boundaryRequest(handler, "POST", base+query, body, attempt, bearer)
			var result queuePreviewResult
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Item == nil || result.Bounded != bounded || len(result.Queue.Later) != i+1 || result.Queue.Pending != i+1 || result.Queue.NativeHistory != 0 {
				t.Fatalf("valid mode/replay: first=%v round=%d code=%d", firstBounded, j, w.Code)
			}
			if result.Item.Source != "ios" || !result.Item.Submit || !result.Item.NotBefore.Equal(at) || result.Item.Target != nil || result.Item.Native != nil {
				t.Fatal("query decoding changed item status or identity")
			}
			if bounded {
				if result.ByteLimit != queuePreviewBytes || w.Body.Len() >= queuePreviewBytes || !slices.Contains(result.Item.TruncatedFields, "text") || result.Queue.WS != "ws1" || result.Queue.Identity.Run != run {
					t.Fatal("valid encoded bounded mode lost its markers, budget or binding")
				}
			} else if result.Item.Text != text || bytes.Contains(w.Body.Bytes(), []byte(`"bounded"`)) || bytes.Contains(w.Body.Bytes(), []byte(`"truncatedFields"`)) {
				t.Fatal("legacy replay became a preview")
			}
			if j == 0 {
				id = result.Item.ID
			} else if result.Item.ID != id || w.Header().Get("X-Loom-Duplicate") != "1" {
				t.Fatal("mode switch changed the attempt or item ID")
			}
		}
	}
	q, err := s.queue.get(run)
	if err != nil {
		t.Fatal(err)
	}
	defer s.queue.release(run, q)
	dir, _ := store.Dir(run)
	// HTTP attempt bindings keep scheduled items in the versioned session
	// document; queue-later.json intentionally has no ordinary copy.
	before, err := os.ReadFile(filepath.Join(dir, sessionQueueFile))
	if err != nil {
		t.Fatal(err)
	}
	// Encoded delimiters in another parameter are data, not a second bounded.
	w := boundaryRequest(handler, "GET", base+"?%62ounded=%31&note=a%3Bb%26bounded%3D0", nil, "", bearer)
	var list struct {
		queuePreviewView
		Bounded bool `json:"bounded"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &list) != nil || !list.Bounded || len(list.Later) != 2 || list.Pending != 2 {
		t.Fatal("valid encoded queue GET was rejected or changed the queue")
	}
	for _, query := range []string{"", "?note=a%3Bb%26bounded%3D0"} {
		w := boundaryRequest(handler, "GET", base+"/"+id+query, nil, "", bearer)
		var full queueItemView
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &full) != nil || full.Item.ID != id || full.Item.Text != text || full.Run != run || full.WS != "ws1" || full.Identity.Session != "current-thread" || !full.Later || bytes.Contains(w.Body.Bytes(), []byte(`"truncatedFields"`)) {
			t.Fatal("valid full read lost its original text, location or current binding")
		}
	}
	for _, query := range []string{"bounded=%zz", "bounded=1&bounded=%zz", "bounded=1;bounded=0", "bounded=1", "%62ounded=%31", "bounded=1&%62ounded=1", "note=%zz"} {
		w := boundaryRequest(handler, "GET", base+"/"+id+"?"+query, nil, "", bearer)
		var response struct {
			Error string `json:"error"`
		}
		if w.Code != 400 || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.Error == "" {
			t.Fatalf("full GET query=%q code=%d", query, w.Code)
		}
		t.Logf("FULL_QUERY_EVIDENCE query=%q HTTP=%d", query, w.Code)
	}
	for _, query := range []string{"bounded=0", "bounded=", "bounded=1&bounded=1", "bounded=1&%62ounded=1"} {
		if w := boundaryRequest(handler, "POST", base+"?"+query, body, "query-invalid-mode", bearer); w.Code != 400 {
			t.Fatalf("invalid value/duplicate query=%q code=%d", query, w.Code)
		}
	}
	after, err := os.ReadFile(filepath.Join(dir, sessionQueueFile))
	if err != nil || !bytes.Equal(before, after) || len(q.doc.Items) != 0 || len(q.later) != 2 || len(s.attempts.m) != 2 {
		t.Fatal("query validation, reads or replay changed the queue or executed another attempt")
	}
	t.Log("VALID_QUERY_EVIDENCE bounded/legacy/encoded/full/replay passed; items=0 later=2 attempts=2 original-preserved=true")
}

func TestQueueBoundedSavedOversizeGETPOSTAndFullReads(t *testing.T) {
	if isolate(t) {
		return
	}
	s, mux, run := boundedQueueFixture(t)
	v := boundaryQueue("A", 40, 40, 10) // legal English response already over 16 MiB
	nativeBody := queuePostBody{Text: &v.Items[0].Text, Submit: true, Source: "ios", Target: v.Items[0].Target}
	request := httptest.NewRequest("POST", "/api/agents/"+run+"/queue", nil)
	request.SetPathValue("run", run)
	binding, err := s.prepareQueueAttempt(request, nativeBody, "native-preview-001")
	if err != nil {
		t.Fatal(err)
	}
	v.Items[0].ID, v.Items[0].attempt = binding.Metadata.ItemID, binding.Metadata
	q := &runQueue{loaded: true, doc: queueDoc{Items: v.Items}, later: v.Later}
	if err := q.save(run); err != nil {
		t.Fatal(err)
	}
	if err := q.saveLater(run); err != nil {
		t.Fatal(err)
	}
	dir, _ := store.Dir(run)
	files := map[string][]byte{}
	for _, name := range []string{queueFileName, sessionQueueFile, laterFileName} {
		files[name], _ = os.ReadFile(filepath.Join(dir, name))
	}
	base := "/api/agents/" + run + "/queue"
	legacy := boundaryRequest(mux, "GET", base, nil, "")
	if legacy.Code != 200 || legacy.Body.Len() <= queueFullBytes || bytes.Contains(legacy.Body.Bytes(), []byte(`"truncatedFields"`)) || bytes.Contains(legacy.Body.Bytes(), []byte(`"bounded"`)) {
		t.Fatalf("legacy contract: code=%d bytes=%d", legacy.Code, legacy.Body.Len())
	}
	preview := boundaryRequest(mux, "GET", base+"?bounded=1", nil, "")
	if preview.Code != 200 || preview.Body.Len() >= queuePreviewBytes {
		t.Fatalf("saved oversized GET: code=%d bytes=%d", preview.Code, preview.Body.Len())
	}
	for _, it := range []queueItem{v.Items[0], v.Items[79], v.Later[0]} {
		w := boundaryRequest(mux, "GET", base+"/"+it.ID, nil, "")
		var full queueItemView
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &full) != nil || !reflect.DeepEqual(full.Item, func() queueItem { it.attempt = nil; return it }()) || full.Identity.Session != "current-thread" || full.WS != "ws1" || full.Later != !it.NotBefore.IsZero() || w.Body.Len() >= queueFullBytes {
			t.Fatalf("full item: id=%s code=%d bytes=%d", it.ID, w.Code, w.Body.Len())
		}
	}
	for name, before := range files {
		after, _ := os.ReadFile(filepath.Join(dir, name))
		if !bytes.Equal(before, after) {
			t.Fatalf("read rewrote original state: %s", name)
		}
	}
	nativeReplay := boundaryRequest(mux, "POST", base+"?bounded=1", nativeBody, "native-preview-001")
	var nativeResult queuePreviewResult
	if nativeReplay.Code != 200 || nativeReplay.Body.Len() >= queuePreviewBytes || nativeReplay.Header().Get("X-Loom-Duplicate") != "1" ||
		json.Unmarshal(nativeReplay.Body.Bytes(), &nativeResult) != nil || nativeResult.Delivered || nativeResult.Item == nil || nativeResult.Item.ID != v.Items[0].ID ||
		nativeResult.Item.Native.State != nativeAccepted || !slices.Contains(nativeResult.Item.TruncatedFields, "text") {
		t.Fatal("retained native attempt did not replay a read-only bounded receipt")
	}
	for _, caller := range []cliCaller{
		{Agent: true, Run: run, Workspace: "ws1"},
		{Agent: true, Run: "foreign-run", Workspace: "ws1"},
		{Agent: true, Run: "foreign-run", Workspace: "other-ws"},
		{Agent: true, Terminal: "unmanaged", Workspace: "ws1"},
	} {
		out, err := s.cliRequest(context.Background(), mux, argocli.Request{Method: "GET", Path: base + "/" + v.Items[0].ID}, caller)
		want := http.StatusForbidden
		if caller.Run == run {
			want = http.StatusOK
		}
		if err != nil || out.Status != want {
			t.Fatalf("private full-read ownership: caller=%+v status=%d err=%v", caller, out.Status, err)
		}
	}
	unauth := boundaryRequest(auth.New(testToken, nil).Wrap(mux), "GET", base+"/"+v.Items[0].ID, nil, "")
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated full read: %d", unauth.Code)
	}
	// New writes also return a preview, including the duplicated item. A full
	// read then recovers the exact HTML text, not its JSON-escaped preview.
	text := boundaryText("<&>\"\\中", queueMaxText)
	body := map[string]any{"text": text, "source": "ios", "submit": true, "notBefore": time.Now().UTC().Add(time.Hour)}
	w := boundaryRequest(mux, "POST", base+"?bounded=1", body, "bounded-write-001")
	var res queuePreviewResult
	if w.Code != 200 || w.Body.Len() >= queuePreviewBytes || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.Item == nil || !slices.Contains(res.Item.TruncatedFields, "text") {
		t.Fatalf("bounded POST: code=%d bytes=%d", w.Code, w.Body.Len())
	}
	full := boundaryRequest(mux, "GET", base+"/"+res.Item.ID, nil, "")
	var item queueItemView
	if full.Code != 200 || json.Unmarshal(full.Body.Bytes(), &item) != nil || item.Item.Text != text || !item.Later || full.Body.Len() >= queueFullBytes {
		t.Fatal("full read after write changed original text")
	}
	// No bounded flag keeps a complete legacy replay of the same attempt.
	replay := boundaryRequest(mux, "POST", base, body, "bounded-write-001")
	var complete DeliverResult
	if replay.Code != 200 || replay.Header().Get("X-Loom-Duplicate") != "1" || json.Unmarshal(replay.Body.Bytes(), &complete) != nil || complete.Item.Text != text || len(complete.Queue.Later) != 11 || bytes.Contains(replay.Body.Bytes(), []byte(`"truncatedFields"`)) {
		t.Fatal("bounded first outcome damaged legacy replay or executed again")
	}
	// The reverse direction must also render a preview without another write.
	w = boundaryRequest(mux, "POST", base, body, "legacy-write-002")
	if w.Code != 200 {
		t.Fatalf("legacy POST: %d", w.Code)
	}
	w = boundaryRequest(mux, "POST", base+"?bounded=1", body, "legacy-write-002")
	if w.Code != 200 || w.Body.Len() >= queuePreviewBytes || w.Header().Get("X-Loom-Duplicate") != "1" || json.Unmarshal(w.Body.Bytes(), &res) != nil || len(res.Queue.Later) != 12 {
		t.Fatal("legacy outcome was not safely rendered as preview")
	}
	// Remove a native record explicitly; the full read now returns 404.
	w = boundaryRequest(mux, "DELETE", base+"/"+v.Items[0].ID+"/native?bounded=1", nil, "")
	if w.Code != 200 || w.Body.Len() >= queuePreviewBytes {
		t.Fatalf("hide preview: %d", w.Code)
	}
	if w := boundaryRequest(mux, "GET", base+"/"+v.Items[0].ID, nil, ""); w.Code != 404 {
		t.Fatalf("hidden full read: %d", w.Code)
	}
	if w := boundaryRequest(mux, "GET", base+"/missing", nil, ""); w.Code != 404 {
		t.Fatalf("missing full read: %d", w.Code)
	}
	t.Logf("legacy English GET bytes=%d bounded GET bytes=%d full maximal mixed HTML item bytes=%d", legacy.Body.Len(), preview.Body.Len(), full.Body.Len())
}

func TestQueueBoundedErrorsValidationAndImmutableReplay(t *testing.T) {
	if isolate(t) {
		return
	}
	s, _, run := boundedQueueFixture(t)
	v := boundaryQueue("<", 1, 0, 0)
	v.Items[0].Native.Note = strings.Repeat("<", 50<<10)
	called := 0
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/agents/{run}/queue", boundedQueueResponse(s.idempotent(func(w http.ResponseWriter, r *http.Request) {
		called++
		writeQueueJSON(w, 200, DeliverResult{Item: &v.Items[0], Queue: v})
	})))
	base := "/api/agents/" + run + "/queue"
	for _, query := range []string{"?bounded=0", "?bounded=", "?bounded=1&bounded=1"} {
		if w := boundaryRequest(mux, "POST", base+query, nil, "validation-attempt"); w.Code != 400 || called != 0 {
			t.Fatal("invalid preview mode executed write")
		}
	}
	w := boundaryRequest(mux, "POST", base+"?bounded=1", nil, "cache-snapshot-001")
	if w.Code != 200 || called != 1 {
		t.Fatal("first preview failed")
	}
	// Mutate source pointer metadata after the first outcome; its complete
	// cached receipt must still contain the original full native note.
	original := v.Items[0].Native.Note
	v.Items[0].Native.Note = "new note"
	v.Items[0].Target.Session = "new identity"
	w = boundaryRequest(mux, "POST", base, nil, "cache-snapshot-001")
	var replay DeliverResult
	if w.Code != 200 || called != 1 || json.Unmarshal(w.Body.Bytes(), &replay) != nil || replay.Item.Native.Note != original || replay.Item.Target.Session != "original-thread" {
		t.Fatal("attempt cache retained live pointers or executed again")
	}
	mux.HandleFunc("PUT /api/agents/{run}/queue", boundedQueueResponse(func(w http.ResponseWriter, r *http.Request) {
		writeError(w, 409, fmt.Errorf("synthetic refusal: %s", strings.Repeat("<", 2<<20)))
	}))
	w = boundaryRequest(mux, "PUT", base+"?bounded=1", nil, "")
	var errBody struct {
		Error           string   `json:"error"`
		TruncatedFields []string `json:"truncatedFields"`
	}
	if w.Code != 409 || w.Body.Len() >= queuePreviewBytes || json.Unmarshal(w.Body.Bytes(), &errBody) != nil || !slices.Contains(errBody.TruncatedFields, "error") {
		t.Fatal("large error lost its status or preview marker")
	}
	mux.HandleFunc("DELETE /api/agents/{run}/queue", boundedQueueResponse(func(w http.ResponseWriter, r *http.Request) {
		apierr.WriteBody(w, 409, apierr.Body{Error: "synthetic refusal", Detail: strings.Repeat("<", 2<<20), Code: "synthetic_code"}, map[string]any{"delivered": true})
	}))
	w = boundaryRequest(mux, "DELETE", base+"?bounded=1", nil, "")
	var rawError map[string]json.RawMessage
	if w.Code != 409 || w.Body.Len() >= queuePreviewBytes || json.Unmarshal(w.Body.Bytes(), &rawError) != nil ||
		string(rawError["code"]) != `"synthetic_code"` || string(rawError["delivered"]) != "true" || string(rawError["truncatedFields"]) != `["detail"]` {
		t.Fatal("error detail or optional metadata was dropped or unmarked")
	}
	// Structural identity is never shortened to pass the budget.
	v.Items[0].Target.Session = strings.Repeat("x", queuePreviewBytes)
	if _, err := boundedQueueBody(context.Background(), v, queueReadBinding{}); err == nil {
		t.Fatal("oversized identity was silently truncated")
	}
	w = boundaryRequest(mux, "POST", base+"?bounded=1", nil, "cache-shape-limit-002")
	if w.Code != 500 || w.Body.Len() > 1024 || !bytes.Contains(w.Body.Bytes(), []byte(`"code":"queue_response_too_large"`)) || called != 2 {
		t.Fatal("identity-only overflow did not return a small explicit representation error")
	}
	w = boundaryRequest(mux, "POST", base+"?bounded=1", nil, "cache-shape-limit-002")
	if w.Code != 500 || called != 2 {
		t.Fatal("representation error lost the original attempt outcome and re-executed the write")
	}
}

func TestQueueBoundedShortFieldsStayComplete(t *testing.T) {
	it := queueItem{ID: "id", Text: "short <literal> 中文", Source: "ios", Native: &nativeHandoff{State: nativeAccepted, Note: "Codex 已接收"}}
	v := queueView{Run: "run", Items: []queueItem{it}, Later: []queueItem{}, Hold: "short hold"}
	before, _ := json.Marshal(v)
	body, err := boundedQueueBody(context.Background(), DeliverResult{Item: &it, Queue: v, Note: "short note"}, queueReadBinding{})
	var out DeliverResult
	if err != nil || json.Unmarshal(body, &out) != nil || out.Item.Text != it.Text || out.Item.Native.Note != it.Native.Note || out.Queue.Hold != v.Hold || out.Note != "short note" || bytes.Contains(body, []byte(`"truncatedFields"`)) {
		t.Fatal("short fields were altered or incorrectly marked truncated")
	}
	after, _ := json.Marshal(v)
	if !bytes.Equal(before, after) {
		t.Fatal("preview changed the stored short item")
	}
}

func TestQueueBoundedWriteRoutesAndMaxFullHTML(t *testing.T) {
	if isolate(t) {
		return
	}
	s, mux, run := boundedQueueFixture(t)
	v := boundaryQueue("<", 1, 1, 1)
	v.Items[0].Native.State = nativeUnknown
	v.Items[0].Native.Note = strings.Repeat("<", 4<<10)
	v.Items[0].DeliveryUnknown = v.Items[0].Native.Note
	q := &runQueue{loaded: true, doc: queueDoc{Items: v.Items}, later: v.Later}
	s.queue.runs[run] = q
	base := "/api/agents/" + run + "/queue"
	check := func(method, path string, body any, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := boundaryRequest(mux, method, base+path+"?bounded=1", body, "")
		var wire map[string]json.RawMessage
		if w.Code != want || w.Body.Len() >= queuePreviewBytes || json.Unmarshal(w.Body.Bytes(), &wire) != nil || string(wire["bounded"]) != "true" {
			t.Fatalf("%s %s: want=%d got=%d bytes=%d", method, path, want, w.Code, w.Body.Len())
		}
		return w
	}
	for _, request := range []struct {
		method, path string
		body         any
	}{
		{"PUT", "/" + v.Items[0].ID, map[string]any{"text": "must not replace native"}},
		{"DELETE", "/" + v.Items[0].ID, nil},
		{"POST", "/" + v.Items[0].ID + "/send", nil},
		{"POST", "/flush", nil},
		{"DELETE", "", map[string]any{"ids": []string{v.Items[0].ID}}},
	} {
		check(request.method, request.path, request.body, 409)
	}
	check("PUT", "/"+v.Items[1].ID, map[string]any{"text": "complete replacement"}, 200)
	q.doc.Items[0].Native.State = nativeAccepted
	q.doc.Items[0].DeliveryUnknown = ""
	check("PUT", "", map[string]any{"order": []string{v.Items[0].ID, v.Items[1].ID}}, 200)
	check("DELETE", "/"+v.Later[0].ID, nil, 200)
	check("DELETE", "", map[string]any{"ids": []string{v.Items[1].ID}}, 200)
	if w := boundaryRequest(mux, "GET", base+"/"+v.Items[0].ID+"?bounded=1", nil, ""); w.Code != 400 {
		t.Fatalf("full read unexpectedly accepted bounded mode: %d", w.Code)
	}
	// A raw JSON request may contain literal HTML characters: the server's
	// response escapes each to six bytes. Exercise that true maximum rather
	// than using a Go request encoder which would pre-escape it past admission.
	text := strings.Repeat("<", queueMaxText)
	raw := `{"text":"` + text + `","submit":true,"source":"ios","notBefore":"` + time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano) + `"}`
	if len(raw) >= queueMaxBody {
		t.Fatal("fixture is not an admitted request")
	}
	r := httptest.NewRequest("POST", base+"?bounded=1", strings.NewReader(raw))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	var res DeliverResult
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.Item == nil {
		t.Fatalf("max literal HTML request: %d", w.Code)
	}
	w = boundaryRequest(mux, "GET", base+"/"+res.Item.ID, nil, "")
	var full queueItemView
	if w.Code != 200 || w.Body.Len() >= queueFullBytes || json.Unmarshal(w.Body.Bytes(), &full) != nil || full.Item.Text != text || !full.Later {
		t.Fatalf("max escaped full body: code=%d bytes=%d", w.Code, w.Body.Len())
	}
	t.Logf("max HTML request bytes=%d full item bytes=%d limit=%d", len(raw), w.Body.Len(), queueFullBytes)
	if err := store.Write(run, "binding.json", providers.Binding{SessionID: "replacement-thread"}); err != nil {
		t.Fatal(err)
	}
	w = boundaryRequest(mux, "GET", base+"/"+v.Items[0].ID, nil, "")
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &full) != nil || full.Identity.Session != "replacement-thread" || full.Item.Target.Session != "original-thread" || full.Item.Native.State != nativeAccepted {
		t.Fatal("full read rebound a native record to a replacement identity")
	}
}

func TestQueueBoundedFastPathBoundaryAndCancellation(t *testing.T) {
	t.Parallel()
	for _, capVal := range []int{8, 16, 64, 32 << 10} {
		limit := (capVal - 2) / 6
		// Exactly (cap-2)/6 of '<' fits within cap even when every byte escapes to <.
		preview := newQueuePreviewStrings(context.Background())
		preview.cap = capVal
		atLimit := strings.Repeat("<", limit)
		orig := atLimit
		var fields []string
		previewQueueString(&atLimit, "text", &fields, preview)
		if preview.err != nil || atLimit != orig || len(fields) != 0 {
			t.Fatalf("cap=%d limit=%d: unexpectedly modified/errored: len=%d fields=%v err=%v", capVal, limit, len(atLimit), fields, preview.err)
		}
		if preview.values != nil {
			t.Fatalf("cap=%d limit=%d: fast path should not allocate preview.values", capVal, limit)
		}

		// One more '<' exceeds cap and must enter BoundedJSONText, lazily creating values.
		overLimit := strings.Repeat("<", limit+1)
		fields = nil
		previewQueueString(&overLimit, "text", &fields, preview)
		if preview.err != nil || len(fields) != 1 || fields[0] != "text" {
			t.Fatalf("cap=%d limit+1=%d: expected truncation, got fields=%v err=%v", capVal, limit+1, fields, preview.err)
		}
		if preview.values == nil {
			t.Fatalf("cap=%d limit+1=%d: slow path should initialize preview.values", capVal, limit+1)
		}
	}

	// Shrinking cap pass: string skipped at 32 KiB enters slow path when cap shrinks to 8.
	preview := newQueuePreviewStrings(context.Background())
	preview.cap = 32 << 10
	s := "<<"
	var fields []string
	previewQueueString(&s, "text", &fields, preview)
	if preview.values != nil || len(fields) != 0 || s != "<<" {
		t.Fatalf("initial large cap did not stay on fast path: values=%v fields=%v s=%q", preview.values, fields, s)
	}
	preview.cap = 8
	previewQueueString(&s, "text", &fields, preview)
	if preview.values == nil || len(fields) != 1 || fields[0] != "text" {
		t.Fatalf("shrunk cap did not enter slow path and truncate: values=%v fields=%v s=%q", preview.values, fields, s)
	}

	// Cancellation parity: canceled context fails even for empty/short strings on fast path.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	canceledPreview := newQueuePreviewStrings(ctx)
	canceledPreview.cap = 32 << 10
	short := "ok"
	previewQueueString(&short, "text", &fields, canceledPreview)
	if canceledPreview.err != context.Canceled {
		t.Fatalf("canceled short string err = %v, want context.Canceled", canceledPreview.err)
	}
}

func TestQueueBoundedConcurrentImmutabilityAndPastedOut(t *testing.T) {
	if isolate(t) {
		return
	}
	s, _, run := boundedQueueFixture(t)
	longPaste := strings.Repeat("<", 50<<10)
	v := boundaryQueue("<", 1, 1, 0)
	v.PastedOut = &pastedOut{ID: "p1", Text: longPaste}
	before := cloneQueueView(v)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/agents/{run}/queue", boundedQueueResponse(s.idempotent(func(w http.ResponseWriter, r *http.Request) {
		writeQueueJSON(w, http.StatusOK, DeliverResult{Item: &v.Items[0], Queue: v})
	})))

	// Prime attempt cache via bounded POST, then race bounded + legacy replays.
	base := "/api/agents/" + run + "/queue"
	if w := boundaryRequest(mux, "POST", base+"?bounded=1", nil, "race-pasted-out-01"); w.Code != http.StatusOK {
		t.Fatalf("initial bounded POST: %d %s", w.Code, w.Body.String())
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		bounded := i%2 == 0
		go func() {
			defer wg.Done()
			path := base
			if bounded {
				path += "?bounded=1"
			}
			w := boundaryRequest(mux, "POST", path, nil, "race-pasted-out-01")
			if w.Code != http.StatusOK {
				t.Errorf("replay bounded=%v status=%d", bounded, w.Code)
				return
			}
			if !bounded {
				var full DeliverResult
				if err := json.Unmarshal(w.Body.Bytes(), &full); err != nil || full.Queue.PastedOut == nil || full.Queue.PastedOut.Text != longPaste {
					t.Errorf("legacy replay PastedOut corrupted: err=%v len=%d", err, len(full.Queue.PastedOut.Text))
				}
			}
		}()
	}
	wg.Wait()
	if !reflect.DeepEqual(v, before) {
		t.Fatal("boundedQueueBody mutated original queueView/PastedOut")
	}
}

func TestQueueBoundedManifestDeletionAndCorruption(t *testing.T) {
	if isolate(t) {
		return
	}
	s, mux, run := boundedQueueFixture(t)
	v := boundaryQueue("A", 0, 1, 0)
	q := &runQueue{loaded: true, doc: queueDoc{Items: v.Items}}
	s.queue.runs[run] = q
	base := "/api/agents/" + run + "/queue"

	// Prime stat-cached ManifestReadOnly.
	if w := boundaryRequest(mux, "GET", base+"?bounded=1", nil, ""); w.Code != http.StatusOK {
		t.Fatalf("initial bounded GET: %d %s", w.Code, w.Body.String())
	}
	if w := boundaryRequest(mux, "GET", base+"/"+v.Items[0].ID, nil, ""); w.Code != http.StatusOK {
		t.Fatalf("initial full item GET: %d %s", w.Code, w.Body.String())
	}

	dir, err := store.Dir(run)
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(dir, "manifest.json")

	// Corrupt manifest.json: readQueueBinding must detect invalidation via ManifestReadOnly
	// and boundedQueueResponse must preserve the storage error (500, not queue_response_too_large).
	if err := os.WriteFile(manifestPath, []byte("{corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readQueueBinding(run); err == nil {
		t.Fatal("readQueueBinding returned stale cached manifest after corruption")
	}
	directMux := http.NewServeMux()
	directMux.HandleFunc("GET /api/agents/{run}/queue", boundedQueueResponse(func(w http.ResponseWriter, r *http.Request) {
		writeQueueJSON(w, http.StatusOK, v)
	}))
	if w := boundaryRequest(directMux, "GET", base+"?bounded=1", nil, ""); w.Code != http.StatusInternalServerError || bytes.Contains(w.Body.Bytes(), []byte("queue_response_too_large")) {
		t.Fatalf("corrupt manifest bounded wrapper: status=%d body=%s", w.Code, w.Body.String())
	}
	// Through full mux, queueOf rejects unreadable manifest via ManifestReadOnly as 404.
	if w := boundaryRequest(mux, "GET", base+"?bounded=1", nil, ""); w.Code != http.StatusNotFound {
		t.Fatalf("corrupt manifest bounded GET: status=%d body=%s", w.Code, w.Body.String())
	}
	if w := boundaryRequest(mux, "GET", base+"/"+v.Items[0].ID, nil, ""); w.Code != http.StatusNotFound {
		t.Fatalf("corrupt manifest full item GET: status=%d body=%s", w.Code, w.Body.String())
	}

	// Delete manifest.json: readQueueBinding and bounded wrapper must see os.ErrNotExist (404).
	if err := os.Remove(manifestPath); err != nil {
		t.Fatal(err)
	}
	if _, err := readQueueBinding(run); !os.IsNotExist(err) {
		t.Fatalf("readQueueBinding after delete = %v, want os.ErrNotExist", err)
	}
	if w := boundaryRequest(directMux, "GET", base+"?bounded=1", nil, ""); w.Code != http.StatusNotFound {
		t.Fatalf("deleted manifest bounded wrapper: status=%d body=%s", w.Code, w.Body.String())
	}
	if w := boundaryRequest(mux, "GET", base+"?bounded=1", nil, ""); w.Code != http.StatusNotFound {
		t.Fatalf("deleted manifest bounded GET: status=%d body=%s", w.Code, w.Body.String())
	}
	if w := boundaryRequest(mux, "GET", base+"/"+v.Items[0].ID, nil, ""); w.Code != http.StatusNotFound {
		t.Fatalf("deleted manifest full item GET: status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestQueueBoundedPreservesNotSent(t *testing.T) {
	ctx := context.Background()
	raw := []byte(`{"error":"队列已满","notSent":true}` + "\n")
	out, err := boundedQueueError(ctx, raw)
	if err != nil {
		t.Fatalf("boundedQueueError: %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(out, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["notSent"] != true || fields["bounded"] != true {
		t.Fatalf("boundedQueueError lost notSent: %s", out)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/agents/{run}/queue", boundedQueueResponse(func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusConflict, markNotSent(errHeld{"waiting"}))
	}))
	w := boundaryRequest(mux, "POST", "/api/agents/r1/queue?bounded=2", nil, "")
	var bad map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &bad); err != nil || w.Code != http.StatusBadRequest || bad["notSent"] != true {
		t.Fatalf("invalid bounded query = %d %s, want 400 with notSent:true", w.Code, w.Body.String())
	}
	w2 := boundaryRequest(mux, "POST", "/api/agents/r1/queue?bounded=1", nil, "")
	var conflict map[string]any
	if err := json.Unmarshal(w2.Body.Bytes(), &conflict); err != nil || w2.Code != http.StatusConflict || conflict["notSent"] != true || conflict["bounded"] != true {
		t.Fatalf("bounded 409 notSent = %d %s, want 409 with notSent:true & bounded:true", w2.Code, w2.Body.String())
	}
}

