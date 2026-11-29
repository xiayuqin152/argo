package vscode

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
)

func testWorkbenchHTML(t *testing.T, options map[string]any, extraMeta string) []byte {
	t.Helper()
	b, err := json.Marshal(options)
	if err != nil {
		t.Fatal(err)
	}
	return []byte(`<!doctype html><html><head>` +
		`<meta id="vscode-workbench-web-configuration" data-settings="` + html.EscapeString(string(b)) + `">` +
		`<meta id="vscode-workbench-auth-session" data-settings="` + html.EscapeString(`{"token":"keep"}`) + `">` +
		extraMeta + `</head><body>workbench</body></html>`)
}

func decodeWorkbenchOptions(t *testing.T, body []byte) map[string]any {
	t.Helper()
	id := []byte(workbenchConfigMetaID)
	i := bytes.Index(body, id)
	if i < 0 {
		t.Fatal("workbench meta missing")
	}
	attr := []byte(`data-settings="`)
	j := bytes.Index(body[i:], attr)
	if j < 0 {
		t.Fatal("data-settings missing")
	}
	start := i + j + len(attr)
	end := bytes.IndexByte(body[start:], '"')
	if end < 0 {
		t.Fatal("data-settings not closed")
	}
	decoded := html.UnescapeString(string(body[start : start+end]))
	var options map[string]any
	if err := json.Unmarshal([]byte(decoded), &options); err != nil {
		t.Fatalf("decode workbench options: %v: %s", err, decoded)
	}
	return options
}

func TestInjectWorkbenchConfigurationDefaults(t *testing.T) {
	original := map[string]any{
		"serverBasePath":        "/vscode/",
		"enableWorkspaceTrust":  true,
		"nested":                map[string]any{"special": `a&<b>"c'`},
		"configurationDefaults": map[string]any{"editor.fontSize": float64(13)},
		"untouched":             "中文 / ? & < > \" '",
	}
	body := testWorkbenchHTML(t, original, `<meta id="vscode-workbench-web-base-url" data-settings="/vscode/">`)

	got, err := injectWorkbenchConfigurationDefaults(body)
	if err != nil {
		t.Fatal(err)
	}
	options := decodeWorkbenchOptions(t, got)
	if options["serverBasePath"] != "/vscode/" || options["enableWorkspaceTrust"] != true {
		t.Fatalf("other options lost: %#v", options)
	}
	if options["untouched"] != original["untouched"] {
		t.Fatalf("special string changed: %#v", options["untouched"])
	}
	nested := options["nested"].(map[string]any)
	if nested["special"] != original["nested"].(map[string]any)["special"] {
		t.Fatalf("nested special changed: %#v", nested)
	}
	defaults := options["configurationDefaults"].(map[string]any)
	if defaults["chat.disableAIFeatures"] != true || defaults["workbench.secondarySideBar.defaultVisibility"] != "hidden" {
		t.Fatalf("AI defaults missing: %#v", defaults)
	}
	if defaults["workbench.startupEditor"] != "none" || defaults["telemetry.telemetryLevel"] != "off" || defaults["workbench.enableExperiments"] != false {
		t.Fatalf("startup/telemetry defaults missing: %#v", defaults)
	}
	if defaults["window.autoDetectColorScheme"] != true || defaults["workbench.preferredDarkColorTheme"] != "Default Dark+" || defaults["workbench.preferredLightColorTheme"] != "Default Light+" {
		t.Fatalf("embedded editor must follow Argo's resolved color scheme: %#v", defaults)
	}
	if defaults["editor.fontSize"] != float64(13) {
		t.Fatalf("existing configurationDefaults lost: %#v", defaults)
	}
	if !bytes.Contains(got, []byte(`id="vscode-workbench-auth-session" data-settings="`)) ||
		!bytes.Contains(got, []byte(`{&#34;token&#34;:&#34;keep&#34;}`)) {
		t.Fatalf("other meta/options changed: %s", got)
	}
	if bytes.Count(got, []byte(workbenchConfigMetaID)) != 1 {
		t.Fatalf("workbench meta duplicated: %s", got)
	}

	for name, bad := range map[string][]byte{
		"missing":  []byte(`<html><body>no meta</body></html>`),
		"bad json": []byte(`<meta id="vscode-workbench-web-configuration" data-settings="not-json">`),
		"bad defaults": []byte(`<meta id="vscode-workbench-web-configuration" data-settings="` +
			html.EscapeString(`{"configurationDefaults":[]}`) + `">`),
	} {
		if _, err := injectWorkbenchConfigurationDefaults(bad); err == nil {
			t.Fatalf("%s workbench config accepted", name)
		}
	}
}

