package telemetry

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// A fake exporter sends the documented Claude Code events, using the scalar
// encodings produced by OTLP JSON (including numbers encoded as strings).
const requestLogs = `{"resourceLogs":[{"resource":{"attributes":[{"key":"loom.run_id","value":{"stringValue":"forged-run"}}]},"scopeLogs":[{"logRecords":[
 {"timeUnixNano":"1793404800000000000","body":{"stringValue":"claude_code.api_request"},"attributes":[
  {"key":"event.timestamp","value":{"stringValue":"2026-10-31T00:00:00Z"}},
  {"key":"session.id","value":{"stringValue":"native-session"}},
  {"key":"request_id","value":{"stringValue":"req-success"}},
  {"key":"model","value":{"stringValue":"fake-model"}},
  {"key":"duration_ms","value":{"doubleValue":312.5}},
  {"key":"input_tokens","value":{"intValue":"100"}},
  {"key":"output_tokens","value":{"stringValue":"20"}},
  {"key":"cache_read_tokens","value":{"intValue":900}},
  {"key":"cache_creation_tokens","value":{"doubleValue":100}},
  {"key":"prompt","value":{"stringValue":"DO-NOT-STORE-PROMPT"}}]},
 {"eventName":"claude_code.api_error","attributes":[
  {"key":"event.timestamp","value":{"stringValue":"2026-10-31T00:00:01Z"}},
  {"key":"error","value":{"stringValue":"503 upstream unavailable"}},
  {"key":"status_code","value":{"intValue":"503"}},
  {"key":"attempt","value":{"stringValue":"2"}},
  {"key":"duration_ms","value":{"stringValue":"100"}}]},
 {"body":{"stringValue":"claude_code.user_prompt"},"attributes":[
  {"key":"prompt","value":{"stringValue":"DO-NOT-STORE-PROMPT"}}]}
]}]}]}`

func isolate(t *testing.T) {
	t.Helper()
	base := t.TempDir()
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR"} {
		dir := filepath.Join(base, key)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(key, dir)
	}
}

