package digest

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newHTTP(t *testing.T, now *time.Time, hook bool) (*Service, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	svc, err := New(Options{
		ConfigFile: dir + "/digest.json", StateFile: dir + "/state.json",
		Now: func() time.Time { return *now }, Loc: loc(t),
		Build: contentBuilder, Send: &fakeSender{}, TestHook: hook,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	svc.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	if _, err := svc.Save(Config{Enabled: false, Time: "19:00", Targets: []string{"t1"}, OnlyWhenContent: true}); err != nil {
		t.Fatal(err)
	}
	return svc, srv
}

func getJSON(t *testing.T, url string, out any) int {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("decode: %v", err)
		}
	}
	return resp.StatusCode
}

func doJSON(t *testing.T, method, url, body string, out any) int {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("decode: %v", err)
		}
	}
	return resp.StatusCode
}

func TestHTTPReportIncludesJSONAndMarkdown(t *testing.T) {
	now := at(t, "2026-11-02T20:00:00+08:00")
	_, srv := newHTTP(t, &now, false)
	var out struct {
		From     time.Time `json:"from"`
		To       time.Time `json:"to"`
		Timezone string    `json:"timezone"`
		Markdown string    `json:"markdown"`
		Usage    Usage     `json:"usage"`
	}
	if code := getJSON(t, srv.URL+"/api/digest?from=2026-11-02T00:00:00%2B08:00&to=2026-11-02T20:00:00%2B08:00", &out); code != 200 {
		t.Fatalf("status = %d", code)
	}
	if !strings.Contains(out.Markdown, "# Argo 每日回顾") || !out.Usage.HasData {
		t.Fatalf("response = %#v", out)
	}
	if !out.From.Equal(at(t, "2026-11-02T00:00:00+08:00")) || !out.To.Equal(now) {
		t.Fatalf("window = %v – %v", out.From, out.To)
	}
}

func TestHTTPReportRejectsBadWindows(t *testing.T) {
	now := at(t, "2026-11-02T20:00:00+08:00")
	_, srv := newHTTP(t, &now, false)
	var out map[string]string
	if code := getJSON(t, srv.URL+"/api/digest?from=nope", &out); code != 400 || !strings.Contains(out["error"], "需要 RFC3339") {
		t.Fatalf("code = %d, body = %#v", code, out)
	}
	if code := getJSON(t, srv.URL+"/api/digest?from=2026-01-01&to=2026-11-02", &out); code != 400 {
		t.Fatalf("code = %d", code)
	}
}

func TestHTTPSettingsRoundTrip(t *testing.T) {
	now := at(t, "2026-11-02T18:00:00+08:00")
	_, srv := newHTTP(t, &now, false)
	var s Settings
	if code := getJSON(t, srv.URL+"/api/digest/settings", &s); code != 200 || s.Time != "19:00" {
		t.Fatalf("code = %d, settings = %#v", code, s)
	}
	var saved Settings
	body := `{"enabled":true,"time":"19:30","targets":["t1"],"onlyWhenContent":true}`
	if code := doJSON(t, http.MethodPut, srv.URL+"/api/digest/settings", body, &saved); code != 200 || !saved.Enabled || saved.Time != "19:30" || saved.NextPlan == nil {
		t.Fatalf("code = %d, settings = %#v", code, saved)
	}
	var bad map[string]string
	if code := doJSON(t, http.MethodPut, srv.URL+"/api/digest/settings", `{"enabled":true,"time":"19:30","targets":[]}`, &bad); code != 400 || !strings.Contains(bad["error"], "至少选择一个通知目标") {
		t.Fatalf("code = %d, body = %#v", code, bad)
	}
	if code := doJSON(t, http.MethodPut, srv.URL+"/api/digest/settings", `{"enabled":true,"time":"19:30","targets":["t1"],"extra":1}`, &bad); code != 400 {
		t.Fatalf("unknown field accepted: %d", code)
	}
}

func TestHTTPSendReturnsPerTargetResults(t *testing.T) {
	now := at(t, "2026-11-02T18:00:00+08:00")
	svc, srv := newHTTP(t, &now, false)
	var out SendResponse
	if code := doJSON(t, http.MethodPost, srv.URL+"/api/digest/send", `{"targets":["t1"]}`, &out); code != 200 {
		t.Fatalf("status = %d", code)
	}
	if len(out.Results) != 1 || !out.Results[0].OK || out.Markdown == "" {
		t.Fatalf("response = %#v", out)
	}
	if _, err := svc.Save(Config{Enabled: false, Time: "19:00", Targets: []string{}}); err != nil {
		t.Fatal(err)
	}
	var bad map[string]string
	if code := doJSON(t, http.MethodPost, srv.URL+"/api/digest/send", `{}`, &bad); code != 400 {
		t.Fatalf("no target accepted: %d %#v", code, bad)
	}
}

func TestHTTPTestHookOnlyWhenEnabled(t *testing.T) {
	now := at(t, "2026-11-02T18:00:00+08:00")
	_, srv := newHTTP(t, &now, false)
	if code := doJSON(t, http.MethodPost, srv.URL+"/api/digest/_test/tick", `{"at":"2026-11-02T19:00:00+08:00"}`, nil); code != 404 {
		t.Fatalf("test hook mounted without opt-in: %d", code)
	}
	_, srv2 := newHTTP(t, &now, true)
	if code := doJSON(t, http.MethodPost, srv2.URL+"/api/digest/_test/tick", `{"at":"2026-11-02T19:00:00+08:00"}`, nil); code != 200 {
		t.Fatalf("test hook status = %d", code)
	}
}

func TestHTTPBranchEndpoint(t *testing.T) {
	now := at(t, "2026-11-02T18:00:00+08:00")
	svc, srv := newHTTP(t, &now, false)
	svc.opts.ValidBranch = func(repo, branch string) error { return nil }
	cases := []struct {
		body string
		code int
	}{
		{`{"repo":"/r","branch":"next"}`, 200},
		{`{"repo":"/r","branch":"next","x":1}`, 400},
		{`{"repo":"r","branch":"next"}`, 400},
		{`{"repo":"/r","branch":""}`, 200},
	}
	for _, tc := range cases {
		if code := doJSON(t, http.MethodPut, srv.URL+"/api/digest/branch", tc.body, nil); code != tc.code {
			t.Fatalf("%s: status %d, want %d", tc.body, code, tc.code)
		}
	}
}