type fakeWorkbenchBackend struct {
	t        *testing.T
	html     []byte
	mu       sync.Mutex
	headers  []http.Header
	paths    []string
	status   int
	ctype    string
	encoding string
}

func startFakeWorkbench(t *testing.T, l Layout, b *fakeWorkbenchBackend) {
	t.Helper()
	if err := l.prepareState(); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", l.ServerSocket)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	handler := func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.headers = append(b.headers, r.Header.Clone())
		b.paths = append(b.paths, r.URL.Path)
		b.mu.Unlock()
		status := b.status
		if status == 0 {
			status = http.StatusOK
		}
		ctype := b.ctype
		if ctype == "" {
			ctype = "text/html; charset=utf-8"
		}
		w.Header().Set("Content-Type", ctype)
		if b.encoding != "" {
			w.Header().Set("Content-Encoding", b.encoding)
		}
		w.Header().Set("Content-Security-Policy", "default-src 'self' vscode")
		w.Header().Set("Set-Cookie", "vscode-tkn=keep; Path=/")
		w.Header().Set("ETag", `"old"`)
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Header().Set("Content-Length", fmt.Sprint(len(b.html)))
		w.WriteHeader(status)
		if status == http.StatusOK {
			w.Write(b.html)
		}
	}
	mux.HandleFunc("/vscode/", handler)
	mux.HandleFunc("/", handler)
	mux.HandleFunc("/vscode/asset.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		w.Header().Set("ETag", `"asset"`)
		w.Header().Set("Cache-Control", "public, max-age=3600")
		io.WriteString(w, "asset-body")
	})
	mux.HandleFunc("/asset.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		w.Header().Set("ETag", `"asset"`)
		w.Header().Set("Cache-Control", "public, max-age=3600")
		io.WriteString(w, "asset-body")
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
}

func requestWorkbench(t *testing.T, ts *testServer, path string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, ts.srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("If-None-Match", `"old"`)
	resp, err := ts.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func TestProxyInjectsWorkbenchDefaultsAndPreservesOtherResponses(t *testing.T) {
	for _, platform := range []string{"linux"} {
		t.Run(platform, func(t *testing.T) {
			l := testEnv(t)
			htmlBody := testWorkbenchHTML(t, map[string]any{
				"serverBasePath": "/vscode/",
				"special":        `中文 & < > " '`,
			}, "")
			b := &fakeWorkbenchBackend{t: t, html: htmlBody}
			startFakeWorkbench(t, l, b)
			ts := newTestServer(t, Options{Roots: rootsOf(nil), Command: []string{"/bin/false"}})

			resp, body := requestWorkbench(t, ts, "/vscode/")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d: %s", resp.StatusCode, body)
			}
			options := decodeWorkbenchOptions(t, body)
			defaults := options["configurationDefaults"].(map[string]any)
			if defaults["chat.disableAIFeatures"] != true || defaults["workbench.secondarySideBar.defaultVisibility"] != "hidden" {
				t.Fatalf("defaults missing: %#v", defaults)
			}
			if options["special"] != `中文 & < > " '` {
				t.Fatalf("special option changed: %#v", options["special"])
			}
			if got := resp.Header.Get("Content-Length"); got != fmt.Sprint(len(body)) {
				t.Fatalf("content-length %q != %d", got, len(body))
			}
			if resp.Header.Get("ETag") != "" || resp.Header.Get("Last-Modified") != "" {
				t.Fatalf("old validators retained: %v", resp.Header)
			}
			if resp.Header.Get("Cache-Control") != "no-store" {
				t.Fatalf("cache-control %q", resp.Header.Get("Cache-Control"))
			}
			if resp.Header.Get("Content-Security-Policy") != "default-src 'self' vscode" {
				t.Fatalf("CSP changed: %q", resp.Header.Get("Content-Security-Policy"))
			}
			if got := resp.Header.Get("Set-Cookie"); got != "vscode-tkn=keep; Path=/" {
				t.Fatalf("Set-Cookie changed: %q", got)
			}
			b.mu.Lock()
			upstreamHeaders, upstreamPath := append([]http.Header(nil), b.headers...), append([]string(nil), b.paths...)
			b.mu.Unlock()
			if len(upstreamHeaders) != 1 {
				t.Fatalf("upstream requests %v", upstreamPath)
			}
			up := upstreamHeaders[0]
			if up.Get("Accept-Encoding") != "identity" || up.Get("If-None-Match") != "" {
				t.Fatalf("workbench conditional/compression forwarded: %v", up)
			}
			wantPath := "/vscode/"
			if platform == "darwin" {
				wantPath = "/"
			}
			if upstreamPath[0] != wantPath {
				t.Fatalf("upstream path %q; want %q", upstreamPath[0], wantPath)
			}
			if up.Get("Authorization") != "" || strings.Contains(up.Get("Cookie"), testToken) {
				t.Fatalf("Argo credentials leaked upstream: %v", up)
			}

			// Non-target resources are untouched, including their validators.
			resp, body = requestWorkbench(t, ts, "/vscode/asset.js")
			if resp.StatusCode != http.StatusOK || string(body) != "asset-body" ||
				resp.Header.Get("ETag") != `"asset"` || resp.Header.Get("Cache-Control") != "public, max-age=3600" {
				t.Fatalf("asset changed: %d %q %v", resp.StatusCode, body, resp.Header)
			}
		})
	}
}