func run(t *testing.T) model.Manifest {
	t.Helper()
	m := model.Manifest{Version: 1, ID: store.NewID(), LaunchID: store.UUID(), Created: time.Now().UTC(), Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	return m
}

func environment(t *testing.T, r *Receiver, m model.Manifest) map[string]string {
	t.Helper()
	env, err := r.Environment(m)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range env {
		k, v, _ := strings.Cut(e, "=")
		out[k] = v
	}
	return out
}

func send(t *testing.T, env map[string]string, body string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, env["OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"], strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	k, v, _ := strings.Cut(env["OTEL_EXPORTER_OTLP_HEADERS"], "=")
	req.Header.Set(k, v)
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || strings.TrimSpace(string(b)) != "{}" {
		t.Fatalf("OTLP response %d %q: %v", resp.StatusCode, b, err)
	}
}

func records(t *testing.T, id string) []model.RequestUsage {
	t.Helper()
	dir, err := store.Dir(id)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "otel.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "DO-NOT-STORE") || strings.Contains(string(b), "forged-run") || strings.Contains(string(b), "X-Loom-OTel") {
		t.Fatalf("non-accounting attributes persisted: %s", b)
	}
	var out []model.RequestUsage
	for _, line := range bytes.Split(bytes.TrimSpace(b), []byte{'\n'}) {
		var r model.RequestUsage
		if err := json.Unmarshal(line, &r); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func TestReceiverSessionIsolationAndRestart(t *testing.T) {
	isolate(t)
	r, err := Listen()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	a, b := run(t), run(t)
	ea, eb := environment(t, r, a), environment(t, r, b)
	if !strings.HasPrefix(ea["OTEL_EXPORTER_OTLP_ENDPOINT"], "http://127.0.0.1:") || ea["OTEL_EXPORTER_OTLP_HEADERS"] == eb["OTEL_EXPORTER_OTLP_HEADERS"] {
		t.Fatal("receiver is not local or credentials are shared")
	}
	if ea["CLAUDE_CODE_ENABLE_TELEMETRY"] != "1" || ea["OTEL_EXPORTER_OTLP_PROTOCOL"] != "http/json" || ea["OTEL_LOGS_EXPORTER"] != "otlp" || ea["OTEL_METRICS_EXPORTER"] != "none" || ea["OTEL_TRACES_EXPORTER"] != "none" {
		t.Fatal("documented exporter configuration is missing")
	}
	if again := environment(t, r, a); !reflect.DeepEqual(ea, again) {
		t.Fatal("same launch changed exporter credentials")
	}
	send(t, ea, requestLogs)
	got := records(t, a.ID)
	if len(got) != 2 || got[0].DurationMS != 312.5 || got[0].InputTokens != 100 || got[0].OutputTokens != 20 || got[0].CacheReadTokens != 900 || got[0].CacheCreationTokens != 100 || got[0].Session != "native-session" || got[0].RequestID != "req-success" {
		t.Fatalf("successful request accounting: %+v", got)
	}
	if !got[1].Failed || got[1].StatusCode != 503 || got[1].Attempt != 2 || got[1].Error != "503 upstream unavailable" || got[1].DurationMS != 100 {
		t.Fatalf("upstream error accounting: %+v", got[1])
	}
	dirB, _ := store.Dir(b.ID)
	if _, err := os.Stat(filepath.Join(dirB, "otel.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("export escaped token's run: %v", err)
	}
	dirA, _ := store.Dir(a.ID)
	for _, name := range []string{"otel-token", "otel.jsonl"} {
		info, err := os.Stat(filepath.Join(dirA, name))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("private %s permissions: %v", name, err)
		}
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	r, err = Listen()
	if err != nil {
		t.Fatal(err)
	}
	if after := environment(t, r, a); !reflect.DeepEqual(ea, after) {
		t.Fatal("serve restart changed an existing agent's endpoint or token")
	}
	send(t, ea, requestLogs)
	if got := records(t, a.ID); len(got) != 4 {
		t.Fatalf("exports stopped after restart: %d", len(got))
	}
}

func TestReceiverRejectsInvalidExports(t *testing.T) {
	isolate(t)
	r, err := Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	a, b := run(t), run(t)
	env := environment(t, r, a)
	_, token, _ := strings.Cut(env["OTEL_EXPORTER_OTLP_HEADERS"], "=")
	for _, tc := range []struct {
		name, method, path, body, token, host, origin, content, encoding string
		status                                                           int
	}{
		{name: "no token", body: requestLogs, status: 401},
		{name: "forged run", body: requestLogs, token: strings.Replace(token, a.ID, b.ID, 1), status: 401},
		{name: "forged launch", body: requestLogs, token: strings.Replace(token, a.LaunchID, "old-launch", 1), status: 401},
		{name: "foreign host", body: requestLogs, token: token, host: "attacker.invalid", status: 403},
		{name: "browser origin", body: requestLogs, token: token, origin: "http://127.0.0.1:6767", status: 403},
		{name: "wrong method", method: "GET", body: requestLogs, token: token, status: 405},
		{name: "wrong signal", path: "/v1/metrics", body: "{}", token: token, status: 404},
		{name: "protobuf", body: requestLogs, token: token, content: "application/x-protobuf", status: 415},
		{name: "unknown encoding", body: requestLogs, token: token, encoding: "br", status: 415},
		{name: "bad gzip", body: requestLogs, token: token, encoding: "gzip", status: 400},
		{name: "bad JSON", body: "{", token: token, status: 400},
		{name: "trailing JSON", body: requestLogs + "{}", token: token, status: 400},
		{name: "null", body: "null", token: token, status: 400},
		{name: "negative duration", body: strings.Replace(requestLogs, "312.5", "-1", 1), token: token, status: 400},
		{name: "fractional tokens", body: strings.Replace(requestLogs, `"intValue":"100"`, `"doubleValue":1.5`, 1), token: token, status: 400},
		{name: "overflowing tokens", body: strings.Replace(requestLogs, `"intValue":"100"`, `"intValue":"9223372036854775808"`, 1), token: token, status: 400},
		{name: "nonfinite duration", body: strings.Replace(requestLogs, `"doubleValue":312.5`, `"stringValue":"NaN"`, 1), token: token, status: 400},
		{name: "invalid time", body: strings.Replace(requestLogs, "2026-10-31T00:00:01Z", "invalid", 1), token: token, status: 400},
		{name: "too large", body: strings.Repeat(" ", maxExport+1), token: token, status: 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			method, path, content, host := tc.method, tc.path, tc.content, tc.host
			if method == "" {
				method = "POST"
			}
			if path == "" {
				path = "/v1/logs"
			}
			if content == "" {
				content = "application/json; charset=utf-8"
			}
			if host == "" {
				host = r.listener.Addr().String()
			}
			req := httptest.NewRequest(method, "http://"+host+path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", content)
			req.Header.Set("Content-Encoding", tc.encoding)
			req.Header.Set("X-Loom-OTel", tc.token)
			req.Header.Set("Origin", tc.origin)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != tc.status || !json.Valid(w.Body.Bytes()) {
				t.Fatalf("response %d %s; want %d", w.Code, w.Body, tc.status)
			}
		})
	}
	dir, _ := store.Dir(a.ID)
	if _, err := os.Stat(filepath.Join(dir, "otel.jsonl")); !os.IsNotExist(err) {
		t.Fatal("rejected export wrote usage")
	}
	// A storage failure is reported to the exporter, with no credential or
	// private filesystem path in the response.
	if err := os.Mkdir(filepath.Join(dir, "otel.jsonl"), 0700); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", env["OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"], strings.NewReader(requestLogs))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Loom-OTel", token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 500 || strings.Contains(w.Body.String(), dir) || strings.Contains(w.Body.String(), token) {
		t.Fatalf("storage error response: %d %s", w.Code, w.Body)
	}
	if err := os.Remove(filepath.Join(dir, "otel.jsonl")); err != nil {
		t.Fatal(err)
	}
	// Revoking a launch also revokes its otherwise valid credential.
	a.LaunchID = store.UUID()
	if err := store.Write(a.ID, "manifest.json", a); err != nil {
		t.Fatal(err)
	}
	if _, ok := authenticate(token); ok {
		t.Fatal("old launch is still authorized")
	}
	newEnv := environment(t, r, a)
	send(t, newEnv, requestLogs)
}

func TestReceiverGzipAndConcurrentExports(t *testing.T) {
	isolate(t)
	r, err := Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	m := run(t)
	env := environment(t, r, m)
	_, token, _ := strings.Cut(env["OTEL_EXPORTER_OTLP_HEADERS"], "=")
	for _, tc := range []struct {
		body   string
		status int
	}{{requestLogs, 200}, {strings.Repeat(" ", maxExport+1), 413}} {
		var b bytes.Buffer
		gz := gzip.NewWriter(&b)
		if _, err := gz.Write([]byte(tc.body)); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", env["OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"], &b)
		req.Header.Set("X-Loom-OTel", token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Content-Encoding", "gzip")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Fatalf("gzip: %d %s", w.Code, w.Body)
		}
	}
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() { defer wg.Done(); send(t, env, requestLogs) }()
	}
	wg.Wait()
	if got := records(t, m.ID); len(got) != 26 {
		t.Fatalf("concurrent appends lost records: %d", len(got))
	}
}

func TestChildEnvironmentSeparatesLoomAccounting(t *testing.T) {
	user := []string{"OTEL_EXPORTER_OTLP_ENDPOINT=http://user.invalid", "OTEL_EXPORTER_OTLP_HEADERS=key=user", "PATH=/usr/bin", "ANTHROPIC_BASE_URL=http://provider.invalid"}
	if got := ChildEnvironment(user); !reflect.DeepEqual(got, user) {
		t.Fatal("user settings changed")
	}
	managed := append(append([]string(nil), user...), "LOOM_OTEL_RUN=parent", "CLAUDE_CODE_ENABLE_TELEMETRY=1", "BETA_TRACING_ENDPOINT=http://user.invalid")
	if got, want := ChildEnvironment(managed), user[2:]; !reflect.DeepEqual(got, want) {
		t.Fatalf("inherited session accounting: %q; want %q", got, want)
	}
}

func TestListenerRefusesNonLoopbackState(t *testing.T) {
	isolate(t)
	dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, addr := range []string{"0.0.0.0:4318", "[::]:4318", "localhost:4318", "127.0.0.1:0", ""} {
		if err := os.WriteFile(filepath.Join(dir, "otel-listen"), []byte(addr), 0600); err != nil {
			t.Fatal(err)
		}
		if r, err := Listen(); err == nil {
			r.Close()
			t.Fatalf("accepted %q", addr)
		}
	}
}

func TestRequestAttributeEventNameAndTimestamp(t *testing.T) {
	b := `{"resourceLogs":[{"scopeLogs":[{"logRecords":[{"timeUnixNano":1793404800000000000,"attributes":[{"key":"event.name","value":{"stringValue":"api_request"}}]}]}]}]}`
	requests, err := parseLogs([]byte(b), time.Now())
	if err != nil || len(requests) != 1 || requests[0].At.Format(time.RFC3339) != "2026-10-31T00:00:00Z" {
		t.Fatalf("attribute event/time: %+v %v", requests, err)
	}
	for _, b := range []string{"{}", `{"resourceLogs":[]}`} {
		if requests, err := parseLogs([]byte(b), time.Now()); err != nil || len(requests) != 0 {
			t.Fatalf("empty export: %v %v", requests, err)
		}
	}
	large := strings.Replace(requestLogs, `"intValue":"100"`, `"intValue":"9007199254740993"`, 1)
	if requests, err := parseLogs([]byte(large), time.Now()); err != nil || requests[0].InputTokens != 9007199254740993 {
		t.Fatalf("OTLP integer lost precision: %+v %v", requests, err)
	}
}

// The retained port belongs to the run only while serve owns it. If another
// process took it while serve was down, serve must not die in a restart loop:
// it binds a fresh loopback port and retains that.
func TestListenerFallsBackWhenTheRetainedPortIsTaken(t *testing.T) {
	isolate(t)
	taken, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	path := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "otel-listen")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(taken.Addr().String()+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := Listen()
	if err != nil {
		t.Fatalf("serve failed because a retained OTel port was taken: %v", err)
	}
	defer r.Close()
	if r.listener.Addr().String() == taken.Addr().String() {
		t.Fatal("bound the foreign listener's port")
	}
	b, err := os.ReadFile(path)
	if err != nil || strings.TrimSpace(string(b)) != r.listener.Addr().String() {
		t.Fatalf("retained address not updated: %q %v", b, err)
	}
}
