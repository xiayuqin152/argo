package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"loom/internal/argocli"
	"loom/internal/auth"
	"loom/internal/desktop"
)

func TestNativeApprovalDecisions(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	const localToken = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const localID = "00000000-0000-0000-0000-000000000001"
	const remoteID = "00000000-0000-0000-0000-000000000002"
	d := desktop.New(desktop.Options{Token: localToken})
	t.Cleanup(func() { d.Close() })
	sessions := auth.MemorySessions(localToken)
	handler := d.Handler(sessions, http.NotFoundHandler())
	local := httptest.NewServer(handler)
	t.Cleanup(local.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	native, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(local.URL, "http")+"/api/hosts/register", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + localToken}, "Origin": {local.URL}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer native.CloseNow()
	register := func(id, kind, endpoint, token string) {
		t.Helper()
		m, _ := json.Marshal(map[string]string{"op": "register", "hostID": id, "kind": kind, "name": kind, "endpoint": strings.TrimPrefix(endpoint, "http://"), "bearer": token})
		if err := native.Write(ctx, websocket.MessageText, m); err != nil {
			t.Fatal(err)
		}
		_, body, err := native.Read(ctx)
		var reply struct{ OK bool }
		if err != nil || json.Unmarshal(body, &reply) != nil || !reply.OK {
			t.Fatal("fixture native registration failed")
		}
	}
	register(localID, "local", local.URL, localToken)
	register(remoteID, "remote", e.srv.URL, testToken)
	// Native owns the target token; the ordinary local-token attacker does
	// not. Exercise the same target handshake used by the Swift client.
	link := httptest.NewRequest("GET", e.srv.URL+"/?t="+testToken, nil)
	bootstrap := httptest.NewRecorder()
	e.s.Handler().ServeHTTP(bootstrap, link)
	redirect, err := url.Parse(bootstrap.Header().Get("Location"))
	if bootstrap.Code != 303 || err != nil || len(bootstrap.Result().Cookies()) != 1 {
		t.Fatal("native fixture target handshake failed")
	}
	fragment, err := url.ParseQuery(redirect.Fragment)
	if err != nil || fragment.Get("loom-key") == "" {
		t.Fatal("native fixture target page key missing")
	}
	request := func(method, path string, page bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, local.URL+"/api/hosts/"+remoteID+"/agent-approvals/"+path, bytes.NewBufferString(`{"path":"/api/unapproved-action"}`))
		r.Header.Set("Origin", local.URL)
		if page {
			r.URL.Host, r.Host = e.host, e.host
			r.URL.Path = "/api/agent-approvals/" + path
			r.Header.Set("Origin", e.srv.URL)
			r.AddCookie(bootstrap.Result().Cookies()[0])
			r.Header.Set(auth.PageKeyHeader, fragment.Get("loom-key"))
			r.Header.Set("Sec-Fetch-Site", "same-origin")
		} else {
			r.Header.Set("Authorization", "Bearer "+localToken)
		}
		w := httptest.NewRecorder()
		if page {
			e.s.Handler().ServeHTTP(w, r)
		} else {
			handler.ServeHTTP(w, r)
		}
		return w
	}
	// Replace only the approved operation's side effect with a counting sink.
	// HTTP auth, approval handlers/store, CLI admission and execution checks
	// remain the production implementations. No real role configuration changes.
	var executions atomic.Int64
	var failOperation atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /api/roles", func(w http.ResponseWriter, r *http.Request) {
		executions.Add(1)
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{"approved":"exact stored action"}` {
			t.Error("execution changed the originally authorized action")
		}
		if failOperation.Load() {
			w.WriteHeader(500)
		}
		io.WriteString(w, `{"operation":"recorded"}`)
	})
	apiMux := e.s.apiMux
	e.s.apiMux = mux
	caller := cliCaller{Run: "native-approval-fixture", Workspace: "ws", Agent: true}
	pending := func() string {
		t.Helper()
		response := agentCLI(t, e, caller, "PUT", "/api/roles", map[string]string{"approved": "exact stored action"})
		if response.Status != http.StatusAccepted {
			t.Fatalf("Agent action was not held: %d", response.Status)
		}
		var receipt struct{ ID string }
		decodeAgentResponse(t, response, &receipt)
		return receipt.ID
	}
	read := func(id string) agentApprovalView {
		t.Helper()
		w := request("GET", id, true)
		var out agentApprovalView
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.Run != caller.Run {
			t.Fatalf("read original host/run: %d", w.Code)
		}
		return out
	}

	t.Run("local token cannot bootstrap remote decision", func(t *testing.T) {
		link := httptest.NewRequest("GET", local.URL+"/?t="+localToken, nil)
		bootstrap := httptest.NewRecorder()
		handler.ServeHTTP(bootstrap, link)
		redirect, err := url.Parse(bootstrap.Header().Get("Location"))
		if bootstrap.Code != 303 || err != nil || len(bootstrap.Result().Cookies()) != 1 {
			t.Fatal("public token bootstrap did not return the real cookie/key handshake")
		}
		fragment, err := url.ParseQuery(redirect.Fragment)
		if err != nil || fragment.Get("loom-key") == "" {
			t.Fatal("public token bootstrap did not return a page key")
		}
		for _, action := range []string{"approve", "reject"} {
			id := pending()
			r := httptest.NewRequest("POST", local.URL+"/api/hosts/"+remoteID+"/agent-approvals/"+id+"/"+action, nil)
			r.AddCookie(bootstrap.Result().Cookies()[0])
			r.Header.Set(auth.PageKeyHeader, fragment.Get("loom-key"))
			r.Header.Set("Origin", local.URL)
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			item, err := e.s.approvals.get(id)
			t.Logf("two-step %s: bootstrap=%d decision=%d state=%s executions=%d", action, bootstrap.Code, w.Code, item.Status, executions.Load())
			if w.Code != 403 || err != nil || item.Status != approvalPending || executions.Load() != 0 {
				t.Errorf("local HTTP token acquired remote %s authority", action)
			}
		}
	})
	t.Run("cookie and page key from different handshakes cannot decide", func(t *testing.T) {
		other := httptest.NewRecorder()
		e.s.Handler().ServeHTTP(other, httptest.NewRequest("GET", e.srv.URL+"/?t="+testToken, nil))
		if other.Code != 303 || len(other.Result().Cookies()) != 1 || other.Result().Cookies()[0].Value == bootstrap.Result().Cookies()[0].Value {
			t.Fatal("second handshake did not create an independent browser session")
		}
		for _, action := range []string{"approve", "reject"} {
			id := pending()
			r := httptest.NewRequest("POST", e.srv.URL+"/api/agent-approvals/"+id+"/"+action, nil)
			r.AddCookie(other.Result().Cookies()[0])
			r.Header.Set(auth.PageKeyHeader, fragment.Get("loom-key"))
			r.Header.Set("Origin", e.srv.URL)
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			w := httptest.NewRecorder()
			e.s.Handler().ServeHTTP(w, r)
			item, err := e.s.approvals.get(id)
			t.Logf("mixed-cookie %s: decision=%d state=%s executions=%d", action, w.Code, item.Status, executions.Load())
			if w.Code != 401 || err != nil || item.Status != approvalPending || executions.Load() != 0 {
				t.Errorf("mismatched cookie/page key decided %s", action)
			}
		}
	})
	t.Run("reject and reject Bearer or CLI self decision", func(t *testing.T) {
		id := pending()
		for _, action := range []string{"approve", "reject"} {
			w := request("POST", id+"/"+action, false)
			if w.Code != http.StatusForbidden {
				t.Fatalf("Bearer %s: %d", action, w.Code)
			}
			if _, err := e.s.cliRequest(ctx, apiMux, argocli.Request{Method: "POST", Path: "/api/agent-approvals/" + id + "/" + action}, caller); err == nil {
				t.Fatal("CLI admitted an approval decision")
			}
		}
		w := request("POST", id+"/reject", true)
		if w.Code != 200 || read(id).Status != approvalRejected || executions.Load() != 0 {
			t.Fatalf("reject: status=%d executions=%d", w.Code, executions.Load())
		}
	})
	t.Run("concurrent approve executes once and reads final result", func(t *testing.T) {
		id := pending()
		results := make(chan int, 2)
		for i := 0; i < 2; i++ {
			go func() { results <- request("POST", id+"/approve", true).Code }()
		}
		a, b := <-results, <-results
		if a != 200 {
			a, b = b, a
		}
		if a != 200 || b < 400 || b >= 500 || executions.Load() != 1 {
			t.Fatalf("concurrent decision: statuses=%d/%d executions=%d", a, b, executions.Load())
		}
		out := read(id)
		if out.Status != approvalExecuted || out.HTTPStatus != 200 || string(out.Result) != `{"operation":"recorded"}` {
			t.Fatalf("final result: status=%s http=%d", out.Status, out.HTTPStatus)
		}
		register(remoteID, "remote", e.srv.URL, testToken)
		if read(id).Status != approvalExecuted || request("POST", id+"/approve", true).Code < 400 || executions.Load() != 1 {
			t.Fatal("reconnect lost final state or re-executed approval")
		}
	})
	t.Run("execution failure is audited and readable", func(t *testing.T) {
		failOperation.Store(true)
		id := pending()
		w := request("POST", id+"/approve", true)
		out := read(id)
		if w.Code != 200 || out.Status != approvalFailed || out.HTTPStatus != 500 || out.Error == "" || executions.Load() != 2 {
			t.Fatalf("failed execution: decision=%d state=%s http=%d executions=%d", w.Code, out.Status, out.HTTPStatus, executions.Load())
		}
	})
}