func TestProxyHeadWorkbenchIsNotRewritten(t *testing.T) {
	l := testEnv(t)
	b := &fakeWorkbenchBackend{t: t, html: testWorkbenchHTML(t, map[string]any{"serverBasePath": "/vscode/"}, "")}
	startFakeWorkbench(t, l, b)
	ts := newTestServer(t, Options{Roots: rootsOf(nil), Command: []string{"/bin/false"}})
	req, err := http.NewRequest(http.MethodHead, ts.srv.URL+"/vscode/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := ts.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || len(body) != 0 {
		t.Fatalf("HEAD status/body: %d %q", resp.StatusCode, body)
	}
	if resp.Header.Get("ETag") != `"old"` || resp.Header.Get("Cache-Control") != "public, max-age=3600" {
		t.Fatalf("HEAD headers changed: %v", resp.Header)
	}
}

func TestProxyRejectsMalformedWorkbenchConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name  string
		html  []byte
		ctype string
	}{
		{"missing meta", []byte(`<html><body>no workbench meta</body></html>`), "text/html; charset=utf-8"},
		{"bad json", []byte(`<meta id="vscode-workbench-web-configuration" data-settings="{">`), "text/html; charset=utf-8"},
		{"gzip response", testWorkbenchHTML(t, map[string]any{"serverBasePath": "/vscode/"}, ""), "text/html; charset=utf-8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := testEnv(t)
			b := &fakeWorkbenchBackend{t: t, html: tc.html, ctype: tc.ctype}
			if tc.name == "gzip response" {
				b.status = http.StatusOK
				b.encoding = "gzip"
			}
			startFakeWorkbench(t, l, b)
			ts := newTestServer(t, Options{Roots: rootsOf(nil), Command: []string{"/bin/false"}})
			resp, body := requestWorkbench(t, ts, "/vscode/")
			if resp.StatusCode != http.StatusBadGateway || !bytes.Contains(body, []byte("workbench")) {
				t.Fatalf("malformed target response: %d %s", resp.StatusCode, body)
			}
		})
	}
}

// BG27-01: the workbench loads Loom's translations from the absolute
// nlsCoreBaseUrl (product.json, read when the server started). Under a keyed
// prefix that request would lack the key, so the document's NLS script points
// under the prefix; an unkeyed document keeps it.
// Mutation: drop keyNLS from injectWorkbenchResponse → red.
func TestProxyKeysTheWorkbenchNLSScript(t *testing.T) {
	l := testEnv(t)
	nls := `<script type="module" src="` + languagePackNLSBase + `c1/v1/zh-cn/nls.messages.js"></script>`
	startFakeWorkbench(t, l, &fakeWorkbenchBackend{t: t, html: testWorkbenchHTML(t, map[string]any{}, nls)})
	ts := newTestServer(t, Options{Roots: rootsOf(nil), Command: []string{"/bin/false"}})
	for path, want := range map[string]string{
		"/vscode/~k1/": `src="/vscode/~k1/nls/c1/v1/zh-cn/nls.messages.js"`,
		"/vscode/":     `src="/vscode/nls/c1/v1/zh-cn/nls.messages.js"`,
	} {
		resp, body := requestWorkbench(t, ts, path)
		if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(want)) {
			t.Errorf("%s: %d, NLS script not %s:\n%s", path, resp.StatusCode, want, body)
		}
	}
}
